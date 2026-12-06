-- FaDianBao (发电报) v3.3.0: Mainland China Optimization, Official Telegram Parity & Moderation Queue

-- 1. Migrate default seeded test group from 'forum' to standard 'group' so clicking enters chat directly
UPDATE groups SET kind = 'group' WHERE group_id = 'g_fdb_test_room' AND kind = 'forum';

-- 2. Extended Group Governance: Multi-Admin Rights, Hidden Members, Channel Signatures & Join Requests
ALTER TABLE groups ADD COLUMN IF NOT EXISTS participants_hidden BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE groups ADD COLUMN IF NOT EXISTS signatures_enabled BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE groups ADD COLUMN IF NOT EXISTS join_request_required BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE group_members ADD COLUMN IF NOT EXISTS role VARCHAR(16) NOT NULL DEFAULT 'member';
ALTER TABLE group_members ADD COLUMN IF NOT EXISTS admin_rights_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE group_members ADD COLUMN IF NOT EXISTS promoted_by VARCHAR(64) NOT NULL DEFAULT '';

-- Backfill existing group owners into group_members.role = 'owner'
UPDATE group_members gm
SET role = 'owner'
FROM groups g
WHERE gm.group_id = g.group_id AND gm.user_uid = g.owner_uid AND gm.role <> 'owner';

-- 3. Group Join Approval Requests
CREATE TABLE IF NOT EXISTS group_join_requests (
    id BIGSERIAL PRIMARY KEY,
    group_id VARCHAR(64) NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    user_uid VARCHAR(64) NOT NULL,
    invite_slug VARCHAR(64) NOT NULL DEFAULT '',
    bio TEXT NOT NULL DEFAULT '',
    status VARCHAR(16) NOT NULL DEFAULT 'pending', -- pending | approved | rejected
    reviewed_by VARCHAR(64) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reviewed_at TIMESTAMPTZ,
    UNIQUE(group_id, user_uid)
);
CREATE INDEX IF NOT EXISTS idx_group_join_requests_pending ON group_join_requests(group_id, status, created_at DESC);

-- 4. Multi-Link Group Invites (Usage Limits, Expiry, Revocation & Importer Tracking)
CREATE TABLE IF NOT EXISTS group_invites (
    slug VARCHAR(64) PRIMARY KEY,
    group_id VARCHAR(64) NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    creator_uid VARCHAR(64) NOT NULL,
    title VARCHAR(128) NOT NULL DEFAULT '',
    usage_limit INT NOT NULL DEFAULT 0, -- 0 = unlimited
    usage_count INT NOT NULL DEFAULT 0,
    request_needed BOOLEAN NOT NULL DEFAULT FALSE,
    is_revoked BOOLEAN NOT NULL DEFAULT FALSE,
    is_permanent BOOLEAN NOT NULL DEFAULT FALSE,
    expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_group_invites_group ON group_invites(group_id, is_revoked, created_at DESC);

CREATE TABLE IF NOT EXISTS group_invite_uses (
    id BIGSERIAL PRIMARY KEY,
    slug VARCHAR(64) NOT NULL REFERENCES group_invites(slug) ON DELETE CASCADE,
    group_id VARCHAR(64) NOT NULL,
    user_uid VARCHAR(64) NOT NULL,
    joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(slug, user_uid)
);
CREATE INDEX IF NOT EXISTS idx_group_invite_uses_slug ON group_invite_uses(slug, joined_at DESC);

-- 5. Zero-Wall Saved GIFs & Cloud-Synced Recent/Favorite Stickers
CREATE TABLE IF NOT EXISTS user_saved_gifs (
    user_uid VARCHAR(64) NOT NULL,
    gif_id VARCHAR(128) NOT NULL,
    title VARCHAR(128) NOT NULL DEFAULT '',
    tags TEXT NOT NULL DEFAULT '',
    url TEXT NOT NULL,
    thumb_url TEXT NOT NULL DEFAULT '',
    mime_type VARCHAR(64) NOT NULL DEFAULT 'image/gif',
    width INT NOT NULL DEFAULT 240,
    height INT NOT NULL DEFAULT 180,
    size_bytes BIGINT NOT NULL DEFAULT 0,
    saved_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(user_uid, gif_id)
);
CREATE INDEX IF NOT EXISTS idx_user_saved_gifs_recent ON user_saved_gifs(user_uid, saved_at DESC);

CREATE TABLE IF NOT EXISTS user_stickers (
    user_uid VARCHAR(64) NOT NULL,
    sticker_id VARCHAR(128) NOT NULL,
    kind VARCHAR(16) NOT NULL, -- recent | fave
    set_id VARCHAR(128) NOT NULL DEFAULT '',
    emoji VARCHAR(32) NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(user_uid, kind, sticker_id)
);
CREATE INDEX IF NOT EXISTS idx_user_stickers_recent ON user_stickers(user_uid, kind, updated_at DESC);

-- 6. User Multi-Avatar Photo Gallery, Contact Notes, Account Auto-Delete TTL & Chat Themes
CREATE TABLE IF NOT EXISTS user_profile_photos (
    photo_id VARCHAR(64) PRIMARY KEY,
    user_uid VARCHAR(64) NOT NULL,
    url TEXT NOT NULL,
    is_primary BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_user_profile_photos_uid ON user_profile_photos(user_uid, is_primary DESC, created_at DESC);

ALTER TABLE friendships ADD COLUMN IF NOT EXISTS note TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS account_ttl_days INT NOT NULL DEFAULT 365;
ALTER TABLE user_channel_prefs ADD COLUMN IF NOT EXISTS theme_emoticon VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE user_channel_prefs ADD COLUMN IF NOT EXISTS history_ttl_sec INT NOT NULL DEFAULT 0;

-- 7. Moderation Reports Queue (User Reports -> Standalone Admin Console Review)
CREATE TABLE IF NOT EXISTS moderation_reports (
    report_id VARCHAR(64) PRIMARY KEY,
    reporter_uid VARCHAR(64) NOT NULL,
    target_uid VARCHAR(64) NOT NULL DEFAULT '',
    channel_id VARCHAR(128) NOT NULL DEFAULT '',
    channel_type SMALLINT NOT NULL DEFAULT 1,
    message_id VARCHAR(64) NOT NULL DEFAULT '',
    reason VARCHAR(64) NOT NULL DEFAULT 'spam',
    comment TEXT NOT NULL DEFAULT '',
    message_snippet TEXT NOT NULL DEFAULT '',
    status VARCHAR(24) NOT NULL DEFAULT 'pending', -- pending | resolved | dismissed
    resolution VARCHAR(64) NOT NULL DEFAULT '',    -- dismiss | delete_message | ban_user | delete_and_ban
    resolved_by VARCHAR(64) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_moderation_reports_status ON moderation_reports(status, created_at DESC);

-- 8. Unread Mentions / Reactions High-Water Marks & Top Peer Suppression
CREATE TABLE IF NOT EXISTS channel_attention_watermarks (
    user_uid VARCHAR(64) NOT NULL,
    channel_key VARCHAR(160) NOT NULL,
    channel_type SMALLINT NOT NULL,
    mentions_read_at TIMESTAMPTZ NOT NULL DEFAULT to_timestamp(0),
    reactions_read_at TIMESTAMPTZ NOT NULL DEFAULT to_timestamp(0),
    PRIMARY KEY(user_uid, channel_key, channel_type)
);

CREATE TABLE IF NOT EXISTS hidden_top_peers (
    user_uid VARCHAR(64) NOT NULL,
    peer_uid VARCHAR(64) NOT NULL,
    hidden_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(user_uid, peer_uid)
);
