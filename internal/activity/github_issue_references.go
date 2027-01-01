package activity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	temporalactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"github.com/spongepowered/systemofadownload/internal/db"
	"github.com/spongepowered/systemofadownload/internal/domain"
	"github.com/spongepowered/systemofadownload/internal/githubapi"
	"github.com/spongepowered/systemofadownload/internal/repository"
)

const (
	// A 404 is a stable answer; a permanent-looking error (redirect, plain
	// 403, undecodable body) is worth asking about again sooner.
	issueNotFoundTTL    = 30 * 24 * time.Hour
	issueUnavailableTTL = 24 * time.Hour

	issueGuardTTL = 10 * time.Minute

	// issueRateLimitFloor is the primary rate limit budget left for everything
	// else that shares the token, author resolution above all.
	issueRateLimitFloor = 500
)

type gitHubIssueClient interface {
	GetIssue(ctx context.Context, owner, repo string, number int) (githubapi.IssueResult, error)
	RepositoryIsPublic(ctx context.Context, owner, repo string) (bool, error)
}

// IssueReferenceActivities resolves issue and pull request references in
// stored commit messages. It is independent of author resolution: the two
// share the GitHub token and the artifact_versions row lock, nothing else.
type IssueReferenceActivities struct {
	Repo      repository.Repository
	GitHub    gitHubIssueClient
	Allowlist domain.IssueRepoAllowlist
	// TokenConfigured is false when the worker has no GitHub token. Lookups
	// are then switched off: at the unauthenticated limit of 60 requests an
	// hour the backfill would take days and starve author resolution.
	TokenConfigured bool

	guardMu sync.Mutex
	guard   map[string]repoVisibility
}

type repoVisibility struct {
	public    bool
	checkedAt time.Time
}

// FetchVersionsNeedingIssueResolutionInput selects one newest-first keyset page.
type FetchVersionsNeedingIssueResolutionInput struct {
	BeforeID *int64
	PageSize int32
}

