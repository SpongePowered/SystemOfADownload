package activity_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/spongepowered/systemofadownload/internal/activity"
	"github.com/spongepowered/systemofadownload/internal/gitcache"
)

// fixedRepoReader answers the two read calls from fixed data. Calling any
// other method of the embedded nil interface panics.
type fixedRepoReader struct {
	gitcache.RepoReader
	commits []gitcache.CommitDetails
}

func (r fixedRepoReader) ComputeChangelog(context.Context, string, string, string) ([]gitcache.CommitDetails, bool, error) {
	return r.commits, false, nil
}

func (r fixedRepoReader) GetCommitDetails(context.Context, string, string) (*gitcache.CommitDetails, error) {
	return &r.commits[0], nil
}

func TestGitActivities_CommitText(t *testing.T) {
	t.Parallel()

	// 2048 bytes that JSON writes as six bytes each: the worst case of the
	// per-body cap in gitcache.
	hostile := strings.Repeat("<", 2048)

	tests := []struct {
		name    string
		commits []gitcache.CommitDetails
		check   func(t *testing.T, got []activity.ChangelogCommit)
	}{
		{
			name: "NUL bytes are removed",
			commits: []gitcache.CommitDetails{
				{Sha: "a", Message: "sub\x00ject", Body: "bo\x00dy", AuthorName: "na\x00me"},
			},
			check: func(t *testing.T, got []activity.ChangelogCommit) {
				want := []activity.ChangelogCommit{{Sha: "a", Message: "subject", Body: "body", AuthorName: "name"}}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("commits (-want +got):\n%s", diff)
				}
			},
		},
		{
			name: "ordinary bodies are all kept",
			commits: func() []gitcache.CommitDetails {
				commits := make([]gitcache.CommitDetails, gitcache.MaxChangelogCommits)
				for i := range commits {
					commits[i] = gitcache.CommitDetails{Sha: "a", Message: "subject", Body: strings.Repeat("word ", 80)}
				}
				return commits
			}(),
			check: func(t *testing.T, got []activity.ChangelogCommit) {
				for i := range got {
					if got[i].Body == "" {
						t.Fatalf("commit %d lost its body", i)
					}
				}
			},
		},
		{
			name: "bodies past the budget are dropped, subjects kept",
			commits: func() []gitcache.CommitDetails {
				commits := make([]gitcache.CommitDetails, gitcache.MaxChangelogCommits)
				for i := range commits {
					commits[i] = gitcache.CommitDetails{Sha: "a", Message: "subject", Body: hostile}
				}
				return commits
			}(),
			check: func(t *testing.T, got []activity.ChangelogCommit) {
				encoded, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				// Well under Temporal's 2 MB, with room for submodule changelogs.
				if len(encoded) > 512<<10 {
					t.Errorf("changelog is %d bytes of JSON, want at most %d", len(encoded), 512<<10)
				}
				if got[0].Body != hostile {
					t.Error("the first commit lost its body although the budget was not spent")
				}
				last := got[len(got)-1]
				if last.Body != "" || last.Message != "subject" {
					t.Errorf("last commit: body %d bytes, subject %q; want no body and the subject kept", len(last.Body), last.Message)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			a := &activity.GitActivities{Cache: fixedRepoReader{commits: tt.commits}}
			out, err := a.ComputeChangelog(t.Context(), activity.ComputeChangelogInput{})
			if err != nil {
				t.Fatal(err)
			}
			tt.check(t, out.Commits)
		})
	}

	t.Run("head commit has NUL bytes removed", func(t *testing.T) {
		t.Parallel()
		a := &activity.GitActivities{Cache: fixedRepoReader{commits: []gitcache.CommitDetails{
			{Sha: "a", Message: "sub\x00ject", Body: "bo\x00dy", AuthorName: "na\x00me"},
		}}}
		got, err := a.GetCommitDetails(t.Context(), activity.GetCommitDetailsInput{})
		if err != nil {
			t.Fatal(err)
		}
		want := &activity.GetCommitDetailsOutput{Sha: "a", Message: "subject", Body: "body", AuthorName: "name"}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("details (-want +got):\n%s", diff)
		}
	})
}
