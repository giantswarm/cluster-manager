package tools

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	discoveryfake "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/cluster-manager/internal/compose"
	"github.com/giantswarm/cluster-manager/internal/detect"
)

var update = flag.Bool("update", false, "rewrite the golden files from the current output")

// wc1Backend is the ConfigMap of the workload cluster wc1's kserve backend.
const wc1Backend = "model-backend-kserve-wc1"

// cacheOn is the cache argument the fixtures were written with: on. Without
// it a first slice serves without a cache (TestCreateNodePoolCacheDefault).
func cacheOn() *bool {
	on := true
	return &on
}

// loadFixtures reads the multi-document YAML fixture into unstructured objects.
func loadFixtures(t *testing.T, name string) []runtime.Object {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // fixture named by the test
	require.NoError(t, err)
	var objs []runtime.Object
	for _, doc := range strings.Split(string(raw), "\n---") {
		if isCommentOnly(doc) {
			continue
		}
		j, err := yaml.YAMLToJSON([]byte(doc))
		require.NoError(t, err, doc)
		u := &unstructured.Unstructured{}
		require.NoError(t, json.Unmarshal(j, &u.Object), doc)
		reconciled(u)
		objs = append(objs, u)
	}
	return objs
}

// reconciled gives a HelmRelease helm-controller's finalizer, as its first
// reconcile does: the fixtures' releases have been reconciled, and one a
// test creates is at once (newFake's reactor). A fixture that states
// finalizers keeps them.
func reconciled(u *unstructured.Unstructured) {
	if u.GetKind() == "HelmRelease" && u.GetFinalizers() == nil {
		u.SetFinalizers([]string{fluxFinalizer})
	}
}

// isCommentOnly reports whether a YAML document carries nothing but
// comments and blank lines.
func isCommentOnly(doc string) bool {
	for _, line := range strings.Split(doc, "\n") {
		if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "#") {
			return false
		}
	}
	return true
}

// listKinds registers every resource the tools and the detection list.
var listKinds = map[schema.GroupVersionResource]string{
	ClusterGVR:                      "ClusterList",
	MachinePoolGVR:                  "MachinePoolList",
	HelmReleaseGVR:                  "HelmReleaseList",
	KustomizationGVR:                "KustomizationList",
	ReleaseGVR:                      "ReleaseList",
	compose.OCIRepositoryGVR:        "OCIRepositoryList",
	compose.SecretGVR:               "SecretList",
	ConfigMapGVR:                    "ConfigMapList",
	RoleBindingGVR:                  "RoleBindingList",
	AppGVR:                          "AppList",
	detect.NodesGVR:                 "NodeList",
	detect.PodsGVR:                  "PodList",
	detect.DeploymentGVR:            "DeploymentList",
	detect.ClusterPolicyGVR:         "ClusterPolicyList",
	detect.LLMISVCGVR:               "LLMInferenceServiceList",
	servedStorageGVR:                "LLMInferenceServiceList",
	configsStorageGVR:               "LLMInferenceServiceConfigList",
	detect.DaemonSetGVR:             "DaemonSetList",
	detect.NodeClaimGVR:             "NodeClaimList",
	detect.EventsGVR:                "EventList",
	detect.GatewayGVR:               "GatewayList",
	gatewayClassGVR:                 "GatewayClassList",
	detect.CertificateGVR:           "CertificateList",
	detect.ChallengeGVR:             "ChallengeList",
	detect.MutatingWebhookGVR:       "MutatingWebhookConfigurationList",
	detect.ValidatingWebhookGVR:     "ValidatingWebhookConfigurationList",
	detect.EndpointSliceGVR:         "EndpointSliceList",
	detect.ClusterIssuerGVR:         "ClusterIssuerList",
	JobGVR:                          "JobList",
	detect.PersistentVolumeClaimGVR: "PersistentVolumeClaimList",
}

// configsStorageGVR is the LLMInferenceServiceConfigs API in the storage
// version of the fixtures' CRD (targets/wc1-configs.yaml, wc1-stranded.yaml):
// the version the fake keeps the configs under, as the apiserver keeps them
// in etcd, and the one every request of cluster-manager goes through.
var configsStorageGVR = detect.LLMISVCConfigResource.WithVersion("v1alpha2")

// servedStorageGVR is the LLMInferenceServices API in the storage version of
// the fixtures' CRD (targets/wc1-forced.yaml): the version the fake keeps the
// served objects under, and the one the teardown removes them through.
var servedStorageGVR = detect.LLMISVCResource.WithVersion("v1alpha2")

