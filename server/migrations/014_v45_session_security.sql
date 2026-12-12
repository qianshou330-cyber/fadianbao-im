-- v4.5 (Round 9): Session security, permanent/temp MTProto key binding, new-device confirmation & persistent group bans
ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS perm_auth_key_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS unconfirmed BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE user_sessions ADD COLUMN IF NOT EXISTS confirmed_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_user_sessions_perm_key ON user_sessions(uid, perm_auth_key_id);

ALTER TABLE mtproto_auth_keys ADD COLUMN IF NOT EXISTS is_temp BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE groups ADD COLUMN IF NOT EXISTS banned_uids_json TEXT NOT NULL DEFAULT '[]';
