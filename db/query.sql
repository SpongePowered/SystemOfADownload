-- name: GetGroup :one
SELECT * FROM groups
WHERE maven_id = $1;

-- name: GroupExistsByMavenID :one
SELECT EXISTS(SELECT 1 FROM groups WHERE LOWER(maven_id) = LOWER($1)) AS exists;

-- name: ListGroups :many
SELECT * FROM groups;

-- name: ListArtifactsByGroup :many
SELECT * FROM artifacts
WHERE group_id = $1;

-- name: GetArtifactByGroupAndId :one
SELECT * FROM artifacts
WHERE group_id = $1 AND artifact_id = $2;

-- name: GetArtifactVersionSchema :one
SELECT version_schema FROM artifacts
WHERE group_id = $1 AND artifact_id = $2;

-- name: ListArtifactVersions :many
SELECT av.*
FROM artifact_versions av
JOIN artifacts a ON av.artifact_id = a.id
WHERE a.group_id = $1 AND a.artifact_id = $2
ORDER BY av.sort_order DESC;

-- name: UpdateArtifactVersionOrder :exec
UPDATE artifact_versions
SET sort_order = $2, recommended = $3
WHERE id = $1;

-- name: GetArtifactVersion :one
SELECT av.*
FROM artifact_versions av
JOIN artifacts a ON av.artifact_id = a.id
WHERE a.group_id = $1 AND a.artifact_id = $2 AND av.version = $3;

-- name: ListArtifactVersionAssets :many
SELECT * FROM artifact_versioned_assets
WHERE artifact_version_id = $1;

-- name: ListArtifactVersionTags :many
SELECT * FROM artifact_versioned_tags
WHERE artifact_version_id = $1;

-- name: GetVersionDetailRaw :one
-- Returns the artifact_version row plus its assets and tags pre-aggregated
-- as JSON, in a single round-trip. The aggregates live in a CTE aliased
-- `agg` so sqlc has a real `agg.assets_json` / `agg.tags_json` target for
-- the column overrides in sqlc.yaml (which map them to
-- dbtypes.VersionAssets / VersionTagMap). pgx's JSONB codec then scans
-- the jsonb directly into those typed values.
WITH agg AS (
    SELECT
        av.id, av.version, av.recommended, av.commit_body,
        COALESCE((
            SELECT jsonb_agg(jsonb_build_object(
                'classifier', ava.classifier,
                'download_url', ava.download_url,
                'md5', ava.md5,
                'sha1', ava.sha1,
                'sha256', ava.sha256,
                'sha512', ava.sha512,
                'extension', ava.extension
            ))
            FROM artifact_versioned_assets ava
            WHERE ava.artifact_version_id = av.id
        ), '[]'::jsonb) AS assets_json,
        COALESCE((
            SELECT jsonb_object_agg(t.tag_key, t.tag_value)
            FROM artifact_versioned_tags t
            WHERE t.artifact_version_id = av.id
        ), '{}'::jsonb) AS tags_json
    FROM artifact_versions av
    JOIN artifacts a ON av.artifact_id = a.id
    WHERE a.group_id = $1 AND a.artifact_id = $2 AND av.version = $3
)
SELECT id, version, recommended, commit_body, assets_json, tags_json
FROM agg;

-- name: CreateGroup :one
INSERT INTO groups (maven_id, name, website)
VALUES ($1, $2, $3)
ON CONFLICT (maven_id) DO UPDATE SET
    name = EXCLUDED.name,
    website = EXCLUDED.website
RETURNING *;

-- name: CreateArtifact :one
INSERT INTO artifacts (group_id, artifact_id, name, website, issues, git_repositories, version_schema)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (group_id, artifact_id) DO UPDATE SET
    name = EXCLUDED.name,
    website = EXCLUDED.website,
    issues = EXCLUDED.issues,
    git_repositories = EXCLUDED.git_repositories,
    version_schema = EXCLUDED.version_schema
RETURNING *;

