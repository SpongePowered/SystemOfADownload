-- Issue and pull request references found in commit messages are resolved by
-- GitHubIssueReferenceWorkflow and cached here, one row per issue.
--
--   kind IS NULL        the lookup was a miss (no such issue, or a permanent
--                       error); expires_at says when to ask again.
--   expires_at IS NULL  never expires. Hits are a snapshot: a later edit of
--                       the title on GitHub does not propagate.
--   suppressed          takedown switch. A suppressed key merges as a miss.
--                       Rows are never deleted for a takedown, and the upsert
--                       leaves this column alone, so it survives re-lookups.
CREATE TABLE github_issue_cache (
    ref_key          TEXT PRIMARY KEY, -- lower('owner/repo#number'), canonical
    kind             TEXT,             -- 'issue' | 'pull'
    title            TEXT,
    issue_created_at TIMESTAMPTZ,
    suppressed       BOOLEAN NOT NULL DEFAULT false,
    expires_at       TIMESTAMPTZ,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
