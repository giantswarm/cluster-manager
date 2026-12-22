package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	gitforge "github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

var fleet = gitforge.Repository{Owner: "acme", Name: "workload-clusters-fleet"}

const (
	wc1Dir    = "management-clusters/gazelle/organizations/acme/workload-clusters/wc1"
	commitDir = wc1Dir + "/cluster-manager"
)

// commitLab is the lab with wc1 owned by the fleet's Kustomization and the
// fleet repository as a test remote carrying base.
func commitLab(t *testing.T, base map[string][]byte) (*lab, *forgetest.Remote) {
	t.Helper()
	l := newLab(t, "installation.yaml")
	l.add(t, l.installation, "commit.yaml")
	labelFlux(t, l, HelmReleaseGVR, "org-acme", "wc1", "acme-clusters-wc1")
	fake := forgetest.NewRemote()
	fake.AddBranch(fleet, "main", base)
	return l, fake
}

// sopsAge is a .sops.yaml encrypting the fleet's *.enc.yaml files for a
// fresh age recipient.
func sopsAge(t *testing.T) []byte {
	t.Helper()
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // Existing repositories use X25519 recipients.
	require.NoError(t, err)
	return []byte("creation_rules:\n- path_regex: .*\\.enc\\.yaml\n  encrypted_regex: ^(data|stringData)$\n  age: " + id.Recipient().String() + "\n")
}

// personKey carries the person's grant in a test's context, where the
// production grant fetch asks muster's broker.
type personKey struct{}

// withFake offers commit mode against fake, with the grant asPerson put on
// the call's context (none: the person has not granted the App).
func withFake(fake *forgetest.Remote) Option {
	return func(s *Service) {
		WithGitHub(func(string) (GitHubRemote, error) { return fake, nil })(s)
		WithGitHubUser(func(ctx context.Context) (*GitHubUserAccessToken, error) {
			gh, _ := ctx.Value(personKey{}).(*GitHubUserAccessToken)
			return gh, nil
		})(s)
	}
}

func asPerson(ctx context.Context) context.Context {
	return context.WithValue(ctx, personKey{}, &GitHubUserAccessToken{Login: "jane", Token: "the-persons-token"})
}

func commitMode(in CreateNodePoolInput) CreateNodePoolInput {
	in.Mode = ModeCommit
	return in
}

// TestCreateNodePoolCommit: the pool's, the operator's and the slice's
// releases land as files of wc1's cluster-manager directory in one pull
// request as the person, the directory's kustomization.yaml lists them, the
// parent directory (no kustomization.yaml of its own: Flux generates one)
// is left alone, and the backend registration is written live.
func TestCreateNodePoolCommit(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{wc1Dir + "/cluster/kustomization.yaml": []byte("resources: []\n"), ".sops.yaml": sopsAge(t)})
	svc := l.service(Config{Installation: "gazelle"}, withFake(fake))
	in := commitMode(l4("wc1", "gpu-l4", false))
	in.Pool.Name = "gpu-l4"
	out, err := svc.CreateNodePool(asPerson(context.Background()), in)
	require.NoError(t, err)
	require.NotNil(t, out.Commit)
	assert.Equal(t, "acme/workload-clusters-fleet", out.Commit.Repository)
	assert.Equal(t, commitDir, out.Commit.Directory)
	assert.Equal(t, "default/acme-clusters-wc1", out.Commit.Kustomization)
	assert.Equal(t, "jane", out.Commit.Author)
	assert.NotEmpty(t, out.Commit.PullRequest)

	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	assert.Equal(t, "feat(wc1): add GPU node pool gpu-l4", prs[0].Title)
	assert.Contains(t, prs[0].Body, "Opened by @jane through cluster-manager (`create_node_pool`, mode commit)")
	assert.Equal(t, "cluster-manager/add-wc1-gpu-l4", prs[0].Head)

	files := fake.Files(fleet, prs[0].Head)
	for _, name := range []string{"wc1-gpu-l4.yaml", "wc1-gpu-operator.yaml", "wc1-agent-platform.yaml", "kustomization.yaml"} {
		assert.Contains(t, files, commitDir+"/"+name)
	}
	assert.NotContains(t, files, wc1Dir+"/kustomization.yaml", "Flux generates the parent's kustomization: nothing to add")
	pool := string(files[commitDir+"/wc1-gpu-l4.yaml"])
	assert.Contains(t, pool, "kind: OCIRepository")
	assert.Contains(t, pool, "kind: HelmRelease")
	assert.NotContains(t, pool, "ownerReferences", "no live UID in git")
	resources, err := layout.Resources(files[commitDir+"/kustomization.yaml"])
	require.NoError(t, err)
	assert.Equal(t, []string{"wc1-agent-platform.yaml", "wc1-gpu-l4-values-secret.enc.yaml", "wc1-gpu-l4.yaml", "wc1-gpu-operator.yaml"}, resources)
	secret := string(files[commitDir+"/wc1-gpu-l4-values-secret.enc.yaml"])
	assert.Contains(t, secret, "ENC[AES256_GCM", "the registry credentials are encrypted for the repository's age recipients")
	assert.NotContains(t, secret, "s3cret", "no credential in plaintext")

	var backend bool
	for _, o := range out.Objects {
		if o.Kind == "ConfigMap" && o.Name == wc1Backend {
			backend = o.Action == actionCreate
		}
		assert.NotEqual(t, "HelmRelease", o.Kind, "no release is applied live")
	}
	assert.True(t, backend, "the backend registration is written live")
	_, err = l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").Get(context.Background(), "wc1-gpu-l4", metav1.GetOptions{})
	assert.Error(t, err, "the pool release lands through the merge, not live")
}

