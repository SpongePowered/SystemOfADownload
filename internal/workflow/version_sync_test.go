package workflow_test

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	sdkworkflow "go.temporal.io/sdk/workflow"

	"github.com/spongepowered/systemofadownload/internal/activity"
	"github.com/spongepowered/systemofadownload/internal/domain"
	"github.com/spongepowered/systemofadownload/internal/workflow"
)

func TestVersionSyncWorkflow(t *testing.T) {
	t.Parallel()

	var activities *activity.VersionSyncActivities

	tests := []struct {
		name      string
		input     workflow.VersionSyncInput
		mockSetup func(env *testsuite.TestWorkflowEnvironment)
		wantCount int
		wantErr   bool
	}{
		{
			name: "fetches, stores, indexes, and orders versions",
			input: workflow.VersionSyncInput{
				GroupID:    "org.spongepowered",
				ArtifactID: "spongeapi",
			},
			mockSetup: func(env *testsuite.TestWorkflowEnvironment) {
				env.OnActivity(
					activities.FetchVersions,
					mock.Anything,
					activity.FetchVersionsInput{
						GroupID:    "org.spongepowered",
						ArtifactID: "spongeapi",
						Source:     activity.VersionSourceSearch,
					},
				).Return(&activity.FetchVersionsOutput{
					Versions: []domain.VersionInfo{
						{GroupID: "org.spongepowered", ArtifactID: "spongeapi", Version: "8.0.0"},
						{GroupID: "org.spongepowered", ArtifactID: "spongeapi", Version: "7.4.0"},
					},
				}, nil)

				env.OnActivity(
					activities.StoreNewVersions,
					mock.Anything,
					activity.StoreNewVersionsInput{
						GroupID:    "org.spongepowered",
						ArtifactID: "spongeapi",
						Versions: []domain.VersionInfo{
							{GroupID: "org.spongepowered", ArtifactID: "spongeapi", Version: "8.0.0"},
							{GroupID: "org.spongepowered", ArtifactID: "spongeapi", Version: "7.4.0"},
						},
					},
				).Return(&activity.StoreNewVersionsOutput{
					NewVersions: []domain.VersionInfo{
						{GroupID: "org.spongepowered", ArtifactID: "spongeapi", Version: "8.0.0"},
					},
				}, nil)

				env.OnWorkflow(workflow.VersionBatchIndexWorkflow, mock.Anything, mock.Anything).
					Return(1, nil)

				env.OnWorkflow(workflow.VersionOrderingWorkflow, mock.Anything, mock.Anything).
					Return(&workflow.VersionOrderingOutput{VersionsOrdered: 2}, nil)

				env.OnWorkflow(workflow.CommitEnrichmentWorkflow, mock.Anything, mock.Anything).
					Return(&workflow.CommitEnrichmentOutput{}, nil)
			},
			wantCount: 1,
		},
		{
			name: "fetch error propagates",
			input: workflow.VersionSyncInput{
				GroupID:    "org.spongepowered",
				ArtifactID: "spongeapi",
			},
			mockSetup: func(env *testsuite.TestWorkflowEnvironment) {
				env.OnActivity(
					activities.FetchVersions,
					mock.Anything,
					mock.Anything,
				).Return(nil, errors.New("connection refused"))
			},
			wantErr: true,
		},
		{
			name: "store error propagates",
			input: workflow.VersionSyncInput{
				GroupID:    "org.spongepowered",
				ArtifactID: "spongeapi",
			},
			mockSetup: func(env *testsuite.TestWorkflowEnvironment) {
				env.OnActivity(
					activities.FetchVersions,
					mock.Anything,
					mock.Anything,
				).Return(&activity.FetchVersionsOutput{
					Versions: []domain.VersionInfo{
						{GroupID: "org.spongepowered", ArtifactID: "spongeapi", Version: "8.0.0"},
					},
				}, nil)

				env.OnActivity(
					activities.StoreNewVersions,
					mock.Anything,
					mock.Anything,
				).Return(nil, errors.New("db error"))
			},
			wantErr: true,
		},
		{
			name: "no versions found skips store",
			input: workflow.VersionSyncInput{
				GroupID:    "org.nonexistent",
				ArtifactID: "nothing",
			},
			mockSetup: func(env *testsuite.TestWorkflowEnvironment) {
				env.OnActivity(
					activities.FetchVersions,
					mock.Anything,
					mock.Anything,
				).Return(&activity.FetchVersionsOutput{
					Versions: []domain.VersionInfo{},
				}, nil)
			},
			wantCount: 0,
		},
		{
			name: "no new versions still triggers ordering",
			input: workflow.VersionSyncInput{
				GroupID:    "org.spongepowered",
				ArtifactID: "spongeapi",
			},
			mockSetup: func(env *testsuite.TestWorkflowEnvironment) {
				env.OnActivity(activities.FetchVersions, mock.Anything, mock.Anything).
					Return(&activity.FetchVersionsOutput{
						Versions: []domain.VersionInfo{
							{GroupID: "org.spongepowered", ArtifactID: "spongeapi", Version: "8.0.0"},
						},
					}, nil)

				env.OnActivity(activities.StoreNewVersions, mock.Anything, mock.Anything).
					Return(&activity.StoreNewVersionsOutput{
						NewVersions: nil, // all versions already stored
					}, nil)

				// No batch indexing since no new versions, but ordering still runs.
				env.OnWorkflow(workflow.VersionOrderingWorkflow, mock.Anything, mock.Anything).
					Return(&workflow.VersionOrderingOutput{VersionsOrdered: 1}, nil)

				env.OnWorkflow(workflow.CommitEnrichmentWorkflow, mock.Anything, mock.Anything).
					Return(&workflow.CommitEnrichmentOutput{}, nil)
			},
			wantCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			suite := &testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()

			if tt.mockSetup != nil {
				tt.mockSetup(env)
			}

			env.ExecuteWorkflow(workflow.VersionSyncWorkflow, tt.input)

			if !env.IsWorkflowCompleted() {
				t.Fatal("workflow did not complete")
			}

			if tt.wantErr {
				if env.GetWorkflowError() == nil {
					t.Fatal("expected workflow error, got nil")
				}
				return
			}

			if err := env.GetWorkflowError(); err != nil {
				t.Fatalf("unexpected workflow error: %v", err)
			}

			var result workflow.VersionSyncOutput
			if err := env.GetWorkflowResult(&result); err != nil {
				t.Fatalf("failed to get workflow result: %v", err)
			}

			if result.NewVersionsStored != tt.wantCount {
				t.Errorf("expected %d new versions stored, got %d", tt.wantCount, result.NewVersionsStored)
			}
		})
	}
}