// FetchVersionsNeedingIssueResolution returns enriched versions whose issue
// resolution marker is missing or stale, newest first. Only IDs cross the
// activity boundary.
//
// It returns nothing while lookups are switched off (no token, or an empty
// allowlist), so versions are left unstamped rather than stamped "no
// references" and are picked up as soon as lookups are enabled.
func (a *IssueReferenceActivities) FetchVersionsNeedingIssueResolution(
	ctx context.Context,
	input FetchVersionsNeedingIssueResolutionInput,
) ([]int64, error) {
	if !a.TokenConfigured || len(a.Allowlist.Entries()) == 0 {
		return nil, nil
	}
	ids, err := a.Repo.ListVersionsNeedingIssueResolution(
		ctx,
		db.ListVersionsNeedingIssueResolutionParams{
			BeforeID: input.BeforeID,
			PageSize: input.PageSize,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("listing versions needing issue resolution: %w", err)
	}
	return ids, nil
}

// ResolveIssueReferencesBatchInput is one page of artifact version IDs.
type ResolveIssueReferencesBatchInput struct {
	VersionIDs []int64
}

// ResolveIssueReferencesBatchOutput reports counts only, never titles or
// commit payloads.
type ResolveIssueReferencesBatchOutput struct {
	VersionsStamped  int
	ReferencesStored int
	// Misses counts references GitHub has no usable issue for.
	Misses int
	// DroppedByDate counts references to an issue created too long after the
	// commit to be what it meant. It is the measure of how often a bare #N
	// named a sibling repository.
	DroppedByDate int
}

// ResolveIssueReferencesBatch resolves and persists issue references for one
// page, one version at a time: look up what the cache does not have, then
// merge under the row lock, then heartbeat. A retried attempt resumes after
// the last merged version, and every lookup is cached the moment it returns,
// so nothing is paid for twice.
func (a *IssueReferenceActivities) ResolveIssueReferencesBatch(
	ctx context.Context,
	input ResolveIssueReferencesBatchInput,
) (*ResolveIssueReferencesBatchOutput, error) {
	start := 0
	var heartbeat githubResolutionHeartbeat
	if temporalactivity.HasHeartbeatDetails(ctx) {
		if err := temporalactivity.GetHeartbeatDetails(ctx, &heartbeat); err == nil {
			start = min(max(heartbeat.NextIndex, 0), len(input.VersionIDs))
		}
	}

	output := &ResolveIssueReferencesBatchOutput{}
	for i := start; i < len(input.VersionIDs); i++ {
		versionID := input.VersionIDs[i]
		if err := a.resolveVersion(ctx, versionID, i, output); err != nil {
			if errors.Is(err, errUnresolvableVersion) {
				slog.WarnContext(ctx, "skipping issue reference resolution for version",
					"versionID", versionID,
					"error", err,
				)
			} else {
				// A rate limit carries its own retry delay as an
				// ApplicationError; wrapping it would hide that from Temporal.
				var appErr *temporal.ApplicationError
				if errors.As(err, &appErr) {
					return nil, appErr
				}
				return nil, fmt.Errorf("resolving issue references for version %d: %w", versionID, err)
			}
		}
		temporalactivity.RecordHeartbeat(ctx, githubResolutionHeartbeat{NextIndex: i + 1})
	}
	return output, nil
}

func (a *IssueReferenceActivities) resolveVersion(
	ctx context.Context,
	versionID int64,
	index int,
	output *ResolveIssueReferencesBatchOutput,
) error {
	info, err := a.loadIssueCommitInfo(ctx, versionID)
	if err != nil || info == nil {
		return err
	}

	commits := collectIssueCommits(info, a.Allowlist)
	publicRepos, err := a.checkRepositories(ctx, commits)
	if err != nil {
		return resolutionFailure(err)
	}
	keys := distinctIssueKeys(commits, publicRepos)

	resolved, err := a.lookupCachedIssues(ctx, keys)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if _, known := resolved[key.CacheKey()]; known {
			continue
		}
		entry, rate, err := a.lookupIssue(ctx, key)
		if err != nil {
			return resolutionFailure(err)
		}
		resolved[key.CacheKey()] = entry
		temporalactivity.RecordHeartbeat(ctx, githubResolutionHeartbeat{NextIndex: index})

		if rate.Known && rate.Remaining < issueRateLimitFloor {
			// The answer is cached; the retry after the reset picks it up.
			return resolutionFailure(&githubapi.RateLimitError{
				ResetAt: rate.ResetAt,
				Message: fmt.Sprintf("GitHub rate limit budget is below %d; leaving the rest for other callers", issueRateLimitFloor),
			})
		}
	}

	merged, err := a.mergeVersionIssues(ctx, versionID, publicRepos, resolved)
	if err != nil {
		return fmt.Errorf("merging: %w", err)
	}
	if merged.Stamped {
		output.VersionsStamped++
		output.ReferencesStored += merged.Stored
		output.Misses += merged.Misses
		output.DroppedByDate += merged.DroppedByDate
	}
	return nil
}

// loadIssueCommitInfo returns nil when the version is already resolved at the
// current schema.
func (a *IssueReferenceActivities) loadIssueCommitInfo(
	ctx context.Context,
	versionID int64,
) (*domain.CommitInfo, error) {
	version, err := a.Repo.GetArtifactVersionByID(ctx, versionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: no longer exists", errUnresolvableVersion)
		}
		return nil, err
	}

	var info domain.CommitInfo
	if err := json.Unmarshal(version.CommitBody, &info); err != nil {
		return nil, fmt.Errorf("%w: unmarshaling commit body: %w", errUnresolvableVersion, err)
	}
	if issueResolutionCurrent(&info) {
		return nil, nil
	}
	return &info, nil
}

func issueResolutionCurrent(info *domain.CommitInfo) bool {
	return info.IssueResolution != nil &&
		info.IssueResolution.Schema >= domain.IssueResolutionSchema
}

