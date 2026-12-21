package tools

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/cluster-manager/internal/compose"
	"github.com/giantswarm/cluster-manager/internal/registry"
)

// fakeCharts is a compose.ChartReader over charts held in memory: the
// registry as the tests need it — the agent-platform meta chart at the
// fixture's platform version naming the connectivity chart and its range, and
// the connectivity chart's releases with their shipped presets.
type fakeCharts struct {
	charts map[string]map[string]*registry.Chart
}

func (f *fakeCharts) add(url, version string, files map[string]string) *fakeCharts {
	ref, err := registry.ParseRef(url)
	if err != nil {
		panic(err)
	}
	if f.charts == nil {
		f.charts = map[string]map[string]*registry.Chart{}
	}
	if f.charts[ref.Path] == nil {
		f.charts[ref.Path] = map[string]*registry.Chart{}
	}
	chart := &registry.Chart{Ref: ref, Version: version, Files: map[string][]byte{}}
	for name, content := range files {
		chart.Files[name] = []byte(content)
	}
	f.charts[ref.Path][version] = chart
	return f
}

func (f *fakeCharts) Tags(_ context.Context, ref registry.Ref) ([]string, error) {
	versions, ok := f.charts[ref.Path]
	if !ok {
		return nil, fmt.Errorf("list tags of %s: HTTP 404", ref)
	}
	tags := make([]string, 0, len(versions))
	for v := range versions {
		tags = append(tags, v)
	}
	return tags, nil
}

func (f *fakeCharts) Chart(_ context.Context, ref registry.Ref, version string) (*registry.Chart, error) {
	chart, ok := f.charts[ref.Path][version]
	if !ok {
		return nil, fmt.Errorf("pull %s %s: HTTP 404", ref, version)
	}
	return chart, nil
}

const connectivityChartURL = "oci://gsoci.azurecr.io/charts/giantswarm/agent-platform-connectivity"

// The fixture's platform runs agent-platform 4.85.0 (installation.yaml);
// the connectivity range resolves to 4.86.0, which ships the resized L4
// preset, a 14B preset no L4 hosts and a preset only a 2xlarge hosts.
func shippedPresetCharts() *fakeCharts {
	return (&fakeCharts{}).
		// The meta chart's runtime images: the configs' fast set and the
		// pre-pull's images (giantswarm/llm-d#29).
		add(compose.SliceChartURL, "4.85.0", map[string]string{"values.yaml": "components:\n  agent-platform-connectivity:\n    chart: agent-platform-connectivity\n    repository: oci://gsoci.azurecr.io/charts/giantswarm\n    versionRange: \">=4.0.0 <5.0.0\"\n" +
			"kserve-runtime-configs:\n  kserve:\n    llmisvcConfigs:\n      imageRegistry: gsoci.azurecr.io/giantswarm/llm-d-fast/\n      images:\n        kserve-config-llm-template: {main: gsoci.azurecr.io/giantswarm/llm-d-fast/llm-d-cuda:v0.8.0}\n" +
			"modelServing:\n  prepull:\n    images:\n      - gsoci.azurecr.io/giantswarm/storage-initializer:v0.21.0\n      - gsoci.azurecr.io/giantswarm/llm-d-fast/llm-d-cuda:v0.8.0\n"}).
		add(connectivityChartURL, "4.85.0", map[string]string{"files/model-serving/presets/qwen3-4b-instruct.yaml": presetDoc("qwen3-4b-instruct", "Qwen3 4B Instruct", "Qwen/Qwen3-4B-Instruct-2507", "2", "10Gi", 8, 12)}).
		add(connectivityChartURL, "4.86.0", map[string]string{
			// The cache claim's defaults: 100Gi on the chart's own class, gp3 at
			// 500 MiB/s and the tier's 3000 IOPS (giantswarm/cluster-manager#83);
			// the pre-pull's images (giantswarm/agent-platform#812).
			"values.yaml": "modelServing:\n  cache:\n    enabled: true\n    pvc:\n      name: hf-cache\n      size: 100Gi\n    storageClass:\n      create: true\n      provisioner: ebs.csi.aws.com\n      parameters:\n        type: gp3\n        iops: \"3000\"\n        throughput: \"500\"\n  prepull:\n    enabled: true\n    images:\n      - gsoci.azurecr.io/giantswarm/storage-initializer:v0.21.0\n      - gsoci.azurecr.io/giantswarm/llm-d-fast/llm-d-cuda:v0.8.0\n",
			"files/model-serving/presets/qwen3-8b-fp8.yaml": presetDoc("qwen3-8b-fp8", "Qwen3 8B FP8", "Qwen/Qwen3-8B-FP8", "2", "10Gi", 9, 12),
			"files/model-serving/presets/qwen3-14b.yaml":    presetDoc("qwen3-14b", "Qwen3 14B", "Qwen/Qwen3-14B", "4", "48Gi", 28, 30),
			"files/model-serving/presets/wide-l4.yaml":      presetDoc("wide-l4", "Wide L4 recipe", "acme/wide-9b", "4", "16Gi", 8, 12),
		}).
		add(connectivityChartURL, "5.0.0", map[string]string{})
}

