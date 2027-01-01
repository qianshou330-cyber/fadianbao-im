export interface AdminUser {
  id: number;
  uid: string;
  username: string;
  phone: string;
  nickname: string;
  avatar_url: string;
  bio: string;
  role: string;
  status: string;
  disabled_reason?: string;
  last_seen_at?: string;
  invited_by_uid?: string;
  invited_by_code?: string;
  personal_invite_code?: string;
  created_at: string;
}

/** Remark / note written by an admin (or optionally a member) about a user, aggregated for CRM search. */
export interface StaffRemark {
  author_uid: string;
  author_username?: string;
  author_nickname?: string;
  author_role?: string;
  remark?: string;
  note?: string;
  updated_at?: string;
}

export interface AdminUserCRMRow extends AdminUser {
  username_locked?: boolean;
  username_changed_at?: string | null;
  muted_until?: string | null;
  muted_reason?: string;
  admin_remark?: string;
  staff_remarks?: StaffRemark[];
}

export type CRMStatusFilter = '' | 'active' | 'muted' | 'frozen' | 'disabled';

export interface CRMFilter {
  q: string;
  role: string;
  status: CRMStatusFilter;
  remark_only: boolean;
  include_member_remarks: boolean;
}

export interface CRMListResponse {
  users: AdminUserCRMRow[];
  total: number;
  page: number;
  page_size: number;
}

export type BatchAction =
  | 'mute'
  | 'unmute'
  | 'freeze'
  | 'unfreeze'
  | 'clear_history'
  | 'lock_username'
  | 'unlock_username'
  | 'kick';

export interface BatchParams {
  duration_minutes?: number;
  permanent?: boolean;
  reason?: string;
  scope?: 'private' | 'group' | 'all';
  keep_audit?: boolean;
}

export interface BatchRequest {
  select_mode: 'uids' | 'filter';
  uids?: string[];
  filter?: CRMFilter;
  action: BatchAction;
  params?: BatchParams;
}

export interface BatchResult {
  ok: boolean;
  action: string;
  matched: number;
  affected: number;
  skipped: { uid: string; reason: string }[];
}

export interface UpdateGroupPayload {
  name?: string;
  description?: string;
  announcement?: string;
  invite_slug?: string;
  slow_mode_sec?: number;
  is_muted_all?: boolean;
  kind?: string;
  avatar_url?: string;
  protect_content?: boolean;
  [key: string]: unknown;
}

export interface AdminGroup {
  group_id: string;
  name: string;
  kind: string;
  description: string;
  owner_uid: string;
  announcement: string;
  invite_slug: string;
  slow_mode_sec: number;
  is_muted_all: boolean;
  protect_content?: boolean;
  member_count?: number;
  member_uids?: string[];
  created_at: string;
}

export interface AuditMessage {
  message_id: string;
  channel_id: string;
  channel_type: number;
  channel_name?: string;
  from_uid: string;
  from_nickname?: string;
  from_username?: string;
  msg_type: number;
  payload_json: string;
  is_edited: boolean;
  is_recalled: boolean;
  recalled_by?: string;
  recalled_by_nickname?: string;
  recalled_by_username?: string;
  recalled_at?: string;
  created_at: string;
}

export interface InviteCode {
  code: string;
  created_by: string;
  owner_username?: string;
  owner_nickname?: string;
  max_uses: number;
  used_count: number;
  enabled: boolean;
  created_at: string;
}

export type VoiceCallPolicy = 'disabled' | 'admin_to_member' | 'all_users';
export type AntiRecallMode = 'hide_member_revoke' | 'keep_with_notice' | 'allow_normal';

export interface FeatureFlags {
  allow_send_image: boolean;
  allow_send_original_image: boolean;
  allow_send_file: boolean;
  allow_send_voice: boolean;
  allow_send_video: boolean;
  allow_stickers_and_gif: boolean;
  allow_link_preview: boolean;
  allow_voice_call: boolean;
  voice_call_policy?: VoiceCallPolicy;
  anti_recall_mode?: AntiRecallMode;
  allow_video_call: boolean;
  allow_screen_share: boolean;
  allow_typing_indicator: boolean;
  allow_online_presence: boolean;
  allow_read_receipts: boolean;
  allow_reactions: boolean;
  allow_add_contact: boolean;
  allow_create_group: boolean;
  allow_create_channel: boolean;
  allow_create_poll: boolean;
  allow_forum_topics: boolean;
  allow_message_edit: boolean;
  allow_message_recall: boolean;
  allow_forward_messages: boolean;
  allow_auto_delete: boolean;
  allow_user_register: boolean;
  global_protect_content: boolean;
  allow_multi_account: boolean;
  // v3.3.0
  allow_gif_search: boolean;
  allow_message_translate: boolean;
  allow_user_reports: boolean;
  allow_group_join_requests: boolean;
  allow_multi_invites: boolean;
  // v3.4.0
  allow_group_call: boolean;
  allow_stories: boolean;
  allow_todo_lists: boolean;
  allow_quick_replies: boolean;
  allow_shared_folders: boolean;
  allow_channel_stats: boolean;
  // v4.0.2 (11 new -> 48 total)
  allow_stranger_dm: boolean;
  allow_change_profile: boolean;
  allow_change_avatar: boolean;
  allow_change_username: boolean;
  allow_view_group_members: boolean;
  allow_group_invite_link: boolean;
  allow_pin_messages: boolean;
  allow_clear_history: boolean;
  allow_saved_messages: boolean;
  allow_global_search: boolean;
  allow_media_download: boolean;
  // v4.6.8+ screenshot notify mirror & v4.6.17 (Round 26: +10)
  enable_screenshot_notify?: boolean;
  allow_voice_transcription: boolean;
  allow_mini_apps: boolean;
  allow_message_effects: boolean;
  allow_scheduled_messages: boolean;
  allow_video_avatar: boolean;
  allow_video_notes: boolean;
  allow_dice_games: boolean;
  allow_chat_folders: boolean;
  allow_chat_themes: boolean;
  allow_qr_login: boolean;
  // v4.6.18 (Round 27: +5 -> 64 boolean + 2 policies = 66 keys)
  allow_location_share: boolean;
  allow_contact_share: boolean;
  allow_custom_proxy: boolean;
  allow_cloud_drafts: boolean;
  allow_channel_comments: boolean;
  // v4.6.23 (Round 31; 70 boolean + 2 policies = 72 keys)
  allow_welcome_messages: boolean;
  allow_member_tags: boolean;
  allow_poll_extensions: boolean;
  allow_repeat_scheduled: boolean;
  allow_group_call_comments: boolean;
  allow_ai_tools: boolean;
}

export const DEFAULT_FEATURE_FLAGS: FeatureFlags = {
  allow_send_image: true,
  allow_send_original_image: true,
  allow_send_file: true,
  allow_send_voice: true,
  allow_send_video: true,
  allow_stickers_and_gif: true,
  allow_link_preview: true,
  allow_voice_call: false,
  voice_call_policy: 'admin_to_member',
  anti_recall_mode: 'hide_member_revoke',
  allow_video_call: false,
  allow_screen_share: true,
  allow_typing_indicator: true,
  allow_online_presence: true,
  allow_read_receipts: true,
  allow_reactions: true,
  allow_add_contact: true,
  allow_create_group: true,
  allow_create_channel: true,
  allow_create_poll: true,
  allow_forum_topics: true,
  allow_message_edit: true,
  allow_message_recall: true,
  allow_forward_messages: true,
  allow_auto_delete: true,
  allow_user_register: true,
  global_protect_content: false,
  allow_multi_account: true,
  allow_gif_search: true,
  allow_message_translate: true,
  allow_user_reports: true,
  allow_group_join_requests: true,
  allow_multi_invites: true,
  allow_group_call: false,
  allow_stories: true,
  allow_todo_lists: true,
  allow_quick_replies: true,
  allow_shared_folders: true,
  allow_channel_stats: true,
  allow_stranger_dm: true,
  allow_change_profile: true,
  allow_change_avatar: true,
  allow_change_username: true,
  allow_view_group_members: true,
  allow_group_invite_link: true,
  allow_pin_messages: true,
  allow_clear_history: true,
  allow_saved_messages: true,
  allow_global_search: true,
  allow_media_download: true,
  enable_screenshot_notify: true,
  allow_voice_transcription: false,
  allow_mini_apps: true,
  allow_message_effects: true,
  allow_scheduled_messages: true,
  allow_video_avatar: true,
  allow_video_notes: true,
  allow_dice_games: true,
  allow_chat_folders: true,
  allow_chat_themes: true,
  allow_qr_login: true,
  allow_location_share: false,
  allow_contact_share: false,
  allow_custom_proxy: false,
  allow_cloud_drafts: true,
  allow_channel_comments: true,
  allow_welcome_messages: true,
  allow_member_tags: true,
  allow_poll_extensions: true,
  allow_repeat_scheduled: true,
  allow_group_call_comments: true,
  allow_ai_tools: false,
};

export interface SystemSettings {
  registration_mode: string;
  anti_recall_policy: string;
  anti_recall_mode?: AntiRecallMode;
  broadcast_policy: string;
  voice_call_policy?: VoiceCallPolicy;
  admin_bypass_flags?: boolean;
  enable_screenshot_notify?: boolean;
  invite_greeting_template?: string;
  features?: FeatureFlags;
  translate_api_url?: string;
  translate_api_key?: string;
  translate_api_key_configured?: boolean;
  translate_model?: string;
  ai_api_url?: string;
  ai_api_key?: string;
  ai_api_key_configured?: boolean;
  ai_api_key_clear?: boolean;
  ai_model?: string;
  ai_fallback_to_translate?: boolean;
  ai_daily_limit?: number;
  ai_rpm_limit?: number;
  group_message_retention_days?: number;
  private_message_retention_days?: number;
  story_daily_limit?: number;
  story_max_video_sec?: number;
  story_archive_retention_days?: number;
  story_default_noforwards?: boolean;
  sms_enabled?: boolean;
  sms_gateway_url?: string;
  sms_status_url?: string;
  sms_call_url?: string;
  sms_userid?: string;
  sms_account?: string;
  sms_password?: string;
  sms_password_configured?: boolean;
  sms_template?: string;
  sms_extno?: string;
  login_logo_tgs_url?: string;
  media_cdn_urls?: string[];
  media_cdn_direct_oss_enabled?: boolean;
  direct_oss_upload_enabled?: boolean;
  oss_upload_endpoint?: string;
}

export interface MediaOSSStatusResponse {
  oss_enabled: boolean;
  bucket: string;
  region: string;
  prefix: string;
  total_media: number;
  synced_media: number;
  unsynced_media: number;
  media_cdn_base_url: string;
  media_cdn_urls: string[];
  direct_oss_enabled: boolean;
  direct_oss_upload_enabled?: boolean;
  oss_upload_endpoint?: string;
}

