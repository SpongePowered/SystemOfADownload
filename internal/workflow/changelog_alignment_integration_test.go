package workflow_test

import (
	"encoding/json"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/jackc/pgx/v5/pgxpool"
	sdkactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"

	"github.com/spongepowered/systemofadownload/internal/activity"
	"github.com/spongepowered/systemofadownload/internal/db"
	"github.com/spongepowered/systemofadownload/internal/domain"
	"github.com/spongepowered/systemofadownload/internal/gitcache"
	"github.com/spongepowered/systemofadownload/internal/repository"
	"github.com/spongepowered/systemofadownload/internal/testutil"
	"github.com/spongepowered/systemofadownload/internal/workflow"
)

// These tests run the real changelog path end to end: Postgres, fixture git
// repositories, the git cache, the activities and the workflows. Nothing in
// that path is mocked. Each case states the git history, the builds and the
// exact commit subjects every build's changelog must list.

// fixtureHost is the URL prefix fixture repositories are registered under. The
// git cache derives its on-disk layout from the URL's host and path, which a
// Windows path or a file:// URL cannot provide, so TestMain makes git rewrite
// this prefix to the system temp directory. No request leaves the machine.
const fixtureHost = "https://changelog-fixture.test/"

const (
	fixtureGroup    = "org.example"
	fixtureArtifact = "example"
)

func TestMain(m *testing.M) {
	tempDir := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(os.TempDir()), "/")}
	for key, value := range map[string]string{
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "url." + tempDir.String() + "/.insteadOf",
		"GIT_CONFIG_VALUE_0": fixtureHost,
	} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

// shortTempDir is t.TempDir with a short name: t.TempDir embeds the test name,
// and a bare clone below it exceeds the Windows path limit.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "soad")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Logf("removing %s: %v", dir, err)
		}
	})
	return dir
}

