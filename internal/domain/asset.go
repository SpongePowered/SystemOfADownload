package domain

import (
	"fmt"
	"strings"
)

// AssetInfo represents a single asset from a Sonatype Nexus repository search.
type AssetInfo struct {
	DownloadURL string
	Path        string
	ContentType string
	Classifier  string
	Extension   string
	Md5         string
	Sha1        string
	Sha256      string
	Sha512      string
}

// ArtifactTag defines a rule for building tagged metadata on artifact versions.
type ArtifactTag struct {
	Name              string // tag key name
	Regex             string // regex pattern to match against asset classifier/path
	Test              string // tag value to store when the regex matches
	MarkAsRecommended bool   // whether a match marks the version as recommended
}

// CommitInfo holds commit metadata extracted from a jar's META-INF.
// After enrichment, additional fields are populated from git operations.
type CommitInfo struct {
	Sha        string `json:"sha"`
	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	URL        string `json:"url,omitempty"` // GitHub commit URL

	// Enrichment fields (populated by CommitEnrichmentWorkflow)
	Message    string            `json:"message,omitempty"`
	Body       string            `json:"body,omitempty"`
	Author     *CommitAuthor     `json:"author,omitempty"`
	CommitDate string            `json:"commitDate,omitempty"`
	Submodules []SubmoduleCommit `json:"submodules,omitempty"`
	Changelog  *Changelog        `json:"changelog,omitempty"`
	EnrichedAt string            `json:"enrichedAt,omitempty"`
	// AuthorResolution marks completion of durable GitHub author resolution.
	AuthorResolution *AuthorResolution `json:"authorResolution,omitempty"`
	// References are the issue and pull request references found in Message
	// and Body that resolved to something in an allowlisted repository.
	References []IssueReference `json:"references,omitempty"`
	// IssueResolution marks completion of issue reference resolution.
	IssueResolution *IssueResolution `json:"issueResolution,omitempty"`

	// ChangelogStatus tracks pending changelog computation.
	// "pending_predecessor" means N-1 was not yet enriched.
	ChangelogStatus string `json:"changelogStatus,omitempty"`
}

// CommitAuthor holds the name and email of a git commit author.
type CommitAuthor struct {
	Name           string `json:"name"`
	Email          string `json:"email"`
	GitHubUsername string `json:"githubUsername,omitempty"`
}

// AuthorResolutionSchema is the current GitHub author resolution logic version.
// Versions carrying an older schema are treated as stale and resolved again;
// versions carrying this schema or a newer one are current. The SQL predicate
// (schema < N, a missing marker counting as 0) and the Go check (schema >= N)
// agree on that, so rolling back past a bump does not rescan rows the newer
// build stamped.
//
// Bumping this requires a migration that replaces
// idx_versions_github_authors_unresolved, because the partial index predicate
// hard-codes the value so the keyset scan stays indexed.
// TestAuthorResolutionSchemaMatchesSQL enforces this.
const AuthorResolutionSchema = 1

// AuthorResolution records the outcome of a GitHub author resolution pass over
// a version's commit body.
type AuthorResolution struct {
	At string `json:"at"`
	// Unresolved counts author entries with no associated GitHub account.
	Unresolved int `json:"unresolved"`
	Schema     int `json:"schema"`
}

// SubmoduleCommit holds commit details for a submodule at a specific version.
type SubmoduleCommit struct {
	Repository string        `json:"repository"`
	Sha        string        `json:"sha"`
	URL        string        `json:"url,omitempty"`
	Message    string        `json:"message,omitempty"`
	Author     *CommitAuthor `json:"author,omitempty"`
	CommitDate string        `json:"commitDate,omitempty"`
	// References are the resolved issue references found in Message.
	References []IssueReference `json:"references,omitempty"`
}

// Changelog holds the list of commits between two consecutive versions.
type Changelog struct {
	PreviousVersion string          `json:"previousVersion"`
	Commits         []CommitSummary `json:"commits"`
	// SubmoduleChangelogs maps a submodule's repository URL to its commits
	// between the two pointers that no commit in Commits claims as a bump.
	SubmoduleChangelogs map[string]*Changelog `json:"submoduleChangelogs,omitempty"`
}

// CommitSummary is a condensed commit record used in changelogs.
type CommitSummary struct {
	Sha        string        `json:"sha"`
	URL        string        `json:"url,omitempty"`
	Message    string        `json:"message"`
	Body       string        `json:"body,omitempty"`
	Author     *CommitAuthor `json:"author,omitempty"`
	CommitDate string        `json:"commitDate,omitempty"`
	// References are the resolved issue references found in Message and Body.
	References []IssueReference `json:"references,omitempty"`
	// SubmoduleChangelogs maps a submodule's repository URL to the commits
	// this commit brought in by moving its pointer.
	SubmoduleChangelogs map[string]*Changelog `json:"submoduleChangelogs,omitempty"`
}

// CommitURL builds a GitHub commit URL from a repository URL and SHA.
func CommitURL(repoURL, sha string) string {
	base := strings.TrimRight(repoURL, "/")
	base = strings.TrimSuffix(base, ".git")
	return fmt.Sprintf("%s/commit/%s", base, sha)
}
