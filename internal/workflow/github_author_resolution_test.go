package workflow_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	sdkworkflow "go.temporal.io/sdk/workflow"

	"github.com/spongepowered/systemofadownload/internal/activity"
	"github.com/spongepowered/systemofadownload/internal/workflow"
)

func TestGitHubAuthorResolutionWorkflow(t *testing.T) {
	t.Parallel()

	var activities *activity.GitHubAuthorResolutionActivities
	page := []int64{10, 9}
	onResolve := func(env *testsuite.TestWorkflowEnvironment) *testsuite.MockCallWrapper {
		return env.OnActivity(
			activities.ResolveGitHubAuthorsBatch,
			mock.Anything,
			activity.ResolveGitHubAuthorsBatchInput{VersionIDs: page},
		)
	}

	tests := []struct {
		name       string
		versionIDs []int64
		setup      func(*testsuite.TestWorkflowEnvironment)
		// wantCursor is the BeforeID the workflow must continue-as-new with;
		// zero means the chain is expected to end instead.
		wantCursor int64
		// wantErr matches the error an ended chain must fail with; nil means
		// the chain is expected to complete cleanly.
		wantErr func(error) bool
	}{
		{
			name: "completes on empty page",
		},
		{
			name:       "resolves page and continues as new",
			versionIDs: page,
			setup: func(env *testsuite.TestWorkflowEnvironment) {
				onResolve(env).Return(&activity.ResolveGitHubAuthorsBatchOutput{VersionsStamped: 2}, nil)
			},
			wantCursor: 9,
		},
		{
			name:       "skips past a page that fails every attempt",
			versionIDs: page,
			setup: func(env *testsuite.TestWorkflowEnvironment) {
				onResolve(env).Return(nil, errors.New("github returned 502")).Times(5)
			},
			wantCursor: 9,
		},
		{
			name:       "ends chain on rate limit",
			versionIDs: page,
			setup: func(env *testsuite.TestWorkflowEnvironment) {
				onResolve(env).Return(nil, temporal.NewApplicationErrorWithOptions(
					"rate limited",
					activity.GithubRateLimitErrorType,
					temporal.ApplicationErrorOptions{NextRetryDelay: time.Minute},
				)).Times(5)
			},
			wantErr: func(err error) bool {
				// The workflow's own wrapping surfaces as an outer
				// ApplicationError, so walk down to the activity's.
				var appErr *temporal.ApplicationError
				for errors.As(err, &appErr) {
					if appErr.Type() == activity.GithubRateLimitErrorType {
						return true
					}
					err = appErr.Unwrap()
				}
				return false
			},
		},
		{
			name:       "ends chain on a rejected token",
			versionIDs: page,
			setup: func(env *testsuite.TestWorkflowEnvironment) {
				onResolve(env).Return(nil, temporal.NewNonRetryableApplicationError(
					"unauthorized", activity.GithubUnauthorizedErrorType, nil))
			},
			wantErr: func(err error) bool {
				var appErr *temporal.ApplicationError
				for errors.As(err, &appErr) {
					if appErr.Type() == activity.GithubUnauthorizedErrorType {
						return true
					}
					err = appErr.Unwrap()
				}
				return false
			},
		},
		{
			name:       "ends chain on cancellation",
			versionIDs: page,
			setup: func(env *testsuite.TestWorkflowEnvironment) {
				onResolve(env).Return(nil, temporal.NewCanceledError())
			},
			wantErr: temporal.IsCanceledError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.OnActivity(
				activities.FetchVersionsNeedingAuthorResolution,
				mock.Anything,
				activity.FetchVersionsNeedingAuthorResolutionInput{PageSize: 50},
			).Return(tt.versionIDs, nil)
			if tt.setup != nil {
				tt.setup(env)
			}

			env.ExecuteWorkflow(
				workflow.GitHubAuthorResolutionWorkflow,
				workflow.GitHubAuthorResolutionInput{},
			)
			env.AssertExpectations(t)
			err := env.GetWorkflowError()

			switch {
			case tt.wantCursor != 0:
				var continued *sdkworkflow.ContinueAsNewError
				if !errors.As(err, &continued) {
					t.Fatalf("workflow error = %T %v, want continue-as-new", err, err)
				}
				var next workflow.GitHubAuthorResolutionInput
				if err := converter.GetDefaultDataConverter().FromPayloads(continued.Input, &next); err != nil {
					t.Fatalf("decoding continue-as-new input: %v", err)
				}
				if next.BeforeID == nil || *next.BeforeID != tt.wantCursor {
					t.Fatalf("continue-as-new BeforeID = %v, want %d", next.BeforeID, tt.wantCursor)
				}
			case tt.wantErr != nil:
				if sdkworkflow.IsContinueAsNewError(err) || !tt.wantErr(err) {
					t.Fatalf("workflow error = %T %v, want the chain to end with a matching error", err, err)
				}
			case err != nil:
				t.Fatalf("workflow error = %v", err)
			}
		})
	}
}
