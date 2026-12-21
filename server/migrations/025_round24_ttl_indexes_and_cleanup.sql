-- Round 24 (v4.6.15): group-level history_ttl_sec, DM functional partial indexes, and temp auth key expiry column

-- [SRV-07] Group-level auto-delete history TTL (seconds; 0 = unset / fallback to global retention)
ALTER TABLE groups ADD COLUMN IF NOT EXISTS history_ttl_sec INT NOT NULL DEFAULT 0;

-- [SRV-09] Partial index for fast group video avatar reverse lookups
CREATE INDEX IF NOT EXISTS idx_groups_video_file_id
    ON groups (video_file_id)
    WHERE video_file_id <> '';

-- [SRV-14] Functional partial indexes for DM ListDialogs equality lookups (eliminates LIKE 'p:%:' || $1 full scans)
CREATE INDEX IF NOT EXISTS idx_audit_dm_part2
    ON message_audit_logs (split_part(channel_id, ':', 2), created_at DESC)
    WHERE channel_type = 1;

CREATE INDEX IF NOT EXISTS idx_audit_dm_part3
    ON message_audit_logs (split_part(channel_id, ':', 3), created_at DESC)
    WHERE channel_type = 1;

-- [SRV-21] Optional explicit expiry for temporary MTProto auth keys + housekeeping partial index
ALTER TABLE mtproto_auth_keys ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_mtproto_auth_keys_temp_exp
    ON mtproto_auth_keys (expires_at, updated_at)
    WHERE is_temp = TRUE;
