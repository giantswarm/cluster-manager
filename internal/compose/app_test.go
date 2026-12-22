package compose

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/cluster-manager/internal/registry"
)

func appSpec() AppDeploymentSpec {
	return AppDeploymentSpec{
		Cluster:         Cluster{Name: "demo", Namespace: "org-acme"},
		Name:            "demo-hello",
		Chart:           registry.Ref{Host: "gsoci.azurecr.io", Path: "charts/giantswarm/hello"},
		Version:         "1.2.3",
		TargetNamespace: "hello",
	}
}

func byKind(objs []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	for _, o := range objs {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	return nil
}

// TestAppDeploymentShape: an OCIRepository and a HelmRelease in the org
// namespace, delivered through the cluster's kubeconfig without a service
// account, into the target namespace it creates, labelled for the
// deployment.
func TestAppDeploymentShape(t *testing.T) {
	s := appSpec()
	s.Values = map[string]any{"replicas": int64(2)}
	objs, err := AppDeployment(s)
	require.NoError(t, err)
	require.Len(t, objs, 2)

	src := byKind(objs, "OCIRepository", "demo-hello")
	require.NotNil(t, src)
	assert.Equal(t, "org-acme", src.GetNamespace())
	url, _, _ := unstructured.NestedString(src.Object, "spec", "url")
	assert.Equal(t, "oci://gsoci.azurecr.io/charts/giantswarm/hello", url)
	tag, _, _ := unstructured.NestedString(src.Object, "spec", "ref", "tag")
	assert.Equal(t, "1.2.3", tag)
	_, hasSecret, _ := unstructured.NestedMap(src.Object, "spec", "secretRef")
	assert.False(t, hasSecret)

	hr := byKind(objs, "HelmRelease", "demo-hello")
	require.NotNil(t, hr)
	spec := hr.Object["spec"].(map[string]any)
	assert.Equal(t, map[string]any{"kind": "OCIRepository", "name": "demo-hello"}, spec["chartRef"])
	assert.Equal(t, map[string]any{"secretRef": map[string]any{"name": "demo-kubeconfig"}}, spec["kubeConfig"])
	assert.NotContains(t, spec, "serviceAccountName")
	assert.Equal(t, "hello", spec["targetNamespace"])
	assert.Equal(t, "hello", spec["storageNamespace"])
	assert.Equal(t, true, spec["install"].(map[string]any)["createNamespace"])
	assert.Equal(t, "CreateReplace", spec["install"].(map[string]any)["crds"])
	assert.Equal(t, "CreateReplace", spec["upgrade"].(map[string]any)["crds"], "a release that follows a range gets its chart's new CRDs")
	assert.Equal(t, "demo-hello", spec["releaseName"])
	assert.Equal(t, map[string]any{"replicas": int64(2)}, spec["values"])
	assert.NotContains(t, spec, "valuesFrom")

	for _, o := range objs {
		assert.Equal(t, map[string]string{
			LabelChartName:  "hello",
			LabelManagedBy:  ManagedBy,
			LabelCluster:    "demo",
			LabelDeployment: "demo-hello",
		}, o.GetLabels(), o.GetKind())
		assert.True(t, BelongsTo(o, "demo-hello"))
		assert.False(t, BelongsTo(o, "demo-other"))
	}
}

// TestAppDeploymentRanges renders each policy as the legacy template did.
func TestAppDeploymentRanges(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     string
		policy      UpgradePolicy
		rng         string
		prereleases bool
		want        string
	}{
		{"patch", "1.2.3", UpgradePatch, "", false, "~1.2.3"},
		{"patch with pre-releases", "1.2.3", UpgradePatch, "", true, "~1.2.3-0"},
		{"minor", "1.2.3", UpgradeMinor, "", false, "^1.2.3"},
		{"minor with pre-releases", "1.2.3", UpgradeMinor, "", true, "^1.2.3-0"},
		{"minor from 0.x names the next major", "0.4.1", UpgradeMinor, "", false, ">=0.4.1 <1.0.0"},
		{"minor from v0.x with pre-releases stops before 1.0.0's", "v0.4.1", UpgradeMinor, "", true, ">=v0.4.1-0 <1.0.0-0"},
		{"minor from a 0.x pre-release stops before 1.0.0's", "0.4.1-rc.1", UpgradeMinor, "", false, ">=0.4.1-rc.1 <1.0.0-0"},
		{"major", "1.2.3", UpgradeMajor, "", false, ">=1.2.3"},
		{"a pre-release version keeps its own floor", "1.2.3-rc.1", UpgradeMajor, "", true, ">=1.2.3-rc.1"},
		{"custom verbatim", "", UpgradeCustom, " >=1.0.0-0 <2.0.0-0 ", false, ">=1.0.0-0 <2.0.0-0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := appSpec()
			s.Version, s.Policy, s.Range, s.IncludePrereleases = tc.version, tc.policy, tc.rng, tc.prereleases
			objs, err := AppDeployment(s)
			require.NoError(t, err)
			src := byKind(objs, "OCIRepository", s.Name)
			got, _, _ := unstructured.NestedString(src.Object, "spec", "ref", "semver")
			assert.Equal(t, tc.want, got)
			_, hasTag, _ := unstructured.NestedString(src.Object, "spec", "ref", "tag")
			assert.False(t, hasTag)
		})
	}

	s := appSpec()
	s.Policy, s.SemverFilter = UpgradeMinor, `^1\.\d+\.\d+$`
	objs, err := AppDeployment(s)
	require.NoError(t, err)
	filter, _, _ := unstructured.NestedString(byKind(objs, "OCIRepository", s.Name).Object, "spec", "ref", "semverFilter")
	assert.Equal(t, `^1\.\d+\.\d+$`, filter)
}

