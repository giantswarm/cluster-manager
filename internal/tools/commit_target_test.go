package tools

import (
	"context"
	"errors"
	"testing"

	gitforge "github.com/giantswarm/gitops-commit/forge"
	fluxtarget "github.com/giantswarm/gitops-commit/target/flux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

// forgedFleet is the repository the Kustomization that forged labels name
// builds from.
var forgedFleet = gitforge.Repository{Owner: "acme", Name: "forged-fleet"}

// labelFlux points the Flux labels of the gvr object namespace/name at the
// Kustomization default/ks: labels whoever may write the object can set.
func labelFlux(t *testing.T, l *lab, gvr schema.GroupVersionResource, namespace, name, ks string) {
	t.Helper()
	res := l.installation.Resource(gvr).Namespace(namespace)
	obj, err := res.Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[labelKustomizeName], labels[labelKustomizeNamespace] = ks, "default"
	obj.SetLabels(labels)
	_, err = res.Update(context.Background(), obj, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// forge adds the Kustomization default/forged, which builds path of
// forgedFleet and lists nothing in its inventory, and points the Flux labels
// of the gvr object namespace/name at it.
func forge(gvr schema.GroupVersionResource, namespace, name, path string) func(*testing.T, *lab) {
	return func(t *testing.T, l *lab) {
		t.Helper()
		ctx := context.Background()
		repo := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "GitRepository",
			"metadata": map[string]any{"name": "forged-fleet", "namespace": "default"},
			"spec":     map[string]any{"url": "https://github.com/" + forgedFleet.String(), "ref": map[string]any{"branch": "main"}},
		}}
		_, err := l.installation.Resource(fluxtarget.GitRepositoryGVR).Namespace("default").Create(ctx, repo, metav1.CreateOptions{})
		require.NoError(t, err)
		ks := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
			"metadata": map[string]any{"name": "forged", "namespace": "default"},
			"spec":     map[string]any{"path": "./" + path, "sourceRef": map[string]any{"kind": "GitRepository", "name": "forged-fleet"}},
			"status":   map[string]any{"inventory": map[string]any{"entries": []any{}}},
		}}
		_, err = l.installation.Resource(KustomizationGVR).Namespace("default").Create(ctx, ks, metav1.CreateOptions{})
		require.NoError(t, err)
		labelFlux(t, l, gvr, namespace, name, "forged")
	}
}

// listing sets the inventory of the Kustomization default/name to ids.
func listing(name string, ids ...string) func(*testing.T, *lab) {
	return func(t *testing.T, l *lab) {
		t.Helper()
		setInventory(t, l, name, ids...)
	}
}

// withoutInventory makes the Kustomization default/name one that has
// recorded no inventory yet.
func withoutInventory(name string) func(*testing.T, *lab) {
	return func(t *testing.T, l *lab) {
		t.Helper()
		res := l.installation.Resource(KustomizationGVR).Namespace("default")
		ks, err := res.Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err)
		unstructured.RemoveNestedField(ks.Object, "status")
		_, err = res.Update(context.Background(), ks, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
}

// deleted removes the Kustomization default/name: the labels name one that
// is gone.
func deleted(name string) func(*testing.T, *lab) {
	return func(t *testing.T, l *lab) {
		t.Helper()
		require.NoError(t, l.installation.Resource(KustomizationGVR).Namespace("default").Delete(context.Background(), name, metav1.DeleteOptions{}))
	}
}

// failingGets makes every get of gvr on the installation fail with err.
func failingGets(gvr schema.GroupVersionResource, err error) func(*testing.T, *lab) {
	return func(t *testing.T, l *lab) {
		t.Helper()
		fakeInstallation(t, l).PrependReactor("get", gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, err
		})
	}
}

// refusedGet is the API server refusing the caller's get of gvr.
func refusedGet(gvr schema.GroupVersionResource) error {
	return apierrors.NewForbidden(gvr.GroupResource(), "", errors.New(`User "jane" cannot get resource "`+gvr.Resource+`" in API group "`+gvr.Group+`"`))
}

