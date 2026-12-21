package tools

import (
	"context"
	"fmt"
)

// CheckDeployApp is check_app_deployment: DeployApp's dry run, whatever the
// input's DryRun says. It renders, checks and compares — a server-side dry
// run as the caller in mode apply, the pull request's files in mode commit —
// and writes nothing: no object, no branch, no pull request. Its answer and
// its refusals are DeployApp's dry run's, word for word, but for the next
// step of mode commit, which names deploy_app: the check takes no dryRun.
func (s *Service) CheckDeployApp(ctx context.Context, in DeployAppInput) (*WriteResult, error) {
	in.DryRun = true
	out, err := s.DeployApp(ctx, in)
	if err != nil {
		return nil, err
	}
	pointAtTheWrite(out, "deploy_app")
	return out, nil
}

// CheckDeleteApp is check_app_deletion: DeleteApp's dry run, whatever the
// input's DryRun says. It names what the delete would remove, live (a
// server-side dry run of each delete as the caller) or in the removal pull
// request, and deletes nothing. Its answer and its refusals are DeleteApp's
// dry run's, word for word, but for the next step of mode commit, which
// names delete_app_deployment.
func (s *Service) CheckDeleteApp(ctx context.Context, in DeleteAppInput) (*WriteResult, error) {
	in.DryRun = true
	out, err := s.DeleteApp(ctx, in)
	if err != nil {
		return nil, err
	}
	pointAtTheWrite(out, "delete_app_deployment")
	return out, nil
}

// pointAtTheWrite replaces a commit-mode dry run's "re-run without dryRun",
// which a check cannot follow, with the write tool to call.
func pointAtTheWrite(out *WriteResult, tool string) {
	if out.Commit == nil || out.NextStep != dryRunNextStep(out.Commit.Author, out.Commit) {
		return
	}
	out.NextStep = fmt.Sprintf("call %s with the same input to open the pull request as %s in %s", tool, out.Commit.Author, out.Commit.Repository)
}
