package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/giantswarm/gitops-commit/manifest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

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

// newPoolCommit resolves the cluster's repository and the caller's GitHub
// authorization, both before anything is written.
func (s *Service) newPoolCommit(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured) (*poolCommit, error) {
	loc, err := commitLocationFor(ctx, dyn, c)
	if err != nil {
		return nil, err
	}
	remote, gh, err := s.gitHubFor(ctx)
	if err != nil {
		return nil, err
	}
	return &poolCommit{loc: loc, remote: remote, gh: gh}, nil
}

// fileOf is the file a release object lives in (releaseFiles' naming).
func (pc *poolCommit) fileOf(kind, name string) string {
	return pc.loc.directory().ObjectFile(kind, name)
}

// commitCreate lands create_node_pool's releases as the pull request: the
// pool's (and, where composed, the operator's and the slice's) files, the
// stale credentials file of a pool that no longer carries credentials
// removed. The backend document is written live once the pull request is
// open, and the shared document it replaces retired; a live failure closes
// the pull request.
func (s *Service) commitCreate(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, in CreateNodePoolInput, releases, backends []*unstructured.Unstructured, out *WriteResult, start time.Time, warmup time.Duration) error {
	pc, err := s.newPoolCommit(ctx, dyn, c)
	if err != nil {
		return err
	}
	files, err := releaseFiles(pc.loc.directory(), releases)
	if err != nil {
		return err
	}
	var remove []string
	var pruned []objectRef
	secret := compose.ValuesSecretName(c.GetName(), in.Pool.Name)
	if stale := pc.fileOf("Secret", secret); files[stale] == nil {
		remove = append(remove, stale)
		pruned = append(pruned, objectRef{compose.SecretGVR, c.GetNamespace(), secret})
	}
	plan, err := planCommit(ctx, pc.remote, pc.loc, files, remove)
	if err != nil {
		return err
	}
	merge := manifest.Change{Apply: fileObjects(releases), Prune: pc.loc.prune}
	if merge.Prune {
		if merge.Remove, err = liveObjects(ctx, dyn, pruned); err != nil {
			return err
		}
	}
	live, err := planBackendWrites(ctx, dyn, c.GetName(), backends)
	if err != nil {
		return err
	}
	if err := s.dryRunAsCaller(ctx, merge, live); err != nil {
		return err
	}
	for _, obj := range releases {
		out.Manifests = append(out.Manifests, redacted(obj))
	}
	title := fmt.Sprintf("feat(%s): add GPU node pool %s", c.GetName(), in.Pool.Name)
	body := pc.body(fmt.Sprintf("Adds the GPU node pool `%s` to the cluster `%s/%s`", in.Pool.Name, c.GetNamespace(), c.GetName()), "create_node_pool", plan, releases)
	res, err := plan.open(ctx, pc.gh, "cluster-manager/add-"+compose.ReleaseName(c.GetName(), in.Pool.Name), title, body, in.DryRun)
	if err != nil {
		return err
	}
	out.Commit = res
	out.NextStep = pc.nextStep(plan, res, in.DryRun, "the pool")
	if err := live.make(ctx, dyn, in.DryRun, out, s.budget(ctx, start, warmup)); err != nil {
		return plan.closeOnLiveFailure(ctx, out, err)
	}
	return nil
}

// planBackendWrites plans the live writes of the cluster's backend
// documents: each written, then the shared document each replaces retired
// (sharedBackendToRetire), once. Every refusal comes here, before any write.
func planBackendWrites(ctx context.Context, dyn dynamic.Interface, cluster string, backends []*unstructured.Unstructured) (liveWrites, error) {
	var w liveWrites
	for _, doc := range backends {
		p, err := planApply(ctx, dyn, doc)
		if err != nil {
			return liveWrites{}, err
		}
		w.apply = append(w.apply, p)
	}
	retired, err := sharedBackendsToRetire(ctx, dyn, cluster, backends)
	if err != nil {
		return liveWrites{}, err
	}
	for _, cm := range retired {
		w.delete = append(w.delete, deletePlan{res: dyn.Resource(compose.ConfigMapGVR).Namespace(cm.GetNamespace()), act: actionOf(cm)})
	}
	return w, nil
}

// commitDelete opens delete_node_pool's removal pull request: the files of
// every release the live removal would delete (removalTargets). Once it is
// open, the backend document is re-written live, the shared document it
// replaces retired and the other live targets deleted; a live failure
// closes the pull request. A pool that is not in the repository was landed
// in apply mode and is removed in apply mode.
func (s *Service) commitDelete(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, in DeleteNodePoolInput, targets []objectRef, backend *applyPlan, last bool, out *WriteResult, start time.Time, warmup time.Duration) error {
	pc, err := s.newPoolCommit(ctx, dyn, c)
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
	plan, err := planCommit(ctx, pc.remote, pc.loc, nil, dedupe(remove))
	if err != nil {
		return err
	}
	var live liveWrites
	if backend != nil {
		live.apply = append(live.apply, *backend)
		shared, err := sharedBackendToRetire(ctx, dyn, backend.obj.GetNamespace(), c.GetName(), backend.obj.GetName())
		if err != nil {
			return err
		}
		if shared != nil {
			live.delete = append(live.delete, deletePlan{res: dyn.Resource(compose.ConfigMapGVR).Namespace(shared.GetNamespace()), act: actionOf(shared)})
		}
	}
	deletes, err := planDeletes(ctx, dyn, liveTargets)
	if err != nil {
		return err
	}
	live.delete = append(live.delete, deletes...)
	merge := manifest.Change{Prune: pc.loc.prune}
	if merge.Prune {
		if merge.Remove, err = liveObjects(ctx, dyn, pruned); err != nil {
			return err
		}
	}
	if err := s.dryRunAsCaller(ctx, merge, live); err != nil {
		return err
	}
	what := fmt.Sprintf("Removes the GPU node pool `%s` from the cluster `%s/%s`", in.Name, c.GetNamespace(), c.GetName())
	if last {
		what += ", its last pool: the GPU operator and the serving layer cluster-manager composed go with it"
	}
	title := fmt.Sprintf("feat(%s): remove GPU node pool %s", c.GetName(), in.Name)
	res, err := plan.open(ctx, pc.gh, "cluster-manager/remove-"+release, title, pc.body(what, "delete_node_pool", plan, nil), in.DryRun)
	if err != nil {
		return err
	}
	if pc.loc.prune {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux prunes Kustomization %s: the merge removes the releases from the installation as Flux deletes them, without delete_node_pool's ordered teardown of the serving layer", pc.loc.kustomization))
	} else {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux does not prune Kustomization %s (spec.prune false): after the merge the releases stay on the installation — remove them with delete_node_pool {cluster: %s, name: %s, mode: apply}, which tears the serving layer down in order", pc.loc.kustomization, c.GetName(), in.Name))
	}
	out.Commit = res
	out.NextStep = pc.nextStep(plan, res, in.DryRun, "the removal")
	if backend != nil {
		out.Backend = registration(backend.obj, "")
	}
	if err := live.make(ctx, dyn, in.DryRun, out, s.budget(ctx, start, warmup)); err != nil {
		return plan.closeOnLiveFailure(ctx, out, err)
	}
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
		return fmt.Sprintf("re-run without dryRun to open the pull request as %s in %s", login, res.Repository)
	}
	return fmt.Sprintf("review and merge %s; %s", res.PullRequest, landed)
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
