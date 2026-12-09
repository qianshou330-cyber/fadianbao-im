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
  from_uid: string;
  msg_type: number;
  payload_json: string;
  is_edited: boolean;
  is_recalled: boolean;
  recalled_by?: string;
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

export interface FeatureFlags {
  allow_send_image: boolean;
  allow_send_original_image: boolean;
  allow_send_file: boolean;
  allow_send_voice: boolean;
  allow_send_video: boolean;
  allow_stickers_and_gif: boolean;
  allow_link_preview: boolean;
  allow_voice_call: boolean;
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
}

export const DEFAULT_FEATURE_FLAGS: FeatureFlags = {
  allow_send_image: true,
  allow_send_original_image: true,
  allow_send_file: true,
  allow_send_voice: true,
  allow_send_video: true,
  allow_stickers_and_gif: true,
  allow_link_preview: true,
  allow_voice_call: true,
  allow_video_call: true,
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
  allow_group_call: true,
  allow_stories: true,
  allow_todo_lists: true,
  allow_quick_replies: true,
  allow_shared_folders: true,
  allow_channel_stats: true,
  allow_stranger_dm: false,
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
};

export interface SystemSettings {
  registration_mode: string;
  anti_recall_policy: string;
  broadcast_policy: string;
  admin_bypass_flags?: boolean;
  invite_greeting_template?: string;
  features?: FeatureFlags;
  translate_api_url?: string;
  translate_api_key?: string;
  translate_model?: string;
  group_message_retention_days?: number;
  private_message_retention_days?: number;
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

export interface StickerPack {
  pack_id: string;
  owner_uid: string;
  title: string;
  is_public: boolean;
  items: { id: string; emoji: string; format: string; media_url: string; file_name?: string }[];
  created_at: string;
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
  action: string;
  target_type: string;
  target_id: string;
  detail: string;
  ip_addr: string;
  created_at: string;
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
}

export function loadAdminSession(): StoredAdminSession | null {
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    return raw ? (JSON.parse(raw) as StoredAdminSession) : null;
  } catch {
    return null;
  }
}

export function saveAdminSession(s: StoredAdminSession | null): void {
  if (!s) {
    localStorage.removeItem(STORAGE_KEY);
  } else {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(s));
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

export class AdminApiClient {
  constructor(
    public apiBase: string,
    public token: string,
  ) {}

  private url(path: string): string {
    const base = this.apiBase.replace(/\/+$/, '');
    return `${base}${path}`;
  }

  async req<T = Record<string, unknown>>(method: string, path: string, body?: unknown): Promise<T> {
    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (this.token) headers.Authorization = `Bearer ${this.token}`;
    const res = await fetch(this.url(path), {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });
    const text = await res.text();
    const data = text ? JSON.parse(text) : {};
    if (!res.ok) {
      throw new Error(data.error || `HTTP ${res.status}`);
    }
    return data as T;
  }

  static async login(apiBase: string, username: string, password: string): Promise<StoredAdminSession> {
    const cleanBase = apiBase.replace(/\/+$/, '');
    const res = await fetch(`${cleanBase}/api/v1/auth/login`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        username,
        password,
        device_name: '发电报独立管理后台',
        platform: 'admin_web',
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || `登录失败 (${res.status})`);
    if (data.user?.role !== 'super_admin' && data.user?.role !== 'admin') {
      throw new Error('该账号为普通成员，无权登录独立管理员后台');
    }
    localStorage.setItem('fdb_admin_last_api', cleanBase);
    return { apiBase: cleanBase, token: data.token, user: data.user };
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

  createUser(payload: {
    username: string;
    nickname: string;
    password: string;
    role: string;
    phone?: string;
    bio?: string;
    bind_admin_uid?: string;
    join_group_id?: string;
  }) {
    return this.req<{ user: AdminUser; initial_password?: string; personal_invite_code?: string }>(
      'POST',
      '/api/v1/admin/users',
      payload,
    );
  }

  deleteUser(uid: string) {
    return this.req<{ ok: boolean }>('DELETE', `/api/v1/admin/users/${uid}`);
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
    return this.req<{ user: AdminUser }>('PATCH', `/api/v1/admin/users/${uid}`, payload);
  }

  kickUser(uid: string) {
    return this.req<{ kicked_sessions: number }>('POST', `/api/v1/admin/users/${uid}/kick`);
  }

  listGroups(q = '') {
    return this.req<{ groups: AdminGroup[] }>('GET', `/api/v1/admin/groups?q=${encodeURIComponent(q)}`);
  }

  updateGroup(groupId: string, payload: Record<string, unknown>) {
    return this.req<{ group: AdminGroup }>('PATCH', `/api/v1/admin/groups/${groupId}`, payload);
  }

  deleteGroup(groupId: string) {
    return this.req('DELETE', `/api/v1/admin/groups/${groupId}`);
  }

  sendAnnouncement(payload: { group_id?: string; text: string }) {
    return this.req<{ sent_groups: number }>('POST', '/api/v1/admin/announcements', payload);
  }

  async listRecalledAudit(limit = 200): Promise<{ messages: AuditMessage[]; recalled_messages: AuditMessage[] }> {
    const res = await this.req<{ recalled_messages?: AuditMessage[]; messages?: AuditMessage[] }>(
      'GET',
      `/api/v1/admin/audit/recalled?limit=${limit}`,
    );
    const list = res.recalled_messages || res.messages || [];
    return { messages: list, recalled_messages: list };
  }

  searchMessages(q = '', fromUid = '') {
    return this.req<{ messages: AuditMessage[] }>(
      'GET',
      `/api/v1/admin/messages/search?q=${encodeURIComponent(q)}&from_uid=${encodeURIComponent(fromUid)}&limit=200`,
    );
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

  updateSettings(settings: SystemSettings) {
    return this.req<{ settings: SystemSettings }>('PATCH', '/api/v1/admin/settings', settings);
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

  listStickers() {
    return this.req<{ packs: StickerPack[] }>('GET', '/api/v1/admin/stickers');
  }

  upsertStickerPack(pack: Partial<StickerPack>) {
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

  listAuditLogs(limit = 150) {
    return this.req<{ logs: AdminAuditLog[] }>('GET', `/api/v1/admin/audit/logs?limit=${limit}`);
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
}