-- name: CreateArtifactVersion :one
-- Upserts an artifact version. On conflict, sort_order is always refreshed
-- while commit_body is merged defensively so that concurrent writers from
-- different stages of the pipeline (initial indexing, enrichment, self-repair)
-- do not clobber each other. Rules, in order:
--   1. If the incoming payload is null, keep the existing row.
--   2. If the existing row is null, take the incoming payload wholesale.
--   3. If the incoming payload has no usable sha but the existing row does,
--      keep the existing row — a shallow re-index must not overwrite a good
--      sha with an empty one (prevents concurrent-sync-vs-repair races).
--   4. Otherwise, shallow-merge JSONB with the incoming payload winning on
--      overlapping keys. This preserves enrichment-only fields (body, author,
--      changelog, submodules, enrichedAt, ...) when a shallower write arrives.
INSERT INTO artifact_versions (artifact_id, version, sort_order, commit_body)
VALUES ($1, $2, $3, $4)
ON CONFLICT (artifact_id, version) DO UPDATE SET
    sort_order = EXCLUDED.sort_order,
    commit_body = CASE
        WHEN EXCLUDED.commit_body IS NULL THEN artifact_versions.commit_body
        WHEN artifact_versions.commit_body IS NULL THEN EXCLUDED.commit_body
        WHEN (EXCLUDED.commit_body->>'sha' IS NULL OR EXCLUDED.commit_body->>'sha' = '')
             AND (artifact_versions.commit_body->>'sha' IS NOT NULL
                  AND artifact_versions.commit_body->>'sha' <> '')
            THEN artifact_versions.commit_body
        ELSE artifact_versions.commit_body || EXCLUDED.commit_body
    END
RETURNING *;

-- name: InsertNewArtifactVersion :exec
-- Inserts a bare artifact_versions row (no sort_order, no commit_body) and
-- does nothing on conflict. Used by the version-sync path to announce "this
-- version exists" without touching enrichment columns — overlapping sync
-- runs must not clobber each other's sort_order or commit_body. The full
-- upsert (CreateArtifactVersion) is reserved for ordering + enrichment
-- writes that intentionally refresh sort_order / merge commit_body.
INSERT INTO artifact_versions (artifact_id, version)
VALUES ($1, $2)
ON CONFLICT (artifact_id, version) DO NOTHING;

-- name: DeleteArtifactVersionAssets :exec
DELETE FROM artifact_versioned_assets
WHERE artifact_version_id = $1;

-- name: CreateArtifactVersionAsset :one
INSERT INTO artifact_versioned_assets (artifact_version_id, classifier, sha256, download_url, md5, sha1, sha512, extension)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: ListArtifactVersionStringsByArtifactID :many
SELECT av.version
FROM artifact_versions av
WHERE av.artifact_id = $1
ORDER BY av.version
LIMIT $2 OFFSET $3;

-- name: UpdateArtifactVersionCommitBody :exec
UPDATE artifact_versions
SET commit_body = $2
WHERE id = $1;

-- name: GetCommitBodyByAssetURL :one
-- shortcut: no index on download_url, one scan of the assets table per
-- indexed version; add one if the scan shows up in reindex timings.
SELECT av.commit_body
FROM artifact_versions av
JOIN artifact_versioned_assets a ON a.artifact_version_id = av.id
WHERE a.download_url = $1
LIMIT 1;

-- name: GetArtifactVersionForUpdate :one
SELECT * FROM artifact_versions
WHERE id = $1
FOR UPDATE;

-- The predicate must stay identical to idx_versions_github_authors_unresolved,
-- including the literal schema version, or the partial index is not used.
-- Guarded by TestAuthorResolutionSchemaMatchesSQL.
-- name: ListVersionsNeedingGitHubAuthorResolution :many
SELECT id
FROM artifact_versions
WHERE commit_body->>'enrichedAt' IS NOT NULL
  AND COALESCE((commit_body->'authorResolution'->>'schema')::int, 0) < 1
  AND (sqlc.narg('before_id')::bigint IS NULL OR id < sqlc.narg('before_id'))
ORDER BY id DESC
LIMIT sqlc.arg('page_size');

-- name: GetGitHubUserCacheBatch :many
SELECT * FROM github_user_cache
WHERE author_email = ANY(sqlc.arg('author_emails')::text[])
  AND expires_at > NOW();

