package compose

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/Masterminds/semver/v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/cluster-manager/internal/registry"
)

// An app deployment is a catalog chart deployed to a workload cluster: an
// OCIRepository and a HelmRelease in the cluster's org namespace on the
// installation, delivered into the cluster through its kubeconfig Secret,
// with at most one values Secret and, for a chart in a private registry, the
// deployment's own pull Secret.
const (
	// LabelDeployment marks every object of one app deployment with the
	// deployment's release name: what tells the deployment's Secrets from
	// another one's of the same name.
	LabelDeployment = "app.giantswarm.io/deployment"

	// AppValuesSecretSuffix and AppPullSecretSuffix name the deployment's
	// values Secret and pull Secret after its release.
	AppValuesSecretSuffix = "-values"
	AppPullSecretSuffix   = "-pull"

	// MaxReleaseName is Helm's limit on a release name.
	MaxReleaseName = 53

	// dockerConfigKey is the key of a docker-registry Secret.
	dockerConfigKey = ".dockerconfigjson"
)

// UpgradePolicy is how far an app deployment follows new chart versions
// without a change: not at all (the exact tag), to the next patch, minor or
// major version, or along a range the caller writes.
type UpgradePolicy string

const (
	UpgradeNone   UpgradePolicy = "none"
	UpgradePatch  UpgradePolicy = "patch"
	UpgradeMinor  UpgradePolicy = "minor"
	UpgradeMajor  UpgradePolicy = "major"
	UpgradeCustom UpgradePolicy = "custom"
)

// UpgradePolicies are the policies in the order a person reads them.
var UpgradePolicies = []UpgradePolicy{UpgradeNone, UpgradePatch, UpgradeMinor, UpgradeMajor, UpgradeCustom}

// AppDeploymentSpec is what an app deployment is composed from.
type AppDeploymentSpec struct {
	// Cluster is the workload cluster: its name and org namespace, and in
	// apply mode its UID, for the ownerReference that removes the
	// deployment with the cluster.
	Cluster Cluster
	// Name is the release name, also the name of the HelmRelease and the
	// OCIRepository.
	Name string
	// Chart is the chart's location, `oci://<registry>/<repository>`.
	Chart registry.Ref
	// Version is the chart version deployed first: the tag pinned with
	// UpgradeNone, the floor of the range otherwise.
	Version string
	// Policy is the upgrade policy; empty is UpgradeNone.
	Policy UpgradePolicy
	// Range is the semver range of UpgradeCustom, written as Flux reads it.
	Range string
	// SemverFilter is an optional regular expression on the tags a range
	// picks from (the OCIRepository's `spec.ref.semverFilter`).
	SemverFilter string
	// IncludePrereleases lets a range pick pre-release versions: the floor
	// gets a pre-release part (`-0`), which a semver range needs to admit
	// them.
	IncludePrereleases bool
	// TargetNamespace is the namespace in the workload cluster the chart
	// installs into, created when missing.
	TargetNamespace string
	// Values are the inline values; empty renders none.
	Values map[string]any
	// SecretValues are the values kept in the deployment's values Secret,
	// read through valuesFrom; empty renders no Secret.
	SecretValues map[string]any
	// Pull is the registry credential Flux pulls the chart with, kept in the
	// deployment's pull Secret; nil for a public chart.
	Pull *RegistryCredential
	// KeepValuesSecret and KeepPullSecret reference the deployment's
	// existing values or pull Secret without rendering it: an edit that
	// leaves the secret values or the registry credential as they are.
	KeepValuesSecret bool
	KeepPullSecret   bool
}

// AppValuesSecretName names the values Secret of a deployment.
func AppValuesSecretName(release string) string { return release + AppValuesSecretSuffix }

// AppPullSecretName names the pull Secret of a deployment.
func AppPullSecretName(release string) string { return release + AppPullSecretSuffix }

// ChartName is the chart's name: the last segment of its repository.
func ChartName(ref registry.Ref) string { return path.Base(ref.Path) }

// DefaultAppReleaseName is the release name a deployment gets unless the
// person names it: the cluster's and the chart's, joined.
func DefaultAppReleaseName(cluster string, chart registry.Ref) string {
	return cluster + "-" + ChartName(chart)
}

