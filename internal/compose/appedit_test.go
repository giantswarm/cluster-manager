package compose

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// composedRelease is the HelmRelease AppDeployment renders for appSpec, with
// secret values.
func composedRelease(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	s := appSpec()
	s.SecretValues = map[string]any{"k": "v"}
	objs, err := AppDeployment(s)
	require.NoError(t, err)
	return byKind(objs, "HelmRelease", s.Name)
}

// TestAppEditable: the composed shape passes; every row of the rule refuses
// with its reason.
func TestAppEditable(t *testing.T) {
	assert.Nil(t, AppEditable(composedRelease(t)))

	for _, tc := range []struct {
		name   string
		mutate func(hr *unstructured.Unstructured)
		want   string
	}{
		{"HelmRepository chart", func(hr *unstructured.Unstructured) {
			unstructured.RemoveNestedField(hr.Object, "spec", "chartRef")
			_ = unstructured.SetNestedMap(hr.Object, map[string]any{"spec": map[string]any{"chart": "hello"}}, "spec", "chart")
		}, "spec.chart"},
		{"HelmChart chartRef", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(hr.Object, "HelmChart", "spec", "chartRef", "kind")
		}, "no OCIRepository"},
		{"chartRef in another namespace", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(hr.Object, "flux-giantswarm", "spec", "chartRef", "namespace")
		}, "another namespace"},
		{"several values sources", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(hr.Object, []any{
				map[string]any{"kind": "Secret", "name": "demo-hello-values"},
				map[string]any{"kind": "ConfigMap", "name": "extra"},
			}, "spec", "valuesFrom")
		}, "2 sources"},
		{"ConfigMap values", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"kind": "ConfigMap", "name": "demo-hello-values"}}, "spec", "valuesFrom")
		}, "ConfigMap demo-hello-values"},
		{"other Secret name", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"kind": "Secret", "name": "shared-values"}}, "spec", "valuesFrom")
		}, "Secret shared-values"},
		{"other values key", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"kind": "Secret", "name": "demo-hello-values", "valuesKey": "extra.yaml"}}, "spec", "valuesFrom")
		}, "key values.yaml"},
		{"target path", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(hr.Object, []any{map[string]any{"kind": "Secret", "name": "demo-hello-values", "targetPath": "a.b"}}, "spec", "valuesFrom")
		}, "into a.b"},
		{"another deployment's label", func(hr *unstructured.Unstructured) {
			labels := hr.GetLabels()
			labels[LabelDeployment] = "demo-other"
			hr.SetLabels(labels)
		}, "cluster-manager's own releases"},
		{"Helm release name differs", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(hr.Object, "hello", "spec", "releaseName")
		}, "runs as the Helm release hello"},
		{"no releaseName with a target namespace", func(hr *unstructured.Unstructured) {
			unstructured.RemoveNestedField(hr.Object, "spec", "releaseName")
		}, "runs as the Helm release hello-demo-hello"},
		{"stored elsewhere", func(hr *unstructured.Unstructured) {
			unstructured.RemoveNestedField(hr.Object, "spec", "storageNamespace")
		}, "keeps its Helm release in org-acme"},
		{"no cluster label", func(hr *unstructured.Unstructured) {
			hr.SetLabels(map[string]string{})
		}, "names no workload cluster"},
		{"no kubeconfig", func(hr *unstructured.Unstructured) {
			unstructured.RemoveNestedField(hr.Object, "spec", "kubeConfig")
		}, "not delivered into a workload cluster"},
		{"another cluster's kubeconfig", func(hr *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(hr.Object, "other-kubeconfig", "spec", "kubeConfig", "secretRef", "name")
		}, "through other-kubeconfig"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hr := composedRelease(t)
			tc.mutate(hr)
			r := AppEditable(hr)
			require.NotNil(t, r)
			assert.Contains(t, r.Reason, tc.want)
		})
	}

	// cluster-manager's GPU operator release passes every structural row
	// but is no app deployment.
	for _, o := range Operator(Cluster{Name: "demo", Namespace: "org-acme"}, OperatorRow{}, nil, OperatorOptions{}) {
		if o.GetKind() == "HelmRelease" {
			r := AppEditable(o)
			require.NotNil(t, r, "the operator release")
			assert.Contains(t, r.Reason, "cluster-manager's own releases")
		}
	}

	// The legacy template's shape: no managed-by label, no valuesFrom.
	hr := composedRelease(t)
	unstructured.RemoveNestedField(hr.Object, "spec", "valuesFrom")
	hr.SetLabels(map[string]string{LabelCluster: "demo"})
	assert.Nil(t, AppEditable(hr), "a release of the same shape that cluster-manager did not write is editable")
}