// servingAPIs are the APIs a cluster without the serving layer does not
// serve.
var servingAPIs = []schema.GroupVersionResource{detect.LLMISVCGVR, configsStorageGVR}

// newFake is a fake dynamic client over a fixture; the APIs named absent
// answer every list with not found, as an apiserver without them does.
func newFake(t *testing.T, fixture string, absent ...schema.GroupVersionResource) dynamic.Interface {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, loadFixtures(t, fixture)...)
	dyn.PrependReactor("create", HelmReleaseGVR.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		if u, ok := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured); ok {
			reconciled(u)
		}
		return false, nil, nil
	})
	for _, gvr := range absent {
		dyn.PrependReactor("list", gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(gvr.GroupResource(), "")
		})
	}
	dyn.PrependReactor("patch", "*", answerDryRunApply)
	dyn.PrependReactor("delete", "*", answerDryRunDelete)
	return dyn
}

// answerDryRunApply answers a server-side apply with DryRunAll as the
// apiserver does: the applied object, nothing persisted.
func answerDryRunApply(action k8stesting.Action) (bool, runtime.Object, error) {
	patch, ok := action.(k8stesting.PatchActionImpl)
	if !ok || patch.PatchType != types.ApplyPatchType || !slices.Contains(patch.PatchOptions.DryRun, metav1.DryRunAll) {
		return false, nil, nil
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(patch.Patch); err != nil {
		return true, nil, err
	}
	return true, obj, nil
}

// answerDryRunDelete answers a delete with DryRunAll as the apiserver does:
// nothing removed.
func answerDryRunDelete(action k8stesting.Action) (bool, runtime.Object, error) {
	del, ok := action.(k8stesting.DeleteActionImpl)
	if !ok || !slices.Contains(del.DeleteOptions.DryRun, metav1.DryRunAll) {
		return false, nil, nil
	}
	return true, nil, nil
}

// forbidAsCaller makes dyn refuse the caller's dry-run writes (verb "patch"
// for an apply, "delete" for a prune) of resource, as RBAC refuses a person
// without that verb there.
func forbidAsCaller(t *testing.T, dyn dynamic.Interface, verb string, gvr schema.GroupVersionResource) {
	t.Helper()
	fake, ok := dyn.(*dynamicfake.FakeDynamicClient)
	require.True(t, ok, "a fake dynamic client")
	fake.PrependReactor(verb, gvr.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(gvr.GroupResource(), "", errors.New("the caller may not "+verb+" "+gvr.Resource))
	})
}

// The apiservers of the fixture's workload clusters, from their kubeconfig
// Secrets.
const (
	wc1APIServer = "https://api.wc1.acme.example.io:6443"
	wc2APIServer = "https://api.wc2.acme.example.io:6443"
)

// lab is a fake installation with fake workload clusters: the installation
// (without the serving APIs) and, per apiserver, what the cluster's own
// apiserver shows. By default wc1 is a Flatcar cluster without operator or
// serving and wc2 an Ubuntu cluster with a pre-installed driver and the
// platform's serving layer; a test swaps a target's fixture to exercise
// another detection branch.
type lab struct {
	installation dynamic.Interface
	targets      map[string]dynamic.Interface
	// discoveries answers a cluster's version — the warm-up of its client
	// (Service.target) —, per apiserver; a cluster without one answers at once.
	discoveries map[string]*discoveryfake.FakeDiscovery
	mu          sync.Mutex // discoveries: list_clusters reads its clusters at once
	// zones is the DNS the targets' ClusterIssuer discovers its DNS-01
	// zone in: every cluster's base domain its own zone.
	zones *fakeZones
}

func newLab(t *testing.T, fixture string) *lab {
	t.Helper()
	l := &lab{installation: newFake(t, fixture, servingAPIs...), targets: map[string]dynamic.Interface{}, zones: &fakeZones{soa: map[string]bool{"acme.example.io.": true, "example.io.": true}}}
	// The installation's own cluster runs the Gateway API as an app of its own.
	l.add(t, l.installation, "targets/gateway-api.yaml")
	l.target(t, wc1APIServer, "wc1.yaml", servingAPIs...)
	l.target(t, wc2APIServer, "wc2.yaml")
	return l
}

