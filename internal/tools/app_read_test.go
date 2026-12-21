package tools

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

// legacyApp stages a release the legacy template wrote in the editable
// shape, with its OCIRepository and a values Secret, none labelled by
// cluster-manager.
func legacyApp(t *testing.T, l *lab, name string) {
	t.Helper()
	putApp(t, l, map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository",
		"metadata": map[string]any{"name": name, "namespace": "org-acme"},
		"spec":     map[string]any{"url": helloChart, "ref": map[string]any{"semver": ">=1.0.0-0 <1.5.0"}, "interval": "1h0m0s"},
	})
	putApp(t, l, map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": name + "-values", "namespace": "org-acme"},
		"data":     map[string]any{"values.yaml": "dG9rZW46IGhpZGRlbi12YWx1ZQo="},
	})
	putApp(t, l, map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": name, "namespace": "org-acme", "labels": map[string]any{compose.LabelCluster: "wc1"}},
		"spec": map[string]any{
			"chartRef": map[string]any{"kind": "OCIRepository", "name": name}, "releaseName": name,
			"targetNamespace": "legacy", "storageNamespace": "legacy",
			"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "wc1-kubeconfig"}},
			"values":     map[string]any{"greeting": "hi"},
			"valuesFrom": []any{map[string]any{"kind": "Secret", "name": name + "-values", "valuesKey": "values.yaml"}},
		},
		"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "True", "message": "Helm install succeeded"}},
			"history":    []any{map[string]any{"chartVersion": "1.1.0"}},
		},
	})
}

// TestListAppDeployments: the releases delivered into wc1, each with its
// version settings and editability; other clusters' releases and
// cluster-manager's own are left out.
func TestListAppDeployments(t *testing.T) {
	l, svc := appLab(t)
	in := hello(false)
	in.Policy = string(compose.UpgradeMinor)
	_, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)
	legacyApp(t, l, "wc1-legacy")
	// Out of the editable shape: an inline chart template.
	putApp(t, l, map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": "wc1-templated", "namespace": "org-acme", "labels": map[string]any{compose.LabelCluster: "wc1"}},
		"spec": map[string]any{
			"chart":      map[string]any{"spec": map[string]any{"chart": "hello", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "catalog"}}},
			"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "wc1-kubeconfig"}},
		},
	})
	// cluster-manager's own, and another cluster's.
	putApp(t, l, map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": "wc1-gpu-l4", "namespace": "org-acme", "labels": map[string]any{compose.LabelManagedBy: compose.ManagedBy, compose.LabelCluster: "wc1"}},
		"spec":     map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "wc1-kubeconfig"}}},
	})
	putApp(t, l, map[string]any{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]any{"name": "wc2-hello", "namespace": "org-acme", "labels": map[string]any{compose.LabelCluster: "wc2"}},
		"spec":     map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "wc2-kubeconfig"}}},
	})

	out, err := svc.ListAppDeployments(context.Background(), "wc1", "")
	require.NoError(t, err)
	byName := map[string]AppDeployment{}
	for _, d := range out.Deployments {
		byName[d.Release] = d
	}
	require.Len(t, byName, 3, "%v", out.Deployments)

	own := byName[helloRelease]
	assert.True(t, own.Editable)
	assert.True(t, own.ManagedByClusterManager)
	assert.Equal(t, helloChart, own.Chart)
	require.NotNil(t, own.VersionSettings)
	assert.Equal(t, compose.VersionSettings{Version: "1.0.0", Policy: compose.UpgradeMinor}, *own.VersionSettings)

	legacy := byName["wc1-legacy"]
	assert.True(t, legacy.Editable, legacy.Reason)
	assert.False(t, legacy.ManagedByClusterManager)
	assert.Equal(t, compose.UpgradeCustom, legacy.Policy)
	assert.Equal(t, "1.1.0", legacy.Installed)
	assert.Equal(t, "True", legacy.Ready)

	templated := byName["wc1-templated"]
	assert.False(t, templated.Editable)
	assert.NotEmpty(t, templated.Reason)
	assert.Equal(t, "hello from HelmRepository catalog", templated.Chart)
}

