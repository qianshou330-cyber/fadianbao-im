CREATE TABLE IF NOT EXISTS pinned_messages (
    channel_id TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    message_id TEXT NOT NULL,
    preview_text TEXT NOT NULL DEFAULT '',
    pinned_by TEXT NOT NULL,
    pinned_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (channel_id, channel_type)
);

CREATE TABLE IF NOT EXISTS message_reactions (
    message_id TEXT NOT NULL,
    user_uid TEXT NOT NULL,
    emoji TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (message_id, user_uid, emoji)
);
CREATE INDEX IF NOT EXISTS idx_reactions_msg ON message_reactions (message_id);

CREATE TABLE IF NOT EXISTS polls (
    poll_id TEXT PRIMARY KEY,
    message_id TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    creator_uid TEXT NOT NULL,
    question TEXT NOT NULL,
    allow_multiple BOOLEAN NOT NULL DEFAULT FALSE,
    is_anonymous BOOLEAN NOT NULL DEFAULT FALSE,
    is_closed BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS poll_options (
    id BIGSERIAL PRIMARY KEY,
    poll_id TEXT NOT NULL REFERENCES polls(poll_id) ON DELETE CASCADE,
    option_index INT NOT NULL,
    option_text TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_poll_options_idx ON poll_options (poll_id, option_index);

CREATE TABLE IF NOT EXISTS poll_votes (
    poll_id TEXT NOT NULL REFERENCES polls(poll_id) ON DELETE CASCADE,
    user_uid TEXT NOT NULL,
    option_index INT NOT NULL,
    voted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (poll_id, user_uid, option_index)
);

CREATE TABLE IF NOT EXISTS scheduled_messages (
    id TEXT PRIMARY KEY,
    owner_uid TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    payload_json TEXT NOT NULL,
    send_at TIMESTAMPTZ NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    error_message TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sent_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_scheduled_due ON scheduled_messages (status, send_at);

CREATE TABLE IF NOT EXISTS user_channel_prefs (
    user_uid TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    is_muted BOOLEAN NOT NULL DEFAULT FALSE,
    is_archived BOOLEAN NOT NULL DEFAULT FALSE,
    is_pinned BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (user_uid, channel_id, channel_type)
);