// reservedRelease names the cluster-manager release of the cluster that
// carries name, empty when none does. A pool release (`<cluster>-<pool>`) is
// not known here: the tools refuse a name that is taken on the installation.
func reservedRelease(cluster, name string) string {
	switch name {
	case OperatorReleaseName(cluster):
		return "GPU operator"
	case SliceReleaseName(cluster):
		return "Agent Platform slice"
	}
	return ""
}

// Validate checks the spec before anything is composed; each problem is
// named, so a caller can fix them in one go.
func (s AppDeploymentSpec) Validate() error {
	var errs []error
	if s.Cluster.Name == "" || s.Cluster.Namespace == "" {
		errs = append(errs, errors.New("the workload cluster and its namespace are required"))
	}
	if msgs := validation.IsDNS1123Label(s.Name); len(msgs) > 0 {
		errs = append(errs, fmt.Errorf("release name %q: %s", s.Name, strings.Join(msgs, "; ")))
	} else if len(s.Name) > MaxReleaseName {
		errs = append(errs, fmt.Errorf("release name %q: at most %d characters (Helm's limit)", s.Name, MaxReleaseName))
	}
	if reserved := reservedRelease(s.Cluster.Name, s.Name); reserved != "" {
		errs = append(errs, fmt.Errorf("release name %q is cluster-manager's %s release of the cluster: choose another name", s.Name, reserved))
	}
	if msgs := validation.IsDNS1123Label(s.TargetNamespace); len(msgs) > 0 {
		errs = append(errs, fmt.Errorf("target namespace %q: %s", s.TargetNamespace, strings.Join(msgs, "; ")))
	}
	if s.Chart.Host == "" || s.Chart.Path == "" {
		errs = append(errs, errors.New("the chart is required, as oci://<registry>/<repository>"))
	}
	if _, err := s.sourceRef(); err != nil {
		errs = append(errs, err)
	}
	if s.KeepValuesSecret && len(s.SecretValues) > 0 {
		errs = append(errs, errors.New("secret values are either kept or given, not both"))
	}
	if s.KeepPullSecret && s.Pull != nil {
		errs = append(errs, errors.New("the registry credential is either kept or given, not both"))
	}
	if s.Pull != nil && (s.Pull.Username == "" || s.Pull.Password == "") {
		errs = append(errs, errors.New("a registry credential needs both a username and a password"))
	}
	return errors.Join(errs...)
}

// policy is the spec's upgrade policy, UpgradeNone when unset.
func (s AppDeploymentSpec) policy() UpgradePolicy {
	if s.Policy == "" {
		return UpgradeNone
	}
	return s.Policy
}

// sourceRef is the OCIRepository's `spec.ref`, rendered as the legacy App
// Deployment template rendered it: an exact tag, or a range from the version
// (`~` for patches, `^` for minors — or `<1.0.0` from a 0.x version, where
// `^` admits patches only —, `>=` for majors), with a `-0` floor when
// pre-releases are included, and the custom range verbatim. A pre-release
// floor admits pre-releases across the whole range, so an explicit upper
// bound is the next version's lowest pre-release (`<1.0.0-0`); `~` and `^`
// already stop there.
func (s AppDeploymentSpec) sourceRef() (map[string]any, error) {
	if s.Version == "" && s.policy() != UpgradeCustom {
		return nil, errors.New("the chart version is required")
	}
	ref := map[string]any{}
	if s.SemverFilter != "" {
		if s.policy() == UpgradeNone {
			return nil, errors.New("a semver filter applies to a range: choose an upgrade policy other than none")
		}
		if _, err := regexp.Compile(s.SemverFilter); err != nil {
			return nil, fmt.Errorf("semver filter %q: %w", s.SemverFilter, err)
		}
		ref["semverFilter"] = s.SemverFilter
	}
	if s.policy() == UpgradeNone {
		if s.Range != "" {
			return nil, errors.New("a version range is taken with the upgrade policy custom; with none the version is pinned")
		}
		if s.IncludePrereleases {
			return nil, errors.New("including pre-releases applies to a range: choose an upgrade policy other than none, or pin a pre-release version")
		}
		ref["tag"] = s.Version
		return ref, nil
	}
	var rng string
	switch s.policy() {
	case UpgradeCustom:
		rng = strings.TrimSpace(s.Range)
		if rng == "" {
			return nil, errors.New("the custom upgrade policy needs a version range")
		}
		if s.IncludePrereleases {
			return nil, errors.New("a custom range is taken as written: give it a pre-release floor (>=1.2.0-0) to admit pre-releases")
		}
	case UpgradePatch, UpgradeMinor, UpgradeMajor:
		if s.Range != "" {
			return nil, fmt.Errorf("a version range is only taken with the custom upgrade policy, not %s", s.policy())
		}
		v, err := semver.NewVersion(s.Version)
		if err != nil {
			return nil, fmt.Errorf("chart version %q is not a semantic version, so it cannot start a range: pin it with the upgrade policy none", s.Version)
		}
		floor := s.Version
		if s.IncludePrereleases && v.Prerelease() == "" {
			floor += "-0"
		}
		switch s.policy() {
		case UpgradePatch:
			rng = "~" + floor
		case UpgradeMinor:
			if v.Major() == 0 {
				// With a pre-release floor the library admits pre-releases
				// for the whole range, so the bound is 1.0.0's lowest
				// pre-release, or 1.0.0-rc.1 would satisfy it.
				upper := "1.0.0"
				if strings.Contains(floor, "-") {
					upper += "-0"
				}
				rng = ">=" + floor + " <" + upper
			} else {
				rng = "^" + floor
			}
		default:
			rng = ">=" + floor
		}
	default:
		return nil, fmt.Errorf("upgrade policy %q: want one of %s", s.Policy, joinPolicies())
	}
	if _, err := semver.NewConstraint(rng); err != nil {
		return nil, fmt.Errorf("version range %q: %w", rng, err)
	}
	ref["semver"] = rng
	return ref, nil
}

