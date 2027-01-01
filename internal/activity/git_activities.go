package activity

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/spongepowered/systemofadownload/internal/gitcache"
)

// GitActivities provides local activities for git operations.
// These must be registered as local activities on the Temporal worker
// since they depend on worker-local filesystem state (the git cache).
type GitActivities struct {
	Cache gitcache.RepoReader
}

// EnsureRepoClonedInput is the input for EnsureRepoCloned.
type EnsureRepoClonedInput struct {
	RepoURL string
}

// EnsureRepoClonedOutput is the output for EnsureRepoCloned.
type EnsureRepoClonedOutput struct {
	LocalPath string
}

// EnsureRepoCloned clones a bare repo if absent, or fetches all refs if it exists.
func (a *GitActivities) EnsureRepoCloned(ctx context.Context, input EnsureRepoClonedInput) (*EnsureRepoClonedOutput, error) {
	path, err := a.Cache.EnsureCloned(ctx, input.RepoURL)
	if err != nil {
		return nil, err
	}
	return &EnsureRepoClonedOutput{LocalPath: path}, nil
}

// ResolveRepoInput is the input for ResolveRepo.
type ResolveRepoInput struct {
	RepoURL string
	// Commits are the commits the caller is about to read. The repository is
	// fetched when its clone lacks one of them. Empty asks for no check.
	Commits []string
}

// ResolveRepo returns the path to a cloned repo. With the clone in place and
// every commit asked for in it, it makes no network call.
//
// Otherwise it clones the repository, or fetches it. Enrichment is the only
// other step that clones, and a changelog recompute runs none: on a worker
// with a new cache, or one that has fallen behind, the changelog of every
// submodule that was never cloned there would be left out without a trace.
func (a *GitActivities) ResolveRepo(ctx context.Context, input ResolveRepoInput) (*EnsureRepoClonedOutput, error) {
	path, err := a.Cache.ResolveRepo(ctx, input.RepoURL)
	if err == nil {
		complete := true
		for _, sha := range input.Commits {
			if sha == "" {
				continue
			}
			if _, readErr := a.Cache.GetCommitDetails(ctx, path, sha); readErr != nil {
				complete = false
				break
			}
		}
		if complete {
			return &EnsureRepoClonedOutput{LocalPath: path}, nil
		}
	}
	// A commit that no fetch brings back (it was removed upstream) is the
	// caller's to report when it reads it.
	path, err = a.Cache.EnsureCloned(ctx, input.RepoURL)
	if err != nil {
		return nil, err
	}
	return &EnsureRepoClonedOutput{LocalPath: path}, nil
}

// GetCommitDetailsInput is the input for GetCommitDetails.
type GetCommitDetailsInput struct {
	RepoPath string
	Sha      string
}

// GetCommitDetailsOutput holds full commit metadata.
type GetCommitDetailsOutput struct {
	Sha         string
	Message     string
	Body        string
	AuthorName  string
	AuthorEmail string
	CommitDate  string
}

// GetCommitDetails resolves full commit metadata for a SHA.
func (a *GitActivities) GetCommitDetails(ctx context.Context, input GetCommitDetailsInput) (*GetCommitDetailsOutput, error) {
	details, err := a.Cache.GetCommitDetails(ctx, input.RepoPath, input.Sha)
	if err != nil {
		return nil, err
	}
	return &GetCommitDetailsOutput{
		Sha:         details.Sha,
		Message:     strings.ReplaceAll(details.Message, "\x00", ""),
		Body:        strings.ReplaceAll(details.Body, "\x00", ""),
		AuthorName:  strings.ReplaceAll(details.AuthorName, "\x00", ""),
		AuthorEmail: details.AuthorEmail,
		CommitDate:  details.CommitDate,
	}, nil
}

// ResolveSubmodulesInput is the input for ResolveSubmodules.
type ResolveSubmodulesInput struct {
	RepoPath string
	Sha      string
}

// ResolveSubmodulesOutput holds the resolved submodule references.
type ResolveSubmodulesOutput struct {
	Submodules []SubmoduleRefOutput
}

// SubmoduleRefOutput is a resolved submodule pointer.
type SubmoduleRefOutput struct {
	Path string
	URL  string
	Sha  string
}

