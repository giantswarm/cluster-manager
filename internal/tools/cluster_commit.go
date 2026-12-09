package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/manifest"
	gitopstarget "github.com/giantswarm/gitops-commit/target"
	fluxtarget "github.com/giantswarm/gitops-commit/target/flux"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

// commitCreateCluster lands create_cluster's objects as the pull request
// opened as the caller in the repository that owns the cluster's
// Organization (gitops-commit's new-cluster layout): one file per object in
// the cluster's own directory, the cluster's Flux Kustomization and its
// entry in the organization's workload-clusters/kustomization.yaml. place is
// where clusterWritePlace put the cluster.
func (s *Service) commitCreateCluster(ctx context.Context, dyn dynamic.Interface, place layout.Cluster, spec compose.ClusterSpec, objs []*unstructured.Unstructured, dryRun bool, out *WriteResult) error {
	remote, gh, err := s.gitHubFor(ctx)
	if err != nil {
		return err
	}
	files, err := releaseFiles(place.Directory(), objs)
	if err != nil {
		return err
	}
	built, err := layout.BuildCluster(ctx, remote, place, files)
	if err != nil {
		return clusterLayoutError(err)
	}
	write := fileObjects(objs)
	ks, err := plannedObject(built.Plan, place.KustomizationPath())
	if err != nil {
		return err
	}
	if ks != nil {
		write = append(write, ks)
	}
	if err := s.dryRunAsCaller(ctx, manifest.Change{Apply: write}, nil, nil); err != nil {
		return err
	}
	plan := &commitPlan{Plan: built.Plan, target: &CommitTarget{
		Repository: place.Repository.String(), Branch: place.Branch, Path: place.Directory().Path(),
		Kustomization: place.Owner.Namespace + "/" + place.Owner.Name, Prune: built.Prune,
	}, remote: remote}
	for _, obj := range objs {
		out.Manifests = append(out.Manifests, redacted(obj))
	}
	title := fmt.Sprintf("feat(%s): add workload cluster %s", spec.Organization, spec.Name)
	what := fmt.Sprintf("Adds the workload cluster `%s` to the organization `%s` (release %s), applied by its own Flux Kustomization `%s`", spec.Name, spec.Organization, spec.Release, built.Kustomization)
	res, err := plan.open(ctx, gh, "cluster-manager/create-cluster-"+spec.Name, title, commitBody(what, "create_cluster", gh.Login, plan, objs), dryRun)
	if err != nil {
		return err
	}
	out.Commit = res
	out.NextStep = commitNextStep(plan, res, dryRun, "the cluster", gh.Login, fmt.Sprintf("Flux Kustomization %s applies the cluster's Kustomization %s, which creates the cluster within its interval, and list_clusters shows it — create_node_pool in mode commit then writes its pools under %s/%s/", plan.target.Kustomization, built.Kustomization, plan.target.Path, CommitDirectory))
	return nil
}

