package tools

import (
	"context"
	"errors"
	"slices"
	"testing"

	gitforge "github.com/giantswarm/gitops-commit/forge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

// failLive makes the installation refuse the live (not dry-run) verb on
// resource, as a write that fails after the pull request opened.
func failLive(t *testing.T, l *lab, verb, resource string) {
	t.Helper()
	fakeInstallation(t, l).PrependReactor(verb, resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
		if del, ok := a.(k8stesting.DeleteActionImpl); ok && slices.Contains(del.DeleteOptions.DryRun, metav1.DryRunAll) {
			return false, nil, nil
		}
		return true, nil, apierrors.NewInternalError(errors.New("etcd unavailable"))
	})
}

// TestCreateNodePoolCommitOrder: the backend registration is written live
// only once the pull request is open. A pull request that does not open
// leaves the installation as it was; a live write that fails closes the
// pull request and deletes its branch.
func TestCreateNodePoolCommitOrder(t *testing.T) {
	base := map[string][]byte{wc1Dir + "/cluster/kustomization.yaml": []byte("resources: []\n"), ".sops.yaml": sopsAge(t)}
	backendWritten := func(t *testing.T, l *lab) bool {
		t.Helper()
		_, err := l.installation.Resource(ConfigMapGVR).Namespace("agent-platform").Get(context.Background(), wc1Backend, metav1.GetOptions{})
		return err == nil
	}

	t.Run("the pull request does not open", func(t *testing.T) {
		l, fake := commitLab(t, base)
		fake.Fail[gitforge.OpOpenPullRequest] = errors.New("github is down")
		log := recordWrites(t, l)
		_, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).CreateNodePool(asPerson(context.Background()), commitMode(l4("wc1", "gpu-l4", false)))
		require.ErrorContains(t, err, "github is down")
		assert.Empty(t, log.seen())
		assert.False(t, backendWritten(t, l))
	})

	t.Run("the live write fails", func(t *testing.T) {
		l, fake := commitLab(t, base)
		failLive(t, l, "create", ConfigMapGVR.Resource)
		_, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).CreateNodePool(asPerson(context.Background()), commitMode(l4("wc1", "gpu-l4", false)))
		require.ErrorContains(t, err, "etcd unavailable")
		assert.ErrorContains(t, err, "is closed and its branch deleted")
		prs := fake.PullRequests()
		require.Len(t, prs, 1)
		assert.True(t, prs[0].Closed)
		assert.Empty(t, fake.Files(fleet, prs[0].Head))
	})
}

// TestDeleteClusterCommitLiveFailureClosesThePullRequest: the backend
// registrations are removed live once the removal's pull request is open; a
// removal that fails closes it.
func TestDeleteClusterCommitLiveFailureClosesThePullRequest(t *testing.T) {
	l, svc, fake := deleteCommitLab(t, dev01InGit())
	addDev01Kustomization(t, l)
	failLive(t, l, "delete", ConfigMapGVR.Resource)
	_, err := svc.DeleteCluster(asPerson(context.Background()), dev01DeleteCommit())
	require.ErrorContains(t, err, "is closed and its branch deleted")
	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	assert.True(t, prs[0].Closed)
}

// TestDeleteClusterCommitChecksTheInventory: where the organization's
// Kustomization prunes, the merge deletes the cluster's Kustomization, and
// its deletion every object its inventory lists, unless its deletionPolicy
// orphans them.
func TestDeleteClusterCommitChecksTheInventory(t *testing.T) {
	for name, tc := range map[string]struct {
		deletionPolicy string
		refused        bool
	}{
		"MirrorPrune follows spec.prune": {refused: true},
		"Delete":                         {deletionPolicy: "Delete", refused: true},
		"Orphan":                         {deletionPolicy: "Orphan"},
	} {
		t.Run(name, func(t *testing.T) {
			l, svc, fake := deleteCommitLab(t, dev01InGit())
			addDev01Kustomization(t, l)
			setPrune(t, l, "gazelle-gitops", true)
			setInventory(t, l, "gazelle-clusters-dev01", "org-acme_dev01-registry__Secret")
			if tc.deletionPolicy != "" {
				setDeletionPolicy(t, l, "gazelle-clusters-dev01", tc.deletionPolicy)
			}
			forbidAsCaller(t, l.installation, "delete", compose.SecretGVR)
			_, err := svc.DeleteCluster(asPerson(context.Background()), dev01DeleteCommit())
			if !tc.refused {
				require.NoError(t, err)
				assert.Len(t, fake.PullRequests(), 1)
				return
			}
			assertRefused(t, err, refusedForYou)
			assert.Contains(t, err.Error(), "prune Secret org-acme/dev01-registry")
			assert.Empty(t, fake.PullRequests())
		})
	}
}

func setDeletionPolicy(t *testing.T, l *lab, name, policy string) {
	t.Helper()
	res := l.installation.Resource(KustomizationGVR).Namespace("default")
	ks, err := res.Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(ks.Object, policy, "spec", "deletionPolicy"))
	_, err = res.Update(context.Background(), ks, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// TestDeleteNodePoolCommitLiveFailureClosesThePullRequest: the backend
// registration is re-written or removed live once the removal's pull request
// is open; a write that fails closes it.
func TestDeleteNodePoolCommitLiveFailureClosesThePullRequest(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{
		commitDir + "/wc1-gpu-l4.yaml":    []byte("kind: HelmRelease\n"),
		commitDir + "/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - wc1-gpu-l4.yaml\n"),
	})
	svc := l.service(Config{Installation: "gazelle"}, withFake(fake))
	_, err := svc.CreateNodePool(context.Background(), l4("wc1", "gpu-l4", false))
	require.NoError(t, err)
	require.NotEmpty(t, registeredBackend(t, l))
	for _, verb := range []string{"update", "delete"} {
		failLive(t, l, verb, ConfigMapGVR.Resource)
	}
	_, err = svc.DeleteNodePool(asPerson(context.Background()), DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-l4", Mode: ModeCommit})
	require.ErrorContains(t, err, "is closed and its branch deleted")
	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	assert.True(t, prs[0].Closed)
}
