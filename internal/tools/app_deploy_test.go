package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/cluster-manager/internal/compose"
	"github.com/giantswarm/cluster-manager/internal/registry"
)

const (
	helloChart   = "oci://gsoci.azurecr.io/charts/giantswarm/hello"
	helloRelease = "wc1-hello"
	// The secrets of the tests: neither may appear in any answer or error.
	helloPassword = "s3cret-password"
	helloSecret   = "hidden-value"
)

// helloSchema wants replicas a small integer and apiKey letters and dashes.
const helloSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "properties": {
    "replicas": {"type": "integer", "minimum": 1, "maximum": 5},
    "apiKey": {"type": "string", "pattern": "^[a-z-]+$"}
  }
}`

// appOptions are the hello chart in the registry (1.0.0, 1.1.0, 1.2.0-rc.1
// and 2.0.0) and gsoci.azurecr.io allowed.
func appOptions(t *testing.T) []Option {
	t.Helper()
	charts := &fakeCharts{}
	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0-rc.1", "2.0.0"} {
		charts.add(helloChart, v, map[string]string{
			"Chart.yaml":         "name: hello\nversion: " + v + "\n",
			"values.yaml":        "# How many pods.\nreplicas: 1\n",
			"values.schema.json": helloSchema,
		})
	}
	allowed, err := registry.NewAllowList([]string{registry.DefaultRegistry})
	require.NoError(t, err)
	return []Option{WithChartReader(charts), WithRegistries(allowed)}
}

// appLab is the lab with appOptions.
func appLab(t *testing.T) (*lab, *Service) {
	t.Helper()
	l := newLab(t, "installation.yaml")
	return l, l.service(Config{Installation: "gazelle"}, appOptions(t)...)
}

func hello(dryRun bool) DeployAppInput {
	return DeployAppInput{
		Cluster: "wc1", Chart: helloChart, Version: "1.0.0", TargetNamespace: "hello",
		Values: map[string]any{"replicas": int64(2)}, Mode: ModeApply, DryRun: dryRun,
	}
}

func appActions(out *WriteResult) map[string]string {
	m := map[string]string{}
	for _, o := range out.Objects {
		m[o.Kind+"/"+o.Name] = o.Action
	}
	return m
}

var appGVRs = map[string]schema.GroupVersionResource{"HelmRelease": HelmReleaseGVR, "OCIRepository": compose.OCIRepositoryGVR, "Secret": compose.SecretGVR}

func getApp(t *testing.T, l *lab, kind, name string) *unstructured.Unstructured {
	t.Helper()
	obj, err := l.installation.Resource(appGVRs[kind]).Namespace("org-acme").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return obj
}

func putApp(t *testing.T, l *lab, obj map[string]any) {
	t.Helper()
	u := &unstructured.Unstructured{Object: obj}
	_, err := l.installation.Resource(appGVRs[u.GetKind()]).Namespace("org-acme").Create(context.Background(), u, metav1.CreateOptions{})
	require.NoError(t, err)
}

// noSecrets fails when the answer carries a secret of the tests.
func noSecrets(t *testing.T, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), helloPassword)
	assert.NotContains(t, string(raw), helloSecret)
}

// TestDeployAppCreates: a dry run renders the OCIRepository and HelmRelease
// in wc1's org namespace; the apply lands them, delivered through the
// cluster's kubeconfig.
func TestDeployAppCreates(t *testing.T) {
	l, svc := appLab(t)
	out, err := svc.DeployApp(context.Background(), hello(true))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"OCIRepository/" + helloRelease: "would-create", "HelmRelease/" + helloRelease: "would-create"}, appActions(out))
	require.NotNil(t, out.App)
	assert.Equal(t, "1.0.0", out.App.Resolves)
	assert.Equal(t, "1.0.0", out.App.Tag)
	assert.True(t, out.App.SchemaChecked)
	assert.Equal(t, "none", out.App.ValuesSecret)

	out, err = svc.DeployApp(context.Background(), hello(false))
	require.NoError(t, err)
	assert.Equal(t, "create", appActions(out)["HelmRelease/"+helloRelease])
	hr := getApp(t, l, "HelmRelease", helloRelease)
	kubeconfig, _, _ := unstructured.NestedString(hr.Object, "spec", "kubeConfig", "secretRef", "name")
	assert.Equal(t, "wc1-kubeconfig", kubeconfig)
	assert.Equal(t, helloRelease, hr.GetLabels()[compose.LabelDeployment])
	require.Len(t, hr.GetOwnerReferences(), 1, "goes with the cluster")
}

// TestDeployAppRanges: a range resolves against the registry's tags as Flux
// does, pre-releases only when asked for.
func TestDeployAppRanges(t *testing.T) {
	_, svc := appLab(t)
	in := hello(true)
	in.Policy = string(compose.UpgradeMinor)
	out, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, "^1.0.0", out.App.Semver)
	assert.Equal(t, "1.1.0", out.App.Resolves)

	in.IncludePrereleases = true
	out, err = svc.DeployApp(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, "1.2.0-rc.1", out.App.Resolves)
}

// TestDeployAppSecrets: secret values and the registry credential go to the
// deployment's Secrets; no answer carries them, the manifests show keys.
func TestDeployAppSecrets(t *testing.T) {
	l, svc := appLab(t)
	in := hello(false)
	in.SecretValues = map[string]any{"apiKey": "s-key"}
	in.RegistryUsername, in.RegistryPassword = "reader", helloPassword
	out, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, "written", out.App.ValuesSecret)
	assert.Equal(t, "written", out.App.PullSecret)
	noSecrets(t, out)
	for _, m := range out.Manifests {
		if m["kind"] == "Secret" {
			for _, v := range m["stringData"].(map[string]any) {
				assert.Equal(t, "<redacted>", v)
			}
		}
	}
	pull := getApp(t, l, "Secret", helloRelease+"-pull")
	assert.Equal(t, "kubernetes.io/dockerconfigjson", pull.Object["type"])
	src := getApp(t, l, "OCIRepository", helloRelease)
	ref, _, _ := unstructured.NestedString(src.Object, "spec", "secretRef", "name")
	assert.Equal(t, helloRelease+"-pull", ref)

	// A secret value the schema rejects is named by its path, never shown.
	in = hello(true)
	in.Name = "wc1-hello-two"
	in.SecretValues = map[string]any{"apiKey": helloSecret + "!"}
	_, err = svc.DeployApp(context.Background(), in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/apiKey: a secret value does not match the schema (not shown)")
	assert.NotContains(t, err.Error(), helloSecret)
}

// TestDeployAppRefusals: every refusal before any write.
func TestDeployAppRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*DeployAppInput)
		want   string
	}{
		{"registry not allowed", func(in *DeployAppInput) { in.Chart = "oci://evil.example.com/charts/hello" }, "registry evil.example.com is not allowed"},
		{"look-alike registry", func(in *DeployAppInput) { in.Chart = "oci://gsoci.azurecr.io.evil.example/charts/hello" }, "is not allowed"},
		{"not an oci URL", func(in *DeployAppInput) { in.Chart = "https://gsoci.azurecr.io/charts/hello" }, "want oci://"},
		{"own cluster", func(in *DeployAppInput) { in.Cluster = "gazelle" }, "workload clusters only"},
		{"unknown version", func(in *DeployAppInput) { in.Version = "9.9.9" }, "has no version 9.9.9"},
		{"range matching nothing", func(in *DeployAppInput) { in.Version, in.Policy = "3.0.0", "major" }, "no tag satisfies"},
		{"values against the schema", func(in *DeployAppInput) { in.Values = map[string]any{"replicas": int64(9)} }, "/replicas"},
		{"no target namespace", func(in *DeployAppInput) { in.TargetNamespace = "" }, "target namespace"},
		{"mode commit unoffered", func(in *DeployAppInput) { in.Mode = ModeCommit }, "is not offered by this server"},
		{"update without a deployment", func(in *DeployAppInput) { in.Update = true }, "app deployment org-acme/wc1-hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, svc := appLab(t)
			in := hello(false)
			tc.mutate(&in)
			_, err := svc.DeployApp(context.Background(), in)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			list, lerr := l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").List(context.Background(), metav1.ListOptions{})
			require.NoError(t, lerr)
			for _, hr := range list.Items {
				assert.NotEqual(t, helloRelease, hr.GetName(), "nothing written")
			}
		})
	}
}

// TestDeployAppNeverOverwritesForeignSecrets: a Secret of the deployment's
// values or pull Secret name that is not the deployment's — another one's,
// a pool's, someone's by hand — refuses the deployment (security review M2).
func TestDeployAppNeverOverwritesForeignSecrets(t *testing.T) {
	for _, labels := range []map[string]any{
		nil,
		{compose.LabelManagedBy: compose.ManagedBy},
		{compose.LabelManagedBy: compose.ManagedBy, compose.LabelDeployment: "wc1-other"},
	} {
		l, svc := appLab(t)
		putApp(t, l, map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": helloRelease + "-values", "namespace": "org-acme", "labels": labels}, "data": map[string]any{"values.yaml": "Zm9vOiBiYXI="}})
		in := hello(true)
		in.SecretValues = map[string]any{"apiKey": "s-key"}
		_, err := svc.DeployApp(context.Background(), in)
		require.Error(t, err, "labels %v", labels)
		assert.Contains(t, err.Error(), "never overwrites it")
	}
}

// TestDeployAppUpdate: a second call needs update; it edits in place,
// keeps the Secrets it is not given, and refuses to move the chart or the
// namespace.
func TestDeployAppUpdate(t *testing.T) {
	l, svc := appLab(t)
	in := hello(false)
	in.SecretValues = map[string]any{"apiKey": "s-key"}
	_, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)
	// The fake keeps stringData; the API server turns it into data.
	secret := getApp(t, l, "Secret", helloRelease+"-values")
	unstructured.RemoveNestedField(secret.Object, "stringData")
	require.NoError(t, unstructured.SetNestedField(secret.Object, base64.StdEncoding.EncodeToString([]byte("apiKey: s-key\n")), "data", "values.yaml"))
	_, err = l.installation.Resource(compose.SecretGVR).Namespace("org-acme").Update(context.Background(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)

	_, err = svc.DeployApp(context.Background(), hello(true))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pass update: true")

	edit := hello(true)
	edit.Update, edit.TargetNamespace = true, ""
	edit.Values = map[string]any{"replicas": int64(3)}
	out, err := svc.DeployApp(context.Background(), edit)
	require.NoError(t, err)
	assert.Equal(t, "kept", out.App.ValuesSecret)
	assert.Equal(t, "hello", out.App.TargetNamespace, "kept")
	assert.Equal(t, map[string]string{"OCIRepository/" + helloRelease: "unchanged", "HelmRelease/" + helloRelease: "would-update"}, appActions(out))
	for _, o := range out.Objects {
		if o.Kind == "HelmRelease" {
			assert.Equal(t, []string{"spec.values.replicas"}, o.Changes)
		}
	}

	moved := edit
	moved.TargetNamespace = "elsewhere"
	_, err = svc.DeployApp(context.Background(), moved)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "an edit keeps it")

	other := edit
	other.Chart = "oci://gsoci.azurecr.io/charts/giantswarm/other"
	other.Name = helloRelease
	_, err = svc.DeployApp(context.Background(), other)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "an edit keeps the chart")
}

// TestDeployAppAdoptsALegacyDeployment: a release the legacy template wrote
// in the editable shape is edited, its objects adopted; one outside the
// shape is refused with the reason.
func TestDeployAppAdoptsALegacyDeployment(t *testing.T) {
	l, svc := appLab(t)
	putApp(t, l, map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository",
		"metadata": map[string]any{"name": helloRelease, "namespace": "org-acme"},
		"spec":     map[string]any{"url": helloChart, "ref": map[string]any{"tag": "1.0.0"}, "interval": "1h0m0s"},
	})
	putApp(t, l, map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": helloRelease, "namespace": "org-acme", "labels": map[string]any{compose.LabelCluster: "wc1"}},
		"spec": map[string]any{
			"chartRef": map[string]any{"kind": "OCIRepository", "name": helloRelease}, "releaseName": helloRelease,
			"targetNamespace": "hello", "storageNamespace": "hello",
			"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "wc1-kubeconfig"}},
		},
	})
	edit := hello(true)
	edit.Update = true
	out, err := svc.DeployApp(context.Background(), edit)
	require.NoError(t, err)
	assert.True(t, out.App.Adopted)
	assert.Equal(t, "would-update", appActions(out)["HelmRelease/"+helloRelease])

	hr := getApp(t, l, "HelmRelease", helloRelease)
	require.NoError(t, unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"kind": "ConfigMap", "name": "extra"}}, "spec", "valuesFrom"))
	_, err = l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").Update(context.Background(), hr, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = svc.DeployApp(context.Background(), edit)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ConfigMap extra")
	assert.Contains(t, err.Error(), "does not edit it")
}

// TestDeployAppRefusesClusterManagersOwnReleases: the GPU operator's name is
// reserved, and an edit of it is refused even under update.
func TestDeployAppRefusesClusterManagersOwnReleases(t *testing.T) {
	_, svc := appLab(t)
	in := hello(true)
	in.Name = "wc1-gpu-operator"
	_, err := svc.DeployApp(context.Background(), in)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GPU operator release")
}

// TestDeployAppEditKeepsWhatItIsNotGiven: an edit that omits the values or
// the version settings keeps them; a new version alone never pins a
// deployment that follows a range.
func TestDeployAppEditKeepsWhatItIsNotGiven(t *testing.T) {
	l, svc := appLab(t)
	in := hello(false)
	in.Policy, in.SemverFilter = string(compose.UpgradeMinor), `^1\.`
	_, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)

	// Nothing given: nothing changes.
	edit := DeployAppInput{Cluster: "wc1", Chart: helloChart, Update: true, Mode: ModeApply, DryRun: true}
	out, err := svc.DeployApp(context.Background(), edit)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"OCIRepository/" + helloRelease: "unchanged", "HelmRelease/" + helloRelease: "unchanged"}, appActions(out))
	assert.Equal(t, "^1.0.0", out.App.Semver)
	assert.Equal(t, `^1\.`, out.App.SemverFilter)
	assert.Equal(t, "minor", out.App.UpgradePolicy, "read back as the policy it came from")

	// A new version without the policy is refused, not pinned.
	edit.Version = "1.1.0"
	_, err = svc.DeployApp(context.Background(), edit)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "follows the range ^1.0.0 (upgradePolicy minor): give the upgradePolicy")

	// New values keep the version settings.
	edit.Version, edit.Values = "", map[string]any{"replicas": int64(3)}
	out, err = svc.DeployApp(context.Background(), edit)
	require.NoError(t, err)
	assert.Equal(t, "unchanged", appActions(out)["OCIRepository/"+helloRelease])

	// {} clears the values.
	edit.Values = map[string]any{}
	out, err = svc.DeployApp(context.Background(), edit)
	require.NoError(t, err)
	assert.Equal(t, "would-update", appActions(out)["HelmRelease/"+helloRelease])
	_ = l
}

// TestDeployAppRefusesAnEditThatDropsFields: a field of the live specs the
// renderer does not produce refuses the edit, naming it, rather than being
// dropped.
func TestDeployAppRefusesAnEditThatDropsFields(t *testing.T) {
	for _, tc := range []struct {
		kind, path string
		set        func(obj map[string]any)
	}{
		{"OCIRepository", "spec.provider", func(o map[string]any) { o["spec"].(map[string]any)["provider"] = "azure" }},
		{"HelmRelease", "spec.postRenderers", func(o map[string]any) {
			o["spec"].(map[string]any)["postRenderers"] = []any{map[string]any{"kustomize": map[string]any{}}}
		}},
		{"HelmRelease", "spec.install.disableWait", func(o map[string]any) {
			_ = unstructured.SetNestedField(o, true, "spec", "install", "disableWait")
		}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			l, svc := appLab(t)
			_, err := svc.DeployApp(context.Background(), hello(false))
			require.NoError(t, err)
			obj := getApp(t, l, tc.kind, helloRelease)
			tc.set(obj.Object)
			_, err = l.installation.Resource(appGVRs[tc.kind]).Namespace("org-acme").Update(context.Background(), obj, metav1.UpdateOptions{})
			require.NoError(t, err)

			edit := hello(true)
			edit.Update = true
			_, err = svc.DeployApp(context.Background(), edit)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.path)
			assert.Contains(t, err.Error(), "an edit would drop it")
		})
	}
}

// TestDeployAppEditsAsTheAPIServerStoresIt: the fields the API server
// defaults on Flux's objects are on every live deployment and never refuse
// an edit; the same field at another value does.
func TestDeployAppEditsAsTheAPIServerStoresIt(t *testing.T) {
	l, svc := appLab(t)
	_, err := svc.DeployApp(context.Background(), hello(false))
	require.NoError(t, err)
	src := getApp(t, l, "OCIRepository", helloRelease)
	require.NoError(t, unstructured.SetNestedField(src.Object, "generic", "spec", "provider"))
	require.NoError(t, unstructured.SetNestedField(src.Object, "60s", "spec", "timeout"))
	_, err = l.installation.Resource(compose.OCIRepositoryGVR).Namespace("org-acme").Update(context.Background(), src, metav1.UpdateOptions{})
	require.NoError(t, err)
	hr := getApp(t, l, "HelmRelease", helloRelease)
	require.NoError(t, unstructured.SetNestedField(hr.Object, "background", "spec", "uninstall", "deletionPropagation"))
	_, err = l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").Update(context.Background(), hr, metav1.UpdateOptions{})
	require.NoError(t, err)

	edit := hello(true)
	edit.Update = true
	out, err := svc.DeployApp(context.Background(), edit)
	require.NoError(t, err)
	assert.Equal(t, "unchanged", appActions(out)["OCIRepository/"+helloRelease])

	require.NoError(t, unstructured.SetNestedField(hr.Object, "foreground", "spec", "uninstall", "deletionPropagation"))
	_, err = l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").Update(context.Background(), hr, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = svc.DeployApp(context.Background(), edit)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.uninstall.deletionPropagation")
}
