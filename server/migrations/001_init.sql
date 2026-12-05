CREATE TABLE IF NOT EXISTS users (
    id BIGSERIAL PRIMARY KEY,
    uid TEXT NOT NULL UNIQUE,
    username TEXT NOT NULL UNIQUE,
    phone TEXT NOT NULL DEFAULT '',
    nickname TEXT NOT NULL,
    avatar_url TEXT NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT 'member',
    status TEXT NOT NULL DEFAULT 'active',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS invite_codes (
    code TEXT PRIMARY KEY,
    created_by TEXT NOT NULL,
    max_uses INT NOT NULL DEFAULT 1,
    used_count INT NOT NULL DEFAULT 0,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS system_settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS friendships (
    user_uid TEXT NOT NULL,
    peer_uid TEXT NOT NULL,
    remark TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, peer_uid)
);

CREATE TABLE IF NOT EXISTS groups (
    group_id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    avatar_url TEXT NOT NULL DEFAULT '',
    owner_uid TEXT NOT NULL,
    announcement TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS group_members (
    group_id TEXT NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    user_uid TEXT NOT NULL,
    role TEXT NOT NULL DEFAULT 'member',
    joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (group_id, user_uid)
);

CREATE TABLE IF NOT EXISTS message_audit_logs (
    message_id TEXT PRIMARY KEY,
    channel_id TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    from_uid TEXT NOT NULL,
    msg_type INT NOT NULL,
    payload_json TEXT NOT NULL,
    is_edited BOOLEAN NOT NULL DEFAULT FALSE,
    edit_history_json TEXT NOT NULL DEFAULT '[]',
    is_recalled BOOLEAN NOT NULL DEFAULT FALSE,
    recalled_by TEXT NOT NULL DEFAULT '',
    recalled_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_audit_channel ON message_audit_logs (channel_id, channel_type, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_recalled ON message_audit_logs (is_recalled, recalled_at DESC);

CREATE TABLE IF NOT EXISTS folders (
    id TEXT PRIMARY KEY,
    owner_uid TEXT NOT NULL,
    name TEXT NOT NULL,
    color_hex TEXT NOT NULL DEFAULT '#16A34A',
    icon_name TEXT NOT NULL DEFAULT 'folder',
    sort_order INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_folders_owner ON folders (owner_uid, sort_order);

CREATE TABLE IF NOT EXISTS folder_items (
    folder_id TEXT NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
    channel_id TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    PRIMARY KEY (folder_id, channel_id, channel_type)
);

CREATE TABLE IF NOT EXISTS quick_replies (
    id TEXT PRIMARY KEY,
    owner_uid TEXT NOT NULL,
    category TEXT NOT NULL DEFAULT '常用',
    title TEXT NOT NULL,
    content TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS broadcast_tasks (
    id TEXT PRIMARY KEY,
    owner_uid TEXT NOT NULL,
    title TEXT NOT NULL DEFAULT '',
    template_text TEXT NOT NULL,
    media_file_id TEXT NOT NULL DEFAULT '',
    media_type INT NOT NULL DEFAULT 1,
    throttle_ms INT NOT NULL DEFAULT 250,
    status TEXT NOT NULL DEFAULT 'running',
    total_count INT NOT NULL DEFAULT 0,
    sent_count INT NOT NULL DEFAULT 0,
    failed_count INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS broadcast_targets (
    id BIGSERIAL PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES broadcast_tasks(id) ON DELETE CASCADE,
    channel_id TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    target_name TEXT NOT NULL DEFAULT '',
    rendered_text TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending',
    error_message TEXT NOT NULL DEFAULT '',
    sent_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_broadcast_targets_task ON broadcast_targets (task_id, status);

CREATE TABLE IF NOT EXISTS media_files (
    file_id TEXT PRIMARY KEY,
    uploader_uid TEXT NOT NULL,
    kind TEXT NOT NULL,
    file_name TEXT NOT NULL,
    mime_type TEXT NOT NULL,
    size_bytes BIGINT NOT NULL,
    sha256 TEXT NOT NULL,
    storage_key TEXT NOT NULL,
    duration_ms INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS app_releases (
    id BIGSERIAL PRIMARY KEY,
    platform TEXT NOT NULL,
    version_name TEXT NOT NULL,
    version_code INT NOT NULL,
    download_url TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    changelog TEXT NOT NULL DEFAULT '',
    force_update BOOLEAN NOT NULL DEFAULT FALSE,
    published_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_releases_platform ON app_releases (platform, version_code DESC);
