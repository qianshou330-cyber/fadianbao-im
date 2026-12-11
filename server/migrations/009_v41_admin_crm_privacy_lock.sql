-- v4.1 (Round 5): admin CRM, phone privacy, one-time username lock, mute / freeze.
-- Fully idempotent: safe to run on every boot.

ALTER TABLE users ADD COLUMN IF NOT EXISTS username_locked BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE users ADD COLUMN IF NOT EXISTS username_changed_at TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN IF NOT EXISTS admin_remark TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS muted_until TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN IF NOT EXISTS muted_reason TEXT NOT NULL DEFAULT '';

-- users.status is free-form TEXT ('active' | 'disabled' | 'frozen'); drop any
-- legacy CHECK constraint that would reject 'frozen'.
DO $$
DECLARE c RECORD;
BEGIN
    FOR c IN
        SELECT con.conname
        FROM pg_constraint con
        JOIN pg_class rel ON rel.oid = con.conrelid
        WHERE rel.relname = 'users' AND con.contype = 'c'
          AND pg_get_constraintdef(con.oid) ILIKE '%status%'
    LOOP
        EXECUTE format('ALTER TABLE users DROP CONSTRAINT %I', c.conname);
    END LOOP;
END $$;

-- Legacy username lock: run exactly once (guarded by a system_settings marker)
-- so that accounts later unlocked by an admin are never re-locked on reboot.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM system_settings WHERE key = 'migration_v41_legacy_username_lock') THEN
        UPDATE users SET username_locked = TRUE
        WHERE role = 'member'
          AND username !~ '^u1[3-9][0-9]{9}(_[0-9a-f]+)?$';
        INSERT INTO system_settings (key, value, updated_at)
        VALUES ('migration_v41_legacy_username_lock', 'done', NOW())
        ON CONFLICT (key) DO NOTHING;
    END IF;
END $$;

ALTER TABLE friendships ADD COLUMN IF NOT EXISTS note TEXT NOT NULL DEFAULT '';
ALTER TABLE friendships ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

CREATE INDEX IF NOT EXISTS idx_friendships_peer_uid ON friendships (peer_uid);
CREATE INDEX IF NOT EXISTS idx_users_status ON users (status);
CREATE INDEX IF NOT EXISTS idx_users_muted_until ON users (muted_until) WHERE muted_until IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_users_lower_username ON users (LOWER(username));
CREATE INDEX IF NOT EXISTS idx_audit_from_uid ON message_audit_logs (from_uid);

-- Optional trigram acceleration for CRM fuzzy search. When pg_trgm cannot be
-- installed (no superuser / not shipped), searches still work via ILIKE.
DO $$
BEGIN
    BEGIN
        CREATE EXTENSION IF NOT EXISTS pg_trgm;
    EXCEPTION WHEN OTHERS THEN
        RAISE NOTICE 'pg_trgm unavailable, CRM search falls back to plain ILIKE';
    END;
    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm') THEN
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_users_nickname_trgm ON users USING gin (nickname gin_trgm_ops)';
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_users_username_trgm ON users USING gin (username gin_trgm_ops)';
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_users_admin_remark_trgm ON users USING gin (admin_remark gin_trgm_ops)';
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_friendships_remark_trgm ON friendships USING gin (remark gin_trgm_ops)';
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_friendships_note_trgm ON friendships USING gin (note gin_trgm_ops)';
    END IF;
END $$;

-- Archive for admin "clear history" with keep_audit=true: rows are copied here
-- before being removed from message_audit_logs so compliance review keeps them.
CREATE TABLE IF NOT EXISTS message_audit_archive (
    message_id TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    channel_type SMALLINT NOT NULL,
    from_uid TEXT NOT NULL,
    msg_type INT NOT NULL,
    payload_json TEXT NOT NULL,
    original_created_at TIMESTAMPTZ NOT NULL,
    cleared_by TEXT NOT NULL DEFAULT '',
    cleared_reason TEXT NOT NULL DEFAULT '',
    archived_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (message_id)
);
CREATE INDEX IF NOT EXISTS idx_message_audit_archive_channel ON message_audit_archive (channel_id, channel_type, original_created_at DESC);