// fixture is a main repository (the artifact's registered repository) and a
// second repository that main embeds as the submodule "sub".
type fixture struct {
	t       *testing.T
	main    string
	sub     string
	mainURL string
	subURL  string
	config  string
	clock   time.Time
	// shas maps a build's version to the commit it was built from.
	shas map[string]string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := shortTempDir(t)
	rel, err := filepath.Rel(os.TempDir(), dir)
	if err != nil {
		t.Fatal(err)
	}
	fx := &fixture{
		t:       t,
		main:    filepath.Join(dir, "main"),
		sub:     filepath.Join(dir, "sub"),
		mainURL: fixtureHost + filepath.ToSlash(rel) + "/main",
		subURL:  fixtureHost + filepath.ToSlash(rel) + "/sub",
		config:  filepath.Join(dir, "gitconfig"),
		clock:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		shas:    make(map[string]string),
	}
	if err := os.WriteFile(fx.config, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{fx.main, fx.sub} {
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		fx.git(repo, "init", "--quiet", "--initial-branch=main")
	}
	return fx
}

// git runs a git command in repo, isolated from the developer's git config
// (commit signing, hooks). Every call moves the commit clock forward a minute:
// both backends order a changelog by commit time, and commits made within the
// same second would leave that order undefined.
func (fx *fixture) git(repo string, args ...string) string {
	fx.t.Helper()
	fx.clock = fx.clock.Add(time.Minute)
	date := fx.clock.Format(time.RFC3339)
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+fx.config,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_DATE="+date,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		fx.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (fx *fixture) commit(repo string, subjects ...string) {
	fx.t.Helper()
	for _, subject := range subjects {
		fx.git(repo, "commit", "--quiet", "--allow-empty", "-m", subject)
	}
}

// build records main's current commit as the one the given version was built from.
func (fx *fixture) build(version string) {
	fx.t.Helper()
	fx.shas[version] = fx.git(fx.main, "rev-parse", "HEAD")
}

// pinSub commits the sub repository's current commit as main's submodule pointer.
func (fx *fixture) pinSub(subject string) {
	fx.t.Helper()
	modules := "[submodule \"sub\"]\n\tpath = sub\n\turl = " + fx.subURL + "\n"
	if err := os.WriteFile(filepath.Join(fx.main, ".gitmodules"), []byte(modules), 0o644); err != nil {
		fx.t.Fatal(err)
	}
	fx.git(fx.main, "add", ".gitmodules")
	fx.git(fx.main, "update-index", "--add", "--cacheinfo", "160000,"+fx.git(fx.sub, "rev-parse", "HEAD")+",sub")
	fx.git(fx.main, "commit", "--quiet", "-m", subject)
}

// mergeUp merges each branch into the next one, the way a fix travels from the
// oldest maintained branch to the newest.
func (fx *fixture) mergeUp(branches ...string) {
	fx.t.Helper()
	for i := 1; i < len(branches); i++ {
		fx.git(fx.main, "checkout", "--quiet", branches[i])
		fx.git(fx.main, "merge", "--quiet", "--no-ff", "-m", "chore(git): merge upstream changes", branches[i-1])
	}
}

var backends = []struct {
	name string
	new  func(cacheDir string) gitcache.RepoReader
}{
	{"gogit", func(dir string) gitcache.RepoReader { return gitcache.NewGoGitReader(gitcache.NewManager(dir)) }},
	{"shell", func(dir string) gitcache.RepoReader { return gitcache.NewManager(dir) }},
}

// entryPoint is one of the two workflows that lead to a changelog batch.
type entryPoint struct {
	name  string
	fn    any
	input any
	// fetch is the activity whose result becomes the batch's input.
	fetch string
}

var (
	enrichment = entryPoint{
		name:  "enrichment",
		fn:    workflow.CommitEnrichmentWorkflow,
		input: workflow.CommitEnrichmentInput{GroupID: fixtureGroup, ArtifactID: fixtureArtifact},
		fetch: "FetchVersionsForEnrichment",
	}
	forceChangelog = entryPoint{
		name:  "force changelog",
		fn:    workflow.VersionSyncWorkflow,
		input: workflow.VersionSyncInput{GroupID: fixtureGroup, ArtifactID: fixtureArtifact, ForceChangelog: true},
		fetch: "FetchEnrichedVersions",
	}
)

// changelog is what a build's stored commit_body says about its changelog.
type changelog struct {
	// Against is the version of the build whose commit the changelog starts after.
	Against string
	// Commits are the commit subjects, newest first.
	Commits []string
	// Submodules maps a submodule's name to its commit subjects, newest first.
	Submodules map[string][]string
	Status     string
}

type harness struct {
	t          *testing.T
	fx         *fixture
	pool       *pgxpool.Pool
	repo       repository.Repository
	changelogs *activity.ChangelogActivities
	git        *activity.GitActivities
	artifactID int64
}

// harnessSlots bounds how many harnesses exist at once. Each one runs several
// git processes in parallel, and the workflows' local activity timeouts (30s)
// count real time: with every subtest running at once, git on Windows gets slow
// enough to trip them.
var harnessSlots = make(chan struct{}, 4)

func newHarness(t *testing.T, fx *fixture, newReader func(cacheDir string) gitcache.RepoReader) *harness {
	t.Helper()
	harnessSlots <- struct{}{}
	t.Cleanup(func() { <-harnessSlots })

	pool := testutil.NewPool(t)
	h := &harness{t: t, fx: fx, pool: pool, repo: repository.NewRepository(pool)}
	h.changelogs = &activity.ChangelogActivities{Repo: h.repo}
	h.git = &activity.GitActivities{Cache: newReader(shortTempDir(t))}

	gitRepositories, err := json.Marshal([]string{fx.mainURL})
	if err != nil {
		t.Fatal(err)
	}
	err = h.repo.WithTx(t.Context(), func(tx repository.Tx) error {
		_, err := tx.CreateGroup(t.Context(), db.CreateGroupParams{MavenID: fixtureGroup, Name: fixtureGroup})
		if err != nil {
			return err
		}
		artifact, err := tx.CreateArtifact(t.Context(), db.CreateArtifactParams{
			GroupID:         fixtureGroup,
			ArtifactID:      fixtureArtifact,
			Name:            fixtureArtifact,
			GitRepositories: gitRepositories,
		})
		h.artifactID = artifact.ID
		return err
	})
	if err != nil {
		t.Fatalf("seeding artifact: %v", err)
	}
	return h
}

// index stores builds the way version sync and commit extraction leave them:
// a row without a sort_order whose commit_body holds only the sha from the jar
// (no commit_body at all when the fixture recorded no commit for the version).
func (h *harness) index(versions ...string) {
	h.t.Helper()
	err := h.repo.WithTx(h.t.Context(), func(tx repository.Tx) error {
		for _, version := range versions {
			var body []byte
			if sha := h.fx.shas[version]; sha != "" {
				body = []byte(`{"sha":"` + sha + `"}`)
			}
			_, err := tx.CreateArtifactVersion(h.t.Context(), db.CreateArtifactVersionParams{
				ArtifactID: h.artifactID,
				Version:    version,
				CommitBody: body,
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("indexing %v: %v", versions, err)
	}
}

func (h *harness) versions() map[string]db.ArtifactVersion {
	h.t.Helper()
	rows, err := h.repo.ListArtifactVersions(h.t.Context(), db.ListArtifactVersionsParams{
		GroupID:    fixtureGroup,
		ArtifactID: fixtureArtifact,
	})
	if err != nil {
		h.t.Fatalf("listing versions: %v", err)
	}
	byVersion := make(map[string]db.ArtifactVersion, len(rows))
	for _, row := range rows {
		byVersion[row.Version] = row
	}
	return byVersion
}

// order gives the listed builds sort_order 1..n in one transaction, the way
// the ordering workflow renumbers every build when a new one is indexed.
func (h *harness) order(versions ...string) {
	h.t.Helper()
	rows := h.versions()
	err := h.repo.WithTx(h.t.Context(), func(tx repository.Tx) error {
		for i, version := range versions {
			err := tx.UpdateArtifactVersionOrder(h.t.Context(), db.UpdateArtifactVersionOrderParams{
				ID:        rows[version].ID,
				SortOrder: int32(i + 1),
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("ordering %v: %v", versions, err)
	}
}

// execute runs an entry point to completion in a Temporal test environment
// with the workflows and activities registered the way cmd/worker does.
func (h *harness) execute(entry entryPoint, configure func(env *testsuite.TestWorkflowEnvironment)) {
	h.t.Helper()
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	// The environment fails a workflow that makes no progress for this long in
	// real time; the default of 3s is too tight for git under a parallel run.
	env.SetTestTimeout(2 * time.Minute)
	env.RegisterWorkflow(workflow.VersionSyncWorkflow)
	env.RegisterWorkflow(workflow.CommitEnrichmentWorkflow)
	env.RegisterWorkflow(workflow.EnrichmentBatchWorkflow)
	env.RegisterWorkflow(workflow.EnrichVersionWorkflow)
	env.RegisterWorkflow(workflow.ChangelogBatchWorkflow)
	env.RegisterWorkflow(workflow.ChangelogVersionWorkflow)
	env.RegisterActivity(h.changelogs)
	env.RegisterActivity(h.git)
	if configure != nil {
		configure(env)
	}

	env.ExecuteWorkflow(entry.fn, entry.input)
	if !env.IsWorkflowCompleted() {
		h.t.Fatalf("%s: workflow did not complete", entry.name)
	}
	if err := env.GetWorkflowError(); err != nil {
		h.t.Fatalf("%s: %v", entry.name, err)
	}
}

// dropChangelogs removes every stored changelog so that the next run has to
// compute each one again instead of leaving a correct one in place.
func (h *harness) dropChangelogs() {
	h.t.Helper()
	_, err := h.pool.Exec(h.t.Context(), `UPDATE artifact_versions SET commit_body = commit_body - 'changelog'`)
	if err != nil {
		h.t.Fatalf("dropping changelogs: %v", err)
	}
}

func subjects(commits []domain.CommitSummary) []string {
	out := make([]string, len(commits))
	for i, c := range commits {
		out[i] = c.Message
	}
	return out
}

// assertChangelogs compares every build's stored changelog with want. Builds
// that want does not list must have neither a changelog nor a status.
func (h *harness) assertChangelogs(step string, want map[string]changelog) {
	h.t.Helper()
	rows := h.versions()
	builtFrom := make(map[string]string, len(rows))
	infos := make(map[string]*domain.CommitInfo, len(rows))
	for version, row := range rows {
		if row.CommitBody == nil {
			continue
		}
		var info domain.CommitInfo
		if err := json.Unmarshal(row.CommitBody, &info); err != nil {
			h.t.Fatalf("%s: commit_body of %s: %v", step, version, err)
		}
		infos[version] = &info
		builtFrom[info.Sha] = version
	}

	got := make(map[string]changelog)
	for version, info := range infos {
		if info.Changelog == nil && info.ChangelogStatus == "" {
			continue
		}
		entry := changelog{Status: info.ChangelogStatus}
		if info.Changelog != nil {
			entry.Against = builtFrom[info.Changelog.PreviousVersion]
			if entry.Against == "" {
				entry.Against = "commit " + info.Changelog.PreviousVersion
			}
			entry.Commits = subjects(info.Changelog.Commits)
			for repoURL, sub := range info.Changelog.SubmoduleChangelogs {
				if entry.Submodules == nil {
					entry.Submodules = make(map[string][]string)
				}
				entry.Submodules[path.Base(repoURL)] = subjects(sub.Commits)
			}
		}
		got[version] = entry
	}
	if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
		h.t.Errorf("%s: changelogs mismatch (-want +got):\n%s", step, diff)
	}
}

const mergeSubject = "chore(git): merge upstream changes"

func TestChangelogAlignment(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	t.Parallel()

	tests := []struct {
		name string
		// history creates the commits and records which commit each build was built from.
		history func(fx *fixture)
		// order lists the builds by ascending sort_order.
		order []string
		// arrival lists the builds in the order they are indexed; defaults to order.
		arrival []string
		want    map[string]changelog
		// wantIncremental overrides want for builds indexed one at a time.
		wantIncremental map[string]changelog
	}{
		{
			name: "linear history",
			history: func(fx *fixture) {
				fx.commit(fx.main, "chore: initial", "feat: one")
				fx.build("1.0.0-RC1")
				fx.commit(fx.main, "fix: two a", "fix: two b")
				fx.build("1.0.0-RC2")
				fx.commit(fx.main, "feat: three")
				fx.build("1.0.0-RC4")
				fx.commit(fx.main, "fix: five a", "fix: five b", "fix: five c")
				fx.build("1.0.0-RC5")
			},
			// RC3 was indexed without a commit (its jar carried none).
			order: []string{"1.0.0-RC1", "1.0.0-RC2", "1.0.0-RC3", "1.0.0-RC4", "1.0.0-RC5"},
			want: map[string]changelog{
				"1.0.0-RC2": {Against: "1.0.0-RC1", Commits: []string{"fix: two b", "fix: two a"}},
				"1.0.0-RC4": {Against: "1.0.0-RC2", Commits: []string{"feat: three"}},
				"1.0.0-RC5": {Against: "1.0.0-RC4", Commits: []string{"fix: five c", "fix: five b", "fix: five a"}},
			},
		},
		{
			// A fix lands on the oldest branch and is merged up branch by branch;
			// the build is cut from the newest branch, whose head is a merge commit.
			name: "merge chain",
			history: func(fx *fixture) {
				fx.commit(fx.main, "chore: initial")
				for _, branch := range []string{"api-14", "api-15", "api-16"} {
					fx.git(fx.main, "branch", branch)
				}
				fx.git(fx.main, "checkout", "--quiet", "api-16")
				fx.commit(fx.main, "feat: api-16 only")
				fx.build("16.0.0-RC1")

				fx.git(fx.main, "checkout", "--quiet", "main")
				fx.commit(fx.main, "fix: the one real fix")
				fx.mergeUp("main", "api-14", "api-15", "api-16")
				fx.build("16.0.0-RC2")

				fx.git(fx.main, "checkout", "--quiet", "main")
				fx.commit(fx.main, "fix: second", "fix: third")
				fx.mergeUp("main", "api-14", "api-15", "api-16")
				fx.commit(fx.main, "feat: api-16 follow-up")
				fx.build("16.0.0-RC3")
			},
			order: []string{"16.0.0-RC1", "16.0.0-RC2", "16.0.0-RC3"},
			want: map[string]changelog{
				"16.0.0-RC2": {
					Against: "16.0.0-RC1",
					Commits: []string{mergeSubject, mergeSubject, mergeSubject, "fix: the one real fix"},
				},
				"16.0.0-RC3": {
					Against: "16.0.0-RC2",
					Commits: []string{
						"feat: api-16 follow-up", mergeSubject, mergeSubject, mergeSubject, "fix: third", "fix: second",
					},
				},
			},
		},
		{
			// Line 2.0.0 forks from line 1.0.0 after build 10. Build numbers
			// interleave the lines; sort_order keeps each line together.
			name: "two version lines interleaved by build number",
			history: func(fx *fixture) {
				fx.commit(fx.main, "chore: initial", "feat(1.0): ten")
				fx.build("1.0.0-RC10")
				fx.git(fx.main, "branch", "next")

				fx.git(fx.main, "checkout", "--quiet", "next")
				fx.commit(fx.main, "feat(2.0): twenty")
				fx.build("2.0.0-RC20")

				fx.git(fx.main, "checkout", "--quiet", "main")
				fx.commit(fx.main, "fix(1.0): thirty a", "fix(1.0): thirty b")
				fx.build("1.0.0-RC30")

				fx.git(fx.main, "checkout", "--quiet", "next")
				fx.commit(fx.main, "feat(2.0): forty")
				fx.build("2.0.0-RC40")

				fx.git(fx.main, "checkout", "--quiet", "main")
				fx.commit(fx.main, "fix(1.0): fifty")
				fx.build("1.0.0-RC50")
			},
			order:   []string{"1.0.0-RC10", "1.0.0-RC30", "1.0.0-RC50", "2.0.0-RC20", "2.0.0-RC40"},
			arrival: []string{"1.0.0-RC10", "2.0.0-RC20", "1.0.0-RC30", "2.0.0-RC40", "1.0.0-RC50"},
			want: map[string]changelog{
				"1.0.0-RC30": {Against: "1.0.0-RC10", Commits: []string{"fix(1.0): thirty b", "fix(1.0): thirty a"}},
				"1.0.0-RC50": {Against: "1.0.0-RC30", Commits: []string{"fix(1.0): fifty"}},
				// The first build of a line has no earlier build in its own line. Its
				// sort_order predecessor is the newest build of the line below.
				"2.0.0-RC20": {Against: "1.0.0-RC50", Commits: []string{"feat(2.0): twenty"}},
				"2.0.0-RC40": {Against: "2.0.0-RC20", Commits: []string{"feat(2.0): forty"}},
			},
			wantIncremental: map[string]changelog{
				// When RC20 was indexed, RC10 was the newest build of the line below.
				// Nothing recomputes RC20 when RC30 and RC50 arrive later.
				"2.0.0-RC20": {Against: "1.0.0-RC10", Commits: []string{"feat(2.0): twenty"}},
			},
		},
		{
			name: "submodule pointer moves in some builds",
			history: func(fx *fixture) {
				fx.commit(fx.sub, "sub: one")
				fx.pinSub("chore: add submodule")
				fx.build("1.0.0-RC1")

				fx.commit(fx.main, "feat: two")
				fx.build("1.0.0-RC2")

				// The pointer did not move in RC2 and moves in RC3.
				fx.commit(fx.sub, "sub: two", "sub: three")
				fx.pinSub("chore: bump submodule to three")
				fx.build("1.0.0-RC3")

				fx.commit(fx.sub, "sub: four")
				fx.pinSub("chore: bump submodule to four")
				fx.commit(fx.main, "feat: four")
				fx.build("1.0.0-RC4")

				fx.commit(fx.main, "feat: five")
				fx.build("1.0.0-RC5")
			},
			order: []string{"1.0.0-RC1", "1.0.0-RC2", "1.0.0-RC3", "1.0.0-RC4", "1.0.0-RC5"},
			want: map[string]changelog{
				"1.0.0-RC2": {Against: "1.0.0-RC1", Commits: []string{"feat: two"}},
				"1.0.0-RC3": {
					Against:    "1.0.0-RC2",
					Commits:    []string{"chore: bump submodule to three"},
					Submodules: map[string][]string{"sub": {"sub: three", "sub: two"}},
				},
				"1.0.0-RC4": {
					Against:    "1.0.0-RC3",
					Commits:    []string{"feat: four", "chore: bump submodule to four"},
					Submodules: map[string][]string{"sub": {"sub: four"}},
				},
				"1.0.0-RC5": {Against: "1.0.0-RC4", Commits: []string{"feat: five"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx := newFixture(t)
			tt.history(fx)

			for _, backend := range backends {
				// Every build is indexed before the first enrichment run, as on a
				// first import.
				t.Run(backend.name+"/bulk", func(t *testing.T) {
					t.Parallel()
					h := newHarness(t, fx, backend.new)
					h.index(tt.order...)
					h.order(tt.order...)
					h.execute(enrichment, nil)
					h.assertChangelogs("enrichment", tt.want)

					h.dropChangelogs()
					h.execute(forceChangelog, nil)
					h.assertChangelogs("force changelog", tt.want)
				})

				// One sync per build, as in steady state: the new build is ordered
				// among the builds already there, then enriched on its own.
				t.Run(backend.name+"/incremental", func(t *testing.T) {
					t.Parallel()
					h := newHarness(t, fx, backend.new)
					arrival := tt.arrival
					if arrival == nil {
						arrival = tt.order
					}
					for i, version := range arrival {
						h.index(version)
						h.order(slices.DeleteFunc(slices.Clone(tt.order), func(v string) bool {
							return !slices.Contains(arrival[:i+1], v)
						})...)
						h.execute(enrichment, nil)
					}
					want := maps.Clone(tt.want)
					maps.Copy(want, tt.wantIncremental)
					h.assertChangelogs("enrichment", want)

					h.dropChangelogs()
					h.execute(forceChangelog, nil)
					h.assertChangelogs("force changelog", tt.want)
				})
			}
		})
	}
}

// A build indexed while a batch runs sorts below the batch's builds, and the
// ordering workflow shifts each of their sort_order values up by one. Every
// changelog must still start after the build's true predecessor.
func TestChangelogAlignment_ReorderDuringBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	t.Parallel()

	const late = "1.0.0-RC0"
	batch := []string{"1.0.0-RC1", "1.0.0-RC2", "1.0.0-RC3"}
	unchanged := map[string]changelog{
		"1.0.0-RC2": {Against: "1.0.0-RC1", Commits: []string{"feat: two b", "feat: two a"}},
		"1.0.0-RC3": {Against: "1.0.0-RC2", Commits: []string{"feat: three"}},
	}
	afterLate := maps.Clone(unchanged)
	afterLate["1.0.0-RC1"] = changelog{Against: late, Commits: []string{"feat: one"}}

	tests := []struct {
		name string
		// lateCommit is whether the late build already carries its commit sha.
		lateCommit bool
		// enrichAfter is when the late build's own enrichment lands, in workflow
		// time after the batch starts; negative means before the batch reads it.
		enrichAfter time.Duration
		want        map[string]changelog
	}{
		{name: "late build has no commit yet", want: unchanged},
		{name: "late build is already enriched", lateCommit: true, enrichAfter: -1, want: afterLate},
		{
			name:        "late build is enriched while the batch waits for it",
			lateCommit:  true,
			enrichAfter: 45 * time.Second,
			want:        afterLate,
		},
	}

	fx := newFixture(t)
	fx.commit(fx.main, "chore: initial", "feat: zero")
	lateSha := fx.git(fx.main, "rev-parse", "HEAD")
	fx.commit(fx.main, "feat: one")
	fx.build("1.0.0-RC1")
	fx.commit(fx.main, "feat: two a", "feat: two b")
	fx.build("1.0.0-RC2")
	fx.commit(fx.main, "feat: three")
	fx.build("1.0.0-RC3")

	for _, tt := range tests {
		for _, entry := range []entryPoint{enrichment, forceChangelog} {
			for _, backend := range backends {
				t.Run(tt.name+"/"+entry.name+"/"+backend.name, func(t *testing.T) {
					t.Parallel()
					// The late build's commit is known to this subtest only.
					local := *fx
					local.shas = maps.Clone(fx.shas)
					if tt.lateCommit {
						local.shas[late] = lateSha
					}
					h := newHarness(t, &local, backend.new)
					h.index(batch...)
					h.order(batch...)
					if entry.name == forceChangelog.name {
						h.execute(enrichment, nil)
						h.dropChangelogs()
					}

					enrichLate := func() {
						err := h.changelogs.StoreEnrichedCommit(t.Context(), activity.StoreEnrichedCommitInput{
							VersionID: h.versions()[late].ID,
							CommitInfo: domain.CommitInfo{
								Sha:        lateSha,
								Repository: fx.mainURL,
								EnrichedAt: "2026-01-01T00:00:00Z",
							},
						})
						if err != nil {
							t.Errorf("enriching %s: %v", late, err)
						}
					}
					// Runs after the batch's input is fetched and before the batch starts.
					indexLate := func(info *sdkactivity.Info, _ converter.EncodedValue, _ error) {
						if info.ActivityType.Name != entry.fetch {
							return
						}
						h.index(late)
						h.order(append([]string{late}, batch...)...)
						if tt.enrichAfter < 0 {
							enrichLate()
						}
					}
					h.execute(entry, func(env *testsuite.TestWorkflowEnvironment) {
						env.SetOnActivityCompletedListener(indexLate)
						if tt.enrichAfter > 0 {
							env.RegisterDelayedCallback(enrichLate, tt.enrichAfter)
						}
					})
					h.assertChangelogs(entry.name, tt.want)
				})
			}
		}
	}
}

// A build whose commit is in no registered repository must not take its
// neighbours' changelogs with it, and must be picked up once the commit can be
// fetched.
func TestChangelogAlignment_CommitNotFound(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	t.Parallel()

	order := []string{"1.0.0-RC1", "1.0.0-RC2", "1.0.0-RC3"}
	rc3 := changelog{Against: "1.0.0-RC1", Commits: []string{"feat: three b", "feat: three a"}}
	notFound := map[string]changelog{
		"1.0.0-RC2": {Against: "1.0.0-RC1", Status: "error_commit_not_found"},
		"1.0.0-RC3": rc3,
	}
	found := map[string]changelog{
		"1.0.0-RC2": {Against: "1.0.0-RC1", Commits: []string{"fix: hotfix"}},
		"1.0.0-RC3": rc3,
	}
	// Only a full recompute moves RC3 onto RC2, its predecessor now that RC2 is usable.
	realigned := maps.Clone(found)
	realigned["1.0.0-RC3"] = changelog{Against: "1.0.0-RC2", Commits: rc3.Commits}

	tests := []struct {
		name string
		// markAge is how long ago the first run marked RC2 as not found.
		markAge time.Duration
		// wantAfterPublish is the state after the run that follows the commit
		// becoming fetchable.
		wantAfterPublish map[string]changelog
		wantAfterForce   map[string]changelog
	}{
		{
			name:             "retried once the mark is older than the retry interval",
			markAge:          2 * time.Hour,
			wantAfterPublish: found,
			wantAfterForce:   realigned,
		},
		{
			name:             "not retried while the mark is fresh",
			wantAfterPublish: notFound,
			wantAfterForce:   notFound,
		},
	}

	for _, tt := range tests {
		for _, backend := range backends {
			t.Run(tt.name+"/"+backend.name, func(t *testing.T) {
				t.Parallel()
				// RC2 is built from a branch that is not pushed yet: the commit
				// exists nowhere the git cache can fetch from.
				fx := newFixture(t)
				fx.commit(fx.main, "chore: initial", "feat: one")
				fx.build("1.0.0-RC1")
				fx.git(fx.main, "checkout", "--quiet", "-b", "hotfix")
				fx.commit(fx.main, "fix: hotfix")
				fx.build("1.0.0-RC2")
				fx.git(fx.main, "checkout", "--quiet", "main")
				fx.git(fx.main, "branch", "--quiet", "-D", "hotfix")
				fx.commit(fx.main, "feat: three a", "feat: three b")
				fx.build("1.0.0-RC3")

				h := newHarness(t, fx, backend.new)
				h.index(order...)
				h.order(order...)
				h.execute(enrichment, func(env *testsuite.TestWorkflowEnvironment) {
					env.SetStartTime(time.Now().Add(-tt.markAge))
				})
				h.assertChangelogs("commit missing", notFound)

				fx.git(fx.main, "branch", "hotfix", fx.shas["1.0.0-RC2"])
				h.execute(enrichment, nil)
				h.assertChangelogs("commit published", tt.wantAfterPublish)

				h.execute(forceChangelog, nil)
				h.assertChangelogs("force changelog", tt.wantAfterForce)
			})
		}
	}
}
