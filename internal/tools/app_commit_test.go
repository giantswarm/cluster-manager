package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

const (
	helloFile       = commitDir + "/wc1-hello.yaml"
	helloValuesFile = commitDir + "/wc1-hello-values-secret.enc.yaml"
	helloPullFile   = commitDir + "/wc1-hello-pull-secret.enc.yaml"
)

// appCommitLab is the commit lab (wc1 owned by the fleet's Kustomization
// acme-clusters-wc1, which does not prune) with the hello chart, and a
// service that offers commit mode against the fleet's fake remote.
func appCommitLab(t *testing.T, base map[string][]byte) (*lab, *forgetest.Remote, *Service) {
	t.Helper()
	if base == nil {
		base = map[string][]byte{}
	}
	base[".sops.yaml"] = sopsAge(t)
	l, fake := commitLab(t, base)
	return l, fake, l.service(Config{Installation: "gazelle"}, append(appOptions(t), withFake(fake))...)
}

// inFleet makes the fleet's Kustomization apply the objects of wc1-hello
// named by ids (namespace_name_group_Kind), besides wc1 itself.
func inFleet(t *testing.T, l *lab, objs ...[2]string) {
	t.Helper()
	ids := []string{"org-acme_wc1_helm.toolkit.fluxcd.io_HelmRelease"}
	for _, o := range objs {
		gvr := appGVRs[o[0]]
		labelFlux(t, l, gvr, "org-acme", o[1], "acme-clusters-wc1")
		ids = append(ids, "org-acme_"+o[1]+"_"+gvr.Group+"_"+o[0])
	}
	setInventory(t, l, "acme-clusters-wc1", ids...)
}

// noSecretsIn fails when any text carries a secret of the tests.
func noSecretsIn(t *testing.T, texts ...string) {
	t.Helper()
	for _, s := range texts {
		assert.NotContains(t, s, helloPassword)
		assert.NotContains(t, s, helloSecret)
	}
}

// TestDeployAppCommit: the deployment lands as files of wc1's
// cluster-manager directory in one pull request as the person; the Secrets
// are encrypted for the repository's recipients; nothing is written live;
// no secret appears in the answer, the pull request or a plain file.
func TestDeployAppCommit(t *testing.T) {
	l, fake, svc := appCommitLab(t, nil)
	in := hello(true)
	in.Mode = ModeCommit
	in.SecretValues = map[string]any{"apiKey": helloSecret}
	in.RegistryUsername, in.RegistryPassword = "reader", helloPassword

	dry, err := svc.DeployApp(asPerson(context.Background()), in)
	require.NoError(t, err)
	require.NotNil(t, dry.Commit)
	assert.Empty(t, fake.PullRequests(), "a dry run opens none")
	assert.Empty(t, dry.Objects)
	noSecrets(t, dry)
	var shown bool
	for _, f := range dry.Commit.Files {
		if f.Path == helloFile {
			shown = f.Content != ""
		}
		if f.Path == helloValuesFile || f.Path == helloPullFile {
			assert.Empty(t, f.Content, "a secret file's content is never shown")
		}
	}
	assert.True(t, shown, "the release's file is shown on a dry run")

	in.DryRun = false
	out, err := svc.DeployApp(asPerson(context.Background()), in)
	require.NoError(t, err)
	noSecrets(t, out)
	assert.Equal(t, secretInPullRequest, out.App.ValuesSecret)
	assert.Equal(t, secretInPullRequest, out.App.PullSecret)
	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	assert.Equal(t, "feat(wc1): deploy wc1-hello", prs[0].Title)
	assert.Equal(t, "cluster-manager/deploy-wc1-hello", prs[0].Head)
	assert.Contains(t, prs[0].Body, "Opened by @jane through cluster-manager (`deploy_app`, mode commit)")
	assert.Contains(t, prs[0].Body, "version `1.0.0`")

	files := fake.Files(fleet, prs[0].Head)
	release := string(files[helloFile])
	assert.Contains(t, release, "kind: OCIRepository")
	assert.Contains(t, release, "kind: HelmRelease")
	assert.NotContains(t, release, "ownerReferences", "no live UID in git")
	for _, p := range []string{helloValuesFile, helloPullFile} {
		assert.Contains(t, string(files[p]), "ENC[AES256_GCM", p)
	}
	noSecretsIn(t, prs[0].Body, release, string(files[helloValuesFile]), string(files[helloPullFile]))
	resources, err := layout.Resources(files[commitDir+"/kustomization.yaml"])
	require.NoError(t, err)
	assert.Equal(t, []string{"wc1-hello-pull-secret.enc.yaml", "wc1-hello-values-secret.enc.yaml", "wc1-hello.yaml"}, resources)

	_, err = l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").Get(context.Background(), helloRelease, metav1.GetOptions{})
	assert.Error(t, err, "nothing lands live: Flux applies the merge")
}

