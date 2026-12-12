-- v4.4 (Round 8): Mini-App OSS static hosting, version history rollback, failover routing & WSS relay metering.
-- Fully idempotent: safe to run on every boot.

ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS hosting_mode TEXT NOT NULL DEFAULT 'external_url';
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS route_mode TEXT NOT NULL DEFAULT 'enterprise_first';
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS fallback_url TEXT NOT NULL DEFAULT '';
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS current_pkg_version INT NOT NULL DEFAULT 0;
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS pkg_history_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS ws_relay_enabled BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS ws_upstream_url TEXT NOT NULL DEFAULT '';
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS ws_max_conns INT NOT NULL DEFAULT 200;
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS monthly_quota_gb INT NOT NULL DEFAULT 50;
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS used_bytes_month BIGINT NOT NULL DEFAULT 0;
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS used_bytes_month_key TEXT NOT NULL DEFAULT '';
