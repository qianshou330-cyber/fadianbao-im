-- v4.6.2 (Round 11): Per-User DM Local Deletes & Clear Watermarks,
-- Confirmed Session Backfill Protection, and Idempotent Group Video Avatar Column.
-- Fully idempotent: safe to run on every boot.

-- 1. Per-user hidden messages (DM revoke=false local delete persistence)
CREATE TABLE IF NOT EXISTS user_hidden_messages (
    user_uid TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    message_id TEXT NOT NULL,
    hidden_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, channel_id, message_id)
);
CREATE INDEX IF NOT EXISTS idx_user_hidden_messages_user_channel
    ON user_hidden_messages (user_uid, channel_id);

-- 2. Per-user channel clear watermarks (DM clear_history never wipes peer's history)
CREATE TABLE IF NOT EXISTS user_channel_clear_watermarks (
    user_uid TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    cleared_before TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, channel_id)
);

-- 3. Backfill confirmed_at for all existing primary/confirmed devices so they are permanently protected from eviction
UPDATE user_sessions
SET confirmed_at = COALESCE(confirmed_at, created_at)
WHERE unconfirmed = FALSE
  AND confirmed_at IS NULL;

-- 4. Ensure groups.video_file_id exists
ALTER TABLE groups ADD COLUMN IF NOT EXISTS video_file_id TEXT NOT NULL DEFAULT '';
