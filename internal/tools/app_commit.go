package tools

import (
	"context"
	"fmt"

	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/manifest"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

// kindSecret is a Secret's kind.
const kindSecret = "Secret"

// appSecrets is what an app deployment's secret files hold.
const appSecrets = "the app deployment's secret values or registry credential"

// secretInPullRequest is a Secret of an app deployment whose file the pull
// request writes or removes.
const secretInPullRequest = "pull-request"

// appWriteLocation is commitLocationFor for deploy_app's write of release:
// a Kustomization that substitutes from ConfigMaps or Secrets into the
// deployment's files is refused too (substitutionRefusal). It reads only the
// installation, so DeployApp asks it before it fetches the person's GitHub
// grant.
func appWriteLocation(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, release string) (commitLocation, error) {
	loc, err := commitLocationFor(ctx, dyn, c)
	if err != nil {
		return loc, err
	}
	return loc, substitutionRefusal(loc.controller, fmt.Sprintf("the files of app deployment %s of cluster %s/%s", release, c.GetNamespace(), c.GetName()))
}

// commitApp lands deploy_app's objects as one pull request, opened as the
// caller, in the repository that owns the cluster: the OCIRepository and
// HelmRelease in the release's file of cluster-manager's directory, each
// Secret in a file of its own encrypted for the repository's age
// recipients. An object of the deployment that exists must be its own
// (appOwnership) and, when Flux applies it from git, from that same
// Kustomization: a release applied from elsewhere is edited where it is.
func (s *Service) commitApp(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, loc commitLocation, objs []*unstructured.Unstructured, edit *appEdit, spec compose.AppDeploymentSpec, in DeployAppInput, out *WriteResult) error {
	remote, gh, err := s.gitHubFor(ctx)
	if err != nil {
		return err
	}
	ns, name := c.GetNamespace(), spec.Name
	dir := loc.directory()
	releaseFile := dir.ObjectFile("HelmRelease", name)
	inBase, err := readBase(ctx, remote, loc, releaseFile)
	if err != nil {
		return err
	}
	if edit == nil && inBase != nil {
		return &ErrRefused{Reason: fmt.Sprintf("%s already carries %s on %s, though the installation has no HelmRelease %s/%s yet: pass update: true once Flux has applied it, or choose another release name", loc.Repository, releaseFile, loc.Branch, ns, name)}
	}
	owns := appOwnership(name, edit)
	for _, obj := range objs {
		gvr, err := refGVR(obj.GetAPIVersion(), obj.GetKind())
		if err != nil {
			return err
		}
		existing, err := getOptional(ctx, dyn, gvr, ns, obj.GetName())
		if err != nil {
			return err
		}
		if existing == nil {
			continue
		}
		if err := owns(obj, existing); err != nil {
			return err
		}
		ks, err := inGit(ctx, dyn, existing)
		if err != nil {
			return err
		}
		switch {
		case ks != "" && ks != loc.kustomization:
			return &ErrRefused{Reason: fmt.Sprintf("%s %s/%s is applied from git by Flux Kustomization %s, not by %s, which lands cluster-manager's directory of the cluster: change it where it is", obj.GetKind(), ns, obj.GetName(), ks, loc.kustomization)}
		case ks != "" && obj.GetKind() == "HelmRelease" && inBase == nil:
			return &ErrRefused{Reason: fmt.Sprintf("HelmRelease %s/%s is applied from git, but not from %s on %s: cluster-manager edits only the files of its own directory — change it where it is", ns, name, releaseFile, loc.Branch)}
		}
	}

	files, err := releaseFiles(dir, objs)
	if err != nil {
		return err
	}
	// A Secret rendered is one the caller gave anew: its file replaces the
	// one in the base. A kept Secret is not rendered, and its file stays.
	var replace []string
	for _, obj := range objs {
		if obj.GetKind() == kindSecret {
			replace = append(replace, dir.ObjectFile(kindSecret, obj.GetName()))
		}
	}
	plan, err := planCommit(ctx, remote, loc, files, nil, appSecrets, layout.ReplaceSecrets(replace...))
	if err != nil {
		return err
	}
	if err := s.dryRunAsCaller(ctx, manifest.Change{Apply: fileObjects(objs), Prune: loc.prune}, nil, nil); err != nil {
		return err
	}
	for _, obj := range objs {
		out.Manifests = append(out.Manifests, redacted(obj))
	}
	for _, kept := range []struct {
		keep bool
		name string
	}{{spec.KeepValuesSecret, compose.AppValuesSecretName(name)}, {spec.KeepPullSecret, compose.AppPullSecretName(name)}} {
		if !kept.keep {
			continue
		}
		raw, err := readBase(ctx, remote, loc, dir.ObjectFile(kindSecret, kept.name))
		if err != nil {
			return err
		}
		if raw == nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("Secret %s/%s stays on the installation and is not in git: give the secret values or the registry credential again to commit it", ns, kept.name))
		}
	}
	if out.App.ValuesSecret == secretWritten {
		out.App.ValuesSecret = secretInPullRequest
	}
	if out.App.PullSecret == secretWritten {
		out.App.PullSecret = secretInPullRequest
	}

	title := fmt.Sprintf("feat(%s): deploy %s", c.GetName(), name)
	what := fmt.Sprintf("Deploys the chart `%s` as the app deployment `%s/%s` into the namespace `%s` of the cluster `%s`", spec.Chart, ns, name, spec.TargetNamespace, c.GetName())
	if edit != nil {
		title = fmt.Sprintf("feat(%s): update app deployment %s", c.GetName(), name)
		what = fmt.Sprintf("Updates the app deployment `%s/%s` (chart `%s`) of the cluster `%s`", ns, name, spec.Chart, c.GetName())
	}
	what += fmt.Sprintf(", %s", versionText(out.App))
	res, err := plan.open(ctx, gh, "cluster-manager/deploy-"+name, title, commitBody(what, "deploy_app", gh.Login, plan, nil), in.DryRun)
	if err != nil {
		return err
	}
	out.Commit = res
	out.NextStep = commitNextStep(plan, res, in.DryRun, "the deployment", gh.Login, fmt.Sprintf("Flux Kustomization %s applies it within its interval, and list_app_deployments shows it", loc.kustomization))
	return nil
}

