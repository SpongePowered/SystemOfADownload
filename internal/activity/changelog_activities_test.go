package activity_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/temporal"

	"github.com/spongepowered/systemofadownload/internal/activity"
	"github.com/spongepowered/systemofadownload/internal/db"
	"github.com/spongepowered/systemofadownload/internal/domain"
	"github.com/spongepowered/systemofadownload/internal/repository"
	repomocks "github.com/spongepowered/systemofadownload/internal/repository/mocks"
)

func TestFetchVersionsForEnrichment(t *testing.T) {
	t.Parallel()

	commitJSON := func(sha, repo string) []byte {
		data, _ := json.Marshal(domain.CommitInfo{Sha: sha, Repository: repo})
		return data
	}

	tests := []struct {
		name      string
		input     activity.FetchVersionsForEnrichmentInput
		mockSetup func(t *testing.T, m *repomocks.MockRepository)
		want      *activity.FetchVersionsForEnrichmentOutput
		wantErr   bool
	}{
		{
			name:  "returns versions needing enrichment with git repos",
			input: activity.FetchVersionsForEnrichmentInput{GroupID: "org.spongepowered", ArtifactID: "spongevanilla"},
			mockSetup: func(t *testing.T, m *repomocks.MockRepository) {
				m.EXPECT().GetArtifactByGroupAndId(t.Context(), db.GetArtifactByGroupAndIdParams{
					GroupID: "org.spongepowered", ArtifactID: "spongevanilla",
				}).Return(db.Artifact{
					ID:              1,
					GitRepositories: []byte(`["https://github.com/SpongePowered/SpongeVanilla"]`),
				}, nil)

				m.EXPECT().ListVersionsNeedingEnrichment(t.Context(), db.ListVersionsNeedingEnrichmentParams{
					GroupID: "org.spongepowered", ArtifactID: "spongevanilla",
				}).Return([]db.ArtifactVersion{
					{ID: 10, ArtifactID: 1, Version: "1.12.2-7.4.7", SortOrder: 100, CommitBody: commitJSON("abc123", "")},
					{ID: 11, ArtifactID: 1, Version: "1.12.2-7.4.6", SortOrder: 99, CommitBody: commitJSON("def456", "")},
				}, nil)
			},
			want: &activity.FetchVersionsForEnrichmentOutput{
				GitRepositories: []string{"https://github.com/SpongePowered/SpongeVanilla"},
				Versions: []activity.VersionForEnrichment{
					{ID: 10, ArtifactID: 1, Version: "1.12.2-7.4.7", SortOrder: 100, CommitSha: "abc123"},
					{ID: 11, ArtifactID: 1, Version: "1.12.2-7.4.6", SortOrder: 99, CommitSha: "def456"},
				},
			},
		},
		{
			name:  "skips versions with empty SHA",
			input: activity.FetchVersionsForEnrichmentInput{GroupID: "org.spongepowered", ArtifactID: "spongevanilla"},
			mockSetup: func(t *testing.T, m *repomocks.MockRepository) {
				m.EXPECT().GetArtifactByGroupAndId(t.Context(), db.GetArtifactByGroupAndIdParams{
					GroupID: "org.spongepowered", ArtifactID: "spongevanilla",
				}).Return(db.Artifact{ID: 1, GitRepositories: []byte(`[]`)}, nil)

				m.EXPECT().ListVersionsNeedingEnrichment(t.Context(), db.ListVersionsNeedingEnrichmentParams{
					GroupID: "org.spongepowered", ArtifactID: "spongevanilla",
				}).Return([]db.ArtifactVersion{
					{ID: 10, ArtifactID: 1, Version: "1.12.2-7.4.7", SortOrder: 100, CommitBody: commitJSON("", "")},
				}, nil)
			},
			want: &activity.FetchVersionsForEnrichmentOutput{
				GitRepositories: []string{},
				Versions:        []activity.VersionForEnrichment{},
			},
		},
		{
			name:  "artifact not found propagates error",
			input: activity.FetchVersionsForEnrichmentInput{GroupID: "org.spongepowered", ArtifactID: "nonexistent"},
			mockSetup: func(t *testing.T, m *repomocks.MockRepository) {
				m.EXPECT().GetArtifactByGroupAndId(t.Context(), db.GetArtifactByGroupAndIdParams{
					GroupID: "org.spongepowered", ArtifactID: "nonexistent",
				}).Return(db.Artifact{}, pgx.ErrNoRows)
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mockRepo := repomocks.NewMockRepository(t)
			if tt.mockSetup != nil {
				tt.mockSetup(t, mockRepo)
			}

			acts := &activity.ChangelogActivities{Repo: mockRepo}
			got, err := acts.FetchVersionsForEnrichment(t.Context(), tt.input)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestGetPreviousVersionCommit(t *testing.T) {
	t.Parallel()

	untrusted := []domain.IssueReference{{Raw: "#1", Repo: "SpongePowered/Sponge", Number: 1, Kind: "issue", Title: "untrusted"}}
	enrichedJSON, _ := json.Marshal(domain.CommitInfo{
		Sha: "abc123", Repository: "https://github.com/SpongePowered/SpongeVanilla",
		EnrichedAt: "2026-03-22T12:00:00Z",
		References: untrusted,
		Submodules: []domain.SubmoduleCommit{{Repository: "https://github.com/SpongePowered/SpongeAPI.git", Sha: "sub", References: untrusted}},
		Changelog:  &domain.Changelog{Commits: []domain.CommitSummary{{Sha: "abc123", References: untrusted}}},
	})

	tests := []struct {
		name      string
		input     activity.GetPreviousVersionCommitInput
		mockSetup func(t *testing.T, m *repomocks.MockRepository)
		wantFound bool
		wantSha   string
		wantErr   string
		// wantNonRetryable is only checked when wantErr is set.
		wantNonRetryable bool
	}{
		{
			name:  "returns previous version",
			input: activity.GetPreviousVersionCommitInput{VersionID: 10},
			mockSetup: func(t *testing.T, m *repomocks.MockRepository) {
				m.EXPECT().GetPreviousVersion(t.Context(), int64(10)).Return(db.ArtifactVersion{
					ID: 9, Version: "1.12.2-7.4.6", CommitBody: enrichedJSON,
				}, nil)
			},
			wantFound: true,
			wantSha:   "abc123",
		},
		{
			name:  "no previous version returns not found",
			input: activity.GetPreviousVersionCommitInput{VersionID: 10},
			mockSetup: func(t *testing.T, m *repomocks.MockRepository) {
				m.EXPECT().GetPreviousVersion(t.Context(), int64(10)).Return(db.ArtifactVersion{}, pgx.ErrNoRows)
			},
			wantFound: false,
		},
		{
			// What a task scheduled with the old {ArtifactID, SortOrder} input
			// decodes to. The repository must not be asked.
			name:             "zero version ID is a non-retryable error",
			input:            activity.GetPreviousVersionCommitInput{},
			wantErr:          "version ID 0",
			wantNonRetryable: true,
		},
		{
			name:             "negative version ID is a non-retryable error",
			input:            activity.GetPreviousVersionCommitInput{VersionID: -4},
			wantErr:          "version ID -4",
			wantNonRetryable: true,
		},
		{
			name:  "database error is returned for retry",
			input: activity.GetPreviousVersionCommitInput{VersionID: 10},
			mockSetup: func(t *testing.T, m *repomocks.MockRepository) {
				m.EXPECT().GetPreviousVersion(t.Context(), int64(10)).
					Return(db.ArtifactVersion{}, errors.New("connection refused"))
			},
			wantErr: "connection refused",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mockRepo := repomocks.NewMockRepository(t)
			if tt.mockSetup != nil {
				tt.mockSetup(t, mockRepo)
			}

			acts := &activity.ChangelogActivities{Repo: mockRepo}
			got, err := acts.GetPreviousVersionCommit(t.Context(), tt.input)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one containing %q (result %+v)", err, tt.wantErr, got)
				}
				var appErr *temporal.ApplicationError
				nonRetryable := errors.As(err, &appErr) && appErr.NonRetryable()
				if nonRetryable != tt.wantNonRetryable {
					t.Errorf("non-retryable = %v, want %v", nonRetryable, tt.wantNonRetryable)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got.Found != tt.wantFound {
				t.Errorf("Found: want %v, got %v", tt.wantFound, got.Found)
			}
			if tt.wantFound && got.CommitInfo.Sha != tt.wantSha {
				t.Errorf("SHA: want %s, got %s", tt.wantSha, got.CommitInfo.Sha)
			}
			if tt.wantFound {
				// The result is recorded in workflow history: no changelog
				// bulk, no GitHub-supplied titles, but the submodule SHAs the
				// callers diff against must survive.
				info := got.CommitInfo
				if info.Changelog != nil || info.References != nil {
					t.Errorf("changelog or references leaked into the activity result: %+v", info)
				}
				if len(info.Submodules) != 1 || info.Submodules[0].Sha != "sub" || info.Submodules[0].References != nil {
					t.Errorf("Submodules = %+v, want the SHA kept and references stripped", info.Submodules)
				}
			}
		})
	}
}

func TestCheckPreviousVersionEnriched(t *testing.T) {
	t.Parallel()

	mockRepo := repomocks.NewMockRepository(t)
	mockRepo.EXPECT().IsVersionEnriched(t.Context(), int64(10)).Return(true, nil)
	mockRepo.EXPECT().IsVersionEnriched(t.Context(), int64(11)).Return(false, nil)

	acts := &activity.ChangelogActivities{Repo: mockRepo}

	enriched, err := acts.CheckPreviousVersionEnriched(t.Context(), activity.CheckPreviousVersionEnrichedInput{VersionID: 10})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !enriched {
		t.Error("expected enriched=true for version 10")
	}

	enriched, err = acts.CheckPreviousVersionEnriched(t.Context(), activity.CheckPreviousVersionEnrichedInput{VersionID: 11})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if enriched {
		t.Error("expected enriched=false for version 11")
	}
}

func TestStoreChangelogLocksVersionBeforeMerge(t *testing.T) {
	t.Parallel()

	repo := repomocks.NewMockRepository(t)
	tx := repomocks.NewMockTx(t)
	repo.EXPECT().WithTx(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, fn func(repository.Tx) error) error {
			return fn(tx)
		},
	)
	tx.EXPECT().GetArtifactVersionForUpdate(mock.Anything, int64(10)).
		Return(db.ArtifactVersion{
			ID: 10,
			CommitBody: []byte(`{"sha":"abc","enrichedAt":"2026-07-27T00:00:00Z",` +
				`"authorResolution":{"at":"2026-07-27T01:00:00Z","unresolved":0,"schema":1},` +
				`"issueResolution":{"at":"2026-07-27T01:00:00Z","schema":1,"references":2}}`),
		}, nil)
	tx.EXPECT().UpdateArtifactVersionCommitBody(mock.Anything, mock.MatchedBy(
		func(params db.UpdateArtifactVersionCommitBodyParams) bool {
			var info domain.CommitInfo
			// Both resolvers must revisit a version whose changelog changed.
			return json.Unmarshal(params.CommitBody, &info) == nil &&
				info.AuthorResolution == nil &&
				info.IssueResolution == nil
		},
	)).Return(nil)

	activities := &activity.ChangelogActivities{Repo: repo}
	err := activities.StoreChangelog(t.Context(), activity.StoreChangelogInput{
		VersionID: 10,
		Changelog: domain.Changelog{
			PreviousVersion: "def",
		},
	})
	if err != nil {
		t.Fatalf("StoreChangelog() error = %v", err)
	}
}
