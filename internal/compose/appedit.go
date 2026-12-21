package compose

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// AppEditRefusal is why an existing HelmRelease is not an app deployment
// cluster-manager edits or deletes; nil when its shape allows it.
type AppEditRefusal struct {
	// Reason is the refusal as a person reads it.
	Reason string
}

func (r *AppEditRefusal) Error() string { return r.Reason }

// AppEditable applies the structural rows of the safe-edit rule to a
// HelmRelease: its chart comes from an OCIRepository through `chartRef`, its
// values are inline plus at most the deployment's one values Secret, and it
// is delivered into a workload cluster through the cluster's kubeconfig
// Secret. The rows that need reads beyond the object — whether the
// OCIRepository is the release's own, whether a git-owned release's file
// sits in cluster-manager's directory — are the caller's.
//
// The HelmRelease need not be cluster-manager's: one the legacy App
// Deployment template wrote in the same shape is edited as well. One of
// cluster-manager's other releases (the GPU operator, the slice, a pool) is
// never an app deployment. Its Helm release name and storage namespace must
// be the ones AppDeployment renders, or an edit would make helm-controller
// uninstall and reinstall the app.
func AppEditable(hr *unstructured.Unstructured) *AppEditRefusal {
	name := hr.GetName()
	if l := hr.GetLabels(); l[LabelManagedBy] == ManagedBy && l[LabelDeployment] != name {
		return &AppEditRefusal{Reason: fmt.Sprintf("%s is one of cluster-manager's own releases, not an app deployment", name)}
	}
	target, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace")
	if helm := helmReleaseName(hr, target); helm != name {
		return &AppEditRefusal{Reason: fmt.Sprintf("%s runs as the Helm release %s; cluster-manager edits a release whose Helm release name is its own name, since changing it would uninstall and reinstall the app", name, helm)}
	}
	storage, _, _ := unstructured.NestedString(hr.Object, "spec", "storageNamespace")
	if storage == "" {
		storage = hr.GetNamespace()
	}
	if storage != target {
		return &AppEditRefusal{Reason: fmt.Sprintf("%s keeps its Helm release in %s, not in its target namespace %q; cluster-manager edits a release stored where it installs, since moving it would reinstall the app", name, storage, target)}
	}
	kind, _, _ := unstructured.NestedString(hr.Object, "spec", "chartRef", "kind")
	if kind != "OCIRepository" {
		if _, ok, _ := unstructured.NestedMap(hr.Object, "spec", "chart"); ok {
			return &AppEditRefusal{Reason: fmt.Sprintf("%s takes its chart from a HelmRepository or GitRepository (spec.chart), not from an OCIRepository through spec.chartRef", name)}
		}
		return &AppEditRefusal{Reason: fmt.Sprintf("%s takes its chart from no OCIRepository (spec.chartRef.kind %q)", name, kind)}
	}
	if ns, _, _ := unstructured.NestedString(hr.Object, "spec", "chartRef", "namespace"); ns != "" && ns != hr.GetNamespace() {
		return &AppEditRefusal{Reason: fmt.Sprintf("%s takes its chart from an OCIRepository in another namespace (%s)", name, ns)}
	}
	from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom")
	switch {
	case len(from) > 1:
		return &AppEditRefusal{Reason: fmt.Sprintf("%s reads values from %d sources; cluster-manager edits a release with inline values and at most its one values Secret %s", name, len(from), AppValuesSecretName(name))}
	case len(from) == 1:
		src, _ := from[0].(map[string]any)
		k, _ := src["kind"].(string)
		n, _ := src["name"].(string)
		key, _ := src["valuesKey"].(string)
		if k != "Secret" || n != AppValuesSecretName(name) || (key != "" && key != ValuesSecretKey) {
			return &AppEditRefusal{Reason: fmt.Sprintf("%s reads values from %s %s; cluster-manager edits a release whose only values source is the Secret %s (key %s)", name, k, n, AppValuesSecretName(name), ValuesSecretKey)}
		}
		if t, _ := src["targetPath"].(string); t != "" {
			return &AppEditRefusal{Reason: fmt.Sprintf("%s reads its values Secret into %s; cluster-manager edits a values Secret merged at the root", name, t)}
		}
	}
	cluster := hr.GetLabels()[LabelCluster]
	if cluster == "" {
		return &AppEditRefusal{Reason: fmt.Sprintf("%s names no workload cluster (label %s)", name, LabelCluster)}
	}
	secret, _, _ := unstructured.NestedString(hr.Object, "spec", "kubeConfig", "secretRef", "name")
	if secret != KubeconfigSecretName(cluster) {
		if secret == "" {
			return &AppEditRefusal{Reason: fmt.Sprintf("%s is not delivered into a workload cluster: it has no kubeconfig Secret", name)}
		}
		return &AppEditRefusal{Reason: fmt.Sprintf("%s is delivered through %s, not through its cluster's %s", name, secret, KubeconfigSecretName(cluster))}
	}
	return nil
}

// helmReleaseName is the name helm-controller gives the Helm release of hr:
// spec.releaseName, else `<targetNamespace>-<name>` with a target namespace,
// else the HelmRelease's name.
func helmReleaseName(hr *unstructured.Unstructured, target string) string {
	if n, _, _ := unstructured.NestedString(hr.Object, "spec", "releaseName"); n != "" {
		return n
	}
	if target != "" {
		return target + "-" + hr.GetName()
	}
	return hr.GetName()
}
