package tools

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/giantswarm/gitops-commit/dryrun"
	"github.com/giantswarm/gitops-commit/manifest"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/cluster-manager/internal/compose"
	"github.com/giantswarm/cluster-manager/internal/registry"
)

// DeployAppInput is deploy_app's input.
type DeployAppInput struct {
	// Cluster is the workload cluster, Namespace its org namespace (found
	// when empty).
	Cluster   string
	Namespace string
	// Name is the release name; empty is `<cluster>-<chart>`.
	Name string
	// Chart is the chart's location, `oci://<registry>/<repository>`.
	Chart string
	// Version, Policy, Range, SemverFilter and IncludePrereleases are the
	// chart version and how the deployment follows new ones
	// (compose.AppDeploymentSpec).
	Version            string
	Policy             string
	Range              string
	SemverFilter       string
	IncludePrereleases bool
	// TargetNamespace is the namespace in the cluster the chart installs
	// into; on an update, empty keeps the deployment's.
	TargetNamespace string
	// Values are the inline values; SecretValues go to the deployment's
	// values Secret. On an update, nil SecretValues keep the existing
	// Secret.
	Values       map[string]any
	SecretValues map[string]any
	// RegistryUsername and RegistryPassword are the credential Flux pulls a
	// private chart with; on an update, none keeps the existing pull Secret.
	RegistryUsername string
	RegistryPassword string
	// Update edits an existing deployment; without it an existing release of
	// the name is refused.
	Update bool
	Mode   string
	DryRun bool
}

// AppDeploymentInfo is deploy_app's account of the deployment it wrote.
type AppDeploymentInfo struct {
	Release   string `json:"release"`
	Namespace string `json:"namespace"`
	Chart     string `json:"chart"`
	// Version is the version asked for: the pinned tag, or the floor of the
	// range.
	Version       string `json:"version,omitempty"`
	UpgradePolicy string `json:"upgradePolicy"`
	// Tag, Semver and SemverFilter are the OCIRepository's reference.
	Tag          string `json:"tag,omitempty"`
	Semver       string `json:"semver,omitempty"`
	SemverFilter string `json:"semverFilter,omitempty"`
	// Resolves is the version Flux installs now: the tag, or the newest one
	// the range picks from the registry's tags.
	Resolves        string `json:"resolves"`
	TargetNamespace string `json:"targetNamespace"`
	// ValuesSecret and PullSecret say what happens to the deployment's two
	// Secrets: written, kept, or none. Their content is never part of the
	// answer.
	ValuesSecret string `json:"valuesSecret"`
	PullSecret   string `json:"pullSecret"`
	// Adopted marks an update of a deployment cluster-manager did not
	// write (the legacy App Deployment template's), in the shape it edits:
	// its objects carry cluster-manager's labels from now on.
	Adopted bool `json:"adopted,omitempty"`
	// SchemaChecked says whether the values were checked against the
	// chart's values schema; false for a chart that ships none.
	SchemaChecked bool `json:"schemaChecked"`
}

// What happens to a deployment's Secret (AppDeploymentInfo).
const (
	secretWritten = "written"
	secretKept    = "kept"
	secretNone    = "none"
)

