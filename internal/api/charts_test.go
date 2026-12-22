package api

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/cluster-manager/internal/registry"
	"github.com/giantswarm/cluster-manager/internal/tools"
)

// oneChart is a chart reader holding one chart at two versions.
type oneChart struct{ calls int }

func (c *oneChart) Tags(context.Context, registry.Ref) ([]string, error) {
	c.calls++
	return []string{"1.0.0", "1.1.0-rc.1", "latest"}, nil
}

func (c *oneChart) Chart(_ context.Context, ref registry.Ref, version string) (*registry.Chart, error) {
	c.calls++
	if version != "1.0.0" {
		return nil, fmt.Errorf("pull %s %s: HTTP 404", ref, version)
	}
	return &registry.Chart{Ref: ref, Version: version, Files: map[string][]byte{
		"values.yaml":           []byte("# The greeting.\ngreeting: hello\n"),
		"values.schema.json":    []byte(`{"type": "object", "properties": {"greeting": {"$ref": "schemas/greeting.json"}}}`),
		"schemas/greeting.json": []byte(`{"type": "string"}`),
	}}, nil
}

func chartServer(t *testing.T, reader *oneChart) *handlersServer {
	t.Helper()
	allowed, err := registry.NewAllowList([]string{registry.DefaultRegistry})
	require.NoError(t, err)
	svc := tools.New(nil, nil, tools.Config{}, tools.WithChartReader(reader), tools.WithRegistries(allowed))
	return &handlersServer{NewMCPServer(svc, "test")}
}

const helloChart = "oci://gsoci.azurecr.io/charts/giantswarm/hello"

func TestChartTools(t *testing.T) {
	srv := chartServer(t, &oneChart{})

	text, isErr := callTool(t, srv, ToolListChartVersions, map[string]any{argChart: helloChart})
	require.False(t, isErr, text)
	assert.JSONEq(t, `{"chart": "`+helloChart+`", "versions": ["1.0.0"], "latestStable": "1.0.0", "prereleases": false, "ignoredTags": 1}`, text)

	text, isErr = callTool(t, srv, ToolListChartVersions, map[string]any{argChart: helloChart, argPrereleases: true})
	require.False(t, isErr, text)
	assert.Contains(t, text, `"versions":["1.1.0-rc.1","1.0.0"]`)

	text, isErr = callTool(t, srv, ToolGetChartDefaultValues, map[string]any{argChart: helloChart, argVersion: "1.0.0"})
	require.False(t, isErr, text)
	assert.JSONEq(t, `{"chart": "`+helloChart+`", "version": "1.0.0", "hasValues": true, "values": "# The greeting.\ngreeting: hello\n"}`, text)

	text, isErr = callTool(t, srv, ToolGetChartValuesSchema, map[string]any{argChart: helloChart, argVersion: "1.0.0"})
	require.False(t, isErr, text)
	var schema struct {
		HasSchema bool           `json:"hasSchema"`
		Schema    map[string]any `json:"schema"`
		Refs      map[string]any `json:"refs"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &schema))
	assert.True(t, schema.HasSchema)
	assert.Equal(t, "object", schema.Schema["type"])
	assert.Equal(t, map[string]any{"schemas/greeting.json": map[string]any{"type": "string"}}, schema.Refs)
}

func TestChartToolsRefuseRegistriesOffTheAllowList(t *testing.T) {
	reader := &oneChart{}
	srv := chartServer(t, reader)
	for _, tool := range []string{ToolListChartVersions, ToolGetChartDefaultValues, ToolGetChartValuesSchema} {
		text, isErr := callTool(t, srv, tool, map[string]any{argChart: "oci://registry.example.com/charts/hello", argVersion: "1.0.0"})
		assert.True(t, isErr, "%s: %s", tool, text)
		assert.Contains(t, text, "registry registry.example.com is not allowed", tool)

		text, isErr = callTool(t, srv, tool, map[string]any{argChart: "gsoci.azurecr.io/charts/hello", argVersion: "1.0.0"})
		assert.True(t, isErr, "%s: %s", tool, text)
		assert.Contains(t, text, "want oci://<registry>/<repository>", tool)
	}
	assert.Zero(t, reader.calls, "no registry is contacted for a refused chart")
}