// TestDeployAppCommitEditsItsFile: a release applied from cluster-manager's
// directory is edited there; one applied from elsewhere, or from git but
// not that file, is refused.
func TestDeployAppCommitEditsItsFile(t *testing.T) {
	setup := func(t *testing.T, base map[string][]byte) (*lab, *forgetest.Remote, *Service) {
		l, fake, svc := appCommitLab(t, base)
		_, err := svc.DeployApp(context.Background(), hello(false))
		require.NoError(t, err)
		return l, fake, svc
	}
	edit := hello(false)
	edit.Mode, edit.Update = ModeCommit, true
	edit.Values = map[string]any{"replicas": int64(3)}

	t.Run("in its file", func(t *testing.T) {
		l, fake, svc := setup(t, map[string][]byte{helloFile: []byte("# landed before\n")})
		inFleet(t, l, [2]string{"HelmRelease", helloRelease}, [2]string{"OCIRepository", helloRelease})
		out, err := svc.DeployApp(asPerson(context.Background()), edit)
		require.NoError(t, err)
		prs := fake.PullRequests()
		require.Len(t, prs, 1)
		assert.Equal(t, "feat(wc1): update app deployment wc1-hello", prs[0].Title)
		actions := map[string]string{}
		for _, f := range out.Commit.Files {
			actions[f.Path] = f.Action
		}
		assert.Equal(t, fileUpdate, actions[helloFile])
	})
	t.Run("live: commit puts it into git", func(t *testing.T) {
		_, fake, svc := setup(t, nil)
		_, err := svc.DeployApp(asPerson(context.Background()), edit)
		require.NoError(t, err)
		require.Len(t, fake.PullRequests(), 1)
	})
	t.Run("from git, not from its file", func(t *testing.T) {
		l, _, svc := setup(t, nil)
		inFleet(t, l, [2]string{"HelmRelease", helloRelease})
		_, err := svc.DeployApp(asPerson(context.Background()), edit)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is applied from git, but not from "+helloFile)
	})
	t.Run("from another Kustomization", func(t *testing.T) {
		l, _, svc := setup(t, nil)
		labelFlux(t, l, HelmReleaseGVR, "org-acme", helloRelease, "elsewhere")
		_, err := l.installation.Resource(KustomizationGVR).Namespace("default").Create(context.Background(), kustomizationListing("elsewhere", "org-acme_wc1-hello_helm.toolkit.fluxcd.io_HelmRelease"), metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = svc.DeployApp(asPerson(context.Background()), edit)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "applied from git by Flux Kustomization default/elsewhere, not by default/acme-clusters-wc1")
	})
}

