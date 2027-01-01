# Temporal Workflows

SystemOfADownload uses [Temporal](https://temporal.io/) to orchestrate artifact version syncing, asset indexing, commit extraction, version ordering, and GitHub author resolution. All workflows run on a single task queue (`version-sync`) with a single worker process.

## Architecture Overview

```
HTTP API (RegisterArtifact → triggers VersionSyncWorkflow)
         (PutArtifactSchema → triggers VersionOrderingWorkflow)
 |
 v
VersionSyncWorkflow ─────────────────────────────────────────────────┐
 ├── FetchVersions           (Sonatype maven-metadata.xml)           |
 ├── StoreNewVersions        (DB: compare + insert new versions)     |
 ├── VersionBatchIndexWorkflow (child, if new versions or ForceReindex)|
 │    └── VersionIndexWorkflow (per version, sliding window of 5)    |
 │         ├── FetchVersionAssets   (Sonatype REST API)              |
 │         ├── StoreVersionAssets   (DB)                             |
 │         ├── InspectJarsForCommits (pure logic)                    |
 │         └── ExtractCommitBatchWorkflow (child, if jars found)     |
 │              └── ExtractCommitWorkflow (per jar, window of 3)     |
 │                   ├── ExtractCommitFromJar (HTTP + zip parse)     |
 │                   └── StoreCommitInfo     (DB)                    |
 ├── VersionOrderingWorkflow (child, always runs for ALL versions)   |
 │    ├── FetchVersionSchema        (DB)                             |
 │    ├── FetchMojangManifest       (HTTP, optional)                 |
 │    ├── ComputeVersionOrdering    (DB read + sort + tag extract)   |
 │    ├── ApplyVersionOrdering x N  (DB write, batches of 500)       |
 │    └── StoreVersionTags x N     (DB write, batches of 500)        |
 └── CommitEnrichmentWorkflow (child, enriches commits + changelogs) |
      ├── FetchVersionsForEnrichment (DB: versions needing enrichment)|
      ├── EnrichmentBatchWorkflow  (sliding window of 3, parallel)   |
      │    └── EnrichVersionWorkflow (per version)                    |
      │         ├── EnsureRepoCloned       (local: git clone/fetch)  |
      │         ├── GetCommitDetails       (local: git show)         |
      │         ├── ResolveSubmodules      (local: .gitmodules)      |
      │         ├── [per submodule, parallel]                         |
      │         │    ├── EnsureRepoCloned  (local: submodule repo)   |
      │         │    └── GetCommitDetails  (local: submodule SHA)    |
      │         └── StoreEnrichedCommit    (DB)                      |
      └── ChangelogBatchWorkflow   (sequential, sort_order ASC)      |
           └── ChangelogVersionWorkflow (per version)                 |
                ├── GetPreviousVersionCommit (DB)                     |
                ├── [wait for N-1 enrichment if needed]               |
                ├── ComputeChangelog       (local: git log)           |
                ├── ResolveSubmodules x 2  (local: pointers at N-1, N)|
                ├── [per submodule with changed pointer]              |
                │    └── ComputeChangelog  (local: submodule log)     |
                ├── ListSubmoduleBumps     (local: git log --raw)     |
                ├── [per bump, then the submodule's own bumps]        |
                │    ├── ResolveRepo       (local: submodule repo)    |
                │    └── ComputeChangelog  (local: submodule log)     |
                └── StoreChangelog         (DB)                       |
──────────────────────────────────────────────────────────────────────┘
```

GitHub author resolution runs independently from ingestion:

```
GitHubAuthorResolutionWorkflow (singleton schedule, every 2m)
 ├── FetchVersionsNeedingAuthorResolution (DB: newest 50 IDs, marker missing or stale)
 ├── ResolveGitHubAuthorsBatch (one heartbeat-enabled keyset page)
 │    ├── infer usernames from GitHub noreply email addresses
 │    ├── read/write the persistent github_user_cache
 │    ├── query the GitHub commit API when needed
 │    └── lock and merge artifact_versions.commit_body (JSONB)
 └── ContinueAsNew with the next keyset cursor
      (also past a page that failed every attempt, unless it was rate limited or the token was rejected)
```

Keeping this workflow separate means Sonatype ingestion and git enrichment remain pure database/local-git operations. A GitHub outage or rate limit delays username resolution without delaying version ingestion, and unresolved historical rows are retried by later scheduled runs.

Issue reference resolution is a second, equally independent workflow of the same shape:

```
GitHubIssueReferenceWorkflow (singleton schedule, every 2m)
 ├── FetchVersionsNeedingIssueResolution (DB: newest 50 IDs, marker missing or stale;
 │                                        empty while no token or allowlist "none")
 ├── ResolveIssueReferencesBatch (heartbeat-enabled, one version at a time)
 │    ├── find #N / Repo#N / Owner/Repo#N / GitHub issue URLs in commit text
 │    ├── canonicalise renamed repositories, drop anything not allowlisted
 │    ├── confirm each referenced repository is public (guard, 10m memo)
 │    ├── read/write the persistent github_issue_cache
 │    ├── query the GitHub issues API for uncached keys
 │    └── lock and merge artifact_versions.commit_body (JSONB)
 └── ContinueAsNew with the next keyset cursor
      (also past a page that failed every attempt, unless it was rate limited or the token was rejected)
```

It shares the GitHub token and the `artifact_versions` row lock with author resolution, and nothing else: its own marker, schedule and cache. Either workflow can be paused, fail or be absent without affecting the other.

## Worker Deployment Versioning

The worker uses Temporal's [Worker Deployment Versioning](https://docs.temporal.io/workers#worker-versioning) to enable safe rolling updates. Each worker binary identifies itself with a deployment name and build ID, allowing Temporal to route workflows to compatible workers.

**Configuration (env vars):**
- `BUILD_ID` (required) — image tag or version identifier, set by the deployment pipeline. The worker will refuse to start if this is empty.
- `POD_NAME` (optional) — Kubernetes pod name, used as the Temporal client `Identity` for traceability in the Temporal UI.
- `GITHUB_TOKEN` (optional) — authenticates commit-author lookups for higher API limits and private repositories. Public GitHub repositories are queried without authentication when unset. Issue reference resolution does nothing without it.
- `ISSUE_REFERENCE_REPOS` (optional, also read by the server and the frontend) — comma-separated `owner/repo` list of repositories whose issues may be looked up and shown. Unset or empty uses the built-in default; `none` switches the feature off. See [GitHub Issue Reference Resolution](#github-issue-reference-resolution).

**Worker registration:**
```go
worker.Options{
    DeploymentOptions: worker.DeploymentOptions{
        UseVersioning: true,
        Version: worker.WorkerDeploymentVersion{
            DeploymentName: "soad-worker",
            BuildID:        cfg.BuildID,
        },
        DefaultVersioningBehavior: workflow.VersioningBehaviorAutoUpgrade,
    },
}
```

`AutoUpgrade` means in-flight workflows automatically move to the new build after `set-current-version` promotes it — no manual pinning needed.

A moved workflow replays its history on the new build, and the replay must issue the same commands the history records. A change to what a workflow schedules (an activity, a timer, a child workflow or that child's workflow ID) therefore has to sit behind `workflow.GetVersion`, or runs that are in flight during the deploy fail their workflow tasks with a non-determinism error until they time out. `VersionSyncWorkflow` has one such gate, `readable-child-ids`: a run that started its children before the IDs in [Reading the Temporal UI](#reading-the-temporal-ui) existed keeps the old ones. No scheduled sync run outlives its 30 minute execution timeout, so the old branch can be deleted (keeping the `GetVersion` call) in a release that goes out at least 30 minutes after this one. Rolling back to a build without the gate has the mirror problem: a run started on the newer build cannot replay on the older one, so pause the two sync schedules of each artifact and let open runs finish before rolling back.

### Replay safety

Every change to workflow code must keep the histories of the release in production replaying. Anything that changes the commands a run issues for a history it already has (an activity, local activity, timer, child workflow, child workflow ID, signal, or their order) goes behind `workflow.GetVersion(ctx, "<change-id>", workflow.DefaultVersion, 1)`, with the old code kept unchanged in the `DefaultVersion` branch. A decision taken only after an activity result arrives (such as continuing as new instead of failing) needs no gate: a run that has not reached it takes the new code.

`TestReplayHistories` (`internal/workflow/replay_test.go`) replays the histories under `internal/workflow/testdata/replay/<release>/` against the current code, whole and cut at the events listed for each, and fails on a non-determinism error. To add a history:

1. Run the workflow on the release to protect, on a throwaway dev server (`temporal server start-dev --port 7255 --search-attribute VersionSyncSource=Keyword --search-attribute ArtifactCoordinate=Keyword`) with fixture repositories, or take one from a real environment.
2. Export it: `temporal workflow show -w <workflow-id> -r <run-id> -o json > internal/workflow/testdata/replay/<release>/<name>.json`. Check it holds no local paths, host names or secrets.
3. Add a row to `replayHistories` with the original workflow ID (child workflow IDs derive from it) and the event IDs where an in-flight run is likely to wait, such as an activity being scheduled.

The replayer does not compare activity inputs. A task scheduled by the old release runs on the new worker with the old input, so an activity whose input shape changes must still accept the old one until no such task can exist.

Change IDs in use:

| Change ID | Workflow | Old branch can be deleted |
|-----------|----------|---------------------------|
| `readable-child-ids` | `VersionSyncWorkflow` | 30 minutes (the execution timeout) after the release that added it is current |
| `submodule-bumps-per-commit` | `ChangelogVersionWorkflow` | as `submodule-pointers-from-git` below, counted from the release that added it |
| `submodule-pointers-from-git` | `ChangelogVersionWorkflow` | once no `ChangelogVersionWorkflow` started before the release that added it is open. They are started with the abandon parent-close policy, so they outlive their `VersionSyncWorkflow` root. Check with `temporal workflow list --query 'WorkflowType="ChangelogVersionWorkflow" AND ExecutionStatus="Running" AND StartTime < "<release time>"'` |

To delete an old branch, keep the `GetVersion` call with its minimum raised to 1, and drop the histories that took the deleted branch (they would now fail by design).

**Promotion flow:** After deployment, an ArgoCD PostSync Job promotes the new build:
```
temporal worker deployment set-current-version \
    --deployment-name=soad-worker \
    --build-id=$BUILD_ID
```

The `DeploymentName` ("soad-worker") must match the `--deployment-name` in the PostSync job. The worker self-registers with Temporal on startup; the PostSync job then tells Temporal to route new workflow tasks to this build.

## Workflow Details

### VersionSyncWorkflow

The top-level orchestrator. Two Temporal Schedules are created per registered artifact:

| Schedule | Interval | Source | Purpose |
|----------|----------|--------|---------|
| `version-sync-fast-{g}-{a}` | 2m | `metadata` | Low-latency new-version detection via `maven-metadata.xml` |
| `version-sync-full-{g}-{a}` | 1h (±10m jitter) | `search`   | Correctness backstop via Sonatype REST component search |

Both schedules run the same `VersionSyncWorkflow`, differing only in the `Source` field they pass. The workflow dispatches `FetchVersions` on that field.

**Input:** `VersionSyncInput{GroupID, ArtifactID, ForceReindex, ForceChangelog, Source}`

Empty `Source` defaults to `search` for backward compatibility with any schedule actions still in flight at rollout.

**Steps:**
1. Fetch candidate versions from Sonatype.
   - `metadata`: one GET to `maven-metadata.xml` + per-new-candidate `VersionHasAssets` probe. The probe gates out versions whose POMs are listed in the metadata but whose assets aren't yet indexed (or whose only copies live in a `SONATYPE_REPO_DENY`-denied hosted repo). Without this gate the silent empty-assets return in `VersionIndexWorkflow` would leave permanent zero-asset ghost rows.
   - `search`: paginates `/v3/search` components. Sonatype indexes components after assets, so no probe is needed.
2. Compare against DB and store only new versions.
3. Launch batch indexing for new versions (assets + commits) — or **all** versions when `ForceReindex` is true.
4. Compute version ordering and extract schema-driven tags for **all** versions.

The ordering step runs for all versions (not just new ones) because `sort_order` is a relative ranking that must be recomputed when new versions are inserted. The `ForceReindex` flag is useful for backfilling data after schema changes (e.g. new asset columns).

A reindex replaces every version's assets but does not read a jar again when the version already has a commit: `ExtractCommitFromJar` answers from the database, and `StoreCommitInfo` leaves a version that already holds the same commit alone, so its enrichment and changelog survive. The jar is downloaded and read again only when it was republished, meaning no stored asset has the same hash as the jar, or the same URL with no hash to compare. `StoreVersionAssets` then clears the stored commit first. A version whose jar holds no commit is downloaded on every reindex.

### VersionBatchIndexWorkflow

Processes new versions using a **sliding window** pattern for bounded concurrency.

**Pattern:** Maintains up to 5 concurrent `VersionIndexWorkflow` children. Each child signals the parent on completion, freeing a window slot. Uses `ContinueAsNew` for pagination across large version sets (10 versions per workflow run).

This pattern prevents unbounded fan-out that could overwhelm the Sonatype API or database.

### VersionIndexWorkflow

Processes a single version: fetches assets from Sonatype, stores them, identifies jar files, and extracts git commit metadata from jar manifests.

**Steps:**
1. Fetch assets from Sonatype REST API (`/v3/search/assets`)
2. Store assets in `artifact_versioned_assets`
3. Identify `.jar` files as commit extraction candidates
4. Launch `ExtractCommitBatchWorkflow` if candidates found
5. Signal parent `VersionBatchIndexWorkflow` on completion

### ExtractCommitBatchWorkflow / ExtractCommitWorkflow

Downloads jar files and parses `META-INF/git.properties` or `META-INF/MANIFEST.MF` to extract git commit SHAs and repository URLs. Uses the same sliding window pattern as batch indexing (window size 3, page size 5).

### VersionOrderingWorkflow

Computes version sort ordering using schema-driven parsing and optionally the Mojang version manifest for correct Minecraft version placement.

**Steps:**
1. **Fetch schema** from DB (`artifacts.version_schema` JSONB column)
2. **Fetch Mojang manifest** if `schema.UseMojangManifest` is true
3. **Compute ordering**: parse all versions with schema, apply manifest positions, sort, assign `sort_order` ranks, extract tags
4. **Apply ordering** in batches of 500 (update `sort_order` in DB)
5. **Store tags** in batches of 500 (delete stale + upsert new tags)

## Version Schema

Each artifact can have a `version_schema` stored as JSONB that defines how its version strings are parsed. The schema uses regex named capture groups to extract components like Minecraft version, API version, and platform-specific versions (Forge, NeoForge).

```json
{
  "use_mojang_manifest": true,
  "variants": [
    {
      "name": "current",
      "pattern": "^(?P<minecraft>...)-(?P<api>\\d+\\.\\d+\\.\\d+)(?:-(?P<qualifier>RC)(?P<build>\\d+))?$",
      "segments": [
        {"name": "minecraft", "parse_as": "minecraft", "tag_key": "minecraft"},
        {"name": "api", "parse_as": "dotted", "tag_key": "api"}
      ]
    },
    {
      "name": "beta-era",
      "pattern": "^(?P<minecraft>...)-(?P<api>\\d+\\.\\d+\\.\\d+)-(?P<qualifier>BETA)-(?P<build>\\d+)$",
      "segments": [...]
    }
  ]
}
```

**Variants** are tried in order; the first regex match wins. This allows a single schema to handle multiple historical version formats (e.g., current RC format and legacy BETA format).

**Segment rules** control how each captured group is parsed for comparison:
- `minecraft` — recursively parsed as a Minecraft version (handles `1.21.10`, `25w41a`, `1.21.11-pre1`, `26.1-snapshot-2`)
- `dotted` — dot-separated integers (`17.0.1` → `[17, 0, 1]`)
- `integer` — single integer (`2838`)
- `ignore` — captured but not used in comparison

**Tag extraction:** Segments with a `tag_key` produce version tags stored in `artifact_versioned_tags`. For example, parsing `1.21.10-17.0.1-RC2547` produces tags `minecraft=1.21.10` and `api=17.0.1`.

**Variant ordering:** When comparing versions from different variants (e.g., a beta-era version vs a current-format version with the same Minecraft version), the variant's position in the list acts as a tiebreaker. Variants should be listed newest-first — earlier variants sort as newer.

**Schema management:** The version schema is managed via `PUT /groups/{groupID}/artifacts/{artifactID}/schema`. Updating the schema triggers a `VersionOrderingWorkflow` with workflow ID `version-ordering/{groupID}:{artifactID}` and `TERMINATE_EXISTING` conflict policy — any in-flight ordering with stale schema is cancelled and restarted.

## Periodic Version Sync (Temporal Schedules)

When an artifact is registered, **two** Temporal Schedules are created to periodically poll Sonatype. The pair splits the latency goal (fast) from the correctness goal (complete).

**Fast schedule** — `version-sync-fast-{groupID}-{artifactID}`
- **Interval:** every 2 minutes with 15s jitter
- **Source:** `metadata` — one GET to `maven-metadata.xml` plus an asset-presence probe for each candidate new version
- **Overlap policy:** `BUFFER_ONE` — if a sync is running when the next tick fires, one run is queued and starts after the current finishes
- **Trigger immediately:** yes — the first sync runs at registration time

**Full schedule** — `version-sync-full-{groupID}-{artifactID}`
- **Interval:** every 1 hour with 10-minute jitter (spreads REST-API load across artifacts)
- **Source:** `search` — paginates the REST component-search API (authoritative list)
- **Overlap policy:** `SKIP` — if an hourly tick fires while the previous hourly run is still going, drop the tick. The fast path is already covering latency.

**Workflow execution timeout:** 30 minutes on both schedules. Bounds a wedged parent.

**Concurrency model:** each fire is its own workflow execution: the schedule's action carries a workflow ID (`version-sync-fast/{groupID}:{artifactID}` or `version-sync-full/...`) and Temporal appends the scheduled time. See [Reading the Temporal UI](#reading-the-temporal-ui). Cross-schedule concurrent runs are possible but rare (jitter windows of 15s and 10m). Idempotency against concurrent runs relies on:
- `UNIQUE(artifact_id, version)` in the `artifact_versions` table
- The pre-insert "already stored" filter inside `StoreNewVersions`
- The metadata path's probe gate (ensures we don't race REST discovery to create a ghost row)

**Legacy schedule ID:** before the dual-schedule rollout, schedules were named `version-sync-{groupID}-{artifactID}`. Existing namespaces need the temporal CLI commands in the runbook section below to convert.

## GitHub Author Resolution

`GitHubAuthorResolutionWorkflow` backfills and maintains the optional `githubUsername` fields stored inside `artifact_versions.commit_body`. The HTTP API and frontend prefer that username and link to the matching GitHub profile; the original git author name remains the fallback.

The server ensures one global Temporal Schedule exists:

| Setting | Value |
|---------|-------|
| Schedule ID | `github-author-resolution` |
| Workflow ID | `github-author-resolution-{scheduled time}` |
| Interval | 2 minutes (±15s jitter) |
| Overlap policy | `SKIP` |
| Workflow execution timeout | 2 hours |
| Task queue | `version-sync` |
| Initial state | Running |

The execution timeout bounds an entire `ContinueAsNew` chain, not a single page, so a wedged backfill is abandoned and restarted from the newest page instead of running forever behind a `SKIP` that would hide every later tick.

The schedule is created running, so the backfill starts as soon as the deployment (with migrations `000006_github_author_resolution` and `000007`–`000009` `author_resolution_monotonic_index_*` applied) rolls out. `GITHUB_TOKEN` should be configured on the worker first: public repositories can be queried without a token, but unauthenticated requests are limited to 60/hour and the worker logs a startup warning when the token is missing. Schedule creation failures at server startup are logged, not fatal, and creation never updates an existing schedule — spec changes in code require deleting and recreating it. The one thing the server does bring up to date on an existing schedule is the workflow ID its runs are started under (see [Existing schedules](#existing-schedules)).

Pause the schedule without losing progress:

```bash
temporal schedule pause \
  --schedule-id github-author-resolution \
  --namespace <namespace> \
  --address <host>
```

Each workflow chain scans enriched versions newest-first in 50-row keyset pages. The page is dispatched as one batch activity, then the workflow uses `ContinueAsNew` with the oldest ID as its cursor. The chain drains the entire unresolved history and ends when it reaches an empty page; the next scheduled fire starts from the newest unresolved row again.

Resolution covers the head commit, direct submodule commits, the main changelog, and recursively nested submodule changelogs. The batch activity reads every version in the page without locking, deduplicates authors across the whole page, and serves them from `github_user_cache` in a single `WHERE author_email = ANY(...)` query. Only the remaining misses reach GitHub, so a page normally costs no API calls at all. Usernames embedded in GitHub noreply email addresses are parsed locally and never consume a lookup or a cache row.

- Cache entries expire after 30 days, hits and misses alike; "GitHub has no account for this address" is as stable an answer as a username.
- Cache keys are normalized lowercase author email addresses.
- Authors without an email are deduplicated and cached under a synthetic `commit:<repo>@<sha>` key in the same table, so their lookups also survive retries.

Only once all GitHub work for the page is finished does the activity lock each `artifact_versions` row with `SELECT ... FOR UPDATE`, re-read the latest JSONB value, merge usernames, and stamp the marker. No row lock is ever held across a GitHub call. Changelog writes use the same row lock and clear the marker, because a recomputed changelog may contain new unresolved authors.

The marker is an `authorResolution` object rather than a bare timestamp:

```json
{ "at": "2026-07-27T01:00:00Z", "unresolved": 3, "schema": 1 }
```

`unresolved` counts author entries with no associated GitHub account. `schema` is the version of the resolution logic that produced the result, so the keyset query selects versions whose marker is **missing or stale**. Raising `domain.AuthorResolutionSchema` therefore re-resolves the entire history on the next unpaused run. Because a partial index predicate cannot be parameterised, the schema version is a literal in both `db/query.sql` and `idx_versions_github_authors_unresolved`; bumping it requires migrations that replace that index (see [Index Migrations](#index-migrations)), or the keyset scan silently stops being indexed.

"Stale" is monotonic on both sides: the SQL predicate is `COALESCE((commit_body->'authorResolution'->>'schema')::int, 0) < N` and the Go check treats `schema >= N` as current (migrations `000007`–`000009`, `author_resolution_monotonic_index_*`). A row stamped by a newer build is therefore current for an older one too, so rolling back past a schema bump, or running both builds during a rollout, does not make every tick rescan rows that the older build then skips. The cast means `schema` must stay a JSON integer: a non-integer value on an enriched row makes that row's write fail.

The resolution activity records the next version index in a Temporal heartbeat, so an activity retry resumes within the page rather than repeating completed versions. Every GitHub result is written to the shared cache as soon as it is known, which means a resumed attempt re-reads earlier answers from the cache instead of paying for them twice.

Transient failures (database or GitHub errors) fail the activity so Temporal retries it, up to five attempts with a 10 minute start-to-close budget per attempt and no schedule-to-close cap — a rate-limited attempt may wait out the reset (up to ~an hour) before retrying, with the chain's 2 hour execution timeout as the backstop. What happens when retries are exhausted depends on the cause:

- **Rate limit** (ApplicationError type `GithubRateLimit`): the run fails and the chain ends. Older pages would hit the same limit, so the next scheduled tick starts a fresh chain instead.
- **Rejected token** (ApplicationError type `GithubUnauthorized`): not retried; the run fails and the chain ends, since every other lookup would be rejected too.
- **Cancellation**: the run ends cancelled.
- **Anything else**: the workflow logs `skipping GitHub author page after final failure` with the page's newest and oldest version IDs, then continues as new past that page. Every chain restarts from the newest unresolved version, so failing here would put all older versions behind one page that fails the same way on every tick. During a full GitHub outage a chain can skip many pages this way before it ends; it does no harm, and the following chains pick those versions up again.

In every case no marker is stamped on the failed page, so nothing is lost and a later chain retries it. Versions that can never resolve (row deleted, or a `commit_body` that no longer parses) are logged and skipped, so a single bad row cannot stall the backfill. GitHub rate-limit responses use `Retry-After` (secondary/abuse limits) or `X-RateLimit-Reset` (primary limit) to set Temporal's next retry delay.

The activity returns counts only — versions stamped, authors resolved, authors unresolved — so commit bodies never enter workflow history.

## GitHub Issue Reference Resolution

`GitHubIssueReferenceWorkflow` finds issue and pull request references in stored commit messages, resolves each to the issue it meant when the commit was written, and stores the result beside the commit. The downloads page shows them as chips after the commit message, with the issue title as a tooltip; the HTTP API returns them as `references` on each commit.

Commit `message` and `body` are never rewritten. The workflow only adds a `references` array to each commit and an `issueResolution` marker to the version.

| Setting | Value |
|---------|-------|
| Schedule ID | `github-issue-reference-resolution` |
| Workflow ID | `github-issue-reference-resolution-{scheduled time}` |
| Interval | 2 minutes (±15s jitter) |
| Overlap policy | `SKIP` |
| Workflow execution timeout | 2 hours, for the whole `ContinueAsNew` chain |
| Task queue | `version-sync` |
| Initial state | Running; does nothing until `GITHUB_TOKEN` is set on the worker |

A version is eligible as soon as enrichment stamps `enrichedAt`, and again whenever `StoreChangelog` recomputes its changelog (which clears both the author and the issue marker). There is no signal or child-workflow coupling to enrichment or to author resolution.

### What counts as a reference

- Shorthand: `#N`, `Repo#N`, `Owner/Repo#N`, with `N` from 1 to 99999.
- Full URLs: `https://github.com/{owner}/{repo}/issues/{N}` and `.../pull/{N}`. The host must be exactly `github.com`.
- Scanned text: the head commit's message and body, submodule head messages, and every changelog commit message, including nested submodule changelogs.
- At most 50 distinct references per commit and 500 per version; extras stay plain text.

A bare `#N` belongs to the repository the commit lives in. `Repo#N` borrows that repository's owner.

### Renamed repositories

SpongePowered renamed repositories, so the same written name means different repositories in different years. Names **written in commit text** are resolved by the commit's author date:

| Written | Commit date | Resolves to |
|---------|-------------|-------------|
| `SpongePowered/SpongeCommon` | any | `SpongePowered/Sponge` |
| `SpongePowered/Sponge` | before 2016-01-01 | `SpongePowered/SpongeForge` |
| `SpongePowered/Sponge` | 2020-12-01 or later | `SpongePowered/Sponge` |
| `SpongePowered/Sponge` | in between, or no date | not resolved |

The date rules never apply to the repository a commit **lives in**. That value comes from the artifact's registered repositories or the recorded submodule URL, so it is an identity, not something someone typed. Only the `SpongeCommon → Sponge` row applies to it, which is what makes bare `#N` in legacy `SpongeCommon.git` submodule commits resolvable.

A reference is dropped when the issue was created more than 14 days after the commit: an issue cannot be referenced before it exists. This catches a bare `#N` that meant a sibling repository whose number was simply not taken yet in this one. The activity reports how many it dropped (`droppedByDate`). A bare `#N` that meant another repository, where this repository's #N already existed, cannot be detected and resolves to the wrong issue.

### Repository allowlist

`ISSUE_REFERENCE_REPOS` is read by the worker, the server and the frontend.

| Value | Meaning |
|-------|---------|
| unset or empty | the default list: `SpongePowered/Sponge`, `SpongeForge`, `SpongeVanilla`, `SpongeAPI`, `Mixin`, and `MinecraftForge/MinecraftForge` |
| `none` | nothing is looked up and nothing is shown |
| `owner/repo,owner/repo,...` | exactly those repositories (at most 32, matched case-insensitively) |
| malformed | logged as an error and treated as `none`; the binary still starts |

Each binary logs its effective list at startup (`issue reference repositories`). The worker's copy decides what is looked up; the server's and frontend's copies decide what is shown, and each drops any stored reference to a repository it does not list. Set all three from one IaC value.

**Public-only guard.** Before the worker uses a listed repository for a version, it asks `GET /repos/{owner}/{repo}` and proceeds only when GitHub reports `private: false` under exactly that name. The answer is reused for 10 minutes. A repository that fails is neither looked up, read from the cache nor stored, and a warning is logged. This keeps a token that can read private repositories from publishing their issue titles when a private repository is listed by mistake. The guard does not reach references already stored; see the runbook below.

Titles are shown for every listed repository, including ones SpongePowered does not moderate.

### Cache

`github_issue_cache` holds one row per issue, keyed by lowercase `owner/repo#number`.

- **Hits never expire.** A title is a snapshot taken at resolution; a later edit on GitHub does not propagate, and a re-merge costs no API calls.
- A 404/410 is remembered for 30 days. A redirect (transferred issue), a 403 that is not a rate limit, or an undecodable response is remembered for 1 day.
- `suppressed = true` is a takedown: the key merges as a miss. Rows are never deleted for a takedown, and a later lookup of the same issue leaves the flag alone.
- Titles are sanitised before they are stored: control and format characters (including bidirectional overrides) removed, whitespace collapsed, capped at 200 characters.

Redirects are never followed, so a lookup cannot leave the repository it named. A transferred issue is therefore not linked.

### Failure handling

| Condition | Outcome |
|-----------|---------|
| Issue missing, moved, or otherwise unusable | Cached as a miss; the version is still stamped |
| Transport error, 5xx | Activity fails and is retried (5 attempts). After the last attempt the workflow logs it and continues past the page; those versions keep no marker and are retried by the next chain |
| Bad credentials (401) | Not retried. The run fails with `GithubUnauthorized` and the chain ends |
| Rate limited, or fewer than 500 requests left in the hour | Activity fails with `GithubRateLimit` and a retry delay until the reset. After the last attempt the chain ends; the next tick resumes from the cache |
| `GITHUB_TOKEN` unset, or allowlist `none` | The fetch activity returns an empty page; versions stay unstamped |
| Version deleted, or `commit_body` no longer parses | Logged and skipped |
| `commit_body` changed between the lookups and the row lock | Marker left off; the next tick retries |

The 500-request floor leaves budget for author resolution, which shares the token. Activities exchange version IDs and counts only; errors from the GitHub client carry a status code and request id, never a response body.

### Marker and index

```json
{ "at": "2026-11-17T01:00:00Z", "schema": 1, "references": 7 }
```

`schema` is the version of the resolution logic. Raising `domain.IssueResolutionSchema` re-merges the whole history from the cache on the next run; it needs migrations replacing `idx_versions_issue_refs_unresolved` (see [Index Migrations](#index-migrations)), because the literal is duplicated in the index and in `ListVersionsNeedingIssueResolution` (guarded by `TestIssueResolutionSchemaMatchesSQL`).

### Operations

**Rollout order:** migrations `000010` and `000011` → worker (promoted as the current build) → server (creates the schedule) → frontend. A scheduled run that starts before the new worker build is promoted waits on a build without this workflow and, with `SKIP`, hides later ticks until promotion or the 2 hour timeout.

**Kill switch:** set `ISSUE_REFERENCE_REPOS=none` on the frontend and server. Pausing the schedule does not hide anything: stored references keep rendering.

**Take down one title:**

1. If urgent, set `ISSUE_REFERENCE_REPOS=none` on the frontend and server and confirm it in their startup logs.
2. Pause the schedule and wait for the running chain to finish, so no merge holding the old title in memory writes it back.
3. `UPDATE github_issue_cache SET suppressed = true WHERE ref_key = lower('<owner/repo#n>');`
4. `UPDATE artifact_versions SET commit_body = commit_body - 'issueResolution' WHERE commit_body ? 'issueResolution';`
5. Unpause, wait for the chain to drain, verify, and put `ISSUE_REFERENCE_REPOS` back.

Step 4 clears every marker (a few thousand row rewrites, well under a second) instead of trying to select the affected versions; the re-merge reads hits from the cache and makes no API calls for them. Copies already fetched through the public API cannot be recalled.

**A listed repository went private:**

1. Remove it from `ISSUE_REFERENCE_REPOS` on the frontend and server. Its chips stop rendering.
2. Remove it on the worker; pause the schedule and wait for the running chain.
3. `UPDATE github_issue_cache SET suppressed = true WHERE starts_with(ref_key, lower('<owner/repo>#'));`
4. Clear the markers (step 4 above), unpause, and let the chain drain. The re-merge drops the stored references.

**Change the allowlist:** roll the new value to all three binaries and check each startup log line. After adding a repository, clear the markers to pick up references that were rejected before. After removing one, roll the frontend and server first, then the worker, then clear the markers so a later configuration regression cannot bring the chips back.

**Pause without losing progress:**

```bash
temporal schedule pause \
  --schedule-id github-issue-reference-resolution \
  --namespace <namespace> \
  --address <host>
```

## On-Demand Sync Trigger

The `POST /groups/{groupID}/artifacts/{artifactID}/sync` endpoint triggers a schedule immediately. The query parameter `source` chooses which schedule to fire:

- `?source=metadata` (default when omitted) — fires the fast schedule. Use after publishing a new version to Sonatype so SOAD indexes it right away.
- `?source=search` — fires the full REST-pagination schedule. Use when `maven-metadata.xml` is suspected stale and you want to force the correctness backstop immediately.

**Auth:** Requires the same `ADMIN_API_TOKEN` bearer token as other write operations.

**Response codes:**
- `200` — sync triggered successfully
- `404` — no schedule found (artifact may not be registered)
- `500` — Temporal unreachable or internal error

**How it works:** The endpoint calls `ScheduleHandle.Trigger()` on the existing schedule. The schedule's `BUFFER_ONE` overlap policy means rapid repeated triggers are safe — at most one extra run is queued. A triggered run is named like a scheduled one, with the time of the trigger: `version-sync-fast/{groupID}:{artifactID}-{time}`.

### Reusable GitHub Action

A reusable workflow at `.github/workflows/trigger-sync.yml` allows other SpongePowered repos to trigger a sync after publishing artifacts:

```yaml
jobs:
  notify-soad:
    uses: SpongePowered/SystemOfADownload/.github/workflows/trigger-sync.yml@dev
    with:
      group-id: org.spongepowered
      artifact-id: spongeapi
      api-url: https://dl-api.spongepowered.org
    secrets:
      admin-token: ${{ secrets.SOAD_ADMIN_TOKEN }}
```

**Setup for consuming repos:**
1. Add a `SOAD_ADMIN_TOKEN` organization secret (or per-repo secret) containing the SOAD `ADMIN_API_TOKEN` value.
2. Add the `uses:` job above to your release/publish workflow, after the step that pushes artifacts to Sonatype.

**Note:** Sonatype replication may take a few seconds. If the sync runs before the artifact is visible in Sonatype, the next scheduled poll (within 2 minutes) will catch it.

## Workflow Conflict Policies

| Trigger | Workflow | Conflict Policy | Behavior |
|---------|----------|----------------|----------|
| Fast schedule (2m) | VersionSyncWorkflow | `BUFFER_ONE` | Queue one run if current sync still running |
| Full schedule (1h) | VersionSyncWorkflow | `SKIP` | Drop the tick if a previous full run is still going |
| GitHub author schedule (2m) | GitHubAuthorResolutionWorkflow | `SKIP` | Drop the tick while the singleton backfill/resolution chain is still running |
| GitHub issue reference schedule (2m) | GitHubIssueReferenceWorkflow | `SKIP` | Drop the tick while the singleton backfill/resolution chain is still running |
| `POST .../sync` | VersionSyncWorkflow | — | Fires target schedule (default: fast; `?source=search` for full) |
| `PutArtifactSchema` | VersionOrderingWorkflow | `TERMINATE_EXISTING` | Cancel stale run, restart with new schema |

The `PutArtifactSchema` trigger uses `ALLOW_DUPLICATE` reuse policy so workflows can be re-run after completion.

## Reading the Temporal UI

A workflow ID says what the run is. A top-level run is named after what started it, and every child adds one `/segment` to its parent's ID, so a whole run shares one prefix.

| Started by | Workflow | Workflow ID |
|------------|----------|-------------|
| Schedule `version-sync-fast-{g}-{a}` | VersionSyncWorkflow | `version-sync-fast/{g}:{a}-{time}` |
| Schedule `version-sync-full-{g}-{a}` | VersionSyncWorkflow | `version-sync-full/{g}:{a}-{time}` |
| Schedule `github-author-resolution` | GitHubAuthorResolutionWorkflow | `github-author-resolution-{time}` |
| Schedule `github-issue-reference-resolution` | GitHubIssueReferenceWorkflow | `github-issue-reference-resolution-{time}` |
| `PutArtifactSchema` | VersionOrderingWorkflow | `version-ordering/{g}:{a}` |

`{g}:{a}` is the artifact coordinate, the same value as the `ArtifactCoordinate` search attribute. `{time}` is added by Temporal, not by this code: the UTC time the action was due, to the second, such as `2026-12-18T19:00:00Z`. For a scheduled tick that is the time on the schedule's grid, before jitter. For `POST .../sync` or a trigger from the UI it is the time of the trigger. A `ContinueAsNew` chain keeps its workflow ID, so every page of one GitHub backfill is a run of the same ID.

The children of one sync run:

```
version-sync-fast/org.spongepowered:spongevanilla-2026-12-18T19:00:00Z    VersionSyncWorkflow
 ├── …/ca2d93450786/batch-index                                           VersionBatchIndexWorkflow
 │    └── …/version-index-1.21.4-14.0.0-RC1234                            VersionIndexWorkflow
 ├── …/ca2d93450786/ordering                                              VersionOrderingWorkflow
 └── …/ca2d93450786/commit-enrichment                                     CommitEnrichmentWorkflow
      ├── …/enrichment-batch                                              EnrichmentBatchWorkflow
      │    └── …/enrich-1.21.4-14.0.0-RC1234                              EnrichVersionWorkflow
      └── …/changelog-batch                                               ChangelogBatchWorkflow
           └── …/changelog-1.21.4-14.0.0-RC1234                           ChangelogVersionWorkflow
```

Each `…` stands for the full ID of the line's parent, so the last line in full is `version-sync-fast/org.spongepowered:spongevanilla-2026-12-18T19:00:00Z/ca2d93450786/commit-enrichment/changelog-batch/changelog-1.21.4-14.0.0-RC1234`.

`ca2d93450786` is the last group of the sync run's run ID. It is there because a workflow ID alone does not identify a run: Temporal starts a manual trigger with `ALLOW_DUPLICATE`, so two triggers of one schedule in the same second, or a backfill, give a second run the workflow ID of a closed one. The per-version children are abandoned when their batch closes and are retried up to three times, so they can still be open when that second run starts. Without the segment the second run would ask for a child ID that is still in use, and a batch whose child fails to start waits for it until the sync run times out. A `ForceChangelog` run, which an operator starts by hand under an ID of their choosing, has a single child `{workflow ID}/changelog-batch`; give each such run its own workflow ID.

To find things in the UI or with `temporal workflow list --query`:

- Everything one sync run did: `WorkflowId STARTS_WITH "version-sync-fast/org.spongepowered:spongevanilla-2026-12-18T19:00:00Z"`.
- Every fast sync of one artifact: `WorkflowId STARTS_WITH "version-sync-fast/org.spongepowered:spongevanilla-"`. `ArtifactCoordinate = "org.spongepowered:spongevanilla"` finds both the fast and the full runs, without their children.
- What a failed child belonged to: read its ID from the left.

### Existing schedules

`ScheduleClient.Create` never updates, so a schedule created by an older build would keep starting runs under the ID it was created with (a random UUID, before these names). At every start the server therefore calls `EnsureSchedule` for the two singleton schedules and, in the background, for the fast and full schedule of every registered artifact:

- schedule missing: it is created from the options in code;
- the action's workflow ID differs: only that ID is updated, logged as `updating schedule action workflow ID` with the old and new value;
- the ID already matches: nothing is sent.

Spec, overlap policy, pause state and note of an existing schedule are sent back as read, so an operator's edits survive; changing those in code still means deleting and recreating the schedule. Runs that are open when a schedule is updated keep their ID, and the next fire uses the new one. The per-artifact pass ends with one `version sync schedules reconciled` log line carrying `checked`, `changed` and `failed` counts.

### Changing an ID

- **Schedule IDs** are looked up by `POST .../sync` and by operators. Renaming one means deleting the schedule and creating a new one.
- **Action workflow IDs** (the first table) are options in `internal/httpapi/handler.go`; `EnsureSchedule` applies a change at the next server start.
- **Child workflow IDs** are recorded in workflow history. Changing one needs a `workflow.GetVersion` branch (see [Worker Deployment Versioning](#worker-deployment-versioning)) and an update to `TestVersionSyncWorkflowChildIDs`.

## Migrating Legacy Schedules

Namespaces that predate the dual-schedule rollout still have a single `version-sync-{g}-{a}` schedule per artifact. Convert each artifact with the temporal CLI: create the fast + full pair first, then delete the legacy schedule (same create-before-delete ordering the code uses, so at every moment the artifact has at least one schedule firing).

A server build that has `EnsureVersionSyncSchedules` creates a missing fast + full pair for every registered artifact when it starts, so on such a build only step 3 is left.

Substitute the correct `<group>`, `<artifact>`, `<namespace>`, and `<host>` values and run per artifact:

```bash
# 1. Fast: 2m metadata
temporal schedule create \
  --schedule-id "version-sync-fast-<group>-<artifact>" \
  --workflow-id "version-sync-fast/<group>:<artifact>" \
  --workflow-type VersionSyncWorkflow \
  --task-queue version-sync \
  --interval 2m --jitter 15s \
  --overlap-policy BufferOne \
  --execution-timeout 30m \
  --input '{"GroupID":"<group>","ArtifactID":"<artifact>","Source":"metadata"}' \
  --namespace <namespace> --address <host>

# 2. Full: 1h search
temporal schedule create \
  --schedule-id "version-sync-full-<group>-<artifact>" \
  --workflow-id "version-sync-full/<group>:<artifact>" \
  --workflow-type VersionSyncWorkflow \
  --task-queue version-sync \
  --interval 1h --jitter 10m \
  --overlap-policy Skip \
  --execution-timeout 30m \
  --input '{"GroupID":"<group>","ArtifactID":"<artifact>","Source":"search"}' \
  --namespace <namespace> --address <host>

# 3. Delete legacy (only after the two above succeed)
temporal schedule delete \
  --schedule-id "version-sync-<group>-<artifact>" \
  --namespace <namespace> --address <host>
```

Notes:
- `--workflow-type VersionSyncWorkflow` must match the name the worker registers — confirm in the Temporal UI under Task Queues → `version-sync` → Workflows before running.
- `--input` field names must match Go struct capitalization (`GroupID`, `ArtifactID`, `Source`) since the SDK uses the default JSON payload converter.
- If your `temporal` CLI version doesn't support `--trigger-immediately` on `schedule create`, run `temporal schedule trigger --schedule-id version-sync-fast-<g>-<a> --namespace <ns>` right after creation to kick off the first sync; otherwise the first fast tick arrives within 2 minutes.
- Don't trigger the full schedule on rollout — staggering its first fire via jitter avoids all artifacts hammering Sonatype at once.

**Rollback:** recreate the legacy schedule (same shape as the fast schedule but with `--schedule-id "version-sync-<g>-<a>"` and omit the `"Source"` field from `--input`; the activity defaults to `search`, matching pre-feature behavior), then `temporal schedule delete` the fast and full ones.

**Partial-failure recovery:** if a create succeeds but a subsequent delete fails (Temporal blip mid-run), the artifact ends up with both the legacy and the new pair firing until the delete is retried. Harmless — the extra legacy run does the same work as one of the new ones; idempotency at the DB layer absorbs the overlap. Re-run the `temporal schedule delete` for the legacy ID when convenient.

## Search Attributes

`VersionSyncWorkflow` upserts two custom search attributes on each run:

- `VersionSyncSource` (keyword) — `search` or `metadata`, the source actually dispatched.
- `ArtifactCoordinate` (keyword) — `<groupID>:<artifactID>`, for one-click filtering in the Temporal UI.

These must be registered in the namespace before first use:

```
temporal operator search-attribute create --name VersionSyncSource --type Keyword
temporal operator search-attribute create --name ArtifactCoordinate --type Keyword
```

If unregistered, `UpsertTypedSearchAttributes` logs a warning and the workflow continues normally.

### CommitEnrichmentWorkflow

Enriches version commit records with full git details (message, author, date, submodule state) and computes changelogs between consecutive versions. Runs after `VersionOrderingWorkflow` so sort order is known.

**Two-phase approach:**

1. **Enrichment phase** (parallel): For each version with a commit SHA but no enrichment, clones the git repo (bare, cached on the worker), resolves full commit details via `git show`, and resolves submodule SHAs from `.gitmodules`. Different versions can be enriched in parallel.

2. **Changelog phase** (sequential): For each version in ascending sort order, computes `git log prevSHA..curSHA` for the main repo and each submodule where the pointer changed. Each changelog commit is stored with its subject and body. A body is cut at 2 KB, and once the bodies of one repository's changelog reach 256 KB of JSON the remaining commits keep only their subject, so the stored changelog stays under Temporal's 2 MB payload limit. Changelogs computed before bodies were kept gain them on a `ForceChangelog` sync. Sequential processing guarantees N-1 is enriched before N computes its changelog.

**Worker-local git cache:** Git repos are stored as bare clones under `$GIT_CACHE_DIR` (default `/var/cache/soad/git`). A per-repo mutex prevents concurrent git operations on the same directory. `MaxConcurrentLocalActivityExecutionSize: 4` caps total simultaneous git operations.

**Repo transitions:** When consecutive versions use different repositories (e.g., SpongeForge repo for <=1.12, Sponge repo for >=1.16), the main-repo changelog is skipped since there's no common git history. Submodule changelogs may still be computed if both versions share a common submodule.

**Predecessor lookup:** The predecessor of a version is the build of the same artifact with the next-lower `sort_order` (> 0) that has a commit SHA and is not marked `error_commit_not_found`. `GetPreviousVersionCommit` takes the version ID and resolves the predecessor from the version's `sort_order` at the time of the call, in one SQL statement. The `SortOrder` carried in the batch and child workflow inputs is a snapshot from when the batch was built and is never used for this: `VersionOrderingWorkflow` renumbers `sort_order` whenever a build is indexed, so a batch that is still running would otherwise diff against the wrong build. Only "no such row" means there is no predecessor. A database error fails the activity so Temporal retries it, and a version ID that is not positive (what a task scheduled with the earlier `{ArtifactID, SortOrder}` input decodes to) is a non-retryable `InvalidInput` error, so the changelog workflow fails visibly instead of storing a build without a changelog.

**Submodule changelogs:** The submodule pointers of both N-1 and N are read from git (`ResolveSubmodules` on each commit), and a submodule gets a changelog when the two pointers differ. The `submodules` list stored on a version during enrichment only holds the submodules whose pointer moved in that version, so it is not used as the starting point: a pointer that stayed put in N-1 and moved in N would be missed. Each repository is looked up in the worker's git cache without a network call when the clone is there and holds the commits about to be read. A repository that is missing is cloned, and a submodule repository that lacks one of the two pointer commits is fetched, so a changelog recompute (which runs no enrichment, the only other step that clones) also works on a worker whose cache is new or behind. A submodule that still cannot be read is left out of the changelog and logged as `submodule changelog left out`.

**Submodule bumps:** Each changelog commit that moved a submodule pointer carries the submodule commits it brought in, in its own `submoduleChangelogs`, and those commits carry the bumps of the submodule's own submodules in turn, down to the same depth limit. `ListSubmoduleBumps` reads the pointer moves of every commit in the range with one `git log --raw`, a merge's against its first parent: Sponge moves the SpongeAPI pointer in the merge that brings a branch up as often as in a commit of its own. Merges are handled last and list only the submodule commits no other bump in the build lists, so a bump made on a merged branch stays on the commit that made it. As in the main changelog, a bump leaves out the submodule commits the previous build's pointer already had (at nested depths, the pointer inside the previous build's submodule): when the previous build is on a maintenance line, the merge that brings that line up would otherwise list its submodule work again. The per-build submodule changelogs then keep only the commits no bump claimed, and a per-build changelog left empty is dropped. Bumps are bounded to 1,000 commits and 256 KB of body JSON per build so the stored changelog stays under the payload limit; a bump past the commit bound stays in the per-build changelog. Changelogs stored before this keep their per-build sections until a `ForceChangelog` sync recomputes them.

**Commit not found:** When a version's commit is in none of the registered repositories, enrichment marks it `changelogStatus: "error_commit_not_found"`. The mark is not final. `FetchVersionsForEnrichment` returns the version again once the mark is at least one hour old, so a commit that is pushed later, or a repository that is registered later, is picked up by a later sync; the interval bounds the cost, since each attempt fetches every registered repository. While the mark is set, the version is skipped as a predecessor, so the next version is diffed against the nearest earlier version with a usable commit. When the version is enriched later, only its own changelog is computed; the next version keeps the changelog it has until a `ForceChangelog` run.

**Dependency resolution:** If version N-1's enrichment hasn't completed when N's changelog is due, the workflow polls every 30s for up to 10 minutes. On timeout, the version is marked `changelogStatus: "pending_predecessor"` and retried on the next sync.

## Activity Structs

Activities are grouped into structs by responsibility, each with explicit dependencies:

| Struct | Dependencies | Responsibility |
|--------|-------------|----------------|
| `VersionSyncActivities` | Sonatype client, Repository | Fetch versions from Nexus, store new versions |
| `VersionIndexActivities` | Sonatype client, Repository, HTTP client | Fetch/store assets, inspect jars, extract commits |
| `VersionOrderingActivities` | Repository, HTTP client | Schema loading, manifest fetching, ordering, tag storage |
| `ChangelogActivities` | Repository | Fetch versions for enrichment, store enriched commits, store changelogs |
| `GitHubAuthorResolutionActivities` | Repository, GitHub client | Discover unresolved versions, cache author lookups, and merge usernames |
| `IssueReferenceActivities` | Repository, GitHub client, repository allowlist | Discover unresolved versions, cache issue lookups, and merge issue references |
| `GitActivities` | GitCacheManager | Local activities: clone/fetch repos, git show, resolve submodules, git log |

All activity structs are registered on the worker via `w.RegisterActivity(struct)`, which auto-registers all exported methods.

## Retry and Timeout Configuration

| Workflow/Activity | Timeout | Max Attempts | Notes |
|---|---|---|---|
| Sync/Index activities | 30s | 3 | Standard DB + Sonatype API calls |
| Ordering activities | 60s | 3 | ComputeVersionOrdering may process thousands of versions |
| Commit extraction activities | 5m | 2 | Jar downloads can be slow |
| Git clone/fetch (local) | 2m | 3 | Large repos may take time to clone |
| Git read operations (local) | 30s | 3 | git show, git log, git ls-tree |
| Changelog DB activities | 30s | 3 | Standard DB reads/writes |
| GitHub author page fetch | 30s | 3 | Keyset query for versions whose marker is missing or stale |
| GitHub author batch | 10m per attempt, no schedule-to-close | 5 | Heartbeats provide liveness; the persistent cache carries GitHub progress across attempts; rate limits (`Retry-After` or `X-RateLimit-Reset`) override the next retry delay; after the last attempt a rate limit ends the chain and any other failure skips the page |

All use exponential backoff (initial 1-2s, coefficient 2.0, max 30s-1m).

## Batching Strategy

Two batching patterns are used:

**Sliding window** (VersionBatchIndex, ExtractCommitBatch): Bounded concurrency via child workflows with signal-based completion tracking and `ContinueAsNew` pagination. Best for I/O-heavy work (API calls, downloads).

**Sequential chunking** (VersionOrdering): `slices.Chunk(500)` splits data into batches, each dispatched as a separate activity call. Best for batch DB writes where the total dataset is computed in a single pass.

## Index Migrations

`artifact_versions` is read by every downloads page and API request, so no migration may hold a lock on it while an index builds. The `soad-migrate` job runs `migrate up` with golang-migrate, whose Postgres driver sends each file as one query: a file with several statements is one implicit transaction, and a file with one statement runs outside a transaction (`x-multi-statement` is not set on `DATABASE_URL`). So:

- Build an index with `CREATE INDEX CONCURRENTLY` in a file that holds exactly that one statement, and drop one with `DROP INDEX CONCURRENTLY` the same way. Comments are fine; a second statement makes Postgres reject the file.
- Replace an index in three files, as `000007`–`000009` do for `idx_versions_github_authors_unresolved`: build the new predicate under a temporary name, swap the names in one short transaction (renames lock only the indexes), then drop the old index. The old index survives until the last step, so the down migrations mirror the up ones and never rebuild under a lock either.

A concurrent build that fails (a bad row, a deadlock, a cancelled job) leaves an `INVALID` index behind and the database dirty at that version. The job's retries then stop at `Dirty database version N` and the sync aborts with the old pods still running. The create files are deliberately not `IF NOT EXISTS`, which would accept the invalid index. To recover, fix the cause, then let the down file drop the leftover and run the build again:

```bash
migrate -path db/migrations -database "$DATABASE_URL" force N   # the version that failed
migrate -path db/migrations -database "$DATABASE_URL" down 1    # DROP INDEX CONCURRENTLY IF EXISTS
migrate -path db/migrations -database "$DATABASE_URL" up
```

For a failed concurrent drop (`000009`), `force` the version before it and run `up`; the drop is `IF EXISTS`. Forcing past a failed build instead is caught for the author index: the swap in `000008` refuses an invalid index. Nothing follows `000011` to catch it, so check `pg_index.indisvalid` for `idx_versions_issue_refs_unresolved` if that one was forced.

## Running Locally

Prerequisites: Docker (for PostgreSQL), Temporal server (`temporal server start-dev`). Bring up a local Postgres with the migrations in `db/migrations/` applied, point `DATABASE_URL` at it, then run `go run ./cmd/worker` against `temporal server start-dev`. Register an artifact via the HTTP API to create schedules and kick off the pipeline; inspect workflow history at `http://localhost:8233`.
