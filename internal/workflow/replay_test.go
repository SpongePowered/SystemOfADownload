package workflow_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	sdkworkflow "go.temporal.io/sdk/workflow"

	"github.com/spongepowered/systemofadownload/internal/workflow"
)

// Workflow IDs of the recordings; child IDs derive from their parent's.
const (
	v071Enrichment = "commit-enrichment-org.example-example-01a2b18a-988f-71f0-8ff5-f22ddffea32f"
	v071Index      = "version-batch-index-org.example-example-01a2b18a-988f-71f0-8ff5-f22ddffea32f"
	refsEnrichment = "replay-version-sync/3a55c4c37671/commit-enrichment"
)

// replayHistories are workflow histories recorded on earlier releases. A worker
// picks in-flight runs up after a deploy and replays them on the new code, so
// each must still replay: whole, and cut at lastEventID where a run is likely
// to be waiting when the deploy lands. See "Replay safety" in docs/WORKFLOWS.md.
var replayHistories = []struct {
	file       string
	workflowID string
	// lastEventIDs are the events, besides the last, to cut the history after.
	lastEventIDs []int64
}{
	{"v0.7.1/changelog-batch.json", v071Enrichment + "/changelog-batch", nil},
	{"v0.7.1/changelog-version-no-predecessor.json", v071Enrichment + "/changelog-batch/changelog-1.0", nil},
	// The previous build stored no submodules: v0.7.1 read no pointers from git.
	// 13 is StoreChangelog scheduled.
	{
		"v0.7.1/changelog-version-prev-without-submodules.json",
		v071Enrichment + "/changelog-batch/changelog-1.1",
		[]int64{13},
	},
	// 18 is StoreChangelog scheduled.
	{"v0.7.1/changelog-version-submodule-moved.json", v071Enrichment + "/changelog-batch/changelog-1.2", []int64{18}},
	// A slow local activity split the git reads over two workflow tasks: 13 is
	// the first batch of markers, 21 is StoreChangelog scheduled.
	{"v0.7.1/changelog-version-split-workflow-task.json", "replay-changelog-slow", []int64{13, 21}},
	{"v0.7.1/commit-enrichment.json", v071Enrichment, nil},
	{"v0.7.1/enrichment-batch.json", v071Enrichment + "/enrichment-batch", nil},
	{"v0.7.1/enrich-version-new-submodule.json", v071Enrichment + "/enrichment-batch/enrich-1.1", nil},
	{"v0.7.1/enrich-version-submodule-moved.json", v071Enrichment + "/enrichment-batch/enrich-1.2", nil},
	{"v0.7.1/github-author-resolution-empty.json", "replay-author-ok", nil},
	// 11 is the page's resolution scheduled.
	{"v0.7.1/github-author-resolution-final-failure.json", "replay-author-fail", []int64{11}},
	{"v0.7.1/github-author-resolution-page.json", "replay-author-ok", nil},
	{"v0.7.1/version-batch-index.json", v071Index, nil},
	// 17 is ExtractCommitFromJar scheduled, 23 is StoreCommitInfo scheduled: a
	// reindex deployed mid-run finishes these on the activities that skip the
	// jar download and keep a processed build.
	{"v0.7.1/version-index.json", v071Index + "/version-index-1.2", []int64{17, 23}},
	{"v0.7.1/version-ordering.json", "version-ordering-org.example-example-01a2b18a-988f-71f0-8ff5-f22ddffea32f", nil},
	// 34 is the enrichment child started, with the ordering child done.
	{"v0.7.1/version-sync.json", "replay-version-sync", []int64{34}},

	// 19 is StoreChangelog scheduled.
	{
		"changelog-references/changelog-version-prev-without-submodules.json",
		refsEnrichment + "/changelog-batch/changelog-1.1",
		[]int64{19},
	},
	// 23 is StoreChangelog scheduled.
	{
		"changelog-references/changelog-version-submodule-moved.json",
		refsEnrichment + "/changelog-batch/changelog-1.2",
		[]int64{23},
	},
	// 11 is the page's resolution scheduled.
	{"changelog-references/github-author-resolution-final-failure.json", "replay-author-fail", []int64{11}},
	{"changelog-references/github-issue-references-page.json", "replay-issue-references", []int64{11}},
	// 36 is the enrichment child started, with the ordering child done.
	{"changelog-references/version-sync.json", "replay-version-sync", []int64{36}},
}

func TestReplayHistories(t *testing.T) {
	t.Parallel()

	recorded, err := filepath.Glob(filepath.Join("testdata", "replay", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, h := range replayHistories {
		listed = append(listed, filepath.Join("testdata", "replay", filepath.FromSlash(h.file)))
	}
	slices.Sort(listed)
	if diff := cmp.Diff(listed, recorded); diff != "" {
		t.Errorf("replayHistories does not list exactly the files in testdata/replay (-listed +on disk):\n%s", diff)
	}

	for _, h := range replayHistories {
		for _, lastEventID := range append([]int64{0}, h.lastEventIDs...) {
			t.Run(fmt.Sprintf("%s@%d", h.file, lastEventID), func(t *testing.T) {
				t.Parallel()

				f, err := os.Open(filepath.Join("testdata", "replay", filepath.FromSlash(h.file)))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = f.Close() }()
				history, err := client.HistoryFromJSON(f, client.HistoryJSONOptions{LastEventID: lastEventID})
				if err != nil {
					t.Fatal(err)
				}

				// Registered the way cmd/worker registers them.
				replayer := worker.NewWorkflowReplayer()
				replayer.RegisterWorkflow(workflow.VersionSyncWorkflow)
				replayer.RegisterWorkflow(workflow.VersionBatchIndexWorkflow)
				replayer.RegisterWorkflow(workflow.VersionIndexWorkflow)
				replayer.RegisterWorkflow(workflow.VersionOrderingWorkflow)
				replayer.RegisterWorkflow(workflow.CommitEnrichmentWorkflow)
				replayer.RegisterWorkflow(workflow.EnrichmentBatchWorkflow)
				replayer.RegisterWorkflow(workflow.EnrichVersionWorkflow)
				replayer.RegisterWorkflow(workflow.ChangelogBatchWorkflow)
				replayer.RegisterWorkflow(workflow.ChangelogVersionWorkflow)
				replayer.RegisterWorkflow(workflow.GitHubAuthorResolutionWorkflow)
				replayer.RegisterWorkflow(workflow.GitHubIssueReferenceWorkflow)
				err = replayer.ReplayWorkflowHistoryWithOptions(nil, history, worker.ReplayWorkflowHistoryOptions{
					OriginalExecution: sdkworkflow.Execution{ID: h.workflowID},
				})
				if err != nil {
					t.Errorf("replay: %v", err)
				}
			})
		}
	}
}