// ResolveSubmodules parses .gitmodules and git ls-tree to find submodule SHAs.
func (a *GitActivities) ResolveSubmodules(ctx context.Context, input ResolveSubmodulesInput) (*ResolveSubmodulesOutput, error) {
	refs, err := a.Cache.ResolveSubmodules(ctx, input.RepoPath, input.Sha)
	if err != nil {
		return nil, err
	}
	out := make([]SubmoduleRefOutput, len(refs))
	for i, ref := range refs {
		out[i] = SubmoduleRefOutput{
			Path: ref.Path,
			URL:  ref.URL,
			Sha:  ref.Sha,
		}
	}
	return &ResolveSubmodulesOutput{Submodules: out}, nil
}

// ListSubmoduleBumpsInput is the input for ListSubmoduleBumps.
type ListSubmoduleBumpsInput struct {
	RepoPath string
	FromSHA  string
	ToSHA    string
}

// ListSubmoduleBumpsOutput holds the submodule pointer moves in a range,
// newest first.
type ListSubmoduleBumpsOutput struct {
	Bumps []SubmoduleBumpOutput
}

// SubmoduleBumpOutput is one commit's move of one submodule pointer. A merge's
// move is against its first parent.
type SubmoduleBumpOutput struct {
	Commit string
	Merge  bool
	URL    string
	From   string
	To     string
}

// ListSubmoduleBumps returns the submodule pointer moves made by the commits
// between FromSHA and ToSHA.
func (a *GitActivities) ListSubmoduleBumps(ctx context.Context, input ListSubmoduleBumpsInput) (*ListSubmoduleBumpsOutput, error) {
	bumps, err := a.Cache.ListSubmoduleBumps(ctx, input.RepoPath, input.FromSHA, input.ToSHA)
	if err != nil {
		return nil, err
	}
	out := make([]SubmoduleBumpOutput, len(bumps))
	for i, b := range bumps {
		out[i] = SubmoduleBumpOutput{Commit: b.Commit, Merge: b.Merge, URL: b.URL, From: b.From, To: b.To}
	}
	return &ListSubmoduleBumpsOutput{Bumps: out}, nil
}

// ComputeChangelogInput is the input for ComputeChangelog.
type ComputeChangelogInput struct {
	RepoPath string
	FromSHA  string
	ToSHA    string
	// Exclude leaves out the commits reachable from these as well.
	Exclude []string
}

// ComputeChangelogOutput holds the commit list between two SHAs.
type ComputeChangelogOutput struct {
	Commits   []ChangelogCommit
	Truncated bool // true if more commits exist beyond the cap
}

// ChangelogCommit is a commit entry in a changelog.
type ChangelogCommit struct {
	Sha         string
	Message     string
	Body        string
	AuthorName  string
	AuthorEmail string
	CommitDate  string
}

// changelogBodyBudget bounds the JSON size of all commit bodies in one
// changelog. The 2 KB cap per body does not: JSON writes <, > and & as six
// bytes each, and the main and submodule changelogs reach StoreChangelog in
// one payload that has to stay under Temporal's 2 MB limit. Commits past the
// budget keep their subject and lose their body.
const changelogBodyBudget = 256 << 10

// ComputeChangelog returns the list of commits between fromSHA and toSHA,
// capped at 500 commits. Sets Truncated=true if there are more.
func (a *GitActivities) ComputeChangelog(ctx context.Context, input ComputeChangelogInput) (*ComputeChangelogOutput, error) {
	commits, truncated, err := a.Cache.ComputeChangelog(ctx, input.RepoPath, input.FromSHA, input.ToSHA, input.Exclude...)
	if err != nil {
		return nil, err
	}
	out := make([]ChangelogCommit, len(commits))
	spent := 0
	for i, c := range commits {
		// Postgres rejects a NUL in JSONB text, which would fail the whole changelog.
		body := strings.ReplaceAll(c.Body, "\x00", "")
		if body != "" {
			encoded, err := json.Marshal(body)
			if err != nil || spent+len(encoded) > changelogBodyBudget {
				body = ""
			} else {
				spent += len(encoded)
			}
		}
		out[i] = ChangelogCommit{
			Sha:         c.Sha,
			Message:     strings.ReplaceAll(c.Message, "\x00", ""),
			Body:        body,
			AuthorName:  strings.ReplaceAll(c.AuthorName, "\x00", ""),
			AuthorEmail: c.AuthorEmail,
			CommitDate:  c.CommitDate,
		}
	}
	return &ComputeChangelogOutput{Commits: out, Truncated: truncated}, nil
}
