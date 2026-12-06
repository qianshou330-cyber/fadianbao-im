-- 发电报 v2.2.0 增量迁移：自定义动态贴纸包跨端同步 & 会话手动标记未读

CREATE TABLE IF NOT EXISTS sticker_packs (
    pack_id TEXT PRIMARY KEY,
    owner_uid TEXT NOT NULL,
    title TEXT NOT NULL,
    is_public BOOLEAN NOT NULL DEFAULT TRUE,
    items_json TEXT NOT NULL DEFAULT '[]',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE user_channel_prefs
    ADD COLUMN IF NOT EXISTS marked_unread BOOLEAN NOT NULL DEFAULT FALSE;
