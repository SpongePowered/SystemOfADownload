package workflow

import (
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/spongepowered/systemofadownload/internal/activity"
)

const (
	// GitHubIssueReferenceScheduleID is the singleton schedule identifier.
	GitHubIssueReferenceScheduleID = "github-issue-reference-resolution"
	githubIssueReferencePageSize   = 50
)

// GitHubIssueReferenceInput carries the keyset cursor across continue-as-new runs.
type GitHubIssueReferenceInput struct {
	BeforeID *int64
}

// GitHubIssueReferenceWorkflow drains enriched versions whose commit messages
// have not had their issue references resolved, newest first.
//
// It has the same shape as GitHubAuthorResolutionWorkflow on purpose, so there
// is one operational model to remember, but it shares no state with it: a
// separate marker, schedule and cache. Either can be paused, fail or be absent
// without affecting the other.
func GitHubIssueReferenceWorkflow(
	ctx workflow.Context,
	input GitHubIssueReferenceInput,
) error {
	var activities *activity.IssueReferenceActivities
	fetchCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 3,
		},
	})

	var versionIDs []int64
	err := workflow.ExecuteActivity(
		fetchCtx,
		activities.FetchVersionsNeedingIssueResolution,
		activity.FetchVersionsNeedingIssueResolutionInput{
			BeforeID: input.BeforeID,
			PageSize: githubIssueReferencePageSize,
		},
	).Get(ctx, &versionIDs)
	if err != nil {
		return fmt.Errorf("fetching issue reference page: %w", err)
	}
	if len(versionIDs) == 0 {
		return nil
	}

	// Liveness comes from the heartbeat. No ScheduleToCloseTimeout: a
	// rate-limited attempt sets its next retry delay to the limit's reset, and
	// the chain's WorkflowExecutionTimeout bounds total waiting.
	resolveCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		HeartbeatTimeout:    30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 5,
		},
	})

	var resolved activity.ResolveIssueReferencesBatchOutput
	err = workflow.ExecuteActivity(
		resolveCtx,
		activities.ResolveIssueReferencesBatch,
		activity.ResolveIssueReferencesBatchInput{VersionIDs: versionIDs},
	).Get(ctx, &resolved)
	switch {
	case err == nil:
		workflow.GetLogger(ctx).Info("resolved issue reference page",
			"versionsStamped", resolved.VersionsStamped,
			"referencesStored", resolved.ReferencesStored,
			"misses", resolved.Misses,
			"droppedByDate", resolved.DroppedByDate,
		)
	case endsAuthorResolutionChain(err):
		return fmt.Errorf("resolving issue references: %w", err)
	default:
		// Every tick restarts from the newest unresolved version, so failing
		// here would wall off everything older behind this one page. Its
		// versions keep no marker and are retried by the next chain.
		workflow.GetLogger(ctx).Error("skipping issue reference page after final failure",
			"error", err,
			"newestVersionID", versionIDs[0],
			"oldestVersionID", versionIDs[len(versionIDs)-1],
		)
	}

	nextBeforeID := versionIDs[len(versionIDs)-1]
	return workflow.NewContinueAsNewError(ctx, GitHubIssueReferenceWorkflow, GitHubIssueReferenceInput{
		BeforeID: &nextBeforeID,
	})
}
