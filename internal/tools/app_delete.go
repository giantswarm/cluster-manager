package tools

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

const (
	// actionWouldDelete is a dry run's action of an object it would delete.
	actionWouldDelete = "would-delete"
	// secretDeleted is a deleted Secret of an app deployment.
	secretDeleted = "deleted"
)

// DeleteAppInput is delete_app_deployment's input.
type DeleteAppInput struct {
	Cluster   string
	Namespace string
	Name      string
	Mode      string
	DryRun    bool
}

// DeleteApp deletes an app deployment that passes the safe-edit rule: its
// HelmRelease first (helm-controller uninstalls the chart from the cluster),
// then its OCIRepository and the deployment's own values and pull Secrets.
// Every object must be the deployment's — labelled as its own, or, for a
// deployment cluster-manager did not write, carrying no other owner's label
// — or the delete is refused before anything is deleted. A pull Secret the
// deployment shares under another name is left in place and reported.
func (s *Service) DeleteApp(ctx context.Context, in DeleteAppInput) (*WriteResult, error) {
	start := time.Now()
	if err := s.checkMode(in.Mode, false); err != nil {
		return nil, err
	}
	k, err := s.clients(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.getCluster(ctx, k, in.Cluster, in.Namespace)
	if err != nil {
		return nil, err
	}
	dyn := k.Dynamic
	ns, name := c.GetNamespace(), in.Name
	hr, err := dyn.Resource(HelmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && !appDeploymentOf(hr, c.GetName())) {
		return nil, &ErrNotFound{What: fmt.Sprintf("app deployment %s/%s of cluster %s", ns, name, c.GetName())}
	}
	if err != nil {
		return nil, fmt.Errorf("get HelmRelease %s/%s: %w", ns, name, err)
	}
	if reason := appRefusal(hr, c.GetName()); reason != "" {
		return nil, &ErrRefused{Reason: reason}
	}
	if ks, err := inGit(ctx, dyn, hr); err != nil {
		return nil, err
	} else if ks != "" {
		return nil, &ErrRefused{Reason: fmt.Sprintf("HelmRelease %s/%s is applied from git by Flux Kustomization %s: remove it from the git repository, or Flux would apply it again", ns, name, ks)}
	}

	adopt := !compose.BelongsTo(hr, name)
	out := &WriteResult{Cluster: c.GetName(), Namespace: ns, Release: name, Mode: ModeApply, DryRun: in.DryRun,
		App: &AppDeploymentInfo{Release: name, Namespace: ns, Adopted: adopt, ValuesSecret: secretNone, PullSecret: secretNone}}
	out.App.TargetNamespace, _, _ = unstructured.NestedString(hr.Object, "spec", "targetNamespace")

	targets := []appTarget{{gvr: HelmReleaseGVR, obj: hr}}
	source, err := getOptional(ctx, dyn, compose.OCIRepositoryGVR, ns, name)
	if err != nil {
		return nil, err
	}
	if source != nil {
		out.App.Chart, _, _ = unstructured.NestedString(source.Object, "spec", "url")
		targets = append(targets, appTarget{gvr: compose.OCIRepositoryGVR, obj: source})
		switch pull, _, _ := unstructured.NestedString(source.Object, "spec", "secretRef", "name"); pull {
		case "":
		case compose.AppPullSecretName(name):
			secret, err := getOptional(ctx, dyn, compose.SecretGVR, ns, pull)
			if err != nil {
				return nil, err
			}
			if secret != nil {
				targets = append(targets, appTarget{gvr: compose.SecretGVR, obj: secret})
				out.App.PullSecret = secretDeleted
			}
		default:
			out.App.PullSecret = secretKept
			out.Warnings = append(out.Warnings, fmt.Sprintf("the chart is pulled with Secret %s/%s, not the deployment's own: it is kept, other sources may use it", ns, pull))
		}
	}
	if from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(from) == 1 {
		secret, err := getOptional(ctx, dyn, compose.SecretGVR, ns, compose.AppValuesSecretName(name))
		if err != nil {
			return nil, err
		}
		if secret != nil {
			targets = append(targets, appTarget{gvr: compose.SecretGVR, obj: secret})
			out.App.ValuesSecret = secretDeleted
		}
	}

	var plans []deletePlan
	for _, t := range targets {
		if !t.ours(name, adopt) {
			return nil, &ErrRefused{Reason: fmt.Sprintf("%s %s/%s %s, not app deployment %s: cluster-manager never deletes it", t.obj.GetKind(), ns, t.obj.GetName(), ownerDescription(t.obj), name)}
		}
		plans = append(plans, deletePlan{
			res: dyn.Resource(t.gvr).Namespace(ns),
			act: ObjectAction{APIVersion: t.obj.GetAPIVersion(), Kind: t.obj.GetKind(), Name: t.obj.GetName(), Namespace: ns},
		})
	}
	if in.DryRun {
		if out.App.ValuesSecret == secretDeleted {
			out.App.ValuesSecret = actionWouldDelete
		}
		if out.App.PullSecret == secretDeleted {
			out.App.PullSecret = actionWouldDelete
		}
	}
	if err := deletePlanned(ctx, plans, in.DryRun, out); err != nil {
		return nil, err
	}
	if !in.DryRun {
		out.NextStep = fmt.Sprintf("helm-controller uninstalls %s from namespace %s of cluster %s while the HelmRelease's finalizer runs; list_app_deployments shows it until then", name, out.App.TargetNamespace, c.GetName())
	}
	logApplied(ctx, "delete_app_deployment", out, start, 0)
	return out, nil
}

// appTarget is an object of an app deployment delete_app_deployment deletes.
type appTarget struct {
	gvr schema.GroupVersionResource
	obj *unstructured.Unstructured
}

// ours says whether the object is the deployment's to delete: labelled as
// its own, or, of an adopted deployment, carrying neither cluster-manager's
// nor any deployment's label.
func (t appTarget) ours(release string, adopt bool) bool {
	if compose.BelongsTo(t.obj, release) {
		return true
	}
	l := t.obj.GetLabels()
	return adopt && l[compose.LabelManagedBy] == "" && l[compose.LabelDeployment] == ""
}