// TestCreateNodePoolCommitDryRunAndRerun: the dry run shows the files with
// their content (a secret file without) and opens nothing; a re-run against
// a base that carries the files already opens nothing either.
func TestCreateNodePoolCommitDryRunAndRerun(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{".sops.yaml": sopsAge(t)})
	svc := l.service(Config{Installation: "gazelle"}, withFake(fake))
	ctx := asPerson(context.Background())
	dry, err := svc.CreateNodePool(ctx, commitMode(l4("wc1", "gpu-l4", true)))
	require.NoError(t, err)
	assert.Empty(t, fake.PullRequests(), "a dry run opens nothing")
	assert.Empty(t, dry.Commit.PullRequest)
	assert.Contains(t, dry.NextStep, "re-run without dryRun to open the pull request as jane")
	for _, f := range dry.Commit.Files {
		assert.Equal(t, fileAdd, f.Action, f.Path)
		if strings.HasSuffix(f.Path, ".enc.yaml") {
			assert.Empty(t, f.Content, "a secret file's content is never shown")
		} else {
			assert.NotEmpty(t, f.Content, f.Path)
		}
	}

	out, err := svc.CreateNodePool(ctx, commitMode(l4("wc1", "gpu-l4", false)))
	require.NoError(t, err)
	merged := fake.Files(fleet, out.Commit.Branch)
	l2, fake2 := commitLab(t, merged)
	again, err := l2.service(Config{Installation: "gazelle"}, withFake(fake2)).CreateNodePool(ctx, commitMode(l4("wc1", "gpu-l4", false)))
	require.NoError(t, err)
	assert.Empty(t, fake2.PullRequests(), "nothing changed: no pull request")
	assert.Contains(t, again.NextStep, "already carries the pool")
	for _, f := range again.Commit.Files {
		assert.Equal(t, fileUnchanged, f.Action, f.Path)
	}
}

