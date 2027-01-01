package activity_test

import (
	"context"
	"encoding/json"
	"errors"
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

func (r fixedRepoReader) ComputeChangelog(context.Context, string, string, string, ...string) ([]gitcache.CommitDetails, bool, error) {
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

// partialCache is a git cache that holds some repositories and some commits.
// A clone or fetch brings in the commits listed in upstream. Calling any other
// method of the embedded nil interface panics.
type partialCache struct {
	gitcache.RepoReader
	cloned     map[string]bool // by repository URL
	commits    map[string]bool // by SHA
	upstream   []string
	networkErr error
	network    *int // clones and fetches made
}

func (c *partialCache) ResolveRepo(_ context.Context, repoURL string) (string, error) {
	if !c.cloned[repoURL] {
		return "", errors.New("repo not cloned: " + repoURL)
	}
	return "handle:" + repoURL, nil
}

func (c *partialCache) EnsureCloned(_ context.Context, repoURL string) (string, error) {
	*c.network++
	if c.networkErr != nil {
		return "", c.networkErr
	}
	c.cloned[repoURL] = true
	for _, sha := range c.upstream {
		c.commits[sha] = true
	}
	return "handle:" + repoURL, nil
}

func (c *partialCache) GetCommitDetails(_ context.Context, _, sha string) (*gitcache.CommitDetails, error) {
	if !c.commits[sha] {
		return nil, errors.New("object not found")
	}
	return &gitcache.CommitDetails{Sha: sha}, nil
}

func TestGitActivities_ResolveRepo(t *testing.T) {
	t.Parallel()

	const repoURL = "https://github.com/SpongePowered/SpongeCommon.git"

	tests := []struct {
		name        string
		cloned      bool
		have        []string // commits in the clone
		upstream    []string // commits a clone or fetch brings in
		networkErr  error
		ask         []string
		wantNetwork int
		wantErr     bool
	}{
		{name: "clone holds every commit: no network", cloned: true, have: []string{"a", "b"}, ask: []string{"a", "b"}, wantNetwork: 0},
		{name: "clone present and no commit asked for: no network", cloned: true, wantNetwork: 0},
		{name: "empty SHAs are not looked for", cloned: true, ask: []string{"", ""}, wantNetwork: 0},
		{name: "missing clone is cloned", cloned: false, upstream: []string{"a", "b"}, ask: []string{"a", "b"}, wantNetwork: 1},
		{name: "missing clone is cloned even with no commit asked for", cloned: false, wantNetwork: 1},
		{name: "clone that lacks a commit is fetched once", cloned: true, have: []string{"a"}, upstream: []string{"b"}, ask: []string{"a", "b"}, wantNetwork: 1},
		{name: "commit gone upstream: fetched once, path still returned", cloned: true, have: []string{"a"}, ask: []string{"a", "gone"}, wantNetwork: 1},
		{name: "clone fails", cloned: false, networkErr: errors.New("could not resolve host"), ask: []string{"a"}, wantNetwork: 1, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			network := 0
			cache := &partialCache{
				cloned:     map[string]bool{repoURL: tt.cloned},
				commits:    map[string]bool{},
				upstream:   tt.upstream,
				networkErr: tt.networkErr,
				network:    &network,
			}
			for _, sha := range tt.have {
				cache.commits[sha] = true
			}

			a := &activity.GitActivities{Cache: cache}
			got, err := a.ResolveRepo(t.Context(), activity.ResolveRepoInput{RepoURL: repoURL, Commits: tt.ask})

			if network != tt.wantNetwork {
				t.Errorf("clones and fetches: got %d, want %d", network, tt.wantNetwork)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := &activity.EnsureRepoClonedOutput{LocalPath: "handle:" + repoURL}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("output (-want +got):\n%s", diff)
			}
		})
	}
}
