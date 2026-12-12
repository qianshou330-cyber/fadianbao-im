-- v4.3 (Round 7): Mini-App Web compatibility proxy & per-app insecure SSL opt-in flags.
-- Fully idempotent: safe to run on every boot.

ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS use_compat_proxy BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE mini_apps ADD COLUMN IF NOT EXISTS allow_insecure_ssl BOOLEAN NOT NULL DEFAULT FALSE;