export interface MediaOSSRetryResponse {
  ok: boolean;
  queued: number;
  synced: number;
  remaining: number;
}

export type MiniAppOpenMode = 'inline_webview' | 'fullscreen_webview' | 'external_browser';
export type MiniAppVisibility = 'all' | 'admin_only';
export type MiniAppHostingMode = 'external_url' | 'oss_static';
export type MiniAppRouteMode = 'enterprise_first' | 'cdn_first' | 'proxy_only';

export interface MiniAppPkgHistoryItem {
  version: number;
  url: string;
  sha256: string;
  file_count: number;
  size_bytes: number;
  uploaded_at: string;
  note?: string;
}

export interface AdminMiniApp {
  id: number | string;
  slug: string;
  title: string;
  short_name: string;
  bot_username?: string;
  url: string;
  icon_emoji?: string;
  icon_svg?: string;
  description?: string;
  enabled: boolean;
  show_in_side_menu: boolean;
  show_in_attach_menu: boolean;
  open_mode: MiniAppOpenMode | string;
  visibility: MiniAppVisibility | string;
  sort_order: number;
  use_compat_proxy?: boolean;
  allow_insecure_ssl?: boolean;
  pinned_ssl_sha256?: string;
  hosting_mode?: MiniAppHostingMode | string;
  route_mode?: MiniAppRouteMode | string;
  fallback_url?: string;
  current_pkg_version?: number;
  pkg_history?: MiniAppPkgHistoryItem[];
  ws_relay_enabled?: boolean;
  ws_upstream_url?: string;
  ws_max_conns?: number;
  ws_active_conns?: number;
  monthly_quota_gb?: number;
  used_bytes_month?: number;
  created_at?: string;
  updated_at?: string;
}

export type MiniApp = AdminMiniApp;

export interface UpsertMiniAppPayload {
  slug?: string;
  title: string;
  short_name: string;
  bot_username?: string;
  url: string;
  icon_emoji?: string;
  icon_svg?: string;
  description?: string;
  enabled: boolean;
  show_in_side_menu: boolean;
  show_in_attach_menu: boolean;
  open_mode: MiniAppOpenMode;
  visibility: MiniAppVisibility;
  sort_order: number;
  use_compat_proxy: boolean;
  allow_insecure_ssl: boolean;
  pinned_ssl_sha256?: string;
  hosting_mode?: MiniAppHostingMode;
  route_mode?: MiniAppRouteMode;
  fallback_url?: string;
  ws_relay_enabled?: boolean;
  ws_upstream_url?: string;
  ws_max_conns?: number;
  monthly_quota_gb?: number;
}

export interface UploadMiniAppPackageResponse {
  ok?: boolean;
  item?: AdminMiniApp;
  mini_app?: AdminMiniApp;
  app?: AdminMiniApp;
  version?: number;
  url?: string;
  fallback_url?: string;
  sha256?: string;
  file_count?: number;
  size_bytes?: number;
  pkg?: MiniAppPkgHistoryItem;
  message?: string;
}

export interface RollbackMiniAppPackageResponse {
  ok?: boolean;
  item?: AdminMiniApp;
  mini_app?: AdminMiniApp;
  app?: AdminMiniApp;
  version?: number;
  url?: string;
  fallback_url?: string;
  message?: string;
}

export type HealthStatusLevel = 'healthy' | 'degraded' | 'down' | 'unknown' | string;
export type HealthIssueStatus = 'open' | 'resolved' | 'ignored';
export type HealthIssueSeverity = 'P0' | 'P1' | 'P2' | string;

export interface HealthProbeCheckItem {
  name?: string;
  ok?: boolean;
  status?: HealthStatusLevel;
  latency_ms?: number;
  detail?: string;
  message?: string;
}

export interface HealthProbeRun {
  id?: number | string;
  run_type?: 'protocol' | 'playwright' | string;
  probe_type?: string;
  kind?: string;
  status: HealthStatusLevel;
  ok?: boolean;
  latency_ms?: number;
  duration_ms?: number;
  started_at?: string;
  finished_at?: string;
  created_at?: string;
  timestamp?: string;
  summary?: string;
  error?: string;
  checks?: Record<string, HealthProbeCheckItem | boolean | string> | HealthProbeCheckItem[];
  checks_json?: string;
}

export interface HealthComponentStatus {
  key?: string;
  name?: string;
  label?: string;
  status: HealthStatusLevel;
  ok?: boolean;
  latency_ms?: number;
  detail?: string;
  message?: string;
  checked_at?: string;
}

export interface HealthAlertItem {
  id?: number | string;
  severity?: string;
  category?: string;
  title?: string;
  message?: string;
  detail?: string;
  source?: string;
  created_at?: string;
  timestamp?: string;
  read?: boolean;
}

export interface HealthOverview {
  status: HealthStatusLevel;
  uptime_24h_pct: number;
  open_p0: number;
  open_p1: number;
  open_p2: number;
  total_open_issues: number;
  unread_alerts_count?: number;
  alerts_read_at?: string;
  recent_alerts?: HealthAlertItem[];
  latest_protocol_run?: HealthProbeRun | null;
  latest_playwright_run?: HealthProbeRun | null;
  recent_runs: HealthProbeRun[];
  components: HealthComponentStatus[] | Record<string, HealthComponentStatus | string>;
  updated_at?: string;
}

export type NotificationTargetMode = 'all' | 'keyword' | 'uids';

export interface NotificationRecipient {
  uid: string;
  username?: string;
  nickname?: string;
  phone?: string;
  role?: string;
  status?: string;
  admin_remark?: string;
  matched_remark?: string;
  staff_remarks?: StaffRemark[];
}

export interface NotificationPreviewPayload {
  target_mode: NotificationTargetMode;
  keyword?: string;
  remark_only?: boolean;
  include_member_remarks?: boolean;
  uids?: string[];
  exclude_uids?: string[];
  limit?: number;
}

export interface NotificationPreviewResponse {
  ok?: boolean;
  total: number;
  matched_count: number;
  recipients: NotificationRecipient[];
}

export interface NotificationSendPayload {
  target_mode: NotificationTargetMode;
  keyword?: string;
  remark_only?: boolean;
  include_member_remarks?: boolean;
  uids?: string[];
  exclude_uids?: string[];
  exclude_all?: boolean;
  title: string;
  body: string;
  show_banner?: boolean;
  delivery_mode?: string;
}

export interface NotificationTaskItem {
  id: string;
  admin_uid?: string;
  admin_username?: string;
  target_mode: NotificationTargetMode | string;
  keyword?: string;
  remark_only?: boolean;
  delivery_mode?: string;
  uids?: string[];
  target_uids?: string[];
  recipient_uids?: string[];
  title: string;
  body: string;
  show_banner?: boolean;
  matched_count: number;
  sent_count: number;
  failed_count: number;
  recipient_preview_json?: string;
  created_at: string;
}

export interface NotificationSendResponse {
  ok?: boolean;
  task?: NotificationTaskItem;
  task_id?: string;
  matched_count: number;
  sent_count: number;
  failed_count: number;
  message?: string;
}

export interface PurgeLegacy777000Response {
  ok?: boolean;
  deleted_count?: number;
  purged_count?: number;
  affected_users?: number;
  message?: string;
}

export interface BackfillMediaResponse {
  ok?: boolean;
  scanned?: number;
  processed?: number;
  updated?: number;
  failed?: number;
  skipped?: number;
  message?: string;
}

export interface HealthIssue {
  id: number;
  fingerprint: string;
  severity: HealthIssueSeverity;
  platform: string;
  version?: string;
  app_version?: string;
  category: string;
  message: string;
  sanitized_message?: string;
  stack_sample?: string;
  route_hint?: string;
  suggested_fix?: string;
  root_cause?: string;
  hot_updatable?: boolean;
  can_hot_update?: boolean;
  fix_delivery?: string;
  occurrences: number;
  count?: number;
  status: HealthIssueStatus | string;
  first_seen_at?: string;
  last_seen_at?: string;
  resolved_at?: string | null;
  created_at?: string;
  updated_at?: string;
}

export type AnnouncementChannel = 'service_777000' | 'groups' | 'both';

export interface AnnouncementPayload {
  group_id?: string;
  text: string;
  channel?: AnnouncementChannel;
  delivery_mode?: AnnouncementChannel;
  send_to_service_777000?: boolean;
  send_to_groups?: boolean;
  show_banner?: boolean;
}

export interface AnnouncementResponse {
  ok?: boolean;
  sent_groups?: number;
  sent_users?: number;
  sent_service_users?: number;
}

export interface TranslateTestResponse {
  ok?: boolean;
  engine?: string;
  provider?: string;
  model?: string;
  source_text?: string;
  translated?: string;
  translated_text?: string;
  translation?: string;
  text?: string;
  latency_ms?: number;
  fallback?: boolean;
  fallback_used?: boolean;
  detail?: string;
  warning?: string;
  message?: string;
  error?: string;
}

export interface AITestResponse {
  ok?: boolean;
  provider?: string;
  engine?: string;
  model?: string;
  url?: string;
  reply?: string;
  output?: string;
  text?: string;
  latency_ms?: number;
  fallback?: boolean;
  fallback_used?: boolean;
  fallback_to_translate?: boolean;
  detail?: string;
  warning?: string;
  message?: string;
  error?: string;
}

export interface SmsOverageResponse {
  ok: boolean;
  payinfo?: string;
  overage?: number;
  send_total?: number;
  message?: string;
}

export interface SmsTestResponse {
  ok: boolean;
  task_id?: string;
  remain_point?: number;
  message?: string;
}

export interface SmsLogItem {
  id: string;
  phone_masked: string;
  scene: string;
  status: string;
  task_id?: string;
  remain_point?: number;
  message?: string;
  created_at: string;
}

export interface ModerationReport {
  report_id: string;
  reporter_uid: string;
  reporter_name?: string;
  target_uid?: string;
  target_name?: string;
  channel_id?: string;
  channel_type: number;
  message_id?: string;
  reason: string;
  comment?: string;
  message_snippet?: string;
  status: 'pending' | 'resolved' | 'dismissed' | string;
  resolution?: string;
  resolved_by?: string;
  created_at: string;
  resolved_at?: string;
}

export interface DailyMetric {
  date: string;
  messages: number;
  users: number;
}

export interface DashboardStats {
  total_users: number;
  active_users: number;
  online_users: number;
  online_sessions: number;
  total_groups: number;
  total_channels: number;
  total_messages: number;
  today_messages: number;
  recalled_retained: number;
  total_media_bytes: number;
  sticker_packs: number;
  pending_reports?: number;
  engine_mode: string;
  daily_trend: DailyMetric[];
}

