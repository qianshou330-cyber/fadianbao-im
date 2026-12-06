-- 发电报 (FaDianBao) v3.0.0 Schema Migration
-- Adds User Bio/Presence/Multi-Device Sessions, Channels & Forum Topics,
-- Multi-Pinned Messages, Auto-Delete TTL, Channel Comments, and Admin Audit Logs.

ALTER TABLE users ADD COLUMN IF NOT EXISTS bio TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS online_privacy TEXT NOT NULL DEFAULT 'everyone';
ALTER TABLE users ADD COLUMN IF NOT EXISTS disabled_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS user_sessions (
    session_id     TEXT PRIMARY KEY,
    uid            TEXT NOT NULL REFERENCES users(uid) ON DELETE CASCADE,
    device_name    TEXT NOT NULL DEFAULT '',
    platform       TEXT NOT NULL DEFAULT 'web',
    ip_addr        TEXT NOT NULL DEFAULT '',
    user_agent     TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_active_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at     TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_user_sessions_uid ON user_sessions(uid);

ALTER TABLE groups ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'group';
ALTER TABLE groups ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT '';
ALTER TABLE groups ADD COLUMN IF NOT EXISTS invite_slug TEXT NOT NULL DEFAULT '';
ALTER TABLE groups ADD COLUMN IF NOT EXISTS slow_mode_sec INT NOT NULL DEFAULT 0;
ALTER TABLE groups ADD COLUMN IF NOT EXISTS is_muted_all BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE group_members ADD COLUMN IF NOT EXISTS custom_title TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS forum_topics (
    topic_id        TEXT PRIMARY KEY,
    group_id        TEXT NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    title           TEXT NOT NULL,
    icon_emoji      TEXT NOT NULL DEFAULT '💬',
    icon_color      TEXT NOT NULL DEFAULT '#40A7E3',
    creator_uid     TEXT NOT NULL,
    is_pinned       BOOLEAN NOT NULL DEFAULT FALSE,
    is_closed       BOOLEAN NOT NULL DEFAULT FALSE,
    message_count   INT NOT NULL DEFAULT 0,
    last_message_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_forum_topics_group ON forum_topics(group_id);

CREATE TABLE IF NOT EXISTS channel_pins (
    channel_id   TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    message_id   TEXT NOT NULL,
    preview_text TEXT NOT NULL DEFAULT '',
    pinned_by    TEXT NOT NULL DEFAULT '',
    pinned_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (channel_id, channel_type, message_id)
);

ALTER TABLE message_audit_logs ADD COLUMN IF NOT EXISTS topic_id TEXT NOT NULL DEFAULT '';
ALTER TABLE message_audit_logs ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
ALTER TABLE message_audit_logs ADD COLUMN IF NOT EXISTS views_count INT NOT NULL DEFAULT 0;
ALTER TABLE message_audit_logs ADD COLUMN IF NOT EXISTS comment_count INT NOT NULL DEFAULT 0;
ALTER TABLE message_audit_logs ADD COLUMN IF NOT EXISTS link_preview_json TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_audit_messages_expires ON message_audit_logs(expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS channel_comments (
    comment_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL,
    post_msg_id TEXT NOT NULL,
    from_uid   TEXT NOT NULL,
    from_name  TEXT NOT NULL DEFAULT '',
    text       TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_channel_comments_post ON channel_comments(post_msg_id);

ALTER TABLE user_channel_prefs ADD COLUMN IF NOT EXISTS mute_until TIMESTAMPTZ;
ALTER TABLE user_channel_prefs ADD COLUMN IF NOT EXISTS auto_delete_ttl_sec INT NOT NULL DEFAULT 0;
ALTER TABLE user_channel_prefs ADD COLUMN IF NOT EXISTS protect_content BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS admin_audit_logs (
    id             BIGSERIAL PRIMARY KEY,
    admin_uid      TEXT NOT NULL,
    admin_username TEXT NOT NULL,
    action         TEXT NOT NULL,
    target_type    TEXT NOT NULL DEFAULT '',
    target_id      TEXT NOT NULL DEFAULT '',
    detail         TEXT NOT NULL DEFAULT '',
    ip_addr        TEXT NOT NULL DEFAULT '',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_admin_audit_logs_created ON admin_audit_logs(created_at DESC);