// target sets what the cluster at apiServer shows (a fixture under
// testdata/targets, beside the fleet's ClusterIssuer of targets/issuer.yaml
// and the Gateway API of targets/gateway-api.yaml), with the APIs it does
// not serve.
func (l *lab) target(t *testing.T, apiServer, fixture string, absent ...schema.GroupVersionResource) *lab {
	t.Helper()
	dyn := newFake(t, filepath.Join("targets", fixture), absent...)
	for _, shared := range []struct {
		fixture string
		gvr     schema.GroupVersionResource
	}{{"issuer.yaml", detect.ClusterIssuerGVR}, {"gateway-api.yaml", detect.CRDGVR}} {
		for _, obj := range loadFixtures(t, filepath.Join("targets", shared.fixture)) {
			_, err := dyn.Resource(shared.gvr).Create(context.Background(), obj.(*unstructured.Unstructured), metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			require.NoError(t, err)
		}
	}
	l.targets[apiServer] = dyn
	return l
}

// withoutGatewayAPI takes the Gateway API away from the cluster at
// apiServer: a workload cluster created with kubectl-gs.
func (l *lab) withoutGatewayAPI(t *testing.T, apiServer string) *lab {
	t.Helper()
	err := l.targets[apiServer].Resource(detect.CRDGVR).Delete(context.Background(), detect.GatewayAPICRD, metav1.DeleteOptions{})
	require.NoError(t, err)
	return l
}

// fakeZones answers SOA lookups: a name in soa is a zone apex, one in
// servfail fails, every other name does not exist.
type fakeZones struct {
	soa, servfail map[string]bool
}

func (z *fakeZones) QuerySOA(_ context.Context, fqdn string) (dnsmessage.RCode, []string, error) {
	switch {
	case z.servfail[fqdn]:
		return dnsmessage.RCodeServerFailure, nil, nil
	case z.soa[fqdn]:
		return dnsmessage.RCodeSuccess, []string{fqdn}, nil
	}
	return dnsmessage.RCodeNameError, nil, nil
}

// discovery is the discovery of the cluster at apiServer.
func (l *lab) discovery(apiServer string) *discoveryfake.FakeDiscovery {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.discoveries == nil {
		l.discoveries = map[string]*discoveryfake.FakeDiscovery{}
	}
	d, ok := l.discoveries[apiServer]
	if !ok {
		d = &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{}}
		l.discoveries[apiServer] = d
	}
	return d
}

// coldFor makes the cluster at apiServer take d to answer its first
// request — the version its client is warmed with —, the way a cold
// connection does after a start; every later request answers at once.
func (l *lab) coldFor(apiServer string, d time.Duration) *lab {
	var once sync.Once
	l.discovery(apiServer).PrependReactor("get", "version", func(k8stesting.Action) (bool, runtime.Object, error) {
		once.Do(func() { time.Sleep(d) })
		return false, nil, nil
	})
	return l
}

// unreachable makes the cluster at apiServer unreadable as the caller.
func (l *lab) unreachable(apiServer string) *lab {
	delete(l.targets, apiServer)
	return l
}

// service builds the tools over the lab; the model-manager and serving
// namespaces default to the chart's. Options (WithChartReader) apply on top.
func (l *lab) service(cfg Config, opts ...Option) *Service {
	if cfg.ModelManagerNamespace == "" {
		cfg.ModelManagerNamespace = "agent-platform"
	}
	if cfg.ServingNamespace == "" {
		cfg.ServingNamespace = "model-serving"
	}
	if cfg.TenantServiceAccount == "" {
		cfg.TenantServiceAccount = compose.DefaultTenantServiceAccount // the lab is a Giant Swarm installation: the org's tenant exists
	}
	if cfg.CertificateIssuer == "" {
		cfg.CertificateIssuer = compose.DefaultCertificateIssuer // and runs cert-manager with the fleet's ClusterIssuer
	}
	return New(
		func(context.Context) (Clients, error) {
			return Clients{Dynamic: l.installation, Discovery: fakeDiscovery(true)}, nil
		},
		func(_ context.Context, apiServer string, _ []byte) (Clients, error) {
			dyn, ok := l.targets[apiServer]
			if !ok {
				return Clients{}, errors.New("connection refused")
			}
			return Clients{Dynamic: dyn, Discovery: l.discovery(apiServer)}, nil
		},
		cfg,
		append([]Option{WithSOAQuerier(l.zones)}, opts...)...,
	)
}