export interface UploadedMediaFile {
  file_id: string;
  file_name: string;
  mime_type: string;
  size_bytes: number;
  url: string;
  preview_url?: string;
  display_url?: string;
  thumb_data_uri?: string;
  width?: number;
  height?: number;
}

export interface StickerItem {
  id?: string;
  emoji: string;
  file_id?: string;
  url?: string;
  media_url?: string;
  format: string;
  file_name?: string;
}

export interface StickerPack {
  pack_id: string;
  id?: string;
  name?: string;
  short_name?: string;
  owner_uid?: string;
  title: string;
  is_public: boolean;
  is_builtin?: boolean;
  builtin?: boolean;
  is_official?: boolean;
  is_custom_emoji?: boolean;
  is_emoji?: boolean;
  count?: number;
  items: StickerItem[];
  stickers?: StickerItem[];
  created_at?: string;
}

export interface UpsertStickerPackPayload {
  pack_id?: string;
  name?: string;
  short_name?: string;
  title: string;
  is_public: boolean;
  is_custom_emoji: boolean;
  items: {
    id?: string;
    emoji: string;
    file_id?: string;
    url: string;
    media_url?: string;
    format: string;
    file_name?: string;
  }[];
}

export interface AppRelease {
  id: number;
  platform: string;
  version_name: string;
  version_code: number;
  download_url: string;
  fallback_url?: string;
  sha256: string;
  changelog: string;
  force_update: boolean;
  published_at: string;
}

export interface AdminAuditLog {
  id: number;
  admin_uid: string;
  admin_username: string;
  actor_nickname?: string;
  actor_username?: string;
  action: string;
  target_type: string;
  target_id: string;
  target_nickname?: string;
  target_username?: string;
  target_name?: string;
  detail: string;
  ip_addr: string;
  created_at: string;
}

export interface AuditRecalledResponse {
  messages: AuditMessage[];
  recalled_messages: AuditMessage[];
  total: number;
  limit: number;
  offset: number;
}

export interface AuditLogsResponse {
  logs: AdminAuditLog[];
  total: number;
  limit: number;
  offset: number;
}

export type AdminStoryStatusFilter = 'all' | 'active' | 'pinned' | 'expired';

export interface AdminStoryItem {
  story_id: string;
  user_uid: string;
  username: string;
  nickname: string;
  avatar_url?: string;
  media_url?: string;
  media_file_id?: string;
  thumb_url?: string;
  poster_url?: string;
  media_type: 'photo' | 'video' | string;
  duration_ms?: number;
  caption?: string;
  privacy?: string;
  is_pinned: boolean;
  noforwards: boolean;
  views_count: number;
  reactions_count: number;
  is_expired: boolean;
  expires_at: string;
  created_at: string;
}

export interface AdminStoriesListResponse {
  stories: AdminStoryItem[];
  total: number;
  limit: number;
  offset: number;
}

export interface BatchCreatedAccount {
  uid: string;
  username: string;
  nickname: string;
  password: string;
  role: string;
}

const STORAGE_KEY = 'fdb_admin_session_v3';

export interface StoredAdminSession {
  apiBase: string;
  token: string;
  user: AdminUser;
  remember?: boolean;
}

export function loadAdminSession(): StoredAdminSession | null {
  try {
    const sessionRaw = sessionStorage.getItem(STORAGE_KEY);
    if (sessionRaw) {
      const parsed = JSON.parse(sessionRaw) as StoredAdminSession;
      return parsed ? { ...parsed, remember: false } : null;
    }
    const localRaw = localStorage.getItem(STORAGE_KEY);
    if (localRaw) {
      const parsed = JSON.parse(localRaw) as StoredAdminSession;
      return parsed ? { ...parsed, remember: true } : null;
    }
    return null;
  } catch {
    return null;
  }
}

export function saveAdminSession(s: StoredAdminSession | null, persist?: boolean): void {
  try {
    if (!s) {
      sessionStorage.removeItem(STORAGE_KEY);
      localStorage.removeItem(STORAGE_KEY);
      return;
    }
    const shouldPersist = persist ?? Boolean(s.remember);
    const payload = JSON.stringify({ ...s, remember: shouldPersist });
    if (shouldPersist) {
      localStorage.setItem(STORAGE_KEY, payload);
      sessionStorage.removeItem(STORAGE_KEY);
    } else {
      sessionStorage.setItem(STORAGE_KEY, payload);
      localStorage.removeItem(STORAGE_KEY);
    }
  } catch {
    // Ignore storage quota / private mode errors
  }
}

export function defaultApiBase(): string {
  const params = new URLSearchParams(window.location.search);
  const fromQuery = params.get('server') || params.get('api');
  if (fromQuery) return fromQuery.replace(/\/+$/, '');
  if (window.location.hostname.endsWith('github.io')) {
    return localStorage.getItem('fdb_admin_last_api') || '';
  }
  return window.location.origin;
}

const DEFAULT_REQUEST_TIMEOUT_MS = 15000;

function safeParseJsonObject(text: string): Record<string, unknown> {
  if (!text) return {};
  try {
    const parsed = JSON.parse(text);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>;
    }
    return { data: parsed };
  } catch {
    return { _non_json: true };
  }
}

function formatHttpError(status: number, data: Record<string, unknown>, fallbackPrefix = '请求失败'): string {
  const errStr = typeof data.error === 'string' ? data.error.trim() : '';
  if (errStr) return errStr;
  if (status === 401) return '管理员会话已失效，请重新登录';
  if (status === 502 || status === 503 || status === 504) {
    return `服务暂时不可用（HTTP ${status}，网关或后端正在重启，请稍后重试）`;
  }
  return `${fallbackPrefix}（HTTP ${status}）`;
}

export class AdminTwoFactorRequiredError extends Error {
  readonly code = 'SESSION_PASSWORD_NEEDED';

  constructor(
    public readonly apiBase: string,
    public readonly pendingToken: string,
    public readonly hint: string,
  ) {
    super('该管理员账号已启用二步验证，请输入云密码');
    this.name = 'AdminTwoFactorRequiredError';
    Object.setPrototypeOf(this, AdminTwoFactorRequiredError.prototype);
  }
}

export class AdminApiError extends Error {
  constructor(
    message: string,
    public readonly status: number,
    public readonly code: string,
  ) {
    super(message);
    this.name = 'AdminApiError';
    Object.setPrototypeOf(this, AdminApiError.prototype);
  }
}

function formatTwoFactorError(status: number, data: Record<string, unknown>): { message: string; code: string } {
  const rawCode =
    (typeof data.code === 'string' && data.code.trim()) ||
    (typeof data.error === 'string' && data.error.trim()) ||
    '';
  const upperCode = rawCode.toUpperCase();
  const serverMsg = typeof data.message === 'string' ? data.message.trim() : '';

  if (upperCode === 'PASSWORD_HASH_INVALID') {
    return {
      code: 'PASSWORD_HASH_INVALID',
      message: serverMsg || '二步验证密码不正确，请重新输入',
    };
  }
  if (upperCode === 'AUTH_TOKEN_EXPIRED' || (status === 401 && !upperCode)) {
    return {
      code: 'AUTH_TOKEN_EXPIRED',
      message: serverMsg || '二步验证会话已过期或已失效，请重新输入账号密码登录',
    };
  }
  if (status === 429 || upperCode === 'FLOOD_WAIT_300' || upperCode.startsWith('FLOOD_WAIT')) {
    const match = upperCode.match(/^FLOOD_WAIT_(\d+)$/);
    let fallbackMsg = '二步验证尝试过于频繁，请 5 分钟后再试';
    if (match) {
      const sec = Number(match[1]);
      if (Number.isFinite(sec) && sec > 0) {
        fallbackMsg =
          sec >= 60
            ? `二步验证尝试过于频繁，请 ${Math.ceil(sec / 60)} 分钟后再试`
            : `二步验证尝试过于频繁，请 ${sec} 秒后再试`;
      }
    }
    return {
      code: upperCode || 'FLOOD_WAIT_300',
      message: serverMsg || fallbackMsg,
    };
  }
  if (status === 500) {
    return {
      code: upperCode || 'INTERNAL',
      message: serverMsg || '服务端校验二步验证状态失败，请稍后重试',
    };
  }
  return {
    code: upperCode || `HTTP_${status}`,
    message: serverMsg || formatHttpError(status, data, '二步验证失败'),
  };
}

export async function copyTextToClipboard(text: string): Promise<boolean> {
  if (!text) return false;
  try {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function' && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fall back to hidden textarea execCommand('copy') on HTTP origins or restricted contexts
  }
  try {
    const textarea = document.createElement('textarea');
    textarea.value = text;
    textarea.setAttribute('readonly', '');
    textarea.style.position = 'fixed';
    textarea.style.top = '-9999px';
    textarea.style.left = '-9999px';
    textarea.style.opacity = '0';
    document.body.appendChild(textarea);
    textarea.focus();
    textarea.select();
    const ok = document.execCommand('copy');
    textarea.remove();
    return ok;
  } catch {
    return false;
  }
}

export function isRawIpEndpoint(rawUrl: string): boolean {
  try {
    const u = new URL(rawUrl);
    const host = u.hostname.replace(/^\[|\]$/g, '');
    return /^\d{1,3}(\.\d{1,3}){3}$/.test(host) || host.includes(':');
  } catch {
    return /\b\d{1,3}(\.\d{1,3}){3}\b/.test(rawUrl);
  }
}

export function formatClusterNodeLabel(rawUrl: string, fallback = '香港生产集群'): {
  label: string;
  masked: boolean;
} {
  const clean = (rawUrl || '').trim();
  if (!clean) return { label: fallback, masked: true };
  if (isRawIpEndpoint(clean) || /^https?:\/\/(localhost|127\.0\.0\.1)/i.test(clean) || /^wss?:\/\/(localhost|127\.0\.0\.1)/i.test(clean)) {
    return { label: fallback, masked: true };
  }
  try {
    const u = new URL(clean);
    return { label: `${fallback} (${u.host})`, masked: false };
  } catch {
    return { label: fallback, masked: true };
  }
}

export class AdminApiClient {
  private unauthorizedTriggered = false;

  constructor(
    public apiBase: string,
    public token: string,
    private onUnauthorized?: () => void,
  ) {}

  private url(path: string): string {
    const base = this.apiBase.replace(/\/+$/, '');
    return `${base}${path}`;
  }

  private handleRefreshHeader(res: Response): void {
    const refreshed = res.headers.get('X-Fdb-Refresh-Token');
    if (refreshed && refreshed.trim() && refreshed.trim() !== this.token) {
      this.token = refreshed.trim();
      const stored = loadAdminSession();
      if (stored) {
        saveAdminSession({ ...stored, token: this.token });
      }
    }
  }