// TestAppDeploymentSecrets: secret values go to the one values Secret read
// through valuesFrom, the registry credential to the deployment's pull
// Secret the OCIRepository references; neither appears in the HelmRelease.
func TestAppDeploymentSecrets(t *testing.T) {
	s := appSpec()
	s.Chart = registry.Ref{Host: "registry.example.com", Path: "charts/private/hello"}
	s.SecretValues = map[string]any{"apiKey": "k3y"}
	s.Pull = &RegistryCredential{Username: "reader", Password: "s3cret"}
	objs, err := AppDeployment(s)
	require.NoError(t, err)
	require.Len(t, objs, 4)

	values := byKind(objs, "Secret", "demo-hello-values")
	require.NotNil(t, values)
	assert.Equal(t, "apiKey: k3y\n", values.Object["stringData"].(map[string]any)[ValuesSecretKey])

	pull := byKind(objs, "Secret", "demo-hello-pull")
	require.NotNil(t, pull)
	assert.Equal(t, "kubernetes.io/dockerconfigjson", pull.Object["type"])
	var cfg struct {
		Auths map[string]struct{ Username, Password, Auth string } `json:"auths"`
	}
	require.NoError(t, json.Unmarshal([]byte(pull.Object["stringData"].(map[string]any)[dockerConfigKey].(string)), &cfg))
	assert.Equal(t, "reader", cfg.Auths["registry.example.com"].Username)
	assert.Equal(t, "cmVhZGVyOnMzY3JldA==", cfg.Auths["registry.example.com"].Auth)

	src := byKind(objs, "OCIRepository", s.Name)
	ref, _, _ := unstructured.NestedString(src.Object, "spec", "secretRef", "name")
	assert.Equal(t, "demo-hello-pull", ref)

	hr := byKind(objs, "HelmRelease", s.Name)
	spec := hr.Object["spec"].(map[string]any)
	assert.Equal(t, []any{map[string]any{"kind": "Secret", "name": "demo-hello-values", "valuesKey": ValuesSecretKey}}, spec["valuesFrom"])
	assert.NotContains(t, spec, "values", "no inline values given")
	raw, err := json.Marshal(hr.Object)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "s3cret")
	assert.NotContains(t, string(raw), "k3y")
}

// TestAppDeploymentOwnerReference: in apply mode the objects are owned by the
// Cluster, so they go with it.
func TestAppDeploymentOwnerReference(t *testing.T) {
	s := appSpec()
	s.Cluster.UID = "uid-1"
	objs, err := AppDeployment(s)
	require.NoError(t, err)
	for _, o := range objs {
		require.Len(t, o.GetOwnerReferences(), 1)
		assert.Equal(t, "Cluster", o.GetOwnerReferences()[0].Kind)
	}
}

