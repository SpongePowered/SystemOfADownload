package domain

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// IssueResolutionSchema is the current issue reference resolution logic
// version. Versions carrying an older schema (or none) are resolved again;
// versions carrying this schema or a newer one are current.
//
// Bumping this requires a migration that replaces
// idx_versions_issue_refs_unresolved, because the partial index predicate
// hard-codes the value. TestIssueResolutionSchemaMatchesSQL enforces this.
const IssueResolutionSchema = 1

const (
	IssueKindIssue = "issue"
	IssueKindPull  = "pull"

	// MaxIssueReferencesPerCommit bounds the distinct references taken from
	// one commit's text. Extras stay plain text.
	MaxIssueReferencesPerCommit = 50
	// MaxIssueReferencesPerVersion bounds the distinct references taken from
	// one version across all of its commits.
	MaxIssueReferencesPerVersion = 500

	// issueReferenceGrace tolerates commits amended or rebased after
	// authoring, which keep their original author date.
	issueReferenceGrace = 14 * 24 * time.Hour

	issueScanLimit      = 64 << 10
	issueTitleMaxRunes  = 200
	issueAllowlistLimit = 32

	// IssueRepoAllowlistNone is the explicit "nothing" value of the allowlist
	// variable. Empty cannot serve: os.Getenv does not tell empty from unset.
	IssueRepoAllowlistNone = "none"
)

// IssueReference is a commit-message reference that resolved to an existing
// issue or pull request in an allowlisted repository.
type IssueReference struct {
	// Raw is the first spelling seen in the commit text.
	Raw string `json:"raw"`
	// Repo is the canonical "owner/repo" the reference resolved to.
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Kind   string `json:"kind"`
	// Title is untrusted text from GitHub, sanitised by SanitizeIssueTitle.
	Title string `json:"title,omitempty"`
}

// IssueResolution records the outcome of an issue reference resolution pass
// over a version's commit body.
type IssueResolution struct {
	At     string `json:"at"`
	Schema int    `json:"schema"`
	// References counts the references stored across the version's commits.
	References int `json:"references"`
}

// IssueLookupKey identifies one issue in an allowlisted repository.
type IssueLookupKey struct {
	// Repo is the allowlist's own spelling of "owner/repo".
	Repo   string
	Number int
	Raw    string
}

// CacheKey is the lowercase "owner/repo#number" used by github_issue_cache.
func (k IssueLookupKey) CacheKey() string {
	return strings.ToLower(k.Repo) + "#" + strconv.Itoa(k.Number)
}

// IssueLink is a stored reference made safe to display: its repository and URL
// come from the displaying binary's own allowlist, never from stored data.
type IssueLink struct {
	Repo   string
	Number int
	Kind   string
	Title  string
	URL    string
	Label  string
}

var (
	issueOwnerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	issueRepoPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

	// The leading group stands in for a look-behind, which RE2 lacks: the
	// boundary character is matched and discarded.
	issueShorthandPattern = regexp.MustCompile(
		`(?:^|[^A-Za-z0-9_/&.=\-])((?:([A-Za-z0-9][A-Za-z0-9-]{0,38})/)?([A-Za-z0-9._-]{1,100})?#([1-9][0-9]{0,4}))`,
	)
	// Scheme and host are case-insensitive; the host must be exactly
	// github.com, so userinfo, ports, subdomains and lookalikes do not match.
	// The leading group is the same stand-in for a look-behind: a URL inside
	// another URL, such as a redirect's query string, is not a reference.
	issueURLPattern = regexp.MustCompile(
		`(?:^|[^A-Za-z0-9_/&.=\-])((?i:https?://github\.com)/([A-Za-z0-9][A-Za-z0-9-]{0,38})/([A-Za-z0-9._-]{1,100})/(?:issues|pull)/([1-9][0-9]{0,4}))`,
	)

	// Names written in commit text mean different repositories in different
	// years: SpongePowered/Sponge was the Forge implementation until it was
	// renamed SpongeForge in October 2015, and SpongeCommon took the name in
	// December 2020. In between nobody used it, so that band is rejected
	// rather than guessed.
	spongeNameMeantForgeUntil  = time.Date(2016, time.January, 1, 0, 0, 0, 0, time.UTC)
	spongeNameMeansCommonSince = time.Date(2020, time.December, 1, 0, 0, 0, 0, time.UTC)
)

