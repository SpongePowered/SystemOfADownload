-- Step 3 of 3: drop the IS DISTINCT FROM index. One statement only: see step 1.
-- A plain DROP INDEX would take ACCESS EXCLUSIVE on artifact_versions and, while
-- it waited behind a long read, queue every other read behind itself.
DROP INDEX CONCURRENTLY IF EXISTS idx_versions_github_authors_unresolved_distinct;
