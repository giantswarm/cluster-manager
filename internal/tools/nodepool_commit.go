package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/manifest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

// poolSecrets is what a pool's secret file holds.
const poolSecrets = "the pool's registry credentials"

// poolCommit is a node-pool write in commit mode: the releases go into the
// repository that owns the cluster as one pull request opened as the caller;
// the kserve backend registration — model-manager's runtime state on the
// installation, no object of the cluster's repository — is written live, as
// the caller, as in apply mode.
type poolCommit struct {
	loc    commitLocation
	remote GitHubRemote
	gh     *GitHubUserAccessToken
}

// newPoolCommit is the commit into loc, the cluster's repository, with the
// caller's GitHub authorization; both are resolved before anything is
// written.
func (s *Service) newPoolCommit(ctx context.Context, loc commitLocation) (*poolCommit, error) {
	remote, gh, err := s.gitHubFor(ctx)
	if err != nil {
		return nil, err
	}
	return &poolCommit{loc: loc, remote: remote, gh: gh}, nil
}

// poolWriteLocation is commitLocationFor for create_node_pool's write of
// pool: a Kustomization that substitutes from ConfigMaps or Secrets into the
// pool's files is refused too (substitutionRefusal). It reads only the
// installation, so CreateNodePool asks it before it fetches the person's
// GitHub grant.
func poolWriteLocation(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, pool string) (commitLocation, error) {
	loc, err := commitLocationFor(ctx, dyn, c)
	if err != nil {
		return loc, err
	}
	return loc, substitutionRefusal(loc.controller, fmt.Sprintf("the files of node pool %s of cluster %s/%s", pool, c.GetNamespace(), c.GetName()))
}

// fileOf is the file a release object lives in (releaseFiles' naming).
func (pc *poolCommit) fileOf(kind, name string) string {
	return pc.loc.directory().ObjectFile(kind, name)
}

// commitCreate lands create_node_pool's releases as the pull request: the
// pool's (and, where composed, the operator's and the slice's) files, the
// stale credentials file of a pool that no longer carries credentials
// removed, the backend document written live. loc is where poolWriteLocation
// put them.
func (s *Service) commitCreate(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, loc commitLocation, in CreateNodePoolInput, releases, live []*unstructured.Unstructured, out *WriteResult, start time.Time, warmup time.Duration) error {
	pc, err := s.newPoolCommit(ctx, loc)
	if err != nil {
		return err
	}
	files, err := releaseFiles(pc.loc.directory(), releases)
	if err != nil {
		return err
	}
	var remove []string
	secret := compose.ValuesSecretName(c.GetName(), in.Pool.Name)
	if stale := pc.fileOf("Secret", secret); files[stale] == nil {
		remove = append(remove, stale)
	}
	plan, err := planCommit(ctx, pc.remote, pc.loc, files, remove, poolSecrets)
	if err != nil {
		return err
	}
	merge := manifest.Change{Apply: fileObjects(releases), Prune: pc.loc.prune}
	if merge.Prune && len(remove) > 0 {
		if merge.Remove, err = liveObjects(ctx, dyn, []objectRef{{compose.SecretGVR, c.GetNamespace(), secret}}); err != nil {
			return err
		}
	}
	retired, err := sharedBackendsToRetire(ctx, dyn, c.GetName(), live)
	if err != nil {
		return err
	}
	if err := s.dryRunAsCaller(ctx, merge, live, retired); err != nil {
		return err
	}
	for _, obj := range releases {
		out.Manifests = append(out.Manifests, redacted(obj))
	}
	if err := applyAll(ctx, dyn, live, in.DryRun, out, s.budget(ctx, start, warmup)); err != nil {
		return err
	}
	title := fmt.Sprintf("feat(%s): add GPU node pool %s", c.GetName(), in.Pool.Name)
	body := pc.body(fmt.Sprintf("Adds the GPU node pool `%s` to the cluster `%s/%s`", in.Pool.Name, c.GetNamespace(), c.GetName()), "create_node_pool", plan, releases)
	res, err := plan.open(ctx, pc.gh, "cluster-manager/add-"+compose.ReleaseName(c.GetName(), in.Pool.Name), title, body, in.DryRun)
	if err != nil {
		return err
	}
	out.Commit = res
	out.NextStep = pc.nextStep(plan, res, in.DryRun, "the pool")
	return nil
}

