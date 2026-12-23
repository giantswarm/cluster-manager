package api

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	brandmcpgo "github.com/giantswarm/mcp-toolkit/brand/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/giantswarm/cluster-manager/internal/compose"
	"github.com/giantswarm/cluster-manager/internal/detect"
	"github.com/giantswarm/cluster-manager/internal/tools"
)

type messageHandler interface {
	HandleMessage(ctx context.Context, message json.RawMessage) mcp.JSONRPCMessage
}

func rpc(t *testing.T, srv messageHandler, method string, params map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	require.NoError(t, err)
	out, err := json.Marshal(srv.HandleMessage(context.Background(), raw))
	require.NoError(t, err)
	var parsed struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(out, &parsed))
	require.Nil(t, parsed.Error, string(out))
	return parsed.Result
}

func callTool(t *testing.T, srv messageHandler, name string, args map[string]any) (string, bool) {
	t.Helper()
	result := rpc(t, srv, "tools/call", map[string]any{"name": name, "arguments": args})
	var parsed struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(result, &parsed))
	require.NotEmpty(t, parsed.Content, string(result))
	return parsed.Content[0].Text, parsed.IsError
}

func cluster(name, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta1", "kind": "Cluster",
		"metadata": map[string]any{"name": name, "namespace": namespace, "labels": map[string]any{"release.giantswarm.io/version": "31.0.0"}},
	}}
}

func newServer(t *testing.T) *handlersServer {
	t.Helper()
	return newServerWithClusterAPI(t, true)
}

// newServerWithClusterAPI builds the server over two clusters; without the
// Cluster API the discovery serves nothing, as an installation without the
// KaaS components does.
func newServerWithClusterAPI(t *testing.T, clusterAPI bool) *handlersServer {
	t.Helper()
	return &handlersServer{buildServer(clusterAPI)}
}

func buildServer(clusterAPI bool) *mcpserver.MCPServer {
	disc := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{}}
	if clusterAPI {
		disc.Resources = []*metav1.APIResourceList{{GroupVersion: tools.ClusterGVR.GroupVersion().String(), APIResources: []metav1.APIResource{{Name: tools.ClusterGVR.Resource, Kind: "Cluster", Namespaced: true}}}}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		tools.ClusterGVR: "ClusterList", tools.MachinePoolGVR: "MachinePoolList", tools.HelmReleaseGVR: "HelmReleaseList", tools.ReleaseGVR: "ReleaseList",
		tools.AppGVR: "AppList", tools.ConfigMapGVR: "ConfigMapList", compose.SecretGVR: "SecretList", compose.OCIRepositoryGVR: "OCIRepositoryList",
		detect.NodesGVR: "NodeList", detect.DeploymentGVR: "DeploymentList", detect.ClusterPolicyGVR: "ClusterPolicyList", detect.LLMISVCGVR: "LLMInferenceServiceList", detect.LLMISVCConfigResource.WithVersion("v1alpha2"): "LLMInferenceServiceConfigList", detect.DaemonSetGVR: "DaemonSetList", detect.NodeClaimGVR: "NodeClaimList", detect.GatewayGVR: "GatewayList", detect.PersistentVolumeClaimGVR: "PersistentVolumeClaimList",
	}, cluster("gazelle", "org-giantswarm"), cluster("wc1", "org-acme"))
	svc := tools.New(func(context.Context) (tools.Clients, error) { return tools.Clients{Dynamic: dyn, Discovery: disc}, nil }, nil, tools.Config{Installation: "gazelle"})
	return NewMCPServer(svc, "test")
}

type handlersServer struct{ messageHandler }

