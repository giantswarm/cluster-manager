package compose

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/cluster-manager/internal/registry"
)

// schemaChart is a chart in memory with the given files.
func schemaChart(files map[string]string) *registry.Chart {
	chart := &registry.Chart{Ref: registry.Ref{Host: "example.com", Path: "charts/demo"}, Version: "1.0.0", Files: map[string][]byte{}}
	for name, content := range files {
		chart.Files[name] = []byte(content)
	}
	return chart
}

// refSchema is a values.schema.json whose property "a" references ref.
func refSchema(ref string) string {
	return `{"type": "object", "properties": {"a": {"$ref": "` + ref + `"}}}`
}

// TestChartSchema resolves a chart schema's $refs inside the archive only:
// fragments and relative references to the chart's own files compile, every
// other reference is refused with the reason.
func TestChartSchema(t *testing.T) {
	const stringSchema = `{"type": "string"}`
	tests := []struct {
		name  string
		files map[string]string
		// valid and invalid values for property "a", when it compiles.
		valid, invalid any
		refs           []string
		err            string
	}{
		{
			name: "fragment",
			files: map[string]string{
				"values.schema.json": `{"type": "object", "$defs": {"s": {"type": "string"}}, "properties": {"a": {"$ref": "#/$defs/s"}}}`,
			},
			valid: "x", invalid: 1,
		},
		{
			name: "relative file in the archive",
			files: map[string]string{
				"values.schema.json": refSchema("schemas/a.json"),
				"schemas/a.json":     `{"$ref": "b.json#/$defs/s"}`,
				"schemas/b.json":     `{"$defs": {"s": {"type": "string"}}}`,
			},
			valid: "x", invalid: 1,
			refs: []string{"schemas/a.json", "schemas/b.json"},
		},
		{
			name: "climbing back into the archive",
			files: map[string]string{
				"values.schema.json": refSchema("schemas/../a.json"),
				"a.json":             stringSchema,
			},
			valid: "x", invalid: 1,
			refs: []string{"a.json"},
		},
		{
			name:  "standard meta-schema",
			files: map[string]string{"values.schema.json": `{"$schema": "http://json-schema.org/draft-07/schema#", "type": "object", "properties": {"a": {"type": "string"}}}`},
			valid: "x", invalid: 1,
		},
		{
			name:  "file URL",
			files: map[string]string{"values.schema.json": refSchema("file:///etc/passwd")},
			err:   "refused to load file:///etc/passwd",
		},
		{
			name:  "http URL",
			files: map[string]string{"values.schema.json": refSchema("http://example.com/schema.json")},
			err:   "refused to load http://example.com/schema.json",
		},
		{
			name:  "https URL",
			files: map[string]string{"values.schema.json": refSchema("https://example.com/schema.json")},
			err:   "refused to load https://example.com/schema.json",
		},
		{
			name:  "other scheme",
			files: map[string]string{"values.schema.json": refSchema("ftp://example.com/schema.json")},
			err:   "refused to load ftp://example.com/schema.json",
		},
		{
			name:  "relative path out of the archive",
			files: map[string]string{"values.schema.json": refSchema("../outside.json"), "outside.json": stringSchema},
			err:   "the reference leaves the chart archive",
		},
		{
			name:  "deep relative path out of the archive",
			files: map[string]string{"values.schema.json": refSchema("../../../../etc/passwd")},
			err:   "the reference leaves the chart archive",
		},
		{
			name:  "absolute path",
			files: map[string]string{"values.schema.json": refSchema("/etc/passwd")},
			err:   "the reference leaves the chart archive",
		},
		{
			name:  "file missing from the archive",
			files: map[string]string{"values.schema.json": refSchema("schemas/missing.json")},
			err:   "the chart archive has no file schemas/missing.json",
		},
		{
			name:  "$id moving the base out of the archive",
			files: map[string]string{"values.schema.json": `{"$id": "file:///etc/", "properties": {"a": {"$ref": "passwd"}}}`},
			err:   "refused to load file:///etc/passwd",
		},
		{
			name:  "custom meta-schema",
			files: map[string]string{"values.schema.json": `{"$schema": "https://example.com/meta.json", "type": "object"}`},
			err:   "refused to load https://example.com/meta.json",
		},
		{
			name:  "unknown meta-schema under json-schema.org",
			files: map[string]string{"values.schema.json": `{"$schema": "https://json-schema.org/not-a-draft/schema", "type": "object"}`},
			err:   "refused to load https://json-schema.org/not-a-draft/schema",
		},
		{
			name:  "meta-schema from a file",
			files: map[string]string{"values.schema.json": `{"$schema": "file:///etc/meta.json", "type": "object"}`},
			err:   "refused to load file:///etc/meta.json",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ChartSchema(schemaChart(tt.files))
			if tt.err != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.err)
				assert.Contains(t, err.Error(), "oci://example.com/charts/demo 1.0.0")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.NotNil(t, got.Document)
			var refs []string
			for name := range got.Refs {
				refs = append(refs, name)
			}
			assert.ElementsMatch(t, tt.refs, refs)
			assert.NoError(t, got.Schema.Validate(map[string]any{"a": tt.valid}))
			assert.Error(t, got.Schema.Validate(map[string]any{"a": tt.invalid}))
		})
	}
}

// TestChartSchemaWithoutSchema has no schema and no error for a chart that
// ships no values.schema.json.
func TestChartSchemaWithoutSchema(t *testing.T) {
	got, err := ChartSchema(schemaChart(map[string]string{"values.yaml": "a: x\n"}))
	require.NoError(t, err)
	assert.Nil(t, got)
}

// TestChartSchemaDoesNotReadFiles references a file on disk by its absolute
// file URL, its relative path and its absolute path: the compile fails and
// the file's content shows up nowhere.
func TestChartSchemaDoesNotReadFiles(t *testing.T) {
	const secret = "do-not-read-this-secret"
	dir := t.TempDir()
	file := filepath.Join(dir, "secret.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"type": "string", "description": "`+secret+`", "default": "`+secret+`"}`), 0o600))
	wd, err := os.Getwd()
	require.NoError(t, err)
	rel, err := filepath.Rel(wd, file)
	require.NoError(t, err)
	for _, ref := range []string{"file://" + filepath.ToSlash(file), filepath.ToSlash(rel), filepath.ToSlash(file)} {
		t.Run(ref, func(t *testing.T) {
			got, err := ChartSchema(schemaChart(map[string]string{"values.schema.json": refSchema(ref)}))
			require.Error(t, err)
			assert.Nil(t, got)
			assert.NotContains(t, err.Error(), secret)
			var loadErr *jsonschema.LoadURLError
			require.ErrorAs(t, err, &loadErr)
		})
	}
}
