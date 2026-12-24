package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/mock"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	temporalmocks "go.temporal.io/sdk/mocks"
	"go.temporal.io/sdk/temporal"

	"github.com/spongepowered/systemofadownload/api"
	"github.com/spongepowered/systemofadownload/internal/app"
	"github.com/spongepowered/systemofadownload/internal/db"
	httpapimocks "github.com/spongepowered/systemofadownload/internal/httpapi/mocks"
	repomocks "github.com/spongepowered/systemofadownload/internal/repository/mocks"
)

// TestScheduleWorkflowIDs pins the schedule IDs and the workflow IDs their
// actions start. Temporal appends the scheduled time to the latter, so these
// are the prefixes an operator reads in the workflow list.
func TestScheduleWorkflowIDs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		options        client.ScheduleOptions
		wantScheduleID string
		wantWorkflowID string
	}{
		{
			name:           "fast version sync",
			options:        NewFastVersionSyncScheduleOptions("org.spongepowered", "spongevanilla"),
			wantScheduleID: "version-sync-fast-org.spongepowered-spongevanilla",
			wantWorkflowID: "version-sync-fast/org.spongepowered:spongevanilla",
		},
		{
			name:           "full version sync",
			options:        NewFullVersionSyncScheduleOptions("org.spongepowered", "spongevanilla"),
			wantScheduleID: "version-sync-full-org.spongepowered-spongevanilla",
			wantWorkflowID: "version-sync-full/org.spongepowered:spongevanilla",
		},
		{
			name:           "artifact ID with a dash stays unambiguous",
			options:        NewFastVersionSyncScheduleOptions("com.example", "my-lib"),
			wantScheduleID: "version-sync-fast-com.example-my-lib",
			wantWorkflowID: "version-sync-fast/com.example:my-lib",
		},
		{
			name:           "GitHub author resolution",
			options:        NewGitHubAuthorResolutionScheduleOptions(),
			wantScheduleID: "github-author-resolution",
			wantWorkflowID: "github-author-resolution",
		},
		{
			name:           "GitHub issue references",
			options:        NewGitHubIssueReferenceScheduleOptions(),
			wantScheduleID: "github-issue-reference-resolution",
			wantWorkflowID: "github-issue-reference-resolution",
		},
	}

	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if tt.options.ID != tt.wantScheduleID {
				t.Errorf("schedule ID = %q, want %q", tt.options.ID, tt.wantScheduleID)
			}
			action, ok := tt.options.Action.(*client.ScheduleWorkflowAction)
			if !ok {
				t.Fatalf("Action = %T, want *client.ScheduleWorkflowAction", tt.options.Action)
			}
			if action.ID != tt.wantWorkflowID {
				t.Errorf("action workflow ID = %q, want %q", action.ID, tt.wantWorkflowID)
			}
		})
	}
}

// describedSchedule is an existing schedule as ScheduleHandle.Update hands it
// to DoUpdate. Spec, policy and state differ from the options in code on
// purpose: EnsureSchedule must send an operator's edits back untouched.
func describedSchedule(workflowID string) client.ScheduleDescription {
	return client.ScheduleDescription{
		Schedule: client.Schedule{
			Action: &client.ScheduleWorkflowAction{
				ID:                       workflowID,
				Workflow:                 "VersionSyncWorkflow",
				Args:                     []any{"encoded input"},
				TaskQueue:                "version-sync",
				WorkflowExecutionTimeout: 45 * time.Minute,
			},
			Spec:   &client.ScheduleSpec{Intervals: []client.ScheduleIntervalSpec{{Every: 5 * time.Minute}}},
			Policy: &client.SchedulePolicies{Overlap: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP},
			State:  &client.ScheduleState{Paused: true, Note: "paused by an operator"},
		},
	}
}

