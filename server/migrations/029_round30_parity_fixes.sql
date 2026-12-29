-- v4.6.22 (Round 30): Polls v2 multi-answer correct_answers JSONB, group shared theme_emoticon,
-- per-user AI tone saves, and user left groups history for channels.getLeftChannels.

ALTER TABLE polls ADD COLUMN IF NOT EXISTS correct_answers JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE groups ADD COLUMN IF NOT EXISTS theme_emoticon TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS ai_tone_saves (
    user_uid TEXT NOT NULL,
    tone_id BIGINT NOT NULL REFERENCES ai_compose_tones(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, tone_id)
);
CREATE INDEX IF NOT EXISTS idx_ai_tone_saves_uid ON ai_tone_saves(user_uid, created_at DESC);

CREATE TABLE IF NOT EXISTS user_left_groups (
    user_uid TEXT NOT NULL,
    group_id TEXT NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    left_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, group_id)
);
CREATE INDEX IF NOT EXISTS idx_user_left_groups_uid ON user_left_groups(user_uid, left_at DESC);