// checkRepositories asks the public-only guard about every repository the
// version references. The answers are passed to the merge, so the locked
// re-read applies exactly the decisions the lookups were made under.
func (a *IssueReferenceActivities) checkRepositories(
	ctx context.Context,
	commits []issueCommit,
) (map[string]bool, error) {
	public := make(map[string]bool)
	for _, commit := range commits {
		for _, key := range commit.keys {
			if _, checked := public[key.Repo]; checked {
				continue
			}
			isPublic, err := a.repositoryIsPublic(ctx, key.Repo)
			if err != nil {
				return nil, err
			}
			public[key.Repo] = isPublic
		}
	}
	return public, nil
}

// repositoryIsPublic is the guard that makes the configurable allowlist safe
// with a token able to read private repositories: nothing is looked up in,
// read from the cache for, or stored about a repository GitHub does not
// report as public. Only definite answers are remembered.
func (a *IssueReferenceActivities) repositoryIsPublic(ctx context.Context, repo string) (bool, error) {
	a.guardMu.Lock()
	cached, ok := a.guard[repo]
	a.guardMu.Unlock()
	if ok && time.Since(cached.checkedAt) < issueGuardTTL {
		return cached.public, nil
	}

	owner, name, _ := strings.Cut(repo, "/")
	public, err := a.GitHub.RepositoryIsPublic(ctx, owner, name)
	if err != nil {
		return false, fmt.Errorf("checking that %s is public: %w", repo, err)
	}
	if !public {
		slog.WarnContext(ctx, "listed repository is not public on GitHub; its issue references are ignored",
			"repository", repo,
		)
	}

	a.guardMu.Lock()
	if a.guard == nil {
		a.guard = make(map[string]repoVisibility)
	}
	a.guard[repo] = repoVisibility{public: public, checkedAt: time.Now()}
	a.guardMu.Unlock()
	return public, nil
}

type issueCacheEntry struct {
	// Hit is false for a miss and for a suppressed (taken down) issue.
	Hit       bool
	Kind      string
	Title     string
	CreatedAt time.Time
}

func (a *IssueReferenceActivities) lookupCachedIssues(
	ctx context.Context,
	keys []domain.IssueLookupKey,
) (map[string]issueCacheEntry, error) {
	resolved := make(map[string]issueCacheEntry, len(keys))
	if len(keys) == 0 {
		return resolved, nil
	}
	cacheKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		cacheKeys = append(cacheKeys, key.CacheKey())
	}
	slices.Sort(cacheKeys)

	rows, err := a.Repo.GetGitHubIssueCacheBatch(ctx, cacheKeys)
	if err != nil {
		return nil, fmt.Errorf("reading GitHub issue cache: %w", err)
	}
	for i := range rows {
		row := &rows[i]
		entry := issueCacheEntry{}
		if !row.Suppressed && row.Kind != nil {
			entry.Hit = true
			entry.Kind = *row.Kind
			if row.Title != nil {
				entry.Title = *row.Title
			}
			if row.IssueCreatedAt.Valid {
				entry.CreatedAt = row.IssueCreatedAt.Time
			}
		}
		resolved[row.RefKey] = entry
	}
	return resolved, nil
}