// TestListAppDeploymentsNamesTheGitOwner: a release a Kustomization applies
// from git is not editable live, and says by which.
func TestListAppDeploymentsNamesTheGitOwner(t *testing.T) {
	l, svc := appLab(t)
	legacyApp(t, l, "wc1-legacy")
	labelFlux(t, l, HelmReleaseGVR, "org-acme", "wc1-legacy", "fleet")
	_, err := l.installation.Resource(KustomizationGVR).Namespace("default").Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
		"metadata": map[string]any{"name": "fleet", "namespace": "default"},
		"spec":     map[string]any{"path": "./apps", "prune": true},
		"status":   map[string]any{"inventory": map[string]any{"entries": []any{map[string]any{"id": "org-acme_wc1-legacy_helm.toolkit.fluxcd.io_HelmRelease", "v": "v2"}}}},
	}}, metav1.CreateOptions{})
	require.NoError(t, err)

	out, err := svc.ListAppDeployments(context.Background(), "wc1", "")
	require.NoError(t, err)
	require.Len(t, out.Deployments, 1)
	assert.Equal(t, "default/fleet", out.Deployments[0].GitOps)
	assert.False(t, out.Deployments[0].Editable)
	assert.Contains(t, out.Deployments[0].Reason, "applied from git by Flux Kustomization default/fleet")

	_, err = svc.DeleteApp(context.Background(), DeleteAppInput{Cluster: "wc1", Name: "wc1-legacy", Mode: ModeApply})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "remove it from the git repository")
}

// TestGetAppDeployment: the values, the secret values' keys with every
// value redacted, and the Secrets by name.
func TestGetAppDeployment(t *testing.T) {
	l, svc := appLab(t)
	legacyApp(t, l, "wc1-legacy")
	out, err := svc.GetAppDeployment(context.Background(), "wc1", "", "wc1-legacy")
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"greeting": "hi"}, out.Values)
	assert.Equal(t, map[string]any{"token": "<redacted>"}, out.SecretValues)
	assert.Equal(t, "wc1-legacy-values", out.ValuesSecret)
	noSecrets(t, out)

	_, err = svc.GetAppDeployment(context.Background(), "wc1", "", "wc1-nothing")
	var nf *ErrNotFound
	require.ErrorAs(t, err, &nf)
}

// TestDeleteApp: the release, its source and its Secrets, release first;
// a dry run deletes nothing.
func TestDeleteApp(t *testing.T) {
	l, svc := appLab(t)
	in := hello(false)
	in.SecretValues = map[string]any{"apiKey": "s-key"}
	in.RegistryUsername, in.RegistryPassword = "reader", helloPassword
	_, err := svc.DeployApp(context.Background(), in)
	require.NoError(t, err)

	del := DeleteAppInput{Cluster: "wc1", Name: helloRelease, Mode: ModeApply, DryRun: true}
	out, err := svc.DeleteApp(context.Background(), del)
	require.NoError(t, err)
	var order []string
	for _, o := range out.Objects {
		order = append(order, o.Kind+"/"+o.Name+":"+o.Action)
	}
	assert.Equal(t, []string{
		"HelmRelease/wc1-hello:would-delete", "OCIRepository/wc1-hello:would-delete",
		"Secret/wc1-hello-pull:would-delete", "Secret/wc1-hello-values:would-delete",
	}, order)
	assert.Equal(t, "would-delete", out.App.PullSecret)
	getApp(t, l, "HelmRelease", helloRelease)

	del.DryRun = false
	out, err = svc.DeleteApp(context.Background(), del)
	require.NoError(t, err)
	assert.Len(t, out.Objects, 4)
	assert.Contains(t, out.NextStep, "uninstalls wc1-hello")
	for kind, name := range map[string]string{"HelmRelease": helloRelease, "OCIRepository": helloRelease, "Secret": helloRelease + "-values"} {
		_, err := l.installation.Resource(appGVRs[kind]).Namespace("org-acme").Get(context.Background(), name, metav1.GetOptions{})
		assert.Error(t, err, kind)
	}

	_, err = svc.DeleteApp(context.Background(), del)
	var nf *ErrNotFound
	require.ErrorAs(t, err, &nf, "a re-run finds nothing")
}