func joinPolicies() string {
	out := make([]string, len(UpgradePolicies))
	for i, p := range UpgradePolicies {
		out[i] = string(p)
	}
	return strings.Join(out, ", ")
}

// AppDeployment composes an app deployment: its OCIRepository, its
// HelmRelease, and its values and pull Secrets when it has them. Every object
// carries the deployment's label, the fleet's cluster label and
// cluster-manager's managed-by label. The HelmRelease installs into the
// target namespace of the workload cluster (created when missing) through
// the cluster's kubeconfig Secret, which satisfies the `flux-multi-tenancy`
// policy without a service account.
func AppDeployment(s AppDeploymentSpec) ([]*unstructured.Unstructured, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	ref, err := s.sourceRef()
	if err != nil {
		return nil, err
	}
	meta := objectMeta(s.Cluster, AppLabels(s.Cluster.Name, s.Name, ChartName(s.Chart)))
	var objs []*unstructured.Unstructured

	sourceSpec := map[string]any{"interval": ReleaseInterval, "url": s.Chart.String(), "ref": ref}
	if s.Pull != nil {
		pull, err := pullSecret(s.Chart.Host, *s.Pull, meta(AppPullSecretName(s.Name)))
		if err != nil {
			return nil, err
		}
		objs = append(objs, pull)
	}
	if s.Pull != nil || s.KeepPullSecret {
		sourceSpec["secretRef"] = map[string]any{"name": AppPullSecretName(s.Name)}
	}
	objs = append(objs, object(OCIRepositoryGVR, "OCIRepository", meta(s.Name), map[string]any{"spec": sourceSpec}))

	// CRDs are created and replaced on install and upgrade: a release that
	// follows a range takes new chart versions on its own, and helm-controller
	// skips a chart's CRDs on upgrade unless told otherwise.
	spec := helmReleaseSpec(s.Name, true, s.Values)
	if len(s.Values) == 0 {
		delete(spec, "values")
	}
	spec["install"].(map[string]any)["createNamespace"] = true
	spec["targetNamespace"], spec["storageNamespace"] = s.TargetNamespace, s.TargetNamespace
	deliverThroughKubeconfig(spec, s.Cluster.Name)
	if len(s.SecretValues) > 0 {
		raw, err := yaml.Marshal(s.SecretValues)
		if err != nil {
			return nil, errors.New("encode the secret values: they are not representable as YAML")
		}
		objs = append(objs, object(SecretGVR, "Secret", meta(AppValuesSecretName(s.Name)), map[string]any{
			"type":       "Opaque",
			"stringData": map[string]any{ValuesSecretKey: string(raw)},
		}))
	}
	if len(s.SecretValues) > 0 || s.KeepValuesSecret {
		spec["valuesFrom"] = []any{map[string]any{"kind": "Secret", "name": AppValuesSecretName(s.Name), "valuesKey": ValuesSecretKey}}
	}
	objs = append(objs, object(HelmReleaseGVR, "HelmRelease", meta(s.Name), map[string]any{"spec": spec}))
	return objs, nil
}

