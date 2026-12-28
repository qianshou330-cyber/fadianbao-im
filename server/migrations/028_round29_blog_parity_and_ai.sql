-- Round 29 (v4.6.21): Telegram Official Blog & OSS Parity (GAP-01..09, GAP-17 Private AI)
-- Strictly idempotent DDL (CREATE TABLE IF NOT EXISTS / ALTER TABLE ... ADD COLUMN IF NOT EXISTS / CREATE INDEX IF NOT EXISTS).

CREATE TABLE IF NOT EXISTS group_welcome_messages (
    group_id TEXT NOT NULL,
    msg_seq INT NOT NULL,
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_by TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (group_id, msg_seq)
);

ALTER TABLE group_members
    ADD COLUMN IF NOT EXISTS custom_rank TEXT NOT NULL DEFAULT '';

ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS allow_member_edit_rank BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN IF NOT EXISTS pending_creator_uid TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS pending_creator_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_groups_pending_creator_at
    ON groups(pending_creator_at)
    WHERE pending_creator_uid <> '';

ALTER TABLE poll_votes
    ADD COLUMN IF NOT EXISTS voted_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

ALTER TABLE polls
    ADD COLUMN IF NOT EXISTS description TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS open_answers BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS shuffle_answers BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS revoting_disabled BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS hide_results_until_close BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN IF NOT EXISTS option_meta_json TEXT NOT NULL DEFAULT '{}';

ALTER TABLE scheduled_messages
    ADD COLUMN IF NOT EXISTS repeat_period_sec INT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS silent BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS user_2fa_passwords (
    user_uid TEXT PRIMARY KEY,
    salt1 BYTEA NOT NULL,
    salt2 BYTEA NOT NULL,
    verifier BYTEA NOT NULL,
    hint TEXT NOT NULL DEFAULT '',
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS ai_compose_tones (
    id BIGSERIAL PRIMARY KEY,
    owner_uid TEXT NOT NULL,
    slug TEXT UNIQUE NOT NULL,
    title TEXT NOT NULL,
    prompt TEXT NOT NULL,
    emoji_id BIGINT NOT NULL DEFAULT 0,
    display_author BOOLEAN NOT NULL DEFAULT FALSE,
    installs_count INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ai_compose_tones_owner
    ON ai_compose_tones(owner_uid, id DESC);

CREATE TABLE IF NOT EXISTS ai_usage_daily (
    user_uid TEXT NOT NULL,
    day_key TEXT NOT NULL,
    count INT NOT NULL DEFAULT 0,
    PRIMARY KEY (user_uid, day_key)
);

CREATE TABLE IF NOT EXISTS group_call_messages (
    id SERIAL PRIMARY KEY,
    call_id TEXT NOT NULL,
    group_id TEXT NOT NULL,
    from_uid TEXT NOT NULL,
    from_admin BOOLEAN NOT NULL DEFAULT FALSE,
    message_text TEXT NOT NULL,
    entities_json TEXT NOT NULL DEFAULT '[]',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_group_call_messages_call_id
    ON group_call_messages(call_id, id DESC);

CREATE TABLE IF NOT EXISTS ai_chat_styles (
    user_uid TEXT NOT NULL,
    peer_key TEXT NOT NULL,
    style_json TEXT NOT NULL DEFAULT '{}',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, peer_key)
);

