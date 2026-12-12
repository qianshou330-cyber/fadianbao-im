-- v4.6 (Round 10): Persistent MTProto PTS State/Log, 24x7 Auto-Inspector Findings & Repair Jobs,
-- Dynamic Video Avatar Metadata, and Forum Topic Query Index.
-- Fully idempotent: safe to run on every boot.

-- 1. Persistent MTProto PTS high-water marks (never regresses across restarts)
CREATE TABLE IF NOT EXISTS mtproto_pts_state (
    scope_key TEXT PRIMARY KEY,
    pts BIGINT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. Persistent MTProto PTS event log (exact getDifference / getChannelDifference replay)
CREATE TABLE IF NOT EXISTS mtproto_pts_log (
    id BIGSERIAL PRIMARY KEY,
    scope_key TEXT NOT NULL,
    pts BIGINT NOT NULL,
    pts_count INT NOT NULL DEFAULT 1,
    kind TEXT NOT NULL,
    channel_id TEXT NOT NULL DEFAULT '',
    channel_type INT NOT NULL DEFAULT 0,
    message_id TEXT NOT NULL DEFAULT '',
    tg_msg_id BIGINT NOT NULL DEFAULT 0,
    payload_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_mtproto_pts_log_scope_pts ON mtproto_pts_log (scope_key, pts);
CREATE INDEX IF NOT EXISTS idx_mtproto_pts_log_created ON mtproto_pts_log (created_at);

-- 3. 24x7 Auto-Inspector deduplicated findings
CREATE TABLE IF NOT EXISTS inspector_findings (
    id BIGSERIAL PRIMARY KEY,
    fingerprint TEXT UNIQUE NOT NULL,
    probe_key TEXT NOT NULL,
    severity TEXT NOT NULL,
    category TEXT NOT NULL,
    title TEXT NOT NULL,
    summary TEXT NOT NULL,
    root_cause TEXT NOT NULL DEFAULT '',
    affected_platforms TEXT NOT NULL DEFAULT '',
    repair_action TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'open',
    occurrence_count INT NOT NULL DEFAULT 1,
    sample_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_inspector_findings_status_sev ON inspector_findings (status, severity, last_seen_at DESC);
CREATE INDEX IF NOT EXISTS idx_inspector_findings_probe ON inspector_findings (probe_key, status);

-- 4. Safe whitelisted deep-repair execution jobs
CREATE TABLE IF NOT EXISTS repair_jobs (
    id BIGSERIAL PRIMARY KEY,
    action_key TEXT NOT NULL,
    dry_run BOOLEAN NOT NULL DEFAULT FALSE,
    triggered_by TEXT NOT NULL DEFAULT 'admin',
    status TEXT NOT NULL DEFAULT 'pending',
    finding_ids TEXT NOT NULL DEFAULT '',
    preview_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    result_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    error_text TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_repair_jobs_started ON repair_jobs (started_at DESC);

-- 5. Dynamic Video Avatar metadata for users & groups
ALTER TABLE user_profile_photos ADD COLUMN IF NOT EXISTS video_file_id TEXT NOT NULL DEFAULT '';
ALTER TABLE user_profile_photos ADD COLUMN IF NOT EXISTS video_start_ts DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE user_profile_photos ADD COLUMN IF NOT EXISTS video_emoji_markup JSONB;

ALTER TABLE groups ADD COLUMN IF NOT EXISTS video_file_id TEXT NOT NULL DEFAULT '';
ALTER TABLE groups ADD COLUMN IF NOT EXISTS video_start_ts DOUBLE PRECISION NOT NULL DEFAULT 0;
ALTER TABLE groups ADD COLUMN IF NOT EXISTS video_emoji_markup JSONB;

-- 6. Forum topic message query index
ALTER TABLE message_audit_logs ADD COLUMN IF NOT EXISTS topic_id TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_audit_channel_topic_created ON message_audit_logs (channel_id, topic_id, created_at DESC);
