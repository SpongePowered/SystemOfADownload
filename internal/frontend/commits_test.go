package frontend

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/spongepowered/systemofadownload/internal/domain"
)

func TestLinkifyBody(t *testing.T) {
	t.Parallel()

	link := func(url string) string {
		return `<a href="` + url + `" target="_blank" rel="noopener noreferrer">` + url + `</a>`
	}
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "plain text is escaped", body: `a <b> & "c"`, want: `a &lt;b&gt; &amp; &#34;c&#34;`},
		{
			name: "urls on their own lines",
			body: "See: https://minecraft.wiki/w/Java_Edition_1.21.10\nSee: https://maven.neoforged.net/a-changelog.txt",
			want: "See: " + link("https://minecraft.wiki/w/Java_Edition_1.21.10") +
				"\nSee: " + link("https://maven.neoforged.net/a-changelog.txt"),
		},
		{name: "sentence punctuation stays outside", body: "(see https://example.com/a).", want: "(see " + link("https://example.com/a") + ")."},
		{name: "a bracket the url opened stays inside", body: "https://minecraft.wiki/w/Tick_(disambiguation)", want: link("https://minecraft.wiki/w/Tick_(disambiguation)")},
		{name: "query string is escaped", body: "https://example.com/?a=1&b=2", want: link("https://example.com/?a=1&amp;b=2")},
		{name: "other schemes are not linked", body: "javascript:alert(1) ftp://x", want: "javascript:alert(1) ftp://x"},
		{name: "markup cannot ride along", body: `https://example.com/"onmouseover="x <script>`, want: link("https://example.com/") + `&#34;onmouseover=&#34;x &lt;script&gt;`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tt.want, string(linkifyBody(tt.body))); diff != "" {
				t.Errorf("linkifyBody mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// expandControlRE captures the body behind each commit's expand control.
var expandControlRE = regexp.MustCompile(
	`(?s)<details>\s*<summary class="ellipsis-btn">[^<]*</summary>\s*<pre class="commit-message">(.*?)</pre>`,
)

// TestDownloadsChangelogExpandControls renders stored commit data through the
// real downloads template: every changelog commit with a body of its own gets
// an expand control, not only the head commit.
func TestDownloadsChangelogExpandControls(t *testing.T) {
	t.Parallel()

	assets, err := BuildAssetManifest(staticFS, "static")
	if err != nil {
		t.Fatal(err)
	}
	templates, err := ParseTemplates(assets)
	if err != nil {
		t.Fatal(err)
	}

	withChangelog := func(commits ...domain.CommitSummary) domain.CommitInfo {
		return domain.CommitInfo{
			Sha:        "head",
			Repository: "https://github.com/SpongePowered/Sponge",
			EnrichedAt: "2026-12-18T00:00:00Z",
			Message:    "Fix thing",
			Body:       "Head body",
			Changelog:  &domain.Changelog{Commits: commits},
		}
	}

	tests := []struct {
		name       string
		info       domain.CommitInfo
		wantBodies []string // one per expand control, in page order
		wantText   string   // must appear on the page when set
	}{
		{
			name: "every changelog commit with a body gets a control",
			info: withChangelog(
				domain.CommitSummary{Sha: "head", Message: "Fix thing", Body: "Head body"},
				domain.CommitSummary{Sha: "second", Message: "Second", Body: "Why the second change"},
				domain.CommitSummary{Sha: "third", Message: "Third", Body: "Why the third change"},
			),
			wantBodies: []string{"Head body", "Why the second change", "Why the third change"},
		},
		{
			name: "subject-only commits get none and a body opening with the subject stays whole",
			info: withChangelog(
				domain.CommitSummary{Sha: "head", Message: "Fix thing", Body: "Head body"},
				domain.CommitSummary{Sha: "plain", Message: "Plain"},
				domain.CommitSummary{Sha: "bump", Message: "Bump", Body: "Bump SpongeAPI for the fix"},
			),
			wantBodies: []string{"Head body", "Bump SpongeAPI for the fix"},
		},
		{
			name: "changelog stored before bodies were kept still shows the head body",
			info: withChangelog(
				domain.CommitSummary{Sha: "head", Message: "Fix thing"},
				domain.CommitSummary{Sha: "second", Message: "Second"},
			),
			wantBodies: []string{"Head body"},
		},
		{
			name: "submodule commits with a body get a control too",
			info: domain.CommitInfo{
				Sha: "head", Repository: "https://github.com/SpongePowered/Sponge", EnrichedAt: "2026-12-18T00:00:00Z",
				Message: "Bump SpongeAPI",
				Changelog: &domain.Changelog{
					Commits: []domain.CommitSummary{{Sha: "head", Message: "Bump SpongeAPI"}},
					SubmoduleChangelogs: map[string]*domain.Changelog{
						"https://github.com/SpongePowered/SpongeAPI": {Commits: []domain.CommitSummary{
							{Sha: "api1", Message: "API change", Body: "Why the API changed"},
							{Sha: "api2", Message: "Plain"},
						}},
					},
				},
			},
			wantBodies: []string{"Why the API changed"},
		},
		{
			name: "urls in main and submodule bodies are rendered as links",
			info: domain.CommitInfo{
				Sha: "head", Repository: "https://github.com/SpongePowered/Sponge", EnrichedAt: "2026-12-18T00:00:00Z",
				Message: "Bump SpongeAPI",
				Changelog: &domain.Changelog{
					Commits: []domain.CommitSummary{
						{Sha: "head", Message: "Bump SpongeAPI", Body: "See https://example.com/main?a=1&b=2 <b>"},
					},
					SubmoduleChangelogs: map[string]*domain.Changelog{
						"https://github.com/SpongePowered/SpongeAPI": {Commits: []domain.CommitSummary{
							{Sha: "api1", Message: "API change", Body: "See https://example.com/api."},
						}},
					},
				},
			},
			wantBodies: []string{
				`See <a href="https://example.com/main?a=1&amp;b=2" target="_blank" rel="noopener noreferrer">` +
					`https://example.com/main?a=1&amp;b=2</a> &lt;b&gt;`,
				`See <a href="https://example.com/api" target="_blank" rel="noopener noreferrer">` +
					`https://example.com/api</a>.`,
			},
		},
		{
			name: "a bump's submodule commits nest under it, down to the submodule's own submodule",
			info: domain.CommitInfo{
				Sha: "head", Repository: "https://github.com/SpongePowered/SpongeVanilla", EnrichedAt: "2026-12-18T00:00:00Z",
				Message: "Fix thing",
				Changelog: &domain.Changelog{
					Commits: []domain.CommitSummary{
						{Sha: "head", Message: "Fix thing", Body: "Head body"},
						{Sha: "bump", Message: "Bump SpongeCommon", SubmoduleChangelogs: map[string]*domain.Changelog{
							"https://github.com/SpongePowered/SpongeCommon": {Commits: []domain.CommitSummary{
								{Sha: "c1", Message: "Bump SpongeAPI", Body: "Common bump body", SubmoduleChangelogs: map[string]*domain.Changelog{
									"https://github.com/SpongePowered/SpongeAPI": {Commits: []domain.CommitSummary{
										{Sha: "a1", Message: "API change", Body: "API body"},
									}},
								}},
							}},
						}},
						{Sha: "older", Message: "Older", Body: "Older body"},
					},
					// Only the nested submodule has commits no bump claims.
					SubmoduleChangelogs: map[string]*domain.Changelog{
						"https://github.com/SpongePowered/SpongeCommon": {SubmoduleChangelogs: map[string]*domain.Changelog{
							"https://github.com/SpongePowered/SpongeAPI": {Commits: []domain.CommitSummary{
								{Sha: "a9", Message: "Merged API change", Body: "Leftover body"},
							}},
						}},
					},
				},
			},
			wantBodies: []string{"Head body", "Common bump body", "API body", "Older body", "Leftover body"},
		},
		{
			name: "the show-more link counts the commits beyond the first five",
			info: withChangelog(
				domain.CommitSummary{Sha: "head", Message: "Fix thing"},
				domain.CommitSummary{Sha: "2", Message: "2"},
				domain.CommitSummary{Sha: "3", Message: "3"},
				domain.CommitSummary{Sha: "4", Message: "4"},
				domain.CommitSummary{Sha: "5", Message: "5"},
				domain.CommitSummary{Sha: "6", Message: "6"},
				domain.CommitSummary{Sha: "7", Message: "7"},
			),
			wantBodies: []string{"Head body"},
			wantText:   "Show 2 older commits.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			raw, err := json.Marshal(tt.info)
			if err != nil {
				t.Fatal(err)
			}
			commits, submodules, _ := parseCommitBody(raw, domain.IssueRepoAllowlist{})
			page := &DownloadsPage{
				Platform: PlatformConfig{ID: "spongevanilla"},
				Builds:   []BuildDetail{{Version: "1.0", Commits: commits, Submodules: submodules}},
			}

			var out bytes.Buffer
			if err := templates.RenderDownloads(&out, &PageData{Page: page}); err != nil {
				t.Fatal(err)
			}
			var gotBodies []string
			for _, match := range expandControlRE.FindAllStringSubmatch(out.String(), -1) {
				gotBodies = append(gotBodies, match[1])
			}
			if diff := cmp.Diff(tt.wantBodies, gotBodies); diff != "" {
				t.Errorf("expand controls mismatch (-want +got):\n%s", diff)
			}
			if !strings.Contains(out.String(), tt.wantText) {
				t.Errorf("page does not contain %q", tt.wantText)
			}
		})
	}
}

func TestCommitAuthorDisplay(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		author   *domain.CommitAuthor
		wantName string
		wantLink string
	}{
		{name: "GitHub username preferred", author: &domain.CommitAuthor{Name: "Mona Lisa", GitHubUsername: "octocat"}, wantName: "octocat", wantLink: "https://github.com/octocat"},
		{name: "Git name fallback", author: &domain.CommitAuthor{Name: "Mona Lisa"}, wantName: "Mona Lisa"},
		{name: "unknown author", wantName: "Unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			name, link := commitAuthorDisplay(tt.author)
			if name != tt.wantName || link != tt.wantLink {
				t.Errorf("commitAuthorDisplay() = (%q, %q), want (%q, %q)", name, link, tt.wantName, tt.wantLink)
			}
		})
	}
}