// clusterRemovals are the objects a merged cluster removal deletes where the
// organization's Kustomization prunes: the cluster's Flux Kustomization
// (namespace/name) and, where its deletion garbage-collects, every object
// its inventory lists. None when the Kustomization is gone. Read as the
// caller.
func clusterRemovals(ctx context.Context, dyn dynamic.Interface, kustomization string) ([]*unstructured.Unstructured, error) {
	ns, name, _ := strings.Cut(kustomization, "/")
	ks, err := dyn.Resource(KustomizationGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get Kustomization %s: %w", kustomization, err)
	}
	out := []*unstructured.Unstructured{ks}
	if !collectsOnDelete(ks) {
		return out, nil
	}
	inventory, err := fluxtarget.NewResolver(dyn).Inventory(ctx, ns, name)
	if errors.Is(err, gitopstarget.ErrUnconfirmed) {
		// No inventory recorded: the deletion has nothing to collect.
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return append(out, inventory...), nil
}

// collectsOnDelete reports whether deleting the Kustomization deletes what
// it applied, by spec.deletionPolicy as kustomize-controller's finalizer
// reads it (finalizerShouldDeleteResources): Delete and WaitForTermination
// delete, Orphan keeps, the default MirrorPrune follows spec.prune. Unlike
// the finalizer it ignores spec.suspend: a Kustomization suspended at the
// check can be resumed before the merge.
func collectsOnDelete(ks *unstructured.Unstructured) bool {
	policy, _, _ := unstructured.NestedString(ks.Object, "spec", "deletionPolicy")
	switch policy {
	case "Delete", "WaitForTermination":
		return true
	case "Orphan":
		return false
	}
	prune, _, _ := unstructured.NestedBool(ks.Object, "spec", "prune")
	return prune
}

// plannedObject is the object of the plan's file p as the merge writes it;
// nil when the plan leaves p unchanged.
func plannedObject(plan *layout.Plan, p string) (*unstructured.Unstructured, error) {
	raw := plan.Change().Files[p]
	if raw == nil {
		return nil, nil
	}
	obj := &unstructured.Unstructured{}
	if err := sigsyaml.Unmarshal(raw, &obj.Object); err != nil {
		return nil, fmt.Errorf("read %s of the plan: %w", p, err)
	}
	return obj, nil
}

// errOrganizationNotFromGit is an Organization no Flux Kustomization
// reconciles from git: no repository owns it.
var errOrganizationNotFromGit = errors.New("not reconciled by a Flux Kustomization")

// clusterPlace follows the Organization to the repository that owns it: the
// Flux Kustomization that lists the Organization CR in its inventory, then
// that Kustomization's GitRepository (gitops-commit's Flux resolver). The
// labels alone do not count: an Organization the Kustomization they name does
// not list is not reconciled from git. Read as the caller. An Organization no
// Kustomization reconciles, or whose Kustomization cannot confirm it, is a
// refusal with the way out. ks is that Kustomization as the resolver read it,
// its spec.postBuild included.
func clusterPlace(ctx context.Context, dyn dynamic.Interface, installation, organization, name string) (place layout.Cluster, ks *unstructured.Unstructured, err error) {
	org, err := dyn.Resource(OrganizationGVR).Get(ctx, organization, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return layout.Cluster{}, nil, &ErrRefused{Reason: fmt.Sprintf("organization %s does not exist on this installation — create the organization first", organization)}
	}
	if err != nil {
		return layout.Cluster{}, nil, fmt.Errorf("get Organization %s: %w", organization, err)
	}
	ksName, ksNamespace := org.GetLabels()[labelKustomizeName], org.GetLabels()[labelKustomizeNamespace]
	flux, err := fluxOwnerOf(ctx, dyn, org)
	switch {
	case err != nil:
		return layout.Cluster{}, nil, fmt.Errorf("find the repository that owns organization %s: %w", organization, err)
	case flux.gone != nil:
		return layout.Cluster{}, nil, fmt.Errorf("get Kustomization %s/%s owning organization %s: %w", ksNamespace, ksName, organization, flux.gone)
	case flux.notApplied != nil && ksName == "" && ksNamespace == "":
		return layout.Cluster{}, nil, clusterLayoutError(fmt.Errorf("organization %s: %w", organization, errOrganizationNotFromGit))
	case flux.notApplied != nil:
		return layout.Cluster{}, nil, clusterLayoutError(fmt.Errorf("organization %s: %w (%s)", organization, errOrganizationNotFromGit, fluxReason(flux.notApplied, gitopstarget.ErrNotApplied)))
	case flux.unconfirmed != "":
		return layout.Cluster{}, nil, &ErrRefused{Reason: fmt.Sprintf("organization %s: the repository that owns it cannot be confirmed (%s): commit mode writes into that repository — call again once Flux has applied that Kustomization and you may read it", organization, flux.unconfirmed)}
	case flux.sourceErr != nil:
		return layout.Cluster{}, nil, clusterLayoutError(fmt.Errorf("organization %s: %w", organization, flux.sourceErr))
	}
	if place, err = layout.NewCluster(flux.target, installation, organization, name); err != nil {
		return layout.Cluster{}, nil, clusterLayoutError(err)
	}
	return place, flux.target.Controller.Object, nil
}

// clusterWritePlace is clusterPlace for create_cluster's write: an
// Organization's Kustomization that substitutes from ConfigMaps or Secrets is
// refused too (substitutionRefusal). That Kustomization applies the cluster's
// own Flux Kustomization file and its entry; the cluster's objects are
// applied by that new Kustomization, which sets no postBuild. The rule is
// the one of every write in mode commit all the same. It reads only the
// installation, so CreateCluster asks it before it fetches the person's
// GitHub grant.
func clusterWritePlace(ctx context.Context, dyn dynamic.Interface, installation string, spec compose.ClusterSpec) (layout.Cluster, error) {
	place, ks, err := clusterPlace(ctx, dyn, installation, spec.Organization, spec.Name)
	if err != nil {
		return place, err
	}
	return place, substitutionRefusal(ks, fmt.Sprintf("the files of workload cluster %s of organization %s", spec.Name, spec.Organization))
}

// clusterLayoutError answers the layout's refusals with the way out.
func clusterLayoutError(err error) error {
	var secret *layout.SecretError
	switch {
	case errors.Is(err, errOrganizationNotFromGit):
		return &ErrRefused{Reason: err.Error() + ": commit mode writes into the repository that owns the organization, and this one has none — use mode apply"}
	case errors.Is(err, layout.ErrNoOrganization):
		return &ErrRefused{Reason: err.Error() + ": the repository that reconciles the Organization keeps no directory for it — add the organization's directory there, or use mode apply"}
	case errors.As(err, &secret):
		return &ErrRefused{Reason: fmt.Sprintf("%s: %s — cluster-manager commits a secret only encrypted for the repository's age recipients", strings.Join(secret.Paths, ", "), secret.Reason)}
	}
	return commitError(err)
}

// commitDeleteCluster opens delete_cluster's removal pull request in the
// repository that owns the organization: the cluster's directory, its Flux
// Kustomization and its entry (gitops-commit's RemoveCluster). The kserve
// backend registration cluster-manager wrote for the cluster is
// model-manager's runtime state, no file of the repository: it is removed
// live, as in apply. A cluster that is not in the repository was landed in
// apply mode and is removed in apply mode. The guard is apply's: a cluster
// whose release cluster-manager did not create, or a Cluster without that
// release, was made by other means and is removed by them.
func (s *Service) commitDeleteCluster(ctx context.Context, dyn dynamic.Interface, cluster, hr *unstructured.Unstructured, in DeleteClusterInput, out *WriteResult, start time.Time) error {
	ns := out.Namespace
	switch {
	case hr != nil && !compose.OwnedBy(hr):
		return &ErrRefused{Reason: fmt.Sprintf("HelmRelease %s/%s %s: delete_cluster removes only a cluster create_cluster created — delete it the way it was made", ns, in.Name, ownerDescription(hr))}
	case hr == nil && cluster != nil:
		return &ErrRefused{Reason: fmt.Sprintf("cluster %s/%s has no HelmRelease %s/%s: it was not created by create_cluster — delete it the way it was made", ns, in.Name, ns, in.Name)}
	}
	place, _, err := clusterPlace(ctx, dyn, s.cfg.Installation, in.Organization, in.Name)
	if err != nil {
		return err
	}
	remote, gh, err := s.gitHubFor(ctx)
	if err != nil {
		return err
	}
	built, err := layout.RemoveCluster(ctx, remote, place)
	if err != nil {
		return clusterLayoutError(err)
	}
	if !built.Changed() {
		return &ErrRefused{Reason: fmt.Sprintf("cluster %s is not in %s (no %s on %s): it was landed in mode apply — remove it with mode apply", in.Name, place.Repository, place.KustomizationPath(), place.Branch)}
	}
	plan := &commitPlan{Plan: built.Plan, target: &CommitTarget{
		Repository: place.Repository.String(), Branch: place.Branch, Path: place.Directory().Path(),
		Kustomization: place.Owner.Namespace + "/" + place.Owner.Name, Prune: built.Prune,
	}, remote: remote}
	registered, err := backendsOf(ctx, dyn, s.cfg.ModelManagerNamespace, in.Name)
	if err != nil {
		return err
	}
	backends, err := liveObjects(ctx, dyn, backendRefs(s.cfg.ModelManagerNamespace, registered))
	if err != nil {
		return err
	}
	merge := manifest.Change{Prune: built.Prune}
	if merge.Prune {
		if merge.Remove, err = clusterRemovals(ctx, dyn, built.Kustomization); err != nil {
			return err
		}
	}
	if err := s.dryRunAsCaller(ctx, merge, nil, backends); err != nil {
		return err
	}
	if len(registered) > 0 {
		plans, err := planDeletes(ctx, dyn, backendRefs(s.cfg.ModelManagerNamespace, registered))
		if err != nil {
			return err
		}
		td := newTeardown(ctx, dyn, in.DryRun, out, s.budget(ctx, start, 0))
		if err := td.deleteAll(plans); err != nil {
			return err
		}
		td.finish()
	}
	if out.WithCluster, err = clusterReleases(ctx, dyn, ns, in.Name); err != nil {
		return err
	}
	title := fmt.Sprintf("feat(%s): remove workload cluster %s", in.Organization, in.Name)
	what := fmt.Sprintf("Removes the workload cluster `%s` from the organization `%s`: its Flux Kustomization `%s` and every file it applies", in.Name, in.Organization, built.Kustomization)
	res, err := plan.open(ctx, gh, "cluster-manager/remove-cluster-"+in.Name, title, commitBody(what, "delete_cluster", gh.Login, plan, nil), in.DryRun)
	if err != nil {
		return err
	}
	if built.Prune {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux prunes Kustomization %s: the merge removes the cluster's Kustomization %s, which removes the cluster's release, and its uninstall the cluster; then delete_cluster {organization: %s, name: %s, mode: apply} removes what the uninstall left", plan.target.Kustomization, built.Kustomization, in.Organization, in.Name))
	} else {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux does not prune Kustomization %s (spec.prune false): after the merge the cluster's Kustomization %s stays on the installation — delete_cluster {organization: %s, name: %s, mode: apply} deletes it, Flux then removes the cluster's release and its uninstall the cluster; the same call once more removes what the uninstall left", plan.target.Kustomization, built.Kustomization, in.Organization, in.Name))
	}
	out.Commit = res
	out.NextStep = commitNextStep(plan, res, in.DryRun, "the removal", gh.Login, "then the live step commit.liveSteps names")
	return nil
}