// DeployApp creates or updates an app deployment: a catalog chart deployed to
// a workload cluster as an OCIRepository and a HelmRelease in the cluster's
// org namespace, delivered into the cluster through its kubeconfig Secret,
// with the values Secret and pull Secret it needs (compose.AppDeployment).
//
// Every refusal comes before any write: a chart outside the registry allow
// list, the installation's own cluster, an existing release without update
// (or update without one), a release the safe-edit rule leaves alone
// (compose.AppEditable), a chart, namespace or Secret an edit would change
// under the release, values the chart's schema rejects at the version Flux
// installs, an object of a deployment's name that is someone else's — a
// Secret included —, an object Flux applies from git, and what the
// installation refuses in a server-side dry run as the caller. Secret values
// and the registry password are never part of the answer, the log or an
// error.
func (s *Service) DeployApp(ctx context.Context, in DeployAppInput) (*WriteResult, error) {
	start := time.Now()
	if err := s.checkMode(in.Mode, true); err != nil {
		return nil, err
	}
	ref, err := registry.ParseRef(in.Chart)
	if err != nil {
		return nil, &ErrRefused{Reason: err.Error()}
	}
	if err := s.registries.Check(ref); err != nil {
		return nil, &ErrRefused{Reason: err.Error()}
	}
	if s.charts == nil {
		return nil, &ErrRefused{Reason: "this server reads no chart registry, so it cannot check a chart before deploying it"}
	}
	k, err := s.clients(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.getCluster(ctx, k, in.Cluster, in.Namespace)
	if err != nil {
		return nil, err
	}
	if s.ownCluster(c) {
		return nil, &ErrRefused{Reason: fmt.Sprintf("%s is the installation's own cluster: deploy_app deploys to workload clusters only", c.GetName())}
	}
	dyn := k.Dynamic
	name := in.Name
	if name == "" {
		name = compose.DefaultAppReleaseName(c.GetName(), ref)
	}
	// Commit mode: the target first, read on the installation, so that a
	// refused one is refused without the person's grant; then the grant,
	// before anything else is read.
	var loc commitLocation
	if in.Mode == ModeCommit {
		if loc, err = appWriteLocation(ctx, dyn, c, name); err != nil {
			return nil, err
		}
	}
	if ctx, err = s.authorizeCommit(ctx, in.Mode); err != nil {
		return nil, err
	}
	spec := compose.AppDeploymentSpec{
		Cluster:            compose.Cluster{Name: c.GetName(), Namespace: c.GetNamespace(), UID: string(c.GetUID())},
		Name:               name,
		Chart:              ref,
		Version:            in.Version,
		Policy:             compose.UpgradePolicy(in.Policy),
		Range:              in.Range,
		SemverFilter:       in.SemverFilter,
		IncludePrereleases: in.IncludePrereleases,
		TargetNamespace:    in.TargetNamespace,
		Values:             in.Values,
		SecretValues:       in.SecretValues,
	}
	if in.RegistryUsername != "" || in.RegistryPassword != "" {
		spec.Pull = &compose.RegistryCredential{Username: in.RegistryUsername, Password: in.RegistryPassword}
	}

	edit, err := s.existingApp(ctx, dyn, c, name, in.Update)
	if err != nil {
		return nil, err
	}
	keptSecretValues := map[string]any(nil)
	if edit != nil {
		if err := edit.fit(&spec, ref); err != nil {
			return nil, err
		}
		if spec.KeepValuesSecret {
			if keptSecretValues, err = readValuesSecret(ctx, dyn, c.GetNamespace(), name); err != nil {
				return nil, err
			}
		}
	}

	objs, err := compose.AppDeployment(spec)
	if err != nil {
		return nil, &ErrRefused{Reason: err.Error()}
	}
	if edit != nil {
		if err := edit.keepsEverything(objs); err != nil {
			return nil, err
		}
	}
	info := appInfo(spec, objs)
	if info.Resolves, err = s.resolveAppVersion(ctx, ref, info); err != nil {
		return nil, err
	}
	chart, err := s.charts.Chart(ctx, ref, info.Resolves)
	if err != nil {
		return nil, err
	}
	secretLayer := spec.SecretValues
	if spec.KeepValuesSecret {
		secretLayer = keptSecretValues
	}
	if err := compose.ValidateAppValues(chart, spec.Values, secretLayer); err != nil {
		return nil, &ErrRefused{Reason: err.Error()}
	}
	schema, err := compose.ChartSchema(chart)
	if err != nil {
		return nil, &ErrRefused{Reason: err.Error()}
	}
	info.SchemaChecked = schema != nil
	info.Adopted = edit != nil && edit.adopt

	out := &WriteResult{Cluster: c.GetName(), Namespace: c.GetNamespace(), Release: name, Mode: in.Mode, DryRun: in.DryRun, ChartVersion: info.Resolves, App: info}
	if in.Mode == ModeCommit {
		if err := s.commitApp(ctx, dyn, c, loc, objs, edit, spec, in, out); err != nil {
			return nil, err
		}
		logApplied(ctx, "deploy_app", out, start, 0)
		return out, nil
	}
	// The installation's own verdict on the objects, as the caller, before
	// anything is written: admission (Kyverno's flux-multi-tenancy among
	// it), the CRDs' schemas, the caller's RBAC.
	if err := dryRunApp(ctx, k, manifest.Change{Apply: objs}); err != nil {
		return nil, err
	}
	budget := s.budget(ctx, start, 0)
	if err := applyAllWith(ctx, dyn, objs, in.DryRun, out, budget, appPlanner(name, edit)); err != nil {
		return nil, err
	}
	logApplied(ctx, "deploy_app", out, start, 0)
	return out, nil
}

// appEdit is the existing deployment an update edits.
type appEdit struct {
	release *unstructured.Unstructured
	source  *unstructured.Unstructured
	// adopt marks a deployment cluster-manager did not write: its objects
	// are updated although they are not labelled as the deployment's.
	adopt bool
	// valuesSecret and pullSecret are the names of the Secrets the
	// deployment references; empty for none.
	valuesSecret string
	pullSecret   string
}

// existingApp reads the release of the name and checks it against update:
// nil for none (a create); refused when one exists without update, when
// update finds none, and when the safe-edit rule leaves it alone.
// appRefusal is why cluster-manager does not edit or delete the HelmRelease
// as an app deployment of the cluster, empty when it does: the safe-edit
// rule (compose.AppEditable), delivery to this cluster, and a chart source
// of its own. Whether it is applied from git is the planner's.
func appRefusal(hr *unstructured.Unstructured, cluster string) string {
	ns, name := hr.GetNamespace(), hr.GetName()
	if r := compose.AppEditable(hr); r != nil {
		return r.Reason + ": cluster-manager does not edit it"
	}
	if got := hr.GetLabels()[compose.LabelCluster]; got != cluster {
		return fmt.Sprintf("HelmRelease %s/%s is delivered to cluster %s, not %s", ns, name, got, cluster)
	}
	if src, _, _ := unstructured.NestedString(hr.Object, "spec", "chartRef", "name"); src != name {
		return fmt.Sprintf("HelmRelease %s/%s takes its chart from OCIRepository %s, not from its own of the same name: cluster-manager does not edit a source other releases may share", ns, name, src)
	}
	return ""
}

func (s *Service) existingApp(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured, name string, update bool) (*appEdit, error) {
	ns := c.GetNamespace()
	hr, err := dyn.Resource(HelmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		if update {
			return nil, &ErrNotFound{What: fmt.Sprintf("app deployment %s/%s", ns, name)}
		}
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("get HelmRelease %s/%s: %w", ns, name, err)
	case !update:
		return nil, &ErrRefused{Reason: fmt.Sprintf("HelmRelease %s/%s exists: choose another release name, or pass update: true to edit it", ns, name)}
	}
	if reason := appRefusal(hr, c.GetName()); reason != "" {
		return nil, &ErrRefused{Reason: reason}
	}
	source, err := dyn.Resource(compose.OCIRepositoryGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get OCIRepository %s/%s: %w", ns, name, err)
	}
	e := &appEdit{release: hr, source: source, adopt: !compose.BelongsTo(hr, name)}
	if from, _, _ := unstructured.NestedSlice(hr.Object, "spec", "valuesFrom"); len(from) == 1 {
		e.valuesSecret = compose.AppValuesSecretName(name)
	}
	e.pullSecret, _, _ = unstructured.NestedString(source.Object, "spec", "secretRef", "name")
	return e, nil
}

// fit checks an update against the deployment it edits and completes the
// spec from it: the chart and the target namespace stay, the Secrets not
// given are kept.
func (e *appEdit) fit(spec *compose.AppDeploymentSpec, ref registry.Ref) error {
	name := e.release.GetName()
	url, _, _ := unstructured.NestedString(e.source.Object, "spec", "url")
	if url != ref.String() {
		return &ErrRefused{Reason: fmt.Sprintf("%s deploys %s: an edit keeps the chart — deploy %s as a new release instead", name, url, ref)}
	}
	target, _, _ := unstructured.NestedString(e.release.Object, "spec", "targetNamespace")
	switch spec.TargetNamespace {
	case "":
		spec.TargetNamespace = target
	case target:
	default:
		return &ErrRefused{Reason: fmt.Sprintf("%s installs into namespace %s: an edit keeps it, since moving the release reinstalls the app", name, target)}
	}
	if spec.Values == nil {
		spec.Values, _, _ = unstructured.NestedMap(e.release.Object, "spec", "values")
	}
	if err := e.fitVersion(spec); err != nil {
		return err
	}
	if spec.SecretValues == nil && e.valuesSecret != "" {
		spec.KeepValuesSecret = true
	}
	if spec.Pull == nil && e.pullSecret != "" {
		if e.pullSecret != compose.AppPullSecretName(name) {
			return &ErrRefused{Reason: fmt.Sprintf("%s pulls its chart with Secret %s, not its own %s: enter the registry username and password to replace it", name, e.pullSecret, compose.AppPullSecretName(name))}
		}
		spec.KeepPullSecret = true
	}
	return nil
}

// fitVersion keeps the deployment's version settings when the edit gives
// none, as compose.ReadVersionSettings reads them back from its
// OCIRepository. An edit that gives any of them gives the version settings
// anew; one that follows a range must then say its upgradePolicy, so that a
// new version alone never pins it.
func (e *appEdit) fitVersion(spec *compose.AppDeploymentSpec) error {
	name := e.release.GetName()
	ref, _, _ := unstructured.NestedMap(e.source.Object, "spec", "ref")
	live, ok := compose.ReadVersionSettings(ref)
	given := spec.Version != "" || spec.Policy != "" || spec.Range != "" || spec.SemverFilter != "" || spec.IncludePrereleases
	switch {
	case !given && !ok:
		return &ErrRefused{Reason: fmt.Sprintf("OCIRepository %s pins a digest, or names neither a tag nor a semver range: give the version settings", name)}
	case !given:
		spec.Version, spec.Policy, spec.Range = live.Version, live.Policy, live.Range
		spec.SemverFilter, spec.IncludePrereleases = live.SemverFilter, live.IncludePrereleases
	case spec.Policy == "" && ok && live.Policy != compose.UpgradeNone:
		rng, _ := ref["semver"].(string)
		return &ErrRefused{Reason: fmt.Sprintf("%s follows the range %s (upgradePolicy %s): give the upgradePolicy with the new version settings, or none to pin the version", name, rng, live.Policy)}
	}
	return nil
}

// keptFields are the spec fields an edit replaces on purpose: the values,
// and the version settings.
var keptFields = map[string]bool{"spec.values": true, "spec.ref": true}

// droppedFields are the leaf paths of what the live object's spec sets and
// the rendered one does not: an edit writes the rendered spec whole, so each
// of them would be lost. Maps are walked key by key (a map the rendered spec
// lacks as empty, so the paths name leaves), anything else compared whole.
func droppedFields(live, rendered map[string]any, path string, out *[]string) {
	for k, v := range live {
		p := path + "." + k
		if keptFields[p] {
			continue
		}
		r, ok := rendered[k]
		lm, lok := v.(map[string]any)
		if lok && len(lm) > 0 {
			rm, _ := r.(map[string]any)
			droppedFields(lm, rm, p, out)
			continue
		}
		if !ok {
			*out = append(*out, p)
		}
	}
}

// keepsEverything refuses an edit that would drop what the live objects set
// beyond what cluster-manager renders: a provider, verification,
// post-renderers, dependencies, anything set by hand or by another template.
func (e *appEdit) keepsEverything(objs []*unstructured.Unstructured) error {
	for _, live := range []*unstructured.Unstructured{e.release, e.source} {
		for _, o := range objs {
			if o.GetKind() != live.GetKind() || o.GetName() != live.GetName() {
				continue
			}
			ls, _, _ := unstructured.NestedMap(live.Object, "spec")
			rs, _, _ := unstructured.NestedMap(o.Object, "spec")
			var found, lost []string
			droppedFields(ls, rs, "spec", &found)
			// What the API server defaults the live object carries and the
			// rendered one gets back on the update: not lost.
			defaults := serverDefaults[live.GetAPIVersion()+"/"+live.GetKind()]
			for _, path := range found {
				if !serverDefaulted(defaults, path, live, o) {
					lost = append(lost, path)
				}
			}
			if len(lost) > 0 {
				sort.Strings(lost)
				return &ErrRefused{Reason: fmt.Sprintf("%s %s/%s sets %s, which cluster-manager does not render: an edit would drop it, so cluster-manager does not edit it", live.GetKind(), live.GetNamespace(), live.GetName(), strings.Join(lost, ", "))}
			}
		}
	}
	return nil
}

// readValuesSecret reads the deployment's values Secret as the caller, for
// the schema check of an edit that keeps it. Its content stays in the call.
func readValuesSecret(ctx context.Context, dyn dynamic.Interface, ns, release string) (map[string]any, error) {
	name := compose.AppValuesSecretName(release)
	secret, err := dyn.Resource(compose.SecretGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read the values Secret %s/%s as you, to check the values it keeps: %w", ns, name, err)
	}
	raw, _, _ := unstructured.NestedString(secret.Object, "data", compose.ValuesSecretKey)
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("values Secret %s/%s: key %s is not base64", ns, name, compose.ValuesSecretKey)
	}
	values := map[string]any{}
	if err := yaml.Unmarshal(decoded, &values); err != nil {
		return nil, fmt.Errorf("values Secret %s/%s: key %s is not a YAML map", ns, name, compose.ValuesSecretKey)
	}
	return values, nil
}

