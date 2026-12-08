package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/giantswarm/gitops-commit/dryrun"
	gitforge "github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/layout"
	"github.com/giantswarm/gitops-commit/manifest"
	"github.com/giantswarm/gitops-commit/provenance"
	gitopstarget "github.com/giantswarm/gitops-commit/target"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/giantswarm/cluster-manager/internal/compose"
)

const (
	// CommitDirectory is the directory cluster-manager writes a cluster's
	// releases to, under the directory its Kustomization builds from. It
	// carries its own kustomization.yaml listing every file in it, so Flux
	// builds it whether the parent directory has a kustomization.yaml (the
	// entry is added there) or not (Flux generates one that includes every
	// directory with a kustomization.yaml).
	CommitDirectory = "cluster-manager"
)

// File actions of a commit.
const (
	fileAdd       = string(layout.Add)
	fileUpdate    = string(layout.Update)
	fileRemove    = string(layout.Remove)
	fileUnchanged = string(layout.Unchanged)
)

// GitHubRemote is what commit mode needs of GitHub: the pull request seams
// and the reads of the base (gitops-commit's Remote, Reader, Lister and
// HeadReader: forge.Open reads the base's head before it adds a file),
// acting as the person.
type GitHubRemote interface {
	gitforge.Remote
	gitforge.Reader
	gitforge.Lister
	gitforge.HeadReader
}

// RemoteFor builds the GitHub remote from the person's App user token.
type RemoteFor func(token string) (GitHubRemote, error)

// WithGitHub offers commit mode: the pull request is opened as the person
// with the grant WithGitHubUser fetches for the call.
func WithGitHub(remote RemoteFor) Option {
	return func(s *Service) { s.remote = remote }
}

// GitHubUserAccessToken is the person's GitHub App user access token for one
// call, obtained through muster's broker, with the login GET /user answered
// for it. Commit mode opens the pull request with that token.
type GitHubUserAccessToken struct {
	Login string
	Token string
}

// GitHubUser fetches the person's GitHub App user access token for one call.
type GitHubUser func(context.Context) (*GitHubUserAccessToken, error)

type gitHubKey struct{}

// WithGitHubUser fetches the person's grant on demand for commit mode;
// without it commit mode refuses every call.
func WithGitHubUser(user GitHubUser) Option {
	return func(s *Service) { s.gitHubUser = user }
}

// CommitAvailable reports whether this server offers commit mode.
func (s *Service) CommitAvailable() bool { return s.remote != nil }

// CommitResult is the pull request a write in commit mode opened — or, dry
// run, would open — in the repository that owns the cluster.
type CommitResult struct {
	// Repository is owner/name, Base the branch the Kustomization follows.
	Repository string `json:"repository"`
	Base       string `json:"base"`
	// Directory is where the files go: CommitDirectory under the
	// Kustomization's path.
	Directory string `json:"directory"`
	// Kustomization is the Flux Kustomization (namespace/name) that lands
	// the files after the merge, and Prune its spec.prune: whether files
	// removed from git are removed from the installation too.
	Kustomization string `json:"kustomization"`
	Prune         bool   `json:"prune"`
	// Branch is the pull request's head branch.
	Branch string       `json:"branch"`
	Files  []CommitFile `json:"files"`
	// PullRequest is the URL of the pull request opened as the caller, empty
	// on a dry run and when nothing changes.
	PullRequest string `json:"pullRequest,omitempty"`
	Number      int    `json:"number,omitempty"`
	// Author is the GitHub login the pull request is opened as.
	Author string `json:"author,omitempty"`
	// LiveSteps are what the merge alone does not do on the installation.
	LiveSteps []string `json:"liveSteps,omitempty"`
}

// CommitFile is one file of the commit. Content is shown on a dry run,
// never for a secret file.
type CommitFile struct {
	Path    string `json:"path"`
	Action  string `json:"action"`
	Content string `json:"content,omitempty"`
}

