package frontend

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/spongepowered/systemofadownload/internal/domain"
)

func ref(repo string, number int, title string) domain.IssueReference {
	return domain.IssueReference{Raw: "raw", Repo: repo, Number: number, Kind: domain.IssueKindIssue, Title: title}
}

// labels renders each entry's chips as "message: Label|Label".
func labels(entries []CommitEntry) []string {
	var out []string
	for i := range entries {
		var chips []string
		for _, link := range entries[i].References {
			chips = append(chips, link.Label)
		}
		out = append(out, entries[i].Message+": "+strings.Join(chips, "|"))
	}
	return out
}

func TestParseCommitBodyIssueReferences(t *testing.T) {
	t.Parallel()

	const spongeAPI = "https://github.com/SpongePowered/SpongeAPI.git"
	headRefs := []domain.IssueReference{
		ref("SpongePowered/Sponge", 182, "From the subject"),
		ref("SpongePowered/SpongeForge", 9, "From the body"),
	}
	withChangelog := func(firstSha string) domain.CommitInfo {
		return domain.CommitInfo{
			Sha: "head", Repository: "https://github.com/SpongePowered/Sponge", EnrichedAt: "2026-11-17T00:00:00Z",
			Message: "Fix thing", Body: "Fix thing\n\nSee SpongeForge#9", References: headRefs,
			Changelog: &domain.Changelog{
				Commits: []domain.CommitSummary{
					{Sha: firstSha, Message: "Fix thing", References: headRefs[:1]},
					{Sha: "older", Message: "Older", References: []domain.IssueReference{ref("MinecraftForge/MinecraftForge", 4321, "Third party")}},
					{Sha: "plain", Message: "Plain"},
				},
				SubmoduleChangelogs: map[string]*domain.Changelog{
					spongeAPI: {Commits: []domain.CommitSummary{
						{Sha: "api", Message: "API", References: []domain.IssueReference{ref("SpongePowered/SpongeAPI", 7, "API change")}},
					}},
				},
			},
		}
	}
	spongeOnly, _, err := domain.ParseIssueRepoAllowlist("SpongePowered/Sponge")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name           string
		info           domain.CommitInfo
		allow          domain.IssueRepoAllowlist
		wantCommits    []string
		wantSubmodules []string
	}{
		{
			name: "head commit without a changelog shows its own references",
			info: domain.CommitInfo{
				Sha: "head", EnrichedAt: "2026-11-17T00:00:00Z", Message: "Fix thing", References: headRefs,
			},
			allow:       domain.DefaultIssueRepoAllowlist(),
			wantCommits: []string{"Fix thing: Sponge#182|SpongeForge#9"},
		},
		{
			// A changelog entry only knows the subject; the head commit also
			// knows the body. Without this the body's references never render.
			name:           "first changelog entry takes the head commit's fuller set when it is the head commit",
			info:           withChangelog("head"),
			allow:          domain.DefaultIssueRepoAllowlist(),
			wantCommits:    []string{"Fix thing: Sponge#182|SpongeForge#9", "Older: MinecraftForge#4321", "Plain: "},
			wantSubmodules: []string{"API: SpongeAPI#7"},
		},
		{
			name:           "first changelog entry keeps its own references when it is a different commit",
			info:           withChangelog("not-head"),
			allow:          domain.DefaultIssueRepoAllowlist(),
			wantCommits:    []string{"Fix thing: Sponge#182", "Older: MinecraftForge#4321", "Plain: "},
			wantSubmodules: []string{"API: SpongeAPI#7"},
		},
		{
			name:           "stored references to unlisted repositories are dropped",
			info:           withChangelog("head"),
			allow:          spongeOnly,
			wantCommits:    []string{"Fix thing: Sponge#182", "Older: ", "Plain: "},
			wantSubmodules: []string{"API: "},
		},
		{
			name:           "empty allowlist is the kill switch",
			info:           withChangelog("head"),
			wantCommits:    []string{"Fix thing: ", "Older: ", "Plain: "},
			wantSubmodules: []string{"API: "},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			raw, err := json.Marshal(tt.info)
			if err != nil {
				t.Fatal(err)
			}
			commits, submodules, _ := parseCommitBody(raw, tt.allow)
			if diff := cmp.Diff(tt.wantCommits, labels(commits)); diff != "" {
				t.Errorf("commit chips mismatch (-want +got):\n%s", diff)
			}
			var gotSubmodules []string
			for _, submodule := range submodules {
				gotSubmodules = append(gotSubmodules, labels(submodule.Commits)...)
			}
			if diff := cmp.Diff(tt.wantSubmodules, gotSubmodules); diff != "" {
				t.Errorf("submodule chips mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestDownloadsTemplateEscapesIssueReferences renders hostile reference data
// through the real downloads template. The page has no Content-Security-Policy,
// so html/template's contextual escaping is the only layer.
func TestDownloadsTemplateEscapesIssueReferences(t *testing.T) {
	t.Parallel()

	assets, err := BuildAssetManifest(staticFS, "static")
	if err != nil {
		t.Fatal(err)
	}
	templates, err := ParseTemplates(assets)
	if err != nil {
		t.Fatal(err)
	}

	hostile := []domain.IssueLink{
		{Label: "Sponge#1", URL: "https://github.com/SpongePowered/Sponge/issues/1", Title: `"><script>alert(1)</script>`},
		{Label: "Sponge#2", URL: "https://github.com/SpongePowered/Sponge/issues/2", Title: `" onmouseover="alert(2)`},
		{Label: `<img src=x onerror=alert(3)>`, URL: "javascript:alert(4)", Title: "label and URL are rebuilt from the allowlist, but must be safe regardless"},
		{Label: "Sponge#5", URL: "https://github.com/SpongePowered/Sponge/issues/5"},
	}
	page := &DownloadsPage{
		Platform: PlatformConfig{ID: "spongevanilla"},
		Builds: []BuildDetail{{
			Version: "1.0",
			Commits: []CommitEntry{{Message: "Main commit", References: hostile}},
			Submodules: []SubmoduleChangelog{{
				Name:    "SpongeAPI",
				Commits: []CommitEntry{{Message: "Submodule commit", References: hostile[:1]}},
			}},
		}},
	}

	var out bytes.Buffer
	if err := templates.RenderDownloads(&out, &PageData{Page: page}); err != nil {
		t.Fatal(err)
	}
	html := out.String()

	for _, forbidden := range []string{
		"<script>alert(1)",
		`onmouseover="alert(2)`,
		"<img src=x",
		`href="javascript:`,
	} {
		if strings.Contains(html, forbidden) {
			t.Errorf("rendered page contains unescaped %q", forbidden)
		}
	}
	for _, wanted := range []string{
		// Attribute context: quotes and angle brackets are entity-encoded.
		`title="&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;"`,
		`title="&#34; onmouseover=&#34;alert(2)"`,
		// A reference with no title gets no title attribute at all.
		`<a class="issue-ref" href="https://github.com/SpongePowered/Sponge/issues/5" target="_blank" rel="noopener noreferrer">Sponge#5</a>`,
	} {
		if !strings.Contains(html, wanted) {
			t.Errorf("rendered page lacks %q", wanted)
		}
	}
	if got := strings.Count(html, `class="issue-refs"`); got != 2 {
		t.Errorf("rendered %d chip groups, want 2 (main and submodule commit)", got)
	}
	if strings.Contains(html, "aria-label") && strings.Contains(html, `class="issue-ref" aria-label`) {
		t.Error("chips must not carry aria-label: it would make an untrusted title the link's name")
	}
}
