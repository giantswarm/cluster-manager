package tools

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// watchRealWrites clears the actions on the lab's installation and workload
// clusters, and returns the writes done on them since that are not a
// server-side dry run: "<verb> <resource>".
func watchRealWrites(t *testing.T, l *lab) func() []string {
	t.Helper()
	fakes := []dynamic.Interface{l.installation}
	for _, target := range l.targets {
		fakes = append(fakes, target)
	}
	for _, dyn := range fakes {
		fake, ok := dyn.(*dynamicfake.FakeDynamicClient)
		require.True(t, ok)
		fake.ClearActions()
	}
	return func() []string {
		var out []string
		for _, dyn := range fakes {
			for _, a := range dyn.(*dynamicfake.FakeDynamicClient).Actions() {
				var dryRun []string
				switch a := a.(type) {
				case k8stesting.CreateActionImpl:
					dryRun = a.CreateOptions.DryRun
				case k8stesting.UpdateActionImpl:
					dryRun = a.UpdateOptions.DryRun
				case k8stesting.PatchActionImpl:
					dryRun = a.PatchOptions.DryRun
				case k8stesting.DeleteActionImpl:
					dryRun = a.DeleteOptions.DryRun
				case k8stesting.DeleteCollectionActionImpl:
					dryRun = a.DeleteOptions.DryRun
				default:
					continue // a read
				}
				if !slices.Contains(dryRun, metav1.DryRunAll) {
					out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
				}
			}
		}
		return out
	}
}

// helloWithSecrets is hello with secret values and a registry credential,
// DryRun false: a check must dry-run whatever the input says.
func helloWithSecrets() DeployAppInput {
	in := hello(false)
	in.SecretValues = map[string]any{"apiKey": helloSecret}
	in.RegistryUsername, in.RegistryPassword = "reader", helloPassword
	return in
}

// TestCheckDeployAppApplyNeverWrites: in mode apply the check answers the
// dry run — the objects it would create, every write to the API server a
// server-side dry run — and nothing lands; no secret is in the answer.
func TestCheckDeployAppApplyNeverWrites(t *testing.T) {
	l, svc := appLab(t)
	realWrites := watchRealWrites(t, l)

	out, err := svc.CheckDeployApp(context.Background(), helloWithSecrets())
	require.NoError(t, err)
	assert.True(t, out.DryRun)
	assert.Equal(t, ModeApply, out.Mode)
	assert.Equal(t, "would-create", appActions(out)["HelmRelease/"+helloRelease])
	assert.NotEmpty(t, out.Manifests)
	noSecrets(t, out)
	assert.Empty(t, realWrites())
	_, err = l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").Get(context.Background(), helloRelease, metav1.GetOptions{})
	assert.Error(t, err, "nothing lands")
}

// TestCheckDeployAppApplyLeavesAnEditUndone: the check of an edit compares
// and leaves the deployment as it is.
func TestCheckDeployAppApplyLeavesAnEditUndone(t *testing.T) {
	l, svc := appLab(t)
	_, err := svc.DeployApp(context.Background(), hello(false))
	require.NoError(t, err)
	before := getApp(t, l, "HelmRelease", helloRelease)
	realWrites := watchRealWrites(t, l)

	in := helloWithSecrets()
	in.Update = true
	in.Values = map[string]any{"replicas": int64(3)}
	out, err := svc.CheckDeployApp(context.Background(), in)
	require.NoError(t, err)
	assert.True(t, out.DryRun)
	noSecrets(t, out)
	assert.Empty(t, realWrites())
	assert.Equal(t, before.Object["spec"], getApp(t, l, "HelmRelease", helloRelease).Object["spec"])
}

// TestCheckDeployAppCommitOpensNothing: in mode commit the check shows the
// pull request's files — a secret file's content never — and creates no
// branch and no pull request.
func TestCheckDeployAppCommitOpensNothing(t *testing.T) {
	l, fake, svc := appCommitLab(t, nil)
	realWrites := watchRealWrites(t, l)
	in := helloWithSecrets()
	in.Mode = ModeCommit

	out, err := svc.CheckDeployApp(asPerson(context.Background()), in)
	require.NoError(t, err)
	assert.True(t, out.DryRun)
	require.NotNil(t, out.Commit)
	assert.Empty(t, out.Commit.PullRequest)
	assert.Empty(t, fake.PullRequests(), "a check opens none")
	_, err = fake.Head(context.Background(), fleet, out.Commit.Branch)
	assert.Error(t, err, "a check creates no branch")
	assert.Equal(t, "call deploy_app with the same input to open the pull request as jane in "+out.Commit.Repository, out.NextStep, "a check takes no dryRun to drop")
	for _, f := range out.Commit.Files {
		if f.Path == helloValuesFile || f.Path == helloPullFile {
			assert.Empty(t, f.Content, "a secret file's content is never shown")
		}
	}
	noSecrets(t, out)
	assert.Empty(t, realWrites())
}