// commitLocation is where a cluster's releases go in git and how Flux lands
// them.
type commitLocation struct {
	provenance.Location
	kustomization string
	prune         bool
}

// directory is cluster-manager's directory in the repository.
func (l commitLocation) directory() layout.Directory {
	return layout.Directory{Location: l.Location, Name: CommitDirectory}
}

// dir is the repository-relative directory cluster-manager writes to.
func (l commitLocation) dir() string { return l.directory().Path() }

// target is the answer's view of the location.
func (l commitLocation) target() *CommitTarget {
	return &CommitTarget{Repository: l.Repository.String(), Branch: l.Branch, Path: l.dir(), Kustomization: l.kustomization, Prune: l.prune}
}

// errNotFromGit is a cluster no Flux Kustomization owns.
var errNotFromGit = errors.New("not reconciled from git")

// errUnconfirmed is a cluster whose Flux labels name a Kustomization that
// exists and cannot confirm them.
var errUnconfirmed = errors.New("the repository that owns it cannot be confirmed")

// commitLocationOf follows the cluster to the repository that owns it: the
// Flux Kustomization that lists the cluster's HelmRelease or App (named like
// the cluster), else the Cluster itself, in its inventory, then the
// Kustomization's GitRepository and path (gitops-commit's Flux resolver). The
// labels alone do not count: an object the Kustomization they name does not
// list is not reconciled from git. Read as the caller.
func commitLocationOf(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured) (commitLocation, error) {
	ns, name := c.GetNamespace(), c.GetName()
	owner := c
	for _, gvr := range []schema.GroupVersionResource{HelmReleaseGVR, AppGVR} {
		if obj, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, name, metav1.GetOptions{}); err == nil {
			owner = obj
			break
		}
	}
	flux, err := fluxOwnerOf(ctx, dyn, owner)
	switch {
	case err != nil:
		return commitLocation{}, fmt.Errorf("find the repository that owns cluster %s/%s: %w", ns, name, err)
	case flux.gone != nil:
		labels := owner.GetLabels()
		return commitLocation{}, fmt.Errorf("get Kustomization %s/%s owning cluster %s: %w", labels[labelKustomizeNamespace], labels[labelKustomizeName], name, flux.gone)
	case flux.notApplied != nil:
		return commitLocation{}, fmt.Errorf("%w: no Flux Kustomization owns cluster %s/%s (%s)", errNotFromGit, ns, name, fluxReason(flux.notApplied, gitopstarget.ErrNotApplied))
	case flux.unconfirmed != "":
		return commitLocation{}, fmt.Errorf("cluster %s/%s: %w (%s)", ns, name, errUnconfirmed, flux.unconfirmed)
	case flux.sourceErr != nil:
		return commitLocation{}, fmt.Errorf("cluster %s: %w", name, flux.sourceErr)
	}
	return commitLocation{Location: flux.target.Location, kustomization: flux.kustomization, prune: flux.target.Controller.Prunes}, nil
}

// commitLocationFor is commitLocationOf for a write in commit mode: a
// cluster that is not reconciled from git, or whose Kustomization cannot
// confirm it, is a refusal with the way out.
func commitLocationFor(ctx context.Context, dyn dynamic.Interface, c *unstructured.Unstructured) (commitLocation, error) {
	loc, err := commitLocationOf(ctx, dyn, c)
	switch {
	case errors.Is(err, errNotFromGit):
		return loc, &ErrRefused{Reason: err.Error() + ": commit mode writes into the repository that owns the cluster, and this one has none — use mode apply"}
	case errors.Is(err, errUnconfirmed):
		return loc, &ErrRefused{Reason: err.Error() + ": commit mode writes into the repository that owns the cluster — call again once Flux has applied that Kustomization and you may read it"}
	}
	return loc, err
}