func TestToolsListAndSchemas(t *testing.T) {
	srv := newServer(t)
	var listed struct {
		Tools []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
			Annotations map[string]any `json:"annotations"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(rpc(t, srv, "tools/list", nil), &listed))
	names := map[string]bool{}
	writes := map[string]bool{ToolCreateCluster: false, ToolDeleteCluster: true, ToolCreateNodePool: false, ToolDeleteNodePool: true, ToolEnableModelServing: false, ToolDisableModelServing: true, ToolRemoveModelCache: true, ToolDeployApp: false, ToolDeleteAppDeployment: true}
	for _, tool := range listed.Tools {
		names[tool.Name] = true
		destructive, isWrite := writes[tool.Name]
		if !isWrite {
			assert.Equal(t, true, tool.Annotations["readOnlyHint"], "%s is read-only", tool.Name)
			continue
		}
		assert.NotEqual(t, true, tool.Annotations["readOnlyHint"], "%s writes", tool.Name)
		assert.Equal(t, destructive, tool.Annotations["destructiveHint"], "%s destructive", tool.Name)
		assert.Equal(t, true, tool.Annotations["idempotentHint"], "%s is idempotent: the re-run is the update", tool.Name)
		props := tool.InputSchema["properties"].(map[string]any)
		assert.Equal(t, []any{"apply", "commit"}, props["mode"].(map[string]any)["enum"], "%s offers both modes in the schema", tool.Name)
		assert.Equal(t, "apply", props["mode"].(map[string]any)["default"])
		if tool.Name == ToolCreateNodePool {
			assert.Equal(t, "array", props[argZones].(map[string]any)["type"], "zones is a list of the cluster's node-subnet zones")
		}
		if tool.Name == ToolCreateCluster {
			assert.Equal(t, "object", props[argValues].(map[string]any)["type"], "values are checked against the release chart's schema, not parsed from a string")
			assert.ElementsMatch(t, []any{argOrganization, argName, argProvider}, tool.InputSchema["required"])
		}
		if tool.Name == ToolDeleteCluster {
			assert.ElementsMatch(t, []any{argOrganization, argName}, tool.InputSchema["required"])
		}
		if tool.Name == ToolCreateNodePool || tool.Name == ToolEnableModelServing {
			assert.Equal(t, false, props[argCache].(map[string]any)["default"], "%s: the model cache is off until asked for (giantswarm/cluster-manager#86)", tool.Name)
		}
	}
	assert.Len(t, listed.Tools, len(ToolNames()))
	for _, want := range ToolNames() {
		assert.True(t, names[want], "tool %s missing", want)
	}
}

func TestWriteToolsRefuseCommitMode(t *testing.T) {
	srv := newServer(t)
	for _, tool := range []string{ToolCreateNodePool, ToolDeleteNodePool} {
		text, isErr := callTool(t, srv, tool, map[string]any{"cluster": "wc1", "name": "gpu-l4", "mode": "commit"})
		assert.True(t, isErr, "%s: %s", tool, text)
		assert.Contains(t, text, "mode commit", tool)
		assert.Contains(t, text, "use mode apply", tool)
	}
}

func TestGetInfo(t *testing.T) {
	text, isErr := callTool(t, newServer(t), ToolGetInfo, nil)
	require.False(t, isErr, text)
	var info Info
	require.NoError(t, json.Unmarshal([]byte(text), &info))
	assert.Equal(t, "test", info.Version)
	assert.True(t, info.Modes.Apply)
	assert.False(t, info.Modes.Commit, "commit mode follows the epic's first proof")
	assert.Equal(t, []string{ToolCreateCluster, ToolDeleteCluster, ToolCreateNodePool, ToolDeleteNodePool, ToolDeployApp, ToolDeleteAppDeployment, ToolCheckAppDeployment, ToolCheckAppDeletion}, info.Modes.CommitTools)
	assert.Equal(t, ToolNames(), info.Tools)
}

func TestListClustersAndNodePools(t *testing.T) {
	srv := newServer(t)
	text, isErr := callTool(t, srv, ToolListClusters, nil)
	require.False(t, isErr, text)
	var clusters struct {
		Clusters []tools.Cluster `json:"clusters"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &clusters))
	require.Len(t, clusters.Clusters, 2)
	assert.True(t, clusters.Clusters[1].OwnCluster)

	text, isErr = callTool(t, srv, ToolListNodePools, map[string]any{"cluster": "wc1"})
	require.False(t, isErr, text)
	var pools tools.NodePools
	require.NoError(t, json.Unmarshal([]byte(text), &pools))
	assert.Equal(t, "org-acme", pools.Namespace)
	assert.Empty(t, pools.NodePools)

	text, isErr = callTool(t, srv, ToolListNodePools, map[string]any{"cluster": "nope"})
	require.True(t, isErr)
	assert.Contains(t, text, "cluster nope not found")
	assert.Contains(t, text, "list_clusters", "the error points at the tool that names the clusters")

	text, isErr = callTool(t, srv, ToolListNodePools, nil)
	require.True(t, isErr, "cluster is required")
	assert.Contains(t, text, "cluster")
}

