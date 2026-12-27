package httpapi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/spongepowered/systemofadownload/internal/app"
	"github.com/spongepowered/systemofadownload/internal/domain"
)

// apiCommit is the part of the JSON commit shape these tests read.
type apiCommit struct {
	Sha        string `json:"sha"`
	References []struct {
		Repo   string `json:"repo"`
		Number int    `json:"number"`
		Kind   string `json:"kind"`
		URL    string `json:"url"`
		Title  string `json:"title"`
	} `json:"references"`
}

type apiVersionInfo struct {
	Commit struct {
		Commits []struct {
			Commit           apiCommit   `json:"commit"`
			SubmoduleCommits []apiCommit `json:"submoduleCommits"`
		} `json:"commits"`
	} `json:"commit"`
}

// summarise renders a commit as "sha: Repo#N kind [title] url, ...".
func summarise(commit apiCommit) string {
	var refs []string
	for _, ref := range commit.References {
		refs = append(refs, strings.TrimSpace(strings.Join([]string{
			ref.Repo + "#" + jsonNumber(ref.Number), ref.Kind, ref.Title, ref.URL,
		}, " ")))
	}
	return commit.Sha + ": " + strings.Join(refs, ", ")
}

func jsonNumber(n int) string {
	encoded, _ := json.Marshal(n)
	return string(encoded)
}

func TestBuildVersionInfoResponseIssueReferences(t *testing.T) {
	t.Parallel()

	// Stored casing and anything else in the stored row is not trusted: the
	// response is rebuilt from the server's own allowlist.
	subject := domain.IssueReference{Raw: "#182", Repo: "spongepowered/SPONGE", Number: 182, Kind: "issue", Title: "From the subject"}
	body := domain.IssueReference{Raw: "SpongeForge#9", Repo: "SpongePowered/SpongeForge", Number: 9, Kind: "pull"}
	thirdParty := domain.IssueReference{Raw: "x", Repo: "MinecraftForge/MinecraftForge", Number: 4321, Kind: "issue", Title: "Third party"}
	api7 := domain.IssueReference{Raw: "#7", Repo: "SpongePowered/SpongeAPI", Number: 7, Kind: "pull", Title: "API change"}

	withChangelog := func(firstSha string) domain.CommitInfo {
		return domain.CommitInfo{
			Sha: "head", Repository: "https://github.com/SpongePowered/Sponge",
			Message: "Fix thing", References: []domain.IssueReference{subject, body},
			Changelog: &domain.Changelog{
				Commits: []domain.CommitSummary{
					{Sha: firstSha, Message: "Fix thing", References: []domain.IssueReference{subject}},
					{Sha: "older", Message: "Older", References: []domain.IssueReference{thirdParty}},
					{Sha: "plain", Message: "Plain"},
				},
				SubmoduleChangelogs: map[string]*domain.Changelog{
					"https://github.com/SpongePowered/SpongeAPI.git": {
						Commits: []domain.CommitSummary{{Sha: "api", Message: "API", References: []domain.IssueReference{api7}}},
					},
				},
			},
		}
	}
	spongeOnly, _, err := domain.ParseIssueRepoAllowlist("SpongePowered/Sponge")
	if err != nil {
		t.Fatal(err)
	}

	const (
		wantSubject    = "SpongePowered/Sponge#182 issue From the subject https://github.com/SpongePowered/Sponge/issues/182"
		wantBody       = "SpongePowered/SpongeForge#9 pull  https://github.com/SpongePowered/SpongeForge/issues/9"
		wantThirdParty = "MinecraftForge/MinecraftForge#4321 issue Third party https://github.com/MinecraftForge/MinecraftForge/issues/4321"
		wantAPI        = "SpongePowered/SpongeAPI#7 pull API change https://github.com/SpongePowered/SpongeAPI/issues/7"
	)

	tests := []struct {
		name           string
		info           domain.CommitInfo
		allow          domain.IssueRepoAllowlist
		wantCommits    []string
		wantSubmodules []string
		// wantNoField asserts the references key is absent from the JSON.
		wantNoField bool
	}{
		{
			name: "head commit without a changelog",
			info: domain.CommitInfo{
				Sha: "head", Repository: "https://github.com/SpongePowered/Sponge",
				Message: "Fix thing", References: []domain.IssueReference{subject, body},
			},
			allow:       domain.DefaultIssueRepoAllowlist(),
			wantCommits: []string{"head: " + wantSubject + ", " + wantBody},
		},
		{
			name:           "first changelog commit carries the head commit's references when it is the head commit",
			info:           withChangelog("head"),
			allow:          domain.DefaultIssueRepoAllowlist(),
			wantCommits:    []string{"head: " + wantSubject + ", " + wantBody, "older: " + wantThirdParty, "plain: "},
			wantSubmodules: []string{"api: " + wantAPI},
		},
		{
			name:           "first changelog commit keeps its own references when it is a different commit",
			info:           withChangelog("not-head"),
			allow:          domain.DefaultIssueRepoAllowlist(),
			wantCommits:    []string{"not-head: " + wantSubject, "older: " + wantThirdParty, "plain: "},
			wantSubmodules: []string{"api: " + wantAPI},
		},
		{
			name:           "references to unlisted repositories are not returned",
			info:           withChangelog("head"),
			allow:          spongeOnly,
			wantCommits:    []string{"head: " + wantSubject, "older: ", "plain: "},
			wantSubmodules: []string{"api: "},
		},
		{
			// Also a handler built without WithIssueRepos: it fails closed.
			name:           "empty allowlist returns no references at all",
			info:           withChangelog("head"),
			wantCommits:    []string{"head: ", "older: ", "plain: "},
			wantSubmodules: []string{"api: "},
			wantNoField:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			commitBody, err := json.Marshal(tt.info)
			if err != nil {
				t.Fatal(err)
			}
			response := buildVersionInfoResponse(&app.VersionDetail{
				GroupID: "org.spongepowered", ArtifactID: "spongevanilla", Version: "1.0",
				CommitBody: commitBody,
			}, tt.allow)

			encoded, err := json.Marshal(response)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantNoField && strings.Contains(string(encoded), `"references"`) {
				t.Errorf("response contains a references key: %s", encoded)
			}
			if strings.Contains(string(encoded), `"raw"`) {
				t.Errorf("response exposes the stored raw spelling: %s", encoded)
			}

			var decoded apiVersionInfo
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			var commits, submodules []string
			for _, entry := range decoded.Commit.Commits {
				commits = append(commits, summarise(entry.Commit))
				for _, sub := range entry.SubmoduleCommits {
					submodules = append(submodules, summarise(sub))
				}
			}
			if diff := cmp.Diff(tt.wantCommits, commits); diff != "" {
				t.Errorf("commit references mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.wantSubmodules, submodules); diff != "" {
				t.Errorf("submodule commit references mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHandlerWithoutIssueReposFailsClosed(t *testing.T) {
	t.Parallel()

	handler := NewHandler(nil, nil, nil)
	if got := handler.issueRepos.Entries(); len(got) != 0 {
		t.Errorf("a handler built without WithIssueRepos allows %v, want nothing", got)
	}
	if got := handler.WithIssueRepos(domain.DefaultIssueRepoAllowlist()).issueRepos.Entries(); len(got) == 0 {
		t.Error("WithIssueRepos did not set the allowlist")
	}
}
