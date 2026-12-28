// Live Feature Flags Store synchronized with FaDianBao Admin Console via REST + WS `config.updated`
import { useEffect, useState } from '../../lib/teact/teact';

import { readSessionValue } from '../../util/passcode/sessionStore';
import { getServerBaseUrl, normalizeBaseUrl, setMediaCdnBaseUrl, setMediaCdnUrls } from './endpointRouter';
import { setLocalCacheEnabled } from './localCache';

export type VoiceCallPolicy = 'disabled' | 'admin_to_member' | 'all_users';
export type AntiRecallMode = 'hide_member_revoke' | 'keep_with_notice' | 'allow_normal';

export interface FdbFeatureFlags {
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
  // v3.3.0 (5 new)
  allow_gif_search: boolean;
  allow_message_translate: boolean;
  allow_user_reports: boolean;
  allow_group_join_requests: boolean;
  allow_multi_invites: boolean;
  // v3.4.0 (6 new)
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
  // v4.6.8 (Round 17)
  enable_screenshot_notify: boolean;
  // v4.6.17 (Round 26 -> 59 total)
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
  // v4.6.18 (Round 27 -> 64 total boolean flags + 2 policies = 66 keys)
  allow_location_share: boolean;
  allow_contact_share: boolean;
  allow_custom_proxy: boolean;
  allow_cloud_drafts: boolean;
  allow_channel_comments: boolean;
  // v4.6.21 (Round 29 -> 70 total boolean flags + 2 policies = 72 keys)
  allow_welcome_messages: boolean;
  allow_member_tags: boolean;
  allow_poll_extensions: boolean;
  allow_repeat_scheduled: boolean;
  allow_group_call_comments: boolean;
  allow_ai_tools: boolean;
}

export interface FdbAvailableEffectConfig {
  id: string;
  emoticon: string;
  doc_id?: string | number;
  sticker_id?: string | number;
  effect_animation_id?: string | number;
  effect_sticker_id?: string | number;
  is_premium?: boolean;
}