// commitDelete opens delete_node_pool's removal pull request: the files of
// every release the live removal would delete (removalTargets), the backend
// document re-written or removed live. removesServingSlice says that the slice
// release is one of targets. A pool that is not in the repository was landed
// in apply mode and is removed in apply mode.
func (s *Service) commitDelete(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, in DeleteNodePoolInput, targets []objectRef, removesServingSlice bool, backend *applyPlan, out *WriteResult, start time.Time, warmup time.Duration) error {
	loc, err := commitLocationFor(ctx, dyn, c)
	if err != nil {
		return err
	}
	pc, err := s.newPoolCommit(ctx, loc)
	if err != nil {
		return err
	}
	release := compose.ReleaseName(c.GetName(), in.Name)
	poolFile := pc.fileOf("HelmRelease", release)
	if raw, err := readBase(ctx, pc.remote, pc.loc, poolFile); err != nil {
		return err
	} else if raw == nil {
		return &ErrRefused{Reason: fmt.Sprintf("node pool %s is not in %s (no %s on %s): it was landed in mode apply — remove it with mode apply", in.Name, pc.loc.Repository, poolFile, pc.loc.Branch)}
	}
	var remove []string
	var pruned, liveTargets []objectRef
	for _, t := range targets {
		switch t.gvr {
		case HelmReleaseGVR, compose.OCIRepositoryGVR:
			remove = append(remove, pc.fileOf("HelmRelease", t.name))
		case compose.SecretGVR:
			remove = append(remove, pc.fileOf("Secret", t.name))
		default:
			liveTargets = append(liveTargets, t)
			continue
		}
		pruned = append(pruned, t)
	}
	plan, err := planCommit(ctx, pc.remote, pc.loc, nil, dedupe(remove), poolSecrets)
	if err != nil {
		return err
	}
	merge := manifest.Change{Prune: pc.loc.prune}
	if merge.Prune {
		if merge.Remove, err = liveObjects(ctx, dyn, pruned); err != nil {
			return err
		}
	}
	liveDelete, err := liveObjects(ctx, dyn, liveTargets)
	if err != nil {
		return err
	}
	var liveApply []*unstructured.Unstructured
	if backend != nil {
		liveApply = append(liveApply, backend.obj)
		shared, err := sharedBackendToRetire(ctx, dyn, backend.obj.GetNamespace(), c.GetName(), backend.obj.GetName())
		if err != nil {
			return err
		}
		if shared != nil {
			liveDelete = append(liveDelete, shared)
		}
	}
	if err := s.dryRunAsCaller(ctx, merge, liveApply, liveDelete); err != nil {
		return err
	}
	if backend != nil {
		out.Backend = registration(backend.obj, "")
		if err := applyAll(ctx, dyn, []*unstructured.Unstructured{backend.obj}, in.DryRun, out, s.budget(ctx, start, warmup)); err != nil {
			return err
		}
		if err := retireSharedBackend(ctx, dyn, backend.obj.GetNamespace(), c.GetName(), backend.obj.GetName(), in.DryRun, out); err != nil {
			return err
		}
	}
	for _, t := range liveTargets {
		act, err := deleteIfOwned(ctx, dyn, t.gvr, t.ns, t.name, in.DryRun)
		if err != nil {
			return err
		}
		if act != nil {
			out.Objects = append(out.Objects, *act)
		}
	}
	summary := fmt.Sprintf("Removes the GPU node pool `%s` from the cluster `%s/%s`", in.Name, c.GetNamespace(), c.GetName())
	if out.LastPool {
		summary += ", the last one cluster-manager manages there"
	}
	operatorFile := pc.fileOf("HelmRelease", compose.OperatorReleaseName(c.GetName()))
	if slices.ContainsFunc(plan.Files, func(f layout.File) bool { return f.Path == operatorFile && f.Action == layout.Remove }) {
		summary += ", and the GPU operator"
	}
	if out.SliceKept != "" {
		summary += fmt.Sprintf(". HelmRelease `%s` carries another slice and stays", out.SliceKept)
	}
	title := fmt.Sprintf("feat(%s): remove GPU node pool %s", c.GetName(), in.Name)
	res, err := plan.open(ctx, pc.gh, "cluster-manager/remove-"+release, title, pc.body(summary, "delete_node_pool", plan, nil), in.DryRun)
	if err != nil {
		return err
	}
	if pc.loc.prune {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux prunes Kustomization %s: the merge removes the releases from the installation as Flux deletes them, without delete_node_pool's ordered teardown of the serving layer", pc.loc.kustomization))
	} else {
		teardown := ""
		if removesServingSlice {
			teardown = ", which tears the serving layer down in order and refuses while models are served unless force"
		}
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux does not prune Kustomization %s (spec.prune false): after the merge the releases stay on the installation — remove them with delete_node_pool {cluster: %s, name: %s, mode: apply}%s", pc.loc.kustomization, c.GetName(), in.Name, teardown))
	}
	out.Commit = res
	out.NextStep = pc.nextStep(plan, res, in.DryRun, "the removal")
	return nil
}