// fakeDiscovery is an apiserver's discovery that serves the Cluster API's
// group version, or one that does not (an installation without the KaaS
// components).
func fakeDiscovery(clusterAPI bool) discovery.DiscoveryInterface {
	d := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{}}
	byGroupVersion := map[string]*metav1.APIResourceList{}
	for gvr, list := range listKinds {
		if gvr.Group == ClusterAPIGroup && !clusterAPI {
			continue
		}
		gv := gvr.GroupVersion().String()
		if byGroupVersion[gv] == nil {
			byGroupVersion[gv] = &metav1.APIResourceList{GroupVersion: gv}
			d.Resources = append(d.Resources, byGroupVersion[gv])
		}
		byGroupVersion[gv].APIResources = append(byGroupVersion[gv].APIResources, metav1.APIResource{
			Name: gvr.Resource, Kind: strings.TrimSuffix(list, "List"), Namespaced: !clusterScoped[gvr],
		})
	}
	return d
}

// clusterScoped are the resources of listKinds that no namespace holds.
var clusterScoped = map[schema.GroupVersionResource]bool{
	detect.NodesGVR:             true,
	detect.ClusterPolicyGVR:     true,
	detect.MutatingWebhookGVR:   true,
	detect.ValidatingWebhookGVR: true,
	detect.ClusterIssuerGVR:     true,
	gatewayClassGVR:             true,
}

// assertGolden compares v's JSON with testdata/<name>.golden.json; -update
// rewrites the file. The golden files are the tools' output contract.
func assertGolden(t *testing.T, name string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	path := filepath.Join("testdata", name+".golden.json")
	if *update {
		require.NoError(t, os.WriteFile(path, got, 0o600))
	}
	want, err := os.ReadFile(path) //nolint:gosec // golden file named by the test
	require.NoError(t, err, "run with -update to create the golden file")
	assert.Equal(t, string(want), string(got))
}

func TestListClusters(t *testing.T) {
	l := newLab(t, "installation.yaml")
	l.add(t, l.installation, "cache-claim.yaml")
	svc := l.service(Config{Installation: "gazelle"})
	answer, err := svc.ListClusters(context.Background())
	require.NoError(t, err)
	clusters := answer.Clusters
	require.Len(t, clusters, 3)

	byName := map[string]Cluster{}
	for _, c := range clusters {
		byName[c.Name] = c
	}
	assert.True(t, byName["gazelle"].OwnCluster, "the installation's own cluster")
	assert.Equal(t, "giantswarm", byName["gazelle"].Organization, "organization from the org- namespace")
	assert.False(t, byName["wc1"].OwnCluster)
	assert.Equal(t, "acme", byName["wc1"].Organization, "organization from the label")
	assert.Equal(t, "31.0.0", byName["wc1"].ReleaseVersion)
	require.Len(t, byName["wc1"].PoolReleases, 1, "only wc1's pool release, by chart label and cluster label")
	assert.Equal(t, "0.3.0", byName["wc1"].PoolReleases[0].ChartVersion, "version from status.lastAttemptedRevision")
	require.Len(t, byName["wc2"].PoolReleases, 1)
	assert.Equal(t, "0.2.0", byName["wc2"].PoolReleases[0].ChartVersion, "version from the chart spec when nothing was attempted")
	assert.Nil(t, byName["wc2"].PoolReleases[0].Ready, "no Ready condition yet")
	assert.Nil(t, byName["wc1"].CommitTarget, "commit mode is not available in this stage")
	assert.Equal(t, detect.Component{Status: detect.StatusAbsent}, byName["wc1"].GPUOperator.Component, "Flatcar nodes, no operator")
	assert.Equal(t, detect.Component{Status: detect.StatusAbsent}, byName["wc1"].Serving.Component, "the serving APIs are not served")
	assert.Equal(t, detect.StatusAbsent, byName["wc2"].GPUOperator.Status, "a pre-installed driver label is not an operator")
	assert.Equal(t, detect.ProviderChart, byName["wc2"].Serving.Provider, "the platform's discovery ConfigMap")
	assert.Equal(t, []string{"discovery ConfigMap agent-platform/agent-platform-model-serving", "llmisvc API serving.kserve.io/v1alpha1 served"}, byName["wc2"].Serving.Evidence)
	assert.Equal(t, detect.StatusAbsent, byName["gazelle"].GPUOperator.Status, "the installation's own cluster is read through the installation")
	require.Len(t, byName["gazelle"].Serving.Readiness.CacheClaims, 1, "the model cache claims with their zones under serving readiness (giantswarm/cluster-manager#59, #71)")
	claim := byName["gazelle"].Serving.Readiness.CacheClaims[0]
	assert.Equal(t, "hf-cache", claim.Name)
	assert.Equal(t, "eu-central-1b", claim.Zone)
	assert.Equal(t, "500Gi", claim.Capacity, "and what each is billed for (giantswarm/cluster-manager#83)")
	require.NotNil(t, claim.Price)
	assert.InDelta(t, 65.45, claim.Price.MonthlyUSD, 1e-9, "priced in the cluster's region")
	assert.False(t, claim.Mounted, "no slice release of cluster-manager's mounts it")
	assert.Equal(t, []*detect.CacheClaim{}, byName["wc1"].Serving.Readiness.CacheClaims, "no claim on wc1: an empty list, not null")
	assert.Nil(t, byName["gazelle"].Serving.Readiness.Cache, "no slice release of cluster-manager's: the slice's cache setting is unknown")

	assertGolden(t, "list_clusters", clusters)
}