// TestCommitTargetFollowsTheInventory (giantswarm/giantswarm#39600): the
// repository create_node_pool's pull request goes to is the one of the
// Kustomization that lists the cluster's HelmRelease in its inventory, never
// one its labels alone name; list_clusters shows the same. Labels an existing
// Kustomization cannot confirm are refused naming why; a Kustomization that is
// gone, and a source that cannot be read, fail the read as before.
func TestCommitTargetFollowsTheInventory(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(*testing.T, *lab)
		// want is in create_node_pool's error in mode commit and, unless
		// none, in list_clusters' commitTarget note of wc1; refusal: the
		// error is a refusal.
		want    string
		refusal bool
		// none: list_clusters names no commitTarget for wc1.
		none bool
	}{
		"forged labels": {
			setup: forge(HelmReleaseGVR, "org-acme", "wc1", wc1Dir), refusal: true, none: true,
			want: "no Flux Kustomization owns cluster org-acme/wc1 (kept on the cluster: Kustomization default/forged, named by the labels of HelmRelease org-acme/wc1, does not list it in its inventory): commit mode writes into the repository that owns the cluster, and this one has none — use mode apply",
		},
		"missing from the inventory": {
			setup: listing("acme-clusters-wc1"), refusal: true, none: true,
			want: "no Flux Kustomization owns cluster org-acme/wc1 (kept on the cluster: Kustomization default/acme-clusters-wc1, named by the labels of HelmRelease org-acme/wc1, does not list it in its inventory)",
		},
		"no inventory yet": {
			setup: withoutInventory("acme-clusters-wc1"), refusal: true,
			want: "cluster org-acme/wc1: the repository that owns it cannot be confirmed (Kustomization default/acme-clusters-wc1, named by the labels of HelmRelease org-acme/wc1, has recorded no inventory)",
		},
		"Kustomization not readable": {
			setup: failingGets(KustomizationGVR, refusedGet(KustomizationGVR)), refusal: true,
			want: "cluster org-acme/wc1: the repository that owns it cannot be confirmed (you may not read Kustomization default/acme-clusters-wc1, which its labels name)",
		},
		"Kustomization gone": {
			setup: deleted("acme-clusters-wc1"),
			want:  `get Kustomization default/acme-clusters-wc1 owning cluster wc1: kustomizations.kustomize.toolkit.fluxcd.io "acme-clusters-wc1" not found`,
		},
		"GitRepository not readable": {
			setup: failingGets(fluxtarget.GitRepositoryGVR, refusedGet(fluxtarget.GitRepositoryGVR)),
			want:  "cluster wc1: get GitRepository default/workload-clusters-fleet: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := map[string][]byte{".sops.yaml": sopsAge(t)}
			l, fake := commitLab(t, base)
			fake.AddBranch(forgedFleet, "main", base)
			tc.setup(t, l)

			_, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).CreateNodePool(asPerson(context.Background()), commitMode(l4("wc1", "gpu-l4", false)))
			require.ErrorContains(t, err, tc.want)
			_, refused := errors.AsType[*ErrRefused](err)
			assert.Equal(t, tc.refusal, refused, "a refusal: %v", err)
			assert.Empty(t, fake.PullRequests())

			list, err := l.service(Config{Installation: "gazelle"}).ListClusters(context.Background())
			require.NoError(t, err)
			for _, c := range list.Clusters {
				if c.Name != "wc1" {
					continue
				}
				if tc.none {
					assert.Nil(t, c.CommitTarget)
				} else {
					require.NotNil(t, c.CommitTarget)
					assert.Contains(t, c.CommitTarget.Note, tc.want)
				}
			}
		})
	}
}