  private triggerUnauthorized(): void {
    if (this.unauthorizedTriggered) return;
    this.unauthorizedTriggered = true;
    saveAdminSession(null);
    this.onUnauthorized?.();
  }

  private async fetchWithTimeout(
    input: string,
    init: RequestInit,
    timeoutMs = DEFAULT_REQUEST_TIMEOUT_MS,
  ): Promise<Response> {
    const controller = new AbortController();
    const timer = window.setTimeout(() => controller.abort(), timeoutMs);
    try {
      return await fetch(input, { ...init, signal: controller.signal });
    } catch (err) {
      if (err instanceof DOMException && err.name === 'AbortError') {
        throw new Error(`请求超时（${Math.round(timeoutMs / 1000)}s），请检查网络连接或服务端节点状态`);
      }
      throw err instanceof Error ? err : new Error('网络请求失败，请检查网络连接');
    } finally {
      window.clearTimeout(timer);
    }
  }

  async req<T = Record<string, unknown>>(
    method: string,
    path: string,
    body?: unknown,
    timeoutMs = DEFAULT_REQUEST_TIMEOUT_MS,
  ): Promise<T> {
    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (this.token) headers.Authorization = `Bearer ${this.token}`;
    const res = await this.fetchWithTimeout(
      this.url(path),
      {
        method,
        headers,
        body: body !== undefined ? JSON.stringify(body) : undefined,
      },
      timeoutMs,
    );
    this.handleRefreshHeader(res);
    const text = await res.text();
    const data = safeParseJsonObject(text);
    if (res.status === 401) {
      this.triggerUnauthorized();
      throw new Error(formatHttpError(401, data));
    }
    if (!res.ok) {
      throw new Error(formatHttpError(res.status, data));
    }
    if (data._non_json) {
      throw new Error('服务端返回了非 JSON 响应，请检查反向代理或节点状态');
    }
    return data as T;
  }

  post<T = Record<string, unknown>>(path: string, body?: unknown, timeoutMs = DEFAULT_REQUEST_TIMEOUT_MS): Promise<T> {
    return this.req<T>('POST', path, body ?? {}, timeoutMs);
  }

  async logout(): Promise<void> {
    if (!this.token) return;
    try {
      await this.fetchWithTimeout(
        this.url('/api/v1/auth/logout'),
        {
          method: 'POST',
          keepalive: true,
          headers: {
            Authorization: `Bearer ${this.token}`,
            'Content-Type': 'application/json',
          },
          body: '{}',
        },
        3000,
      );
    } catch {
      // Best-effort server session revocation; never block local logout
    }
  }

  private static finalizeLoginSession(cleanBase: string, data: Record<string, unknown>): StoredAdminSession {
    const user = data.user as AdminUser | undefined;
    const token = typeof data.token === 'string' ? data.token : '';
    if (!user || !token) {
      throw new Error('登录响应格式异常，请确认服务端地址是否正确');
    }
    if (user.role !== 'super_admin' && user.role !== 'admin') {
      throw new AdminApiError('该账号为普通成员，无权登录独立管理员后台', 403, 'ADMIN_ROLE_REQUIRED');
    }
    try {
      localStorage.setItem('fdb_admin_last_api', cleanBase);
    } catch {
      // Ignore storage quota / private mode errors
    }
    return { apiBase: cleanBase, token, user };
  }