// lookupIssue asks GitHub about one key and caches the answer, hit or miss,
// before returning it.
func (a *IssueReferenceActivities) lookupIssue(
	ctx context.Context,
	key domain.IssueLookupKey,
) (issueCacheEntry, githubapi.RateLimit, error) {
	owner, name, _ := strings.Cut(key.Repo, "/")
	result, err := a.GitHub.GetIssue(ctx, owner, name, key.Number)
	if err != nil {
		return issueCacheEntry{}, githubapi.RateLimit{}, fmt.Errorf("looking up %s#%d: %w", key.Repo, key.Number, err)
	}

	entry := issueCacheEntry{}
	params := db.UpsertGitHubIssueCacheParams{RefKey: key.CacheKey()}
	switch result.Miss {
	case githubapi.IssueFound:
		entry = issueCacheEntry{
			Hit:       true,
			Kind:      domain.IssueKindIssue,
			Title:     domain.SanitizeIssueTitle(result.Issue.Title),
			CreatedAt: result.Issue.CreatedAt,
		}
		if result.Issue.IsPull {
			entry.Kind = domain.IssueKindPull
		}
		params.Kind = &entry.Kind
		params.Title = &entry.Title
		params.IssueCreatedAt = pgtype.Timestamptz{Time: entry.CreatedAt, Valid: !entry.CreatedAt.IsZero()}
		// No expiry: a hit is a snapshot, and a re-merge must cost no calls.
	case githubapi.IssueNotFound:
		params.ExpiresAt = pgtype.Timestamptz{Time: time.Now().Add(issueNotFoundTTL), Valid: true}
	default:
		params.ExpiresAt = pgtype.Timestamptz{Time: time.Now().Add(issueUnavailableTTL), Valid: true}
	}

	var suppressed bool
	err = a.Repo.WithTx(ctx, func(tx repository.Tx) error {
		var txErr error
		suppressed, txErr = tx.UpsertGitHubIssueCache(ctx, params)
		return txErr
	})
	if err != nil {
		return issueCacheEntry{}, githubapi.RateLimit{}, fmt.Errorf("caching %s: %w", key.CacheKey(), err)
	}
	if suppressed {
		// Taken down while this lookup was in flight.
		entry = issueCacheEntry{}
	}
	return entry, result.Rate, nil
}

type issueMergeResult struct {
	Stamped       bool
	Stored        int
	Misses        int
	DroppedByDate int
}

func (a *IssueReferenceActivities) mergeVersionIssues(
	ctx context.Context,
	versionID int64,
	publicRepos map[string]bool,
	resolved map[string]issueCacheEntry,
) (issueMergeResult, error) {
	var result issueMergeResult
	err := a.Repo.WithTx(ctx, func(tx repository.Tx) error {
		result = issueMergeResult{}

		version, err := tx.GetArtifactVersionForUpdate(ctx, versionID)
		if err != nil {
			return err
		}
		var info domain.CommitInfo
		if err := json.Unmarshal(version.CommitBody, &info); err != nil {
			return fmt.Errorf("unmarshaling locked commit body: %w", err)
		}
		if issueResolutionCurrent(&info) {
			return nil
		}

		commits := collectIssueCommits(&info, a.Allowlist)
		for _, commit := range commits {
			for _, key := range commit.keys {
				isPublic, checked := publicRepos[key.Repo]
				if !checked {
					// The body changed while we were resolving and now names
					// a repository the guard was never asked about. Leave the
					// marker off so the next tick picks this version up again.
					return nil
				}
				if _, known := resolved[key.CacheKey()]; isPublic && !known {
					return nil
				}
			}
		}

		for _, commit := range commits {
			// Replace, never append: a re-resolution also removes references.
			var references []domain.IssueReference
			for _, key := range commit.keys {
				if !publicRepos[key.Repo] {
					continue
				}
				entry := resolved[key.CacheKey()]
				switch {
				case !entry.Hit:
					result.Misses++
				case domain.IssuePostdatesCommit(entry.CreatedAt, commit.date):
					result.DroppedByDate++
				default:
					references = append(references, domain.IssueReference{
						Raw:    key.Raw,
						Repo:   key.Repo,
						Number: key.Number,
						Kind:   entry.Kind,
						Title:  entry.Title,
					})
				}
			}
			*commit.references = references
			result.Stored += len(references)
		}

		info.IssueResolution = &domain.IssueResolution{
			At:         time.Now().UTC().Format(time.RFC3339),
			Schema:     domain.IssueResolutionSchema,
			References: result.Stored,
		}
		data, err := json.Marshal(info)
		if err != nil {
			return fmt.Errorf("marshaling resolved commit body: %w", err)
		}
		if err := tx.UpdateArtifactVersionCommitBody(ctx, db.UpdateArtifactVersionCommitBodyParams{
			ID:         versionID,
			CommitBody: data,
		}); err != nil {
			return err
		}
		result.Stamped = true
		return nil
	})
	if err != nil {
		return issueMergeResult{}, err
	}
	return result, nil
}

