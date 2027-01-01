package activity_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/temporal"

	"github.com/spongepowered/systemofadownload/internal/activity"
	"github.com/spongepowered/systemofadownload/internal/db"
	"github.com/spongepowered/systemofadownload/internal/domain"
	"github.com/spongepowered/systemofadownload/internal/githubapi"
	"github.com/spongepowered/systemofadownload/internal/repository"
	repomocks "github.com/spongepowered/systemofadownload/internal/repository/mocks"
)

// fakeIssueClient answers issue and repository lookups from maps.
type fakeIssueClient struct {
	// issues is keyed by "owner/repo#number"; a missing key is a 404.
	issues   map[string]githubapi.IssueResult
	issueErr error
	rate     githubapi.RateLimit
	// private lists repositories the guard reports as not public.
	private   map[string]bool
	publicErr error

	issueCalls []string
	repoCalls  []string
}

func (f *fakeIssueClient) GetIssue(_ context.Context, owner, repo string, number int) (githubapi.IssueResult, error) {
	key := owner + "/" + repo + "#" + strconv.Itoa(number)
	f.issueCalls = append(f.issueCalls, key)
	if f.issueErr != nil {
		return githubapi.IssueResult{}, f.issueErr
	}
	result, ok := f.issues[key]
	if !ok {
		result = githubapi.IssueResult{Miss: githubapi.IssueNotFound}
	}
	result.Rate = f.rate
	return result, nil
}

func (f *fakeIssueClient) RepositoryIsPublic(_ context.Context, owner, repo string) (bool, error) {
	f.repoCalls = append(f.repoCalls, owner+"/"+repo)
	if f.publicErr != nil {
		return false, f.publicErr
	}
	return !f.private[owner+"/"+repo], nil
}

func found(title string, isPull bool, createdAt string) githubapi.IssueResult {
	created, _ := time.Parse(time.RFC3339, createdAt)
	return githubapi.IssueResult{Issue: &githubapi.Issue{Title: title, IsPull: isPull, CreatedAt: created}}
}

func cacheHit(key, kind, title, createdAt string) db.GithubIssueCache {
	row := db.GithubIssueCache{RefKey: key, Kind: &kind, Title: &title}
	if created, err := time.Parse(time.RFC3339, createdAt); err == nil {
		row.IssueCreatedAt = pgtype.Timestamptz{Time: created, Valid: true}
	}
	return row
}

// issueHarness wires the activity to mocks that behave like a small store:
// version bodies by ID, cache rows by key.
type issueHarness struct {
	bodies map[int64][]byte
	// locked overrides what the row lock re-reads, to simulate a concurrent write.
	locked map[int64][]byte
	cache  []db.GithubIssueCache
	// suppressOnUpsert makes every upsert report a takedown that raced it.
	suppressOnUpsert bool

	cacheReads [][]string
	upserts    []db.UpsertGitHubIssueCacheParams
	updated    map[int64]domain.CommitInfo
}

func (h *issueHarness) repository(t *testing.T) repository.Repository {
	t.Helper()
	repo := repomocks.NewMockRepository(t)
	tx := repomocks.NewMockTx(t)
	h.updated = make(map[int64]domain.CommitInfo)

	repo.EXPECT().GetArtifactVersionByID(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, id int64) (db.ArtifactVersion, error) {
			body, ok := h.bodies[id]
			if !ok {
				return db.ArtifactVersion{}, pgx.ErrNoRows
			}
			return db.ArtifactVersion{ID: id, CommitBody: body}, nil
		},
	).Maybe()
	repo.EXPECT().GetGitHubIssueCacheBatch(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, keys []string) ([]db.GithubIssueCache, error) {
			h.cacheReads = append(h.cacheReads, keys)
			var rows []db.GithubIssueCache
			for i := range h.cache {
				if slices.Contains(keys, h.cache[i].RefKey) {
					rows = append(rows, h.cache[i])
				}
			}
			return rows, nil
		},
	).Maybe()
	repo.EXPECT().WithTx(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, fn func(repository.Tx) error) error { return fn(tx) },
	).Maybe()
	tx.EXPECT().UpsertGitHubIssueCache(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, params db.UpsertGitHubIssueCacheParams) (bool, error) {
			h.upserts = append(h.upserts, params)
			return h.suppressOnUpsert, nil
		},
	).Maybe()
	tx.EXPECT().GetArtifactVersionForUpdate(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, id int64) (db.ArtifactVersion, error) {
			body := h.bodies[id]
			if locked, ok := h.locked[id]; ok {
				body = locked
			}
			return db.ArtifactVersion{ID: id, CommitBody: body}, nil
		},
	).Maybe()
	tx.EXPECT().UpdateArtifactVersionCommitBody(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, params db.UpdateArtifactVersionCommitBodyParams) error {
			var info domain.CommitInfo
			if err := json.Unmarshal(params.CommitBody, &info); err != nil {
				return err
			}
			h.updated[params.ID] = info
			return nil
		},
	).Maybe()
	return repo
}

