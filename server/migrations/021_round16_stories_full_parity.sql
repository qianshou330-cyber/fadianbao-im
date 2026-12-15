-- Round 16 (v4.6.7): Stories full parity columns, indexes, and idempotent granular group rights columns.

ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS media_file_id VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS thumb_file_id VARCHAR(128) NOT NULL DEFAULT '';
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS duration_ms INT NOT NULL DEFAULT 0;
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS width INT NOT NULL DEFAULT 0;
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS height INT NOT NULL DEFAULT 0;
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS noforwards BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS entities_json TEXT NOT NULL DEFAULT '';
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS allow_user_ids_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS block_user_ids_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS is_edited BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE user_stories ADD COLUMN IF NOT EXISTS edited_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_user_stories_expires_pinned
    ON user_stories (expires_at, is_pinned);
CREATE INDEX IF NOT EXISTS idx_user_stories_media_file_id
    ON user_stories (media_file_id);

-- Idempotent granular 13-permission group & member ban columns (WEB-2 / ADM-1 parity)
ALTER TABLE groups ADD COLUMN IF NOT EXISTS default_banned_rights_json TEXT NOT NULL DEFAULT '';
ALTER TABLE group_members ADD COLUMN IF NOT EXISTS banned_rights_json TEXT NOT NULL DEFAULT '';
ALTER TABLE group_members ADD COLUMN IF NOT EXISTS banned_until TIMESTAMPTZ;