// issueCommit is one commit inside a CommitInfo, with the lookup keys found in
// its text and the slot its resolved references are written to.
type issueCommit struct {
	references *[]domain.IssueReference
	date       time.Time
	keys       []domain.IssueLookupKey
}

// collectIssueCommits walks every commit of a version in a fixed order (head,
// submodule heads, changelog, then submodule changelogs by repository URL) and
// extracts its lookup keys. Both the unlocked read and the locked merge call
// it, so they cannot disagree about what a body references. Keys beyond the
// per-version cap are dropped in walk order.
func collectIssueCommits(info *domain.CommitInfo, allow domain.IssueRepoAllowlist) []issueCommit {
	c := issueCollector{allow: allow, seen: make(map[string]struct{})}

	c.add(&info.References, info.Message+"\n"+info.Body, info.Repository, info.CommitDate)
	for i := range info.Submodules {
		submodule := &info.Submodules[i]
		c.add(&submodule.References, submodule.Message, submodule.Repository, submodule.CommitDate)
	}
	c.addChangelog(info.Changelog, info.Repository)
	return c.commits
}

type issueCollector struct {
	allow   domain.IssueRepoAllowlist
	seen    map[string]struct{}
	commits []issueCommit
}

func (c *issueCollector) addChangelog(changelog *domain.Changelog, repositoryURL string) {
	if changelog == nil {
		return
	}
	for i := range changelog.Commits {
		commit := &changelog.Commits[i]
		repoURL := repositoryURL
		if owner, repo, ok := githubapi.ParseRepository(commit.URL); ok {
			repoURL = "https://github.com/" + owner + "/" + repo
		}
		c.add(&commit.References, commit.Message+"\n"+commit.Body, repoURL, commit.CommitDate)
		c.addSubmoduleChangelogs(commit.SubmoduleChangelogs)
	}
	c.addSubmoduleChangelogs(changelog.SubmoduleChangelogs)
}

func (c *issueCollector) addSubmoduleChangelogs(changelogs map[string]*domain.Changelog) {
	// Map order is random; the per-version cap needs a stable walk.
	for _, submoduleURL := range slices.Sorted(maps.Keys(changelogs)) {
		c.addChangelog(changelogs[submoduleURL], submoduleURL)
	}
}

func (c *issueCollector) add(references *[]domain.IssueReference, text, repositoryURL, commitDate string) {
	// A repository URL that does not parse leaves the commit with no
	// containing repository: bare references are then rejected.
	owner, repo, _ := githubapi.ParseRepository(repositoryURL)
	date, _ := time.Parse(time.RFC3339, commitDate)

	var keys []domain.IssueLookupKey
	for _, key := range domain.ResolveIssueLookupKeys(text, owner, repo, date, c.allow) {
		if _, seen := c.seen[key.CacheKey()]; !seen {
			if len(c.seen) >= domain.MaxIssueReferencesPerVersion {
				continue
			}
			c.seen[key.CacheKey()] = struct{}{}
		}
		keys = append(keys, key)
	}
	c.commits = append(c.commits, issueCommit{references: references, date: date, keys: keys})
}

func distinctIssueKeys(commits []issueCommit, publicRepos map[string]bool) []domain.IssueLookupKey {
	var keys []domain.IssueLookupKey
	seen := make(map[string]struct{})
	for _, commit := range commits {
		for _, key := range commit.keys {
			if !publicRepos[key.Repo] {
				continue
			}
			if _, dup := seen[key.CacheKey()]; dup {
				continue
			}
			seen[key.CacheKey()] = struct{}{}
			keys = append(keys, key)
		}
	}
	return keys
}