// TestErrResultRefused (giantswarm/cluster-manager#41): a refusal with a
// structured block answers two text contents — the message, then the block
// as JSON — so the portal renders it without parsing prose.
func TestErrResultRefused(t *testing.T) {
	res := errResult(&tools.ErrRefused{Reason: "node pool x still runs 1 busy node(s)", Refused: &tools.Refused{Nodes: []string{"ip-10-0-1-1"}, Idle: []string{"ip-10-0-1-2"}, Models: []string{}, Hint: "h", ReadFrom: "cluster"}})
	assert.True(t, res.IsError)
	require.Len(t, res.Content, 2)
	assert.Equal(t, "node pool x still runs 1 busy node(s)", res.Content[0].(mcp.TextContent).Text)
	assert.JSONEq(t, `{"refused":{"nodes":["ip-10-0-1-1"],"idle":["ip-10-0-1-2"],"models":[],"hint":"h","readFrom":"cluster"},"message":"node pool x still runs 1 busy node(s)"}`, res.Content[1].(mcp.TextContent).Text)
	structured, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	assert.JSONEq(t, res.Content[1].(mcp.TextContent).Text, string(structured))

	plain := errResult(&tools.ErrRefused{Reason: "mode commit is not available"})
	assert.True(t, plain.IsError)
	assert.Len(t, plain.Content, 1, "a refusal without a block stays one text")
}

// TestErrResultNamesTheMissingGrant: a missing grant answers the reason,
// then the structured grant_required, also serialized as a second text.
func TestErrResultNamesTheMissingGrant(t *testing.T) {
	res := errResult(fmt.Errorf("create: %w", &tools.ErrGrantRequired{App: "github", Reason: "grant it"}))
	require.True(t, res.IsError)
	require.Len(t, res.Content, 2)
	require.Equal(t, "grant_required: grant it", res.Content[0].(mcp.TextContent).Text)
	require.JSONEq(t, `{"status":"grant_required","apps":["github"],"message":"grant it"}`, res.Content[1].(mcp.TextContent).Text)
	raw, err := json.Marshal(res)
	require.NoError(t, err)
	var wire struct {
		StructuredContent map[string]any `json:"structuredContent"`
	}
	require.NoError(t, json.Unmarshal(raw, &wire))
	require.Equal(t, map[string]any{"status": "grant_required", "apps": []any{"github"}, "message": "grant it"}, wire.StructuredContent)
}

// TestErrResultNotFound (giantswarm/cluster-manager#167): delete_cluster's
// "nothing of it is left" answers the message, then {"notFound": …} as JSON;
// a plain not-found stays one text.
func TestErrResultNotFound(t *testing.T) {
	res := errResult(&tools.ErrNotFound{What: "cluster org-acme/dev01 (nothing of it is left)", NotFound: &tools.NotFound{Cluster: "dev01", Namespace: "org-acme", NothingLeft: true}})
	assert.True(t, res.IsError)
	require.Len(t, res.Content, 2)
	assert.Equal(t, "cluster org-acme/dev01 (nothing of it is left) not found: list_clusters names the clusters you may see", res.Content[0].(mcp.TextContent).Text)
	assert.JSONEq(t, `{"notFound":{"cluster":"dev01","namespace":"org-acme","nothingLeft":true},"message":"cluster org-acme/dev01 (nothing of it is left) not found: list_clusters names the clusters you may see"}`, res.Content[1].(mcp.TextContent).Text)
	structured, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	assert.JSONEq(t, res.Content[1].(mcp.TextContent).Text, string(structured))

	plain := errResult(&tools.ErrNotFound{What: "cluster nope"})
	assert.True(t, plain.IsError)
	assert.Len(t, plain.Content, 1, "a not-found without a block stays one text")
}