  static async login(apiBase: string, username: string, password: string): Promise<StoredAdminSession> {
    const cleanBase = apiBase.replace(/\/+$/, '');
    const controller = new AbortController();
    const timer = window.setTimeout(() => controller.abort(), DEFAULT_REQUEST_TIMEOUT_MS);
    let res: Response;
    try {
      res = await fetch(`${cleanBase}/api/v1/auth/login`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        signal: controller.signal,
        body: JSON.stringify({
          username,
          password,
          device_name: '发电报独立管理后台',
          platform: 'admin_web',
        }),
      });
    } catch (err) {
      if (err instanceof DOMException && err.name === 'AbortError') {
        throw new Error('登录请求超时（15s），请确认节点地址可达');
      }
      throw err instanceof Error ? err : new Error('无法连接到管理服务端');
    } finally {
      window.clearTimeout(timer);
    }
    const text = await res.text();
    const data = safeParseJsonObject(text);
    if (
      res.status === 401 &&
      (data.code === 'SESSION_PASSWORD_NEEDED' ||
        data.error === 'SESSION_PASSWORD_NEEDED' ||
        data.two_fa_required === true)
    ) {
      throw new AdminTwoFactorRequiredError(
        cleanBase,
        String(data.pending_token || ''),
        String(data.hint || ''),
      );
    }
    if (!res.ok) throw new Error(formatHttpError(res.status, data, '登录失败'));
    return AdminApiClient.finalizeLoginSession(cleanBase, data);
  }

  static async verify2FA(
    apiBase: string,
    pendingToken: string,
    password: string,
  ): Promise<StoredAdminSession> {
    const cleanBase = apiBase.replace(/\/+$/, '');
    if (!pendingToken.trim()) {
      throw new AdminApiError(
        '二步验证会话已过期或已失效，请重新输入账号密码登录',
        401,
        'AUTH_TOKEN_EXPIRED',
      );
    }
    const controller = new AbortController();
    const timer = window.setTimeout(() => controller.abort(), DEFAULT_REQUEST_TIMEOUT_MS);
    let res: Response;
    try {
      res = await fetch(`${cleanBase}/api/v1/auth/2fa/verify`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        signal: controller.signal,
        body: JSON.stringify({
          pending_token: pendingToken,
          password,
        }),
      });
    } catch (err) {
      if (err instanceof DOMException && err.name === 'AbortError') {
        throw new Error('二步验证请求超时（15s），请确认节点地址可达');
      }
      throw err instanceof Error ? err : new Error('无法连接到管理服务端');
    } finally {
      window.clearTimeout(timer);
    }
    const text = await res.text();
    const data = safeParseJsonObject(text);
    if (!res.ok) {
      const mapped = formatTwoFactorError(res.status, data);
      throw new AdminApiError(mapped.message, res.status, mapped.code);
    }
    if (data._non_json) {
      throw new Error('服务端返回了非 JSON 响应，请检查反向代理或节点状态');
    }
    return AdminApiClient.finalizeLoginSession(cleanBase, data);
  }

  getDashboard() {
    return this.req<{ stats: DashboardStats; settings: SystemSettings; cluster_id: string; ws_url: string }>(
      'GET',
      '/api/v1/admin/dashboard',
    );
  }

  listUsers(q = '', limit = 200) {
    return this.req<{ users: AdminUser[] }>(
      'GET',
      `/api/v1/admin/users?q=${encodeURIComponent(q)}&limit=${encodeURIComponent(String(limit))}`,
    );
  }

  private crmQuery(filter: CRMFilter): URLSearchParams {
    const params = new URLSearchParams();
    if (filter.q.trim()) params.set('q', filter.q.trim());
    if (filter.role) params.set('role', filter.role);
    if (filter.status) params.set('status', filter.status);
    if (filter.remark_only) params.set('remark_only', 'true');
    if (filter.include_member_remarks) params.set('include_member_remarks', 'true');
    return params;
  }

  async searchUsersCRM(filter: CRMFilter, page = 1, pageSize = 50): Promise<CRMListResponse> {
    const params = this.crmQuery(filter);
    params.set('page', String(page));
    params.set('page_size', String(pageSize));
    params.set('limit', String(pageSize));
    const res = await this.req<Partial<CRMListResponse>>('GET', `/api/v1/admin/users?${params.toString()}`);
    const users = res.users || [];
    return {
      users,
      total: typeof res.total === 'number' ? res.total : users.length,
      page: res.page || page,
      page_size: res.page_size || pageSize,
    };
  }

  /** Downloads the CRM export as a file (auth header is sent, so a plain link cannot be used). */
  async exportUsers(format: 'csv' | 'xlsx', filter: CRMFilter, uids?: string[]): Promise<{ fileName: string; size: number }> {
    const params = this.crmQuery(filter);
    params.set('format', format);
    if (uids && uids.length) params.set('uids', uids.join(','));
    const headers: Record<string, string> = {};
    if (this.token) headers.Authorization = `Bearer ${this.token}`;
    const res = await this.fetchWithTimeout(
      this.url(`/api/v1/admin/users/export?${params.toString()}`),
      { headers },
      60_000,
    );
    this.handleRefreshHeader(res);
    if (res.status === 401) {
      this.triggerUnauthorized();
      throw new Error('管理员会话已失效，请重新登录');
    }
    if (!res.ok) {
      let msg = `导出失败（${res.status}）`;
      try {
        const data = await res.json();
        if (data?.error) msg = data.error;
      } catch {
        // keep default message
      }
      throw new Error(msg);
    }
    const blob = await res.blob();
    const disposition = res.headers.get('Content-Disposition') || '';
    let fileName = '';
    const utf8Match = disposition.match(/filename\*=UTF-8''([^;]+)/i);
    const plainMatch = disposition.match(/filename="?([^";]+)"?/i);
    if (utf8Match) fileName = decodeURIComponent(utf8Match[1]);
    else if (plainMatch) fileName = plainMatch[1];
    if (!fileName) {
      const d = new Date();
      const stamp = `${d.getFullYear()}${String(d.getMonth() + 1).padStart(2, '0')}${String(d.getDate()).padStart(2, '0')}`;
      fileName = `用户名单_${stamp}.${format}`;
    }
    const href = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = href;
    a.download = fileName;
    document.body.appendChild(a);
    a.click();
    a.remove();
    window.setTimeout(() => URL.revokeObjectURL(href), 4000);
    return { fileName, size: blob.size };
  }

  batchUsers(payload: BatchRequest) {
    return this.req<BatchResult>('POST', '/api/v1/admin/users/batch', payload);
  }

  createUser(payload: {
    username: string;
    nickname: string;
    password: string;
    role: string;
    phone?: string;
    bio?: string;
    bind_admin_uid?: string;
    join_group_id?: string;
    username_locked?: boolean;
  }) {
    return this.req<{ user: AdminUser; initial_password?: string; personal_invite_code?: string }>(
      'POST',
      '/api/v1/admin/users',
      payload,
    );
  }

  deleteUser(uid: string) {
    return this.req<{ ok: boolean }>('DELETE', `/api/v1/admin/users/${encodeURIComponent(uid)}`);
  }

  batchTestUsers(payload: {
    count: number;
    prefix: string;
    password?: string;
    make_mutual_friends: boolean;
    create_shared_group: boolean;
    group_name?: string;
  }) {
    return this.req<{ accounts: BatchCreatedAccount[]; shared_group?: AdminGroup; ws_url: string }>(
      'POST',
      '/api/v1/admin/users/batch-test',
      payload,
    );
  }

  updateUser(uid: string, payload: Record<string, unknown>) {
    return this.req<{ user: AdminUser }>('PATCH', `/api/v1/admin/users/${encodeURIComponent(uid)}`, payload);
  }

  kickUser(uid: string) {
    return this.req<{ kicked_sessions: number }>('POST', `/api/v1/admin/users/${encodeURIComponent(uid)}/kick`);
  }

  listGroups(q = '') {
    return this.req<{ groups: AdminGroup[] }>('GET', `/api/v1/admin/groups?q=${encodeURIComponent(q)}`);
  }

  updateGroup(groupId: string, payload: UpdateGroupPayload) {
    return this.req<{ group: AdminGroup }>('PATCH', `/api/v1/admin/groups/${encodeURIComponent(groupId)}`, payload);
  }

  deleteGroup(groupId: string) {
    return this.req('DELETE', `/api/v1/admin/groups/${encodeURIComponent(groupId)}`);
  }

  sendAnnouncement(payload: AnnouncementPayload) {
    return this.req<AnnouncementResponse>('POST', '/api/v1/admin/announcements', payload);
  }

  async listRecalledAudit(
    params: number | { limit?: number; offset?: number; q?: string; channel_id?: string } = 30,
  ): Promise<AuditRecalledResponse> {
    const opts = typeof params === 'number' ? { limit: params } : params;
    const limit = opts.limit ?? 30;
    const offset = opts.offset ?? 0;
    const qs = new URLSearchParams();
    qs.set('limit', String(limit));
    qs.set('offset', String(offset));
    if (opts.q && opts.q.trim()) qs.set('q', opts.q.trim());
    if (opts.channel_id && opts.channel_id.trim()) qs.set('channel_id', opts.channel_id.trim());
    const res = await this.req<{
      recalled_messages?: AuditMessage[];
      messages?: AuditMessage[];
      total?: number;
      limit?: number;
      offset?: number;
    }>('GET', `/api/v1/admin/audit/recalled?${qs.toString()}`);
    const list = res.messages || res.recalled_messages || [];
    return {
      messages: list,
      recalled_messages: list,
      total: typeof res.total === 'number' ? res.total : list.length,
      limit: typeof res.limit === 'number' ? res.limit : limit,
      offset: typeof res.offset === 'number' ? res.offset : offset,
    };
  }

  async searchMessages(
    q = '',
    fromUid = '',
    limit = 30,
    offset = 0,
  ): Promise<{ messages: AuditMessage[]; total: number; limit: number; offset: number }> {
    const qs = new URLSearchParams();
    if (q.trim()) qs.set('q', q.trim());
    if (fromUid.trim()) qs.set('from_uid', fromUid.trim());
    qs.set('limit', String(limit));
    qs.set('offset', String(offset));
    const res = await this.req<{
      messages?: AuditMessage[];
      total?: number;
      limit?: number;
      offset?: number;
    }>('GET', `/api/v1/admin/messages/search?${qs.toString()}`);
    const list = res.messages || [];
    const resolvedOffset = typeof res.offset === 'number' ? res.offset : offset;
    return {
      messages: list,
      total: typeof res.total === 'number' ? res.total : resolvedOffset + list.length,
      limit: typeof res.limit === 'number' ? res.limit : limit,
      offset: resolvedOffset,
    };
  }

  listInvites() {
    return this.req<{ invites: InviteCode[] }>('GET', '/api/v1/admin/invites');
  }

  createInvite(maxUses: number, ownerUid?: string, code?: string) {
    return this.req<{ invite: InviteCode }>('POST', '/api/v1/admin/invites', {
      max_uses: maxUses,
      owner_uid: ownerUid || undefined,
      code: code || undefined,
    });
  }

  toggleInvite(code: string, enabled: boolean) {
    return this.req('PATCH', `/api/v1/admin/invites/${encodeURIComponent(code)}`, { enabled });
  }

  getSettings() {
    return this.req<{ settings: SystemSettings }>('GET', '/api/v1/admin/settings');
  }

  updateSettings(settings: Partial<Omit<SystemSettings, 'features'>> & { features?: Partial<FeatureFlags> }) {
    return this.req<{ settings: SystemSettings }>('PATCH', '/api/v1/admin/settings', settings);
  }

  getMediaOSSStatus() {
    return this.req<MediaOSSStatusResponse>('GET', '/api/v1/admin/media/oss-status');
  }

  retryMediaOSSSync(limit = 100) {
    return this.req<MediaOSSRetryResponse>('POST', '/api/v1/admin/media/oss-retry', { limit });
  }

  testTranslateEngine(payload: {
    text?: string;
    target_lang?: string;
    translate_api_url?: string;
    translate_api_key?: string;
    translate_model?: string;
  }) {
    return this.req<TranslateTestResponse>('POST', '/api/v1/admin/translate/test', payload);
  }

  testAIEngine(payload: {
    ai_api_url?: string;
    ai_api_key?: string;
    ai_model?: string;
    ai_fallback_to_translate?: boolean;
  }) {
    return this.req<AITestResponse>('POST', '/api/v1/admin/ai/test', payload);
  }

  getSmsOverage() {
    return this.req<SmsOverageResponse>('GET', '/api/v1/admin/sms/overage');
  }

  sendTestSms(phone: string) {
    return this.req<SmsTestResponse>('POST', '/api/v1/admin/sms/test', { phone });
  }

  listSmsLogs() {
    return this.req<{ logs: SmsLogItem[] }>('GET', '/api/v1/admin/sms/logs');
  }

  /**
   * Resolves a media/asset path or file ID to a clean URL WITHOUT any query token.
   * Protected /api/v1/media/* URLs must be fetched via Authorization: Bearer header
   * (see AuthorizedMedia component and fetchAuthorizedBlob).
   */
  resolveAssetUrl(rawUrl?: string): string {
    const trimmed = (rawUrl || '').trim();
    if (!trimmed) return '';
    if (trimmed.startsWith('blob:') || trimmed.startsWith('data:')) return trimmed;
    let resolved = trimmed;
    if (trimmed.startsWith('/')) {
      resolved = this.url(trimmed);
    } else if (!/^https?:\/\//i.test(trimmed)) {
      resolved = this.url(`/api/v1/media/${encodeURIComponent(trimmed)}`);
    }
    try {
      const parsed = new URL(resolved, window.location.origin);
      if (parsed.searchParams.has('token')) {
        parsed.searchParams.delete('token');
      }
      return parsed.toString();
    } catch {
      return resolved;
    }
  }

  private isPresignedUrlExpired(parsed: URL, leewaySec = 60): boolean {
    const rawExp = parsed.searchParams.get('exp') || parsed.searchParams.get('Expires');
    if (!rawExp) return false;
    const exp = Number(rawExp);
    if (!Number.isFinite(exp) || exp <= 0) return true;
    return exp <= Math.floor(Date.now() / 1000) + leewaySec;
  }

  private isProtectedApiMediaPath(pathname: string): boolean {
    return pathname.startsWith('/api/v1/media/') || pathname.startsWith('/api/v1/admin/');
  }

  private toAuthenticatedApiMediaUrl(rawUrl: string): string | null {
    try {
      const parsed = new URL(rawUrl, window.location.origin);
      if (!this.isProtectedApiMediaPath(parsed.pathname)) return null;
      const apiOriginUrl = this.apiBase
        ? new URL(this.apiBase, window.location.origin)
        : new URL(window.location.origin);
      parsed.protocol = apiOriginUrl.protocol;
      parsed.host = apiOriginUrl.host;
      parsed.searchParams.delete('sig');
      parsed.searchParams.delete('exp');
      parsed.searchParams.delete('Expires');
      parsed.searchParams.delete('OSSAccessKeyId');
      parsed.searchParams.delete('Signature');
      parsed.searchParams.delete('token');
      return parsed.toString();
    } catch {
      return null;
    }
  }

  /**
   * Returns true if the resolved URL points to a JWT-protected media endpoint
   * (including expired presigned URLs or CDN-hosted /api/v1/media/* URLs)
   * that should be fetched with an Authorization: Bearer header instead of a direct img/video src.
   */
  requiresBearerAuth(rawUrl?: string): boolean {
    const resolved = this.resolveAssetUrl(rawUrl);
    if (!resolved || resolved.startsWith('blob:') || resolved.startsWith('data:')) return false;
    try {
      const parsed = new URL(resolved, window.location.origin);
      if (!this.isProtectedApiMediaPath(parsed.pathname)) {
        return false;
      }
      const hasSig = parsed.searchParams.has('sig') || parsed.searchParams.has('Signature');
      if (hasSig) {
        if (this.isPresignedUrlExpired(parsed, 60)) {
          return true;
        }
        return false;
      }
      return true;
    } catch {
      return resolved.includes('/api/v1/media/');
    }
  }

  /**
   * Fetches protected media bytes via Authorization: Bearer header and returns the Blob.
   * Strips expired presigned query parameters and rewrites CDN hostnames to the authenticated API origin.
   */
  async fetchAuthorizedBlob(
    rawUrl: string,
    signal?: AbortSignal,
  ): Promise<{ blob: Blob; contentType: string; fileName?: string }> {
    const resolved = this.resolveAssetUrl(rawUrl);
    if (!resolved) {
      throw new Error('媒体地址为空');
    }

    let fetchTarget = resolved;
    let useBearer = false;
    let bearerFallbackTarget: string | null = null;
    try {
      const parsed = new URL(resolved, window.location.origin);
      if (this.isProtectedApiMediaPath(parsed.pathname)) {
        bearerFallbackTarget = this.toAuthenticatedApiMediaUrl(resolved);
        const hasSig = parsed.searchParams.has('sig') || parsed.searchParams.has('Signature');
        const sigExpired = hasSig && this.isPresignedUrlExpired(parsed, 60);
        const apiOrigin = this.apiBase
          ? new URL(this.apiBase, window.location.origin).origin
          : window.location.origin;
        const isCdnOrForeignHost = parsed.origin !== apiOrigin && parsed.origin !== window.location.origin;
        if (!hasSig || sigExpired || isCdnOrForeignHost) {
          if (bearerFallbackTarget) {
            fetchTarget = bearerFallbackTarget;
          }
          useBearer = true;
        }
      }
    } catch {
      useBearer = this.requiresBearerAuth(resolved);
    }

    const doFetch = async (target: string, withBearer: boolean) => {
      const headers: Record<string, string> = {};
      if (withBearer && this.token) {
        headers.Authorization = `Bearer ${this.token}`;
      }
      return fetch(target, { method: 'GET', headers, signal });
    };

    let res = await doFetch(fetchTarget, useBearer);
    if ((res.status === 401 || res.status === 403) && !useBearer && bearerFallbackTarget) {
      res = await doFetch(bearerFallbackTarget, true);
      useBearer = true;
    }

    this.handleRefreshHeader(res);
    if (res.status === 401) {
      this.triggerUnauthorized();
      throw new Error('管理员会话已失效，请重新登录');
    }
    if (!res.ok) {
      throw new Error(`媒体加载失败（HTTP ${res.status}）`);
    }
    const blob = await res.blob();
    const contentType = res.headers.get('Content-Type') || blob.type || '';
    const disposition = res.headers.get('Content-Disposition') || '';
    let fileName: string | undefined;
    const utf8Match = disposition.match(/filename\*=UTF-8''([^;]+)/i);
    const plainMatch = disposition.match(/filename="?([^";]+)"?/i);
    if (utf8Match) fileName = decodeURIComponent(utf8Match[1]);
    else if (plainMatch) fileName = plainMatch[1];
    return { blob, contentType, fileName };
  }

  /**
   * Downloads a protected media asset via Bearer auth into a temporary Blob URL and revokes it cleanly.
   */
  async downloadAuthorizedMedia(rawUrl: string, fallbackFileName = 'media'): Promise<void> {
    const { blob, fileName } = await this.fetchAuthorizedBlob(rawUrl);
    const href = URL.createObjectURL(blob);
    try {
      const a = document.createElement('a');
      a.href = href;
      a.download = fileName || fallbackFileName;
      document.body.appendChild(a);
      a.click();
      a.remove();
    } finally {
      window.setTimeout(() => URL.revokeObjectURL(href), 4000);
    }
  }

  async uploadMedia(file: File, kind = 'sticker'): Promise<UploadedMediaFile> {
    const form = new FormData();
    form.append('file', file);
    form.append('kind', kind);
    const headers: Record<string, string> = {};
    if (this.token) headers.Authorization = `Bearer ${this.token}`;
    const res = await this.fetchWithTimeout(
      this.url('/api/v1/media/upload'),
      {
        method: 'POST',
        headers,
        body: form,
      },
      60000,
    );
    this.handleRefreshHeader(res);
    const text = await res.text();
    const data = safeParseJsonObject(text);
    if (res.status === 401) {
      this.triggerUnauthorized();
      throw new Error(formatHttpError(401, data, '上传失败'));
    }
    if (!res.ok) {
      throw new Error(formatHttpError(res.status, data, '上传失败'));
    }
    const uploaded = (data.file || data) as UploadedMediaFile;
    if (!uploaded || (!uploaded.file_id && !uploaded.url)) {
      throw new Error('媒体上传响应缺少文件信息');
    }
    return uploaded;
  }

  private normalizeStickerPack(raw: Partial<StickerPack>, forceBuiltin = false): StickerPack {
    const rawItems = Array.isArray(raw.items)
      ? raw.items
      : Array.isArray(raw.stickers)
        ? raw.stickers
        : [];
    const items: StickerItem[] = rawItems.map((it, idx) => ({
      id: it.id !== undefined ? String(it.id) : it.file_id || `item_${idx + 1}`,
      emoji: it.emoji || '✨',
      file_id: it.file_id,
      url: it.url || it.media_url || '',
      media_url: it.media_url || it.url || '',
      format: (it.format || '').toLowerCase(),
      file_name: it.file_name,
    }));
    const packId = String(raw.pack_id || raw.id || raw.name || raw.short_name || '');
    const inferredBuiltin =
      forceBuiltin ||
      Boolean(raw.is_builtin || raw.builtin || raw.is_official) ||
      /^90\d{2}$/.test(packId) ||
      items.some((it) => String(it.url || it.media_url || '').includes('/stickers/builtin/'));
    return {
      pack_id: packId,
      id: raw.id !== undefined ? String(raw.id) : packId,
      name: raw.name || raw.short_name || '',
      short_name: raw.short_name || raw.name || '',
      owner_uid: raw.owner_uid || '',
      title: raw.title || raw.name || raw.short_name || packId || '未命名贴纸包',
      is_public: raw.is_public !== undefined ? Boolean(raw.is_public) : true,
      is_builtin: inferredBuiltin,
      is_custom_emoji: Boolean(raw.is_custom_emoji || raw.is_emoji),
      count: Math.max(typeof raw.count === 'number' ? raw.count : 0, items.length),
      items,
      created_at: raw.created_at,
    };
  }

  async listStickers(): Promise<{ packs: StickerPack[] }> {
    const adminRes = await this.req<{ packs?: StickerPack[]; builtin_packs?: StickerPack[] }>(
      'GET',
      '/api/v1/admin/stickers',
    );
    const combined: StickerPack[] = [];
    const seen = new Set<string>();
    const pushPack = (raw: StickerPack, forceBuiltin = false) => {
      const normalized = this.normalizeStickerPack(raw, forceBuiltin);
      const dedupeKey = normalized.pack_id || normalized.name || normalized.title;
      if (!dedupeKey || seen.has(dedupeKey)) return;
      seen.add(dedupeKey);
      combined.push(normalized);
    };

    for (const bp of adminRes.builtin_packs || []) {
      pushPack(bp, true);
    }
    for (const p of adminRes.packs || []) {
      pushPack(p, false);
    }

    // Merge any official built-in packs exposed on /api/v1/stickers/packs (e.g. custom emoji or extra packs)
    try {
      const pubRes = await this.req<{ packs?: StickerPack[] }>('GET', '/api/v1/stickers/packs');
      for (const p of pubRes.packs || []) {
        const normalized = this.normalizeStickerPack(p, false);
        if (normalized.is_builtin) {
          pushPack(p, true);
        }
      }
    } catch {
      // Silently ignore if public packs endpoint is unavailable
    }

    return { packs: combined };
  }

  upsertStickerPack(pack: UpsertStickerPackPayload) {
    return this.req<{ pack: StickerPack }>('POST', '/api/v1/admin/stickers', pack);
  }

  deleteStickerPack(packId: string) {
    return this.req('DELETE', `/api/v1/admin/stickers/${encodeURIComponent(packId)}`);
  }

  listReleases() {
    return this.req<{ releases: AppRelease[] }>('GET', '/api/v1/admin/releases');
  }

  createRelease(payload: Partial<AppRelease>) {
    return this.req<{ release: AppRelease }>('POST', '/api/v1/admin/releases', payload);
  }

  getClusterRoutes() {
    return this.req<Record<string, unknown>>('GET', '/api/v1/cluster/routes');
  }

  async listAuditLogs(
    params: number | { limit?: number; offset?: number; q?: string; action?: string } = 30,
  ): Promise<AuditLogsResponse> {
    const opts = typeof params === 'number' ? { limit: params } : params;
    const limit = opts.limit ?? 30;
    const offset = opts.offset ?? 0;
    const qs = new URLSearchParams();
    qs.set('limit', String(limit));
    qs.set('offset', String(offset));
    if (opts.q && opts.q.trim()) qs.set('q', opts.q.trim());
    if (opts.action && opts.action.trim()) qs.set('action', opts.action.trim());
    const res = await this.req<{
      logs?: AdminAuditLog[];
      total?: number;
      limit?: number;
      offset?: number;
    }>('GET', `/api/v1/admin/audit/logs?${qs.toString()}`);
    const list = res.logs || [];
    return {
      logs: list,
      total: typeof res.total === 'number' ? res.total : list.length,
      limit: typeof res.limit === 'number' ? res.limit : limit,
      offset: typeof res.offset === 'number' ? res.offset : offset,
    };
  }

  async listAdminStories(params?: {
    q?: string;
    status?: AdminStoryStatusFilter;
    limit?: number;
    offset?: number;
  }): Promise<AdminStoriesListResponse> {
    const limit = params?.limit ?? 50;
    const offset = params?.offset ?? 0;
    const qs = new URLSearchParams();
    if (params?.q && params.q.trim()) qs.set('q', params.q.trim());
    qs.set('status', params?.status || 'all');
    qs.set('limit', String(limit));
    qs.set('offset', String(offset));
    const res = await this.req<{
      stories?: AdminStoryItem[];
      items?: AdminStoryItem[];
      total?: number;
      limit?: number;
      offset?: number;
    }>('GET', `/api/v1/admin/stories?${qs.toString()}`);
    const list = Array.isArray(res.stories)
      ? res.stories
      : Array.isArray(res.items)
        ? res.items
        : [];
    return {
      stories: list,
      total: typeof res.total === 'number' ? res.total : list.length,
      limit: typeof res.limit === 'number' ? res.limit : limit,
      offset: typeof res.offset === 'number' ? res.offset : offset,
    };
  }

  deleteAdminStory(storyId: string) {
    return this.req<{ deleted: boolean; story_id: string }>(
      'DELETE',
      `/api/v1/admin/stories/${encodeURIComponent(storyId)}`,
    );
  }

  listReports(status = 'pending') {
    return this.req<{ reports: ModerationReport[] }>(
      'GET',
      `/api/v1/admin/reports?status=${encodeURIComponent(status)}`,
    );
  }

  resolveReport(
    reportId: string,
    action: 'dismiss' | 'delete_message' | 'ban_user' | 'delete_and_ban',
    reason = '',
  ) {
    return this.req<{ report: ModerationReport }>(
      'POST',
      `/api/v1/admin/reports/${encodeURIComponent(reportId)}/resolve`,
      { action, reason },
    );
  }

  async listMiniApps(): Promise<{ items: AdminMiniApp[] }> {
    const res = await this.req<{ items?: AdminMiniApp[]; mini_apps?: AdminMiniApp[]; apps?: AdminMiniApp[] }>(
      'GET',
      '/api/v1/admin/mini-apps',
    );
    const items = Array.isArray(res.items)
      ? res.items
      : Array.isArray(res.mini_apps)
        ? res.mini_apps
        : Array.isArray(res.apps)
          ? res.apps
          : [];
    return { items };
  }

  createMiniApp(payload: UpsertMiniAppPayload) {
    return this.req<{ item?: AdminMiniApp; mini_app?: AdminMiniApp }>(
      'POST',
      '/api/v1/admin/mini-apps',
      payload,
    );
  }

  updateMiniApp(id: number | string, payload: Partial<UpsertMiniAppPayload>) {
    return this.req<{ item?: AdminMiniApp; mini_app?: AdminMiniApp }>(
      'PATCH',
      `/api/v1/admin/mini-apps/${encodeURIComponent(String(id))}`,
      payload,
    );
  }

  deleteMiniApp(id: number | string) {
    return this.req<{ ok?: boolean }>(
      'DELETE',
      `/api/v1/admin/mini-apps/${encodeURIComponent(String(id))}`,
    );
  }

  uploadMiniAppPackage(
    id: number | string,
    file: File,
    note?: string,
    onProgress?: (pct: number) => void,
    timeoutMs = 180_000,
  ): Promise<UploadMiniAppPackageResponse> {
    const form = new FormData();
    form.append('file', file);
    if (note && note.trim()) {
      form.append('note', note.trim());
    }
    const targetUrl = this.url(`/api/v1/admin/mini-apps/${encodeURIComponent(String(id))}/upload-package`);
    return new Promise((resolve, reject) => {
      const controller = typeof AbortController !== 'undefined' ? new AbortController() : undefined;
      const xhr = new XMLHttpRequest();
      let stallTimer: number | undefined;
      const clearTimer = () => {
        if (stallTimer !== undefined) {
          window.clearTimeout(stallTimer);
          stallTimer = undefined;
        }
      };
      const armTimer = () => {
        clearTimer();
        stallTimer = window.setTimeout(() => {
          controller?.abort();
          xhr.abort();
        }, timeoutMs);
      };
      if (controller) {
        controller.signal.addEventListener('abort', () => {
          try {
            xhr.abort();
          } catch {
            // ignore
          }
        });
      }
      xhr.open('POST', targetUrl, true);
      if (this.token) {
        xhr.setRequestHeader('Authorization', `Bearer ${this.token}`);
      }
      armTimer();
      xhr.upload.onprogress = (ev) => {
        armTimer();
        if (ev.lengthComputable && onProgress) {
          onProgress(Math.min(99, Math.round((ev.loaded / ev.total) * 100)));
        }
      };
      xhr.onload = () => {
        clearTimer();
        if (xhr.status === 401) {
          this.triggerUnauthorized();
          reject(new Error('管理员会话已失效，请重新登录'));
          return;
        }
        if (onProgress) onProgress(100);
        let data: UploadMiniAppPackageResponse & { error?: string } = {};
        try {
          data = xhr.responseText ? JSON.parse(xhr.responseText) : {};
        } catch {
          data = {};
        }
        if (xhr.status < 200 || xhr.status >= 300) {
          reject(new Error(data.error || `静态包上传失败 (HTTP ${xhr.status})`));
          return;
        }
        resolve(data);
      };
      xhr.onerror = () => {
        clearTimer();
        reject(new Error('静态包上传网络中断，请稍后重试'));
      };
      xhr.onabort = () => {
        clearTimer();
        reject(new Error(`静态包上传超时（${Math.round(timeoutMs / 1000)}s），请检查网络后重试`));
      };
      xhr.send(form);
    });
  }

  rollbackMiniAppPackage(id: number | string, version: number) {
    return this.req<RollbackMiniAppPackageResponse>(
      'POST',
      `/api/v1/admin/mini-apps/${encodeURIComponent(String(id))}/rollback`,
      { version },
    );
  }

  getHealthOverview() {
    return this.req<HealthOverview>('GET', '/api/v1/admin/health/overview');
  }

  markHealthAlertsRead() {
    return this.req<{ ok?: boolean; marked?: number; read_at?: string; unread_alerts_count?: number }>(
      'POST',
      '/api/v1/admin/health/mark-read',
      {},
    );
  }

  async listHealthIssues(params?: {
    status?: string;
    platform?: string;
    severity?: string;
  }): Promise<{ issues: HealthIssue[] }> {
    const qs = new URLSearchParams();
    if (params?.status && params.status !== 'all') qs.set('status', params.status);
    if (params?.platform && params.platform !== 'all') qs.set('platform', params.platform);
    if (params?.severity && params.severity !== 'all') qs.set('severity', params.severity);
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    const res = await this.req<{ issues?: HealthIssue[]; items?: HealthIssue[] }>(
      'GET',
      `/api/v1/admin/health/issues${suffix}`,
    );
    const issues = Array.isArray(res.issues)
      ? res.issues
      : Array.isArray(res.items)
        ? res.items
        : [];
    return { issues };
  }

  updateHealthIssueStatus(id: number, status: HealthIssueStatus) {
    return this.req<{ ok?: boolean; issue?: HealthIssue }>(
      'PATCH',
      `/api/v1/admin/health/issues/${encodeURIComponent(String(id))}`,
      { status },
    );
  }

  async uploadLoginLogo(file: File): Promise<{ login_logo_tgs_url: string; settings?: SystemSettings }> {
    const form = new FormData();
    form.append('file', file);
    const headers: Record<string, string> = {};
    if (this.token) headers.Authorization = `Bearer ${this.token}`;
    const res = await this.fetchWithTimeout(
      this.url('/api/v1/admin/settings/login-logo'),
      {
        method: 'POST',
        headers,
        body: form,
      },
      30000,
    );
    this.handleRefreshHeader(res);
    const text = await res.text();
    const data = safeParseJsonObject(text);
    if (res.status === 401) {
      this.triggerUnauthorized();
      throw new Error(formatHttpError(401, data, '上传失败'));
    }
    if (!res.ok) {
      throw new Error(formatHttpError(res.status, data, '上传失败'));
    }
    const settingsObj = data.settings as SystemSettings | undefined;
    return {
      login_logo_tgs_url: String(data.login_logo_tgs_url || data.url || settingsObj?.login_logo_tgs_url || ''),
      settings: settingsObj,
    };
  }

  resetLoginLogo() {
    return this.req<{ ok?: boolean; login_logo_tgs_url?: string; settings?: SystemSettings }>(
      'DELETE',
      '/api/v1/admin/settings/login-logo',
    );
  }

  async previewNotification(payload: NotificationPreviewPayload): Promise<NotificationPreviewResponse> {
    const res = await this.req<{
      ok?: boolean;
      total?: number;
      matched_count?: number;
      recipients?: NotificationRecipient[];
      users?: NotificationRecipient[];
    }>('POST', '/api/v1/admin/notifications/preview', payload);
    const recipients = Array.isArray(res.recipients)
      ? res.recipients
      : Array.isArray(res.users)
        ? res.users
        : [];
    const total =
      typeof res.matched_count === 'number'
        ? res.matched_count
        : typeof res.total === 'number'
          ? res.total
          : recipients.length;
    return {
      ok: res.ok !== false,
      total,
      matched_count: total,
      recipients,
    };
  }

  async sendNotification(payload: NotificationSendPayload): Promise<NotificationSendResponse> {
    const res = await this.req<Partial<NotificationSendResponse>>(
      'POST',
      '/api/v1/admin/notifications/send',
      payload,
      30000,
    );
    return {
      ok: res.ok !== false,
      task: res.task,
      task_id: res.task_id || res.task?.id,
      matched_count: res.matched_count ?? res.task?.matched_count ?? 0,
      sent_count: res.sent_count ?? res.task?.sent_count ?? 0,
      failed_count: res.failed_count ?? res.task?.failed_count ?? 0,
      message: res.message,
    };
  }

  async listNotificationHistory(limit = 50): Promise<{ tasks: NotificationTaskItem[] }> {
    const res = await this.req<{
      tasks?: NotificationTaskItem[];
      items?: NotificationTaskItem[];
      history?: NotificationTaskItem[];
    }>('GET', `/api/v1/admin/notifications/history?limit=${encodeURIComponent(String(limit))}`);
    const tasks = Array.isArray(res.tasks)
      ? res.tasks
      : Array.isArray(res.items)
        ? res.items
        : Array.isArray(res.history)
          ? res.history
          : [];
    return { tasks };
  }

  purgeLegacy777000Watchdog() {
    return this.req<PurgeLegacy777000Response>(
      'POST',
      '/api/v1/admin/health/purge-legacy-777000',
      {},
      30000,
    );
  }

  backfillMedia(limit = 200) {
    return this.req<BackfillMediaResponse>(
      'POST',
      '/api/v1/admin/media/backfill',
      { limit },
      60000,
    );
  }

  // --- Round 10: 24x7 Auto-Inspector & Safe One-Click Deep Repair ---
  async getInspectorSummary(): Promise<InspectorSummary> {
    const raw = await this.req<any>('GET', '/api/v1/admin/inspector/summary');
    const src = raw?.summary && typeof raw.summary === 'object' ? raw.summary : raw || {};
    const openP0 = Number(src.open_p0 ?? 0) || 0;
    const openP1 = Number(src.open_p1 ?? 0) || 0;
    const openP2 = Number(src.open_p2 ?? 0) || 0;
    const openCount = Number(
      src.open_count ?? src.open_total ?? raw?.open_count ?? raw?.open_total ?? (openP0 + openP1 + openP2),
    ) || 0;
    const autoRepairable = Number(
      src.auto_repairable_count ?? src.repairable_count ?? raw?.auto_repairable_count ?? 0,
    ) || 0;
    const codeDefect = Number(
      src.code_defect_count ?? src.code_level_count ?? raw?.code_defect_count ?? Math.max(0, openCount - autoRepairable),
    ) || 0;
    const explicitProbesTotal = Number(src.probes_total ?? raw?.probes_total ?? 0);
    const probesArrayLen = Array.isArray(src.probes)
      ? src.probes.length
      : Array.isArray(raw?.probes)
        ? raw.probes.length
        : 0;
    const probesTotal =
      (Number.isFinite(explicitProbesTotal) && explicitProbesTotal > 0 ? explicitProbesTotal : 0) ||
      probesArrayLen ||
      15;
    return {
      status: String(src.status || (openP0 > 0 ? 'critical' : openCount > 0 ? 'degraded' : 'healthy')),
      open_count: openCount,
      open_total: openCount,
      open_p0: openP0,
      open_p1: openP1,
      open_p2: openP2,
      auto_repairable_count: autoRepairable,
      code_defect_count: codeDefect,
      last_scan_at: src.last_scan_at ?? raw?.last_scan_at ?? null,
      probes_total: probesTotal,
      probes_healthy: Number(src.probes_healthy ?? 0) || 0,
      probes_failing: Number(src.probes_failing ?? 0) || 0,
    };
  }

  async listInspectorFindings(params?: {
    status?: string;
    severity?: string;
  }): Promise<{ findings: InspectorFinding[]; summary?: InspectorSummary }> {
    const qs = new URLSearchParams();
    if (params?.status && params.status !== 'all') qs.set('status', params.status);
    if (params?.severity && params.severity !== 'all') qs.set('severity', params.severity);
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    const res = await this.req<any>('GET', `/api/v1/admin/inspector/findings${suffix}`);
    const findings: InspectorFinding[] = Array.isArray(res)
      ? res
      : Array.isArray(res?.findings)
        ? res.findings
        : Array.isArray(res?.items)
          ? res.items
          : [];
    return { findings, summary: res?.summary };
  }

  async triggerInspectorScan(): Promise<InspectorScanResponse> {
    return this.req<InspectorScanResponse>(
      'POST',
      '/api/v1/admin/inspector/scan',
      {},
      60000,
    );
  }

  async runInspectorRepair(payload: InspectorRepairRequest): Promise<InspectorRepairResponse> {
    return this.req<InspectorRepairResponse>(
      'POST',
      '/api/v1/admin/inspector/repair',
      payload,
      120000,
    );
  }

  async listInspectorJobs(limit = 30): Promise<{ jobs: InspectorRepairJob[] }> {
    const res = await this.req<any>(
      'GET',
      `/api/v1/admin/inspector/jobs?limit=${encodeURIComponent(String(limit))}`,
    );
    const jobs: InspectorRepairJob[] = Array.isArray(res)
      ? res
      : Array.isArray(res?.jobs)
        ? res.jobs
        : Array.isArray(res?.items)
          ? res.items
          : [];
    return { jobs };
  }

  async exportInspectorFindingTicket(id: number): Promise<InspectorTicketResponse> {
    const res = await this.req<any>(
      'POST',
      `/api/v1/admin/inspector/findings/${encodeURIComponent(String(id))}/ticket`,
      {},
      20000,
    );
    const markdown =
      typeof res?.markdown === 'string' && res.markdown.trim()
        ? res.markdown
        : typeof res?.ticket === 'string' && res.ticket.trim()
          ? res.ticket
          : typeof res?.content === 'string' && res.content.trim()
            ? res.content
            : JSON.stringify(res?.ticket || res, null, 2);
    return {
      ok: res?.ok !== false,
      finding_id: Number(res?.finding_id ?? id),
      title: String(res?.title || res?.ticket?.title || `缺陷诊断工单 #${id}`),
      markdown,
      ticket: res?.ticket,
    };
  }

  async updateInspectorFindingStatus(
    id: number,
    status: 'resolved' | 'ignored' | 'open',
  ): Promise<{ ok: boolean; finding?: InspectorFinding; summary?: InspectorSummary }> {
    return this.req<{ ok: boolean; finding?: InspectorFinding; summary?: InspectorSummary }>(
      'POST',
      `/api/v1/admin/inspector/findings/${encodeURIComponent(String(id))}/status`,
      { status },
      15000,
    );
  }

  async getPushStatus(): Promise<AdminPushStatus> {
    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (this.token) headers.Authorization = `Bearer ${this.token}`;
    const res = await this.fetchWithTimeout(
      this.url('/api/v1/admin/push/status'),
      { method: 'GET', headers },
      DEFAULT_REQUEST_TIMEOUT_MS,
    );
    this.handleRefreshHeader(res);
    if (res.status === 401) {
      this.triggerUnauthorized();
      throw new Error('管理员会话已失效，请重新登录');
    }
    if (res.status === 404) {
      return {
        supported: false,
        apns_enabled: false,
        webpush_enabled: false,
        android_enabled: false,
        apns_sandbox: false,
        apns_bundle_id: '',
        apns_alert_devices: 0,
        apns_voip_devices: 0,
        webpush_devices: 0,
        android_devices: 0,
        total_devices: 0,
      };
    }
    const text = await res.text();
    const data = safeParseJsonObject(text);
    if (!res.ok) {
      throw new Error(formatHttpError(res.status, data, '获取推送状态失败'));
    }
    const apnsObj = (data.apns && typeof data.apns === 'object' ? data.apns : {}) as Record<string, unknown>;
    const wpObj = (data.webpush && typeof data.webpush === 'object' ? data.webpush : {}) as Record<string, unknown>;
    const andObj = (data.android && typeof data.android === 'object' ? data.android : {}) as Record<string, unknown>;
    const countsObj = (
      (data.device_counts && typeof data.device_counts === 'object' ? data.device_counts : undefined)
      || (data.counts && typeof data.counts === 'object' ? data.counts : undefined)
      || (data.devices && typeof data.devices === 'object' ? data.devices : undefined)
      || {}
    ) as Record<string, unknown>;
    const toNum = (...vals: unknown[]): number => {
      for (const v of vals) {
        if (typeof v === 'number' && Number.isFinite(v)) return v;
        if (typeof v === 'string' && v.trim() !== '' && Number.isFinite(Number(v))) return Number(v);
      }
      return 0;
    };
    const apnsAlertDevices = toNum(
      data.apns_alert_devices,
      data.apns_devices,
      apnsObj.alert_devices,
      apnsObj.devices,
      countsObj.apns_alert,
      countsObj.apns,
      countsObj.ios_alert,
      countsObj['1'],
    );
    const apnsVoipDevices = toNum(
      data.apns_voip_devices,
      apnsObj.voip_devices,
      countsObj.apns_voip,
      countsObj.voip,
      countsObj.ios_voip,
      countsObj['9'],
    );
    const webpushDevices = toNum(
      data.webpush_devices,
      wpObj.devices,
      wpObj.subscriptions,
      countsObj.webpush,
      countsObj.web_push,
      countsObj['10'],
    );
    const androidDevices = toNum(
      data.android_devices,
      andObj.devices,
      countsObj.android,
      countsObj.fcm,
      countsObj['2'],
    );
    const totalDevices = toNum(
      data.total_devices,
      countsObj.total,
    ) || (apnsAlertDevices + apnsVoipDevices + webpushDevices + androidDevices);

    return {
      supported: true,
      apns_enabled: Boolean(data.apns_enabled ?? apnsObj.enabled),
      webpush_enabled: Boolean(data.webpush_enabled ?? wpObj.enabled),
      android_enabled: Boolean(data.android_enabled ?? andObj.enabled),
      apns_sandbox: Boolean(data.apns_sandbox ?? apnsObj.sandbox),
      apns_bundle_id: String(data.apns_bundle_id ?? apnsObj.bundle_id ?? ''),
      android_provider: String(data.android_provider ?? andObj.provider ?? ''),
      apns_alert_devices: apnsAlertDevices,
      apns_voip_devices: apnsVoipDevices,
      webpush_devices: webpushDevices,
      android_devices: androidDevices,
      total_devices: totalDevices,
      raw: data,
    };
  }

  async sendTestPush(payload: {
    target_uid?: string;
    username?: string;
    title?: string;
    body?: string;
  }): Promise<AdminPushTestResponse> {
    const cleanUid = (payload.target_uid || '').trim();
    const cleanUsername = (payload.username || '').trim();
    return this.req<AdminPushTestResponse>(
      'POST',
      '/api/v1/admin/push/test',
      {
        ...(cleanUid ? { target_uid: cleanUid, uid: cleanUid } : {}),
        ...(cleanUsername ? { username: cleanUsername } : {}),
        title: (payload.title || '发电报推送测试').trim(),
        body: (payload.body || '这是一条来自管理后台的锁屏推送连通性测试消息').trim(),
      },
      20000,
    );
  }
}