// TestDeleteAppAdoptsALegacyDeployment and keeps a pull Secret it shares.
func TestDeleteAppAdoptsALegacyDeployment(t *testing.T) {
	l, svc := appLab(t)
	legacyApp(t, l, "wc1-legacy")
	src := getApp(t, l, "OCIRepository", "wc1-legacy")
	require.NoError(t, unstructured.SetNestedField(src.Object, "shared-pull", "spec", "secretRef", "name"))
	_, err := l.installation.Resource(compose.OCIRepositoryGVR).Namespace("org-acme").Update(context.Background(), src, metav1.UpdateOptions{})
	require.NoError(t, err)

	out, err := svc.DeleteApp(context.Background(), DeleteAppInput{Cluster: "wc1", Name: "wc1-legacy", Mode: ModeApply})
	require.NoError(t, err)
	assert.True(t, out.App.Adopted)
	assert.Len(t, out.Objects, 3)
	assert.Equal(t, "kept", out.App.PullSecret)
	require.Len(t, out.Warnings, 1)
	assert.Contains(t, out.Warnings[0], "shared-pull")
}

// TestDeleteAppRefusals: nothing is deleted when any object is not the
// deployment's, or the release is not editable.
func TestDeleteAppRefusals(t *testing.T) {
	t.Run("another deployment's Secret", func(t *testing.T) {
		l, svc := appLab(t)
		legacyApp(t, l, "wc1-legacy")
		secret := getApp(t, l, "Secret", "wc1-legacy-values")
		secret.SetLabels(map[string]string{compose.LabelManagedBy: compose.ManagedBy, compose.LabelDeployment: "wc1-other"})
		_, err := l.installation.Resource(compose.SecretGVR).Namespace("org-acme").Update(context.Background(), secret, metav1.UpdateOptions{})
		require.NoError(t, err)
		_, err = svc.DeleteApp(context.Background(), DeleteAppInput{Cluster: "wc1", Name: "wc1-legacy", Mode: ModeApply})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "never deletes it")
		getApp(t, l, "HelmRelease", "wc1-legacy")
	})
	t.Run("out of the editable shape", func(t *testing.T) {
		l, svc := appLab(t)
		legacyApp(t, l, "wc1-legacy")
		hr := getApp(t, l, "HelmRelease", "wc1-legacy")
		require.NoError(t, unstructured.SetNestedField(hr.Object, "kube-system", "spec", "storageNamespace"))
		_, err := l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").Update(context.Background(), hr, metav1.UpdateOptions{})
		require.NoError(t, err)
		_, err = svc.DeleteApp(context.Background(), DeleteAppInput{Cluster: "wc1", Name: "wc1-legacy", Mode: ModeApply})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not edit it")
	})
	t.Run("cluster-manager's own release", func(t *testing.T) {
		l, svc := appLab(t)
		putApp(t, l, map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
			"metadata": map[string]any{"name": "wc1-gpu-l4", "namespace": "org-acme", "labels": map[string]any{compose.LabelManagedBy: compose.ManagedBy, compose.LabelCluster: "wc1"}},
			"spec":     map[string]any{"kubeConfig": map[string]any{"secretRef": map[string]any{"name": "wc1-kubeconfig"}}},
		})
		_, err := svc.DeleteApp(context.Background(), DeleteAppInput{Cluster: "wc1", Name: "wc1-gpu-l4", Mode: ModeApply})
		var nf *ErrNotFound
		require.ErrorAs(t, err, &nf, "no app deployment")
	})
}
