package tools

import (
	"context"
	"fmt"
	"time"

	"github.com/giantswarm/gitops-commit/manifest"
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
// — and applied live, not from git, or the delete is refused before anything
// is deleted. A pull Secret the deployment shares under another name is left
// in place and reported. A re-run once the HelmRelease is gone deletes what
// is left of the deployment's own labelled objects.
func (s *Service) DeleteApp(ctx context.Context, in DeleteAppInput) (*WriteResult, error) {
	start := time.Now()
	if err := s.checkMode(in.Mode, true); err != nil {
		return nil, err
	}
	// Commit mode: the person's grant before anything is read.
	ctx, err := s.authorizeCommit(ctx, in.Mode)
	if err != nil {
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
	notFound := &ErrNotFound{What: fmt.Sprintf("app deployment %s/%s of cluster %s", ns, name, c.GetName())}
	hr, err := getOptional(ctx, dyn, HelmReleaseGVR, ns, name)
	if err != nil {
		return nil, err
	}
	out := &WriteResult{Cluster: c.GetName(), Namespace: ns, Release: name, Mode: in.Mode, DryRun: in.DryRun,
		App: &AppDeploymentInfo{Release: name, Namespace: ns, ValuesSecret: secretNone, PullSecret: secretNone}}

	var targets []appTarget
	adopt := false
	if hr != nil {
		if !appDeploymentOf(hr, c.GetName()) {
			return nil, notFound
		}
		if reason := appRefusal(hr, c.GetName()); reason != "" {
			return nil, &ErrRefused{Reason: reason}
		}
		if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended {
			return nil, &ErrRefused{Reason: fmt.Sprintf("HelmRelease %s/%s is suspended: helm-controller would remove it without uninstalling the chart, leaving the app running in the cluster — resume it first (flux resume helmrelease %s -n %s)", ns, name, name, ns)}
		}
		adopt = !compose.BelongsTo(hr, name)
		out.App.Adopted = adopt
		out.App.TargetNamespace, _, _ = unstructured.NestedString(hr.Object, "spec", "targetNamespace")
		targets = append(targets, appTarget{gvr: HelmReleaseGVR, obj: hr})
	}
	source, err := getOptional(ctx, dyn, compose.OCIRepositoryGVR, ns, name)
	if err != nil {
		return nil, err
	}
	pullRef := ""
	if source != nil {
		out.App.Chart, _, _ = unstructured.NestedString(source.Object, "spec", "url")
		targets = append(targets, appTarget{gvr: compose.OCIRepositoryGVR, obj: source})
		pullRef, _, _ = unstructured.NestedString(source.Object, "spec", "secretRef", "name")
		if pullRef != "" && pullRef != compose.AppPullSecretName(name) {
			out.App.PullSecret = secretKept
			out.Warnings = append(out.Warnings, fmt.Sprintf("the chart is pulled with Secret %s/%s, not the deployment's own: it is kept, other sources may use it", ns, pullRef))
		}
	}
	valuesRef := false
	if hr != nil {
		from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
		valuesRef = len(from) == 1
	}
	// The deployment's own Secrets, by name: referenced, or left over from
	// a delete that stopped before them. One not referenced is deleted only
	// when labelled as the deployment's.
	for _, sec := range []struct {
		name       string
		referenced bool
		status     *string
	}{
		{compose.AppPullSecretName(name), pullRef == compose.AppPullSecretName(name), &out.App.PullSecret},
		{compose.AppValuesSecretName(name), valuesRef, &out.App.ValuesSecret},
	} {
		secret, err := getOptional(ctx, dyn, compose.SecretGVR, ns, sec.name)
		if err != nil {
			return nil, err
		}
		if secret == nil || (!sec.referenced && !compose.BelongsTo(secret, name)) {
			continue
		}
		targets = append(targets, appTarget{gvr: compose.SecretGVR, obj: secret})
		*sec.status = secretDeleted
		if in.DryRun {
			*sec.status = actionWouldDelete
		}
	}
	if hr == nil {
		// Without the release only what is labelled as the deployment's is
		// known to be its own.
		var left []appTarget
		for _, t := range targets {
			if compose.BelongsTo(t.obj, name) {
				left = append(left, t)
			}
		}
		if len(left) == 0 {
			return nil, notFound
		}
		if in.Mode == ModeCommit {
			return nil, &ErrRefused{Reason: fmt.Sprintf("HelmRelease %s/%s is gone: delete what is left of the deployment with mode apply", ns, name)}
		}
		targets = left
	}

	var plans []deletePlan
	var removes []*unstructured.Unstructured
	inGitOf := map[*unstructured.Unstructured]string{}
	for _, t := range targets {
		if !t.ours(name, adopt) {
			return nil, &ErrRefused{Reason: fmt.Sprintf("%s %s/%s %s, not app deployment %s: cluster-manager never deletes it", t.obj.GetKind(), ns, t.obj.GetName(), ownerDescription(t.obj), name)}
		}
		ks, err := inGit(ctx, dyn, t.obj)
		if err != nil {
			return nil, err
		}
		inGitOf[t.obj] = ks
		if ks != "" && in.Mode != ModeCommit {
			return nil, &ErrRefused{Reason: fmt.Sprintf("%s %s/%s is applied from git by Flux Kustomization %s: remove the deployment from the git repository (mode commit), or Flux would apply it again", t.obj.GetKind(), ns, t.obj.GetName(), ks)}
		}
		removes = append(removes, t.obj)
		plans = append(plans, deletePlan{
			res: dyn.Resource(t.gvr).Namespace(ns),
			act: ObjectAction{APIVersion: t.obj.GetAPIVersion(), Kind: t.obj.GetKind(), Name: t.obj.GetName(), Namespace: ns},
		})
	}
	if in.Mode == ModeCommit {
		// The commit decides what happens to them; a shared one stays kept.
		for _, status := range []*string{&out.App.ValuesSecret, &out.App.PullSecret} {
			if *status == secretDeleted || *status == actionWouldDelete {
				*status = secretNone
			}
		}
		if err := s.commitDeleteApp(ctx, dyn, c, name, targets, inGitOf, out, in.DryRun); err != nil {
			return nil, err
		}
		logApplied(ctx, "delete_app_deployment", out, start, 0)
		return out, nil
	}
	if in.DryRun {
		// The installation's own verdict on each delete, as the caller:
		// RBAC and admission refuse here what they would refuse the delete.
		if err := dryRunApp(ctx, k, manifest.Change{Remove: removes, Prune: true}); err != nil {
			return nil, err
		}
	}
	if err := deletePlanned(ctx, plans, in.DryRun, out); err != nil {
		// Some may be gone already, the release first: say which, and
		// what is left, rather than only the error.
		for _, p := range plans[len(out.Objects):] {
			act := p.act
			act.Action = actionPending
			out.Objects = append(out.Objects, act)
		}
		for _, act := range out.Objects {
			if act.Action != actionPending || act.Kind != kindSecret {
				continue
			}
			if act.Name == compose.AppPullSecretName(name) {
				out.App.PullSecret = actionPending
			} else {
				out.App.ValuesSecret = actionPending
			}
		}
		out.Partial = true
		out.NextStep = fmt.Sprintf("the delete stopped: %v. The objects marked delete are gone; re-run delete_app_deployment to delete the pending ones once the cause is fixed", err)
		logApplied(ctx, "delete_app_deployment", out, start, 0)
		return out, nil
	}
	if !in.DryRun && hr != nil {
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