// TestDeployAppCommitRefusals: a release file the base carries without a
// live release, and a foreign Secret of the deployment's name.
func TestDeployAppCommitRefusals(t *testing.T) {
	t.Run("file without a release", func(t *testing.T) {
		_, fake, svc := appCommitLab(t, map[string][]byte{helloFile: []byte("# merged, not applied yet\n")})
		in := hello(false)
		in.Mode = ModeCommit
		_, err := svc.DeployApp(asPerson(context.Background()), in)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already carries "+helloFile)
		assert.Empty(t, fake.PullRequests())
	})
	t.Run("foreign Secret", func(t *testing.T) {
		l, fake, svc := appCommitLab(t, nil)
		putApp(t, l, map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": helloRelease + "-values", "namespace": "org-acme"}})
		in := hello(false)
		in.Mode = ModeCommit
		in.SecretValues = map[string]any{"apiKey": "s-key"}
		_, err := svc.DeployApp(asPerson(context.Background()), in)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "never overwrites it")
		assert.Empty(t, fake.PullRequests())
	})
	t.Run("no grant", func(t *testing.T) {
		_, _, svc := appCommitLab(t, nil)
		in := hello(false)
		in.Mode = ModeCommit
		_, err := svc.DeployApp(context.Background(), in)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "carries none")
	})
}

// TestDeleteAppCommit: the removal pull request takes the release's file
// and its secret file; the Kustomization does not prune, so the answer says
// how the objects go after the merge; a Secret only on the installation is
// kept and named.
func TestDeleteAppCommit(t *testing.T) {
	l, fake, svc := appCommitLab(t, map[string][]byte{helloFile: []byte("# landed\n"), helloPullFile: []byte("# encrypted\n")})
	in := hello(false)
	in.SecretValues = map[string]any{"apiKey": "s-key"}
	in.RegistryUsername, in.RegistryPassword = "reader", helloPassword
	_, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)
	inFleet(t, l, [2]string{"HelmRelease", helloRelease}, [2]string{"OCIRepository", helloRelease}, [2]string{"Secret", helloRelease + "-pull"})

	out, err := svc.DeleteApp(asPerson(context.Background()), DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeCommit})
	require.NoError(t, err)
	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	assert.Equal(t, "feat(wc1): remove app deployment wc1-hello", prs[0].Title)
	removed := map[string]bool{}
	for _, f := range out.Commit.Files {
		if f.Action == fileRemove {
			removed[f.Path] = true
		}
	}
	assert.Equal(t, map[string]bool{helloFile: true, helloPullFile: true}, removed)
	assert.Equal(t, secretInPullRequest, out.App.PullSecret)
	assert.Equal(t, secretKept, out.App.ValuesSecret, "only on the installation")
	require.Len(t, out.Warnings, 1)
	assert.Contains(t, out.Warnings[0], "wc1-hello-values is on the installation only")
	require.Len(t, out.Commit.LiveSteps, 1)
	assert.Contains(t, out.Commit.LiveSteps[0], "does not prune")
	getApp(t, l, "HelmRelease", helloRelease)
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	noSecretsIn(t, string(raw), prs[0].Body)
}

// TestDeleteAppCommitRefusesALiveRelease: a release landed in mode apply is
// not in the repository, and is deleted in mode apply.
func TestDeleteAppCommitRefusesALiveRelease(t *testing.T) {
	_, fake, svc := appCommitLab(t, nil)
	_, err := svc.DeployApp(context.Background(), hello(false))
	require.NoError(t, err)
	_, err = svc.DeleteApp(asPerson(context.Background()), DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeCommit})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "landed in mode apply")
	assert.Empty(t, fake.PullRequests())
}

// TestListAppDeploymentsModes: a live release is edited in either mode
// where commit is offered, one from cluster-manager's Kustomization only
// in commit, and without commit mode a live one in apply only.
func TestListAppDeploymentsModes(t *testing.T) {
	l, _, svc := appCommitLab(t, nil)
	_, err := svc.DeployApp(context.Background(), hello(false))
	require.NoError(t, err)
	out, err := svc.ListAppDeployments(context.Background(), "wc1", "")
	require.NoError(t, err)
	require.Len(t, out.Deployments, 1)
	assert.Equal(t, []string{ModeApply, ModeCommit}, out.Deployments[0].Modes)

	inFleet(t, l, [2]string{"HelmRelease", helloRelease})
	out, err = svc.ListAppDeployments(context.Background(), "wc1", "")
	require.NoError(t, err)
	assert.Equal(t, []string{ModeCommit}, out.Deployments[0].Modes)
	assert.True(t, out.Deployments[0].Editable)

	applyOnly := l.service(Config{Installation: "gazelle"}, appOptions(t)...)
	out, err = applyOnly.ListAppDeployments(context.Background(), "wc1", "")
	require.NoError(t, err)
	assert.False(t, out.Deployments[0].Editable)
	assert.Contains(t, out.Deployments[0].Reason, "change it in the git repository")
	assert.Equal(t, compose.UpgradeNone, out.Deployments[0].Policy)
}

