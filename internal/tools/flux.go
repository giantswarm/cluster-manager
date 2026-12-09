package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/gitops-commit/provenance"
	gitopstarget "github.com/giantswarm/gitops-commit/target"
	fluxtarget "github.com/giantswarm/gitops-commit/target/flux"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// KustomizationGVR is the Flux Kustomization: commit mode follows an
// object's to the repository that owns it, and delete_cluster deletes a
// cluster's own once its removal was merged.
var KustomizationGVR = fluxtarget.KustomizationGVR

// The labels kustomize-controller sets on every object a Kustomization
// applies. They alone are no proof: whoever may write an object may set them.
const (
	labelKustomizeName      = fluxtarget.LabelName
	labelKustomizeNamespace = fluxtarget.LabelNamespace
)

// fluxOwner is gitops-commit's Flux resolver's answer for one live object,
// read as the caller: the Kustomization whose inventory lists the object and
// where its file lives, or why its Kustomization labels do not count.
type fluxOwner struct {
	// kustomization is the Kustomization (namespace/name) whose inventory
	// lists the object: Flux applies it from git. "" when none does.
	kustomization string
	// target is where the object's file lives: set with kustomization, unless
	// sourceErr says why the Kustomization's source gives none.
	target gitopstarget.Target
	// sourceErr is why a listed object has no target: the Kustomization's
	// source is no GitHub branch, or the caller may not read its
	// GitRepository.
	sourceErr error
	// notApplied is why the labels do not count: there are none, the
	// Kustomization they name does not list the object (forged labels, or its
	// file removed from git while the Kustomization does not prune), or it
	// applies to another cluster.
	notApplied error
	// gone is the read that found the Kustomization the labels name gone.
	gone error
	// unconfirmed is why a Kustomization that exists cannot confirm the
	// labels: it has recorded no inventory yet, the object's inventory id is
	// ambiguous, or the caller may not read it.
	unconfirmed string
}

// fluxOwnerOf asks gitops-commit's Flux resolver, reading with dyn as the
// caller, whether a Flux Kustomization applies obj from git: the
// Kustomization its labels name must list obj in its inventory. An error is a
// read that failed.
func fluxOwnerOf(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) (fluxOwner, error) {
	t, err := fluxtarget.NewResolver(dyn).ForObject(ctx, obj)
	labels := obj.GetLabels()
	namespace, name := labels[labelKustomizeNamespace], labels[labelKustomizeName]
	switch {
	case err == nil:
		return fluxOwner{kustomization: t.Controller.Object.GetNamespace() + "/" + t.Controller.Object.GetName(), target: t}, nil
	case errors.Is(err, gitopstarget.ErrUnconfirmed):
		// The resolver says the same of a Kustomization that is gone, which
		// applies obj no more: the read tells the two apart.
		_, getErr := dyn.Resource(KustomizationGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(getErr):
			return fluxOwner{gone: getErr}, nil
		case getErr != nil:
			return fluxOwner{}, fmt.Errorf("get Kustomization %s/%s: %w", namespace, name, getErr)
		}
		return fluxOwner{unconfirmed: fluxReason(err, gitopstarget.ErrUnconfirmed)}, nil
	case errors.Is(err, gitopstarget.ErrNotApplied):
		return fluxOwner{notApplied: err}, nil
	case sourceError(err), refusedRead(err, fluxtarget.GitRepositoryGVR):
		// The resolver reads the source only once the inventory listed obj.
		return fluxOwner{kustomization: namespace + "/" + name, sourceErr: err}, nil
	case refusedRead(err, KustomizationGVR):
		return fluxOwner{unconfirmed: fmt.Sprintf("you may not read Kustomization %s/%s, which its labels name", namespace, name)}, nil
	}
	return fluxOwner{}, err
}

// substitutesFrom reports whether the Flux Kustomization ks fills ${...} in
// the files it applies from ConfigMaps or Secrets: whether it sets
// spec.postBuild.substituteFrom. It fails closed: anything there but nothing,
// null or an empty list counts, and so does a spec or postBuild that is no
// map. Inline spec.postBuild.substitute values are the Kustomization's own
// and do not count.
func substitutesFrom(ks *unstructured.Unstructured) bool {
	value, found, err := unstructured.NestedFieldNoCopy(ks.Object, "spec", "postBuild", "substituteFrom")
	switch {
	case err != nil:
		return true
	case !found || value == nil:
		return false
	}
	list, ok := value.([]any)
	return !ok || len(list) > 0
}

// fluxReason is the resolver's err without the sentinel's own words.
func fluxReason(err, sentinel error) string {
	return strings.TrimPrefix(err.Error(), sentinel.Error()+": ")
}

// sourceErrors are the Flux resolver's and provenance's answers for a
// Kustomization whose source gives no commit target: its GitRepository is
// gone, it is not a GitRepository, it follows no branch, it is not on GitHub,
// or the path leaves the repository.
var sourceErrors = []error{fluxtarget.ErrNotFound, fluxtarget.ErrNotGit, provenance.ErrNoBranch, provenance.ErrNotGitHub, provenance.ErrInvalidPath, fluxtarget.ErrUnknownObject}

// sourceError reports whether err is the answer that a Kustomization's
// source gives no commit target.
func sourceError(err error) bool {
	return slices.ContainsFunc(sourceErrors, func(sentinel error) bool { return errors.Is(err, sentinel) })
}

// refusedRead reports whether err is the API server refusing the caller's
// read of a gvr object.
func refusedRead(err error, gvr schema.GroupVersionResource) bool {
	var status apierrors.APIStatus
	if !apierrors.IsForbidden(err) || !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Group == gvr.Group && details.Kind == gvr.Resource
}

// inGit names the Kustomization whose inventory lists obj, "" when none does:
// an object Flux applies from git is changed or removed in git, never live.
// The labels alone do not count: an object whose Kustomization does not list
// it — forged labels, or its file removed from git on a Kustomization that
// does not prune — is the live remainder a write in apply mode changes or
// removes, and so is one whose Kustomization is gone. A Kustomization that
// exists and cannot confirm the labels refuses the live write, naming why.
func inGit(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) (string, error) {
	owner, err := fluxOwnerOf(ctx, dyn, obj)
	if err != nil {
		return "", err
	}
	if owner.unconfirmed != "" {
		return "", &ErrRefused{Reason: fmt.Sprintf("%s %s/%s: cluster-manager cannot confirm whether Flux applies it from git (%s), and does not change it live while Flux could undo the change — call again once Flux has applied that Kustomization and you may read it", obj.GetKind(), obj.GetNamespace(), obj.GetName(), owner.unconfirmed)}
	}
	return owner.kustomization, nil
}
