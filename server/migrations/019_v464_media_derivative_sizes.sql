-- Round 13 (v4.6.4): Persist media derivative sizes for 7-day local SSD eviction resilience
-- and add partial index for fast 5-minute OSS retry sweeper queries.

ALTER TABLE media_files ADD COLUMN IF NOT EXISTS thumb_size_bytes BIGINT NOT NULL DEFAULT 0;
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS preview_size_bytes BIGINT NOT NULL DEFAULT 0;
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS poster_size_bytes BIGINT NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_media_files_oss_unsynced
    ON media_files (created_at ASC)
    WHERE COALESCE(oss_synced, FALSE) = FALSE;