// appInfo is the answer's account of the composed deployment.
func appInfo(spec compose.AppDeploymentSpec, objs []*unstructured.Unstructured) *AppDeploymentInfo {
	info := &AppDeploymentInfo{
		Release:         spec.Name,
		Namespace:       spec.Cluster.Namespace,
		Chart:           spec.Chart.String(),
		Version:         spec.Version,
		UpgradePolicy:   string(spec.Policy),
		TargetNamespace: spec.TargetNamespace,
		ValuesSecret:    secretNone,
		PullSecret:      secretNone,
	}
	if info.UpgradePolicy == "" {
		info.UpgradePolicy = string(compose.UpgradeNone)
	}
	for _, o := range objs {
		if o.GetKind() == "OCIRepository" {
			info.Tag, _, _ = unstructured.NestedString(o.Object, "spec", "ref", "tag")
			info.Semver, _, _ = unstructured.NestedString(o.Object, "spec", "ref", "semver")
			info.SemverFilter, _, _ = unstructured.NestedString(o.Object, "spec", "ref", "semverFilter")
		}
	}
	switch {
	case len(spec.SecretValues) > 0:
		info.ValuesSecret = secretWritten
	case spec.KeepValuesSecret:
		info.ValuesSecret = secretKept
	}
	switch {
	case spec.Pull != nil:
		info.PullSecret = secretWritten
	case spec.KeepPullSecret:
		info.PullSecret = secretKept
	}
	return info
}