const (
	repoSponge       = "spongepowered/sponge"
	repoSpongeCommon = "spongepowered/spongecommon"
	repoSpongeForge  = "spongepowered/spongeforge"
)

// IssueRepoAllowlist is the set of repositories whose issues may be looked up
// and displayed. The zero value allows nothing.
type IssueRepoAllowlist struct {
	entries []string
	byKey   map[string]string
}

// DefaultIssueRepoAllowlist is used when the allowlist variable is unset or
// empty.
func DefaultIssueRepoAllowlist() IssueRepoAllowlist {
	list, err := newIssueRepoAllowlist([]string{
		"SpongePowered/Sponge",
		"SpongePowered/SpongeForge",
		"SpongePowered/SpongeVanilla",
		"SpongePowered/SpongeAPI",
		"SpongePowered/Mixin",
		"MinecraftForge/MinecraftForge",
	})
	if err != nil {
		panic(err) // the literal above is malformed
	}
	return list
}

// ParseIssueRepoAllowlist reads the comma-separated allowlist variable. It
// returns the list and where it came from: "default" (unset or empty), "none",
// "variable", or "malformed". A malformed value yields an empty list and an
// error: callers log it and carry on with nothing allowed, so a typo cannot
// take a binary down or widen what is shown.
func ParseIssueRepoAllowlist(raw string) (list IssueRepoAllowlist, source string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultIssueRepoAllowlist(), "default", nil
	}
	if strings.EqualFold(raw, IssueRepoAllowlistNone) {
		return IssueRepoAllowlist{}, "none", nil
	}

	var entries []string
	for _, entry := range strings.Split(raw, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			entries = append(entries, entry)
		}
	}
	list, err = newIssueRepoAllowlist(entries)
	if err != nil {
		return IssueRepoAllowlist{}, "malformed", err
	}
	return list, "variable", nil
}

func newIssueRepoAllowlist(entries []string) (IssueRepoAllowlist, error) {
	list := IssueRepoAllowlist{byKey: make(map[string]string, len(entries))}
	for _, entry := range entries {
		owner, repo, ok := strings.Cut(entry, "/")
		if !ok || !issueOwnerPattern.MatchString(owner) || !validIssueRepo(repo) {
			return IssueRepoAllowlist{}, fmt.Errorf("invalid repository %q: want owner/repo", entry)
		}
		key := strings.ToLower(entry)
		if _, dup := list.byKey[key]; dup {
			continue
		}
		list.byKey[key] = entry
		list.entries = append(list.entries, entry)
	}
	if len(list.entries) > issueAllowlistLimit {
		return IssueRepoAllowlist{}, fmt.Errorf("%d repositories listed, at most %d allowed",
			len(list.entries), issueAllowlistLimit)
	}
	if len(list.entries) == 0 {
		return IssueRepoAllowlist{}, errors.New("no repositories listed")
	}
	return list, nil
}

// Entries returns the configured spellings in configuration order.
func (a IssueRepoAllowlist) Entries() []string {
	return append([]string(nil), a.entries...)
}

// Lookup returns the configured spelling of ownerRepo, matched
// case-insensitively.
func (a IssueRepoAllowlist) Lookup(ownerRepo string) (string, bool) {
	spelling, ok := a.byKey[strings.ToLower(ownerRepo)]
	return spelling, ok
}

