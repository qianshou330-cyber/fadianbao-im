-- v4.5 (Round 9): Admin Official Service Notification Tasks (777000 audit log)
CREATE TABLE IF NOT EXISTS admin_notification_tasks (
    id TEXT PRIMARY KEY,
    admin_uid TEXT NOT NULL,
    admin_username TEXT NOT NULL,
    target_mode TEXT NOT NULL,
    keyword TEXT NOT NULL DEFAULT '',
    remark_only BOOLEAN NOT NULL DEFAULT FALSE,
    delivery_mode TEXT NOT NULL DEFAULT 'service_777000',
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    show_banner BOOLEAN NOT NULL DEFAULT FALSE,
    matched_count INT NOT NULL DEFAULT 0,
    sent_count INT NOT NULL DEFAULT 0,
    failed_count INT NOT NULL DEFAULT 0,
    recipient_preview_json TEXT NOT NULL DEFAULT '[]',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_admin_notification_tasks_created_at ON admin_notification_tasks(created_at DESC);
