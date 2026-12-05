package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateNodePoolCommitParentListsTheDirectoryUnderBases: a parent
// kustomization.yaml that lists cluster-manager under the deprecated bases
// key lists it for Kustomize, so a write that keeps files in the directory
// leaves the parent as it is — a second entry under resources makes
// Kustomize refuse the whole directory — and the pull request's tree builds.
func TestCreateNodePoolCommitParentListsTheDirectoryUnderBases(t *testing.T) {
	parent := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nbases:\n  - cluster-manager\n"
	l, fake := commitLab(t, map[string][]byte{
		".sops.yaml":                      sopsAge(t),
		wc1Dir + "/kustomization.yaml":    []byte(parent),
		commitDir + "/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - wc1-other.yaml\n"),
		commitDir + "/wc1-other.yaml":     []byte("apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: wc1-other\n  namespace: org-acme\n"),
	})
	out, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).CreateNodePool(asPerson(context.Background()), commitMode(l4("wc1", "gpu-l4", false)))
	require.NoError(t, err)
	require.Len(t, fake.PullRequests(), 1)
	head := fake.Files(fleet, out.Commit.Branch)
	assert.Equal(t, parent, string(head[wc1Dir+"/kustomization.yaml"]), "bases lists the directory already: nothing to add")

	t.Run("kustomize build", func(t *testing.T) {
		built := kustomizeBuild(t, head, wc1Dir)
		assert.Contains(t, built, "name: wc1-gpu-l4\n")
		assert.Contains(t, built, "name: wc1-other\n")
	})
}

// TestDeleteNodePoolCommitNamesOnlyFilesInGit: the removal of a file the base
// does not carry — the pool's values Secret, never written to git here —
// changes nothing, and neither the answer nor the pull request names it.
func TestDeleteNodePoolCommitNamesOnlyFilesInGit(t *testing.T) {
	l, fake := commitLab(t, map[string][]byte{
		commitDir + "/wc1-gpu-a10g.yaml":  []byte("kind: HelmRelease\n"),
		commitDir + "/wc1-other.yaml":     []byte("kind: HelmRelease\n"),
		commitDir + "/kustomization.yaml": []byte("apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - wc1-gpu-a10g.yaml\n  - wc1-other.yaml\n"),
	})
	l.target(t, wc1APIServer, "wc1-nodeclaims.yaml", servingAPIs...)
	out, err := l.service(Config{Installation: "gazelle"}, withFake(fake)).DeleteNodePool(asPerson(context.Background()), DeleteNodePoolInput{Cluster: "wc1", Name: "gpu-a10g", Mode: ModeCommit})
	require.NoError(t, err)
	assert.Equal(t, []CommitFile{
		{Path: commitDir + "/kustomization.yaml", Action: fileUpdate},
		{Path: commitDir + "/wc1-gpu-a10g.yaml", Action: fileRemove},
	}, out.Commit.Files)
	prs := fake.PullRequests()
	require.Len(t, prs, 1)
	assert.NotContains(t, prs[0].Body, "values-secret")
}

// kustomizeBuild is what the kustomize CLI builds from dir of tree; the test
// is skipped where the CLI is not on PATH.
func kustomizeBuild(t *testing.T, tree map[string][]byte, dir string) string {
	t.Helper()
	if _, err := exec.LookPath("kustomize"); err != nil {
		t.Skip("kustomize is not on PATH")
	}
	root := t.TempDir()
	for p, content := range tree {
		file := filepath.Join(root, filepath.FromSlash(p))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(t, os.WriteFile(file, content, 0o600))
	}
	// #nosec G204 -- the kustomize CLI builds the test's own temporary directory.
	out, err := exec.CommandContext(t.Context(), "kustomize", "build", filepath.Join(root, filepath.FromSlash(dir))).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		t.Fatalf("kustomize build: %v\n%s", err, exit.Stderr)
	}
	require.NoError(t, err)
	return string(out)
}