// AppLabels are the labels of every object of one app deployment.
func AppLabels(cluster, release, chart string) map[string]any {
	return map[string]any{
		LabelChartName:  chart,
		LabelManagedBy:  ManagedBy,
		LabelCluster:    cluster,
		LabelDeployment: release,
	}
}

// BelongsTo says whether obj is one of the given app deployment's objects:
// cluster-manager's, labelled with the deployment's release name.
func BelongsTo(obj *unstructured.Unstructured, release string) bool {
	l := obj.GetLabels()
	return l[LabelManagedBy] == ManagedBy && l[LabelDeployment] == release
}

// pullSecret is a docker-registry Secret with the one registry's credential,
// the form source-controller reads through `spec.secretRef`.
func pullSecret(host string, cred RegistryCredential, meta map[string]any) (*unstructured.Unstructured, error) {
	auth := base64.StdEncoding.EncodeToString([]byte(cred.Username + ":" + cred.Password))
	raw, err := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]any{
		"username": cred.Username,
		"password": cred.Password,
		"auth":     auth,
	}}})
	if err != nil {
		return nil, fmt.Errorf("encode registry credential: %w", err)
	}
	return object(SecretGVR, "Secret", meta, map[string]any{
		"type":       "kubernetes.io/dockerconfigjson",
		"stringData": map[string]any{dockerConfigKey: string(raw)},
	}), nil
}

// VersionSettings are an app deployment's version settings as deploy_app
// takes them.
type VersionSettings struct {
	Version            string        `json:"version,omitempty"`
	Policy             UpgradePolicy `json:"upgradePolicy"`
	Range              string        `json:"range,omitempty"`
	SemverFilter       string        `json:"semverFilter,omitempty"`
	IncludePrereleases bool          `json:"includePrereleases,omitempty"`
}

// ReadVersionSettings reads the version settings back from an
// OCIRepository's spec.ref, in Flux's precedence (a digest, then a range,
// then a tag): a tag alone is the policy none; a range deploy_app
// renders from a policy is that policy, its floor and whether the floor
// admits pre-releases; any other range is the policy custom, as written. ok
// is false for a ref with a digest, or with neither a tag nor a range.
func ReadVersionSettings(ref map[string]any) (VersionSettings, bool) {
	tag, _ := ref["tag"].(string)
	rng, _ := ref["semver"].(string)
	filter, _ := ref["semverFilter"].(string)
	// Flux's precedence: a digest over a range over a tag.
	switch {
	case ref["digest"] != nil && ref["digest"] != "":
		return VersionSettings{}, false
	case rng == "" && tag != "":
		return VersionSettings{Version: tag, Policy: UpgradeNone}, true
	case rng == "":
		return VersionSettings{}, false
	}
	custom := VersionSettings{Policy: UpgradeCustom, Range: rng, SemverFilter: filter}
	var policy UpgradePolicy
	var floor string
	switch {
	case strings.HasPrefix(rng, "~"):
		policy, floor = UpgradePatch, rng[1:]
	case strings.HasPrefix(rng, "^"):
		policy, floor = UpgradeMinor, rng[1:]
	case strings.HasPrefix(rng, ">=") && strings.HasSuffix(rng, " <1.0.0"):
		policy, floor = UpgradeMinor, strings.TrimSuffix(rng[2:], " <1.0.0")
	case strings.HasPrefix(rng, ">=") && strings.HasSuffix(rng, " <1.0.0-0"):
		policy, floor = UpgradeMinor, strings.TrimSuffix(rng[2:], " <1.0.0-0")
	case strings.HasPrefix(rng, ">="):
		policy, floor = UpgradeMajor, rng[2:]
	default:
		return custom, true
	}
	settings := VersionSettings{Version: floor, Policy: policy, SemverFilter: filter}
	if v, err := semver.StrictNewVersion(floor); err == nil && v.Prerelease() == "0" {
		settings.Version, settings.IncludePrereleases = strings.TrimSuffix(floor, "-0"), true
	}
	// Only a range deploy_app renders back the same way is read as its
	// policy; any other is kept as written.
	again, err := AppDeploymentSpec{Version: settings.Version, Policy: settings.Policy, IncludePrereleases: settings.IncludePrereleases}.sourceRef()
	if err != nil || again["semver"] != rng {
		return custom, true
	}
	return settings, true
}
