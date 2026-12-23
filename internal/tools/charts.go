package tools

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"sort"

	"github.com/Masterminds/semver/v3"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/giantswarm/cluster-manager/internal/compose"
	"github.com/giantswarm/cluster-manager/internal/registry"
)

// The app chart read tools — list_chart_versions, get_chart_default_values,
// get_chart_values_schema — read a chart of an allow-listed registry with
// the server's chart reader (its own read credential, not the caller's
// token): the chart metadata of an allowed registry is readable by any
// signed-in caller. They need no Kubernetes access.

// chartValuesFile is the chart's default values, as Helm installs them.
const chartValuesFile = "values.yaml"

// ociTag is a tag as the OCI distribution spec allows one: a version the
// chart tools read is an exact tag, never a range.
var ociTag = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

// ChartVersions is list_chart_versions' answer.
type ChartVersions struct {
	Chart string `json:"chart"`
	// Versions are the chart's semver tags, newest first; pre-releases only
	// when asked for.
	Versions []string `json:"versions"`
	// LatestStable is the newest version without a pre-release part; empty
	// when the chart has none.
	LatestStable string `json:"latestStable,omitempty"`
	// Prereleases says whether Versions includes pre-releases.
	Prereleases bool `json:"prereleases"`
	// IgnoredTags counts the tags that are no strict semantic version
	// (latest, v1.2.3, a digest tag): Flux's semver ranges skip them too.
	IgnoredTags int `json:"ignoredTags,omitempty"`
}

// ChartDefaultValues is get_chart_default_values' answer.
type ChartDefaultValues struct {
	Chart   string `json:"chart"`
	Version string `json:"version"`
	// HasValues says whether the chart ships a values.yaml.
	HasValues bool `json:"hasValues"`
	// Values is values.yaml as the chart ships it, comments kept.
	Values string `json:"values"`
	Note   string `json:"note,omitempty"`
}

// ChartValuesSchema is get_chart_values_schema's answer.
type ChartValuesSchema struct {
	Chart   string `json:"chart"`
	Version string `json:"version"`
	// HasSchema says whether the chart ships a values.schema.json.
	HasSchema bool `json:"hasSchema"`
	// Schema is values.schema.json as the chart ships it.
	Schema any `json:"schema,omitempty"`
	// Refs are the other files of the archive the schema references, by
	// their path in the chart (schemas/x.json): a relative $ref in Schema
	// resolves against values.schema.json at the chart's root.
	Refs map[string]any `json:"refs,omitempty"`
	// Compiles says whether the schema compiles with its references
	// resolved inside the archive: what deploy_app validates against.
	// False for a schema that does not, Note naming why; Schema is the
	// document as shipped all the same.
	Compiles bool   `json:"compiles"`
	Note     string `json:"note,omitempty"`
}

// ListChartVersions lists a chart's versions: its registry tags that are a
// strict semantic version (as registry.Resolve and Flux's semver ranges read
// them; a `v` prefix is no version), newest first. Pre-releases only when
// includePrereleases; the newest stable version is named either way.
func (s *Service) ListChartVersions(ctx context.Context, chartURL string, includePrereleases bool) (*ChartVersions, error) {
	ref, err := s.chartRef(chartURL)
	if err != nil {
		return nil, err
	}
	tags, err := s.charts.Tags(ctx, ref)
	if err != nil {
		return nil, err
	}
	out := &ChartVersions{Chart: ref.String(), Versions: []string{}, Prereleases: includePrereleases}
	type version struct {
		v   *semver.Version
		tag string
	}
	var versions []version
	for _, tag := range tags {
		v, err := semver.StrictNewVersion(tag)
		if err != nil {
			out.IgnoredTags++
			continue
		}
		versions = append(versions, version{v, tag})
	}
	sort.SliceStable(versions, func(i, j int) bool { return versions[i].v.GreaterThan(versions[j].v) })
	for _, v := range versions {
		stable := v.v.Prerelease() == ""
		if stable && out.LatestStable == "" {
			out.LatestStable = v.tag
		}
		if stable || includePrereleases {
			out.Versions = append(out.Versions, v.tag)
		}
	}
	return out, nil
}

// GetChartDefaultValues is the chart version's values.yaml as text.
func (s *Service) GetChartDefaultValues(ctx context.Context, chartURL, version string) (*ChartDefaultValues, error) {
	chart, err := s.readChart(ctx, chartURL, version)
	if err != nil {
		return nil, err
	}
	out := &ChartDefaultValues{Chart: chart.Ref.String(), Version: version}
	raw := chart.File(chartValuesFile)
	if raw == nil {
		out.Note = "the chart ships no values.yaml: it has no default values"
		return out, nil
	}
	out.HasValues, out.Values = true, string(raw)
	return out, nil
}

// GetChartValuesSchema is the chart version's values.schema.json and the
// archive files it references, compiled with its $refs resolved inside the
// archive only (compose.ChartSchema). A schema that does not compile — a
// reference out of the archive among others — is still answered as shipped,
// without its references, with compiles false and the reason; only a file
// that is no JSON at all is an error. Nothing outside the archive is ever
// read.
func (s *Service) GetChartValuesSchema(ctx context.Context, chartURL, version string) (*ChartValuesSchema, error) {
	chart, err := s.readChart(ctx, chartURL, version)
	if err != nil {
		return nil, err
	}
	out := &ChartValuesSchema{Chart: chart.Ref.String(), Version: version}
	schema, err := compose.ChartSchema(chart)
	if err != nil {
		raw := chart.File(valuesSchemaFile)
		if raw == nil {
			return nil, err
		}
		doc, derr := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if derr != nil {
			return nil, fmt.Errorf("%s %s: %s is no JSON: %w", chart.Ref, version, valuesSchemaFile, derr)
		}
		out.HasSchema, out.Schema = true, doc
		out.Note = "the schema does not compile, so deploy_app refuses this version: " + err.Error()
		return out, nil
	}
	if schema == nil {
		out.Note = "the chart ships no values.schema.json: Helm validates its values against no schema"
		return out, nil
	}
	out.HasSchema, out.Schema, out.Compiles = true, schema.Document, true
	if len(schema.Refs) > 0 {
		out.Refs = schema.Refs
	}
	return out, nil
}

// valuesSchemaFile is the chart's values schema, at the chart's root.
const valuesSchemaFile = "values.schema.json"

// readChart pulls one exact version of an allowed chart.
func (s *Service) readChart(ctx context.Context, chartURL, version string) (*registry.Chart, error) {
	ref, err := s.chartRef(chartURL)
	if err != nil {
		return nil, err
	}
	if !ociTag.MatchString(version) {
		return nil, fmt.Errorf("version %q: want an exact tag of the chart (list_chart_versions names them), not a range", version)
	}
	return s.charts.Chart(ctx, ref, version)
}

// chartRef parses a chart URL and refuses a registry off the allow list,
// before any call to the registry.
func (s *Service) chartRef(chartURL string) (registry.Ref, error) {
	ref, err := registry.ParseRef(chartURL)
	if err != nil {
		return registry.Ref{}, err
	}
	if err := s.registries.Check(ref); err != nil {
		return registry.Ref{}, &ErrRefused{Reason: err.Error()}
	}
	if s.charts == nil {
		return registry.Ref{}, fmt.Errorf("this server reads no registry: the chart %s cannot be read", ref)
	}
	return ref, nil
}