var errNoGitHub = &ErrRefused{Reason: "commit mode opens the pull request with your GitHub authorization, and this call carries none: connect cluster-manager in muster (core_auth_login server=cluster-manager), then call again"}

// authorizeCommit fetches the person's GitHub grant for a commit-mode call
// before anything is read or written, and returns ctx carrying it; any other
// mode returns ctx as is.
func (s *Service) authorizeCommit(ctx context.Context, mode string) (context.Context, error) {
	if mode != ModeCommit {
		return ctx, nil
	}
	if s.gitHubUser == nil {
		return nil, errNoGitHub
	}
	gh, err := s.gitHubUser(ctx)
	if err != nil {
		return nil, err
	}
	if gh == nil || gh.Token == "" {
		return nil, errNoGitHub
	}
	return context.WithValue(ctx, gitHubKey{}, gh), nil
}

// gitHubFor is the caller's GitHub remote, or the refusal naming the
// consent that gives one.
func (s *Service) gitHubFor(ctx context.Context) (GitHubRemote, *GitHubUserAccessToken, error) {
	gh, ok := ctx.Value(gitHubKey{}).(*GitHubUserAccessToken)
	if !ok || gh == nil {
		return nil, nil, errNoGitHub
	}
	remote, err := s.remote(gh.Token)
	if err != nil {
		return nil, nil, commitError(err)
	}
	return remote, gh, nil
}

// commitError answers a token GitHub refused with the consent to renew, and
// the repository's conflicts with the way out: a file the change adds that
// the base got meanwhile (nothing is written to the repository, and a new
// call plans against the new base; a live write of the call is done by
// then), and a directory with two kustomization files, which Kustomize
// refuses to build.
func commitError(err error) error {
	var auth *gitforge.AuthError
	switch {
	case errors.As(err, &auth):
		return &ErrRefused{Reason: fmt.Sprintf("GitHub refused your token on %s (status %d): reconnect cluster-manager in muster (core_auth_login server=cluster-manager) — the App must be installed on the repository and your account must be allowed to push to it", auth.Op, auth.Status)}
	case errors.Is(err, gitforge.ErrFileExists):
		return &ErrRefused{Reason: err.Error() + ": the file was added on the base meanwhile; call again"}
	case errors.Is(err, layout.ErrMultipleKustomizationFiles):
		return &ErrRefused{Reason: err.Error() + ": keep one kustomization file there"}
	}
	return err
}

