-- The mirror of the up file: the IS DISTINCT FROM index rebuilt by the step 3
-- down migration takes the name back.
DO $$
BEGIN
    IF NOT (SELECT indisvalid FROM pg_index
            WHERE indexrelid = 'idx_versions_github_authors_unresolved_distinct'::regclass) THEN
        RAISE EXCEPTION 'idx_versions_github_authors_unresolved_distinct is INVALID: rebuild it first';
    END IF;
END $$;
ALTER INDEX idx_versions_github_authors_unresolved
    RENAME TO idx_versions_github_authors_unresolved_monotonic;
ALTER INDEX idx_versions_github_authors_unresolved_distinct
    RENAME TO idx_versions_github_authors_unresolved;
