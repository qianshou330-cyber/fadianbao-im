-- FaDianBao v3.1.0 Migration: 50K+ Scale Indexes, Cloud Drafts, User Blocks,
-- Group Member Counts, Read Receipts, and Feature Flags Support.

ALTER TABLE groups ADD COLUMN IF NOT EXISTS member_count INT NOT NULL DEFAULT 0;
ALTER TABLE groups ADD COLUMN IF NOT EXISTS protect_content BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE group_members ADD COLUMN IF NOT EXISTS is_muted BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE user_channel_prefs ADD COLUMN IF NOT EXISTS marked_unread BOOLEAN NOT NULL DEFAULT FALSE;

-- Backfill member_count accurately for any existing groups
UPDATE groups g
SET member_count = (SELECT COUNT(*) FROM group_members gm WHERE gm.group_id = g.group_id)
WHERE member_count = 0;

CREATE TABLE IF NOT EXISTS user_drafts (
    user_uid        TEXT NOT NULL,
    channel_id      TEXT NOT NULL,
    channel_type    SMALLINT NOT NULL,
    text            TEXT NOT NULL DEFAULT '',
    reply_to_msg_id TEXT NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, channel_id, channel_type)
);
CREATE INDEX IF NOT EXISTS idx_user_drafts_user ON user_drafts(user_uid, updated_at DESC);

CREATE TABLE IF NOT EXISTS user_blocks (
    user_uid   TEXT NOT NULL,
    target_uid TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, target_uid)
);
CREATE INDEX IF NOT EXISTS idx_user_blocks_user ON user_blocks(user_uid, created_at DESC);

CREATE TABLE IF NOT EXISTS message_read_receipts (
    message_id   TEXT NOT NULL,
    channel_id   TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    reader_uid   TEXT NOT NULL,
    read_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (message_id, reader_uid)
);
CREATE INDEX IF NOT EXISTS idx_msg_reads_msg ON message_read_receipts(message_id, read_at DESC);

-- 50K+ Friends, 50K+ Mega-Group & 1M+ Messages Composite Indexes
CREATE INDEX IF NOT EXISTS idx_msg_channel_ts ON message_audit_logs (channel_id, channel_type, created_at DESC, message_id DESC);
CREATE INDEX IF NOT EXISTS idx_gm_user ON group_members (user_uid, group_id);
CREATE INDEX IF NOT EXISTS idx_gm_group_joined ON group_members (group_id, joined_at DESC, user_uid);
CREATE INDEX IF NOT EXISTS idx_friends_user_created ON friendships (user_uid, created_at DESC, peer_uid);
CREATE INDEX IF NOT EXISTS idx_prefs_user_archived ON user_channel_prefs (user_uid, is_archived, is_pinned);
CREATE INDEX IF NOT EXISTS idx_users_lower_username ON users (LOWER(username));