// TestAppDeploymentRefusals names each problem.
func TestAppDeploymentRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*AppDeploymentSpec)
		want   string
	}{
		{"no cluster", func(s *AppDeploymentSpec) { s.Cluster = Cluster{} }, "workload cluster"},
		{"bad release name", func(s *AppDeploymentSpec) { s.Name = "Demo_Hello" }, "release name"},
		{"long release name", func(s *AppDeploymentSpec) { s.Name = strings.Repeat("a", 54) }, "at most 53"},
		{"bad namespace", func(s *AppDeploymentSpec) { s.TargetNamespace = "" }, "target namespace"},
		{"no chart", func(s *AppDeploymentSpec) { s.Chart = registry.Ref{} }, "chart is required"},
		{"no version", func(s *AppDeploymentSpec) { s.Version = "" }, "version is required"},
		{"unknown policy", func(s *AppDeploymentSpec) { s.Policy = "sometimes" }, "want one of none, patch, minor, major, custom"},
		{"range needs a semver version", func(s *AppDeploymentSpec) { s.Version, s.Policy = "latest", UpgradeMinor }, "not a semantic version"},
		{"custom without range", func(s *AppDeploymentSpec) { s.Policy = UpgradeCustom }, "needs a version range"},
		{"bad custom range", func(s *AppDeploymentSpec) { s.Policy, s.Range = UpgradeCustom, "not a range" }, "version range"},
		{"range without custom", func(s *AppDeploymentSpec) { s.Policy, s.Range = UpgradePatch, ">=1.0.0" }, "only taken with the custom"},
		{"filter with a pin", func(s *AppDeploymentSpec) { s.SemverFilter = "x" }, "applies to a range"},
		{"range with a pin", func(s *AppDeploymentSpec) { s.Range = ">=1.0.0" }, "taken with the upgrade policy custom"},
		{"pre-releases with a pin", func(s *AppDeploymentSpec) { s.IncludePrereleases = true }, "applies to a range"},
		{"bad filter", func(s *AppDeploymentSpec) { s.Policy, s.SemverFilter = UpgradeMajor, "(" }, "semver filter"},
		{"the operator's name", func(s *AppDeploymentSpec) { s.Name = OperatorReleaseName("demo") }, "GPU operator release"},
		{"the slice's name", func(s *AppDeploymentSpec) { s.Name = SliceReleaseName("demo") }, "Agent Platform slice release"},
		{"half a credential", func(s *AppDeploymentSpec) { s.Pull = &RegistryCredential{Username: "reader"} }, "both a username and a password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := appSpec()
			tc.mutate(&s)
			_, err := AppDeployment(s)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestDefaultAppReleaseName(t *testing.T) {
	assert.Equal(t, "demo-hello", DefaultAppReleaseName("demo", registry.Ref{Host: "h", Path: "charts/giantswarm/hello"}))
}

// TestAppRangesStopBeforeTheNextMajor checks the rendered ranges against the
// library Flux resolves them with: no policy short of major reaches the next
// major's pre-releases.
func TestAppRangesStopBeforeTheNextMajor(t *testing.T) {
	for _, tc := range []struct {
		version string
		policy  UpgradePolicy
		admit   []string
		refuse  []string
	}{
		{"0.4.1", UpgradeMinor, []string{"0.4.2-rc.1", "0.9.0"}, []string{"1.0.0-rc.1", "1.0.0"}},
		{"1.2.3", UpgradeMinor, []string{"1.3.0-rc.1", "1.9.0"}, []string{"2.0.0-rc.1", "2.0.0"}},
		{"1.2.3", UpgradePatch, []string{"1.2.4-rc.1", "1.2.9"}, []string{"1.3.0-rc.1", "1.3.0"}},
	} {
		s := appSpec()
		s.Version, s.Policy, s.IncludePrereleases = tc.version, tc.policy, true
		objs, err := AppDeployment(s)
		require.NoError(t, err)
		rng, _, _ := unstructured.NestedString(byKind(objs, "OCIRepository", s.Name).Object, "spec", "ref", "semver")
		for _, v := range tc.admit {
			got, err := registry.Resolve([]string{v}, rng, "")
			require.NoError(t, err, "%s admits %s", rng, v)
			assert.Equal(t, v, got)
		}
		for _, v := range tc.refuse {
			_, err := registry.Resolve([]string{v}, rng, "")
			assert.Error(t, err, "%s must not admit %s", rng, v)
		}
	}
}

// TestAppDeploymentKeepsSecrets: an edit that keeps the Secrets references
// them without rendering them; keeping and giving at once is refused.
func TestAppDeploymentKeepsSecrets(t *testing.T) {
	s := appSpec()
	s.KeepValuesSecret, s.KeepPullSecret = true, true
	objs, err := AppDeployment(s)
	require.NoError(t, err)
	require.Len(t, objs, 2, "no Secret rendered")
	src := byKind(objs, "OCIRepository", s.Name)
	ref, _, _ := unstructured.NestedString(src.Object, "spec", "secretRef", "name")
	assert.Equal(t, "demo-hello-pull", ref)
	hr := byKind(objs, "HelmRelease", s.Name)
	from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
	assert.Len(t, from, 1)

	s.SecretValues = map[string]any{"k": "v"}
	s.Pull = &RegistryCredential{Username: "u", Password: "p"}
	_, err = AppDeployment(s)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "either kept or given")
}

// TestValidateAppValues: the chart's defaults under the values under the
// secret values; a secret value's violation is not quoted; a chart without
// a schema checks nothing.
func TestValidateAppValues(t *testing.T) {
	chart := &registry.Chart{Ref: registry.Ref{Host: "h", Path: "charts/x"}, Version: "1.0.0", Files: map[string][]byte{
		"values.yaml":        []byte("token: abc\n"),
		"values.schema.json": []byte(`{"type":"object","properties":{"token":{"type":"string","pattern":"^[a-z]+$"},"replicas":{"type":"integer"}}}`),
	}}
	require.NoError(t, ValidateAppValues(chart, map[string]any{"replicas": 2}, nil))
	err := ValidateAppValues(chart, map[string]any{"replicas": "two"}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/replicas")
	err = ValidateAppValues(chart, nil, map[string]any{"token": "TOP-SECRET"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/token: a secret value does not match the schema (not shown)")
	assert.NotContains(t, err.Error(), "TOP-SECRET")
	err = ValidateAppValues(chart, map[string]any{"token": "Not-Secret"}, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "not shown", "an inline value is reported as the schema says")

	// A secret value inside a list is not quoted either.
	chart.Files["values.schema.json"] = []byte(`{"type":"object","properties":{"tokens":{"type":"array","items":{"type":"string","pattern":"^[a-z]+$"}},"replicas":{"type":"integer","maximum":5}}}`)
	err = ValidateAppValues(chart, nil, map[string]any{"tokens": []any{"TOP-SECRET"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/tokens/0: a secret value does not match the schema (not shown)")
	assert.NotContains(t, err.Error(), "TOP-SECRET")

	// helm-controller merges spec.values over spec.valuesFrom: the inline
	// value is what installs, and what is checked.
	err = ValidateAppValues(chart, map[string]any{"replicas": 9}, map[string]any{"replicas": 2})
	require.Error(t, err, "Flux installs 9")
	require.NoError(t, ValidateAppValues(chart, map[string]any{"replicas": 2}, map[string]any{"replicas": 9}))

	delete(chart.Files, "values.schema.json")
	require.NoError(t, ValidateAppValues(chart, map[string]any{"replicas": "two"}, nil))
}

// TestReadVersionSettings: every range deploy_app renders reads back as the
// settings it came from; any other range as custom.
func TestReadVersionSettings(t *testing.T) {
	for _, in := range []VersionSettings{
		{Version: "1.2.3", Policy: UpgradeNone},
		{Version: "1.2.3", Policy: UpgradePatch},
		{Version: "1.2.3", Policy: UpgradeMinor},
		{Version: "0.4.0", Policy: UpgradeMinor},
		{Version: "0.4.0", Policy: UpgradeMinor, IncludePrereleases: true},
		{Version: "1.2.3", Policy: UpgradeMajor, IncludePrereleases: true},
		{Version: "1.2.3", Policy: UpgradePatch, SemverFilter: `^1\.`},
	} {
		ref, err := AppDeploymentSpec{Version: in.Version, Policy: in.Policy, IncludePrereleases: in.IncludePrereleases, SemverFilter: in.SemverFilter}.sourceRef()
		require.NoError(t, err)
		got, ok := ReadVersionSettings(ref)
		require.True(t, ok)
		assert.Equal(t, in, got, "%v", ref)
	}
	for _, rng := range []string{">=1.0.0 <1.5.0", "1.x", "<2.0.0", ">=1.0.0-0 <1.0.0"} {
		got, ok := ReadVersionSettings(map[string]any{"semver": rng})
		require.True(t, ok)
		assert.Equal(t, VersionSettings{Policy: UpgradeCustom, Range: rng}, got)
	}
	_, ok := ReadVersionSettings(map[string]any{"digest": "sha256:abc"})
	assert.False(t, ok)
	// Flux follows the range over the tag, and the digest over both.
	got, ok := ReadVersionSettings(map[string]any{"tag": "1.0.0", "semver": ">=1.0.0 <1.5.0"})
	require.True(t, ok)
	assert.Equal(t, UpgradeCustom, got.Policy)
	_, ok = ReadVersionSettings(map[string]any{"tag": "1.0.0", "digest": "sha256:abc"})
	assert.False(t, ok)
}
