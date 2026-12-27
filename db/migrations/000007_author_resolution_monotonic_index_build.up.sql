-- Step 1 of 3 replacing idx_versions_github_authors_unresolved: build the
-- monotonic predicate beside the old one. It agrees with the Go check
-- (schema >= domain.AuthorResolutionSchema is current). Under IS DISTINCT FROM,
-- rows stamped by a newer build matched the index but were skipped by an older
-- build after a rollback, so every tick rescanned all of them.
--
-- CONCURRENTLY cannot run inside a transaction, and golang-migrate sends a
-- file as one query, so this file must hold exactly one statement. A failed
-- build leaves an INVALID index and a dirty version; recover as described in
-- "Index migrations" in docs/WORKFLOWS.md.
CREATE INDEX CONCURRENTLY idx_versions_github_authors_unresolved_monotonic
    ON artifact_versions (id DESC)
    WHERE commit_body->>'enrichedAt' IS NOT NULL
      AND COALESCE((commit_body->'authorResolution'->>'schema')::int, 0) < 1;
