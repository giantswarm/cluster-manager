package tools

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"golang.org/x/sync/errgroup"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/giantswarm/cluster-manager/internal/compose"
	"github.com/giantswarm/cluster-manager/internal/detect"
)

// AppDeployment is one HelmRelease delivered to a workload cluster, as the
// app deployment tools read it.
type AppDeployment struct {
	Release   string `json:"release"`
	Namespace string `json:"namespace"`
	Cluster   string `json:"cluster"`
	// Chart is the chart's OCI URL when the release takes it from an
	// OCIRepository, else the chart source as the release names it.
	Chart string `json:"chart,omitempty"`
	// VersionSettings are as deploy_app takes them, read back from the
	// OCIRepository; absent when the source is no OCIRepository.
	*compose.VersionSettings `json:",omitempty"`
	// Installed is the chart version the release last installed or
	// upgraded to.
	Installed       string `json:"installed,omitempty"`
	TargetNamespace string `json:"targetNamespace,omitempty"`
	// Ready is the Ready condition's status (True, False, Unknown), with
	// its message.
	Ready     string `json:"ready,omitempty"`
	Message   string `json:"message,omitempty"`
	Suspended bool   `json:"suspended,omitempty"`
	// ManagedByClusterManager says whether cluster-manager wrote it (an
	// app deployment of deploy_app); false for one adopted on its first
	// edit.
	ManagedByClusterManager bool `json:"managedByClusterManager"`
	// GitOps is the Flux Kustomization that applies it from git, as
	// namespace/name; empty for a release applied live.
	GitOps string `json:"gitOps,omitempty"`
	// Editable says whether deploy_app edits it and delete_app_deployment
	// deletes it, Modes in which modes; Reason says why not. A release
	// applied live is edited in mode apply, or in mode commit, which puts it
	// into git; one applied from git only in mode commit, and only through
	// the Kustomization that lands cluster-manager's directory of the
	// cluster (the call checks its file is there).
	Editable bool     `json:"editable"`
	Modes    []string `json:"modes,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

// AppDeploymentDetail is get_app_deployment's answer: the deployment with
// its values. Secret values show their keys only.
type AppDeploymentDetail struct {
	AppDeployment
	Values map[string]any `json:"values,omitempty"`
	// SecretValues are the values Secret's values, every leaf replaced by
	// "<redacted>"; SecretValuesNote says why they are absent where they
	// cannot be read.
	SecretValues     map[string]any `json:"secretValues,omitempty"`
	SecretValuesNote string         `json:"secretValuesNote,omitempty"`
	// ValuesSecret and PullSecret name the deployment's Secrets.
	ValuesSecret string `json:"valuesSecret,omitempty"`
	PullSecret   string `json:"pullSecret,omitempty"`
}

// AppDeployments is list_app_deployments' answer.
type AppDeployments struct {
	Cluster     string          `json:"cluster"`
	Namespace   string          `json:"namespace"`
	Deployments []AppDeployment `json:"deployments"`
}

// redactedValue stands in for every leaf of the secret values.
const redactedValue = "<redacted>"

// ListAppDeployments lists the HelmReleases delivered to the workload
// cluster through its kubeconfig, each with whether cluster-manager edits
// and deletes it and why not. cluster-manager's own releases (the GPU
// operator, the serving slice, the pools) are not app deployments and are
// left out.
func (s *Service) ListAppDeployments(ctx context.Context, cluster, namespace string) (*AppDeployments, error) {
	defer timed(ctx, "list app deployments", "cluster", cluster)()
	k, err := s.clients(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.getCluster(ctx, k, cluster, namespace)
	if err != nil {
		return nil, err
	}
	dyn := k.Dynamic
	ns := c.GetNamespace()
	list, err := dyn.Resource(HelmReleaseGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list HelmReleases in %s: %w", ns, err)
	}
	var releases []*unstructured.Unstructured
	for i := range list.Items {
		if appDeploymentOf(&list.Items[i], c.GetName()) {
			releases = append(releases, &list.Items[i])
		}
	}
	commitKs := s.commitKustomization(ctx, dyn, c)
	out := &AppDeployments{Cluster: c.GetName(), Namespace: ns, Deployments: make([]AppDeployment, len(releases))}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, hr := range releases {
		g.Go(func() error {
			d, err := readAppDeployment(gctx, dyn, hr, c.GetName(), commitKs)
			if err != nil {
				return err
			}
			out.Deployments[i] = *d
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	sort.Slice(out.Deployments, func(i, j int) bool { return out.Deployments[i].Release < out.Deployments[j].Release })
	return out, nil
}

// GetAppDeployment reads one app deployment with its values; the secret
// values show their keys, never a value.
func (s *Service) GetAppDeployment(ctx context.Context, cluster, namespace, release string) (*AppDeploymentDetail, error) {
	k, err := s.clients(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.getCluster(ctx, k, cluster, namespace)
	if err != nil {
		return nil, err
	}
	dyn := k.Dynamic
	ns := c.GetNamespace()
	hr, err := dyn.Resource(HelmReleaseGVR).Namespace(ns).Get(ctx, release, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && !appDeploymentOf(hr, c.GetName())) {
		return nil, &ErrNotFound{What: fmt.Sprintf("app deployment %s/%s of cluster %s", ns, release, c.GetName())}
	}
	if err != nil {
		return nil, fmt.Errorf("get HelmRelease %s/%s: %w", ns, release, err)
	}
	d, err := readAppDeployment(ctx, dyn, hr, c.GetName(), s.commitKustomization(ctx, dyn, c))
	if err != nil {
		return nil, err
	}
	out := &AppDeploymentDetail{AppDeployment: *d}
	out.Values, _, _ = unstructured.NestedMap(hr.Object, "spec", "values")
	if from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(from) > 0 {
		ref, _ := from[0].(map[string]any)
		if kind, _ := ref["kind"].(string); kind == kindSecret && len(from) == 1 {
			out.ValuesSecret, _ = ref["name"].(string)
		}
		if out.ValuesSecret == compose.AppValuesSecretName(release) {
			values, err := readValuesSecret(ctx, dyn, ns, release)
			if err != nil {
				out.SecretValuesNote = secretValuesNote(err)
			} else {
				out.SecretValues = redactLeaves(values).(map[string]any)
			}
		} else {
			out.SecretValuesNote = "the release reads values from other sources than the deployment's values Secret: cluster-manager does not read them"
		}
	}
	if src := chartSource(hr); src != "" {
		if source, err := dyn.Resource(compose.OCIRepositoryGVR).Namespace(ns).Get(ctx, src, metav1.GetOptions{}); err == nil {
			out.PullSecret, _, _ = unstructured.NestedString(source.Object, "spec", "secretRef", "name")
		}
	}
	return out, nil
}

// secretValuesNote says why the secret values are not shown, without
// anything the Secret holds.
func secretValuesNote(err error) string {
	var status apierrors.APIStatus
	switch {
	case apierrors.IsForbidden(err):
		return "you may not read the values Secret"
	case apierrors.IsNotFound(err):
		return "the values Secret does not exist"
	case errors.As(err, &status):
		return "the values Secret could not be read: " + string(status.Status().Reason)
	}
	return "the values Secret holds no YAML map under " + compose.ValuesSecretKey
}

// redactLeaves is the values with every leaf replaced by "<redacted>": the
// keys, the shape of lists, nothing of a value.
func redactLeaves(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = redactLeaves(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = redactLeaves(x)
		}
		return out
	default:
		return redactedValue
	}
}

// appDeploymentOf says whether the HelmRelease is an app deployment of the
// cluster: delivered into it through its kubeconfig, and not one of
// cluster-manager's own releases (those carry its managed-by label without
// a deployment's).
func appDeploymentOf(hr *unstructured.Unstructured, cluster string) bool {
	kubeconfig, _, _ := unstructured.NestedString(hr.Object, "spec", "kubeConfig", "secretRef", "name")
	if kubeconfig != cluster+"-kubeconfig" {
		return false
	}
	return !compose.OwnedBy(hr) || hr.GetLabels()[compose.LabelDeployment] != ""
}

// chartSource is the name of the OCIRepository the release takes its chart
// from, empty for any other source.
func chartSource(hr *unstructured.Unstructured) string {
	kind, _, _ := unstructured.NestedString(hr.Object, "spec", "chartRef", "kind")
	name, _, _ := unstructured.NestedString(hr.Object, "spec", "chartRef", "name")
	if kind != "OCIRepository" {
		return ""
	}
	return name
}

// readAppDeployment reads the release, its source and whether it is applied
// from git, and decides its editability. A read that fails makes the
// deployment not editable, with the reason, rather than failing the list.
func readAppDeployment(ctx context.Context, dyn dynamic.Interface, hr *unstructured.Unstructured, cluster, commitKs string) (*AppDeployment, error) {
	ns, name := hr.GetNamespace(), hr.GetName()
	d := &AppDeployment{Release: name, Namespace: ns, Cluster: cluster, ManagedByClusterManager: compose.BelongsTo(hr, name)}
	d.TargetNamespace, _, _ = unstructured.NestedString(hr.Object, "spec", "targetNamespace")
	d.Suspended, _, _ = unstructured.NestedBool(hr.Object, "spec", "suspend")
	if cond, found := detect.ReadyCondition(hr); found {
		d.Ready, d.Message = string(cond.Status), cond.Message
	}
	d.Installed = installedVersion(hr)
	if src := chartSource(hr); src != "" {
		source, err := dyn.Resource(compose.OCIRepositoryGVR).Namespace(ns).Get(ctx, src, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			d.Chart = "OCIRepository " + src + " (missing)"
		case err != nil:
			// One unreadable source does not hide the other deployments.
			d.Chart = "OCIRepository " + src
			d.Reason = fmt.Sprintf("OCIRepository %s/%s cannot be read as you: %s", ns, src, readFailure(err))
		default:
			d.Chart, _, _ = unstructured.NestedString(source.Object, "spec", "url")
			ref, _, _ := unstructured.NestedMap(source.Object, "spec", "ref")
			if v, ok := compose.ReadVersionSettings(ref); ok {
				d.VersionSettings = &v
			}
		}
	} else {
		d.Chart = describeChart(hr)
	}
	if d.Reason == "" {
		d.Reason = appRefusal(hr, cluster)
	}
	ks, err := inGit(ctx, dyn, hr)
	var refused *ErrRefused
	switch {
	case errors.As(err, &refused):
		if d.Reason == "" {
			d.Reason = refused.Reason
		}
	case err != nil:
		if d.Reason == "" {
			d.Reason = "whether Flux applies it from git cannot be read: " + readFailure(err)
		}
	case ks != "":
		d.GitOps = ks
	}
	switch {
	case d.Reason != "":
	case ks == "":
		d.Modes = []string{ModeApply}
		if commitKs != "" {
			d.Modes = append(d.Modes, ModeCommit)
		}
	case ks == commitKs:
		d.Modes = []string{ModeCommit}
	case commitKs == "":
		d.Reason = fmt.Sprintf("HelmRelease %s/%s is applied from git by Flux Kustomization %s: change it in the git repository", ns, name, ks)
	default:
		d.Reason = fmt.Sprintf("HelmRelease %s/%s is applied from git by Flux Kustomization %s, not by %s, which lands cluster-manager's directory of the cluster: change it where it is", ns, name, ks, commitKs)
	}
	d.Editable = len(d.Modes) > 0
	return d, nil
}

// commitKustomization is the Flux Kustomization that lands
// cluster-manager's directory of the cluster in mode commit, empty where
// this server offers no commit mode or the cluster is not reconciled from
// git.
func (s *Service) commitKustomization(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured) string {
	if !s.CommitAvailable() {
		return ""
	}
	loc, err := commitLocationOf(ctx, dyn, c)
	if err != nil {
		return ""
	}
	return loc.kustomization
}

// readFailure says why a read failed: the API server's reason where it
// gave one, else the error.
func readFailure(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Reason != "" {
		return string(status.Status().Reason)
	}
	return err.Error()
}

// describeChart names a chart source that is no OCIRepository: an inline
// chart template's chart and source, or the chartRef as written.
func describeChart(hr *unstructured.Unstructured) string {
	if chart, _, _ := unstructured.NestedString(hr.Object, "spec", "chart", "spec", "chart"); chart != "" {
		kind, _, _ := unstructured.NestedString(hr.Object, "spec", "chart", "spec", "sourceRef", "kind")
		src, _, _ := unstructured.NestedString(hr.Object, "spec", "chart", "spec", "sourceRef", "name")
		return fmt.Sprintf("%s from %s %s", chart, kind, src)
	}
	kind, _, _ := unstructured.NestedString(hr.Object, "spec", "chartRef", "kind")
	name, _, _ := unstructured.NestedString(hr.Object, "spec", "chartRef", "name")
	if kind == "" {
		return ""
	}
	return kind + " " + name
}

// installedVersion is the chart version of the release's latest Helm
// release, from helm-controller's history.
func installedVersion(hr *unstructured.Unstructured) string {
	history, _, _ := unstructured.NestedSlice(hr.Object, "status", "history")
	if len(history) == 0 {
		return ""
	}
	latest, _ := history[0].(map[string]any)
	v, _ := latest["chartVersion"].(string)
	return v
}
