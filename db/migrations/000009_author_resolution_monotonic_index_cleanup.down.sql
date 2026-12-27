-- One statement only: see the step 1 up file. The predicate is the one
-- 000006_github_author_resolution created.
CREATE INDEX CONCURRENTLY idx_versions_github_authors_unresolved_distinct
    ON artifact_versions (id DESC)
    WHERE commit_body->>'enrichedAt' IS NOT NULL
      AND (commit_body->'authorResolution'->>'schema') IS DISTINCT FROM '1';