// TestCreateNodePoolCommitAddsTheParentEntry: a parent directory with its
// own kustomization.yaml gets the cluster-manager entry, its comments and
// other keys kept.
func TestCreateNodePoolCommitAddsTheParentEntry(t *testing.T) {
	parent := "# wc1's objects\napiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - cluster # the cluster itself\n  - apps\n"
	l, fake := commitLab(t, map[string][]byte{".sops.yaml": sopsAge(t), wc1Dir + "/kustomization.yaml": []byte(parent)})
	out, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).CreateNodePool(asPerson(context.Background()), commitMode(l4("wc1", "gpu-l4", false)))
	require.NoError(t, err)
	got := string(fake.Files(fleet, out.Commit.Branch)[wc1Dir+"/kustomization.yaml"])
	assert.Contains(t, got, "# wc1's objects")
	assert.Contains(t, got, "- cluster # the cluster itself")
	assert.Contains(t, got, "- cluster-manager")
}

// TestCreateNodePoolCommitRefusals: commit mode needs the GitHub grant
// fetch, the person's GitHub authorization, a cluster Flux owns, and
// age recipients for the credentials — each refused before anything lands.
func TestCreateNodePoolCommitRefusals(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{})
	ctx := asPerson(context.Background())

	_, err := l.service(Config{Installation: "gazelle"}).CreateNodePool(ctx, commitMode(l4("wc1", "gpu-l4", false)))
	assertRefused(t, err, "mode commit (a pull request opened as you) is not offered by this server: it cannot reach your GitHub authorization (chart value github.enabled) — use mode apply")

	svc := l.service(Config{Installation: "gazelle"}, withFake(fake))
	_, err = svc.CreateNodePool(context.Background(), commitMode(l4("wc1", "gpu-l4", false)))
	assertRefused(t, err, "commit mode opens the pull request with your GitHub authorization, and this call carries none: connect cluster-manager in muster (core_auth_login server=cluster-manager), then call again")

	_, err = svc.CreateNodePool(ctx, commitMode(l4("wc1", "gpu-l4", false)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "wc1-gpu-l4-values-secret.enc.yaml holds the pool's registry credentials, and acme/workload-clusters-fleet has no .sops.yaml")

	_, err = svc.CreateNodePool(ctx, commitMode(l4("wc2", "gpu-l4b", false)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no Flux Kustomization owns cluster org-acme/wc2")
	assert.Contains(t, err.Error(), "use mode apply")

	pgp, fakePGP := commitLab(t, map[string][]byte{".sops.yaml": []byte("creation_rules:\n- path_regex: .*\\.enc\\.yaml\n  pgp: 262E46EC171FF16AC517D37BD17F605E180DDAF8\n")})
	_, err = pgp.service(Config{Installation: "gazelle"}, withFake(fakePGP)).CreateNodePool(ctx, commitMode(l4("wc1", "gpu-l4", false)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "its .sops.yaml cannot be used")
	assert.Empty(t, fake.PullRequests())
	assert.Empty(t, fakePGP.PullRequests())

	_, err = svc.EnableModelServing(ctx, ModelServingInput{Cluster: "wc1", Mode: ModeCommit})
	assertRefused(t, err, "mode commit covers create_cluster, delete_cluster, create_node_pool, delete_node_pool, deploy_app and delete_app_deployment; this tool lands its objects in mode apply only")
}

// TestCommitAsksForTheGrant: with the grant fetched per call, a commit
// without it answers the grant the person must give and opens nothing; with
// it the pull request is opened as the person.
func TestCommitAsksForTheGrant(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{".sops.yaml": sopsAge(t)})
	granted := false
	user := WithGitHubUser(func(context.Context) (*GitHubUserAccessToken, error) {
		if !granted {
			return nil, &ErrGrantRequired{App: "github", Reason: "grant it"}
		}
		return &GitHubUserAccessToken{Login: "jane", Token: "the-persons-grant"}, nil
	})
	svc := l.service(Config{Installation: "gazelle"}, withFake(fake), user)
	in := commitMode(l4("wc1", "gpu-l4", false))
	in.Pool.Name = "gpu-l4"

	_, err := svc.CreateNodePool(context.Background(), in)
	grant, ok := errors.AsType[*ErrGrantRequired](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "github", grant.App)
	assert.Empty(t, fake.PullRequests())

	granted = true
	out, err := svc.CreateNodePool(context.Background(), in)
	require.NoError(t, err)
	assert.Equal(t, "jane", out.Commit.Author)
	assert.Len(t, fake.PullRequests(), 1)
}

// TestCommitFetchesTheGrantFirst: every commit-mode tool fetches the
// person's grant before it writes anything, so a call without the grant
// answers grant_required and writes nothing. The removals fetch it before
// they read anything; the creates first read only the cluster or the
// Organization and its commit target (the HelmRelease or App, the
// Kustomization and its GitRepository), which they may refuse without the
// grant.
func TestCommitFetchesTheGrantFirst(t *testing.T) {
	commitTargetReads := []string{"get clusters", "list clusters", "get helmreleases", "get apps", "get organizations", "get kustomizations", "get gitrepositories"}
	fleetLab := func(t *testing.T) (*lab, *forgetest.Remote) {
		return commitLab(t, map[string][]byte{".sops.yaml": sopsAge(t)})
	}
	clusterLab := func(t *testing.T) (*lab, *forgetest.Remote) {
		l, _, fake := clusterCommitLab(t, acmeBase())
		return l, fake
	}
	for name, tc := range map[string]struct {
		lab  func(*testing.T) (*lab, *forgetest.Remote)
		call func(*Service, context.Context) error
		// reads: the call finds its commit target before the grant.
		reads bool
	}{
		"create_cluster": {clusterLab, func(s *Service, ctx context.Context) error { _, err := s.CreateCluster(ctx, dev01Commit()); return err }, true},
		"delete_cluster": {fleetLab, func(s *Service, ctx context.Context) error {
			_, err := s.DeleteCluster(ctx, dev01DeleteCommit())
			return err
		}, false},
		"create_node_pool": {fleetLab, func(s *Service, ctx context.Context) error {
			_, err := s.CreateNodePool(ctx, commitMode(l4("wc1", "gpu-l4", false)))
			return err
		}, true},
		"delete_node_pool": {fleetLab, func(s *Service, ctx context.Context) error {
			_, err := s.DeleteNodePool(ctx, DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-a10g", Mode: ModeCommit})
			return err
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l, fake := tc.lab(t)
			fetches := 0
			user := WithGitHubUser(func(context.Context) (*GitHubUserAccessToken, error) {
				fetches++
				return nil, &ErrGrantRequired{App: "github", Reason: "grant it"}
			})
			svc := l.service(Config{Installation: "gazelle"}, withFake(fake), user)
			actions := watchActions(t, l)

			_, isGrant := errors.AsType[*ErrGrantRequired](tc.call(svc, t.Context()))
			require.True(t, isGrant)
			require.Equal(t, 1, fetches)
			if tc.reads {
				require.Subset(t, commitTargetReads, actions())
			} else {
				require.Empty(t, actions())
			}
			require.Empty(t, fake.PullRequests())
		})
	}
}

// watchActions clears the actions on the lab's installation and workload
// clusters, and returns what was done on them since: "<verb> <resource>".
func watchActions(t *testing.T, l *lab) func() []string {
	t.Helper()
	fakes := []dynamic.Interface{l.installation}
	for _, target := range l.targets {
		fakes = append(fakes, target)
	}
	for _, dyn := range fakes {
		fake, ok := dyn.(*dynamicfake.FakeDynamicClient)
		require.True(t, ok)
		fake.ClearActions()
	}
	return func() []string {
		var out []string
		for _, dyn := range fakes {
			for _, a := range dyn.(*dynamicfake.FakeDynamicClient).Actions() {
				out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
			}
		}
		return out
	}
}

// writes are the actions that are no read.
func writes(actions []string) []string {
	var out []string
	for _, a := range actions {
		verb, _, _ := strings.Cut(a, " ")
		if verb != "get" && verb != "list" && verb != "watch" {
			out = append(out, a)
		}
	}
	return out
}

// setPostBuild sets the spec.postBuild of the Kustomization default/name.
func setPostBuild(t *testing.T, l *lab, name string, postBuild map[string]any) {
	t.Helper()
	res := l.installation.Resource(KustomizationGVR).Namespace("default")
	ks, err := res.Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(ks.Object, postBuild, "spec", "postBuild"))
	_, err = res.Update(t.Context(), ks, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// untouchedGitHub offers commit mode with a GitHub that fails the test when
// it is reached: for the person's grant (GET /user) or for a repository.
func untouchedGitHub(t *testing.T) Option {
	reached := errors.New("GitHub was reached")
	return func(s *Service) {
		WithGitHub(func(string) (GitHubRemote, error) {
			t.Error(reached)
			return nil, reached
		})(s)
		WithGitHubUser(func(context.Context) (*GitHubUserAccessToken, error) {
			t.Error(reached)
			return nil, reached
		})(s)
	}
}

// TestCommitRefusesAWriteUnderAKustomizationThatSubstitutesFromConfigMapsOrSecrets:
// Flux fills each ${...} in the files of a Kustomization that sets
// spec.postBuild.substituteFrom with values from ConfigMaps or Secrets that
// the person may not be able to read. So create_node_pool and create_cluster
// in mode commit refuse to write there, on the dry run with the commit's
// answer, before GitHub is reached (the person's grant too) and before
// anything is written. A value that is no list fails the write there too, as
// the Kustomization does not decode (giantswarm/connector-manager#22, item 3).
func TestCommitRefusesAWriteUnderAKustomizationThatSubstitutesFromConfigMapsOrSecrets(t *testing.T) {
	for _, tc := range []struct {
		tool string
		// setup is the lab, the Kustomization (in default) of the commit
		// target, the service's options and the call.
		setup func(t *testing.T) (*lab, string, []Option, func(*Service, bool) error)
		want  string
	}{
		{"create_node_pool", func(t *testing.T) (*lab, string, []Option, func(*Service, bool) error) {
			l, _ := commitLab(t, nil)
			return l, "acme-clusters-wc1", nil, func(s *Service, dryRun bool) error {
				_, err := s.CreateNodePool(t.Context(), commitMode(l4("wc1", "gpu-l4", dryRun)))
				return err
			}
		}, "the files of node pool gpu-l4 of cluster org-acme/wc1 go to the directory of Flux Kustomization default/acme-clusters-wc1, which sets spec.postBuild.substituteFrom"},
		{"create_cluster", func(t *testing.T) (*lab, string, []Option, func(*Service, bool) error) {
			l, _, _ := clusterCommitLab(t, nil)
			return l, "gazelle-gitops", []Option{WithChartReader(releaseCharts(t))}, func(s *Service, dryRun bool) error {
				in := dev01Commit()
				in.DryRun = dryRun
				_, err := s.CreateCluster(t.Context(), in)
				return err
			}
		}, "the files of workload cluster dev01 of organization acme go to the directory of Flux Kustomization default/gazelle-gitops, which sets spec.postBuild.substituteFrom"},
	} {
		for shape, substituteFrom := range map[string]any{
			"a list":  []any{map[string]any{"kind": "Secret", "name": "cluster-values"}},
			"no list": map[string]any{"kind": "Secret", "name": "cluster-values"},
		} {
			t.Run(tc.tool+"/"+shape, func(t *testing.T) {
				l, ks, opts, call := tc.setup(t)
				setPostBuild(t, l, ks, map[string]any{"substitute": map[string]any{"cluster": "lab"}, "substituteFrom": substituteFrom})
				svc := l.service(Config{Installation: "gazelle"}, append(opts, untouchedGitHub(t))...)
				actions := watchActions(t, l)

				dry, real := call(svc, true), call(svc, false)
				if shape == "no list" {
					require.ErrorContains(t, real, "decode Kustomization default/"+ks)
					require.ErrorContains(t, dry, "decode Kustomization default/"+ks)
					assert.Empty(t, writes(actions()))
					return
				}
				assertRefused(t, real, tc.want)
				assertRefused(t, dry, tc.want)
				assert.Equal(t, real.Error(), dry.Error(), "the dry run answers as the commit")
				for _, want := range []string{
					"values from ConfigMaps or Secrets that you may not be able to read",
					"Remove spec.postBuild.substituteFrom from that Kustomization, or use mode apply",
					"nothing was written",
				} {
					assert.Contains(t, real.Error(), want)
				}
				assert.Empty(t, writes(actions()))
			})
		}
	}
}

// TestCommitUnderAKustomizationThatSubstitutesNothingFromConfigMapsOrSecretsOpensThePullRequest:
// inline spec.postBuild.substitute values are the Kustomization's own, and an
// empty or null substituteFrom reads nothing, so create_node_pool in mode
// commit opens its pull request there.
func TestCommitUnderAKustomizationThatSubstitutesNothingFromConfigMapsOrSecretsOpensThePullRequest(t *testing.T) {
	for name, postBuild := range map[string]map[string]any{
		"inline substitute":       {"substitute": map[string]any{"cluster": "wc1"}},
		"an empty substituteFrom": {"substitute": map[string]any{"cluster": "wc1"}, "substituteFrom": []any{}},
		"a null substituteFrom":   {"substituteFrom": nil},
	} {
		t.Run(name, func(t *testing.T) {
			l, fake := commitLab(t, map[string][]byte{".sops.yaml": sopsAge(t)})
			setPostBuild(t, l, "acme-clusters-wc1", postBuild)
			out, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).CreateNodePool(asPerson(t.Context()), commitMode(l4("wc1", "gpu-l4", false)))
			require.NoError(t, err)
			assert.NotEmpty(t, out.Commit.PullRequest)
		})
	}
}

// TestCommitRefusesNoRemovalAndNoReadUnderAKustomizationThatSubstitutesFromConfigMapsOrSecrets:
// a removal writes no text of the person into git, and a refusal would keep
// the objects there; a read writes nothing. So under a Kustomization that
// sets spec.postBuild.substituteFrom, delete_node_pool and delete_cluster in
// mode commit open their pull request, and list_clusters names the commit
// target as before.
func TestCommitRefusesNoRemovalAndNoReadUnderAKustomizationThatSubstitutesFromConfigMapsOrSecrets(t *testing.T) {
	substitutesFrom := map[string]any{"substituteFrom": []any{map[string]any{"kind": "Secret", "name": "cluster-values"}}}
	t.Run("list_clusters", func(t *testing.T) {
		l, _ := commitLab(t, nil)
		setPostBuild(t, l, "acme-clusters-wc1", substitutesFrom)
		list, err := l.service(Config{Installation: "gazelle"}).ListClusters(t.Context())
		require.NoError(t, err)
		i := slices.IndexFunc(list.Clusters, func(c Cluster) bool { return c.Name == "wc1" })
		require.NotEqual(t, -1, i)
		assert.Equal(t, &CommitTarget{Repository: "acme/workload-clusters-fleet", Branch: "main", Path: commitDir, Kustomization: "default/acme-clusters-wc1"}, list.Clusters[i].CommitTarget)
	})
	t.Run("delete_node_pool", func(t *testing.T) {
		l, fake := commitLab(t, map[string][]byte{
			commitDir + "/wc1-gpu-a10g.yaml":  []byte("kind: HelmRelease\n"),
			commitDir + "/kustomization.yaml": []byte("resources:\n  - wc1-gpu-a10g.yaml\n"),
		})
		l.target(t, wc1APIServer, "wc1-nodeclaims.yaml", servingAPIs...)
		setPostBuild(t, l, "acme-clusters-wc1", substitutesFrom)
		_, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).DeleteNodePool(asPerson(t.Context()), DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-a10g", Mode: ModeCommit})
		require.NoError(t, err)
		assert.Len(t, fake.PullRequests(), 1)
	})
	t.Run("delete_cluster", func(t *testing.T) {
		l, svc, fake := deleteCommitLab(t, dev01InGit())
		setPostBuild(t, l, "gazelle-gitops", substitutesFrom)
		_, err := svc.DeleteCluster(asPerson(t.Context()), dev01DeleteCommit())
		require.NoError(t, err)
		assert.Len(t, fake.PullRequests(), 1)
	})
}

// TestApplyNeverFetchesTheGrant: mode apply needs no GitHub grant.
func TestApplyNeverFetchesTheGrant(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{".sops.yaml": sopsAge(t)})
	user := WithGitHubUser(func(context.Context) (*GitHubUserAccessToken, error) {
		t.Fatal("mode apply fetched the GitHub grant")
		return nil, nil
	})
	svc := l.service(Config{Installation: "gazelle"}, withFake(fake), user)
	_, err := svc.CreateNodePool(t.Context(), l4("wc1", "gpu-l4", true))
	require.NoError(t, err)
}

// TestDeleteNodePoolCommit: the removal pull request deletes the pool's
// files and its kustomization entry; the answer names the live step a
// Kustomization that does not prune leaves. A pool that is not in the
// repository is refused.
func TestDeleteNodePoolCommit(t *testing.T) {
	base := map[string][]byte{
		commitDir + "/wc1-gpu-a10g.yaml":  []byte("kind: HelmRelease\n"),
		commitDir + "/wc1-other.yaml":     []byte("kind: HelmRelease\n"),
		commitDir + "/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - wc1-gpu-a10g.yaml\n  - wc1-other.yaml\n"),
	}
	l, fake := commitLab(t, base)
	l.target(t, wc1APIServer, "wc1-nodeclaims.yaml", servingAPIs...)
	svc := l.service(Config{Installation: "gazelle"}, withFake(fake))
	ctx := asPerson(context.Background())
	out, err := svc.DeleteNodePool(ctx, DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-a10g", Mode: ModeCommit})
	require.NoError(t, err)
	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	assert.Equal(t, "feat(wc1): remove GPU node pool gpu-a10g", prs[0].Title)
	files := fake.Files(fleet, prs[0].Head)
	assert.NotContains(t, files, commitDir+"/wc1-gpu-a10g.yaml")
	resources, err := layout.Resources(files[commitDir+"/kustomization.yaml"])
	require.NoError(t, err)
	assert.Equal(t, []string{"wc1-other.yaml"}, resources)
	require.Len(t, out.Commit.LiveSteps, 1)
	assert.Contains(t, out.Commit.LiveSteps[0], "does not prune Kustomization default/acme-clusters-wc1")
	assert.Contains(t, out.Commit.LiveSteps[0], "delete_node_pool {cluster: wc1, name: gpu-a10g, mode: apply}")
	_, err = l.installation.Resource(HelmReleaseGVR).Namespace("org-acme").Get(context.Background(), "wc1-gpu-a10g", metav1.GetOptions{})
	assert.NoError(t, err, "the release stays until the merge")

	l2, fake2 := commitLab(t, map[string][]byte{})
	l2.target(t, wc1APIServer, "wc1-nodeclaims.yaml", servingAPIs...)
	_, err = l2.service(Config{Installation: "gazelle"}, withFake(fake2)).DeleteNodePool(ctx, DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-a10g", Mode: ModeCommit})
	assertRefused(t, err, "node pool gpu-a10g is not in acme/workload-clusters-fleet (no "+commitDir+"/wc1-gpu-a10g.yaml on main): it was landed in mode apply — remove it with mode apply")
}

// TestCommitTargetInListClusters: list_clusters names wc1's commit target
// from its Kustomization, and none for wc2, which no Kustomization owns.
func TestCommitTargetInListClusters(t *testing.T) {
	l, _ := commitLab(t, nil)
	list, err := l.service(Config{Installation: "gazelle"}).ListClusters(context.Background())
	require.NoError(t, err)
	byName := map[string]Cluster{}
	for _, c := range list.Clusters {
		byName[c.Name] = c
	}
	assert.Equal(t, &CommitTarget{Repository: "acme/workload-clusters-fleet", Branch: "main", Path: commitDir, Kustomization: "default/acme-clusters-wc1"}, byName["wc1"].CommitTarget)
	assert.Nil(t, byName["wc2"].CommitTarget)
}