export interface AdminPushStatus {
  supported: boolean;
  apns_enabled: boolean;
  webpush_enabled: boolean;
  android_enabled: boolean;
  apns_sandbox?: boolean;
  apns_bundle_id?: string;
  android_provider?: string;
  apns_alert_devices: number;
  apns_voip_devices: number;
  webpush_devices: number;
  android_devices: number;
  total_devices: number;
  raw?: Record<string, unknown>;
}

export interface AdminPushTestResponse {
  ok?: boolean;
  sent?: number;
  failed?: number;
  status?: string;
  message?: string;
  detail?: string;
  results?: unknown[];
  [key: string]: unknown;
}

export interface InspectorSummary {
  status: string;
  open_count: number;
  open_total: number;
  open_p0: number;
  open_p1: number;
  open_p2: number;
  auto_repairable_count: number;
  code_defect_count: number;
  last_scan_at?: string | null;
  probes_total: number;
  probes_healthy: number;
  probes_failing: number;
}

export interface InspectorFinding {
  id: number;
  fingerprint: string;
  probe_key: string;
  severity: 'P0' | 'P1' | 'P2' | string;
  category: string;
  title: string;
  summary: string;
  root_cause: string;
  affected_platforms: string;
  repair_action: string;
  status: 'open' | 'verified_fixed' | 'resolved' | 'ignored' | string;
  occurrence_count: number;
  sample_json?: string;
  first_seen_at: string;
  last_seen_at: string;
  resolved_at?: string | null;
}