-- name: UpsertGitHubUserCache :one
INSERT INTO github_user_cache (author_email, github_username, expires_at)
VALUES (
    LOWER(BTRIM(sqlc.arg('author_email'))),
    sqlc.narg('github_username'),
    sqlc.arg('expires_at')
)
ON CONFLICT (author_email) DO UPDATE SET
    github_username = EXCLUDED.github_username,
    expires_at = EXCLUDED.expires_at,
    updated_at = NOW()
RETURNING *;

-- The predicate must stay identical to idx_versions_issue_refs_unresolved,
-- including the literal schema version, or the partial index is not used.
-- Guarded by TestIssueResolutionSchemaMatchesSQL.
-- name: ListVersionsNeedingIssueResolution :many
SELECT id
FROM artifact_versions
WHERE commit_body->>'enrichedAt' IS NOT NULL
  AND COALESCE((commit_body->'issueResolution'->>'schema')::int, 0) < 1
  AND (sqlc.narg('before_id')::bigint IS NULL OR id < sqlc.narg('before_id'))
ORDER BY id DESC
LIMIT sqlc.arg('page_size');

-- Expired misses are left out so they are looked up again. Suppressed rows
-- are always returned: a takedown must win even after its row expired.
-- name: GetGitHubIssueCacheBatch :many
SELECT * FROM github_issue_cache
WHERE ref_key = ANY(sqlc.arg('ref_keys')::text[])
  AND (suppressed OR expires_at IS NULL OR expires_at > NOW());

-- suppressed is deliberately absent from the update list: a takedown must
-- survive the next lookup of the same issue. It is returned so a lookup that
-- raced a takedown still treats the key as a miss.
-- name: UpsertGitHubIssueCache :one
INSERT INTO github_issue_cache (ref_key, kind, title, issue_created_at, expires_at)
VALUES (
    LOWER(sqlc.arg('ref_key')),
    sqlc.narg('kind'),
    sqlc.narg('title'),
    sqlc.narg('issue_created_at'),
    sqlc.narg('expires_at')
)
ON CONFLICT (ref_key) DO UPDATE SET
    kind = EXCLUDED.kind,
    title = EXCLUDED.title,
    issue_created_at = EXCLUDED.issue_created_at,
    expires_at = EXCLUDED.expires_at,
    updated_at = NOW()
RETURNING suppressed;

-- name: CreateArtifactVersionTag :one
INSERT INTO artifact_versioned_tags (artifact_version_id, tag_key, tag_value)
VALUES ($1, $2, $3)
ON CONFLICT (artifact_version_id, tag_key) DO UPDATE SET
    tag_value = EXCLUDED.tag_value
RETURNING *;

-- name: DeleteArtifactVersionTags :exec
DELETE FROM artifact_versioned_tags
WHERE artifact_version_id = $1;

-- name: ListDistinctTagsByArtifact :many
SELECT t.tag_key, t.tag_value
FROM artifact_versioned_tags t
JOIN artifact_versions av ON t.artifact_version_id = av.id
JOIN artifacts a ON av.artifact_id = a.id
WHERE a.group_id = $1 AND a.artifact_id = $2
GROUP BY t.tag_key, t.tag_value
ORDER BY t.tag_key, MAX(av.sort_order) DESC;

-- name: ListArtifactVersionsPaginated :many
SELECT av.*
FROM artifact_versions av
JOIN artifacts a ON av.artifact_id = a.id
WHERE a.group_id = $1 AND a.artifact_id = $2
  AND (sqlc.narg('recommended')::boolean IS NULL OR av.recommended = sqlc.narg('recommended'))
ORDER BY av.sort_order DESC
LIMIT $3 OFFSET $4;

-- name: ListTagsForVersions :many
SELECT t.artifact_version_id, t.tag_key, t.tag_value
FROM artifact_versioned_tags t
WHERE t.artifact_version_id = ANY($1::bigint[])
ORDER BY t.artifact_version_id, t.tag_key;

-- name: GetArtifactVersionByID :one
SELECT * FROM artifact_versions WHERE id = $1;

