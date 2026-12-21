package tools

import "context"

// CheckDeployApp is check_app_deployment: DeployApp's dry run, whatever the
// input's DryRun says. It renders, checks and compares — a server-side dry
// run as the caller in mode apply, the pull request's files in mode commit —
// and writes nothing: no object, no branch, no pull request. Its answer and
// its refusals are DeployApp's dry run's, word for word.
func (s *Service) CheckDeployApp(ctx context.Context, in DeployAppInput) (*WriteResult, error) {
	in.DryRun = true
	return s.DeployApp(ctx, in)
}

// CheckDeleteApp is check_app_deletion: DeleteApp's dry run, whatever the
// input's DryRun says. It names what the delete would remove, live or in
// the removal pull request, and deletes nothing. Its answer and its refusals
// are DeleteApp's dry run's, word for word.
func (s *Service) CheckDeleteApp(ctx context.Context, in DeleteAppInput) (*WriteResult, error) {
	in.DryRun = true
	return s.DeleteApp(ctx, in)
}