func TestListClustersWithoutInstallationName(t *testing.T) {
	svc := newLab(t, "installation.yaml").service(Config{})
	answer, err := svc.ListClusters(context.Background())
	require.NoError(t, err)
	clusters := answer.Clusters
	for _, c := range clusters {
		assert.False(t, c.OwnCluster, "no installation name: no cluster is claimed as the installation's own")
	}
}

func TestListNodePools(t *testing.T) {
	svc := newLab(t, "installation.yaml").service(Config{Installation: "gazelle"})
	pools, err := svc.ListNodePools(context.Background(), "wc1", "")
	require.NoError(t, err)
	assert.Equal(t, "org-acme", pools.Namespace, "the namespace is found from the name")
	assert.Equal(t, "v1.31.4", pools.ControlPlaneVersion, "from the control plane object")
	require.Len(t, pools.NodePools, 2, "wc1's pools only")

	gpu := pools.NodePools[1]
	assert.Equal(t, "wc1-gpu-a10g", gpu.Name)
	assert.Equal(t, "v1.31.4", gpu.Version)
	assert.Equal(t, "v1.31.4", gpu.ControlPlaneVersion, "the two versions are two fields")
	assert.Equal(t, int64(2), gpu.Replicas)
	assert.Equal(t, int64(2), gpu.ReadyReplicas)
	assert.Equal(t, []string{"g5.2xlarge", "g5.xlarge"}, gpu.InstanceTypes, "Karpenter requirements")
	assert.Equal(t, "nvidia-a10g", gpu.Accelerator, "from the owning release's values")
	assert.Equal(t, &ReleaseRef{Name: "wc1-gpu-a10g", Namespace: "org-acme"}, gpu.OwnerRelease)

	def := pools.NodePools[0]
	assert.Equal(t, "wc1-def00", def.Name)
	assert.Equal(t, "v1.30.8", def.Version, "a pool behind the control plane is reported as it is, without a verdict")
	assert.Equal(t, []string{"m5.xlarge"}, def.InstanceTypes, "launch template")
	assert.Empty(t, def.Accelerator)
	assert.Nil(t, def.OwnerRelease, "made by other means")

	assertGolden(t, "list_node_pools", pools)
}

func TestListNodePoolsFallsBackToTheReleaseCR(t *testing.T) {
	svc := newLab(t, "installation.yaml").service(Config{})
	pools, err := svc.ListNodePools(context.Background(), "wc2", "org-acme")
	require.NoError(t, err)
	assert.Equal(t, "v1.30.8", pools.ControlPlaneVersion, "the Release CR's kubernetes component when the control plane object is unreadable")
	require.Len(t, pools.NodePools, 1)
	assert.Equal(t, []string{}, pools.NodePools[0].InstanceTypes, "unreadable infrastructure: empty, not an error")
	assert.Equal(t, int64(0), pools.NodePools[0].Replicas, "no spec.replicas")
}

func TestListNodePoolsUnknownCluster(t *testing.T) {
	svc := newLab(t, "installation.yaml").service(Config{})
	_, err := svc.ListNodePools(context.Background(), "nope", "")
	var notFound *ErrNotFound
	require.True(t, errors.As(err, &notFound), err)
	_, err = svc.ListNodePools(context.Background(), "wc1", "org-other")
	require.True(t, errors.As(err, &notFound), err)
}

func TestRequirementValues(t *testing.T) {
	spec := map[string]any{
		"a": []any{map[string]any{"key": "x", "values": []any{"1"}}},
		"b": map[string]any{"c": map[string]any{"key": "x", "values": []any{"2", 3}}},
	}
	assert.ElementsMatch(t, []string{"1", "2"}, requirementValues(spec, "x"))
	assert.Empty(t, requirementValues(spec, "y"))
}
