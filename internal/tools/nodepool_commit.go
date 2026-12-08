package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
func (s *Service) commitCreate(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, in CreateNodePoolInput, releases, live []*unstructured.Unstructured, out *WriteResult, start time.Time, warmup time.Duration) error {
	pc, err := s.newPoolCommit(ctx, dyn, c)
	if err != nil {
		return err
	}
	files, err := releaseFiles(pc.loc.directory(), releases)
	if err != nil {
		return err
	}
	var remove []string
	var deletes []objectRef
	secret := compose.ValuesSecretName(c.GetName(), in.Pool.Name)
	if stale := pc.fileOf("Secret", secret); files[stale] == nil {
		remove = append(remove, stale)
		if pc.loc.prune {
			deletes = append(deletes, objectRef{compose.SecretGVR, c.GetNamespace(), secret})
		}
	}
	plan, err := planCommit(ctx, pc.remote, pc.loc, files, remove)
	if err != nil {
		return err
	}
	removed, err := liveObjects(ctx, dyn, deletes)
	if err != nil {
		return err
	}
	retired, err := sharedBackendsToRetire(ctx, dyn, c.GetName(), live)
	if err != nil {
		return err
	}
	if err := s.dryRunAsCaller(ctx, append(fileObjects(releases), live...), append(removed, retired...)); err != nil {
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
	if err := applyAll(ctx, dyn, live, in.DryRun, out, s.budget(ctx, start, warmup)); err != nil {
		return plan.undo(ctx, out, err)
	}
	if err := retireSharedBackends(ctx, dyn, c.GetName(), live, in.DryRun, out); err != nil {
		return plan.undo(ctx, out, err)
	}
	return nil
}

// commitDelete opens delete_node_pool's removal pull request: the files of
// every release the live removal would delete (removalTargets). Once it is
// open, the backend document is re-written or removed live and the other
// live targets deleted; a live failure closes the pull request. A pool that
// is not in the repository was landed in apply mode and is removed in apply
// mode.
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
	var deletes, liveTargets []objectRef
	for _, t := range targets {
		switch t.gvr {
		case HelmReleaseGVR, compose.OCIRepositoryGVR:
			remove = append(remove, pc.fileOf("HelmRelease", t.name))
		case compose.SecretGVR:
			remove = append(remove, pc.fileOf("Secret", t.name))
		default:
			liveTargets = append(liveTargets, t)
			deletes = append(deletes, t)
			continue
		}
		if pc.loc.prune {
			deletes = append(deletes, t)
		}
	}
	plan, err := planCommit(ctx, pc.remote, pc.loc, nil, dedupe(remove))
	if err != nil {
		return err
	}
	removed, err := liveObjects(ctx, dyn, deletes)
	if err != nil {
		return err
	}
	var write []*unstructured.Unstructured
	if backend != nil {
		write = append(write, backend.obj)
		shared, err := sharedBackendToRetire(ctx, dyn, backend.obj.GetNamespace(), c.GetName(), backend.obj.GetName())
		if err != nil {
			return err
		}
		if shared != nil {
			removed = append(removed, shared)
		}
	}
	if err := s.dryRunAsCaller(ctx, write, removed); err != nil {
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
	if err := s.deletePoolLive(ctx, dyn, c, backend, liveTargets, in.DryRun, out, s.budget(ctx, start, warmup)); err != nil {
		return plan.undo(ctx, out, err)
	}
	return nil
}

// deletePoolLive makes delete_node_pool's live writes in commit mode: the
// backend document re-written or removed, the shared document it replaces
// retired, and the live targets deleted.
func (s *Service) deletePoolLive(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, backend *applyPlan, liveTargets []objectRef, dryRun bool, out *WriteResult, budget time.Time) error {
	if backend != nil {
		out.Backend = registration(backend.obj, "")
		if err := applyAll(ctx, dyn, []*unstructured.Unstructured{backend.obj}, dryRun, out, budget); err != nil {
			return err
		}
		if err := retireSharedBackend(ctx, dyn, backend.obj.GetNamespace(), c.GetName(), backend.obj.GetName(), dryRun, out); err != nil {
			return err
		}
	}
	for _, t := range liveTargets {
		act, err := deleteIfOwned(ctx, dyn, t.gvr, t.ns, t.name, dryRun)
		if err != nil {
			return err
		}
		if act != nil {
			out.Objects = append(out.Objects, *act)
		}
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
		obj, err := dyn.Resource(r.gvr).Namespace(r.ns).Get(ctx, r.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get %s %s/%s: %w", r.gvr.Resource, r.ns, r.name, err)
		}
		out = append(out, obj)
	}
	return out, nil
}