func TestEnsureSchedule(t *testing.T) {
	t.Parallel()

	const (
		scheduleID  = "version-sync-fast-org.spongepowered-spongevanilla"
		workflowID  = "version-sync-fast/org.spongepowered:spongevanilla"
		generatedID = "3b70ba6e-c287-4dba-94a1-ba6457684f00"
	)
	errUnavailable := errors.New("temporal unavailable")

	tests := []struct {
		name string
		// createErr is what ScheduleClient.Create returns.
		createErr error
		// existingWorkflowID is the action workflow ID of the schedule that
		// already exists; only read when createErr says it does.
		existingWorkflowID string
		updateErr          error
		want               ScheduleChange
		// wantUpdatedTo is the action workflow ID of the schedule sent back to
		// Temporal, empty when no update is sent.
		wantUpdatedTo string
		wantErr       error
	}{
		{
			name: "missing schedule is created",
			want: ScheduleCreated,
		},
		{
			name:               "existing schedule with another workflow ID is updated",
			createErr:          temporal.ErrScheduleAlreadyRunning,
			existingWorkflowID: generatedID,
			want:               ScheduleRenamed,
			wantUpdatedTo:      workflowID,
		},
		{
			name:               "existing schedule with the same workflow ID is untouched",
			createErr:          temporal.ErrScheduleAlreadyRunning,
			existingWorkflowID: workflowID,
			want:               ScheduleUnchanged,
		},
		{
			name:      "create failure is returned",
			createErr: errUnavailable,
			wantErr:   errUnavailable,
		},
		{
			name:               "update failure is returned",
			createErr:          temporal.ErrScheduleAlreadyRunning,
			existingWorkflowID: generatedID,
			updateErr:          errUnavailable,
			wantUpdatedTo:      workflowID,
			wantErr:            errUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			options := NewFastVersionSyncScheduleOptions("org.spongepowered", "spongevanilla")
			schedules := &temporalmocks.ScheduleClient{}
			handle := &temporalmocks.ScheduleHandle{}
			schedules.On("Create", mock.Anything, options).Return(handle, tt.createErr).Once()

			var gotUpdate *client.Schedule
			if errors.Is(tt.createErr, temporal.ErrScheduleAlreadyRunning) {
				schedules.On("GetHandle", mock.Anything, scheduleID).Return(handle).Once()
				// Mirrors the SDK: Update describes the schedule, hands it to
				// DoUpdate and sends nothing when that asks to skip.
				handle.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
					update, err := args.Get(1).(client.ScheduleUpdateOptions).DoUpdate(
						client.ScheduleUpdateInput{Description: describedSchedule(tt.existingWorkflowID)},
					)
					if errors.Is(err, temporal.ErrSkipScheduleUpdate) {
						return
					}
					if err != nil {
						t.Errorf("DoUpdate returned unexpected error: %v", err)
						return
					}
					gotUpdate = update.Schedule
				}).Return(tt.updateErr).Once()
			}

			got, err := EnsureSchedule(context.Background(), schedules, options)

			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("EnsureSchedule error = %v, want %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("EnsureSchedule = %q, want %q", got, tt.want)
			}
			var wantUpdate *client.Schedule
			if tt.wantUpdatedTo != "" {
				want := describedSchedule(tt.wantUpdatedTo).Schedule
				wantUpdate = &want
			}
			ignoreSearchAttributes := cmpopts.IgnoreFields(client.ScheduleWorkflowAction{}, "TypedSearchAttributes")
			if diff := cmp.Diff(wantUpdate, gotUpdate, ignoreSearchAttributes); diff != "" {
				t.Errorf("schedule sent to Temporal mismatch (-want +got):\n%s", diff)
			}
			schedules.AssertExpectations(t)
			handle.AssertExpectations(t)
		})
	}
}