func presetDoc(name, display, model, cpu, memory string, weights, overhead int) string {
	return fmt.Sprintf(`apiVersion: agent-platform.giantswarm.io/v1alpha1
kind: ServingPreset
metadata:
  name: %s
spec:
  displayName: %s
  model:
    id: %s
  resources:
    gpus: 1
    requests:
      cpu: %q
      memory: %s
  requirements:
    weightsGiB: %d
    overheadGiB: %d
`, name, display, model, cpu, memory, weights, overhead)
}

const demoChartURL = "oci://gsoci.azurecr.io/charts/giantswarm/demo"

// countingCharts counts the calls to the chart reader it wraps.
type countingCharts struct {
	compose.ChartReader
	calls int
}

func (c *countingCharts) Tags(ctx context.Context, ref registry.Ref) ([]string, error) {
	c.calls++
	return c.ChartReader.Tags(ctx, ref)
}

func (c *countingCharts) Chart(ctx context.Context, ref registry.Ref, version string) (*registry.Chart, error) {
	c.calls++
	return c.ChartReader.Chart(ctx, ref, version)
}

const demoValues = "# Replicas of the demo.\nreplicas: 1 # one is enough\n\n# image:\n#   tag: latest\n"

func demoCharts() *countingCharts {
	f := &fakeCharts{}
	for _, v := range []string{"1.2.0", "1.10.0", "1.10.1-rc.1", "2.0.0-alpha.1", "latest", "v3.0.0", "0.9.0", "sha256-abc"} {
		f.add(demoChartURL, v, nil)
	}
	f.add(demoChartURL, "1.0.0", map[string]string{"values.yaml": demoValues})
	f.add(demoChartURL, "1.1.0", map[string]string{
		"values.schema.json": `{"type": "object", "properties": {"image": {"$ref": "schemas/image.json"}}}`,
		"schemas/image.json": `{"type": "object", "properties": {"tag": {"$ref": "tag.json"}}}`,
		"schemas/tag.json":   `{"type": "string"}`,
	})
	f.add(demoChartURL, "1.1.1", map[string]string{
		"values.schema.json": `{"type": "object", "properties": {"a": {"$ref": "file:///etc/passwd"}}}`,
	})
	return &countingCharts{ChartReader: f}
}

func chartService(t *testing.T, charts compose.ChartReader, hosts ...string) *Service {
	t.Helper()
	allowed, err := registry.NewAllowList(hosts)
	require.NoError(t, err)
	return New(nil, nil, Config{}, WithChartReader(charts), WithRegistries(allowed))
}

func TestListChartVersions(t *testing.T) {
	charts := demoCharts()
	s := chartService(t, charts, "gsoci.azurecr.io")

	stable, err := s.ListChartVersions(context.Background(), demoChartURL, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"1.10.0", "1.2.0", "1.1.1", "1.1.0", "1.0.0", "0.9.0"}, stable.Versions, "semver order, newest first, no pre-releases")
	assert.Equal(t, "1.10.0", stable.LatestStable)
	assert.Equal(t, 3, stable.IgnoredTags, "latest, v3.0.0 and the digest tag are no strict semver")
	assert.False(t, stable.Prereleases)
	assert.Equal(t, demoChartURL, stable.Chart)

	all, err := s.ListChartVersions(context.Background(), demoChartURL, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"2.0.0-alpha.1", "1.10.1-rc.1", "1.10.0", "1.2.0", "1.1.1", "1.1.0", "1.0.0", "0.9.0"}, all.Versions)
	assert.Equal(t, "1.10.0", all.LatestStable, "a pre-release is never the latest stable")
}

func TestListChartVersionsWithoutStable(t *testing.T) {
	charts := &countingCharts{ChartReader: (&fakeCharts{}).add(demoChartURL, "0.1.0-rc.1", nil)}
	s := chartService(t, charts, "gsoci.azurecr.io")
	out, err := s.ListChartVersions(context.Background(), demoChartURL, false)
	require.NoError(t, err)
	assert.Empty(t, out.Versions)
	assert.NotNil(t, out.Versions, "an empty list, not null")
	assert.Empty(t, out.LatestStable)
}

func TestGetChartDefaultValues(t *testing.T) {
	s := chartService(t, demoCharts(), "gsoci.azurecr.io")

	out, err := s.GetChartDefaultValues(context.Background(), demoChartURL, "1.0.0")
	require.NoError(t, err)
	assert.True(t, out.HasValues)
	assert.Equal(t, demoValues, out.Values, "verbatim, comments kept")
	assert.Empty(t, out.Note)

	none, err := s.GetChartDefaultValues(context.Background(), demoChartURL, "1.2.0")
	require.NoError(t, err)
	assert.False(t, none.HasValues)
	assert.Empty(t, none.Values)
	assert.Contains(t, none.Note, "no values.yaml")
}

