-- Step 2 of 3: the new index takes the name the query comment, db/schema.sql
-- and TestAuthorResolutionSchemaMatchesSQL use. Renames only, in one
-- transaction: nothing here waits on or blocks readers and writers of
-- artifact_versions, and the old index stays until step 3 so the down
-- migration never has to rebuild it under a lock.
--
-- The check stops a half-built index, left by a failed step 1 that was forced
-- past, from taking the name.
DO $$
BEGIN
    IF NOT (SELECT indisvalid FROM pg_index
            WHERE indexrelid = 'idx_versions_github_authors_unresolved_monotonic'::regclass) THEN
        RAISE EXCEPTION 'idx_versions_github_authors_unresolved_monotonic is INVALID: rebuild it first';
    END IF;
END $$;
ALTER INDEX idx_versions_github_authors_unresolved
    RENAME TO idx_versions_github_authors_unresolved_distinct;
ALTER INDEX idx_versions_github_authors_unresolved_monotonic
    RENAME TO idx_versions_github_authors_unresolved;
