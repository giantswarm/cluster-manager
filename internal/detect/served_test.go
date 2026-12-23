package detect

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestServedModelsWithoutTheFirstAPIVersion(t *testing.T) {
	v1alpha2 := LLMISVCResource.WithVersion("v1alpha2")
	crd := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]any{"name": LLMISVCResource.String()},
		"spec": map[string]any{"versions": []any{
			map[string]any{"name": "v1alpha1", "served": false, "storage": false},
			map[string]any{"name": "v1alpha2", "served": true, "storage": true},
		}},
	}}
	model := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha2.GroupVersion().String(), "kind": KindLLMISVC,
		"metadata": map[string]any{"name": "qwen", "namespace": "model-serving"},
		"spec":     map[string]any{"model": map[string]any{"name": "Qwen/Qwen3-8B"}},
	}}
	for name, tc := range map[string]struct {
		crd       *unstructured.Unstructured
		forbidden schema.GroupVersionResource
		want      []string
		refused   string
	}{
		"served in the storage version": {crd: crd, want: []string{"LLMInferenceService model-serving/qwen (Qwen/Qwen3-8B)"}},
		"no CRD":                        {},
		"the CRD cannot be read":        {crd: crd, forbidden: CRDGVR, refused: "read CRD"},
		"the models cannot be listed":   {crd: crd, forbidden: v1alpha2, refused: "list llminferenceservices.serving.kserve.io"},
	} {
		t.Run(name, func(t *testing.T) {
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				CRDGVR: "CustomResourceDefinitionList", LLMISVCGVR: "LLMInferenceServiceList", v1alpha2: "LLMInferenceServiceList",
			})
			if tc.crd != nil {
				_, err := dyn.Resource(CRDGVR).Create(t.Context(), tc.crd.DeepCopy(), metav1.CreateOptions{})
				require.NoError(t, err)
				_, err = dyn.Resource(v1alpha2).Namespace("model-serving").Create(t.Context(), model.DeepCopy(), metav1.CreateOptions{})
				require.NoError(t, err)
			}
			dyn.PrependReactor("*", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
				switch a.GetResource() {
				case LLMISVCGVR:
					return true, nil, apierrors.NewNotFound(LLMISVCResource, "")
				case tc.forbidden:
					return true, nil, apierrors.NewForbidden(tc.forbidden.GroupResource(), "", nil)
				}
				return false, nil, nil
			})
			models, err := ServedModels(t.Context(), dyn)
			if tc.refused != "" {
				require.ErrorContains(t, err, tc.refused)
				return
			}
			require.NoError(t, err)
			var got []string
			for _, m := range models {
				got = append(got, m.String())
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
