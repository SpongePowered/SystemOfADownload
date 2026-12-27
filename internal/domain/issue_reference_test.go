package domain_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/spongepowered/systemofadownload/internal/domain"
)

func date(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parsing %q: %v", value, err)
	}
	return parsed
}

// keyStrings renders keys as "Repo#N <- raw" so table cases stay readable.
func keyStrings(keys []domain.IssueLookupKey) []string {
	var out []string
	for _, key := range keys {
		out = append(out, key.Repo+"#"+strconv.Itoa(key.Number)+" <- "+key.Raw)
	}
	return out
}

func TestResolveIssueLookupKeys(t *testing.T) {
	t.Parallel()

	const (
		in2015 = "2015-10-03T12:00:00-07:00"
		in2018 = "2018-06-20T12:00:00Z"
		in2022 = "2022-01-10T12:00:00Z"
	)

	tests := []struct {
		name  string
		text  string
		owner string
		repo  string
		date  string
		want  []string
	}{
		{
			name:  "markdown link text is not a second reference",
			text:  "see [#123](https://github.com/SpongePowered/SpongeForge/issues/123) and #124",
			owner: "SpongePowered", repo: "SpongeCommon", date: in2018,
			want: []string{
				"SpongePowered/SpongeForge#123 <- https://github.com/SpongePowered/SpongeForge/issues/123",
				"SpongePowered/Sponge#124 <- #124",
			},
		},
		{
			name:  "number after an equals sign is not a reference",
			text:  "See https://example.com/x?y=#12",
			owner: "SpongePowered", repo: "SpongeCommon", date: in2018,
		},
		// Shapes taken from real Sponge history.
		{
			name:  "bare number resolves to the containing repository",
			text:  "Refactor event integration between Forge and Sponge. Fixes #342, Fixes #343",
			owner: "SpongePowered", repo: "SpongeForge", date: in2015,
			want: []string{"SpongePowered/SpongeForge#342 <- #342", "SpongePowered/SpongeForge#343 <- #343"},
		},
		{
			name:  "squash suffix and merge subject",
			text:  "Merge pull request #12 from x/y\n\nfeat: thing (#4318)",
			owner: "SpongePowered", repo: "Sponge", date: in2022,
			want: []string{"SpongePowered/Sponge#12 <- #12", "SpongePowered/Sponge#4318 <- #4318"},
		},
		{
			name:  "SpongeCommon always means Sponge",
			text:  "Add *.launch files to .gitignore. Fixes SpongePowered/SpongeCommon#182",
			owner: "SpongePowered", repo: "SpongeForge", date: in2015,
			want: []string{"SpongePowered/Sponge#182 <- SpongePowered/SpongeCommon#182"},
		},
		{
			name:  "owner-less repository borrows the containing owner",
			text:  "Add Forge reachDistance attribute modifier support to entities (SpongeCommon#2513)",
			owner: "SpongePowered", repo: "SpongeForge", date: "2020-09-21T00:00:00Z",
			want: []string{"SpongePowered/Sponge#2513 <- SpongeCommon#2513"},
		},
		{
			name:  "Sponge written in 2015 meant SpongeForge",
			text:  "Fix tabcomplete with no args. Fixes SpongePowered/Sponge#253",
			owner: "SpongePowered", repo: "SpongeCommon", date: "2015-04-28T00:00:00Z",
			want: []string{"SpongePowered/SpongeForge#253 <- SpongePowered/Sponge#253"},
		},
		{
			name:  "Sponge written after the 2020 rename means Sponge",
			text:  "Add surrogate for checking removal TileEntities. Fixes SpongePowered/Sponge#3580.",
			owner: "SpongePowered", repo: "SpongeForge", date: in2022,
			want: []string{"SpongePowered/Sponge#3580 <- SpongePowered/Sponge#3580"},
		},
		{
			name:  "Sponge written between the renames is rejected",
			text:  "Fixes SpongePowered/Sponge#5 and Sponge#6",
			owner: "SpongePowered", repo: "SpongeForge", date: in2018,
		},
		{
			name:  "Sponge written with no commit date is rejected",
			text:  "Fixes SpongePowered/Sponge#5",
			owner: "SpongePowered", repo: "SpongeForge",
		},
		{
			// The stored repository is an identity, not a name someone typed:
			// a 2015 commit living in today's Sponge means that repository.
			name:  "containing repository is never date-aliased",
			text:  "Fixes #182",
			owner: "SpongePowered", repo: "Sponge", date: in2015,
			want: []string{"SpongePowered/Sponge#182 <- #182"},
		},
		{
			name:  "containing SpongeCommon submodule means Sponge",
			text:  "Fix player sleeping check. Resolves #368",
			owner: "SpongePowered", repo: "SpongeCommon", date: in2015,
			want: []string{"SpongePowered/Sponge#368 <- #368"},
		},
		{
			name:  "bare number with no commit date still resolves",
			text:  "Fixes #7",
			owner: "SpongePowered", repo: "SpongeAPI",
			want: []string{"SpongePowered/SpongeAPI#7 <- #7"},
		},
		{
			name:  "listed third-party repository",
			text:  "Works around MinecraftForge/MinecraftForge#4321",
			owner: "SpongePowered", repo: "SpongeForge", date: in2018,
			want: []string{"MinecraftForge/MinecraftForge#4321 <- MinecraftForge/MinecraftForge#4321"},
		},
		{
			name:  "matching is case-insensitive and stores the list spelling",
			text:  "see spongepowered/SPONGEFORGE#9",
			owner: "SpongePowered", repo: "Sponge", date: in2018,
			want: []string{"SpongePowered/SpongeForge#9 <- spongepowered/SPONGEFORGE#9"},
		},
		{
			name:  "duplicates collapse on the canonical key and keep the first spelling",
			text:  "Fixes #182, SpongePowered/SpongeCommon#182 and SpongeCommon#182",
			owner: "SpongePowered", repo: "Sponge", date: in2018,
			want: []string{"SpongePowered/Sponge#182 <- #182"},
		},

		// Rejected: outside the allowlist or not a repository at all.
		{
			name:  "mangled owner-only reference",
			text:  "Process block captures from dispensers. Fixes SpongePowered#1109",
			owner: "SpongePowered", repo: "SpongeCommon", date: "2017-03-01T00:00:00Z",
		},
		{
			name:  "unlisted and misspelt repositories",
			text:  "williewillus/Botania#12 SpongePoewred/SpongeForge#3 PR#4 SF#5",
			owner: "SpongePowered", repo: "Sponge", date: in2018,
		},
		{
			name: "unknown containing repository",
			text: "Fixes #12 and SpongeForge#13",
			date: in2018,
		},
		{
			name:  "fork owner is not the allowlisted owner",
			text:  "Fixes #12",
			owner: "someone", repo: "Sponge", date: in2018,
		},

		// Boundaries.
		{
			name:  "things that only look like references",
			text:  "&#123; page#12x a/b/c#1 #123456 #0 #012 color:#1a2b3c foo#12bar SpongePowered/#5 ..#3 x.git#4",
			owner: "SpongePowered", repo: "Sponge", date: in2018,
		},
		{
			name:  "punctuation around a reference",
			text:  "(#1) [#2] #3. #4, \"#5\" #6",
			owner: "SpongePowered", repo: "Sponge", date: in2018,
			want: []string{
				"SpongePowered/Sponge#1 <- #1", "SpongePowered/Sponge#2 <- #2", "SpongePowered/Sponge#3 <- #3",
				"SpongePowered/Sponge#4 <- #4", "SpongePowered/Sponge#5 <- #5", "SpongePowered/Sponge#6 <- #6",
			},
		},

		// Full URLs.
		{
			name:  "issue and pull URLs, text order preserved with shorthand",
			text:  "#1 then https://github.com/SpongePowered/SpongeAPI/issues/22 and HTTP://GitHub.com/SpongePowered/Mixin/pull/33#issuecomment-99 then #4",
			owner: "SpongePowered", repo: "Sponge", date: in2022,
			want: []string{
				"SpongePowered/Sponge#1 <- #1",
				"SpongePowered/SpongeAPI#22 <- https://github.com/SpongePowered/SpongeAPI/issues/22",
				"SpongePowered/Mixin#33 <- HTTP://GitHub.com/SpongePowered/Mixin/pull/33",
				"SpongePowered/Sponge#4 <- #4",
			},
		},
		{
			name:  "URLs go through the rename table",
			text:  "see https://github.com/SpongePowered/Sponge/issues/253",
			owner: "SpongePowered", repo: "SpongeCommon", date: "2015-04-28T00:00:00Z",
			want: []string{"SpongePowered/SpongeForge#253 <- https://github.com/SpongePowered/Sponge/issues/253"},
		},
		{
			name:  "URLs in brackets, quotes and next to each other",
			text:  "(https://github.com/SpongePowered/Sponge/issues/1) <https://github.com/SpongePowered/Sponge/pull/2> \"https://github.com/SpongePowered/Sponge/issues/3\" https://github.com/SpongePowered/Sponge/issues/4",
			owner: "SpongePowered", repo: "Sponge", date: in2022,
			want: []string{
				"SpongePowered/Sponge#1 <- https://github.com/SpongePowered/Sponge/issues/1",
				"SpongePowered/Sponge#2 <- https://github.com/SpongePowered/Sponge/pull/2",
				"SpongePowered/Sponge#3 <- https://github.com/SpongePowered/Sponge/issues/3",
				"SpongePowered/Sponge#4 <- https://github.com/SpongePowered/Sponge/issues/4",
			},
		},
		{
			name: "URL lookalikes and bad boundaries",
			text: strings.Join([]string{
				"https://github.com.evil.tld/SpongePowered/Sponge/issues/1",
				"https://evil@github.com/SpongePowered/Sponge/issues/2",
				"https://github.com@evil.tld/SpongePowered/Sponge/issues/3",
				"https://gist.github.com/SpongePowered/Sponge/issues/4",
				"https://github.com:443/SpongePowered/Sponge/issues/5",
				"https://github.com/SpongePowered/Sponge/issues/123456",
				"https://github.com/SpongePowered/Sponge/issues/12ab",
				"https://github.com/SpongePowered/Sponge/commit/7",
				"https://github.com/SpongePowered%2FSponge/issues/8",
				"xhttps://github.com/SpongePowered/Sponge/issues/9",
				"https://github.com/SpongePowered/../issues/10",
				"https://evil.tld/r?u=https://github.com/SpongePowered/Sponge/issues/11",
				"https://evil.tld/https://github.com/SpongePowered/Sponge/issues/12",
				"https://evil.tld/a-https://github.com/SpongePowered/Sponge/issues/13",
			}, " "),
			owner: "SpongePowered", repo: "Sponge", date: in2022,
		},
	}

	allow := domain.DefaultIssueRepoAllowlist()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var commitDate time.Time
			if tt.date != "" {
				commitDate = date(t, tt.date)
			}
			got := keyStrings(domain.ResolveIssueLookupKeys(tt.text, tt.owner, tt.repo, commitDate, allow))
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("lookup keys mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestResolveIssueLookupKeysCapsPerCommit(t *testing.T) {
	t.Parallel()

	var text strings.Builder
	for i := 1; i <= domain.MaxIssueReferencesPerCommit+20; i++ {
		text.WriteString("#" + strconv.Itoa(i) + " ")
	}
	keys := domain.ResolveIssueLookupKeys(text.String(), "SpongePowered", "Sponge", time.Time{}, domain.DefaultIssueRepoAllowlist())
	if len(keys) != domain.MaxIssueReferencesPerCommit {
		t.Fatalf("got %d keys, want %d", len(keys), domain.MaxIssueReferencesPerCommit)
	}
	// The cap keeps the first references in text order.
	if keys[0].Number != 1 || keys[len(keys)-1].Number != domain.MaxIssueReferencesPerCommit {
		t.Errorf("cap kept #%d..#%d, want #1..#%d", keys[0].Number, keys[len(keys)-1].Number, domain.MaxIssueReferencesPerCommit)
	}
}

func TestIssueLookupKeyCacheKey(t *testing.T) {
	t.Parallel()

	key := domain.IssueLookupKey{Repo: "SpongePowered/SpongeForge", Number: 342}
	if got, want := key.CacheKey(), "spongepowered/spongeforge#342"; got != want {
		t.Errorf("CacheKey() = %q, want %q", got, want)
	}
}

func TestParseIssueRepoAllowlist(t *testing.T) {
	t.Parallel()

	defaults := domain.DefaultIssueRepoAllowlist().Entries()
	tests := []struct {
		name       string
		raw        string
		want       []string
		wantSource string
		wantErr    bool
	}{
		{name: "unset uses the default", raw: "", want: defaults, wantSource: "default"},
		{name: "blank uses the default", raw: "  ", want: defaults, wantSource: "default"},
		{name: "none allows nothing", raw: " NONE ", wantSource: "none"},
		{
			name:       "trims, drops empties, de-duplicates case-insensitively",
			raw:        " SpongePowered/Sponge , ,spongepowered/sponge,Other/Repo.x,",
			want:       []string{"SpongePowered/Sponge", "Other/Repo.x"},
			wantSource: "variable",
		},
		{name: "missing owner", raw: "Sponge", wantSource: "malformed", wantErr: true},
		{name: "wildcard", raw: "SpongePowered/*", wantSource: "malformed", wantErr: true},
		{name: "dot-dot repository", raw: "SpongePowered/..", wantSource: "malformed", wantErr: true},
		{name: "git suffix", raw: "SpongePowered/Sponge.git", wantSource: "malformed", wantErr: true},
		{name: "extra path segment", raw: "SpongePowered/Sponge/issues", wantSource: "malformed", wantErr: true},
		{name: "one bad entry poisons the list", raw: "SpongePowered/Sponge,bad entry", wantSource: "malformed", wantErr: true},
		{name: "only separators", raw: ",,", wantSource: "malformed", wantErr: true},
		{
			name: "too many entries",
			raw: strings.Repeat("o/r", 1) + func() string {
				var b strings.Builder
				for i := range 40 {
					b.WriteString(",o/r" + strconv.Itoa(i))
				}
				return b.String()
			}(),
			wantSource: "malformed", wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			list, source, err := domain.ParseIssueRepoAllowlist(tt.raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if source != tt.wantSource {
				t.Errorf("source = %q, want %q", source, tt.wantSource)
			}
			if diff := cmp.Diff(tt.want, list.Entries()); diff != "" {
				t.Errorf("entries mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIssueRepoAllowlistLinks(t *testing.T) {
	t.Parallel()

	allow, _, err := domain.ParseIssueRepoAllowlist("SpongePowered/Sponge,SpongePowered/SpongeForge")
	if err != nil {
		t.Fatal(err)
	}
	stored := []domain.IssueReference{
		// Stored casing is not trusted: everything is rebuilt from the list.
		{Raw: "#182", Repo: "spongepowered/SPONGE", Number: 182, Kind: "issue", Title: "A title"},
		{Raw: "SpongeForge#9", Repo: "SpongePowered/SpongeForge", Number: 9, Kind: "pull"},
		// Dropped: not listed, path tricks, bad number, unknown kind falls back to issue.
		{Raw: "x", Repo: "MinecraftForge/MinecraftForge", Number: 1, Kind: "issue"},
		{Raw: "x", Repo: "SpongePowered/Sponge/../../evil", Number: 2, Kind: "issue"},
		{Raw: "x", Repo: "SpongePowered/Sponge", Number: 0, Kind: "issue"},
		{Raw: "x", Repo: "SpongePowered/Sponge", Number: 3, Kind: "javascript:alert(1)"},
	}

	want := []domain.IssueLink{
		{Repo: "SpongePowered/Sponge", Number: 182, Kind: "issue", Title: "A title",
			URL: "https://github.com/SpongePowered/Sponge/issues/182", Label: "Sponge#182"},
		{Repo: "SpongePowered/SpongeForge", Number: 9, Kind: "pull",
			URL: "https://github.com/SpongePowered/SpongeForge/issues/9", Label: "SpongeForge#9"},
		{Repo: "SpongePowered/Sponge", Number: 3, Kind: "issue",
			URL: "https://github.com/SpongePowered/Sponge/issues/3", Label: "Sponge#3"},
	}
	if diff := cmp.Diff(want, allow.Links(stored)); diff != "" {
		t.Errorf("links mismatch (-want +got):\n%s", diff)
	}

	if got := (domain.IssueRepoAllowlist{}).Links(stored); got != nil {
		t.Errorf("empty allowlist returned %d links, want none", len(got))
	}
}

func TestIssuePostdatesCommit(t *testing.T) {
	t.Parallel()

	commit := date(t, "2015-10-12T00:00:00Z")
	tests := []struct {
		name    string
		created time.Time
		commit  time.Time
		want    bool
	}{
		{name: "issue older than the commit", created: date(t, "2015-09-01T00:00:00Z"), commit: commit, want: false},
		{name: "issue opened within the grace period", created: date(t, "2015-10-25T00:00:00Z"), commit: commit, want: false},
		{name: "issue opened months later", created: date(t, "2016-03-01T00:00:00Z"), commit: commit, want: true},
		{name: "unknown commit date", created: date(t, "2016-03-01T00:00:00Z"), want: false},
		{name: "unknown creation date", commit: commit, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := domain.IssuePostdatesCommit(tt.created, tt.commit); got != tt.want {
				t.Errorf("IssuePostdatesCommit() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSanitizeIssueTitle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		title string
		want  string
	}{
		{name: "plain title is unchanged", title: "Crash when sleeping in the End", want: "Crash when sleeping in the End"},
		{name: "whitespace collapses and trims", title: "  a\t\tb\r\n" + string(rune(0xa0)) + "c  ", want: "a b c"},
		{name: "control characters are removed", title: "a\x00b\x1bc\x7f", want: "abc"},
		{name: "bidi overrides and zero-width characters are removed", title: "safe" + string(rune(0x202e)) + "gnp.exe" + string(rune(0x200b)) + string(rune(0x2066)) + "x", want: "safegnp.exex"},
		{name: "invalid UTF-8 is dropped", title: "ok\xff\xfeok", want: "okok"},
		{name: "markup is kept as text for the template to escape", title: `<script>alert("x")</script>`, want: `<script>alert("x")</script>`},
		{name: "long titles are capped", title: strings.Repeat("é", 500), want: strings.Repeat("é", 200)},
		{name: "cap does not leave a trailing space", title: strings.Repeat("a", 199) + " b", want: strings.Repeat("a", 199)},
		{name: "empty stays empty", title: " \t ", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := domain.SanitizeIssueTitle(tt.title); got != tt.want {
				t.Errorf("SanitizeIssueTitle() = %q, want %q", got, tt.want)
			}
		})
	}
}

var issueResolutionPredicate = regexp.MustCompile(
	`COALESCE\(\(commit_body->'issueResolution'->>'schema'\)::int,\s*0\)\s*<\s*(\d+)`,
)

// TestIssueResolutionSchemaMatchesSQL keeps domain.IssueResolutionSchema in
// lockstep with the literal in ListVersionsNeedingIssueResolution and
// idx_versions_issue_refs_unresolved, for the reasons spelled out on
// TestAuthorResolutionSchemaMatchesSQL.
func TestIssueResolutionSchemaMatchesSQL(t *testing.T) {
	t.Parallel()

	want := strconv.Itoa(domain.IssueResolutionSchema)
	for _, name := range []string{"query.sql", "schema.sql"} {
		path := filepath.Join("..", "..", "db", name)
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}

		matches := issueResolutionPredicate.FindAllStringSubmatch(string(content), -1)
		if len(matches) == 0 {
			t.Fatalf("%s: issue resolution schema predicate not found; "+
				"if the predicate changed shape, update issueResolutionPredicate", path)
		}
		for _, match := range matches {
			if match[1] != want {
				t.Errorf("%s: schema literal is %s, want %s from domain.IssueResolutionSchema; "+
					"bumping the constant also needs a migration replacing idx_versions_issue_refs_unresolved",
					path, match[1], want)
			}
		}
	}
}
