-- Round 27 (v4.6.18): Official parity persistence for group calls, independent session TTL,
-- pinned-to-top stories, Mini App CloudStorage, Saved Dialog pins, and burned view-once ttl_read media.

ALTER TABLE group_calls
    ADD COLUMN IF NOT EXISTS int_id BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS join_muted BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS version INT NOT NULL DEFAULT 1;

CREATE INDEX IF NOT EXISTS idx_group_calls_int_id
    ON group_calls(int_id)
    WHERE int_id <> 0;

ALTER TABLE group_call_participants
    ADD COLUMN IF NOT EXISTS source INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS video_ssrcs_json TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS presentation_source INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS video_paused BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS presentation_paused BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS can_self_unmute BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS raise_hand_rating BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS volume INT NOT NULL DEFAULT 10000;

ALTER TABLE users
    ADD COLUMN IF NOT EXISTS session_ttl_days INT NOT NULL DEFAULT 365;

ALTER TABLE user_stories
    ADD COLUMN IF NOT EXISTS is_pinned_to_top BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS mini_app_cloud_storage (
    user_uid VARCHAR(64) NOT NULL,
    app_id BIGINT NOT NULL,
    storage_key VARCHAR(128) NOT NULL,
    storage_value TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, app_id, storage_key)
);

CREATE INDEX IF NOT EXISTS idx_mini_app_cloud_storage_user_app
    ON mini_app_cloud_storage(user_uid, app_id);

CREATE TABLE IF NOT EXISTS saved_dialog_pins (
    user_uid VARCHAR(64) NOT NULL,
    peer_key VARCHAR(128) NOT NULL,
    pinned_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, peer_key)
);

CREATE TABLE IF NOT EXISTS burned_ttl_media (
    file_id VARCHAR(128) PRIMARY KEY,
    message_id VARCHAR(128) NOT NULL,
    burned_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
