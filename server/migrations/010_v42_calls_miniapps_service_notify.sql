-- v4.2 (Round 6): Hide calls by default, Official Mini Apps, Push Device Tokens,
-- Official Service Notification account (sys_777000 / UID 777000), Login Logo TGS setting.
-- Fully idempotent: safe to run on every boot.

-- 1. One-time guarded migration: flip voice/video/group calls to hidden by default
-- on existing deployments without ever overwriting future admin toggles.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM system_settings WHERE key = 'r6_calls_default_hidden_applied') THEN
        UPDATE system_settings
        SET value = (
            (value::jsonb)
            || '{"allow_voice_call": false, "allow_video_call": false, "allow_group_call": false}'::jsonb
        )::text,
            updated_at = NOW()
        WHERE key = 'features_json' AND value IS NOT NULL AND value <> '';
        INSERT INTO system_settings (key, value, updated_at)
        VALUES ('r6_calls_default_hidden_applied', 'done', NOW())
        ON CONFLICT (key) DO NOTHING;
    END IF;
END $$;

-- 2. Official Mini Apps registry
CREATE TABLE IF NOT EXISTS mini_apps (
    id BIGSERIAL PRIMARY KEY,
    slug TEXT UNIQUE NOT NULL,
    title TEXT NOT NULL,
    short_name TEXT NOT NULL,
    bot_username TEXT UNIQUE NOT NULL,
    url TEXT NOT NULL,
    icon_emoji TEXT NOT NULL DEFAULT '🚀',
    icon_svg TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    show_in_side_menu BOOLEAN NOT NULL DEFAULT TRUE,
    show_in_attach_menu BOOLEAN NOT NULL DEFAULT TRUE,
    open_mode TEXT NOT NULL DEFAULT 'inline_webview',
    visibility TEXT NOT NULL DEFAULT 'all',
    sort_order INT NOT NULL DEFAULT 10,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_mini_apps_enabled_sort ON mini_apps (enabled, sort_order, id);

INSERT INTO mini_apps (
    slug, title, short_name, bot_username, url, icon_emoji, icon_svg, description,
    enabled, show_in_side_menu, show_in_attach_menu, open_mode, visibility, sort_order
)
VALUES (
    'xwl1287', '应用中心', '应用中心', 'xwl1287_app_bot', 'https://xwl1287.com',
    '🚀', '', '发电报官方应用中心',
    TRUE, TRUE, TRUE, 'inline_webview', 'all', 10
)
ON CONFLICT (slug) DO NOTHING;

-- 3. Persistent Push Device Tokens (APNs / FCM / WebPush / HMS via account.registerDevice)
CREATE TABLE IF NOT EXISTS push_device_tokens (
    id BIGSERIAL PRIMARY KEY,
    uid TEXT NOT NULL,
    token_type INT NOT NULL,
    token TEXT NOT NULL,
    app_sandbox BOOLEAN NOT NULL DEFAULT FALSE,
    secret BYTEA,
    device_model TEXT NOT NULL DEFAULT '',
    system_version TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE(uid, token_type, token)
);
CREATE INDEX IF NOT EXISTS idx_push_device_tokens_uid ON push_device_tokens (uid);

-- 4. Canonical Official Service Notification system user (MTProto UID 777000)
INSERT INTO users (
    uid, username, phone, nickname, avatar_url, bio, online_privacy,
    password_hash, role, status, username_locked
)
VALUES (
    'sys_777000', 'fadianbao_service', '', '发电报', '',
    '发电报官方系统安全与服务通知账号', 'nobody',
    '!system_no_login!', 'system', 'active', TRUE
)
ON CONFLICT (uid) DO UPDATE SET
    nickname = '发电报',
    role = 'system',
    status = 'active',
    username_locked = TRUE;

-- 5. Login page custom Lottie (.tgs) animation URL setting
INSERT INTO system_settings (key, value, updated_at)
VALUES ('login_logo_tgs_url', '', NOW())
ON CONFLICT (key) DO NOTHING;