// Links turns stored references into displayable links. A reference whose
// repository is not in this allowlist is dropped, and everything shown is
// rebuilt from the allowlist entry rather than trusted from storage.
func (a IssueRepoAllowlist) Links(refs []IssueReference) []IssueLink {
	var links []IssueLink
	for _, ref := range refs {
		repo, ok := a.Lookup(ref.Repo)
		if !ok || ref.Number <= 0 {
			continue
		}
		kind := IssueKindIssue
		if ref.Kind == IssueKindPull {
			kind = IssueKindPull
		}
		links = append(links, IssueLink{
			Repo:   repo,
			Number: ref.Number,
			Kind:   kind,
			Title:  ref.Title,
			URL:    IssueURL(repo, ref.Number),
			Label:  issueLabel(repo, ref.Number),
		})
	}
	return links
}

// IssueURL builds the GitHub URL of an issue. GitHub redirects /issues/N to
// /pull/N for pull requests.
func IssueURL(repo string, number int) string {
	return "https://github.com/" + repo + "/issues/" + strconv.Itoa(number)
}

func issueLabel(repo string, number int) string {
	_, name, _ := strings.Cut(repo, "/")
	return name + "#" + strconv.Itoa(number)
}

func validIssueRepo(repo string) bool {
	return issueRepoPattern.MatchString(repo) &&
		repo != "." && repo != ".." &&
		!strings.HasSuffix(strings.ToLower(repo), ".git")
}

type issueToken struct {
	pos    int
	raw    string
	owner  string
	repo   string
	number int
}

// tokenizeIssueReferences finds shorthand (#N, Repo#N, Owner/Repo#N) and full
// GitHub issue/pull URL references in text, in text order.
func tokenizeIssueReferences(text string) []issueToken {
	if len(text) > issueScanLimit {
		text = text[:issueScanLimit]
	}

	var tokens []issueToken
	// URLs first; their span (up to the next whitespace) is then blanked so
	// the shorthand scan cannot find a second token inside one.
	scan := []byte(text)
	// A bare #N beside a URL to the same number is that URL's link text, as
	// in the markdown [#N](url), not a second reference.
	urlNumbers := make(map[int]bool)
	for _, m := range issueURLPattern.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[2], m[3]
		for end < len(text) && !isSpaceByte(text[end]) {
			end++
		}
		for i := start; i < end; i++ {
			scan[i] = ' '
		}
		if m[3] < len(text) && isWordByte(text[m[3]]) {
			continue
		}
		owner, repo := text[m[4]:m[5]], text[m[6]:m[7]]
		number, err := strconv.Atoi(text[m[8]:m[9]])
		if err != nil || !validIssueRepo(repo) {
			continue
		}
		urlNumbers[number] = true
		tokens = append(tokens, issueToken{pos: start, raw: text[start:m[3]], owner: owner, repo: repo, number: number})
	}

	blanked := string(scan)
	for _, m := range issueShorthandPattern.FindAllStringSubmatchIndex(blanked, -1) {
		if m[3] < len(blanked) && isWordByte(blanked[m[3]]) {
			continue
		}
		var owner, repo string
		if m[4] >= 0 {
			owner = blanked[m[4]:m[5]]
		}
		if m[6] >= 0 {
			repo = blanked[m[6]:m[7]]
		}
		if (owner != "" && repo == "") || (repo != "" && !validIssueRepo(repo)) {
			continue
		}
		number, err := strconv.Atoi(blanked[m[8]:m[9]])
		if err != nil || (repo == "" && urlNumbers[number]) {
			continue
		}
		tokens = append(tokens, issueToken{pos: m[2], raw: blanked[m[2]:m[3]], owner: owner, repo: repo, number: number})
	}

	sort.SliceStable(tokens, func(i, j int) bool { return tokens[i].pos < tokens[j].pos })
	return tokens
}

func isWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