// releaseFiles renders the composed objects as the files of the cluster's
// directory: one file per release (its source and the HelmRelease, named
// after them), a Secret in a file of its own named as a secret file. The
// ownerReferences apply mode sets to the live Cluster are left out: they name
// that object's UID, which a file in git must not carry — the cluster
// recreated from the same repository would have its pools collected — and
// the Kustomization that owns the cluster's files removes them with it.
func releaseFiles(dir layout.Directory, objs []*unstructured.Unstructured) (map[string][]byte, error) {
	docs := map[string][][]byte{}
	var order []string
	for _, obj := range objs {
		obj = fileObject(obj)
		p := dir.ObjectFile(obj.GetKind(), obj.GetName())
		raw, err := sigsyaml.Marshal(obj.Object)
		if err != nil {
			return nil, fmt.Errorf("render %s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
		if _, seen := docs[p]; !seen {
			order = append(order, p)
		}
		docs[p] = append(docs[p], raw)
	}
	files := make(map[string][]byte, len(order))
	for _, p := range order {
		files[p] = bytes.Join(docs[p], []byte("---\n"))
	}
	return files, nil
}

// fileObject is obj as its file in git carries it: without the
// ownerReferences apply mode sets to the live Cluster.
func fileObject(obj *unstructured.Unstructured) *unstructured.Unstructured {
	obj = obj.DeepCopy()
	obj.SetOwnerReferences(nil)
	return obj
}

// dryRunAsCaller asks the cluster whether it accepts, from the caller, what
// a commit-mode call changes, with gitops-commit's dryrun.Checker (dryRun=All)
// and the call's clients, so RBAC and admission decide as for the same writes
// in mode apply: merge is what Flux applies after the merge (Apply, the
// objects as their files carry them) and deletes where the Kustomization
// prunes (Remove, Prune); live is what the call writes and deletes itself,
// deletes that always take effect. It runs before any live write and before
// the pull request; a refusal is an *ErrRefused naming each refused object.
func (s *Service) dryRunAsCaller(ctx context.Context, merge manifest.Change, live liveWrites) error {
	k, err := s.clients(ctx)
	if err != nil {
		return err
	}
	write, remove := live.objects()
	change := manifest.Change{Apply: append(merge.Apply, write...), Remove: remove, Prune: true}
	if merge.Prune {
		change.Remove = append(merge.Remove, remove...)
	}
	err = dryrun.NewChecker(k.Dynamic, k.Discovery, compose.ManagedBy).Check(ctx, change)
	if errors.Is(err, dryrun.ErrRefused) {
		return &ErrRefused{Reason: err.Error() + ": commit mode opens the pull request only for a change the cluster accepts from you"}
	}
	return err
}

// fileObjects are objs as their files carry them (fileObject).
func fileObjects(objs []*unstructured.Unstructured) []*unstructured.Unstructured {
	out := make([]*unstructured.Unstructured, 0, len(objs))
	for _, obj := range objs {
		out = append(out, fileObject(obj))
	}
	return out
}

// commitPlan is the change set of one write (gitops-commit's layout) with
// where it lands and the remote that lands it.
type commitPlan struct {
	*layout.Plan
	target *CommitTarget
	remote GitHubRemote
	// opened is the pull request open opened or found open on the branch;
	// nil before open, on a dry run and when nothing changes.
	opened *gitforge.PullRequest
	// openedBefore reports that opened was open before this call: an
	// earlier call with the same arguments opened it.
	openedBefore bool
}

// readBase reads a file at the base branch; nil without error when absent.
func readBase(ctx context.Context, remote GitHubRemote, loc commitLocation, p string) ([]byte, error) {
	raw, err := remote.ReadFile(ctx, loc.Repository, loc.Branch, p)
	if errors.Is(err, gitforge.ErrFileNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, commitError(err)
	}
	return raw, nil
}

// planCommit decides every file of the change against the base
// (layout.Build): written files, removed files that exist, a secret file
// encrypted for the repository's .sops.yaml or left as it is when it exists,
// and the kustomization entries of the directory and its parent.
func planCommit(ctx context.Context, remote GitHubRemote, loc commitLocation, write map[string][]byte, remove []string) (*commitPlan, error) {
	plan, err := layout.Build(ctx, remote, loc.directory(), write, remove)
	var secret *layout.SecretError
	if errors.As(err, &secret) {
		return nil, &ErrRefused{Reason: fmt.Sprintf("%s holds the pool's registry credentials, and %s: cluster-manager commits a secret only encrypted for the repository's age recipients — use mode apply, or give the path an age creation rule", strings.Join(secret.Paths, ", "), secret.Reason)}
	}
	if err != nil {
		return nil, commitError(err)
	}
	return &commitPlan{Plan: plan, target: loc.target(), remote: remote}, nil
}

// actions are the plan's files as the answer reports them. A removal of a
// file the base does not carry (layout.Missing) changes nothing and is left
// out.
func (p *commitPlan) actions() []CommitFile {
	out := make([]CommitFile, 0, len(p.Files))
	for _, f := range p.Files {
		if f.Action == layout.Missing {
			continue
		}
		out = append(out, CommitFile{Path: f.Path, Action: string(f.Action), Content: string(f.Content)})
	}
	return out
}

// open lands the plan as one pull request as the caller, or reports it on a
// dry run. Nothing to change opens none.
func (p *commitPlan) open(ctx context.Context, gh *GitHubUserAccessToken, branch, title, body string, dryRun bool) (*CommitResult, error) {
	out := &CommitResult{
		Repository: p.target.Repository, Base: p.target.Branch, Directory: p.target.Path,
		Kustomization: p.target.Kustomization, Prune: p.target.Prune, Branch: branch, Files: p.actions(), Author: gh.Login,
	}
	if !dryRun {
		for i := range out.Files {
			out.Files[i].Content = ""
		}
	}
	if dryRun || !p.Changed() {
		return out, nil
	}
	change := p.Change()
	_, openedBefore, err := p.remote.FindPullRequest(ctx, change.Location.Repository, branch)
	if err != nil {
		return nil, commitError(err)
	}
	prs, err := gitforge.Open(ctx, p.remote, gitforge.Request{Branch: branch, Title: title, Body: body}, []gitforge.Change{change})
	if err != nil {
		return nil, commitError(err)
	}
	p.opened, p.openedBefore = &prs[0], openedBefore
	out.PullRequest, out.Number = prs[0].URL, prs[0].Number
	return out, nil
}

// closeOnLiveFailure answers err, the failure of a live write made after
// the pull request opened: the pull request this call opened is closed and
// its branch deleted, so none stays open for a change whose live part
// failed. One an earlier call opened stays open: the re-run that failed does
// not withdraw it. The answer names the live writes made before the failure,
// which stay.
func (p *commitPlan) closeOnLiveFailure(ctx context.Context, out *WriteResult, err error) error {
	done := liveWritesDone(out)
	switch {
	case p.opened == nil:
		return fmt.Errorf("%w%s", err, done)
	case p.openedBefore:
		return fmt.Errorf("%w; pull request %s stays open: an earlier call opened it%s", err, p.opened.URL, done)
	}
	if cerr := p.remote.Close(ctx, *p.opened, true); cerr != nil {
		return fmt.Errorf("%w; pull request %s stays open: close it (%v)%s", err, p.opened.URL, cerr, done)
	}
	return fmt.Errorf("%w; pull request %s is closed and its branch deleted%s", err, p.opened.URL, done)
}

// liveWritesDone names the live writes out records as made, for
// closeOnLiveFailure.
func liveWritesDone(out *WriteResult) string {
	var made []string
	for _, o := range out.Objects {
		if o.Action == actionPending || o.Action == actionUnchanged {
			continue
		}
		made = append(made, fmt.Sprintf("%s %s %s/%s", o.Action, o.Kind, o.Namespace, o.Name))
	}
	if len(made) == 0 {
		return ""
	}
	return "; live writes made before the failure, which stay: " + strings.Join(made, ", ")
}

// liveWrites are the live writes of a commit-mode call: planned, with every
// refusal, before the pull request opens, and made once it is open.
type liveWrites struct {
	apply  []applyPlan
	delete []deletePlan
}

// objects are what w writes and deletes, for dryRunAsCaller.
func (w liveWrites) objects() (write, remove []*unstructured.Unstructured) {
	for _, p := range w.apply {
		write = append(write, p.obj)
	}
	for _, p := range w.delete {
		remove = append(remove, p.act.object())
	}
	return write, remove
}

// make makes w in order within the budget, the applies before the deletes,
// and records each write once it is made; what the budget leaves no room
// for is pending.
func (w liveWrites) make(ctx context.Context, dyn dynamic.Interface, dryRun bool, out *WriteResult, budget time.Time) error {
	td := newTeardown(ctx, dyn, dryRun, out, budget)
	for _, p := range w.apply {
		if err := td.apply(p); err != nil {
			return err
		}
	}
	if err := td.deleteAll(w.delete); err != nil {
		return err
	}
	if out.Partial {
		out.NextStep = "the pull request is open and some live writes are pending: the answer went out within the caller's deadline instead of making them; re-run with the same arguments: the pull request stays and the re-run makes them"
	}
	return nil
}
