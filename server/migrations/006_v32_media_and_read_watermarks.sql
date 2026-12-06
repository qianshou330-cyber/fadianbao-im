-- FaDianBao v3.2.0: 10K-Concurrent Media Pyramid + MP4 FastStart + Channel Read Watermarks (Double Check ✓✓)

ALTER TABLE media_files ADD COLUMN IF NOT EXISTS thumb_key TEXT NOT NULL DEFAULT '';
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS preview_key TEXT NOT NULL DEFAULT '';
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS poster_key TEXT NOT NULL DEFAULT '';
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS thumb_data_uri TEXT NOT NULL DEFAULT '';
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS width INT NOT NULL DEFAULT 0;
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS height INT NOT NULL DEFAULT 0;
ALTER TABLE media_files ADD COLUMN IF NOT EXISTS faststart_ready BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_media_files_sha256 ON media_files(sha256);

-- Per-channel per-user read watermark for O(1) ✓✓ double-check & unread badge calculation
CREATE TABLE IF NOT EXISTS channel_read_states (
    channel_key      TEXT NOT NULL,
    channel_type     SMALLINT NOT NULL DEFAULT 1,
    user_uid         TEXT NOT NULL,
    last_read_msg_id TEXT NOT NULL,
    last_read_msg_ts TIMESTAMPTZ NOT NULL,
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (channel_key, user_uid)
);

CREATE INDEX IF NOT EXISTS idx_channel_read_states_ch_ts
    ON channel_read_states(channel_key, last_read_msg_ts DESC);
