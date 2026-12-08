package tools

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

const refusedForYou = "commit mode opens the pull request only for a change the cluster accepts from you"

// TestCreateClusterCommitRefusedForTheCaller: a caller the cluster would not
// let create the cluster's release, or the cluster's own Flux Kustomization
// the merge adds, gets no pull request, in a dry run or not, and nothing is
// written.
func TestCreateClusterCommitRefusedForTheCaller(t *testing.T) {
	for name, tc := range map[string]struct {
		gvr          schema.GroupVersionResource
		refusedWrite string
	}{
		"the release":                      {gvr: HelmReleaseGVR, refusedWrite: "apply HelmRelease org-acme/dev01"},
		"the cluster's Flux Kustomization": {gvr: KustomizationGVR, refusedWrite: "apply Kustomization default/gazelle-clusters-dev01"},
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, dryRun %t", name, dryRun), func(t *testing.T) {
				l, svc, fake := clusterCommitLab(t, acmeBase())
				forbidAsCaller(t, l.installation, "patch", tc.gvr)
				log := recordWrites(t, l)
				in := dev01Commit()
				in.DryRun = dryRun
				_, err := svc.CreateCluster(asPerson(context.Background()), in)
				assertRefused(t, err, refusedForYou)
				assert.Contains(t, err.Error(), tc.refusedWrite)
				assert.Empty(t, fake.PullRequests())
				assert.Empty(t, log.seen())
			})
		}
	}
}

// TestDeleteClusterCommitRefusedForTheCaller: where the organization's
// Kustomization prunes, the merge deletes the cluster's Flux Kustomization
// and with it the release, so a caller the cluster would not let delete
// either gets no pull request and the backend registration stays. Where it
// does not prune, the merge deletes nothing: only the live removal of the
// backend registration is checked, and the rest when delete_cluster in mode
// apply deletes it.
func TestDeleteClusterCommitRefusedForTheCaller(t *testing.T) {
	backendStays := func(t *testing.T, l *lab) {
		t.Helper()
		_, err := l.installation.Resource(ConfigMapGVR).Namespace("agent-platform").Get(context.Background(), "model-backend-kserve-dev01", metav1.GetOptions{})
		assert.NoError(t, err, "the backend registration is not removed live")
	}
	for name, tc := range map[string]struct {
		prune   bool
		gvr     schema.GroupVersionResource
		refused string
	}{
		"pruned: the cluster's Flux Kustomization": {prune: true, gvr: KustomizationGVR, refused: "prune Kustomization default/gazelle-clusters-dev01"},
		"pruned: the release":                      {prune: true, gvr: HelmReleaseGVR, refused: "prune HelmRelease org-acme/dev01"},
		"not pruned: the backend registration":     {gvr: ConfigMapGVR, refused: "prune ConfigMap agent-platform/model-backend-kserve-dev01"},
	} {
		t.Run(name, func(t *testing.T) {
			l, svc, fake := deleteCommitLab(t, dev01InGit())
			addDev01Kustomization(t, l)
			setPrune(t, l, "gazelle-gitops", tc.prune)
			forbidAsCaller(t, l.installation, "delete", tc.gvr)
			log := recordDeletes(t, l)
			_, err := svc.DeleteCluster(asPerson(context.Background()), dev01DeleteCommit())
			assertRefused(t, err, refusedForYou)
			assert.Contains(t, err.Error(), tc.refused)
			assert.Empty(t, fake.PullRequests())
			assert.Empty(t, log.seen())
			backendStays(t, l)
		})
	}

	t.Run("not pruned: the release is not checked", func(t *testing.T) {
		l, svc, fake := deleteCommitLab(t, dev01InGit())
		addDev01Kustomization(t, l)
		forbidAsCaller(t, l.installation, "delete", HelmReleaseGVR)
		forbidAsCaller(t, l.installation, "delete", KustomizationGVR)
		_, err := svc.DeleteCluster(asPerson(context.Background()), dev01DeleteCommit())
		require.NoError(t, err)
		assert.Len(t, fake.PullRequests(), 1)
	})
}