// TestApplyFollowsTheInventory: apply mode neither changes nor deletes live
// what the Kustomization its labels name lists in its inventory — Flux would
// undo it — and removes the live remainder of a removal from git: the
// release the Kustomization does not list, or whose Kustomization is gone.
// Labels a Kustomization that exists cannot confirm refuse the live delete,
// naming why; a read that fails refuses it too.
func TestApplyFollowsTheInventory(t *testing.T) {
	const pool = "org-acme_wc1-gpu-a10g_helm.toolkit.fluxcd.io_HelmRelease"
	for name, tc := range map[string]struct {
		setups []func(*testing.T, *lab)
		// refused is the refusal and err a failure that is none; both
		// empty: the release is deleted live.
		refused, err string
	}{
		"listed": {
			setups:  []func(*testing.T, *lab){listing("acme-clusters-wc1", pool)},
			refused: "HelmRelease org-acme/wc1-gpu-a10g is in git: Flux Kustomization default/acme-clusters-wc1 applies it, so a live delete would be undone — remove the pool with mode commit, and after the merge, where the Kustomization does not prune, with mode apply",
		},
		"listed, its GitRepository not readable": {
			setups:  []func(*testing.T, *lab){listing("acme-clusters-wc1", pool), failingGets(fluxtarget.GitRepositoryGVR, refusedGet(fluxtarget.GitRepositoryGVR))},
			refused: "HelmRelease org-acme/wc1-gpu-a10g is in git: Flux Kustomization default/acme-clusters-wc1 applies it",
		},
		"missing from the inventory": {},
		"Kustomization gone":         {setups: []func(*testing.T, *lab){deleted("acme-clusters-wc1")}},
		"no inventory yet": {
			setups:  []func(*testing.T, *lab){withoutInventory("acme-clusters-wc1")},
			refused: "HelmRelease org-acme/wc1-gpu-a10g: cluster-manager cannot confirm whether Flux applies it from git (Kustomization default/acme-clusters-wc1, named by the labels of HelmRelease org-acme/wc1-gpu-a10g, has recorded no inventory), and does not change it live",
		},
		"Kustomization not readable": {
			setups:  []func(*testing.T, *lab){failingGets(KustomizationGVR, refusedGet(KustomizationGVR))},
			refused: "HelmRelease org-acme/wc1-gpu-a10g: cluster-manager cannot confirm whether Flux applies it from git (you may not read Kustomization default/acme-clusters-wc1, which its labels name)",
		},
		"a read that times out": {
			setups: []func(*testing.T, *lab){failingGets(KustomizationGVR, apierrors.NewTimeoutError("the server was unable to return a response in the time allotted", 1))},
			err:    "get Kustomization default/acme-clusters-wc1: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, _ := commitLab(t, nil)
			l.target(t, wc1APIServer, "wc1-nodeclaims.yaml", servingAPIs...)
			labelFlux(t, l, HelmReleaseGVR, "org-acme", "wc1-gpu-a10g", "acme-clusters-wc1")
			for _, setup := range tc.setups {
				setup(t, l)
			}
			log := recordDeletes(t, l)

			_, err := l.service(Config{Installation: "gazelle"}).DeleteNodePool(context.Background(), DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-a10g", Mode: ModeApply})
			switch {
			case tc.refused != "":
				assertRefused(t, err, tc.refused)
				assert.Empty(t, log.seen())
			case tc.err != "":
				require.ErrorContains(t, err, tc.err)
				_, refused := errors.AsType[*ErrRefused](err)
				assert.False(t, refused, "a failed read is no refusal: %v", err)
				assert.Empty(t, log.seen())
			default:
				require.NoError(t, err)
				assert.Contains(t, log.seen(), "helmreleases org-acme/wc1-gpu-a10g")
			}
		})
	}
}

