-- Round 17 (v4.6.8): Screenshot notification hot-switch default & unified user_story_preferences table.

INSERT INTO system_settings (key, value)
VALUES ('enable_screenshot_notify', 'true')
ON CONFLICT (key) DO NOTHING;

CREATE TABLE IF NOT EXISTS user_story_preferences (
    uid TEXT PRIMARY KEY,
    close_friend_uids_json TEXT NOT NULL DEFAULT '[]',
    blocklist_uids_json TEXT NOT NULL DEFAULT '[]',
    hidden_owner_uids_json TEXT NOT NULL DEFAULT '[]',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