// resolveAppVersion is the version Flux installs: the pinned tag when it
// exists, else the newest tag the range admits after the filter.
func (s *Service) resolveAppVersion(ctx context.Context, ref registry.Ref, info *AppDeploymentInfo) (string, error) {
	tags, err := s.charts.Tags(ctx, ref)
	if err != nil {
		return "", err
	}
	if info.Tag != "" {
		for _, t := range tags {
			if t == info.Tag {
				return t, nil
			}
		}
		return "", &ErrRefused{Reason: fmt.Sprintf("%s has no version %s: list_chart_versions names the versions it has", ref, info.Tag)}
	}
	v, err := registry.Resolve(tags, info.Semver, info.SemverFilter)
	if err != nil {
		return "", &ErrRefused{Reason: fmt.Sprintf("%s: %v", ref, err)}
	}
	return v, nil
}

// dryRunApp asks the installation, as the caller, whether it accepts the
// change: a server-side dry run of each apply and, with Prune, each delete.
func dryRunApp(ctx context.Context, k Clients, change manifest.Change) error {
	err := dryrun.NewChecker(k.Dynamic, k.Discovery, compose.ManagedBy).Check(ctx, change)
	if errors.Is(err, dryrun.ErrRefused) {
		return &ErrRefused{Reason: err.Error()}
	}
	return err
}

