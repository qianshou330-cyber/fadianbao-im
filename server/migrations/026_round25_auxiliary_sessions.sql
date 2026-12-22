-- Round 25 (v4.6.16): Auxiliary cross-DC media session isolation & unconfirmed session cleanup index
ALTER TABLE user_sessions
    ADD COLUMN IF NOT EXISTS is_auxiliary BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_user_sessions_unconfirmed_created
    ON user_sessions (created_at)
    WHERE revoked_at IS NULL AND unconfirmed = TRUE;

CREATE INDEX IF NOT EXISTS idx_user_sessions_auxiliary_active
    ON user_sessions (last_active_at)
    WHERE revoked_at IS NULL AND is_auxiliary = TRUE;
