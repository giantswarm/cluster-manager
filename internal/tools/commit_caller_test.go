package tools

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const refusedForYou = "commit mode opens the pull request only for a change the cluster accepts from you"

// TestCreateClusterCommitRefusedForTheCaller: a person the cluster would not
// let create the cluster's release gets no pull request, in a dry run or
// not, and nothing is written.
func TestCreateClusterCommitRefusedForTheCaller(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		l, svc, fake := clusterCommitLab(t, acmeBase())
		forbidAsCaller(t, l.installation, "patch", HelmReleaseGVR)
		log := recordWrites(t, l)
		in := dev01Commit()
		in.DryRun = dryRun
		_, err := svc.CreateCluster(asPerson(context.Background()), in)
		assertRefused(t, err, refusedForYou)
		assert.Contains(t, err.Error(), "apply HelmRelease org-acme/dev01")
		assert.Empty(t, fake.PullRequests())
		assert.Empty(t, log.seen())
	}
}

// TestDeleteClusterCommitRefusedForTheCaller: where the organization's
// Kustomization prunes, the merge deletes the cluster's release, so a person
// the cluster would not let delete it gets no pull request and the backend
// registration stays. Where it does not prune, the merge deletes nothing:
// the removal is checked when delete_cluster in mode apply deletes it.
func TestDeleteClusterCommitRefusedForTheCaller(t *testing.T) {
	l, svc, fake := deleteCommitLab(t, dev01InGit())
	setPrune(t, l, "gazelle-gitops", true)
	forbidAsCaller(t, l.installation, "delete", HelmReleaseGVR)
	_, err := svc.DeleteCluster(asPerson(context.Background()), dev01DeleteCommit())
	assertRefused(t, err, refusedForYou)
	assert.Contains(t, err.Error(), "prune HelmRelease org-acme/dev01")
	assert.Empty(t, fake.PullRequests())
	_, err = l.installation.Resource(ConfigMapGVR).Namespace("agent-platform").Get(context.Background(), "model-backend-kserve-dev01", metav1.GetOptions{})
	assert.NoError(t, err, "the backend registration is not removed live")

	l2, svc2, fake2 := deleteCommitLab(t, dev01InGit())
	forbidAsCaller(t, l2.installation, "delete", HelmReleaseGVR)
	_, err = svc2.DeleteCluster(asPerson(context.Background()), dev01DeleteCommit())
	require.NoError(t, err)
	assert.Len(t, fake2.PullRequests(), 1)
}

// TestCreateNodePoolCommitRefusedForTheCaller: a person the cluster would not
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

// TestDeleteNodePoolCommitRefusedForTheCaller: where wc1's Kustomization
// prunes, a person the cluster would not let delete the pool's release gets
// no pull request, and nothing is written.
func TestDeleteNodePoolCommitRefusedForTheCaller(t *testing.T) {
	base := map[string][]byte{
		commitDir + "/wc1-gpu-a10g.yaml":  []byte("kind: HelmRelease\n"),
		commitDir + "/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - wc1-gpu-a10g.yaml\n"),
	}
	in := DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-a10g", Mode: ModeCommit}

	l, fake := commitLab(t, base)
	l.target(t, wc1APIServer, "wc1-nodeclaims.yaml", servingAPIs...)
	setPrune(t, l, "acme-clusters-wc1", true)
	forbidAsCaller(t, l.installation, "delete", HelmReleaseGVR)
	log := recordWrites(t, l)
	_, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).DeleteNodePool(asPerson(context.Background()), in)
	assertRefused(t, err, refusedForYou)
	assert.Contains(t, err.Error(), "prune HelmRelease org-acme/wc1-gpu-a10g")
	assert.Empty(t, fake.PullRequests())
	assert.Empty(t, log.seen())
}