// ResolveIssueLookupKeys returns the ordered, de-duplicated lookup keys in one
// commit's text. containingOwner and containingRepo identify the repository
// the commit lives in (both empty when unknown); commitDate is its author
// date, zero when unknown.
//
// A reference is rejected, and so absent from the result, when it names a
// repository outside the allowlist, when its repository cannot be determined,
// or when it uses the name SpongePowered/Sponge in the years that name meant
// nothing. Rejected references are never looked up.
func ResolveIssueLookupKeys(
	text, containingOwner, containingRepo string,
	commitDate time.Time,
	allow IssueRepoAllowlist,
) []IssueLookupKey {
	// The containing repository is an identity, not a name someone typed, so
	// only the date-independent SpongeCommon rename applies to it.
	containing := ""
	if containingOwner != "" && containingRepo != "" {
		containing = strings.ToLower(containingOwner + "/" + containingRepo)
		if containing == repoSpongeCommon {
			containing = repoSponge
		}
	}

	var keys []IssueLookupKey
	seen := make(map[string]struct{})
	for _, token := range tokenizeIssueReferences(text) {
		canonical, ok := canonicalIssueRepo(token, containing, containingOwner, commitDate)
		if !ok {
			continue
		}
		repo, ok := allow.Lookup(canonical)
		if !ok {
			continue
		}
		key := IssueLookupKey{Repo: repo, Number: token.number, Raw: token.raw}
		if _, dup := seen[key.CacheKey()]; dup {
			continue
		}
		seen[key.CacheKey()] = struct{}{}
		keys = append(keys, key)
		if len(keys) == MaxIssueReferencesPerCommit {
			break
		}
	}
	return keys
}

func canonicalIssueRepo(token issueToken, containing, containingOwner string, commitDate time.Time) (string, bool) {
	if token.owner == "" && token.repo == "" {
		return containing, containing != ""
	}

	owner := token.owner
	if owner == "" {
		owner = containingOwner
	}
	if owner == "" {
		return "", false
	}

	switch written := strings.ToLower(owner + "/" + token.repo); written {
	case repoSpongeCommon:
		return repoSponge, true
	case repoSponge:
		switch {
		case commitDate.IsZero():
			return "", false
		case commitDate.Before(spongeNameMeantForgeUntil):
			return repoSpongeForge, true
		case !commitDate.Before(spongeNameMeansCommonSince):
			return repoSponge, true
		default:
			return "", false
		}
	default:
		return written, true
	}
}

// IssuePostdatesCommit reports whether an issue was created too long after a
// commit for the commit to have meant it. A bare #N is assumed to name the
// containing repository, which is wrong for commits that meant a sibling
// repository; an issue cannot be referenced before it exists, so this catches
// the cases where the sibling's number was simply not taken yet.
func IssuePostdatesCommit(issueCreatedAt, commitDate time.Time) bool {
	if issueCreatedAt.IsZero() || commitDate.IsZero() {
		return false
	}
	return issueCreatedAt.After(commitDate.Add(issueReferenceGrace))
}

// SanitizeIssueTitle reduces an issue title, which anyone on GitHub can write,
// to one line of plain text: invalid UTF-8 is dropped, control and format
// characters (including bidirectional overrides) are removed, whitespace runs
// collapse to one space, and the result is capped.
func SanitizeIssueTitle(title string) string {
	title = strings.ToValidUTF8(title, "")

	var b strings.Builder
	pendingSpace := false
	runes := 0
	for _, r := range title {
		switch {
		case unicode.IsSpace(r):
			pendingSpace = b.Len() > 0
			continue
		case unicode.Is(unicode.Cc, r), unicode.Is(unicode.Cf, r), r == utf8.RuneError:
			continue
		}
		if pendingSpace {
			if runes+1 >= issueTitleMaxRunes {
				break
			}
			b.WriteByte(' ')
			runes++
			pendingSpace = false
		}
		b.WriteRune(r)
		runes++
		if runes >= issueTitleMaxRunes {
			break
		}
	}
	return b.String()
}