// body is the pull request's description: what it does, who asked through
// which tool, the files, and what lands them.
func (pc *poolCommit) body(what, tool string, plan *commitPlan, releases []*unstructured.Unstructured) string {
	return commitBody(what, tool, pc.gh.Login, plan, releases)
}

// commitBody is a commit-mode pull request's description: what it does, who
// asked through which tool, the releases, the files, and the Kustomization
// that lands them.
func commitBody(what, tool, login string, plan *commitPlan, releases []*unstructured.Unstructured) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s.\n\nOpened by @%s through cluster-manager (`%s`, mode commit).\n\n", what, login, tool)
	if len(releases) > 0 {
		b.WriteString("Releases:\n\n")
		for _, obj := range releases {
			if obj.GetKind() == "HelmRelease" {
				fmt.Fprintf(&b, "- `%s/%s` (chart %s %s)\n", obj.GetNamespace(), obj.GetName(), nestedString(obj, "spec", "chart", "spec", "chart"), chartVersionOf(releases, obj.GetName()))
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("Files:\n\n")
	for _, f := range plan.actions() {
		if f.Action != fileUnchanged {
			fmt.Fprintf(&b, "- %s `%s`\n", f.Action, f.Path)
		}
	}
	fmt.Fprintf(&b, "\nFlux Kustomization `%s` applies the change after the merge.\n", plan.target.Kustomization)
	return b.String()
}

// chartVersionOf is the chart version the OCIRepository of the release's
// name names (compose.ChartVersion).
func chartVersionOf(objs []*unstructured.Unstructured, name string) string {
	for _, obj := range objs {
		if obj.GetKind() == "OCIRepository" && obj.GetName() == name {
			return compose.ChartVersion(obj)
		}
	}
	return ""
}

// nextStep says what follows the commit.
func (pc *poolCommit) nextStep(plan *commitPlan, res *CommitResult, dryRun bool, what string) string {
	return commitNextStep(plan, res, dryRun, what, pc.gh.Login, fmt.Sprintf("Flux Kustomization %s applies it within its interval, and list_clusters shows the result", plan.target.Kustomization))
}

// commitNextStep says what follows a commit: nothing to commit, the run
// that opens the pull request, or the merge and then landed.
func commitNextStep(plan *commitPlan, res *CommitResult, dryRun bool, what, login, landed string) string {
	switch {
	case !plan.Changed():
		return fmt.Sprintf("%s already carries %s: nothing to commit", res.Repository, what)
	case dryRun:
		return dryRunNextStep(login, res)
	}
	return fmt.Sprintf("review and merge %s; %s", res.PullRequest, landed)
}

// dryRunNextStep is a commit-mode dry run's next step: the call again,
// without dryRun.
func dryRunNextStep(login string, res *CommitResult) string {
	return fmt.Sprintf("re-run without dryRun to open the pull request as %s in %s", login, res.Repository)
}

func dedupe(list []string) []string {
	seen := map[string]bool{}
	out := list[:0]
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// liveObjects reads the objects refs name, as the caller; one that is gone
// is left out.
func liveObjects(ctx context.Context, dyn dynamic.Interface, refs []objectRef) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, r := range refs {
		obj, err := getOptional(ctx, dyn, r.gvr, r.ns, r.name)
		if err != nil {
			return nil, err
		}
		if obj != nil {
			out = append(out, obj)
		}
	}
	return out, nil
}