// The initialize result advertises the Giant Swarm logo as the server's icon,
// which muster stores on the MCPServer and the developer portal shows.
func TestNewMCPServer_AdvertisesTheGiantSwarmIcon(t *testing.T) {
	initReq := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	raw, err := json.Marshal(NewMCPServer(nil, "test").HandleMessage(t.Context(), initReq))
	require.NoError(t, err)
	var resp struct {
		Result mcp.InitializeResult `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw, &resp), string(raw))
	assert.Equal(t, "cluster-manager", resp.Result.ServerInfo.Name)
	assert.Equal(t, []mcp.Icon{brandmcpgo.GiantSwarmIcon()}, resp.Result.ServerInfo.Icons)
}

// TestDeployAppMarksItsSecretsWriteOnly: the secret values and the registry
// credential are writeOnly in the input schema, so muster's approval page
// shows them hidden.
func TestDeployAppMarksItsSecretsWriteOnly(t *testing.T) {
	var tool *mcp.Tool
	for _, tl := range buildServer(true).ListTools() {
		if tl.Tool.Name == ToolDeployApp {
			tool = &tl.Tool
		}
	}
	require.NotNil(t, tool)
	for _, arg := range []string{argSecretValues, argRegistryUsername, argRegistryPassword} {
		prop, _ := tool.InputSchema.Properties[arg].(map[string]any)
		assert.Equal(t, true, prop["writeOnly"], arg)
	}
	prop, _ := tool.InputSchema.Properties[argValues].(map[string]any)
	assert.Nil(t, prop["writeOnly"], "the values are shown")
}

// TestCheckToolsTakeTheWritesInputLessDryRun: check_app_deployment and
// check_app_deletion take deploy_app's and delete_app_deployment's input
// without dryRun — a check always dry-runs —, the secrets writeOnly.
func TestCheckToolsTakeTheWritesInputLessDryRun(t *testing.T) {
	byName := map[string]mcp.Tool{}
	for _, tl := range buildServer(true).ListTools() {
		byName[tl.Tool.Name] = tl.Tool
	}
	for check, write := range map[string]string{ToolCheckAppDeployment: ToolDeployApp, ToolCheckAppDeletion: ToolDeleteAppDeployment} {
		c, w := byName[check], byName[write]
		require.NotEmpty(t, c.Name, check)
		assert.NotContains(t, c.InputSchema.Properties, argDryRun, check)
		for arg, prop := range w.InputSchema.Properties {
			if arg == argDryRun || arg == argMode {
				continue
			}
			assert.Equal(t, prop, c.InputSchema.Properties[arg], "%s: %s as %s takes it", check, arg, write)
		}
		assert.Len(t, c.InputSchema.Properties, len(w.InputSchema.Properties)-1, check)
		assert.Equal(t, w.InputSchema.Required, c.InputSchema.Required, check)
		assert.Equal(t, mcp.ToBoolPtr(true), c.Annotations.ReadOnlyHint, check)
	}
}

// TestCheckToolsRefuseInTheDryRunsWords: a check's refusal is the write's
// dry run's, word for word, also when it is given dryRun false.
func TestCheckToolsRefuseInTheDryRunsWords(t *testing.T) {
	srv := newServer(t)
	for check, tc := range map[string]struct {
		write string
		args  map[string]any
	}{
		ToolCheckAppDeployment: {ToolDeployApp, map[string]any{"cluster": "wc1", "chart": "oci://gsoci.azurecr.io/charts/giantswarm/hello", "version": "1.0.0", "targetNamespace": "hello"}},
		ToolCheckAppDeletion:   {ToolDeleteAppDeployment, map[string]any{"cluster": "nope", "name": "hello"}},
	} {
		dryArgs := map[string]any{"dryRun": true}
		checkArgs := map[string]any{"dryRun": false}
		for k, v := range tc.args {
			dryArgs[k], checkArgs[k] = v, v
		}
		dry, dryErr := callTool(t, srv, tc.write, dryArgs)
		got, checkErr := callTool(t, srv, check, checkArgs)
		require.True(t, dryErr, dry)
		require.True(t, checkErr, got)
		assert.Equal(t, dry, got, check)
	}
}