// TestCreateNodePoolCommitRefusedForTheCaller: a caller the cluster would not
// let create the pool's release gets no pull request and no live backend
// registration.
func TestCreateNodePoolCommitRefusedForTheCaller(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{wc1Dir + "/cluster/kustomization.yaml": []byte("resources: []\n"), ".sops.yaml": sopsAge(t)})
	forbidAsCaller(t, l.installation, "patch", HelmReleaseGVR)
	log := recordWrites(t, l)
	svc := l.service(Config{Installation: "gazelle"}, withFake(fake))
	_, err := svc.CreateNodePool(asPerson(context.Background()), commitMode(l4("wc1", "gpu-l4", false)))
	assertRefused(t, err, refusedForYou)
	assert.Contains(t, err.Error(), "apply HelmRelease org-acme/wc1-gpu-l4")
	assert.Empty(t, fake.PullRequests())
	assert.Empty(t, log.seen())
}

// TestCreateNodePoolCommitRefusedForTheStaleSecret: where wc1's
// Kustomization prunes, the merge removing the stale values Secret of a pool
// that no longer carries credentials deletes it, so a caller the cluster
// would not let delete it gets no pull request.
func TestCreateNodePoolCommitRefusedForTheStaleSecret(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{wc1Dir + "/cluster/kustomization.yaml": []byte("resources: []\n"), ".sops.yaml": sopsAge(t)})
	setPrune(t, l, "acme-clusters-wc1", true)
	secret := &unstructured.Unstructured{}
	secret.SetAPIVersion("v1")
	secret.SetKind("Secret")
	secret.SetNamespace("org-acme")
	secret.SetName(compose.ValuesSecretName("wc1", "gpu-l4"))
	_, err := l.installation.Resource(compose.SecretGVR).Namespace("org-acme").Create(context.Background(), secret, metav1.CreateOptions{})
	require.NoError(t, err)
	withoutCredentials(t, l)
	forbidAsCaller(t, l.installation, "delete", compose.SecretGVR)
	log := recordWrites(t, l)
	svc := l.service(Config{Installation: "gazelle"}, withFake(fake))
	_, err = svc.CreateNodePool(asPerson(context.Background()), commitMode(l4("wc1", "gpu-l4", false)))
	assertRefused(t, err, refusedForYou)
	assert.Contains(t, err.Error(), "prune Secret org-acme/"+secret.GetName())
	assert.Empty(t, fake.PullRequests())
	assert.Empty(t, log.seen())
}

// TestDeleteNodePoolCommitRefusedForTheCaller: where wc1's Kustomization
// prunes, a caller the cluster would not let delete the pool's release gets
// no pull request, and nothing is written. Where it does not prune, the
// merge deletes nothing and the pull request opens.
func TestDeleteNodePoolCommitRefusedForTheCaller(t *testing.T) {
	base := map[string][]byte{
		commitDir + "/wc1-gpu-a10g.yaml":  []byte("kind: HelmRelease\n"),
		commitDir + "/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - wc1-gpu-a10g.yaml\n"),
	}
	in := DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-a10g", Mode: ModeCommit}
	for _, prune := range []bool{true, false} {
		l, fake := commitLab(t, base)
		l.target(t, wc1APIServer, "wc1-nodeclaims.yaml", servingAPIs...)
		setPrune(t, l, "acme-clusters-wc1", prune)
		forbidAsCaller(t, l.installation, "delete", HelmReleaseGVR)
		log := recordWrites(t, l)
		_, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).DeleteNodePool(asPerson(context.Background()), in)
		if !prune {
			require.NoError(t, err)
			assert.Len(t, fake.PullRequests(), 1)
			continue
		}
		assertRefused(t, err, refusedForYou)
		assert.Contains(t, err.Error(), "prune HelmRelease org-acme/wc1-gpu-a10g")
		assert.Empty(t, fake.PullRequests())
		assert.Empty(t, log.seen())
	}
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