export const DEFAULT_FDB_FEATURE_FLAGS: FdbFeatureFlags = {
  allow_send_image: true,
  allow_send_original_image: true,
  allow_send_file: true,
  allow_send_voice: true,
  allow_send_video: true,
  allow_stickers_and_gif: true,
  allow_link_preview: true,
  allow_voice_call: false,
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

// Call & global policy flags are governed explicitly instead of generic admin_bypass_flags.
export const NO_ADMIN_BYPASS_FLAGS = new Set<keyof FdbFeatureFlags>([
  'allow_voice_call',
  'allow_video_call',
  'allow_group_call',
  'allow_user_register',
  'enable_screenshot_notify',
  'allow_voice_transcription',
  'allow_custom_proxy',
  'allow_ai_tools',
]);

function normalizeVoiceCallPolicy(raw?: string): VoiceCallPolicy | undefined {
  const val = String(raw || '').trim().toLowerCase();
  if (val === 'disabled' || val === 'admin_to_member' || val === 'all_users') {
    return val;
  }
  return undefined;
}

function normalizeAntiRecallMode(raw?: string): AntiRecallMode | undefined {
  const val = String(raw || '').trim().toLowerCase();
  if (val === 'hide_member_revoke' || val === 'hide' || val === 'hide_revoke' || val === 'block_member_revoke') {
    return 'hide_member_revoke';
  }
  if (val === 'keep_with_notice' || val === 'keep' || val === 'notice' || val === 'retain' || val === 'keep_notice') {
    return 'keep_with_notice';
  }
  if (val === 'allow_normal' || val === 'normal' || val === 'disabled' || val === 'off' || val === 'allow') {
    return 'allow_normal';
  }
  return undefined;
}

function isAdminRole(role?: string): boolean {
  return role === 'admin' || role === 'super_admin';
}

export interface FdbFeatureSnapshot {
  flags: FdbFeatureFlags;
  adminBypassFlags: boolean;
  registrationMode: string;
  currentRole: string;
  isAdmin: boolean;
  smsEnabled: boolean;
  smsRegisterRequired: boolean;
  groupMessageRetentionDays: number;
  privateMessageRetentionDays: number;
  loginLogoTgsUrl: string;
  voiceCallPolicy: VoiceCallPolicy;
  allowIncomingAdminCall: boolean;
  antiRecallMode: AntiRecallMode;
  mediaCdnBaseUrl: string;
  mediaCdnUrls: string[];
  storyDailyLimit: number;
  storyMaxVideoSec: number;
  storyArchiveRetentionDays: number;
  storyDefaultNoForwards: boolean;
  directUploadEnabled: boolean;
  directUploadMinBytes: number;
  directUploadChunkBytes: number;
  directUploadConcurrency: number;
  directUploadBaseUrl: string;
  availableEffects?: FdbAvailableEffectConfig[];
  aiApiConfigured: boolean;
  aiComposeEnabled: boolean;
}

export interface FdbFeatureSyncPayload extends FdbFeatureSnapshot {
  hasExplicitVoicePolicy?: boolean;
  serverIsAdmin?: boolean;
}

type Listener = (snap: FdbFeatureSnapshot) => void;
type BroadcastHandler = (payload: FdbFeatureSyncPayload) => void;

class FdbFeatureFlagStore {
  private flags: FdbFeatureFlags = { ...DEFAULT_FDB_FEATURE_FLAGS };
  private adminBypassFlags = true;
  private registrationMode = 'open';
  private currentRole = 'member';
  private serverIsAdmin?: boolean;
  private smsEnabled = false;
  private smsRegisterRequired = false;
  private groupMessageRetentionDays = 3;
  private privateMessageRetentionDays = 30;
  private loginLogoTgsUrl = '';
  private voiceCallPolicy: VoiceCallPolicy = 'admin_to_member';
  private hasExplicitVoicePolicy = false;
  private allowIncomingAdminCall = true;
  private antiRecallMode: AntiRecallMode = 'hide_member_revoke';
  private mediaCdnBaseUrl = '';
  private mediaCdnUrls: string[] = [];
  private storyDailyLimit = 5;
  private storyMaxVideoSec = 30;
  private storyArchiveRetentionDays = 30;
  private storyDefaultNoForwards = true;
  private directUploadEnabled = true;
  private directUploadMinBytes = 2 * 1024 * 1024;
  private directUploadChunkBytes = 4 * 1024 * 1024;
  private directUploadConcurrency = 4;
  private directUploadBaseUrl = '';
  private availableEffects?: FdbAvailableEffectConfig[];
  private aiApiConfigured = false;
  private aiComposeEnabled = false;
  private listeners = new Set<Listener>();
  private broadcastHandler?: BroadcastHandler;

  public setBroadcastHandler(handler?: BroadcastHandler) {
    this.broadcastHandler = handler;
  }

  public getSnapshot(): FdbFeatureSnapshot {
    return {
      flags: this.flags,
      adminBypassFlags: this.adminBypassFlags,
      registrationMode: this.registrationMode,
      currentRole: this.currentRole,
      isAdmin: this.isCurrentUserAdmin(),
      smsEnabled: this.smsEnabled,
      smsRegisterRequired: this.smsRegisterRequired,
      groupMessageRetentionDays: this.groupMessageRetentionDays,
      privateMessageRetentionDays: this.privateMessageRetentionDays,
      loginLogoTgsUrl: this.loginLogoTgsUrl,
      voiceCallPolicy: this.voiceCallPolicy,
      allowIncomingAdminCall: this.allowIncomingAdminCall,
      antiRecallMode: this.antiRecallMode,
      mediaCdnBaseUrl: this.mediaCdnBaseUrl,
      mediaCdnUrls: this.mediaCdnUrls,
      storyDailyLimit: this.storyDailyLimit,
      storyMaxVideoSec: this.storyMaxVideoSec,
      storyArchiveRetentionDays: this.storyArchiveRetentionDays,
      storyDefaultNoForwards: this.storyDefaultNoForwards,
      directUploadEnabled: this.directUploadEnabled,
      directUploadMinBytes: this.directUploadMinBytes,
      directUploadChunkBytes: this.directUploadChunkBytes,
      directUploadConcurrency: this.directUploadConcurrency,
      directUploadBaseUrl: this.directUploadBaseUrl,
      availableEffects: this.availableEffects,
      aiApiConfigured: this.aiApiConfigured,
      aiComposeEnabled: this.isAiComposeEnabled(),
    };
  }

  public getSyncPayload(): FdbFeatureSyncPayload {
    return {
      ...this.getSnapshot(),
      hasExplicitVoicePolicy: this.hasExplicitVoicePolicy,
      serverIsAdmin: this.serverIsAdmin,
    };
  }

  public getAvailableEffectsConfig(): FdbAvailableEffectConfig[] | undefined {
    return this.availableEffects;
  }

  public applySnapshot(
    snap?: Partial<FdbFeatureSyncPayload>,
    options?: { fromBroadcast?: boolean },
  ) {
    if (!snap || typeof snap !== 'object') return;
    if (snap.flags && typeof snap.flags === 'object') {
      this.flags = { ...DEFAULT_FDB_FEATURE_FLAGS, ...this.flags, ...snap.flags };
    }
    if (typeof snap.adminBypassFlags === 'boolean') this.adminBypassFlags = snap.adminBypassFlags;
    if (typeof snap.registrationMode === 'string') this.registrationMode = snap.registrationMode;
    if (typeof snap.currentRole === 'string') this.currentRole = snap.currentRole;
    if (snap.serverIsAdmin !== undefined) {
      this.serverIsAdmin = snap.serverIsAdmin;
    } else if (typeof snap.isAdmin === 'boolean' && !isAdminRole(this.currentRole)) {
      this.serverIsAdmin = snap.isAdmin;
    }
    if (typeof snap.smsEnabled === 'boolean') this.smsEnabled = snap.smsEnabled;
    if (typeof snap.smsRegisterRequired === 'boolean') this.smsRegisterRequired = snap.smsRegisterRequired;
    if (typeof snap.groupMessageRetentionDays === 'number') this.groupMessageRetentionDays = snap.groupMessageRetentionDays;
    if (typeof snap.privateMessageRetentionDays === 'number') this.privateMessageRetentionDays = snap.privateMessageRetentionDays;
    if (typeof snap.loginLogoTgsUrl === 'string') this.loginLogoTgsUrl = snap.loginLogoTgsUrl;
    if (snap.voiceCallPolicy) this.voiceCallPolicy = snap.voiceCallPolicy;
    if (typeof snap.hasExplicitVoicePolicy === 'boolean') this.hasExplicitVoicePolicy = snap.hasExplicitVoicePolicy;
    if (typeof snap.allowIncomingAdminCall === 'boolean') this.allowIncomingAdminCall = snap.allowIncomingAdminCall;
    if (snap.antiRecallMode) this.antiRecallMode = snap.antiRecallMode;
    if (Array.isArray(snap.mediaCdnUrls)) {
      const parsedUrls = setMediaCdnUrls(snap.mediaCdnUrls);
      this.mediaCdnUrls = parsedUrls;
      this.mediaCdnBaseUrl = parsedUrls[0] || (typeof snap.mediaCdnBaseUrl === 'string' ? setMediaCdnBaseUrl(snap.mediaCdnBaseUrl) : '');
    } else if (typeof snap.mediaCdnBaseUrl === 'string') {
      this.mediaCdnBaseUrl = setMediaCdnBaseUrl(snap.mediaCdnBaseUrl);
      this.mediaCdnUrls = this.mediaCdnBaseUrl ? [this.mediaCdnBaseUrl] : [];
    }
    if (typeof snap.storyDailyLimit === 'number') this.storyDailyLimit = snap.storyDailyLimit;
    if (typeof snap.storyMaxVideoSec === 'number') this.storyMaxVideoSec = snap.storyMaxVideoSec;
    if (typeof snap.storyArchiveRetentionDays === 'number') this.storyArchiveRetentionDays = snap.storyArchiveRetentionDays;
    if (typeof snap.storyDefaultNoForwards === 'boolean') this.storyDefaultNoForwards = snap.storyDefaultNoForwards;
    if (typeof snap.directUploadEnabled === 'boolean') this.directUploadEnabled = snap.directUploadEnabled;
    if (typeof snap.directUploadMinBytes === 'number') this.directUploadMinBytes = snap.directUploadMinBytes;
    if (typeof snap.directUploadChunkBytes === 'number') this.directUploadChunkBytes = snap.directUploadChunkBytes;
    if (typeof snap.directUploadConcurrency === 'number') this.directUploadConcurrency = snap.directUploadConcurrency;
    if (typeof snap.directUploadBaseUrl === 'string') this.directUploadBaseUrl = normalizeBaseUrl(snap.directUploadBaseUrl);
    if (Array.isArray(snap.availableEffects)) {
      this.availableEffects = snap.availableEffects;
    }
    if (typeof snap.aiApiConfigured === 'boolean') {
      this.aiApiConfigured = snap.aiApiConfigured;
    }
    if (typeof snap.aiComposeEnabled === 'boolean') {
      this.aiComposeEnabled = snap.aiComposeEnabled && this.isAllowed('allow_ai_tools');
    } else if (!this.isAllowed('allow_ai_tools')) {
      this.aiComposeEnabled = false;
    }
    setLocalCacheEnabled(!this.isAllowed('global_protect_content'));
    this.notify(!options?.fromBroadcast);
  }

  public getDirectUploadConfig(): {
    enabled: boolean;
    minBytes: number;
    chunkBytes: number;
    concurrency: number;
    baseUrl: string;
  } {
    return {
      enabled: this.directUploadEnabled,
      minBytes: this.directUploadMinBytes,
      chunkBytes: this.directUploadChunkBytes,
      concurrency: this.directUploadConcurrency,
      baseUrl: this.directUploadBaseUrl,
    };
  }

  public getStoryDailyLimit(): number {
    return this.storyDailyLimit;
  }

  public getStoryMaxVideoSec(): number {
    return this.storyMaxVideoSec;
  }

  public getStoryArchiveRetentionDays(): number {
    return this.storyArchiveRetentionDays;
  }

  public getStoryDefaultNoForwards(): boolean {
    return this.storyDefaultNoForwards;
  }

  public isCurrentUserAdmin(): boolean {
    if (isAdminRole(this.currentRole)) return true;
    return Boolean(this.serverIsAdmin);
  }

  public getAntiRecallMode(): AntiRecallMode {
    return this.antiRecallMode;
  }

  public shouldHideMemberRevoke(): boolean {
    return this.antiRecallMode === 'hide_member_revoke' && !this.isCurrentUserAdmin();
  }

  public isEffectiveAdminBypass(): boolean {
    return this.adminBypassFlags && this.isCurrentUserAdmin();
  }

  public isAllowed(key: keyof FdbFeatureFlags): boolean {
    if (key === 'global_protect_content') {
      if (this.isEffectiveAdminBypass()) return false;
      return Boolean(this.flags.global_protect_content);
    }
    if (key === 'allow_voice_call') {
      if (this.hasExplicitVoicePolicy) {
        if (this.voiceCallPolicy === 'all_users') return true;
        if (this.voiceCallPolicy === 'disabled') return false;
        return this.isCurrentUserAdmin();
      }
      if (this.flags.allow_voice_call) return true;
      return this.voiceCallPolicy === 'admin_to_member' && this.isCurrentUserAdmin();
    }
    if (NO_ADMIN_BYPASS_FLAGS.has(key)) {
      return Boolean(this.flags[key]);
    }
    if (this.isEffectiveAdminBypass()) return true;
    return Boolean(this.flags[key]);
  }

  public canAcceptIncomingVoiceCall(): boolean {
    if (this.isAllowed('allow_voice_call')) return true;
    if (this.voiceCallPolicy === 'disabled') return false;
    return Boolean(this.allowIncomingAdminCall);
  }

  public isEnabled(key: keyof FdbFeatureFlags): boolean {
    return this.isAllowed(key);
  }

  public isAiComposeEnabled(): boolean {
    return this.isAllowed('allow_ai_tools') && this.aiComposeEnabled;
  }

  public setCurrentRole(role?: string) {
    const next = role || 'member';
    const hadServerIsAdmin = this.serverIsAdmin !== undefined;
    if (next !== this.currentRole || hadServerIsAdmin) {
      this.currentRole = next;
      this.serverIsAdmin = undefined;
      setLocalCacheEnabled(!this.isAllowed('global_protect_content'));
      this.notify();
    }
  }

  public applyServerSettings(settings?: {
    registration_mode?: string;
    admin_bypass_flags?: boolean;
    is_admin?: boolean;
    enable_screenshot_notify?: boolean;
    features?: Partial<FdbFeatureFlags> & { anti_recall_mode?: string; voice_call_policy?: string };
    sms_enabled?: boolean;
    sms_register_required?: boolean;
    group_message_retention_days?: number;
    private_message_retention_days?: number;
    login_logo_tgs_url?: string;
    voice_call_policy?: string;
    allow_incoming_admin_call?: boolean;
    fdb_allow_incoming_admin_call?: boolean;
    anti_recall_mode?: string;
    anti_recall_policy?: string;
    media_cdn_base_url?: string;
    media_cdn_urls?: string[] | string;
    cdn_base_url?: string;
    story_daily_limit?: number;
    story_max_video_sec?: number;
    story_archive_retention_days?: number;
    story_default_noforwards?: boolean;
    direct_upload_enabled?: boolean;
    direct_oss_upload_enabled?: boolean;
    fdb_direct_upload_enabled?: boolean;
    direct_upload_min_bytes?: number;
    fdb_direct_upload_min_bytes?: number;
    direct_upload_chunk_bytes?: number;
    fdb_direct_upload_chunk_bytes?: number;
    direct_upload_concurrency?: number;
    fdb_direct_upload_concurrency?: number;
    direct_upload_base_url?: string;
    fdb_direct_upload_base_url?: string;
    available_effects?: FdbAvailableEffectConfig[];
    ai_api_configured?: boolean;
    ai_compose_enabled?: boolean;
  }) {
    if (!settings) return;
    if (settings.registration_mode) {
      this.registrationMode = settings.registration_mode;
    }
    if (typeof settings.admin_bypass_flags === 'boolean') {
      this.adminBypassFlags = settings.admin_bypass_flags;
    }
    if (typeof settings.is_admin === 'boolean') {
      this.serverIsAdmin = settings.is_admin;
    }
    if (typeof settings.sms_enabled === 'boolean') {
      this.smsEnabled = settings.sms_enabled;
    }
    if (typeof settings.sms_register_required === 'boolean') {
      this.smsRegisterRequired = settings.sms_register_required;
    } else if (settings.registration_mode !== undefined || typeof settings.sms_enabled === 'boolean') {
      this.smsRegisterRequired = this.smsEnabled
        && (this.registrationMode === 'sms_open' || this.registrationMode === 'sms_and_invite');
    }
    if (typeof settings.group_message_retention_days === 'number') {
      this.groupMessageRetentionDays = settings.group_message_retention_days;
    }
    if (typeof settings.private_message_retention_days === 'number') {
      this.privateMessageRetentionDays = settings.private_message_retention_days;
    }
    if (typeof settings.login_logo_tgs_url === 'string') {
      this.loginLogoTgsUrl = settings.login_logo_tgs_url.trim();
    }
    if (typeof settings.story_daily_limit === 'number' && settings.story_daily_limit > 0) {
      this.storyDailyLimit = Math.round(settings.story_daily_limit);
    }
    if (typeof settings.story_max_video_sec === 'number' && settings.story_max_video_sec > 0) {
      this.storyMaxVideoSec = Math.round(settings.story_max_video_sec);
    }
    if (typeof settings.story_archive_retention_days === 'number' && settings.story_archive_retention_days >= 0) {
      this.storyArchiveRetentionDays = Math.round(settings.story_archive_retention_days);
    }
    if (typeof settings.story_default_noforwards === 'boolean') {
      this.storyDefaultNoForwards = settings.story_default_noforwards;
    }
    if (typeof settings.direct_upload_enabled === 'boolean') {
      this.directUploadEnabled = settings.direct_upload_enabled;
    } else if (typeof settings.fdb_direct_upload_enabled === 'boolean') {
      this.directUploadEnabled = settings.fdb_direct_upload_enabled;
    } else if (typeof settings.direct_oss_upload_enabled === 'boolean') {
      this.directUploadEnabled = settings.direct_oss_upload_enabled;
    }
    const rawMinBytes = settings.direct_upload_min_bytes ?? settings.fdb_direct_upload_min_bytes;
    if (typeof rawMinBytes === 'number' && Number.isFinite(rawMinBytes) && rawMinBytes >= 256 * 1024) {
      this.directUploadMinBytes = Math.round(rawMinBytes);
    }
    const rawChunkBytes = settings.direct_upload_chunk_bytes ?? settings.fdb_direct_upload_chunk_bytes;
    if (typeof rawChunkBytes === 'number' && Number.isFinite(rawChunkBytes) && rawChunkBytes >= 256 * 1024) {
      this.directUploadChunkBytes = Math.min(16 * 1024 * 1024, Math.round(rawChunkBytes));
    }
    const rawConcurrency = settings.direct_upload_concurrency ?? settings.fdb_direct_upload_concurrency;
    if (typeof rawConcurrency === 'number' && Number.isFinite(rawConcurrency) && rawConcurrency >= 1) {
      this.directUploadConcurrency = Math.min(8, Math.max(1, Math.round(rawConcurrency)));
    }
    const rawDirectBase = settings.direct_upload_base_url ?? settings.fdb_direct_upload_base_url;
    if (typeof rawDirectBase === 'string') {
      this.directUploadBaseUrl = normalizeBaseUrl(rawDirectBase);
    }
    const parsedPolicy = normalizeVoiceCallPolicy(settings.voice_call_policy ?? settings.features?.voice_call_policy);
    if (parsedPolicy) {
      this.voiceCallPolicy = parsedPolicy;
      this.hasExplicitVoicePolicy = true;
      if (parsedPolicy === 'disabled') {
        this.allowIncomingAdminCall = false;
      } else if (settings.allow_incoming_admin_call === undefined && settings.fdb_allow_incoming_admin_call === undefined) {
        this.allowIncomingAdminCall = true;
      }
    }
    if (typeof settings.allow_incoming_admin_call === 'boolean') {
      this.allowIncomingAdminCall = settings.allow_incoming_admin_call;
    } else if (typeof settings.fdb_allow_incoming_admin_call === 'boolean') {
      this.allowIncomingAdminCall = settings.fdb_allow_incoming_admin_call;
    }
    const parsedAntiRecall = normalizeAntiRecallMode(
      settings.anti_recall_mode ?? settings.features?.anti_recall_mode,
    );
    if (parsedAntiRecall) {
      this.antiRecallMode = parsedAntiRecall;
    } else if (settings.anti_recall_policy === 'disabled') {
      this.antiRecallMode = 'allow_normal';
    }
    const cdnRaw = settings.media_cdn_base_url ?? settings.cdn_base_url;
    if (Array.isArray(settings.media_cdn_urls) || typeof settings.media_cdn_urls === 'string') {
      const parsedUrls = setMediaCdnUrls(settings.media_cdn_urls);
      if (parsedUrls.length > 0) {
        this.mediaCdnUrls = parsedUrls;
        this.mediaCdnBaseUrl = parsedUrls[0];
      } else if (typeof cdnRaw === 'string' && cdnRaw.trim()) {
        const single = setMediaCdnBaseUrl(cdnRaw);
        this.mediaCdnBaseUrl = single;
        this.mediaCdnUrls = single ? [single] : [];
      } else {
        this.mediaCdnUrls = [];
        this.mediaCdnBaseUrl = '';
      }
    } else if (typeof cdnRaw === 'string') {
      this.mediaCdnBaseUrl = setMediaCdnBaseUrl(cdnRaw);
      this.mediaCdnUrls = this.mediaCdnBaseUrl ? [this.mediaCdnBaseUrl] : [];
    }
    if (settings.features && typeof settings.features === 'object') {
      this.flags = { ...DEFAULT_FDB_FEATURE_FLAGS, ...this.flags, ...settings.features };
    }
    if (typeof settings.enable_screenshot_notify === 'boolean') {
      this.flags = { ...this.flags, enable_screenshot_notify: settings.enable_screenshot_notify };
    }
    if (Array.isArray(settings.available_effects)) {
      this.availableEffects = settings.available_effects;
    }
    if (typeof settings.ai_api_configured === 'boolean') {
      this.aiApiConfigured = settings.ai_api_configured;
    }
    if (typeof settings.ai_compose_enabled === 'boolean') {
      this.aiComposeEnabled = settings.ai_compose_enabled && this.isAllowed('allow_ai_tools');
    } else if (!this.isAllowed('allow_ai_tools')) {
      this.aiComposeEnabled = false;
    } else if (typeof settings.ai_api_configured === 'boolean' || settings.features?.allow_ai_tools !== undefined) {
      this.aiComposeEnabled = this.isAllowed('allow_ai_tools') && this.aiApiConfigured;
    }
    // Automatically disable & wipe IndexedDB local cache when high-security anti-leak mode is active!
    setLocalCacheEnabled(!this.isAllowed('global_protect_content'));
    this.notify(true);
  }

  public async fetchPublicConfig(baseUrl = getServerBaseUrl()): Promise<void> {
    if (!baseUrl) return;
    try {
      const headers: Record<string, string> = {};
      try {
        const tok = readSessionValue('fdb_jwt_token');
        if (tok) headers.Authorization = `Bearer ${tok}`;
      } catch {
        // ignore
      }
      const cleanBase = baseUrl.replace(/\/+$/, '');
      let res = await fetch(`${cleanBase}/api/v1/config/public`, {
        cache: 'no-store',
        headers,
      });
      if (res.status === 404) {
        res = await fetch(`${cleanBase}/api/v1/public/config`, {
          cache: 'no-store',
          headers,
        });
      }
      if (!res.ok) return;
      const data = await res.json();
      const merged: {
        registration_mode?: string;
        admin_bypass_flags?: boolean;
        is_admin?: boolean;
        enable_screenshot_notify?: boolean;
        features?: Partial<FdbFeatureFlags> & { anti_recall_mode?: string; voice_call_policy?: string };
        sms_enabled?: boolean;
        sms_register_required?: boolean;
        group_message_retention_days?: number;
        private_message_retention_days?: number;
        login_logo_tgs_url?: string;
        voice_call_policy?: string;
        allow_incoming_admin_call?: boolean;
        fdb_allow_incoming_admin_call?: boolean;
        anti_recall_mode?: string;
        anti_recall_policy?: string;
        media_cdn_base_url?: string;
        media_cdn_urls?: string[] | string;
        cdn_base_url?: string;
        story_daily_limit?: number;
        story_max_video_sec?: number;
        story_archive_retention_days?: number;
        story_default_noforwards?: boolean;
        direct_upload_enabled?: boolean;
        direct_oss_upload_enabled?: boolean;
        fdb_direct_upload_enabled?: boolean;
        direct_upload_min_bytes?: number;
        fdb_direct_upload_min_bytes?: number;
        direct_upload_chunk_bytes?: number;
        fdb_direct_upload_chunk_bytes?: number;
        direct_upload_concurrency?: number;
        fdb_direct_upload_concurrency?: number;
        direct_upload_base_url?: string;
        fdb_direct_upload_base_url?: string;
        available_effects?: FdbAvailableEffectConfig[];
        ai_api_configured?: boolean;
        ai_compose_enabled?: boolean;
      } = {
        ...(data?.settings && typeof data.settings === 'object' ? data.settings : {}),
      };
      if (data?.features && typeof data.features === 'object') {
        merged.features = data.features;
      }
      if (typeof data?.enable_screenshot_notify === 'boolean') {
        merged.enable_screenshot_notify = data.enable_screenshot_notify;
      }
      if (Array.isArray(data?.available_effects)) {
        merged.available_effects = data.available_effects;
      }
      if (typeof data?.is_admin === 'boolean' && (Boolean(headers.Authorization) || data.is_admin)) {
        merged.is_admin = data.is_admin;
      }
      if (typeof data?.admin_bypass_flags === 'boolean') {
        merged.admin_bypass_flags = data.admin_bypass_flags;
      }
      if (typeof data?.registration_mode === 'string' && data.registration_mode) {
        merged.registration_mode = data.registration_mode;
      }
      if (typeof data?.sms_enabled === 'boolean') {
        merged.sms_enabled = data.sms_enabled;
      }
      if (typeof data?.sms_register_required === 'boolean') {
        merged.sms_register_required = data.sms_register_required;
      }
      if (typeof data?.group_message_retention_days === 'number') {
        merged.group_message_retention_days = data.group_message_retention_days;
      }
      if (typeof data?.private_message_retention_days === 'number') {
        merged.private_message_retention_days = data.private_message_retention_days;
      }
      if (typeof data?.login_logo_tgs_url === 'string') {
        merged.login_logo_tgs_url = data.login_logo_tgs_url;
      }
      if (typeof data?.story_daily_limit === 'number') {
        merged.story_daily_limit = data.story_daily_limit;
      }
      if (typeof data?.story_max_video_sec === 'number') {
        merged.story_max_video_sec = data.story_max_video_sec;
      }
      if (typeof data?.story_archive_retention_days === 'number') {
        merged.story_archive_retention_days = data.story_archive_retention_days;
      }
      if (typeof data?.story_default_noforwards === 'boolean') {
        merged.story_default_noforwards = data.story_default_noforwards;
      }
      if (typeof data?.direct_upload_enabled === 'boolean') {
        merged.direct_upload_enabled = data.direct_upload_enabled;
      } else if (typeof data?.fdb_direct_upload_enabled === 'boolean') {
        merged.fdb_direct_upload_enabled = data.fdb_direct_upload_enabled;
      } else if (typeof data?.direct_oss_upload_enabled === 'boolean') {
        merged.direct_oss_upload_enabled = data.direct_oss_upload_enabled;
      }
      if (typeof data?.direct_upload_min_bytes === 'number') {
        merged.direct_upload_min_bytes = data.direct_upload_min_bytes;
      } else if (typeof data?.fdb_direct_upload_min_bytes === 'number') {
        merged.fdb_direct_upload_min_bytes = data.fdb_direct_upload_min_bytes;
      }
      if (typeof data?.direct_upload_chunk_bytes === 'number') {
        merged.direct_upload_chunk_bytes = data.direct_upload_chunk_bytes;
      } else if (typeof data?.fdb_direct_upload_chunk_bytes === 'number') {
        merged.fdb_direct_upload_chunk_bytes = data.fdb_direct_upload_chunk_bytes;
      }
      if (typeof data?.direct_upload_concurrency === 'number') {
        merged.direct_upload_concurrency = data.direct_upload_concurrency;
      } else if (typeof data?.fdb_direct_upload_concurrency === 'number') {
        merged.fdb_direct_upload_concurrency = data.fdb_direct_upload_concurrency;
      }
      if (typeof data?.direct_upload_base_url === 'string') {
        merged.direct_upload_base_url = data.direct_upload_base_url;
      } else if (typeof data?.fdb_direct_upload_base_url === 'string') {
        merged.fdb_direct_upload_base_url = data.fdb_direct_upload_base_url;
      }
      if (typeof data?.voice_call_policy === 'string') {
        merged.voice_call_policy = data.voice_call_policy;
      }
      if (typeof data?.allow_incoming_admin_call === 'boolean') {
        merged.allow_incoming_admin_call = data.allow_incoming_admin_call;
      } else if (typeof data?.fdb_allow_incoming_admin_call === 'boolean') {
        merged.fdb_allow_incoming_admin_call = data.fdb_allow_incoming_admin_call;
      }
      if (typeof data?.anti_recall_mode === 'string' && data.anti_recall_mode) {
        merged.anti_recall_mode = data.anti_recall_mode;
      }
      if (typeof data?.anti_recall_policy === 'string' && data.anti_recall_policy) {
        merged.anti_recall_policy = data.anti_recall_policy;
      }
      if (Array.isArray(data?.media_cdn_urls) || typeof data?.media_cdn_urls === 'string') {
        merged.media_cdn_urls = data.media_cdn_urls;
      }
      if (typeof data?.media_cdn_base_url === 'string') {
        merged.media_cdn_base_url = data.media_cdn_base_url;
      } else if (typeof data?.cdn_base_url === 'string') {
        merged.cdn_base_url = data.cdn_base_url;
      }
      if (typeof data?.ai_api_configured === 'boolean') {
        merged.ai_api_configured = data.ai_api_configured;
      }
      if (typeof data?.ai_compose_enabled === 'boolean') {
        merged.ai_compose_enabled = data.ai_compose_enabled;
      }
      if (Object.keys(merged).length > 0) {
        this.applyServerSettings(merged);
      }
    } catch {
      // Quietly keep defaults if server not yet reachable
    }
  }

  public subscribe(listener: Listener): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  private notify(shouldBroadcast = true) {
    const snap = this.getSnapshot();
    this.listeners.forEach((fn) => {
      try {
        fn(snap);
      } catch {
        // ignore listener errors
      }
    });
    if (shouldBroadcast && this.broadcastHandler) {
      try {
        this.broadcastHandler(this.getSyncPayload());
      } catch {
        // ignore broadcast errors
      }
    }
  }
}

export const fdbFeatureFlags = new FdbFeatureFlagStore();

export function useFdbFeatureFlags() {
  const [snap, setSnap] = useState<FdbFeatureSnapshot>(() => fdbFeatureFlags.getSnapshot());

  useEffect(() => {
    setSnap(fdbFeatureFlags.getSnapshot());
    return fdbFeatureFlags.subscribe((next) => setSnap(next));
  }, []);

  const isAllowed = (key: keyof FdbFeatureFlags): boolean => fdbFeatureFlags.isAllowed(key);
  const canAcceptIncomingVoiceCall = (): boolean => fdbFeatureFlags.canAcceptIncomingVoiceCall();
  const shouldHideMemberRevoke = (): boolean => fdbFeatureFlags.shouldHideMemberRevoke();
  const isCurrentUserAdmin = (): boolean => fdbFeatureFlags.isCurrentUserAdmin();
  const isAiComposeEnabled = (): boolean => fdbFeatureFlags.isAiComposeEnabled();

  return {
    flags: snap.flags,
    registrationMode: snap.registrationMode,
    adminBypassFlags: snap.adminBypassFlags,
    currentRole: snap.currentRole,
    isAdmin: snap.isAdmin,
    smsEnabled: snap.smsEnabled,
    smsRegisterRequired: snap.smsRegisterRequired,
    groupMessageRetentionDays: snap.groupMessageRetentionDays,
    privateMessageRetentionDays: snap.privateMessageRetentionDays,
    loginLogoTgsUrl: snap.loginLogoTgsUrl,
    voiceCallPolicy: snap.voiceCallPolicy,
    allowIncomingAdminCall: snap.allowIncomingAdminCall,
    antiRecallMode: snap.antiRecallMode,
    mediaCdnBaseUrl: snap.mediaCdnBaseUrl,
    mediaCdnUrls: snap.mediaCdnUrls,
    storyDailyLimit: snap.storyDailyLimit,
    storyMaxVideoSec: snap.storyMaxVideoSec,
    storyArchiveRetentionDays: snap.storyArchiveRetentionDays,
    storyDefaultNoForwards: snap.storyDefaultNoForwards,
    availableEffects: snap.availableEffects,
    aiApiConfigured: snap.aiApiConfigured,
    aiComposeEnabled: snap.aiComposeEnabled,
    isAllowed,
    isEnabled: isAllowed,
    isCurrentUserAdmin,
    canAcceptIncomingVoiceCall,
    shouldHideMemberRevoke,
    isAiComposeEnabled,
  };
}

/**
 * Returns true if the current user may open a 1v1 DM with a peer under `allow_stranger_dm`
 * and `allow_saved_messages`.
 * Always permits: existing contacts (`isContact`), and system administrators (`isVerified`).
 */
export function canInteractWithPeer(peer?: {
  id?: string;
  isSelf?: boolean;
  isContact?: boolean;
  isVerified?: boolean;
}, currentUserId?: string): boolean {
  if (!peer) return true;
  if (peer.isSelf || (currentUserId && peer.id === currentUserId)) {
    return fdbFeatureFlags.isAllowed('allow_saved_messages');
  }
  if (peer.isContact || peer.isVerified) return true;
  return fdbFeatureFlags.isAllowed('allow_stranger_dm');
}


