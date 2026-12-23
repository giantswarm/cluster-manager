package compose

import (
	"bytes"
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/giantswarm/cluster-manager/internal/registry"
)

// A chart's values.schema.json comes from a registry: its content is
// untrusted. The compiler's default loader reads any file: URL from the
// pod's own disk, so a "$ref": "file:///etc/..." or a relative reference
// would make cluster-manager read its own files. The schema is compiled
// instead under a synthetic URL whose references resolve to the chart's own
// files and nowhere else. The draft meta-schemas are built into the library;
// any other $schema goes through the same loader and is refused.
const (
	// chartSchemeName is the scheme of the synthetic URL a chart's files
	// are compiled under.
	chartSchemeName = "chart"
	// chartRoot is the path every chart file lives below. A reference that
	// resolves outside it, such as an absolute path or one that climbs out
	// with "..", leaves the archive.
	chartRoot = "/chart/"
)

// ValuesSchema is a chart's values.schema.json, compiled with its $refs
// resolved inside the chart archive only.
type ValuesSchema struct {
	// Schema validates values against the chart's schema.
	Schema *jsonschema.Schema
	// Document is values.schema.json as the chart ships it, decoded.
	Document any
	// Refs are the other files of the archive the schema references, by
	// their path below the chart root (e.g. "schemas/x.json"), decoded.
	// Empty when the schema references none.
	Refs map[string]any
}

// ChartSchema compiles the chart's values.schema.json, resolving its $refs
// inside the chart archive only: fragments, and relative references to a
// file the archive has. A reference to any other scheme (file:, http:,
// https:, ...), to a path outside the archive or to a file the archive does
// not have is refused, never fetched. A chart without a schema has none:
// nil and no error.
func ChartSchema(chart *registry.Chart) (*ValuesSchema, error) {
	raw := chart.File(valuesSchemaFile)
	if raw == nil {
		return nil, nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%s %s: read %s: %w", chart.Ref, chart.Version, valuesSchemaFile, err)
	}
	loader := &archiveLoader{chart: chart, loaded: map[string]any{}}
	c := jsonschema.NewCompiler()
	c.UseLoader(loader)
	rootURL := chartFileURL(valuesSchemaFile)
	if err := c.AddResource(rootURL, doc); err != nil {
		return nil, fmt.Errorf("%s %s: %s: %w", chart.Ref, chart.Version, valuesSchemaFile, err)
	}
	schema, err := c.Compile(rootURL)
	if err != nil {
		return nil, fmt.Errorf("%s %s: compile %s: %w", chart.Ref, chart.Version, valuesSchemaFile, err)
	}
	return &ValuesSchema{Schema: schema, Document: doc, Refs: loader.loaded}, nil
}

// chartFileURL is the synthetic URL of a file of the chart.
func chartFileURL(name string) string {
	return chartSchemeName + "://" + chartRoot + name
}

// archiveLoader loads the chart's own files and refuses every other URL.
type archiveLoader struct {
	chart  *registry.Chart
	loaded map[string]any
}

// Load implements jsonschema.URLLoader.
func (l *archiveLoader) Load(rawURL string) (any, error) {
	name, err := archivePath(rawURL)
	if err != nil {
		return nil, err
	}
	raw := l.chart.File(name)
	if raw == nil {
		return nil, fmt.Errorf("the chart archive has no file %s", name)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	l.loaded[name] = doc
	return doc, nil
}

// archivePath is the path below the chart root a synthetic chart URL names.
// Any other URL is refused.
func archivePath(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", rawURL, err)
	}
	if u.Scheme != chartSchemeName || u.Host != "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" {
		return "", fmt.Errorf("refused to load %s: a chart's schema may only reference files inside the chart archive", rawURL)
	}
	name, ok := strings.CutPrefix(u.Path, chartRoot)
	if !ok || name == "" || path.Clean(u.Path) != u.Path {
		return "", fmt.Errorf("refused to load %s: the reference leaves the chart archive", rawURL)
	}
	return name, nil
}
