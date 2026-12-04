package tools

import (
	"context"
	"testing"

	gitforge "github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/forgetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// landsMeanwhile is the fleet's remote where another writer's commit lands
// path on the base right before the pull request reads the base's head: after
// the plan was made, before anything is written.
type landsMeanwhile struct {
	*forgetest.Remote
	path string
}

func (r landsMeanwhile) Head(ctx context.Context, repo gitforge.Repository, branch string) (string, error) {
	if err := r.Commit(ctx, repo, branch, "another writer", map[string][]byte{r.path: []byte("kind: ConfigMap\n")}); err != nil {
		return "", err
	}
	return r.Remote.Head(ctx, repo, branch)
}

// TestCreateNodePoolCommitConflicts: a conflict with the repository is a
// refusal that names the way out, and no pull request opens.
func TestCreateNodePoolCommitConflicts(t *testing.T) {
	const (
		kustomizationYAML = commitDir + "/kustomization.yaml"
		kustomizationYML  = commitDir + "/kustomization.yml"
	)
	for name, tc := range map[string]struct {
		base map[string][]byte
		// meanwhile is the file another writer adds to the base after the
		// plan; empty: none.
		meanwhile string
		want      string
	}{
		"a file the change adds lands on the base meanwhile": {
			meanwhile: commitDir + "/wc1-gpu-l4.yaml",
			want:      commitDir + "/wc1-gpu-l4.yaml on main at ",
		},
		"two kustomization files in the directory": {
			base: map[string][]byte{kustomizationYAML: []byte("resources: []\n"), kustomizationYML: []byte("resources: []\n")},
			want: `multiple kustomization files: directory "` + commitDir + `" in acme/workload-clusters-fleet contains ` + kustomizationYAML + ", " + kustomizationYML + ": keep one kustomization file there",
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := map[string][]byte{".sops.yaml": sopsAge(t)}
			for p, content := range tc.base {
				base[p] = content
			}
			l, fake := commitLab(t, base)
			opts := []Option{withFake(fake)}
			if tc.meanwhile != "" {
				opts = append(opts, WithGitHub(func(string) (GitHubRemote, error) { return landsMeanwhile{Remote: fake, path: tc.meanwhile}, nil }))
			}
			_, err := l.service(Config{Installation: "gazelle"}, opts...).CreateNodePool(asPerson(context.Background()), commitMode(l4("wc1", "gpu-l4", false)))
			assertRefused(t, err, tc.want)
			if tc.meanwhile != "" {
				assert.Contains(t, err.Error(), ": the file was added on the base meanwhile; call again")
			}
			require.Empty(t, fake.PullRequests())
		})
	}
}
