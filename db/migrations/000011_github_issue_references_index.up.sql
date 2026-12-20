-- The predicate is duplicated verbatim by ListVersionsNeedingIssueResolution.
-- The schema version is a literal because a partial index predicate cannot be
-- parameterised; bumping domain.IssueResolutionSchema needs a new migration
-- that replaces this index. Guarded by TestIssueResolutionSchemaMatchesSQL.
--
-- CONCURRENTLY cannot run inside a transaction, and golang-migrate sends a
-- file as one query, so this file must hold exactly one statement. A failed
-- build leaves an INVALID index and a dirty version; recover as described in
-- "Index migrations" in docs/WORKFLOWS.md.
CREATE INDEX CONCURRENTLY idx_versions_issue_refs_unresolved
    ON artifact_versions (id DESC)
    WHERE commit_body->>'enrichedAt' IS NOT NULL
      AND COALESCE((commit_body->'issueResolution'->>'schema')::int, 0) < 1;
