CREATE TABLE groups (
    maven_id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    website TEXT
);

CREATE TABLE artifacts (
    id BIGSERIAL PRIMARY KEY,
    group_id TEXT NOT NULL REFERENCES groups(maven_id),
    artifact_id TEXT NOT NULL,
    name TEXT NOT NULL,
    website TEXT,
    issues TEXT,
    git_repositories JSONB NOT NULL DEFAULT '[]',
    version_schema JSONB,
    UNIQUE(group_id, artifact_id)
);

CREATE TABLE artifact_versions (
    id BIGSERIAL PRIMARY KEY,
    artifact_id BIGINT NOT NULL REFERENCES artifacts(id),
    version TEXT NOT NULL,
    sort_order INTEGER NOT NULL DEFAULT 0,
    recommended BOOLEAN NOT NULL DEFAULT false,
    commit_body JSONB,
    UNIQUE(artifact_id, version)
);

CREATE TABLE artifact_versioned_assets (
    id BIGSERIAL PRIMARY KEY,
    artifact_version_id BIGINT NOT NULL REFERENCES artifact_versions(id),
    classifier TEXT,
    sha256 TEXT,
    download_url TEXT NOT NULL,
    md5 TEXT,
    sha1 TEXT,
    sha512 TEXT,
    extension TEXT
);

CREATE TABLE artifact_versioned_tags (
    artifact_version_id BIGINT NOT NULL REFERENCES artifact_versions(id),
    tag_key TEXT NOT NULL,
    tag_value TEXT NOT NULL,
    PRIMARY KEY (artifact_version_id, tag_key)
);

CREATE TABLE github_user_cache (
    author_email TEXT PRIMARY KEY,
    github_username TEXT,
    expires_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_versioned_tags_key_value ON artifact_versioned_tags(tag_key, tag_value, artifact_version_id);
CREATE INDEX idx_versioned_tags_av_key_value ON artifact_versioned_tags(artifact_version_id, tag_key, tag_value);
CREATE INDEX idx_versioned_assets_version_id ON artifact_versioned_assets(artifact_version_id);
CREATE INDEX idx_versions_artifact_sort ON artifact_versions(artifact_id, sort_order DESC);
CREATE INDEX idx_versions_artifact_recommended_sort ON artifact_versions(artifact_id, recommended, sort_order DESC);
-- The literal schema version is duplicated by
-- ListVersionsNeedingGitHubAuthorResolution and guarded by
-- TestAuthorResolutionSchemaMatchesSQL.
CREATE INDEX idx_versions_github_authors_unresolved ON artifact_versions(id DESC)
WHERE commit_body->>'enrichedAt' IS NOT NULL
  AND COALESCE((commit_body->'authorResolution'->>'schema')::int, 0) < 1;
