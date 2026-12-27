package repository_test

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spongepowered/systemofadownload/internal/db"
	"github.com/spongepowered/systemofadownload/internal/domain"
	"github.com/spongepowered/systemofadownload/internal/repository"
	"github.com/spongepowered/systemofadownload/internal/testutil"
)

// The activity tests answer these queries from Go fakes. Here the SQL itself
// runs against Postgres.

func TestIntegration_GetGitHubIssueCacheBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	t.Parallel()

	pool := testutil.NewPool(t)
	repo := repository.NewRepository(pool)
	_, err := pool.Exec(t.Context(), `
INSERT INTO github_issue_cache (ref_key, kind, title, suppressed, expires_at) VALUES
    ('o/r#1', 'issue', 'Hit', false, NULL),
    ('o/r#2', NULL, NULL, false, NOW() + INTERVAL '1 hour'),
    ('o/r#3', NULL, NULL, false, NOW() - INTERVAL '1 second'),
    ('o/r#4', 'issue', 'Taken down', true, NOW() - INTERVAL '1 hour'),
    ('o/r#5', 'issue', 'Taken down', true, NULL)`)
	if err != nil {
		t.Fatalf("seeding the cache: %v", err)
	}

	tests := []struct {
		name string
		keys []string
		// want maps every returned key to its suppressed flag.
		want map[string]bool
	}{
		{name: "hit that never expires", keys: []string{"o/r#1"}, want: map[string]bool{"o/r#1": false}},
		{name: "miss that has not expired", keys: []string{"o/r#2"}, want: map[string]bool{"o/r#2": false}},
		{name: "expired miss is left out", keys: []string{"o/r#3"}},
		{
			name: "suppressed row is returned after it expired",
			keys: []string{"o/r#4"},
			want: map[string]bool{"o/r#4": true},
		},
		{name: "suppressed row that never expires", keys: []string{"o/r#5"}, want: map[string]bool{"o/r#5": true}},
		{
			name: "only the keys asked for, and unknown keys are no rows",
			keys: []string{"o/r#1", "o/r#3", "o/r#4", "o/r#9"},
			want: map[string]bool{"o/r#1": false, "o/r#4": true},
		},
		{name: "keys match as stored, in lower case", keys: []string{"O/R#1"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rows, err := repo.GetGitHubIssueCacheBatch(t.Context(), tt.keys)
			if err != nil {
				t.Fatal(err)
			}
			got := make(map[string]bool, len(rows))
			for i := range rows {
				got[rows[i].RefKey] = rows[i].Suppressed
			}
			if diff := cmp.Diff(tt.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("returned keys and suppressed flags mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIntegration_UpsertGitHubIssueCache(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	t.Parallel()

	pool := testutil.NewPool(t)
	repo := repository.NewRepository(pool)
	_, err := pool.Exec(t.Context(), `
INSERT INTO github_issue_cache (ref_key, kind, title, suppressed, expires_at) VALUES
    ('owner/repo#2', NULL, NULL, false, NOW() + INTERVAL '1 day'),
    ('owner/repo#3', 'issue', 'Old title', true, NULL),
    ('owner/repo#4', 'issue', 'Old title', false, NULL)`)
	if err != nil {
		t.Fatalf("seeding the cache: %v", err)
	}

	created := pgtype.Timestamptz{Time: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}
	nextHour := pgtype.Timestamptz{Time: time.Now().Add(time.Hour).Truncate(time.Second), Valid: true}

	tests := []struct {
		name   string
		params db.UpsertGitHubIssueCacheParams
		// wantSuppressed is what the upsert must report.
		wantSuppressed bool
		// want is the stored row afterwards.
		want db.GithubIssueCache
	}{
		{
			name: "insert stores the key in lower case",
			params: db.UpsertGitHubIssueCacheParams{
				RefKey: "Owner/Repo#1", Kind: new("pull"), Title: new("New"), IssueCreatedAt: created,
			},
			want: db.GithubIssueCache{
				RefKey: "owner/repo#1", Kind: new("pull"), Title: new("New"), IssueCreatedAt: created,
			},
		},
		{
			name: "hit replaces a miss and clears its expiry",
			params: db.UpsertGitHubIssueCacheParams{
				RefKey: "owner/repo#2", Kind: new("issue"), Title: new("Found"), IssueCreatedAt: created,
			},
			want: db.GithubIssueCache{
				RefKey: "owner/repo#2", Kind: new("issue"), Title: new("Found"), IssueCreatedAt: created,
			},
		},
		{
			name: "takedown survives the upsert and is reported",
			params: db.UpsertGitHubIssueCacheParams{
				RefKey: "owner/repo#3", Kind: new("issue"), Title: new("New title"), IssueCreatedAt: created,
			},
			wantSuppressed: true,
			want: db.GithubIssueCache{
				RefKey: "owner/repo#3", Kind: new("issue"), Title: new("New title"), IssueCreatedAt: created,
				Suppressed: true,
			},
		},
		{
			name:   "mixed-case key turns the lower-case row into an expiring miss",
			params: db.UpsertGitHubIssueCacheParams{RefKey: "OWNER/Repo#4", ExpiresAt: nextHour},
			want:   db.GithubIssueCache{RefKey: "owner/repo#4", ExpiresAt: nextHour},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var suppressed bool
			err := repo.WithTx(t.Context(), func(tx repository.Tx) error {
				var err error
				suppressed, err = tx.UpsertGitHubIssueCache(t.Context(), tt.params)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if suppressed != tt.wantSuppressed {
				t.Errorf("UpsertGitHubIssueCache() reported suppressed = %v, want %v", suppressed, tt.wantSuppressed)
			}

			rows, err := repo.GetGitHubIssueCacheBatch(t.Context(), []string{tt.want.RefKey})
			if err != nil {
				t.Fatal(err)
			}
			ignoreUpdatedAt := cmpopts.IgnoreFields(db.GithubIssueCache{}, "UpdatedAt")
			if diff := cmp.Diff([]db.GithubIssueCache{tt.want}, rows, ignoreUpdatedAt); diff != "" {
				t.Errorf("stored rows mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIntegration_ListVersionsNeedingResolution(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	t.Parallel()

	const enrichedAt = "2026-12-01T00:00:00Z"
	// Oldest first; the bodies are written the way the activities write them.
	versions := []struct {
		name string
		info *domain.CommitInfo
	}{
		{name: "no commit body"},
		{name: "not enriched", info: &domain.CommitInfo{Sha: "a"}},
		{name: "unmarked", info: &domain.CommitInfo{EnrichedAt: enrichedAt}},
		{name: "both at schema 0", info: &domain.CommitInfo{
			EnrichedAt:       enrichedAt,
			AuthorResolution: &domain.AuthorResolution{At: enrichedAt},
			IssueResolution:  &domain.IssueResolution{At: enrichedAt},
		}},
		{name: "authors current", info: &domain.CommitInfo{
			EnrichedAt:       enrichedAt,
			AuthorResolution: &domain.AuthorResolution{Schema: domain.AuthorResolutionSchema},
		}},
		{name: "issues current", info: &domain.CommitInfo{
			EnrichedAt:      enrichedAt,
			IssueResolution: &domain.IssueResolution{Schema: domain.IssueResolutionSchema},
		}},
		{name: "both newer than current", info: &domain.CommitInfo{
			EnrichedAt:       enrichedAt,
			AuthorResolution: &domain.AuthorResolution{Schema: domain.AuthorResolutionSchema + 1},
			IssueResolution:  &domain.IssueResolution{Schema: domain.IssueResolutionSchema + 1},
		}},
		{name: "unmarked, newest", info: &domain.CommitInfo{EnrichedAt: enrichedAt}},
	}

	repo := repository.NewRepository(testutil.NewPool(t))
	ids := make(map[string]int64, len(versions))
	names := make(map[int64]string, len(versions))
	err := repo.WithTx(t.Context(), func(tx repository.Tx) error {
		if _, err := tx.CreateGroup(t.Context(), db.CreateGroupParams{MavenID: "g", Name: "g"}); err != nil {
			return err
		}
		artifact, err := tx.CreateArtifact(t.Context(), db.CreateArtifactParams{
			GroupID: "g", ArtifactID: "a", Name: "a", GitRepositories: []byte("[]"),
		})
		if err != nil {
			return err
		}
		for i, version := range versions {
			var body []byte
			if version.info != nil {
				if body, err = json.Marshal(version.info); err != nil {
					return err
				}
			}
			row, err := tx.CreateArtifactVersion(t.Context(), db.CreateArtifactVersionParams{
				ArtifactID: artifact.ID, Version: strconv.Itoa(i), CommitBody: body,
			})
			if err != nil {
				return err
			}
			ids[version.name] = row.ID
			names[row.ID] = version.name
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seeding versions: %v", err)
	}

	listAuthors := func(before *int64, pageSize int32) ([]int64, error) {
		return repo.ListVersionsNeedingGitHubAuthorResolution(
			t.Context(),
			db.ListVersionsNeedingGitHubAuthorResolutionParams{BeforeID: before, PageSize: pageSize},
		)
	}
	listIssues := func(before *int64, pageSize int32) ([]int64, error) {
		return repo.ListVersionsNeedingIssueResolution(
			t.Context(),
			db.ListVersionsNeedingIssueResolutionParams{BeforeID: before, PageSize: pageSize},
		)
	}

	tests := []struct {
		name string
		list func(before *int64, pageSize int32) ([]int64, error)
		// before names the version whose ID is the keyset cursor; empty for none.
		before   string
		pageSize int32
		want     []string
	}{
		{
			name:     "authors: unresolved versions, newest first",
			list:     listAuthors,
			pageSize: 10,
			want:     []string{"unmarked, newest", "issues current", "both at schema 0", "unmarked"},
		},
		{
			name:     "authors: page size bounds the page",
			list:     listAuthors,
			pageSize: 2,
			want:     []string{"unmarked, newest", "issues current"},
		},
		{
			name:     "authors: next page starts below before_id",
			list:     listAuthors,
			before:   "issues current",
			pageSize: 10,
			want:     []string{"both at schema 0", "unmarked"},
		},
		{name: "authors: nothing below the oldest", list: listAuthors, before: "unmarked", pageSize: 10},
		{
			name:     "issues: unresolved versions, newest first",
			list:     listIssues,
			pageSize: 10,
			want:     []string{"unmarked, newest", "authors current", "both at schema 0", "unmarked"},
		},
		{
			name:     "issues: page size bounds the page",
			list:     listIssues,
			pageSize: 2,
			want:     []string{"unmarked, newest", "authors current"},
		},
		{
			name:     "issues: next page starts below before_id",
			list:     listIssues,
			before:   "authors current",
			pageSize: 10,
			want:     []string{"both at schema 0", "unmarked"},
		},
		{name: "issues: nothing below the oldest", list: listIssues, before: "unmarked", pageSize: 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var before *int64
			if tt.before != "" {
				before = new(ids[tt.before])
			}
			page, err := tt.list(before, tt.pageSize)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(page))
			for i, id := range page {
				got[i] = names[id]
			}
			if diff := cmp.Diff(tt.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("listed versions mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