// kustomizationListing is a Kustomization default/name that lists ids in
// its inventory.
func kustomizationListing(name string, ids ...string) *unstructured.Unstructured {
	entries := []any{}
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v2"})
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": name, "namespace": "default"},
		"spec":     map[string]any{"path": "./apps", "prune": true},
		"status":   map[string]any{"inventory": map[string]any{"entries": entries}},
	}}
}

// TestDeleteAppCommitRemovesWhatTheBaseCarries: the files to remove come
// from the base, not from what Flux applied: a release merged into git and
// not applied yet loses its file and its secret file.
func TestDeleteAppCommitRemovesWhatTheBaseCarries(t *testing.T) {
	_, fake, svc := appCommitLab(t, map[string][]byte{helloFile: []byte("# merged\n"), helloValuesFile: []byte("# encrypted\n")})
	in := hello(false)
	in.SecretValues = map[string]any{"apiKey": "s-key"}
	_, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)

	out, err := svc.DeleteApp(asPerson(context.Background()), DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeCommit})
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1, "something to commit")
	removed := map[string]bool{}
	for _, f := range out.Commit.Files {
		if f.Action == fileRemove {
			removed[f.Path] = true
		}
	}
	assert.Equal(t, map[string]bool{helloFile: true, helloValuesFile: true}, removed)
	assert.Equal(t, secretInPullRequest, out.App.ValuesSecret)
	assert.Empty(t, out.Warnings)
}

// TestDeployAppCommitRefusesASecondCopy: an object of the deployment the
// Kustomization applies from another file than its own is refused: a second
// copy would break the Kustomization's build.
func TestDeployAppCommitRefusesASecondCopy(t *testing.T) {
	l, fake, svc := appCommitLab(t, nil)
	in := hello(false)
	in.RegistryUsername, in.RegistryPassword = "reader", helloPassword
	_, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)
	inFleet(t, l, [2]string{"Secret", helloRelease + "-pull"})

	edit := in
	edit.Mode, edit.Update = ModeCommit, true
	_, err = svc.DeployApp(asPerson(context.Background()), edit)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Secret org-acme/wc1-hello-pull is applied from git, but not from "+helloPullFile)
	assert.Empty(t, fake.PullRequests())
}

// TestDeployAppCommitKeepsTheFilesMetadata: an edit keeps the labels and
// annotations the release's file carries beyond the rendered objects.
func TestDeployAppCommitKeepsTheFilesMetadata(t *testing.T) {
	landed := "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: wc1-hello\n  namespace: org-acme\n  annotations:\n    kustomize.toolkit.fluxcd.io/prune: disabled\n  labels:\n    team: blue\n"
	l, fake, svc := appCommitLab(t, map[string][]byte{helloFile: []byte(landed)})
	_, err := svc.DeployApp(context.Background(), hello(false))
	require.NoError(t, err)
	inFleet(t, l, [2]string{"HelmRelease", helloRelease}, [2]string{"OCIRepository", helloRelease})

	edit := hello(false)
	edit.Mode, edit.Update = ModeCommit, true
	edit.Values = map[string]any{"replicas": int64(3)}
	_, err = svc.DeployApp(asPerson(context.Background()), edit)
	require.NoError(t, err)
	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	release := string(fake.Files(fleet, prs[0].Head)[helloFile])
	assert.Contains(t, release, "kustomize.toolkit.fluxcd.io/prune: disabled")
	assert.Contains(t, release, "team: blue")
	assert.Contains(t, release, compose.LabelDeployment+": wc1-hello", "the rendered labels too")
}