func TestGetChartValuesSchema(t *testing.T) {
	s := chartService(t, demoCharts(), "gsoci.azurecr.io")

	out, err := s.GetChartValuesSchema(context.Background(), demoChartURL, "1.1.0")
	require.NoError(t, err)
	assert.True(t, out.HasSchema)
	assert.Equal(t, "object", out.Schema.(map[string]any)["type"])
	assert.ElementsMatch(t, []string{"schemas/image.json", "schemas/tag.json"}, keys(out.Refs), "the referenced archive files, by path, not bundled")
	assert.Equal(t, map[string]any{"type": "string"}, out.Refs["schemas/tag.json"])

	none, err := s.GetChartValuesSchema(context.Background(), demoChartURL, "1.0.0")
	require.NoError(t, err)
	assert.False(t, none.HasSchema)
	assert.Nil(t, none.Schema)
	assert.Contains(t, none.Note, "no values.schema.json")

	assert.True(t, out.Compiles)

	// A reference out of the archive: the document as shipped, nothing
	// resolved, and why it does not compile.
	refused, err := s.GetChartValuesSchema(context.Background(), demoChartURL, "1.1.1")
	require.NoError(t, err)
	assert.True(t, refused.HasSchema)
	assert.False(t, refused.Compiles)
	assert.Nil(t, refused.Refs)
	assert.Contains(t, refused.Note, "file:///etc/passwd")
	assert.Contains(t, refused.Note, "inside the chart archive")
	ref := refused.Schema.(map[string]any)["properties"].(map[string]any)["a"].(map[string]any)["$ref"]
	assert.Equal(t, "file:///etc/passwd", ref, "the reference as written, never followed")
}

func TestChartToolsRefuse(t *testing.T) {
	calls := []struct {
		name string
		call func(s *Service, chart, version string) error
	}{
		{"list_chart_versions", func(s *Service, chart, _ string) error {
			_, err := s.ListChartVersions(context.Background(), chart, true)
			return err
		}},
		{"get_chart_default_values", func(s *Service, chart, version string) error {
			_, err := s.GetChartDefaultValues(context.Background(), chart, version)
			return err
		}},
		{"get_chart_values_schema", func(s *Service, chart, version string) error {
			_, err := s.GetChartValuesSchema(context.Background(), chart, version)
			return err
		}},
	}
	cases := []struct {
		name, chart, version, err string
		hosts                     []string
		refused                   bool
	}{
		{name: "registry off the list", chart: "oci://registry.example.com/charts/demo", version: "1.0.0", hosts: []string{"gsoci.azurecr.io"}, err: "registry registry.example.com is not allowed", refused: true},
		{name: "a host that merely starts like an allowed one", chart: "oci://gsoci.azurecr.io.example.com/charts/demo", version: "1.0.0", hosts: []string{"gsoci.azurecr.io"}, err: "is not allowed", refused: true},
		{name: "no registry allowed", chart: demoChartURL, version: "1.0.0", err: "allows no registry", refused: true},
		{name: "not an oci URL", chart: "https://gsoci.azurecr.io/charts/demo", version: "1.0.0", hosts: []string{"gsoci.azurecr.io"}, err: "want oci://<registry>/<repository>"},
		{name: "no repository", chart: "oci://gsoci.azurecr.io", version: "1.0.0", hosts: []string{"gsoci.azurecr.io"}, err: "want oci://<registry>/<repository>"},
	}
	for _, c := range cases {
		for _, call := range calls {
			t.Run(c.name+"/"+call.name, func(t *testing.T) {
				charts := demoCharts()
				err := call.call(chartService(t, charts, c.hosts...), c.chart, c.version)
				require.Error(t, err)
				assert.Contains(t, err.Error(), c.err)
				_, refused := err.(*ErrRefused)
				assert.Equal(t, c.refused, refused)
				assert.Zero(t, charts.calls, "refused before any registry call")
			})
		}
	}
}

func TestChartToolsWantAnExactVersion(t *testing.T) {
	for _, version := range []string{"", ">=1.0.0", "1.x || 2.x", "../1.0.0"} {
		charts := demoCharts()
		s := chartService(t, charts, "gsoci.azurecr.io")
		_, err := s.GetChartDefaultValues(context.Background(), demoChartURL, version)
		require.Error(t, err, version)
		assert.Contains(t, err.Error(), "exact tag", version)
		_, err = s.GetChartValuesSchema(context.Background(), demoChartURL, version)
		require.Error(t, err, version)
		assert.Zero(t, charts.calls, version)
	}
}

func TestChartToolsWithoutReader(t *testing.T) {
	allowed, err := registry.NewAllowList([]string{"gsoci.azurecr.io"})
	require.NoError(t, err)
	s := New(nil, nil, Config{}, WithRegistries(allowed))
	_, err = s.ListChartVersions(context.Background(), demoChartURL, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reads no registry")
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