func mustBody(t *testing.T, info domain.CommitInfo) []byte { //nolint:gocritic // test helper fed composite literals; a pointer would only add noise
	t.Helper()
	body, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// refStrings renders stored references as "Repo#N kind title".
func refStrings(refs []domain.IssueReference) []string {
	var out []string
	for _, ref := range refs {
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s#%d %s %s", ref.Repo, ref.Number, ref.Kind, ref.Title)))
	}
	return out
}

const (
	spongeURL    = "https://github.com/SpongePowered/Sponge"
	spongeAPIURL = "https://github.com/SpongePowered/SpongeAPI.git"
	enriched     = "2026-11-17T00:00:00Z"
	in2022       = "2022-01-10T12:00:00Z"
)

func headOnly(message, commitDate string) domain.CommitInfo {
	return domain.CommitInfo{
		Sha: "head", Repository: spongeURL, EnrichedAt: enriched,
		Message: message, CommitDate: commitDate,
	}
}

func TestResolveIssueReferencesBatch(t *testing.T) {
	t.Parallel()

	rateLimited := &githubapi.RateLimitError{ResetAt: time.Now().Add(time.Hour), Message: "rate limited"}
	unauthorized := fmt.Errorf("GitHub lookup returned 401: %w", githubapi.ErrUnauthorized)

	tests := []struct {
		name    string
		harness issueHarness
		github  fakeIssueClient
		ids     []int64

		wantOutput    activity.ResolveIssueReferencesBatchOutput
		wantErr       bool
		wantRateLimit bool
		// wantUnauthorized is whether the error must be a non-retryable
		// GithubUnauthorized application error.
		wantUnauthorized bool
		wantIssueCalls   []string
		wantRepoCalls    []string
		// check inspects what was written back.
		check func(t *testing.T, h *issueHarness)
	}{
		{
			name: "cache hits merge every commit without calling the issues API",
			harness: issueHarness{
				bodies: map[int64][]byte{10: mustBody(t, domain.CommitInfo{
					Sha: "head", Repository: spongeURL, EnrichedAt: enriched, CommitDate: in2022,
					Message: "Fix thing. Fixes #182",
					Body:    "Also see SpongePowered/SpongeForge#9",
					Submodules: []domain.SubmoduleCommit{{
						Repository: spongeAPIURL, Sha: "api", Message: "API bump (#7)", CommitDate: in2022,
					}},
					Changelog: &domain.Changelog{
						Commits: []domain.CommitSummary{
							{Sha: "head", Message: "Fix thing. Fixes #182", CommitDate: in2022},
							{Sha: "older", Message: "Bump (#200)", CommitDate: in2022, SubmoduleChangelogs: map[string]*domain.Changelog{
								spongeAPIURL: {Commits: []domain.CommitSummary{{Sha: "bumped", Message: "Bumped API (#7)", CommitDate: in2022}}},
							}},
							{Sha: "body", Message: "Subject", Body: "See SpongePowered/SpongeForge#9", CommitDate: in2022},
						},
						SubmoduleChangelogs: map[string]*domain.Changelog{
							"https://github.com/SpongePowered/SpongeCommon.git": {
								Commits: []domain.CommitSummary{{Sha: "common", Message: "Fixes #182", CommitDate: in2022}},
								SubmoduleChangelogs: map[string]*domain.Changelog{
									spongeAPIURL: {Commits: []domain.CommitSummary{{Sha: "api", Message: "API bump (#7)", CommitDate: in2022}}},
								},
							},
						},
					},
				})},
				cache: []db.GithubIssueCache{
					cacheHit("spongepowered/sponge#182", "issue", "Crash on sleep", "2021-01-01T00:00:00Z"),
					cacheHit("spongepowered/spongeforge#9", "pull", "Forge fix", "2021-01-01T00:00:00Z"),
					cacheHit("spongepowered/spongeapi#7", "pull", "API change", "2021-01-01T00:00:00Z"),
					{RefKey: "spongepowered/sponge#200"},
				},
			},
			ids:           []int64{10},
			wantOutput:    activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1, ReferencesStored: 8, Misses: 1},
			wantRepoCalls: []string{"SpongePowered/Sponge", "SpongePowered/SpongeForge", "SpongePowered/SpongeAPI"},
			check: func(t *testing.T, h *issueHarness) {
				t.Helper()
				got := h.updated[10]
				common := got.Changelog.SubmoduleChangelogs["https://github.com/SpongePowered/SpongeCommon.git"]
				for name, tc := range map[string]struct{ got, want []string }{
					"head":            {refStrings(got.References), []string{"SpongePowered/Sponge#182 issue Crash on sleep", "SpongePowered/SpongeForge#9 pull Forge fix"}},
					"submodule":       {refStrings(got.Submodules[0].References), []string{"SpongePowered/SpongeAPI#7 pull API change"}},
					"changelog first": {refStrings(got.Changelog.Commits[0].References), []string{"SpongePowered/Sponge#182 issue Crash on sleep"}},
					"changelog miss":  {refStrings(got.Changelog.Commits[1].References), nil},
					"changelog bump":  {refStrings(got.Changelog.Commits[1].SubmoduleChangelogs[spongeAPIURL].Commits[0].References), []string{"SpongePowered/SpongeAPI#7 pull API change"}},
					"changelog body":  {refStrings(got.Changelog.Commits[2].References), []string{"SpongePowered/SpongeForge#9 pull Forge fix"}},
					// The stored SpongeCommon.git URL resolves to today's Sponge.
					"SpongeCommon submodule changelog": {refStrings(common.Commits[0].References), []string{"SpongePowered/Sponge#182 issue Crash on sleep"}},
					"nested SpongeAPI changelog":       {refStrings(common.SubmoduleChangelogs[spongeAPIURL].Commits[0].References), []string{"SpongePowered/SpongeAPI#7 pull API change"}},
				} {
					if diff := cmp.Diff(tc.want, tc.got); diff != "" {
						t.Errorf("%s references mismatch (-want +got):\n%s", name, diff)
					}
				}
				want := &domain.IssueResolution{Schema: domain.IssueResolutionSchema, References: 8}
				if got.IssueResolution == nil || got.IssueResolution.Schema != want.Schema || got.IssueResolution.References != want.References {
					t.Errorf("IssueResolution = %+v, want schema %d with %d references", got.IssueResolution, want.Schema, want.References)
				}
				if got.Message != "Fix thing. Fixes #182" || got.Body != "Also see SpongePowered/SpongeForge#9" {
					t.Errorf("commit text was rewritten: %q / %q", got.Message, got.Body)
				}
			},
		},
		{
			name:    "uncached keys are looked up, sanitised and cached with the right expiry",
			harness: issueHarness{bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #5 #6 #7", in2022))}},
			github: fakeIssueClient{issues: map[string]githubapi.IssueResult{
				"SpongePowered/Sponge#5": found("  Bad"+string(rune(0x202e))+" title\n", true, "2021-01-01T00:00:00Z"),
				"SpongePowered/Sponge#7": {Miss: githubapi.IssueUnavailable},
			}},
			ids:            []int64{10},
			wantOutput:     activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1, ReferencesStored: 1, Misses: 2},
			wantIssueCalls: []string{"SpongePowered/Sponge#5", "SpongePowered/Sponge#6", "SpongePowered/Sponge#7"},
			wantRepoCalls:  []string{"SpongePowered/Sponge"},
			check: func(t *testing.T, h *issueHarness) {
				t.Helper()
				if diff := cmp.Diff([]string{"SpongePowered/Sponge#5 pull Bad title"}, refStrings(h.updated[10].References)); diff != "" {
					t.Errorf("references mismatch (-want +got):\n%s", diff)
				}
				if len(h.upserts) != 3 {
					t.Fatalf("got %d cache upserts, want 3", len(h.upserts))
				}
				hit, notFound, unavailable := h.upserts[0], h.upserts[1], h.upserts[2]
				if hit.RefKey != "spongepowered/sponge#5" || hit.Kind == nil || *hit.Kind != "pull" || *hit.Title != "Bad title" || hit.ExpiresAt.Valid {
					t.Errorf("hit upsert = %+v, want a non-expiring sanitised pull", hit)
				}
				for name, tc := range map[string]struct {
					params db.UpsertGitHubIssueCacheParams
					ttl    time.Duration
				}{"not found": {notFound, 30 * 24 * time.Hour}, "unavailable": {unavailable, 24 * time.Hour}} {
					if tc.params.Kind != nil || !tc.params.ExpiresAt.Valid {
						t.Errorf("%s upsert = %+v, want an expiring miss", name, tc.params)
						continue
					}
					if got := time.Until(tc.params.ExpiresAt.Time); got < tc.ttl-time.Minute || got > tc.ttl+time.Minute {
						t.Errorf("%s expires in %v, want about %v", name, got, tc.ttl)
					}
				}
			},
		},
		{
			// Sponge 3a3b4c2c8c: "#368" meant a SpongeForge issue; the Sponge
			// issue with that number was opened months later.
			name: "issue created long after the commit is dropped",
			harness: issueHarness{
				bodies: map[int64][]byte{10: mustBody(t, headOnly("Fix player sleeping check. Resolves #368", "2015-10-12T00:00:00Z"))},
				cache:  []db.GithubIssueCache{cacheHit("spongepowered/sponge#368", "issue", "Unrelated later issue", "2016-03-01T00:00:00Z")},
			},
			ids:           []int64{10},
			wantOutput:    activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1, DroppedByDate: 1},
			wantRepoCalls: []string{"SpongePowered/Sponge"},
			check: func(t *testing.T, h *issueHarness) {
				t.Helper()
				if refs := h.updated[10].References; refs != nil {
					t.Errorf("references = %v, want none", refStrings(refs))
				}
			},
		},
		{
			name: "suppressed cache row is a miss and is not looked up again",
			harness: issueHarness{
				bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #5", in2022))},
				cache: []db.GithubIssueCache{func() db.GithubIssueCache {
					row := cacheHit("spongepowered/sponge#5", "issue", "Taken down", "2021-01-01T00:00:00Z")
					row.Suppressed = true
					return row
				}()},
			},
			ids:           []int64{10},
			wantOutput:    activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1, Misses: 1},
			wantRepoCalls: []string{"SpongePowered/Sponge"},
		},
		{
			name: "takedown that races a lookup wins",
			harness: issueHarness{
				bodies:           map[int64][]byte{10: mustBody(t, headOnly("Fixes #5", in2022))},
				suppressOnUpsert: true,
			},
			github:         fakeIssueClient{issues: map[string]githubapi.IssueResult{"SpongePowered/Sponge#5": found("Taken down", false, "2021-01-01T00:00:00Z")}},
			ids:            []int64{10},
			wantOutput:     activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1, Misses: 1},
			wantIssueCalls: []string{"SpongePowered/Sponge#5"},
			wantRepoCalls:  []string{"SpongePowered/Sponge"},
		},
		{
			name: "stale references are replaced, not appended to",
			harness: issueHarness{
				bodies: map[int64][]byte{10: mustBody(t, func() domain.CommitInfo {
					info := headOnly("Fixes #5", in2022)
					info.References = []domain.IssueReference{{Raw: "#99", Repo: "SpongePowered/Sponge", Number: 99, Kind: "issue", Title: "stale"}}
					info.IssueResolution = &domain.IssueResolution{Schema: 0}
					return info
				}())},
				cache: []db.GithubIssueCache{cacheHit("spongepowered/sponge#5", "issue", "Current", "2021-01-01T00:00:00Z")},
			},
			ids:           []int64{10},
			wantOutput:    activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1, ReferencesStored: 1},
			wantRepoCalls: []string{"SpongePowered/Sponge"},
			check: func(t *testing.T, h *issueHarness) {
				t.Helper()
				if diff := cmp.Diff([]string{"SpongePowered/Sponge#5 issue Current"}, refStrings(h.updated[10].References)); diff != "" {
					t.Errorf("references mismatch (-want +got):\n%s", diff)
				}
			},
		},
		{
			name: "repository that is not public is never looked up, read from cache or stored",
			harness: issueHarness{
				bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1 and SpongePowered/SpongeForge#2", in2022))},
				cache: []db.GithubIssueCache{
					cacheHit("spongepowered/sponge#1", "issue", "Private title", "2021-01-01T00:00:00Z"),
					cacheHit("spongepowered/spongeforge#2", "issue", "Public title", "2021-01-01T00:00:00Z"),
				},
			},
			github:        fakeIssueClient{private: map[string]bool{"SpongePowered/Sponge": true}},
			ids:           []int64{10},
			wantOutput:    activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1, ReferencesStored: 1},
			wantRepoCalls: []string{"SpongePowered/Sponge", "SpongePowered/SpongeForge"},
			check: func(t *testing.T, h *issueHarness) {
				t.Helper()
				if diff := cmp.Diff([]string{"SpongePowered/SpongeForge#2 issue Public title"}, refStrings(h.updated[10].References)); diff != "" {
					t.Errorf("references mismatch (-want +got):\n%s", diff)
				}
				if diff := cmp.Diff([][]string{{"spongepowered/spongeforge#2"}}, h.cacheReads); diff != "" {
					t.Errorf("cache reads mismatch (-want +got):\n%s", diff)
				}
			},
		},
		{
			name:          "guard failure is an error, never a not-public answer",
			harness:       issueHarness{bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1", in2022))}},
			github:        fakeIssueClient{publicErr: errors.New("github unavailable")},
			ids:           []int64{10},
			wantErr:       true,
			wantRepoCalls: []string{"SpongePowered/Sponge"},
		},
		{
			name:           "transient lookup failure fails the attempt and stamps nothing",
			harness:        issueHarness{bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1", in2022))}},
			github:         fakeIssueClient{issueErr: errors.New("github unavailable")},
			ids:            []int64{10},
			wantErr:        true,
			wantIssueCalls: []string{"SpongePowered/Sponge#1"},
			wantRepoCalls:  []string{"SpongePowered/Sponge"},
		},
		{
			name:           "rate limit surfaces as a GithubRateLimit application error",
			harness:        issueHarness{bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1", in2022))}},
			github:         fakeIssueClient{issueErr: rateLimited},
			ids:            []int64{10},
			wantErr:        true,
			wantRateLimit:  true,
			wantIssueCalls: []string{"SpongePowered/Sponge#1"},
			wantRepoCalls:  []string{"SpongePowered/Sponge"},
		},
		{
			name:             "rejected token on a lookup is a non-retryable GithubUnauthorized application error",
			harness:          issueHarness{bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1", in2022))}},
			github:           fakeIssueClient{issueErr: unauthorized},
			ids:              []int64{10},
			wantErr:          true,
			wantUnauthorized: true,
			wantIssueCalls:   []string{"SpongePowered/Sponge#1"},
			wantRepoCalls:    []string{"SpongePowered/Sponge"},
		},
		{
			name:             "rejected token on the guard is a non-retryable GithubUnauthorized application error",
			harness:          issueHarness{bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1", in2022))}},
			github:           fakeIssueClient{publicErr: unauthorized},
			ids:              []int64{10},
			wantErr:          true,
			wantUnauthorized: true,
			wantRepoCalls:    []string{"SpongePowered/Sponge"},
		},
		{
			name:    "low remaining budget stops after caching the answer it paid for",
			harness: issueHarness{bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1 #2", in2022))}},
			github: fakeIssueClient{
				issues: map[string]githubapi.IssueResult{"SpongePowered/Sponge#1": found("One", false, "2021-01-01T00:00:00Z")},
				rate:   githubapi.RateLimit{Remaining: 499, ResetAt: time.Now().Add(time.Hour), Known: true},
			},
			ids:            []int64{10},
			wantErr:        true,
			wantRateLimit:  true,
			wantIssueCalls: []string{"SpongePowered/Sponge#1"},
			wantRepoCalls:  []string{"SpongePowered/Sponge"},
			check: func(t *testing.T, h *issueHarness) {
				t.Helper()
				if len(h.upserts) != 1 || h.upserts[0].RefKey != "spongepowered/sponge#1" {
					t.Errorf("upserts = %+v, want the one paid-for answer cached", h.upserts)
				}
			},
		},
		{
			name: "body that changed before the lock leaves the marker off",
			harness: issueHarness{
				bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1", in2022))},
				locked: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1 and #2", in2022))},
				cache:  []db.GithubIssueCache{cacheHit("spongepowered/sponge#1", "issue", "One", "2021-01-01T00:00:00Z")},
			},
			ids:           []int64{10},
			wantRepoCalls: []string{"SpongePowered/Sponge"},
		},
		{
			name: "body that gained a new repository before the lock leaves the marker off",
			harness: issueHarness{
				bodies: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1", in2022))},
				locked: map[int64][]byte{10: mustBody(t, headOnly("Fixes #1 and SpongePowered/Mixin#2", in2022))},
				cache:  []db.GithubIssueCache{cacheHit("spongepowered/sponge#1", "issue", "One", "2021-01-01T00:00:00Z")},
			},
			ids:           []int64{10},
			wantRepoCalls: []string{"SpongePowered/Sponge"},
		},
		{
			// Rejected references are not part of the completeness check, or a
			// version mentioning one would be re-read every tick forever.
			name:       "version with only rejected references is still stamped",
			harness:    issueHarness{bodies: map[int64][]byte{10: mustBody(t, headOnly("williewillus/Botania#12, SpongePowered#3, see SpongePowered/Sponge#4", "2018-06-20T00:00:00Z"))}},
			ids:        []int64{10},
			wantOutput: activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1},
			check: func(t *testing.T, h *issueHarness) {
				t.Helper()
				if len(h.cacheReads) != 0 {
					t.Errorf("cache was read for %v, want no reads", h.cacheReads)
				}
			},
		},
		{
			name: "error row with no message is stamped empty",
			harness: issueHarness{bodies: map[int64][]byte{10: mustBody(t, domain.CommitInfo{
				Sha: "head", EnrichedAt: enriched, ChangelogStatus: "error_commit_not_found",
			})}},
			ids:        []int64{10},
			wantOutput: activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1},
		},
		{
			name: "current, missing and unparseable versions are skipped without stalling the page",
			harness: issueHarness{
				bodies: map[int64][]byte{
					30: mustBody(t, func() domain.CommitInfo {
						info := headOnly("Fixes #1", in2022)
						info.IssueResolution = &domain.IssueResolution{Schema: domain.IssueResolutionSchema}
						return info
					}()),
					20: []byte(`"not an object"`),
					10: mustBody(t, headOnly("Fixes #1", in2022)),
				},
				cache: []db.GithubIssueCache{cacheHit("spongepowered/sponge#1", "issue", "One", "2021-01-01T00:00:00Z")},
			},
			ids:           []int64{40, 30, 20, 10},
			wantOutput:    activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 1, ReferencesStored: 1},
			wantRepoCalls: []string{"SpongePowered/Sponge"},
			check: func(t *testing.T, h *issueHarness) {
				t.Helper()
				if len(h.updated) != 1 {
					t.Errorf("%d versions written, want only version 10", len(h.updated))
				}
			},
		},
		{
			name: "guard answer is reused across versions in a page",
			harness: issueHarness{
				bodies: map[int64][]byte{
					20: mustBody(t, headOnly("Fixes #1", in2022)),
					10: mustBody(t, headOnly("Fixes #1", in2022)),
				},
				cache: []db.GithubIssueCache{cacheHit("spongepowered/sponge#1", "issue", "One", "2021-01-01T00:00:00Z")},
			},
			ids:           []int64{20, 10},
			wantOutput:    activity.ResolveIssueReferencesBatchOutput{VersionsStamped: 2, ReferencesStored: 2},
			wantRepoCalls: []string{"SpongePowered/Sponge"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			activities := &activity.IssueReferenceActivities{
				Repo:            tt.harness.repository(t),
				GitHub:          &tt.github,
				Allowlist:       domain.DefaultIssueRepoAllowlist(),
				TokenConfigured: true,
			}
			env := newActivityEnv(t)
			env.RegisterActivity(activities.ResolveIssueReferencesBatch)
			value, err := env.ExecuteActivity(
				activities.ResolveIssueReferencesBatch,
				activity.ResolveIssueReferencesBatchInput{VersionIDs: tt.ids},
			)

			if (err != nil) != tt.wantErr {
				t.Fatalf("ResolveIssueReferencesBatch() error = %v, wantErr %v", err, tt.wantErr)
			}
			var appErr *temporal.ApplicationError
			isRateLimit := errors.As(err, &appErr) && appErr.Type() == activity.GithubRateLimitErrorType
			if isRateLimit != tt.wantRateLimit {
				t.Errorf("error %v is a GithubRateLimit = %v, want %v", err, isRateLimit, tt.wantRateLimit)
			}
			isUnauthorized := appErr != nil && appErr.Type() == activity.GithubUnauthorizedErrorType &&
				appErr.NonRetryable()
			if isUnauthorized != tt.wantUnauthorized {
				t.Errorf("error %v is a non-retryable GithubUnauthorized = %v, want %v",
					err, isUnauthorized, tt.wantUnauthorized)
			}
			if err == nil {
				var output activity.ResolveIssueReferencesBatchOutput
				if err := value.Get(&output); err != nil {
					t.Fatal(err)
				}
				if diff := cmp.Diff(tt.wantOutput, output); diff != "" {
					t.Errorf("output mismatch (-want +got):\n%s", diff)
				}
				if stamped := len(tt.harness.updated); stamped != tt.wantOutput.VersionsStamped {
					t.Errorf("%d versions written, want %d", stamped, tt.wantOutput.VersionsStamped)
				}
			} else if len(tt.harness.updated) != 0 {
				t.Errorf("a failed attempt wrote %d versions, want none", len(tt.harness.updated))
			}
			if diff := cmp.Diff(tt.wantIssueCalls, tt.github.issueCalls); diff != "" {
				t.Errorf("issue lookups mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantRepoCalls, tt.github.repoCalls); diff != "" {
				t.Errorf("repository guard calls mismatch (-want +got):\n%s", diff)
			}
			if tt.check != nil {
				tt.check(t, &tt.harness)
			}
		})
	}
}

func TestResolveIssueReferencesBatchCapsKeysPerVersion(t *testing.T) {
	t.Parallel()

	// 14 changelog commits of 50 distinct references each: 700 in the body.
	var commits []domain.CommitSummary
	for c := range 14 {
		var message strings.Builder
		for i := 1; i <= domain.MaxIssueReferencesPerCommit; i++ {
			fmt.Fprintf(&message, "#%d ", c*domain.MaxIssueReferencesPerCommit+i)
		}
		commits = append(commits, domain.CommitSummary{Sha: strconv.Itoa(c), Message: message.String(), CommitDate: in2022})
	}
	info := domain.CommitInfo{
		Sha: "head", Repository: spongeURL, EnrichedAt: enriched,
		Changelog: &domain.Changelog{Commits: commits},
	}

	harness := issueHarness{bodies: map[int64][]byte{10: mustBody(t, info)}}
	github := &fakeIssueClient{}
	activities := &activity.IssueReferenceActivities{
		Repo:            harness.repository(t),
		GitHub:          github,
		Allowlist:       domain.DefaultIssueRepoAllowlist(),
		TokenConfigured: true,
	}
	env := newActivityEnv(t)
	env.RegisterActivity(activities.ResolveIssueReferencesBatch)
	if _, err := env.ExecuteActivity(
		activities.ResolveIssueReferencesBatch,
		activity.ResolveIssueReferencesBatchInput{VersionIDs: []int64{10}},
	); err != nil {
		t.Fatal(err)
	}

	if got := len(github.issueCalls); got != domain.MaxIssueReferencesPerVersion {
		t.Errorf("%d issues looked up, want the per-version cap of %d", got, domain.MaxIssueReferencesPerVersion)
	}
	// The cap keeps the first references in walk order.
	if first, last := github.issueCalls[0], github.issueCalls[len(github.issueCalls)-1]; first != "SpongePowered/Sponge#1" || last != "SpongePowered/Sponge#500" {
		t.Errorf("looked up %s..%s, want #1..#500", first, last)
	}
	if _, stamped := harness.updated[10]; !stamped {
		t.Error("version was not stamped")
	}
}

func TestResolveIssueReferencesBatchResumesFromHeartbeat(t *testing.T) {
	t.Parallel()

	harness := issueHarness{
		bodies: map[int64][]byte{
			20: mustBody(t, headOnly("Fixes #1", in2022)),
			10: mustBody(t, headOnly("Fixes #1", in2022)),
		},
		cache: []db.GithubIssueCache{cacheHit("spongepowered/sponge#1", "issue", "One", "2021-01-01T00:00:00Z")},
	}
	activities := &activity.IssueReferenceActivities{
		Repo:            harness.repository(t),
		GitHub:          &fakeIssueClient{},
		Allowlist:       domain.DefaultIssueRepoAllowlist(),
		TokenConfigured: true,
	}
	env := newActivityEnv(t)
	env.SetHeartbeatDetails(struct{ NextIndex int }{NextIndex: 1})
	env.RegisterActivity(activities.ResolveIssueReferencesBatch)
	if _, err := env.ExecuteActivity(
		activities.ResolveIssueReferencesBatch,
		activity.ResolveIssueReferencesBatchInput{VersionIDs: []int64{20, 10}},
	); err != nil {
		t.Fatal(err)
	}

	if _, redone := harness.updated[20]; redone {
		t.Error("version 20 was merged again after the heartbeat said it was done")
	}
	if _, done := harness.updated[10]; !done {
		t.Error("version 10 was not merged")
	}
}

func TestFetchVersionsNeedingIssueResolution(t *testing.T) {
	t.Parallel()

	beforeID := int64(100)
	tests := []struct {
		name      string
		token     bool
		allowlist domain.IssueRepoAllowlist
		wantQuery bool
		want      []int64
	}{
		{name: "lists a page", token: true, allowlist: domain.DefaultIssueRepoAllowlist(), wantQuery: true, want: []int64{90, 80}},
		// Switched off means versions stay unstamped, not stamped empty.
		{name: "no token: nothing to do", allowlist: domain.DefaultIssueRepoAllowlist()},
		{name: "empty allowlist: nothing to do", token: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			repo := repomocks.NewMockRepository(t)
			if tt.wantQuery {
				repo.EXPECT().ListVersionsNeedingIssueResolution(
					t.Context(),
					db.ListVersionsNeedingIssueResolutionParams{BeforeID: &beforeID, PageSize: 50},
				).Return([]int64{90, 80}, nil)
			}
			activities := &activity.IssueReferenceActivities{Repo: repo, Allowlist: tt.allowlist, TokenConfigured: tt.token}
			got, err := activities.FetchVersionsNeedingIssueResolution(
				t.Context(),
				activity.FetchVersionsNeedingIssueResolutionInput{BeforeID: &beforeID, PageSize: 50},
			)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("version IDs mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
