-- FaDianBao (发电报) v3.4.0: Full Official Parity (P0 + P1) & 37-Flag Governance

-- 1. Full-Text & Shared Media Search Indexes on message_audit_logs
CREATE INDEX IF NOT EXISTS idx_msg_audit_search_channel
    ON message_audit_logs(channel_id, channel_type, msg_type, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_msg_audit_search_sender
    ON message_audit_logs(channel_id, from_uid, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_msg_audit_created_desc
    ON message_audit_logs(created_at DESC);

-- 2. User Privacy, Global Privacy, Notification Preferences, Default TTL, Birthday & Default Reaction
ALTER TABLE users ADD COLUMN IF NOT EXISTS birthday VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS privacy_settings_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE users ADD COLUMN IF NOT EXISTS global_privacy_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE users ADD COLUMN IF NOT EXISTS notification_settings_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE users ADD COLUMN IF NOT EXISTS default_history_ttl_sec INT NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN IF NOT EXISTS default_reaction VARCHAR(32) NOT NULL DEFAULT '👍';

-- 3. Group Public @Username, Pre-History Visibility, Enabled Reactions, Linked Discussion Group & Forum View
ALTER TABLE groups ADD COLUMN IF NOT EXISTS public_username VARCHAR(64) NOT NULL DEFAULT '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_groups_public_username
    ON groups(LOWER(public_username)) WHERE public_username <> '';
ALTER TABLE groups ADD COLUMN IF NOT EXISTS pre_history_hidden BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE groups ADD COLUMN IF NOT EXISTS enabled_reactions_json TEXT NOT NULL DEFAULT '{"type":"all"}';
ALTER TABLE groups ADD COLUMN IF NOT EXISTS linked_discussion_group_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE groups ADD COLUMN IF NOT EXISTS join_to_send BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE groups ADD COLUMN IF NOT EXISTS view_forum_as_messages BOOLEAN NOT NULL DEFAULT FALSE;

-- 4. Custom Wallpapers & Per-Contact Custom Avatar Overrides
CREATE TABLE IF NOT EXISTS user_wallpapers (
    id VARCHAR(64) PRIMARY KEY,
    user_uid VARCHAR(64) NOT NULL,
    slug VARCHAR(128) NOT NULL,
    url TEXT NOT NULL,
    is_dark BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_user_wallpapers_uid ON user_wallpapers(user_uid, created_at DESC);

CREATE TABLE IF NOT EXISTS user_contact_photos (
    user_uid VARCHAR(64) NOT NULL,
    peer_uid VARCHAR(64) NOT NULL,
    photo_url TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(user_uid, peer_uid)
);

-- 5. Saved Messages Reaction Tags
CREATE TABLE IF NOT EXISTS saved_reaction_tags (
    user_uid VARCHAR(64) NOT NULL,
    emoji VARCHAR(32) NOT NULL,
    title VARCHAR(64) NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(user_uid, emoji)
);

-- 6. Collaborative Todo Lists (Checklists)
CREATE TABLE IF NOT EXISTS todo_lists (
    message_id VARCHAR(64) PRIMARY KEY,
    channel_id VARCHAR(160) NOT NULL,
    channel_type SMALLINT NOT NULL DEFAULT 2,
    creator_uid VARCHAR(64) NOT NULL,
    title VARCHAR(256) NOT NULL,
    others_can_append BOOLEAN NOT NULL DEFAULT TRUE,
    others_can_complete BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS todo_items (
    message_id VARCHAR(64) NOT NULL REFERENCES todo_lists(message_id) ON DELETE CASCADE,
    item_id INT NOT NULL,
    title VARCHAR(256) NOT NULL,
    completed_by VARCHAR(64) NOT NULL DEFAULT '',
    completed_at TIMESTAMPTZ,
    sort_order INT NOT NULL DEFAULT 0,
    PRIMARY KEY(message_id, item_id)
);

-- 7. Shareable Chat Folder Invites (1-click join multi-groups)
CREATE TABLE IF NOT EXISTS chatlist_invites (
    slug VARCHAR(64) PRIMARY KEY,
    owner_uid VARCHAR(64) NOT NULL,
    folder_id VARCHAR(64) NOT NULL DEFAULT '',
    title VARCHAR(128) NOT NULL,
    group_ids_json TEXT NOT NULL DEFAULT '[]',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_chatlist_invites_owner ON chatlist_invites(owner_uid, created_at DESC);

-- 8. 24h Dynamic Stories (Moments) + Archive + Views & Reactions
CREATE TABLE IF NOT EXISTS user_stories (
    story_id VARCHAR(64) PRIMARY KEY,
    user_uid VARCHAR(64) NOT NULL,
    media_url TEXT NOT NULL,
    media_type VARCHAR(16) NOT NULL DEFAULT 'photo', -- photo | video
    thumb_url TEXT NOT NULL DEFAULT '',
    caption TEXT NOT NULL DEFAULT '',
    privacy VARCHAR(24) NOT NULL DEFAULT 'everybody', -- everybody | contacts | close_friends
    is_pinned BOOLEAN NOT NULL DEFAULT FALSE,
    views_count INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_user_stories_active ON user_stories(expires_at DESC, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_user_stories_user ON user_stories(user_uid, created_at DESC);

CREATE TABLE IF NOT EXISTS story_views (
    story_id VARCHAR(64) NOT NULL REFERENCES user_stories(story_id) ON DELETE CASCADE,
    viewer_uid VARCHAR(64) NOT NULL,
    reaction VARCHAR(32) NOT NULL DEFAULT '',
    viewed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(story_id, viewer_uid)
);

-- 9. Multi-Person Group Voice/Video Calls (WebRTC Mesh / LiveKit SFU Ready)
CREATE TABLE IF NOT EXISTS group_calls (
    call_id VARCHAR(64) PRIMARY KEY,
    group_id VARCHAR(64) NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    creator_uid VARCHAR(64) NOT NULL,
    title VARCHAR(128) NOT NULL DEFAULT '',
    is_active BOOLEAN NOT NULL DEFAULT TRUE,
    is_video BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_group_calls_active ON group_calls(group_id, is_active);

CREATE TABLE IF NOT EXISTS group_call_participants (
    call_id VARCHAR(64) NOT NULL REFERENCES group_calls(call_id) ON DELETE CASCADE,
    user_uid VARCHAR(64) NOT NULL,
    is_muted BOOLEAN NOT NULL DEFAULT FALSE,
    is_hand_raised BOOLEAN NOT NULL DEFAULT FALSE,
    is_presenting BOOLEAN NOT NULL DEFAULT FALSE,
    is_video_on BOOLEAN NOT NULL DEFAULT FALSE,
    joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY(call_id, user_uid)
);

-- 10. Offline Web Push (VAPID) Subscriptions
CREATE TABLE IF NOT EXISTS web_push_subscriptions (
    endpoint TEXT PRIMARY KEY,
    user_uid VARCHAR(64) NOT NULL,
    p256dh TEXT NOT NULL DEFAULT '',
    auth_secret TEXT NOT NULL DEFAULT '',
    user_agent TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_web_push_uid ON web_push_subscriptions(user_uid);
