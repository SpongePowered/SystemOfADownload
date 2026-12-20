package workflow

import (
	"errors"
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/spongepowered/systemofadownload/internal/activity"
)

const (
	// GitHubAuthorResolutionScheduleID is the singleton schedule identifier.
	GitHubAuthorResolutionScheduleID = "github-author-resolution"
	githubAuthorResolutionPageSize   = 50
)

// GitHubAuthorResolutionInput carries the keyset cursor across continue-as-new runs.
type GitHubAuthorResolutionInput struct {
	BeforeID *int64
}

// endsAuthorResolutionChain reports whether a final page failure should stop
// the chain instead of being skipped: a rate limit or a rejected token fails
// every older page the same way, and a cancellation must not be swallowed by
// ContinueAsNew.
func endsAuthorResolutionChain(err error) bool {
	if temporal.IsCanceledError(err) {
		return true
	}
	var appErr *temporal.ApplicationError
	return errors.As(err, &appErr) &&
		(appErr.Type() == activity.GithubRateLimitErrorType || appErr.Type() == activity.GithubUnauthorizedErrorType)
}

// GitHubAuthorResolutionWorkflow drains unresolved enriched versions newest-first.
func GitHubAuthorResolutionWorkflow(
	ctx workflow.Context,
	input GitHubAuthorResolutionInput,
) error {
	var activities *activity.GitHubAuthorResolutionActivities
	fetchCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 3,
		},
	})

	var versionIDs []int64
	err := workflow.ExecuteActivity(
		fetchCtx,
		activities.FetchVersionsNeedingAuthorResolution,
		activity.FetchVersionsNeedingAuthorResolutionInput{
			BeforeID: input.BeforeID,
			PageSize: githubAuthorResolutionPageSize,
		},
	).Get(ctx, &versionIDs)
	if err != nil {
		return fmt.Errorf("fetching GitHub author resolution page: %w", err)
	}
	if len(versionIDs) == 0 {
		return nil
	}

	// Liveness comes from the heartbeat, so StartToClose only needs to cover an
	// honest cold-cache page (up to ~150 sequential GitHub calls). There is
	// deliberately no ScheduleToCloseTimeout: a rate-limited attempt sets its
	// next retry delay to the limit's reset (up to ~an hour), and the chain's
	// WorkflowExecutionTimeout is the backstop that bounds total waiting.
	resolveCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		HeartbeatTimeout:    30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 5,
		},
	})

	var resolved activity.ResolveGitHubAuthorsBatchOutput
	err = workflow.ExecuteActivity(
		resolveCtx,
		activities.ResolveGitHubAuthorsBatch,
		activity.ResolveGitHubAuthorsBatchInput{VersionIDs: versionIDs},
	).Get(ctx, &resolved)
	switch {
	case err == nil:
		workflow.GetLogger(ctx).Info("resolved GitHub author page",
			"versionsStamped", resolved.VersionsStamped,
			"authorsResolved", resolved.AuthorsResolved,
			"authorsUnresolved", resolved.AuthorsUnresolved,
		)
	case endsAuthorResolutionChain(err):
		return fmt.Errorf("resolving GitHub authors: %w", err)
	default:
		// Every tick restarts from the newest unresolved version, so failing
		// here would wall off everything older behind this one page. Its
		// versions keep no marker and are retried by the next chain.
		workflow.GetLogger(ctx).Error("skipping GitHub author page after final failure",
			"error", err,
			"newestVersionID", versionIDs[0],
			"oldestVersionID", versionIDs[len(versionIDs)-1],
		)
	}

	// Resolved rows leave the unresolved index, but skipped ones do not, so the
	// cursor is what guarantees the scan keeps moving toward older versions.
	nextBeforeID := versionIDs[len(versionIDs)-1]
	return workflow.NewContinueAsNewError(ctx, GitHubAuthorResolutionWorkflow, GitHubAuthorResolutionInput{
		BeforeID: &nextBeforeID,
	})
}