-- name: ListVersionsNeedingEnrichment :many
-- A commit that was not found is looked for again once its mark is an hour
-- old; the interval bounds the cost, since every attempt fetches each
-- registered repository. enrichedAt is always written as UTC
-- "YYYY-MM-DDTHH:MI:SSZ", so it compares as text.
SELECT av.*
FROM artifact_versions av
JOIN artifacts a ON av.artifact_id = a.id
WHERE a.group_id = $1 AND a.artifact_id = $2
  AND av.commit_body IS NOT NULL
  AND av.commit_body->>'sha' IS NOT NULL
  AND ((av.commit_body->>'enrichedAt') IS NULL
       OR (av.commit_body->>'changelogStatus' = 'error_commit_not_found'
           AND av.commit_body->>'enrichedAt'
               < to_char((NOW() AT TIME ZONE 'UTC') - INTERVAL '1 hour', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')))
  AND av.sort_order > 0
ORDER BY av.sort_order ASC;

-- name: ListEnrichedVersions :many
SELECT av.*
FROM artifact_versions av
JOIN artifacts a ON av.artifact_id = a.id
WHERE a.group_id = $1 AND a.artifact_id = $2
  AND av.commit_body IS NOT NULL
  AND av.commit_body->>'sha' IS NOT NULL
  AND av.commit_body->>'enrichedAt' IS NOT NULL
  AND av.sort_order > 0
ORDER BY av.sort_order ASC;

-- name: GetPreviousVersion :one
-- Resolved from the version's current sort_order in one statement: ordering
-- renumbers sort_order whenever a build is indexed, so a value read earlier
-- may already belong to another build. A build whose commit was not found
-- cannot be diffed against and is passed over.
--
-- Scalar subqueries rather than a self-join: they are evaluated once, so the
-- outer scan is an ordered walk of idx_versions_artifact_sort that stops at
-- the first usable row. The join read every earlier build and sorted them.
SELECT prev.*
FROM artifact_versions prev
WHERE prev.artifact_id = (SELECT cur.artifact_id FROM artifact_versions cur WHERE cur.id = $1)
  AND prev.sort_order < (SELECT cur.sort_order FROM artifact_versions cur WHERE cur.id = $1)
  AND prev.sort_order > 0
  AND prev.commit_body IS NOT NULL
  AND prev.commit_body->>'sha' IS NOT NULL
  AND prev.commit_body->>'changelogStatus' IS DISTINCT FROM 'error_commit_not_found'
ORDER BY prev.sort_order DESC
LIMIT 1;

-- name: IsVersionEnriched :one
SELECT COALESCE((av.commit_body->>'enrichedAt') IS NOT NULL, false)::boolean AS enriched
FROM artifact_versions av
WHERE av.id = $1;

-- name: ListVersionsNeedingChangelog :many
SELECT av.*
FROM artifact_versions av
JOIN artifacts a ON av.artifact_id = a.id
WHERE a.group_id = $1 AND a.artifact_id = $2
  AND av.commit_body IS NOT NULL
  AND av.commit_body->>'enrichedAt' IS NOT NULL
  AND av.commit_body->>'changelogStatus' = 'pending_predecessor'
ORDER BY av.sort_order ASC;

-- name: CountArtifactVersions :one
SELECT COUNT(*)::int FROM artifact_versions av
JOIN artifacts a ON av.artifact_id = a.id
WHERE a.group_id = $1 AND a.artifact_id = $2
  AND (sqlc.narg('recommended')::boolean IS NULL OR av.recommended = sqlc.narg('recommended'));

-- name: UpdateArtifactVersionSchema :exec
UPDATE artifacts SET version_schema = $3
WHERE group_id = $1 AND artifact_id = $2;

-- name: UpdateArtifactFields :one
UPDATE artifacts SET
  name = COALESCE(sqlc.narg('name'), name),
  website = COALESCE(sqlc.narg('website'), website),
  issues = COALESCE(sqlc.narg('issues'), issues),
  git_repositories = COALESCE(sqlc.narg('git_repositories')::jsonb, git_repositories)
WHERE group_id = $1 AND artifact_id = $2
RETURNING *;
