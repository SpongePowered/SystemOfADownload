package workflow_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/jackc/pgx/v5/pgxpool"
	sdkactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"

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
// exact commit messages (subject and body) every build's changelog must list.
//
// Activity deadlines count real time. On a busy machine run the suite with
// -parallel 2; a case that misses a deadline fails as "machine too slow".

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

// fixture is a main repository (the artifact's registered repository), a
// second repository that main embeds as the submodule "sub", and a third that
// sub embeds as the submodule "api".
type fixture struct {
	t       *testing.T
	main    string
	sub     string
	api     string
	mainURL string
	subURL  string
	apiURL  string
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
		api:     filepath.Join(dir, "api"),
		mainURL: fixtureHost + filepath.ToSlash(rel) + "/main",
		subURL:  fixtureHost + filepath.ToSlash(rel) + "/sub",
		apiURL:  fixtureHost + filepath.ToSlash(rel) + "/api",
		config:  filepath.Join(dir, "gitconfig"),
		clock:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		shas:    make(map[string]string),
	}
	if err := os.WriteFile(fx.config, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{fx.main, fx.sub, fx.api} {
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

// commit makes one empty commit per message. A message is a subject, or a
// subject, a blank line and a body.
func (fx *fixture) commit(repo string, messages ...string) {
	fx.t.Helper()
	for _, message := range messages {
		fx.git(repo, "commit", "--quiet", "--allow-empty", "-m", message)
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
	fx.pin(fx.main, fx.sub, fx.subURL, "sub", subject)
}

// pinAPI commits the api repository's current commit as sub's submodule pointer.
func (fx *fixture) pinAPI(subject string) {
	fx.t.Helper()
	fx.pin(fx.sub, fx.api, fx.apiURL, "api", subject)
}

func (fx *fixture) pin(repo, sub, subURL, name, subject string) {
	fx.t.Helper()
	modules := "[submodule \"" + name + "\"]\n\tpath = " + name + "\n\turl = " + subURL + "\n"
	if err := os.WriteFile(filepath.Join(repo, ".gitmodules"), []byte(modules), 0o644); err != nil {
		fx.t.Fatal(err)
	}
	fx.git(repo, "add", ".gitmodules")
	fx.git(repo, "update-index", "--add", "--cacheinfo", "160000,"+fx.git(sub, "rev-parse", "HEAD")+","+name)
	fx.git(repo, "commit", "--quiet", "-m", subject)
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
	// Commits are the commit messages, newest first: the subject, then a blank
	// line and the body when the commit has one. The submodule commits a
	// commit brought in follow it, each prefixed with "<submodule>> ".
	Commits []string
	// Submodules maps a submodule's name to its commit messages, newest first.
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

// deadlineWatch records the activities that were still running when their
// deadline passed. The workflows read a failed git lookup as "commit not
// found", so on an overloaded machine a missed deadline would otherwise show
// up as a wrong changelog.
type deadlineWatch struct {
	interceptor.WorkerInterceptorBase
	mu      sync.Mutex
	expired []string
}

func (w *deadlineWatch) InterceptActivity(
	_ context.Context,
	next interceptor.ActivityInboundInterceptor,
) interceptor.ActivityInboundInterceptor {
	watched := &deadlineWatchedActivity{watch: w}
	watched.Next = next
	return watched
}

type deadlineWatchedActivity struct {
	interceptor.ActivityInboundInterceptorBase
	watch *deadlineWatch
}

func (a *deadlineWatchedActivity) ExecuteActivity(
	ctx context.Context,
	in *interceptor.ExecuteActivityInput,
) (any, error) {
	// Only a first attempt has its whole deadline. The test environment counts
	// a retry's budget on the workflow clock, which stands still while
	// activities run and which some cases move back, so a retry can start with
	// its deadline already behind it.
	if sdkactivity.GetInfo(ctx).Attempt > 1 {
		return a.Next.ExecuteActivity(ctx, in)
	}
	stop := context.AfterFunc(ctx, func() {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return
		}
		a.watch.mu.Lock()
		defer a.watch.mu.Unlock()
		a.watch.expired = append(a.watch.expired, sdkactivity.GetInfo(ctx).ActivityType.Name)
	})
	defer stop()
	return a.Next.ExecuteActivity(ctx, in)
}

// idleLimit is how long the test environment lets a workflow make no progress
// in real time. It is above the longest activity deadline (2 minutes), so a
// slow activity is reported by deadlineWatch before the environment gives up.
const idleLimit = 3 * time.Minute

// execute runs an entry point to completion in a Temporal test environment
// with the workflows and activities registered the way cmd/worker does.
func (h *harness) execute(entry entryPoint, configure func(env *testsuite.TestWorkflowEnvironment)) {
	h.t.Helper()
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.SetTestTimeout(idleLimit)
	watch := &deadlineWatch{}
	env.SetWorkerOptions(worker.Options{Interceptors: []interceptor.WorkerInterceptor{watch}})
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

	// The environment panics when the idle limit passes. Unrecovered, that
	// takes the whole test binary, and every other case, down with it.
	defer func() {
		h.t.Helper()
		stuck := recover()
		if stuck == nil {
			return
		}
		if message, ok := stuck.(string); !ok || !strings.HasPrefix(message, "test timeout") {
			panic(stuck)
		}
		h.t.Fatalf("%s: no workflow progress for %v of real time; the machine is overloaded (rerun with "+
			"-parallel 2) or the workflow is stuck: %v", entry.name, idleLimit, stuck)
	}()
	env.ExecuteWorkflow(entry.fn, entry.input)
	watch.mu.Lock()
	expired := slices.Clone(watch.expired)
	watch.mu.Unlock()
	if len(expired) > 0 {
		h.t.Fatalf("%s: machine too slow: %v ran past the activity deadline, so the stored changelogs say "+
			"nothing about alignment; rerun with -parallel 2", entry.name, expired)
	}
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

func messages(commits []domain.CommitSummary, prefix string) []string {
	var out []string
	for _, c := range commits {
		message := c.Message
		if c.Body != "" {
			message += "\n\n" + c.Body
		}
		out = append(out, prefix+message)
		for _, repoURL := range slices.Sorted(maps.Keys(c.SubmoduleChangelogs)) {
			out = append(out, messages(c.SubmoduleChangelogs[repoURL].Commits, prefix+path.Base(repoURL)+"> ")...)
		}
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
			entry.Commits = messages(info.Changelog.Commits, "")
			for repoURL, sub := range info.Changelog.SubmoduleChangelogs {
				if entry.Submodules == nil {
					entry.Submodules = make(map[string][]string)
				}
				entry.Submodules[path.Base(repoURL)] = messages(sub.Commits, "")
			}
		}
		got[version] = entry
	}
	if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
		h.t.Errorf("%s: changelogs mismatch (-want +got):\n%s", step, diff)
	}
}

const mergeSubject = "chore(git): merge upstream changes"

// Commit bodies. A changelog keeps the first 2048 bytes of a body and never
// half a character: the two-byte \u00e9 in longBody starts at byte 2047.
const paragraphs = "First paragraph,\non two lines.\n\nSecond paragraph: caf\u00e9 <b> #12."

var (
	longBody    = strings.Repeat("x", 2047) + "\u00e9" + strings.Repeat("y", 100)
	longBodyCut = strings.Repeat("x", 2047) + "..."
)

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
				fx.commit(fx.main, "fix: two a", "fix: two b\n\n"+paragraphs)
				fx.build("1.0.0-RC2")
				fx.commit(fx.main, "feat: three\n\nOne line.")
				fx.build("1.0.0-RC4")
				fx.commit(fx.main, "fix: five a", "fix: five b\n\n"+longBody, "fix: five c")
				fx.build("1.0.0-RC5")
			},
			// RC3 was indexed without a commit (its jar carried none).
			order: []string{"1.0.0-RC1", "1.0.0-RC2", "1.0.0-RC3", "1.0.0-RC4", "1.0.0-RC5"},
			want: map[string]changelog{
				"1.0.0-RC2": {Against: "1.0.0-RC1", Commits: []string{"fix: two b\n\n" + paragraphs, "fix: two a"}},
				"1.0.0-RC4": {Against: "1.0.0-RC2", Commits: []string{"feat: three\n\nOne line."}},
				"1.0.0-RC5": {
					Against: "1.0.0-RC4",
					Commits: []string{"fix: five c", "fix: five b\n\n" + longBodyCut, "fix: five a"},
				},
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
				fx.commit(fx.sub, "sub: two\n\n"+paragraphs, "sub: three")
				fx.pinSub("chore: bump submodule to three")
				fx.build("1.0.0-RC3")

				fx.commit(fx.sub, "sub: four\n\n"+longBody)
				fx.pinSub("chore: bump submodule to four")
				fx.commit(fx.main, "feat: four\n\n"+paragraphs)
				fx.build("1.0.0-RC4")

				fx.commit(fx.main, "feat: five")
				fx.build("1.0.0-RC5")
			},
			order: []string{"1.0.0-RC1", "1.0.0-RC2", "1.0.0-RC3", "1.0.0-RC4", "1.0.0-RC5"},
			want: map[string]changelog{
				"1.0.0-RC2": {Against: "1.0.0-RC1", Commits: []string{"feat: two"}},
				"1.0.0-RC3": {
					Against: "1.0.0-RC2",
					Commits: []string{"chore: bump submodule to three", "sub> sub: three", "sub> sub: two\n\n" + paragraphs},
				},
				"1.0.0-RC4": {
					Against: "1.0.0-RC3",
					Commits: []string{
						"feat: four\n\n" + paragraphs, "chore: bump submodule to four", "sub> sub: four\n\n" + longBodyCut,
					},
				},
				"1.0.0-RC5": {Against: "1.0.0-RC4", Commits: []string{"feat: five"}},
			},
		},
		{
			// Each bump lists the commits it brought in under the commit that
			// made it, down through the submodule's own submodule.
			name: "nested submodule bumps",
			history: func(fx *fixture) {
				fx.commit(fx.api, "api: one")
				fx.pinAPI("sub: add api")
				fx.pinSub("chore: add submodule")
				fx.build("1.0.0-RC1")

				fx.commit(fx.api, "api: two", "api: three")
				fx.pinAPI("sub: bump api to three")
				fx.pinSub("chore: bump sub to api three")
				fx.commit(fx.sub, "sub: unrelated")
				fx.pinSub("chore: bump sub again")
				fx.commit(fx.main, "feat: main only")
				fx.build("1.0.0-RC2")

				fx.commit(fx.api, "api: four")
				fx.pinAPI("sub: bump api to four")
				fx.pinSub("chore: bump sub to api four")
				fx.build("1.0.0-RC3")
			},
			order: []string{"1.0.0-RC1", "1.0.0-RC2", "1.0.0-RC3"},
			want: map[string]changelog{
				"1.0.0-RC2": {
					Against: "1.0.0-RC1",
					Commits: []string{
						"feat: main only",
						"chore: bump sub again",
						"sub> sub: unrelated",
						"chore: bump sub to api three",
						"sub> sub: bump api to three",
						"sub> api> api: three",
						"sub> api> api: two",
					},
				},
				"1.0.0-RC3": {
					Against: "1.0.0-RC2",
					Commits: []string{"chore: bump sub to api four", "sub> sub: bump api to four", "sub> api> api: four"},
				},
			},
		},
		{
			// Sponge moves a submodule pointer in the merge that brings a branch
			// up as often as in a commit of its own. A merge lists the commits
			// its move brought in, less those the merged branch's own bump lists.
			name: "submodule pointer moved by a merge",
			history: func(fx *fixture) {
				fx.commit(fx.sub, "sub: one")
				fx.pinSub("chore: add submodule")
				fx.build("1.0.0-RC1")

				fx.git(fx.main, "checkout", "--quiet", "-b", "side")
				fx.commit(fx.main, "feat: side")
				fx.commit(fx.sub, "sub: two")
				fx.pinSub("chore: bump sub on side")
				fx.git(fx.main, "checkout", "--quiet", "main")
				fx.commit(fx.sub, "sub: three")
				fx.git(fx.main, "merge", "--quiet", "--no-ff", "--no-commit", "side")
				fx.pinSub(mergeSubject)
				fx.build("1.0.0-RC2")
			},
			order: []string{"1.0.0-RC1", "1.0.0-RC2"},
			want: map[string]changelog{
				"1.0.0-RC2": {
					Against: "1.0.0-RC1",
					Commits: []string{mergeSubject, "sub> sub: three", "chore: bump sub on side", "sub> sub: two", "feat: side"},
				},
			},
		},
		{
			// The previous build is on the maintenance line. The new line's merge
			// brings that line's submodule work up, and the previous build
			// already shipped it, so the merge lists only what is new.
			name: "merge repeats no submodule commits the previous build had",
			history: func(fx *fixture) {
				fx.commit(fx.sub, "sub: one")
				fx.pinSub("chore: add submodule")
				fx.git(fx.main, "branch", "next")
				fx.git(fx.sub, "branch", "next")

				fx.commit(fx.sub, "sub: fix")
				fx.pinSub("chore: bump sub with fix")
				fx.build("1.0.0-RC1")

				fx.git(fx.sub, "checkout", "--quiet", "next")
				fx.git(fx.main, "checkout", "--quiet", "next")
				fx.commit(fx.sub, "sub: next feature")
				fx.pinSub("chore: bump sub for next")
				fx.git(fx.sub, "merge", "--quiet", "--no-ff", "-m", mergeSubject, "main")
				// Both lines moved the pointer; the merge resolves it to sub's merge.
				fx.git(fx.main, "merge", "--quiet", "-s", "ours", "--no-ff", "--no-commit", "main")
				fx.pinSub(mergeSubject)
				fx.build("2.0.0-RC2")
			},
			order: []string{"1.0.0-RC1", "2.0.0-RC2"},
			want: map[string]changelog{
				"2.0.0-RC2": {
					Against: "1.0.0-RC1",
					Commits: []string{mergeSubject, "sub> " + mergeSubject, "chore: bump sub for next", "sub> sub: next feature"},
				},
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

					// A worker whose git cache is new. A recompute runs no
					// enrichment, so nothing has cloned the repositories there.
					h.git = &activity.GitActivities{Cache: backend.new(shortTempDir(t))}
					h.dropChangelogs()
					h.execute(forceChangelog, nil)
					h.assertChangelogs("force changelog on an empty git cache", tt.want)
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
			name:             "retried once the mark is just over an hour old",
			markAge:          65 * time.Minute,
			wantAfterPublish: found,
			wantAfterForce:   realigned,
		},
		{
			// Ten minutes short, so a slow run cannot carry the mark past the hour.
			name:             "not retried while the mark is just under an hour old",
			markAge:          50 * time.Minute,
			wantAfterPublish: notFound,
			wantAfterForce:   notFound,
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