export interface InspectorRepairJob {
  id: number;
  action_key: string;
  dry_run: boolean;
  triggered_by: string;
  status: 'pending' | 'running' | 'succeeded' | 'failed' | string;
  finding_ids: string;
  preview_json?: string;
  result_json?: string;
  error_text?: string;
  started_at: string;
  finished_at?: string | null;
}

export interface InspectorScanResponse {
  ok?: boolean;
  scanned_at?: string;
  summary?: InspectorSummary;
  findings?: InspectorFinding[];
  results?: Record<string, any>[];
  probes?: Record<string, any>[];
  message?: string;
}

export interface InspectorRepairRequest {
  dry_run: boolean;
  action_key?: string;
  action_keys?: string[];
  finding_ids?: number[];
}

export interface InspectorRepairResponse {
  ok?: boolean;
  dry_run: boolean;
  jobs?: InspectorRepairJob[];
  job?: InspectorRepairJob;
  previews?: Record<string, any>[];
  preview?: Record<string, any>;
  results?: Record<string, any>[];
  summary?: InspectorSummary;
  message?: string;
}

export interface InspectorTicketResponse {
  ok: boolean;
  finding_id: number;
  title: string;
  markdown: string;
  ticket?: any;
}

/**
 * Validates href values to strictly allow only http(s):// URLs or safe single-slash relative paths,
 * neutralizing javascript:, data:, vbscript:, and protocol-relative // DOM XSS vectors.
 */
export function safeHttpHref(raw?: string | null, fallback = '#'): string {
  const s = (raw || '').trim();
  if (!s) return fallback;
  for (let i = 0; i < s.length; i += 1) {
    const code = s.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return fallback;
  }
  if (s.startsWith('/')) {
    return s.startsWith('//') || s.startsWith('/\\') ? fallback : s;
  }
  if (s.startsWith('./') || s.startsWith('../')) {
    return s;
  }
  try {
    const parsed = new URL(s);
    if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
      return parsed.toString();
    }
  } catch {
    // invalid URL
  }
  return fallback;
}

/** Matches backend authoritative models.IsValidUsername: starts with ASCII letter, 5-32 chars [a-zA-Z0-9_]. */
export const FDB_USERNAME_REGEX = /^[a-zA-Z][a-zA-Z0-9_]{4,31}$/;

export function isValidFdbUsername(raw: string): boolean {
  return FDB_USERNAME_REGEX.test(raw.trim().replace(/^@/, ''));
}