func TestEnsureVersionSyncSchedules(t *testing.T) {
	t.Parallel()

	errUnavailable := errors.New("temporal unavailable")
	bothArtifacts := map[string]string{
		"version-sync-fast-org.spongepowered-spongeapi":   "version-sync-fast/org.spongepowered:spongeapi",
		"version-sync-full-org.spongepowered-spongeapi":   "version-sync-full/org.spongepowered:spongeapi",
		"version-sync-fast-org.spongepowered-spongeforge": "version-sync-fast/org.spongepowered:spongeforge",
		"version-sync-full-org.spongepowered-spongeforge": "version-sync-full/org.spongepowered:spongeforge",
	}

	tests := []struct {
		name string
		// artifacts maps each registered group to its artifact IDs.
		artifacts map[string][]string
		// createErrs maps a schedule ID to the error its Create returns.
		createErrs map[string]error
		// want maps every schedule ID passed to Create to its action
		// workflow ID.
		want map[string]string
	}{
		{
			name:      "no artifacts ensures nothing",
			artifacts: map[string][]string{"org.spongepowered": nil},
			want:      map[string]string{},
		},
		{
			name:      "both schedules of every artifact are ensured",
			artifacts: map[string][]string{"org.spongepowered": {"spongeapi", "spongeforge"}},
			want:      bothArtifacts,
		},
		{
			name:      "a failing schedule does not stop the rest",
			artifacts: map[string][]string{"org.spongepowered": {"spongeapi", "spongeforge"}},
			createErrs: map[string]error{
				"version-sync-fast-org.spongepowered-spongeapi": errUnavailable,
			},
			want: bothArtifacts,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			repo := repomocks.NewMockRepository(t)
			var groups []db.Group
			for groupID, artifactIDs := range tt.artifacts {
				groups = append(groups, db.Group{MavenID: groupID})
				var artifacts []db.Artifact
				for _, artifactID := range artifactIDs {
					artifacts = append(artifacts, db.Artifact{GroupID: groupID, ArtifactID: artifactID})
				}
				repo.EXPECT().ListArtifactsByGroup(mock.Anything, groupID).Return(artifacts, nil)
			}
			repo.EXPECT().ListGroups(mock.Anything).Return(groups, nil)

			schedules := &temporalmocks.ScheduleClient{}
			got := make(map[string]string)
			schedules.On("Create", mock.Anything, mock.Anything).Return(
				func(_ context.Context, options client.ScheduleOptions) (client.ScheduleHandle, error) {
					action, ok := options.Action.(*client.ScheduleWorkflowAction)
					if !ok {
						t.Errorf("Action = %T, want *client.ScheduleWorkflowAction", options.Action)
						return nil, nil
					}
					got[options.ID] = action.ID
					return &temporalmocks.ScheduleHandle{}, tt.createErrs[options.ID]
				},
			)

			EnsureVersionSyncSchedules(context.Background(), app.NewService(repo), schedules)

			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("ensured schedules mismatch (-want schedule ID to workflow ID, +got):\n%s", diff)
			}
		})
	}
}

// TestPutArtifactSchemaOrderingWorkflowID pins the ID of the ordering started
// on a schema change. It must stay the same for every change to one artifact,
// because TERMINATE_EXISTING is what replaces a run still using the old schema.
func TestPutArtifactSchemaOrderingWorkflowID(t *testing.T) {
	t.Parallel()

	var schema api.VersionSchema
	err := json.Unmarshal([]byte(`{"variants": [{"name": "current", "pattern": "^(?P<api>\\d+)$",
		"segments": [{"name": "api", "parse_as": "integer"}]}]}`), &schema)
	if err != nil {
		t.Fatalf("building schema: %v", err)
	}

	tests := []struct {
		name       string
		groupID    string
		artifactID string
		want       string
	}{
		{
			name:       "group and artifact coordinate",
			groupID:    "org.spongepowered",
			artifactID: "spongevanilla",
			want:       "version-ordering/org.spongepowered:spongevanilla",
		},
		{
			name:       "artifact ID with a dash",
			groupID:    "com.example",
			artifactID: "my-lib",
			want:       "version-ordering/com.example:my-lib",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			repo := repomocks.NewMockRepository(t)
			repo.EXPECT().GetArtifactByGroupAndId(mock.Anything, mock.Anything).Return(db.Artifact{}, nil)
			repo.EXPECT().WithTx(mock.Anything, mock.Anything).Return(nil)

			workflows := httpapimocks.NewMockWorkflowStarter(t)
			var got client.StartWorkflowOptions
			workflows.EXPECT().
				ExecuteWorkflow(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Run(func(_ context.Context, options client.StartWorkflowOptions, _ any, _ ...any) {
					got = options
				}).
				Return(nil, nil)

			h := NewHandler(app.NewService(repo), workflows, nil)
			_, err := h.PutArtifactSchema(context.Background(), api.PutArtifactSchemaRequestObject{
				GroupID:    tt.groupID,
				ArtifactID: tt.artifactID,
				Body:       &schema,
			})
			if err != nil {
				t.Fatalf("PutArtifactSchema: %v", err)
			}

			if got.ID != tt.want {
				t.Errorf("workflow ID = %q, want %q", got.ID, tt.want)
			}
			if got.WorkflowIDConflictPolicy != enumspb.WORKFLOW_ID_CONFLICT_POLICY_TERMINATE_EXISTING {
				t.Errorf("conflict policy = %v, want TERMINATE_EXISTING", got.WorkflowIDConflictPolicy)
			}
		})
	}
}