// withoutCredentials removes the registry credentials from wc1's values: the
// next create_node_pool composes its pools without the credentials Secret.
func withoutCredentials(t *testing.T, l *lab) {
	t.Helper()
	res := l.installation.Resource(ConfigMapGVR).Namespace("org-acme")
	cm, err := res.Get(context.Background(), "wc1-userconfig", metav1.GetOptions{})
	require.NoError(t, err)
	values := "global:\n  managementCluster: gazelle\n  connectivity:\n    baseDomain: acme.example.io\n    proxy:\n      enabled: false\n"
	require.NoError(t, unstructured.SetNestedField(cm.Object, values, "data", "values"))
	_, err = res.Update(context.Background(), cm, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// TestApplyUpdateFollowsTheInventory: a re-run of create_node_pool in mode
// apply, the cluster's registry credentials removed, updates the pool's
// release live and then removes its credentials Secret — unless the
// Kustomization its labels name lists the release, or exists and cannot
// confirm them: the refusal comes before any write, and the Secret the
// release still references stays.
func TestApplyUpdateFollowsTheInventory(t *testing.T) {
	const pool = "org-acme_wc1-gpu-l4_helm.toolkit.fluxcd.io_HelmRelease"
	for name, tc := range map[string]struct {
		setup func(*testing.T, *lab)
		// refused is the refusal; empty: the release is updated live.
		refused string
	}{
		"listed": {
			setup:   listing("acme-clusters-wc1", pool),
			refused: "HelmRelease org-acme/wc1-gpu-l4 is in git: Flux Kustomization default/acme-clusters-wc1 applies it, so apply mode never changes it live — use mode commit",
		},
		"missing from the inventory": {setup: listing("acme-clusters-wc1")},
		"no inventory yet": {
			setup:   withoutInventory("acme-clusters-wc1"),
			refused: "HelmRelease org-acme/wc1-gpu-l4: cluster-manager cannot confirm whether Flux applies it from git (Kustomization default/acme-clusters-wc1, named by the labels of HelmRelease org-acme/wc1-gpu-l4, has recorded no inventory)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, _ := commitLab(t, nil)
			svc := l.service(Config{Installation: "gazelle"})
			ctx := context.Background()
			_, err := svc.CreateNodePool(ctx, l4("wc1", "gpu-l4", false))
			require.NoError(t, err)
			labelFlux(t, l, HelmReleaseGVR, "org-acme", "wc1-gpu-l4", "acme-clusters-wc1")
			tc.setup(t, l)
			withoutCredentials(t, l)
			writes, deletes := recordWrites(t, l), recordDeletes(t, l)

			_, err = svc.CreateNodePool(ctx, l4("wc1", "gpu-l4", false))
			if tc.refused != "" {
				assertRefused(t, err, tc.refused)
				assert.Empty(t, writes.seen())
				assert.Empty(t, deletes.seen(), "the release still references the credentials Secret")
				return
			}
			require.NoError(t, err)
			assert.Contains(t, writes.seen(), "update HelmRelease wc1-gpu-l4")
			assert.Equal(t, []string{"secrets org-acme/" + compose.ValuesSecretName("wc1", "gpu-l4")}, deletes.seen())
		})
	}
}

// TestNewClusterTargetFollowsTheInventory: create_cluster's pull request goes
// to the repository of the Kustomization that lists the Organization in its
// inventory, never one its labels alone name. Labels an existing
// Kustomization cannot confirm are refused naming why; a Kustomization that
// is gone fails the read as before.
func TestNewClusterTargetFollowsTheInventory(t *testing.T) {
	for name, tc := range map[string]struct {
		setup   func(*testing.T, *lab)
		want    string
		refusal bool
	}{
		"forged labels": {
			setup: forge(OrganizationGVR, "", "acme", "management-clusters/gazelle"), refusal: true,
			want: "organization acme: not reconciled by a Flux Kustomization (kept on the cluster: Kustomization default/forged, named by the labels of Organization acme, does not list it in its inventory): commit mode writes into the repository that owns the organization, and this one has none — use mode apply",
		},
		"missing from the inventory": {
			setup: listing("gazelle-gitops"), refusal: true,
			want: "organization acme: not reconciled by a Flux Kustomization (kept on the cluster: Kustomization default/gazelle-gitops, named by the labels of Organization acme, does not list it in its inventory)",
		},
		"no inventory yet": {
			setup: withoutInventory("gazelle-gitops"), refusal: true,
			want: "organization acme: the repository that owns it cannot be confirmed (Kustomization default/gazelle-gitops, named by the labels of Organization acme, has recorded no inventory)",
		},
		"Kustomization gone": {
			setup: deleted("gazelle-gitops"),
			want:  `get Kustomization default/gazelle-gitops owning organization acme: kustomizations.kustomize.toolkit.fluxcd.io "gazelle-gitops" not found`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, svc, fake := clusterCommitLab(t, acmeBase())
			fake.AddBranch(forgedFleet, "main", acmeBase())
			tc.setup(t, l)
			log := recordWrites(t, l)

			_, err := svc.CreateCluster(asPerson(context.Background()), dev01Commit())
			require.ErrorContains(t, err, tc.want)
			_, refused := errors.AsType[*ErrRefused](err)
			assert.Equal(t, tc.refusal, refused, "a refusal: %v", err)
			assert.Empty(t, log.seen())
			assert.Empty(t, fake.PullRequests())
		})
	}
}