// appOwnership is the rule an object of an app deployment must meet where
// it exists: it is the deployment's own — labelled for it, or one of the
// adopted deployment's objects. An object of the name that belongs to
// something else, a Secret above all, is never overwritten, neither live
// nor by a file Flux applies after the merge.
func appOwnership(release string, edit *appEdit) func(obj, existing *unstructured.Unstructured) error {
	adopted := map[string]bool{}
	if edit != nil && edit.adopt {
		adopted["HelmRelease/"+release] = true
		adopted["OCIRepository/"+release] = true
		if edit.valuesSecret != "" {
			adopted["Secret/"+edit.valuesSecret] = true
		}
		if edit.pullSecret == compose.AppPullSecretName(release) {
			adopted["Secret/"+edit.pullSecret] = true
		}
	}
	return func(obj, existing *unstructured.Unstructured) error {
		if compose.BelongsTo(existing, release) || adopted[obj.GetKind()+"/"+obj.GetName()] {
			return nil
		}
		return &ErrRefused{Reason: fmt.Sprintf("%s %s/%s exists and is not app deployment %s's (%s): cluster-manager never overwrites it — choose another release name", obj.GetKind(), obj.GetNamespace(), obj.GetName(), release, ownerDescription(existing))}
	}
}

// appPlanner decides each object of an app deployment in mode apply: create
// when absent, update when appOwnership allows it, refused otherwise.
func appPlanner(release string, edit *appEdit) planner {
	owns := appOwnership(release, edit)
	return func(ctx context.Context, dyn dynamic.Interface, obj *unstructured.Unstructured) (applyPlan, error) {
		p, err := newApplyPlan(dyn, obj)
		if err != nil {
			return p, err
		}
		existing, err := p.res.Get(ctx, obj.GetName(), metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			p.act.Action = actionCreate
			return p, nil
		case err != nil:
			return p, fmt.Errorf("get %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
		}
		if err := owns(obj, existing); err != nil {
			return p, err
		}
		return p, p.against(ctx, dyn, existing)
	}
}
