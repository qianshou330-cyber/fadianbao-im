-- v4.6.5 (Round 14): Track local SSD cache eviction on media_files so LRU eviction never stalls after 500/1000 rows.
ALTER TABLE media_files
    ADD COLUMN IF NOT EXISTS local_evicted BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_media_files_oss_local_evict
    ON media_files (created_at ASC)
    WHERE oss_synced = TRUE AND local_evicted = FALSE;

-- One-time guarded migration: enable allow_stranger_dm=true by default on existing deployments
-- without overwriting subsequent admin toggles.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM system_settings WHERE key = 'r14_v465_allow_stranger_dm_default_applied') THEN
        UPDATE system_settings
        SET value = (
            (value::jsonb)
            || '{"allow_stranger_dm": true}'::jsonb
        )::text,
            updated_at = NOW()
        WHERE key = 'features_json' AND value IS NOT NULL AND value <> '';
        INSERT INTO system_settings (key, value, updated_at)
        VALUES ('r14_v465_allow_stranger_dm_default_applied', 'done', NOW())
        ON CONFLICT (key) DO NOTHING;
    END IF;
END $$;