// TestVersionSyncWorkflowPropagatesSource verifies the workflow passes its
// input Source to the FetchVersions activity verbatim — including the
// metadata source the fast schedule will request. Regression guard against
// dropping the field during future refactors.
func TestVersionSyncWorkflowPropagatesSource(t *testing.T) {
	t.Parallel()

	var activities *activity.VersionSyncActivities

	suite := &testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()

	env.OnActivity(
		activities.FetchVersions,
		mock.Anything,
		activity.FetchVersionsInput{
			GroupID:    "org.spongepowered",
			ArtifactID: "spongeapi",
			Source:     activity.VersionSourceMetadata,
		},
	).Return(&activity.FetchVersionsOutput{}, nil)

	env.ExecuteWorkflow(workflow.VersionSyncWorkflow, workflow.VersionSyncInput{
		GroupID:    "org.spongepowered",
		ArtifactID: "spongeapi",
		Source:     activity.VersionSourceMetadata,
	})

	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestVersionSyncWorkflowChildIDs pins the IDs of the child workflows. They are
// what an operator reads in the Temporal UI, and a run that is in flight across
// a deploy replays the IDs in its history, so a change here needs a
// workflow.GetVersion branch like the one these cases cover.
func TestVersionSyncWorkflowChildIDs(t *testing.T) {
	t.Parallel()

	var activities *activity.VersionSyncActivities
	versions := []domain.VersionInfo{{GroupID: "org.spongepowered", ArtifactID: "spongeapi", Version: "8.0.0"}}

	// The test environment's run ID is default-test-run-id, whose last group
	// is "id".
	const scheduled = "version-sync-fast/org.spongepowered:spongeapi-2026-12-18T19:00:00Z"
	tests := []struct {
		name       string
		workflowID string
		version    sdkworkflow.Version
		want       map[string]string
	}{
		{
			name:       "children hang off the run's workflow ID",
			workflowID: scheduled,
			version:    1,
			want: map[string]string{
				"VersionBatchIndexWorkflow": scheduled + "/id/batch-index",
				"VersionOrderingWorkflow":   scheduled + "/id/ordering",
				"CommitEnrichmentWorkflow":  scheduled + "/id/commit-enrichment",
			},
		},
		{
			name:       "run started before the readable IDs keeps the old ones",
			workflowID: "3b70ba6e-c287-4dba-94a1-ba6457684f00-2026-12-18T18:57:26Z",
			version:    sdkworkflow.DefaultVersion,
			want: map[string]string{
				"VersionBatchIndexWorkflow": "version-batch-index-org.spongepowered-spongeapi-default-test-run-id",
				"VersionOrderingWorkflow":   "version-ordering-org.spongepowered-spongeapi-default-test-run-id",
				"CommitEnrichmentWorkflow":  "commit-enrichment-org.spongepowered-spongeapi-default-test-run-id",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			suite := &testsuite.WorkflowTestSuite{}
			env := suite.NewTestWorkflowEnvironment()
			env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: tt.workflowID})
			env.OnGetVersion("readable-child-ids", sdkworkflow.DefaultVersion, sdkworkflow.Version(1)).
				Return(tt.version)

			env.OnActivity(activities.FetchVersions, mock.Anything, mock.Anything).
				Return(&activity.FetchVersionsOutput{Versions: versions}, nil)
			env.OnActivity(activities.StoreNewVersions, mock.Anything, mock.Anything).
				Return(&activity.StoreNewVersionsOutput{NewVersions: versions}, nil)
			env.OnWorkflow(workflow.VersionBatchIndexWorkflow, mock.Anything, mock.Anything).
				Return(1, nil)
			env.OnWorkflow(workflow.VersionOrderingWorkflow, mock.Anything, mock.Anything).
				Return(&workflow.VersionOrderingOutput{VersionsOrdered: 1}, nil)
			env.OnWorkflow(workflow.CommitEnrichmentWorkflow, mock.Anything, mock.Anything).
				Return(&workflow.CommitEnrichmentOutput{}, nil)

			got := make(map[string]string)
			env.SetOnChildWorkflowStartedListener(
				func(info *sdkworkflow.Info, _ sdkworkflow.Context, _ converter.EncodedValues) {
					got[info.WorkflowType.Name] = info.WorkflowExecution.ID
				},
			)

			env.ExecuteWorkflow(workflow.VersionSyncWorkflow, workflow.VersionSyncInput{
				GroupID:    "org.spongepowered",
				ArtifactID: "spongeapi",
			})

			if err := env.GetWorkflowError(); err != nil {
				t.Fatalf("unexpected workflow error: %v", err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("child workflow IDs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