// versionText is the version a pull request's description names: the
// pinned tag, or the range and what it resolves to now.
func versionText(info *AppDeploymentInfo) string {
	if info.Tag != "" {
		return "version `" + info.Tag + "`"
	}
	return fmt.Sprintf("versions `%s` (now `%s`)", info.Semver, info.Resolves)
}

// commitDeleteApp opens delete_app_deployment's removal pull request: the
// release's file and the deployment's secret files. The release must be in
// cluster-manager's directory of the repository that owns the cluster; one
// landed in mode apply is deleted in mode apply. A Secret of the deployment
// that only lives on the installation is kept, and the answer says so.
func (s *Service) commitDeleteApp(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, name string, targets []appTarget, inGitOf map[*unstructured.Unstructured]string, out *WriteResult, dryRun bool) error {
	loc, err := commitLocationFor(ctx, dyn, c)
	if err != nil {
		return err
	}
	remote, gh, err := s.gitHubFor(ctx)
	if err != nil {
		return err
	}
	ns := c.GetNamespace()
	dir := loc.directory()
	releaseFile := dir.ObjectFile("HelmRelease", name)
	if raw, err := readBase(ctx, remote, loc, releaseFile); err != nil {
		return err
	} else if raw == nil {
		return &ErrRefused{Reason: fmt.Sprintf("app deployment %s is not in %s (no %s on %s): it was landed in mode apply — delete it with mode apply", name, loc.Repository, releaseFile, loc.Branch)}
	}
	var remove []string
	var pruned []*unstructured.Unstructured
	for _, t := range targets {
		ks := inGitOf[t.obj]
		if ks == "" {
			// Only on the installation: the merge does not remove it.
			if t.obj.GetKind() == kindSecret {
				out.Warnings = append(out.Warnings, fmt.Sprintf("Secret %s/%s is on the installation only, not in git: once the release is gone, delete_app_deployment in mode apply deletes it", ns, t.obj.GetName()))
				setSecretStatus(out.App, name, t.obj.GetName(), secretKept)
			}
			continue
		}
		if ks != loc.kustomization {
			return &ErrRefused{Reason: fmt.Sprintf("%s %s/%s is applied from git by Flux Kustomization %s, not by %s, which lands cluster-manager's directory of the cluster: remove it where it is", t.obj.GetKind(), ns, t.obj.GetName(), ks, loc.kustomization)}
		}
		if t.obj.GetKind() == kindSecret {
			remove = append(remove, dir.ObjectFile(kindSecret, t.obj.GetName()))
			setSecretStatus(out.App, name, t.obj.GetName(), secretInPullRequest)
		} else {
			remove = append(remove, releaseFile)
		}
		pruned = append(pruned, t.obj)
	}
	plan, err := planCommit(ctx, remote, loc, nil, dedupe(remove), appSecrets)
	if err != nil {
		return err
	}
	merge := manifest.Change{Prune: loc.prune}
	if merge.Prune {
		merge.Remove = pruned
	}
	if err := s.dryRunAsCaller(ctx, merge, nil, nil); err != nil {
		return err
	}
	title := fmt.Sprintf("feat(%s): remove app deployment %s", c.GetName(), name)
	what := fmt.Sprintf("Removes the app deployment `%s/%s` from the cluster `%s`: helm-controller uninstalls its chart from the namespace `%s`", ns, name, c.GetName(), out.App.TargetNamespace)
	res, err := plan.open(ctx, gh, "cluster-manager/remove-"+name, title, commitBody(what, "delete_app_deployment", gh.Login, plan, nil), dryRun)
	if err != nil {
		return err
	}
	if loc.prune {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux prunes Kustomization %s: the merge deletes the HelmRelease, and helm-controller uninstalls the chart from the cluster", loc.kustomization))
	} else {
		res.LiveSteps = append(res.LiveSteps, fmt.Sprintf("Flux does not prune Kustomization %s (spec.prune false): after the merge the objects stay on the installation and the app keeps running — delete them with delete_app_deployment {cluster: %s, name: %s, mode: apply}", loc.kustomization, c.GetName(), name))
	}
	out.Commit = res
	out.NextStep = commitNextStep(plan, res, dryRun, "the removal", gh.Login, fmt.Sprintf("Flux Kustomization %s applies it within its interval, and list_app_deployments shows the release until the uninstall is done", loc.kustomization))
	return nil
}

// setSecretStatus records what happens to the deployment's Secret secret.
func setSecretStatus(info *AppDeploymentInfo, release, secret, status string) {
	switch secret {
	case compose.AppValuesSecretName(release):
		info.ValuesSecret = status
	case compose.AppPullSecretName(release):
		info.PullSecret = status
	}
}
