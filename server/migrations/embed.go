package migrations

import _ "embed"

//go:embed 001_init.sql
var InitSQL string

//go:embed 002_v2_features.sql
var V2SQL string

//go:embed 003_v22_features.sql
var V22SQL string

//go:embed 004_v30_telegram_full.sql
var V30SQL string

//go:embed 005_v31_scale_and_flags.sql
var V31SQL string

//go:embed 006_v32_media_and_read_watermarks.sql
var V32SQL string

//go:embed 007_v33_parity_and_moderation.sql
var V33SQL string

//go:embed 008_v34_parity_and_flagship.sql
var V34SQL string

//go:embed 009_v41_admin_crm_privacy_lock.sql
var V41SQL string

//go:embed 010_v42_calls_miniapps_service_notify.sql
var V42SQL string

//go:embed 011_v43_miniapp_compat_flags.sql
var V43SQL string

//go:embed 012_v44_telemetry_issues.sql
var V44TelemetrySQL string

//go:embed 013_v44_miniapp_hosting_failover.sql
var V44MiniAppSQL string

//go:embed 014_v45_session_security.sql
var V45SessionSecuritySQL string

//go:embed 015_v45_service_notifications_log.sql
var V45ServiceNotificationsSQL string

//go:embed 016_v46_pts_log_and_inspector.sql
var V46PtsLogAndInspectorSQL string

//go:embed 017_v462_local_deletes_and_security.sql
var V462LocalDeletesAndSecuritySQL string

//go:embed 018_v463_media_oss_and_avatar_video.sql
var V463MediaOSSAndAvatarVideoSQL string

//go:embed 019_v464_media_derivative_sizes.sql
var V464MediaDerivativeSizesSQL string

//go:embed 020_v465_local_evicted.sql
var V465LocalEvictedSQL string

//go:embed 021_round16_stories_full_parity.sql
var V467StoriesFullParitySQL string

//go:embed 022_round17_screenshot_and_story_prefs.sql
var V468Round17ScreenshotAndStoryPrefsSQL string

//go:embed 023_round19_integrity_and_indexes.sql
var V4610Round19IntegrityAndIndexesSQL string

//go:embed 024_round21_miniapp_default_url_and_inline.sql
var V4612Round21MiniAppDefaultURLAndInlineSQL string

//go:embed 025_round24_ttl_indexes_and_cleanup.sql
var V4615Round24TTLIndexesAndCleanupSQL string

//go:embed 026_round25_auxiliary_sessions.sql
var V4616Round25AuxiliarySessionsSQL string

//go:embed 027_round27_parity.sql
var V4618Round27ParitySQL string

//go:embed 028_round29_blog_parity_and_ai.sql
var V4621Round29BlogParityAndAISQL string

//go:embed 029_round30_parity_fixes.sql
var V4622Round30ParityFixesSQL string

