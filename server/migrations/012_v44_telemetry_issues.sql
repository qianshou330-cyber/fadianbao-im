-- v4.4 (Round 8): Self-healing telemetry issues & watchdog probe runs.
-- Fully idempotent: safe to run on every boot.

CREATE TABLE IF NOT EXISTS telemetry_issues (
    id BIGSERIAL PRIMARY KEY,
    fingerprint TEXT NOT NULL UNIQUE,
    platform TEXT NOT NULL,
    app_version TEXT NOT NULL DEFAULT '',
    category TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT 'P2',
    message TEXT NOT NULL,
    stack_sample TEXT NOT NULL DEFAULT '',
    route_hint TEXT NOT NULL DEFAULT '',
    occurrences BIGINT NOT NULL DEFAULT 1,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    status TEXT NOT NULL DEFAULT 'open',
    suggested_fix TEXT NOT NULL DEFAULT '',
    hot_updatable BOOLEAN NOT NULL DEFAULT FALSE,
    resolved_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_telemetry_issues_status_sev_last
    ON telemetry_issues (status, severity, last_seen_at DESC);

CREATE INDEX IF NOT EXISTS idx_telemetry_issues_platform
    ON telemetry_issues (platform, last_seen_at DESC);

CREATE TABLE IF NOT EXISTS watchdog_runs (
    id BIGSERIAL PRIMARY KEY,
    probe_type TEXT NOT NULL,
    status TEXT NOT NULL,
    latency_ms INT NOT NULL DEFAULT 0,
    checks_json TEXT NOT NULL DEFAULT '[]',
    summary TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_watchdog_runs_created
    ON watchdog_runs (created_at DESC);

CREATE INDEX IF NOT EXISTS idx_watchdog_runs_probe_created
    ON watchdog_runs (probe_type, created_at DESC);
