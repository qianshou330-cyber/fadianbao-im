-- v4.6.3 (Round 12): Media OSS object sync tracking, immutable transcoded_key for >100MB async video,
-- persistent MTProto poll_id mappings, and performance indexes.

ALTER TABLE media_files ADD COLUMN IF NOT EXISTS oss_synced BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS transcoded_key TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_media_files_oss_synced ON media_files(oss_synced, created_at);
CREATE INDEX IF NOT EXISTS idx_media_files_storage_key ON media_files(storage_key);

CREATE TABLE IF NOT EXISTS mtproto_poll_ids (
    tg_poll_id BIGINT PRIMARY KEY,
    poll_id TEXT UNIQUE NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_scheduled_messages_pending_send_at
    ON scheduled_messages(status, send_at)
    WHERE status = 'pending';