// TestCheckDeleteAppNeverDeletes: in mode apply the check names what the
// delete would remove and removes nothing; in mode commit it opens no pull
// request.
func TestCheckDeleteAppNeverDeletes(t *testing.T) {
	t.Run("apply", func(t *testing.T) {
		l, svc := appLab(t)
		_, err := svc.DeployApp(context.Background(), helloWithSecrets())
		require.NoError(t, err)
		realWrites := watchRealWrites(t, l)

		out, err := svc.CheckDeleteApp(context.Background(), DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeApply})
		require.NoError(t, err)
		assert.True(t, out.DryRun)
		assert.Equal(t, "would-delete", appActions(out)["HelmRelease/"+helloRelease])
		noSecrets(t, out)
		assert.Empty(t, realWrites())
		for _, kind := range []string{"HelmRelease", "OCIRepository"} {
			getApp(t, l, kind, helloRelease)
		}
	})
	t.Run("commit", func(t *testing.T) {
		l, fake, svc := appCommitLab(t, map[string][]byte{helloFile: []byte("# landed\n"), helloPullFile: []byte("# encrypted\n")})
		_, err := svc.DeployApp(context.Background(), helloWithSecrets())
		require.NoError(t, err)
		inFleet(t, l, [2]string{"HelmRelease", helloRelease}, [2]string{"OCIRepository", helloRelease}, [2]string{"Secret", helloRelease + "-pull"})
		realWrites := watchRealWrites(t, l)

		out, err := svc.CheckDeleteApp(asPerson(context.Background()), DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeCommit})
		require.NoError(t, err)
		assert.True(t, out.DryRun)
		require.NotNil(t, out.Commit)
		assert.Empty(t, out.Commit.PullRequest)
		assert.Empty(t, fake.PullRequests(), "a check opens none")
		_, err = fake.Head(context.Background(), fleet, out.Commit.Branch)
		assert.Error(t, err, "a check creates no branch")
		assert.Equal(t, "call delete_app_deployment with the same input to open the pull request as jane in "+out.Commit.Repository, out.NextStep, "a check takes no dryRun to drop")
		noSecrets(t, out)
		assert.Empty(t, realWrites())
		getApp(t, l, "HelmRelease", helloRelease)
	})
}

// TestCheckToolsRefuseInTheDryRunsWords: a check refuses with the very text
// the write's dry run refuses with — the portal shows one error for both.
func TestCheckToolsRefuseInTheDryRunsWords(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*DeployAppInput)
	}{
		{"registry not allowed", func(in *DeployAppInput) { in.Chart = "oci://evil.example.com/charts/hello" }},
		{"own cluster", func(in *DeployAppInput) { in.Cluster = "gazelle" }},
		{"unknown version", func(in *DeployAppInput) { in.Version = "9.9.9" }},
		{"values against the schema", func(in *DeployAppInput) { in.Values = map[string]any{"replicas": int64(9)} }},
		{"no target namespace", func(in *DeployAppInput) { in.TargetNamespace = "" }},
		{"mode commit unoffered", func(in *DeployAppInput) { in.Mode = ModeCommit }},
		{"update without a deployment", func(in *DeployAppInput) { in.Update = true }},
	} {
		t.Run("deploy: "+tc.name, func(t *testing.T) {
			_, svc := appLab(t)
			in := helloWithSecrets()
			tc.mutate(&in)
			_, checkErr := svc.CheckDeployApp(context.Background(), in)
			in.DryRun = true
			_, dryErr := svc.DeployApp(context.Background(), in)
			require.Error(t, dryErr)
			require.Error(t, checkErr)
			assert.Equal(t, dryErr.Error(), checkErr.Error())
		})
	}

	for _, tc := range []struct {
		name string
		in   DeleteAppInput
	}{
		{"no such deployment", DeleteAppInput{Cluster: "wc1", Name: "nope", Mode: ModeApply}},
		{"unknown cluster", DeleteAppInput{Cluster: "nope", Name: helloRelease, Mode: ModeApply}},
		{"mode commit unoffered", DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeCommit}},
	} {
		t.Run("delete: "+tc.name, func(t *testing.T) {
			_, svc := appLab(t)
			_, err := svc.DeployApp(context.Background(), hello(false))
			require.NoError(t, err)
			_, checkErr := svc.CheckDeleteApp(context.Background(), tc.in)
			in := tc.in
			in.DryRun = true
			_, dryErr := svc.DeleteApp(context.Background(), in)
			require.Error(t, dryErr)
			require.Error(t, checkErr)
			assert.Equal(t, dryErr.Error(), checkErr.Error())
		})
	}

	t.Run("delete: caller may not delete the release", func(t *testing.T) {
		l, svc := appLab(t)
		_, err := svc.DeployApp(context.Background(), hello(false))
		require.NoError(t, err)
		forbidAsCaller(t, l.installation, "delete", HelmReleaseGVR)
		in := DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeApply}
		_, checkErr := svc.CheckDeleteApp(context.Background(), in)
		in.DryRun = true
		_, dryErr := svc.DeleteApp(context.Background(), in)
		var refused *ErrRefused
		require.ErrorAs(t, checkErr, &refused)
		assert.Contains(t, checkErr.Error(), "prune HelmRelease")
		require.Error(t, dryErr)
		assert.Equal(t, dryErr.Error(), checkErr.Error())
		getApp(t, l, "HelmRelease", helloRelease)
	})

	t.Run("delete: landed in mode apply", func(t *testing.T) {
		_, _, svc := appCommitLab(t, nil)
		_, err := svc.DeployApp(context.Background(), hello(false))
		require.NoError(t, err)
		in := DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeCommit}
		_, checkErr := svc.CheckDeleteApp(asPerson(context.Background()), in)
		in.DryRun = true
		_, dryErr := svc.DeleteApp(asPerson(context.Background()), in)
		require.Error(t, dryErr)
		require.Error(t, checkErr)
		assert.Equal(t, dryErr.Error(), checkErr.Error())
	})
}
