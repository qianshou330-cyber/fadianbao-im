-- Round 19 (v4.6.10): User uniqueness constraints, hot-query indexes, and MiniApp SSL pin / bot_id columns.

CREATE UNIQUE INDEX IF NOT EXISTS idx_users_lower_username_uniq ON users (LOWER(username));
CREATE UNIQUE INDEX IF NOT EXISTS idx_users_phone_uniq ON users (phone) WHERE phone <> '';

CREATE INDEX IF NOT EXISTS idx_story_views_viewer ON story_views (viewer_uid);

CREATE INDEX IF NOT EXISTS idx_media_files_transcoded_key ON media_files (transcoded_key) WHERE transcoded_key <> '';
CREATE INDEX IF NOT EXISTS idx_media_files_thumb_key ON media_files (thumb_key) WHERE thumb_key <> '';
CREATE INDEX IF NOT EXISTS idx_media_files_preview_key ON media_files (preview_key) WHERE preview_key <> '';
CREATE INDEX IF NOT EXISTS idx_media_files_poster_key ON media_files (poster_key) WHERE poster_key <> '';

DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS pg_trgm;
    CREATE INDEX IF NOT EXISTS idx_msg_audit_payload_trgm
        ON message_audit_logs USING gin (payload_json gin_trgm_ops);
EXCEPTION WHEN OTHERS THEN
    NULL;
END $$;

ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS pinned_ssl_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS bot_id BIGINT NOT NULL DEFAULT 0;
