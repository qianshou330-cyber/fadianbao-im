// FaDianBao Core HTTP + WebSocket Client & State Bridge for Official Telegram Web A
import type {
  ApiCommentsInfo,
  ApiMessage,
  ApiPrivacyKey,
  ApiTypingStatus,
  ApiUpdate,
  ApiUser,
  ApiUserStatus,
  OnApiUpdate,
  PrivacyVisibility,
} from '../types';
import { MAIN_THREAD_ID } from '../types';
import type {
  GoAuditMessage,
  GoContact,
  GoForumTopic,
  GoGroup,
  GoGroupCallComment,
  GoUploadedMedia,
  GoUser,
  GoWSEvent,
} from './types';

import { IS_SCREEN_LOCKED_CACHE_KEY, SCHEDULED_WHEN_ONLINE } from '../../config';
import { getActions, getGlobal } from '../../global';
import { getCurrentTabId } from '../../util/establishMultitabRole';
import { clearAllMediaCaches, seedMemoryBlob } from '../../util/mediaLoader';
import { updateSessionStorage } from '../../util/multiaccount';
import {
  addSessionStoreChangeListener,
  isEncryptedSessionStoreEnabled,
  isEncryptedSessionStoreHydrated,
  isSessionStoreLocked,
  readSessionValue,
  removeSessionValue,
  writeSessionValue,
} from '../../util/passcode/sessionStore';
import {
  discoverHealthyEndpoint,
  getAllCandidateEndpoints,
  getHealthyMediaCdnUrls,
  getMediaCdnHealthSnapshot,
  getOrCreateInstallId,
  getPlatformTag,
  getServerBaseUrl,
  getWebSocketUrl,
  invokeTauriNativeHttp,
  isMediaCdnHostTripped,
  isTauriRuntime,
  normalizeBaseUrl,
  recordMediaCdnFailure,
  recordMediaCdnSuccess,
  setServerBaseUrl,
} from './endpointRouter';
import { clearAllLocalCache } from './localCache';
import { invalidateMiniAppLaunchCache } from './miniApps';
import {
  clearIdMappings,
  goGroupIdToTgId,
  goMsgIdToTgNum,
  goTopicIdToTgId,
  goUserIdToTgId,
  registerGoUserFdbId,
  tgIdToGoUserId,
  tgMsgNumToGoId,
} from './idMap';
import {
  clearKnownCloseFriends,
  clearKnownContacts,
  clearKnownStoriesHiddenUids,
  clearMediaRegistries,
  decodeBase64OrBytes,
  goStoryIdToNum,
  isoToUnixSec,
  knownContactUids,
  mapGoAuditMessageToApiMessage,
  mapGoGroupCallToApiGroupCall,
  mapGoGroupToApiChat,
  mapGoPollToApiPoll,
  mapGoReactionsToApiReactions,
  mapGoStoryToApiStory,
  mapGoTodoToApiMediaTodo,
  mapGoUserToApiUser,
  mapGoUserToPrivateChat,
  mapGoWelcomeMessageToEphemeralApiMessage,
  mapServerPhoneCallToApiPhoneCall,
  markKnownContact,
  parseGoReactionKey,
  parseServerUnixTimestamp,
  serializeApiReactionToGoKey,
  serverEntitiesToApiEntities,
  setKnownCloseFriends,
  setOnWebPageMapped,
} from './mappers';
import { invalidateRemoteStickerPacksCache } from './stickers';
import { FDB_CLIENT_VERSION, fdbAppUpdater } from './appUpdater';
import { fdbFeatureFlags } from './featureFlags';
import { groupCallMesh } from './groupCallMesh';
import { loadRemoteStickerPacks, resetRemoteStickerPacks } from './stickers';
import { webrtcCallManager } from './webrtcCall';

const STORAGE_TOKEN_KEY = 'fdb_jwt_token';
const STORAGE_USER_KEY = 'fdb_current_user';
const STORAGE_SESSION_ID_KEY = 'fdb_session_id';
export const AUTH_NOTICE_STORAGE_KEY = 'fdb_auth_notice';
const PRESERVED_FDB_KEYS = new Set([
  'fdb_install_id',
  'fdb_server_url',
  'fdb_server_build_default',
  'fdb_route_beacons',
  'fdb_route_revision',
  'fdb_route_doh_hosts',
  'fdb_media_cdn_base_url',
  'fdb_media_cdn_urls',
]);

type SimpleTypingActionType = Exclude<ApiTypingStatus['type'], 'watchingAnimations'>;

export function mapGoTypingActionToApiType(rawAction?: string): SimpleTypingActionType {
  const clean = String(rawAction || '').trim();
  const lower = clean.toLowerCase();
  switch (lower) {
    case 'recordaudio':
    case 'record_audio':
    case 'recording_audio':
    case 'recordvoice':
    case 'record_voice':
    case 'recording_voice':
      return 'recordAudio';
    case 'uploadaudio':
    case 'upload_audio':
    case 'uploading_audio':
      return 'uploadAudio';
    case 'recordvideo':
    case 'record_video':
    case 'recording_video':
      return 'recordVideo';
    case 'uploadvideo':
    case 'upload_video':
    case 'uploading_video':
      return 'uploadVideo';
    case 'uploadphoto':
    case 'upload_photo':
    case 'uploading_photo':
      return 'uploadPhoto';
    case 'uploadfile':
    case 'upload_file':
    case 'uploading_file':
    case 'uploaddocument':
    case 'upload_document':
    case 'uploading_document':
      return 'uploadFile';
    case 'recordround':
    case 'record_round':
    case 'recording_round':
    case 'recordvideonote':
    case 'record_video_note':
    case 'recording_video_note':
      return 'recordRound';
    case 'uploadround':
    case 'upload_round':
    case 'uploading_round':
    case 'uploadvideonote':
    case 'upload_video_note':
      return 'uploadRound';
    case 'choosesticker':
    case 'choose_sticker':
    case 'choosing_sticker':
      return 'chooseSticker';
    case 'chooselocation':
    case 'choose_location':
    case 'geo':
    case 'location':
      return 'chooseLocation';
    case 'choosecontact':
    case 'choose_contact':
    case 'contact':
      return 'chooseContact';
    case 'playinggame':
    case 'playing_game':
    case 'game':
      return 'playingGame';
    default:
      return 'typing';
  }
}
const WS_BACKOFF_CAPS_MS = [1000, 2000, 4000, 8000, 15000, 30000];
const MAX_CACHED_CHATS = 50;
const MAX_CACHED_MSGS_PER_CHAT = 200;
const MAX_RAW_MSGS = 10000;
const MAX_SHA256_BYTES = 64 * 1024 * 1024;
const OSS_DIRECT_CORS_FALLBACK_TTL_MS = 10 * 60 * 1000;
const CHUNK_RETRY_BACKOFF_MS = [600, 1500, 3000];
const PRESIGN_BATCH_SIZE = 32;

export interface UploadPosterMeta {
  poster?: Blob;
  width?: number;
  height?: number;
  duration?: number;
}

export type UploadPosterInput = Blob | Promise<Blob | UploadPosterMeta | undefined>;

class ChunkedUploadUnsupportedError extends Error {
  constructor(message = 'chunked upload unsupported') {
    super(message);
    this.name = 'ChunkedUploadUnsupportedError';
  }
}

async function computeBlobSha256Hex(file: Blob): Promise<string> {
  if (!file || file.size <= 0 || file.size > MAX_SHA256_BYTES) {
    return '';
  }
  if (typeof crypto === 'undefined' || !crypto.subtle || typeof crypto.subtle.digest !== 'function') {
    return '';
  }
  try {
    const buf = await file.arrayBuffer();
    const hashBuf = await crypto.subtle.digest('SHA-256', buf);
    const bytes = new Uint8Array(hashBuf);
    let hex = '';
    for (let i = 0; i < bytes.length; i += 1) {
      hex += bytes[i].toString(16).padStart(2, '0');
    }
    return hex;
  } catch {
    return '';
  }
}

async function blobToBase64(blob: Blob): Promise<string> {
  if (!blob || blob.size <= 0) return '';
  try {
    const buf = await blob.arrayBuffer();
    const bytes = new Uint8Array(buf);
    const chunkSize = 0x8000;
    const chunks: string[] = [];
    for (let i = 0; i < bytes.length; i += chunkSize) {
      const sub = bytes.subarray(i, Math.min(i + chunkSize, bytes.length));
      let s = '';
      for (let j = 0; j < sub.length; j += 1) {
        s += String.fromCharCode(sub[j]);
      }
      chunks.push(s);
    }
    return btoa(chunks.join(''));
  } catch {
    return '';
  }
}

function unwrapPosterMeta(val: Blob | UploadPosterMeta | undefined): UploadPosterMeta {
  if (!val) return {};
  if (val instanceof Blob) {
    return { poster: val };
  }
  return val;
}

function normalizeEtagValue(raw?: string | null): string {
  const trimmed = String(raw || '').trim();
  if (!trimmed) return '';
  return trimmed.replace(/^"+|"+$/g, '');
}

function parsePresignedUrlMap(raw: any): Map<number, string> {
  const out = new Map<number, string>();
  if (!raw) return out;
  if (Array.isArray(raw)) {
    raw.forEach((item, idx) => {
      if (typeof item === 'string' && item.trim()) {
        out.set(idx + 1, item.trim());
      } else if (item && typeof item === 'object') {
        const partNum = Number(item.part_number ?? item.part ?? item.partNumber ?? (idx + 1));
        const url = String(item.url || item.presigned_url || '').trim();
        if (Number.isFinite(partNum) && partNum >= 1 && url) {
          out.set(Math.floor(partNum), url);
        }
      }
    });
    return out;
  }
  if (typeof raw === 'object') {
    for (const [k, v] of Object.entries(raw)) {
      const partNum = Number(k);
      const url = typeof v === 'string' ? v.trim() : '';
      if (Number.isFinite(partNum) && partNum >= 1 && url) {
        out.set(Math.floor(partNum), url);
      }
    }
  }
  return out;
}

function extractUploadedMediaFromPayload(
  data: any,
  fallbackName: string,
  fallbackMime: string,
  fallbackSize: number,
): GoUploadedMedia | undefined {
  if (!data || typeof data !== 'object') return undefined;
  const candidate = (data.file && typeof data.file === 'object')
    ? data.file
    : (data.media && typeof data.media === 'object')
      ? data.media
      : ((data.file_id || data.url) ? data : undefined);
  if (!candidate || (!candidate.file_id && !candidate.url)) return undefined;
  return {
    ...candidate,
    file_id: String(candidate.file_id || ''),
    url: String(candidate.url || ''),
    file_name: String(candidate.file_name || fallbackName),
    mime_type: String(candidate.mime_type || fallbackMime || 'application/octet-stream'),
    size_bytes: Number(candidate.size_bytes || fallbackSize || 0),
  };
}

function buildCdnChunkPartUrl(
  uploadBase: string,
  uploadId: string,
  partNumber: number,
  template?: string,
): string {
  const cleanBase = normalizeBaseUrl(uploadBase);
  const rawTpl = String(template || '').trim();
  if (rawTpl) {
    let resolved = rawTpl
      .replace(/\{upload_id\}/gi, encodeURIComponent(uploadId))
      .replace(/\{part_number\}|\{part\}/gi, String(partNumber));
    if (resolved.startsWith('/')) {
      resolved = `${cleanBase}${resolved}`;
    }
    if (!/[?&](?:part|part_number)=/i.test(resolved)) {
      const sep = resolved.includes('?') ? '&' : '?';
      resolved = `${resolved}${sep}part=${partNumber}`;
    }
    return resolved;
  }
  return `${cleanBase}/api/v1/media/upload/part?upload_id=${encodeURIComponent(uploadId)}&part=${partNumber}`;
}

export class FdbApiError extends Error {
  public status: number;
  public code: string;
  public data: any;

  constructor(message: string, status: number, code = '', data: any = {}) {
    super(message);
    this.name = 'FdbApiError';
    this.status = status;
    this.code = code;
    this.data = data;
  }
}

export interface AuthCredentials {
  username: string;
  password: string;
  nickname?: string;
  phone?: string;
  smsCode?: string;
  inviteCode?: string;
  serverUrl?: string;
}

export interface GroupCallCommentItem {
  id: string;
  callId: string;
  fromUid: string;
  fromName: string;
  fromAdmin?: boolean;
  text: string;
  date: number;
  isEmojiOnly?: boolean;
}

class FdbClient {
  private onUpdate?: OnApiUpdate;
  private ws?: WebSocket;
  private reconnectTimer?: number;
  private connectTimeoutTimer?: number;
  private pingTimer?: number;
  private pongTimeoutTimer?: number;
  private reconnectAttempts = 0;
  private reconnectCount = 0;
  private wsConnectedAt?: number;
  private lastDisconnectAt?: number;
  private recentErrors: Array<{ ts: string; scope: string; message: string }> = [];
  private consecutiveWsFailures = 0;
  private consecutive1006Count = 0;
  private needsMeRetry = false;
  private isSigningOut = false;
  public voluntaryLogoutInFlight = false;
  private meRefreshTimer?: number;
  private closedManually = false;
  private hasConnectedOnce = false;
  private isMarkedConnecting = false;
  private ossDirectCorsFallbackUntil = 0;
  private pendingClientMsgs = new Map<string, {
    chatId: string;
    localId: number;
    voiceBlob?: Blob;
    consumedByWs?: boolean;
  }>();

  // v3.1: 16ms RAF batch coalescing queue & viewport presence subscription
  private pendingUpdates: ApiUpdate[] = [];
  private rafScheduled = false;
  private subscribedPresenceUids: string[] = [];
  private presenceSubTimer?: number;
  public activeChatPeer?: { tgChatId: string; channelId: string; channelType: 1 | 2 };

  public token = '';
  public sessionId = '';
  public currentUser?: GoUser;
  public antiRecallPolicy = 'all_users';
  public pending2FAToken = '';
  public pending2FAHint = '';
  public pending2FAServerUrl?: string;

  // Local caches with LRU bounds for 50K+ scale
  public usersByUid = new Map<string, GoUser | GoContact>();
  public groupsById = new Map<string, GoGroup>();
  public blockedUids = new Set<string>();
  public messagesByChatTgId = new Map<string, Map<number, ApiMessage>>();
  public rawMessagesByGoId = new Map<string, GoAuditMessage>();
  public typingTimers = new Map<string, number>();
  public aiStylesByChatId = new Map<string, any>();
  public privacyCacheInvalidatedAt = 0;

  public clearPending2FA() {
    this.pending2FAToken = '';
    this.pending2FAHint = '';
    this.pending2FAServerUrl = undefined;
  }

  private groupCallCommentsByCallId = new Map<string, GroupCallCommentItem[]>();
  private groupCallCommentListeners = new Set<(callId: string, comments: GroupCallCommentItem[]) => void>();

  public getGroupCallComments(callId: string): GroupCallCommentItem[] {
    if (!callId || !fdbFeatureFlags.isAllowed('allow_group_call_comments')) return [];
    return this.groupCallCommentsByCallId.get(callId) || [];
  }

  public subscribeGroupCallComments(
    listener: (callId: string, comments: GroupCallCommentItem[]) => void,
  ): () => void {
    this.groupCallCommentListeners.add(listener);
    return () => {
      this.groupCallCommentListeners.delete(listener);
    };
  }

  private notifyGroupCallComments(callId: string) {
    const list = this.getGroupCallComments(callId);
    this.groupCallCommentListeners.forEach((fn) => {
      try {
        fn(callId, list);
      } catch {
        // ignore listener errors
      }
    });
  }

  private normalizeGroupCallCommentItem(
    raw: Partial<GoGroupCallComment> & Record<string, any>,
    fallbackCallId?: string,
  ): GroupCallCommentItem | undefined {
    const callId = String(raw.call_id || raw.callId || fallbackCallId || '').trim();
    const text = String(raw.message_text || raw.text || raw.message || '').trim();
    if (!callId || !text) return undefined;
    const rawId = raw.id ?? raw.comment_id ?? raw.message_id;
    const id = (rawId !== undefined && rawId !== null && String(rawId).trim() !== '')
      ? String(rawId).trim()
      : `${Date.now()}_${Math.random().toString(36).slice(2, 7)}`;
    const fromUid = String(raw.from_uid || raw.fromUid || raw.uid || '').trim();
    const cachedUser = fromUid ? this.usersByUid.get(fromUid) : undefined;
    const fromName = String(
      raw.from_name || raw.fromName || cachedUser?.nickname || cachedUser?.username || fromUid || '成员',
    ).trim();
    const fromAdmin = Boolean(raw.from_admin ?? raw.fromAdmin);
    const date = parseServerUnixTimestamp(raw.date ?? raw.created_at, Math.floor(Date.now() / 1000));
    const isEmojiOnly = /^[\p{Extended_Pictographic}\uFE0F\u200D\s]{1,8}$/u.test(text);
    return {
      id,
      callId,
      fromUid,
      fromName,
      fromAdmin,
      text,
      date,
      isEmojiOnly,
    };
  }

  public pushGroupCallComment(raw: Partial<GoGroupCallComment> & Record<string, any>) {
    if (!fdbFeatureFlags.isAllowed('allow_group_call_comments')) return;
    const item = this.normalizeGroupCallCommentItem(raw);
    if (!item) return;
    const existing = this.groupCallCommentsByCallId.get(item.callId) || [];
    if (existing.some((c) => c.id === item.id)) return;
    const next = [...existing, item].slice(-60);
    this.groupCallCommentsByCallId.set(item.callId, next);
    this.notifyGroupCallComments(item.callId);
  }

  public hydrateGroupCallComments(
    callId: string,
    rawList: Array<Partial<GoGroupCallComment> & Record<string, any>>,
  ) {
    const cleanCallId = String(callId || '').trim();
    if (!cleanCallId || !fdbFeatureFlags.isAllowed('allow_group_call_comments')) return;
    const byId = new Map<string, GroupCallCommentItem>();
    const existing = this.groupCallCommentsByCallId.get(cleanCallId) || [];
    for (const item of existing) {
      byId.set(item.id, item);
    }
    for (const raw of rawList) {
      const normalized = this.normalizeGroupCallCommentItem(raw, cleanCallId);
      if (normalized) {
        byId.set(normalized.id, normalized);
      }
    }
    const merged = Array.from(byId.values())
      .sort((a, b) => (a.date - b.date) || ((Number(a.id) || 0) - (Number(b.id) || 0)))
      .slice(-60);
    this.groupCallCommentsByCallId.set(cleanCallId, merged);
    this.notifyGroupCallComments(cleanCallId);
  }

  public removeGroupCallComments(callId: string, ids: Array<string | number>) {
    if (!callId || !ids.length) return;
    const removeSet = new Set(ids.map((v) => String(v)));
    const existing = this.groupCallCommentsByCallId.get(callId);
    if (!existing) return;
    const next = existing.filter((c) => !removeSet.has(String(c.id)));
    this.groupCallCommentsByCallId.set(callId, next);
    this.notifyGroupCallComments(callId);
  }

  public clearGroupCallComments(callId?: string) {
    if (callId) {
      this.groupCallCommentsByCallId.delete(callId);
      this.notifyGroupCallComments(callId);
      return;
    }
    const keys = Array.from(this.groupCallCommentsByCallId.keys());
    this.groupCallCommentsByCallId.clear();
    keys.forEach((k) => this.notifyGroupCallComments(k));
  }

  private static readonly LOCAL_DRAFT_ECHO_TTL_MS = 5000;
  private static readonly MAX_LOCAL_DRAFT_WRITES_PER_CHAT = 16;
  private recentLocalDraftWrites = new Map<string, Array<{ fingerprint: string; ts: number }>>();

  private buildDraftFingerprint(text: string, replyToMsgId?: string): string {
    return `${text || ''}\0${String(replyToMsgId || '').trim()}`;
  }

  public recordLocalDraftWrite(tgChatId: string, text: string, replyToMsgId?: string) {
    if (!tgChatId) return;
    const now = Date.now();
    const cutoff = now - FdbClient.LOCAL_DRAFT_ECHO_TTL_MS;
    const list = (this.recentLocalDraftWrites.get(tgChatId) || []).filter((e) => e.ts >= cutoff);
    list.push({ fingerprint: this.buildDraftFingerprint(text, replyToMsgId), ts: now });
    if (list.length > FdbClient.MAX_LOCAL_DRAFT_WRITES_PER_CHAT) {
      list.splice(0, list.length - FdbClient.MAX_LOCAL_DRAFT_WRITES_PER_CHAT);
    }
    this.recentLocalDraftWrites.set(tgChatId, list);
  }

  private consumeLocalDraftEcho(tgChatId: string, text: string, replyToMsgId?: string): boolean {
    const entries = this.recentLocalDraftWrites.get(tgChatId);
    if (!entries?.length) return false;
    const now = Date.now();
    const cutoff = now - FdbClient.LOCAL_DRAFT_ECHO_TTL_MS;
    const active = entries.filter((e) => e.ts >= cutoff);
    const fp = this.buildDraftFingerprint(text, replyToMsgId);
    const matchIdx = active.findIndex((e) => e.fingerprint === fp);
    if (matchIdx === -1) {
      if (active.length) this.recentLocalDraftWrites.set(tgChatId, active);
      else this.recentLocalDraftWrites.delete(tgChatId);
      return false;
    }
    active.splice(matchIdx, 1);
    if (active.length) this.recentLocalDraftWrites.set(tgChatId, active);
    else this.recentLocalDraftWrites.delete(tgChatId);
    return true;
  }

  constructor() {
    this.restoreFromStorage();
    setOnWebPageMapped((webPage) => {
      this.enqueueEmit({
        '@type': 'updateWebPage',
        webPage,
      });
    });
    const fetchIce = async () => {
      const res = await this.apiFetch<{ ice_servers?: RTCIceServer[] }>('/api/v1/calls/ice-servers');
      return res?.ice_servers || [
        { urls: 'stun:stun.miwifi.com:3478' },
        { urls: 'stun:stun.qq.com:3478' },
        { urls: 'stun:stun.chat.bilibili.com:3478' },
      ];
    };
    webrtcCallManager.configure(
      async (targetUid, payload) => {
        await this.apiFetch('/api/v1/calls/signal', {
          method: 'POST',
          body: JSON.stringify({ target_uid: targetUid, payload }),
        });
      },
      fetchIce,
    );
    groupCallMesh.configure({
      sendSignal: async (callId, toUid, signalType, payload) => {
        await this.apiFetch(`/api/v1/calls/group/${encodeURIComponent(callId)}/signal`, {
          method: 'POST',
          body: JSON.stringify({ to_uid: toUid, signal_type: signalType, payload }),
        });
      },
      fetchIceServers: fetchIce,
      tgToUid: (tgId) => tgIdToGoUserId(tgId),
      uidToTg: (uid) => goUserIdToTgId(uid),
      joinSfu: async (groupId, sdpOffer, callId, opts) => {
        try {
          return await this.apiFetch<{ sfu_enabled?: boolean; sdp_answer?: string; answer?: string; sdp?: string }>(
            `/api/v1/groups/${encodeURIComponent(groupId)}/call/sfu-join`,
            {
              method: 'POST',
              body: JSON.stringify({
                call_id: callId,
                sdp_offer: sdpOffer,
                offer: sdpOffer,
                sdp: sdpOffer,
                has_video: Boolean(opts?.hasVideo),
                has_presentation: Boolean(opts?.hasPresentation),
              }),
            },
          );
        } catch {
          return { sfu_enabled: false };
        }
      },
      renegotiateSfu: async (groupId, sdpOffer, callId, opts) => {
        try {
          return await this.apiFetch<{ sfu_enabled?: boolean; sdp_answer?: string; answer?: string; sdp?: string }>(
            `/api/v1/groups/${encodeURIComponent(groupId)}/call/sfu-renegotiate`,
            {
              method: 'POST',
              body: JSON.stringify({
                call_id: callId,
                type: 'offer',
                sdp: sdpOffer,
                sdp_offer: sdpOffer,
                offer: sdpOffer,
                has_video: Boolean(opts?.hasVideo),
                has_presentation: Boolean(opts?.hasPresentation),
              }),
            },
          );
        } catch {
          return { sfu_enabled: false };
        }
      },
    });

    if (typeof window !== 'undefined') {
      window.addEventListener('storage', (ev) => {
        // When passcode vaulting is active/transitioning, plaintext fdb_* keys are
        // intentionally removed from localStorage and kept inside the encrypted vault;
        // never treat that plaintext cleanup as a cross-tab logout!
        if (this.isPasscodeManagedStorage()) {
          return;
        }
        // Cross-tab logout detection: disconnect WS and clean local session immediately
        const tokenRemoved = (ev.key === STORAGE_TOKEN_KEY && !ev.newValue)
          || (ev.key === null && !localStorage.getItem(STORAGE_TOKEN_KEY));
        if (tokenRemoved) {
          if (this.token || this.ws) {
            this.forceLocalSignOut();
          }
          return;
        }
        if (ev.key === STORAGE_TOKEN_KEY || ev.key === STORAGE_USER_KEY || ev.key === STORAGE_SESSION_ID_KEY) {
          this.restoreFromStorage();
          if (this.currentUser) {
            this.usersByUid.set(this.currentUser.uid, this.currentUser);
            fdbFeatureFlags.setCurrentRole(this.currentUser.role);
          }
        }
      });
      addSessionStoreChangeListener(() => {
        if (!isEncryptedSessionStoreEnabled() || !isEncryptedSessionStoreHydrated()) {
          return;
        }
        const nextToken = readSessionValue(STORAGE_TOKEN_KEY) || '';
        if (!nextToken) {
          if (
            (this.token || this.ws)
            && !this.voluntaryLogoutInFlight
            && !getGlobal().passcode?.isScreenLocked
          ) {
            this.forceLocalSignOut();
          }
          return;
        }
        this.restoreFromStorage();
        if (this.currentUser) {
          this.usersByUid.set(this.currentUser.uid, this.currentUser);
          fdbFeatureFlags.setCurrentRole(this.currentUser.role);
        }
      });
      window.addEventListener('online', () => {
        if (!this.token) return;
        this.reconnectAttempts = 0;
        if (this.needsMeRetry) {
          void this.refreshCurrentUserMe();
        }
        if (this.closedManually) return;
        const ws = this.ws;
        if (!ws || ws.readyState === WebSocket.CLOSED || ws.readyState === WebSocket.CLOSING) {
          this.connectWS();
          return;
        }
        if (ws.readyState === WebSocket.OPEN) {
          // Immediately probe live socket after network recovery and catch up any missed messages;
          // receiving pong or any frame clears connectionStateConnecting back to connectionStateReady.
          try {
            ws.send(JSON.stringify({ type: 'ping' }));
            if (this.pongTimeoutTimer) window.clearTimeout(this.pongTimeoutTimer);
            this.pongTimeoutTimer = window.setTimeout(() => {
              if (this.ws !== ws) return;
              this.recordDiagnosticError('ws', 'online_probe_timeout');
              try {
                this.ws?.close(4000, 'online_probe_timeout');
              } catch {
                // ignore
              }
            }, 4000);
          } catch {
            this.connectWS();
            return;
          }
          void this.syncActiveChatGap();
        }
      });
      window.addEventListener('offline', () => {
        if (this.reconnectTimer) {
          window.clearTimeout(this.reconnectTimer);
          this.reconnectTimer = undefined;
        }
        if (this.token) {
          this.isMarkedConnecting = true;
          this.emit({
            '@type': 'updateConnectionState',
            connectionState: 'connectionStateConnecting',
          });
        }
      });
      if (typeof document !== 'undefined') {
        document.addEventListener('visibilitychange', () => {
          if (document.hidden || !this.token || this.closedManually) return;
          if (typeof navigator !== 'undefined' && navigator.onLine === false) return;
          const ws = this.ws;
          if (!ws || ws.readyState === WebSocket.CLOSED || ws.readyState === WebSocket.CLOSING) {
            this.reconnectAttempts = 0;
            this.connectWS();
            return;
          }
          if (ws.readyState === WebSocket.OPEN) {
            // Immediate foreground health probe to catch half-open NAT sockets after sleep/background
            try {
              ws.send(JSON.stringify({ type: 'ping' }));
              if (this.pongTimeoutTimer) window.clearTimeout(this.pongTimeoutTimer);
              this.pongTimeoutTimer = window.setTimeout(() => {
                if (this.ws !== ws) return;
                this.recordDiagnosticError('ws', 'foreground_probe_timeout');
                try {
                  this.ws?.close(4000, 'foreground_probe_timeout');
                } catch {
                  // ignore
                }
              }, 5000);
            } catch {
              this.connectWS();
            }
          }
        });
      }
    }
  }

  public recordDiagnosticError(scope: string, rawMessage: string) {
    const redacted = String(rawMessage || '')
      .replace(/Bearer\s+[A-Za-z0-9._-]+/gi, 'Bearer [REDACTED]')
      .replace(/([?&](?:token|sig|ticket|auth|password|code|phone)=)[^&\s]+/gi, '$1[REDACTED]')
      .replace(/\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b/g, '[JWT_REDACTED]')
      .replace(/(?<!\d)(?:\+?86[- ]?)?1[3-9]\d{9}(?!\d)/g, '[PHONE_REDACTED]')
      .slice(0, 240);
    this.recentErrors.push({
      ts: new Date().toISOString(),
      scope: String(scope || 'client').slice(0, 40),
      message: redacted,
    });
    if (this.recentErrors.length > 50) {
      this.recentErrors.splice(0, this.recentErrors.length - 50);
    }
  }

  public getDiagnosticsSnapshot() {
    const wsStateNames = ['CONNECTING', 'OPEN', 'CLOSING', 'CLOSED'];
    let serverOrigin = '';
    try {
      serverOrigin = new URL(getServerBaseUrl()).origin;
    } catch {
      serverOrigin = '';
    }
    return {
      exportedAt: new Date().toISOString(),
      appVersion: FDB_CLIENT_VERSION,
      platform: getPlatformTag(),
      isTauri: isTauriRuntime(),
      userAgent: typeof navigator !== 'undefined' ? navigator.userAgent : '',
      online: typeof navigator !== 'undefined' ? navigator.onLine : true,
      serverOrigin,
      wsState: this.ws ? (wsStateNames[this.ws.readyState] || String(this.ws.readyState)) : 'NONE',
      wsConnectedAt: this.wsConnectedAt ? new Date(this.wsConnectedAt).toISOString() : undefined,
      lastDisconnectAt: this.lastDisconnectAt ? new Date(this.lastDisconnectAt).toISOString() : undefined,
      reconnectCount: this.reconnectCount,
      cdnHealth: getMediaCdnHealthSnapshot(),
      recentErrors: [...this.recentErrors],
    };
  }

  public beginVoluntaryLogout() {
    this.voluntaryLogoutInFlight = true;
    try {
      sessionStorage.removeItem(AUTH_NOTICE_STORAGE_KEY);
    } catch {
      // ignore
    }
  }

  public registerPendingClientMsg(
    clientMsgId: string,
    info: { chatId: string; localId: number; voiceBlob?: Blob },
  ) {
    if (!clientMsgId) return;
    this.pendingClientMsgs.set(clientMsgId, { ...info, consumedByWs: false });
  }

  public getPendingClientMsg(clientMsgId: string) {
    return this.pendingClientMsgs.get(clientMsgId);
  }

  public clearPendingClientMsg(clientMsgId: string) {
    this.pendingClientMsgs.delete(clientMsgId);
  }

  private isPasscodeManagedStorage(): boolean {
    try {
      if (isEncryptedSessionStoreEnabled() || isSessionStoreLocked()) return true;
      const passcode = getGlobal()?.passcode;
      if (passcode?.isScreenLocked || passcode?.hasPasscode) return true;
      return Boolean(localStorage.getItem(IS_SCREEN_LOCKED_CACHE_KEY));
    } catch {
      return false;
    }
  }

  private writeAuthSessionValues(entries: Record<string, string | undefined>) {
    try {
      const pairs = Object.entries(entries);
      if (!pairs.length) return;
      pairs.forEach(([key, value]) => {
        if (value === undefined) {
          removeSessionValue(key);
        } else {
          writeSessionValue(key, value);
        }
      });
      if (isEncryptedSessionStoreEnabled()) {
        // Persist dirty sessionStore keys into encrypted IDB vault and notify sibling tabs
        void updateSessionStorage(() => undefined).catch(() => undefined);
      }
    } catch {
      // ignore storage quota errors
    }
  }

  public syncFromStorageIfNeeded() {
    try {
      const storedToken = readSessionValue(STORAGE_TOKEN_KEY) || '';
      if (storedToken && storedToken !== this.token) {
        this.restoreFromStorage();
        if (this.currentUser) {
          this.usersByUid.set(this.currentUser.uid, this.currentUser);
          fdbFeatureFlags.setCurrentRole(this.currentUser.role);
          mapGoUserToApiUser(this.currentUser, this.currentUser.uid);
        }
      }
    } catch {
      // ignore
    }
  }

  public async hydrateReadOnlySession(onUpdate?: OnApiUpdate) {
    if (onUpdate && !this.onUpdate) {
      this.onUpdate = onUpdate;
    }
    this.voluntaryLogoutInFlight = false;
    this.restoreFromStorage();
    void fdbFeatureFlags.fetchPublicConfig();
    if (!this.token) return;

    if (this.currentUser) {
      this.usersByUid.set(this.currentUser.uid, this.currentUser);
      fdbFeatureFlags.setCurrentRole(this.currentUser.role);
      mapGoUserToApiUser(this.currentUser, this.currentUser.uid);
    }
    // Hydrate HTTP state (idMap / contacts / stickers / feature flags) cleanly without opening a duplicate WS
    void this.refreshContactsCache();
    void loadRemoteStickerPacks({
      force: false,
      fetcher: () => this.apiFetch('/api/v1/stickers/packs'),
      baseUrl: getServerBaseUrl(),
    });
  }

  private restoreFromStorage() {
    try {
      this.token = readSessionValue(STORAGE_TOKEN_KEY) || '';
      this.sessionId = readSessionValue(STORAGE_SESSION_ID_KEY) || '';
      const rawUser = readSessionValue(STORAGE_USER_KEY);
      if (rawUser) {
        this.currentUser = JSON.parse(rawUser) as GoUser;
        if (this.currentUser?.uid && this.currentUser.fdb_id) {
          registerGoUserFdbId(this.currentUser.uid, this.currentUser.fdb_id);
        }
      } else if (!this.token) {
        this.currentUser = undefined;
      }
    } catch {
      // ignore
    }
  }

  private saveAuthToStorage(token: string, user: GoUser, sessionId?: string) {
    this.token = token;
    this.currentUser = user;
    if (user?.uid && user.fdb_id) {
      registerGoUserFdbId(user.uid, user.fdb_id);
    }
    if (sessionId) this.sessionId = sessionId;
    const entries: Record<string, string | undefined> = {
      [STORAGE_TOKEN_KEY]: token,
      [STORAGE_USER_KEY]: JSON.stringify(user),
    };
    if (sessionId) {
      entries[STORAGE_SESSION_ID_KEY] = sessionId;
    }
    this.writeAuthSessionValues(entries);
  }

  public buildPeerSettings(uid: string | undefined) {
    if (!uid) {
      return {
        canAddContact: false,
        canBlockContact: false,
        canReportSpam: false,
      };
    }
    const myUid = this.currentUser?.uid;
    const isSelf = Boolean(myUid && uid === myUid);
    const isSystemOrMiniApp = uid === '777000'
      || uid === 'sys_777000'
      || uid.startsWith('miniapp_')
      || uid.startsWith('bot_');
    const cached = this.usersByUid.get(uid) as GoUser | undefined;
    const isContact = cached?.is_contact !== undefined
      ? Boolean(cached.is_contact)
      : knownContactUids.has(uid);
    const isStranger = !isContact && !isSelf && !isSystemOrMiniApp;
    return {
      canAddContact: isStranger && fdbFeatureFlags.isAllowed('allow_add_contact'),
      canBlockContact: isStranger,
      canReportSpam: isStranger && fdbFeatureFlags.isAllowed('allow_user_reports'),
    };
  }

  public ensureChatListedInActive(chatId: string) {
    if (!chatId) return;
    const global = getGlobal();
    const activeIds = global?.chats?.listIds?.active;
    const archivedIds = global?.chats?.listIds?.archived;
    const existingChat = global?.chats?.byId?.[chatId];
    const isAlreadyListed = Boolean(
      activeIds?.includes(chatId) || archivedIds?.includes(chatId),
    );

    if (!existingChat) {
      const uid = tgIdToGoUserId(chatId);
      const cachedUser = uid ? this.usersByUid.get(uid) : undefined;
      if (cachedUser) {
        const chat = mapGoUserToPrivateChat(cachedUser, this.currentUser?.uid, true);
        this.emit({
          '@type': 'updateChat',
          id: chat.id,
          chat,
          noTopChatsRequest: true,
        });
      }
    } else if (!existingChat.isListed) {
      this.emit({
        '@type': 'updateChat',
        id: chatId,
        chat: { isListed: true },
        noTopChatsRequest: true,
      });
    }

    if (activeIds && !isAlreadyListed) {
      this.emit({
        '@type': 'updateChatListType',
        id: chatId,
        folderId: 0,
      });
      this.emit({
        '@type': 'updateThreadInfo',
        threadInfo: {
          isCommentsInfo: false,
          chatId,
          threadId: MAIN_THREAD_ID,
        },
      });
    }
  }

  public clearInMemoryAuthState() {
    this.token = '';
    this.sessionId = '';
    this.currentUser = undefined;
    this.activeChatPeer = undefined;
    this.needsMeRetry = false;
    this.hasConnectedOnce = false;
    if (this.meRefreshTimer) {
      window.clearTimeout(this.meRefreshTimer);
      this.meRefreshTimer = undefined;
    }
    this.peerProfileRefreshTimers.forEach((timerId) => {
      window.clearTimeout(timerId);
    });
    this.peerProfileRefreshTimers.clear();
    try { webrtcCallManager.hangUp(); } catch { /* ignore */ }
    try { groupCallMesh.leave(); } catch { /* ignore */ }
    try { fdbAppUpdater.stopMonitor(false); } catch { /* ignore */ }
    try { clearAllMediaCaches(); } catch { /* ignore */ }
    try { clearMediaRegistries(); } catch { /* ignore */ }
    this.typingTimers.forEach((timerId) => {
      window.clearTimeout(timerId);
    });
    this.typingTimers.clear();
    this.usersByUid.clear();
    this.groupsById.clear();
    this.blockedUids.clear();
    this.messagesByChatTgId.clear();
    this.rawMessagesByGoId.clear();
    this.pendingClientMsgs.clear();
    this.recentLocalDraftWrites.clear();
    clearKnownContacts();
    clearKnownCloseFriends();
    clearKnownStoriesHiddenUids();
    fdbFeatureFlags.setCurrentRole('member');
    clearIdMappings();
    resetRemoteStickerPacks();
    void clearAllLocalCache();
  }

  public clearAuthStorage() {
    this.clearInMemoryAuthState();
    this.writeAuthSessionValues({
      [STORAGE_TOKEN_KEY]: undefined,
      [STORAGE_USER_KEY]: undefined,
      [STORAGE_SESSION_ID_KEY]: undefined,
    });
    try {
      localStorage.removeItem(STORAGE_TOKEN_KEY);
      localStorage.removeItem(STORAGE_USER_KEY);
      localStorage.removeItem(STORAGE_SESSION_ID_KEY);
      const keysToRemove: string[] = [];
      for (let i = 0; i < localStorage.length; i += 1) {
        const k = localStorage.key(i);
        if (!k) continue;
        if (
          (k.startsWith('fdb_') && !PRESERVED_FDB_KEYS.has(k))
          || k === 'tt-global-state'
          || k.startsWith('tt-global-state-')
          || k === 'user_auth'
          || /^account\d+$/.test(k)
        ) {
          keysToRemove.push(k);
        }
      }
      keysToRemove.forEach((k) => {
        try { localStorage.removeItem(k); } catch { /* ignore */ }
      });
    } catch {
      // ignore
    }
  }

  public forceLocalSignOut(noticeMsg?: string) {
    if (this.isSigningOut) return;
    this.isSigningOut = true;
    if (noticeMsg) {
      try {
        sessionStorage.setItem(AUTH_NOTICE_STORAGE_KEY, noticeMsg);
      } catch {
        // ignore
      }
    }
    this.disconnectWS();
    this.clearAuthStorage();
    // Triggers full actions.signOut({ forceInitApi: true }) in apiUpdaters/initial.ts
    // so Redux state, tt-global-state, and all caches are 100% wiped immediately!
    this.emit({
      '@type': 'updateConnectionState',
      connectionState: 'connectionStateBroken',
    });
    this.emit({
      '@type': 'updateAuthorizationState',
      authorizationState: 'authorizationStateWaitPhoneNumber',
    });
  }

  private peerProfileRefreshTimers = new Map<string, number>();

  private scheduleMeRefresh() {
    if (!this.token) return;
    if (this.meRefreshTimer) window.clearTimeout(this.meRefreshTimer);
    this.meRefreshTimer = window.setTimeout(() => {
      this.meRefreshTimer = undefined;
      void this.refreshCurrentUserMe();
    }, 350);
  }

  private schedulePeerProfileRefresh(uid: string) {
    if (!this.token || !uid) return;
    const prev = this.peerProfileRefreshTimers.get(uid);
    if (prev) window.clearTimeout(prev);
    const timer = window.setTimeout(() => {
      this.peerProfileRefreshTimers.delete(uid);
      void this.refreshPeerUserProfile(uid);
    }, 200);
    this.peerProfileRefreshTimers.set(uid, timer);
  }

  private async refreshPeerUserProfile(uid: string): Promise<void> {
    if (!this.token || !uid) return;
    try {
      const resp = await this.apiFetch<any>(`/api/v1/users/${encodeURIComponent(uid)}`);
      const fresh: GoUser | undefined = resp?.user || (resp?.uid ? resp : undefined);
      if (fresh?.uid) {
        this.syncUserProfile({
          ...fresh,
          avatar_url: fresh.avatar_url || '',
          avatar_photo_id: fresh.avatar_photo_id || '',
          avatar_video_url: fresh.avatar_video_url || '',
          video_file_id: fresh.video_file_id || '',
          has_video_avatar: Boolean(fresh.has_video_avatar),
          video_start_ts: fresh.video_start_ts ?? fresh.avatar_video_start_ts ?? 0,
        });
      }
    } catch {
      // Ignore transient network errors or 403/404 for deleted/blocked peers
    }
  }

  public async refreshCurrentUserMe(): Promise<boolean> {
    if (!this.token) return false;
    try {
      const me = await this.apiFetch<{ user: GoUser; settings?: any }>('/api/v1/auth/me');
      if (me?.user) {
        this.needsMeRetry = false;
        this.currentUser = me.user;
        fdbFeatureFlags.setCurrentRole(me.user.role);
        if (me.settings) {
          if (me.settings.anti_recall_policy) {
            this.antiRecallPolicy = me.settings.anti_recall_policy;
          }
          fdbFeatureFlags.applyServerSettings(me.settings);
        }
        this.saveAuthToStorage(this.token, me.user, this.sessionId);
        this.syncUserProfile(me.user);
        return true;
      }
    } catch {
      // Explicit 401/403 ACCOUNT_FROZEN/ACCOUNT_BANNED are already handled inside apiFetch via forceLocalSignOut.
      // Transient errors keep session alive and retry on next reconnect/online!
    }
    return false;
  }

  public isAuthenticated(): boolean {
    return Boolean(this.token && this.currentUser);
  }

  public setUpdateHandler(handler: OnApiUpdate) {
    this.onUpdate = handler;
  }

  public emit(update: ApiUpdate) {
    if (!this.onUpdate) return;
    try {
      this.onUpdate(update);
    } catch (err) {
      // eslint-disable-next-line no-console
      console.warn('[FaDianBao] Update handler error:', err);
    }
  }

  public showToast(message: string) {
    if (!message) return;
    this.emit({
      '@type': 'fdbToast',
      message,
    } as any);
  }

  public markGroupMembershipRevoked(groupId: string, toastMessage?: string) {
    const cleanGid = String(groupId || '').trim();
    if (!cleanGid) return;
    const tgChatId = goGroupIdToTgId(cleanGid);
    this.groupsById.delete(cleanGid);
    this.emit({
      '@type': 'updateChat',
      id: tgChatId,
      chat: {
        isNotJoined: true,
        isForbidden: true,
        isOwner: undefined,
        adminRights: undefined,
        currentUserBannedRights: {
          sendMessages: true,
          sendMedia: true,
          sendStickers: true,
          sendGifs: true,
          sendGames: true,
          sendInline: true,
          embedLinks: true,
          sendPolls: true,
          changeInfo: true,
          inviteUsers: true,
          pinMessages: true,
          manageTopics: true,
          sendPhotos: true,
          sendVideos: true,
          sendRoundvideos: true,
          sendAudios: true,
          sendVoices: true,
          sendDocs: true,
          sendPlain: true,
          sendReactions: true,
        },
      },
    });
    if (toastMessage) {
      this.showToast(toastMessage);
    }
  }

  public enqueueEmit(update: ApiUpdate) {
    this.pendingUpdates.push(update);
    if (this.rafScheduled) return;
    this.rafScheduled = true;
    const flush = () => {
      this.rafScheduled = false;
      const batch = this.pendingUpdates;
      this.pendingUpdates = [];
      for (let i = 0; i < batch.length; i += 1) {
        this.emit(batch[i]);
      }
    };
    if (typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function') {
      window.requestAnimationFrame(flush);
    } else {
      setTimeout(flush, 16);
    }
  }

  public subscribePresence(uids: string[]) {
    const clean = Array.from(new Set(uids.filter((u) => u && u !== this.currentUser?.uid))).slice(0, 100);
    this.subscribedPresenceUids = clean;
    if (this.presenceSubTimer) {
      window.clearTimeout(this.presenceSubTimer);
    }
    this.presenceSubTimer = window.setTimeout(() => {
      if (this.ws?.readyState === WebSocket.OPEN && this.subscribedPresenceUids.length > 0) {
        this.sendWSJson({
          type: 'presence.subscribe',
          uids: this.subscribedPresenceUids,
        });
      }
    }, 120);
  }

  private async executeRawRequest(
    url: string,
    init: RequestInit,
    headers: Headers,
    timeoutMs: number,
  ): Promise<{ status: number; ok: boolean; text: string; refreshToken?: string }> {
    const controller = new AbortController();
    const timer = window.setTimeout(() => controller.abort(), timeoutMs);
    try {
      const res = await fetch(url, { ...init, headers, signal: controller.signal });
      const text = await res.text();
      const refreshToken = res.headers.get('X-Fdb-Refresh-Token') || undefined;
      return { status: res.status, ok: res.ok, text, refreshToken };
    } catch (fetchErr) {
      // Desktop EXE self-healing: when WebView2 fetch fails (Windows proxy/PAC/PNA/CORS),
      // seamlessly fall back to Rust reqwest direct native HTTP!
      if (isTauriRuntime() && !(init.body instanceof FormData)) {
        const hdrObj: Record<string, string> = {};
        headers.forEach((v, k) => { hdrObj[k] = v; });
        const bodyStr = typeof init.body === 'string' ? init.body : undefined;
        const nativeRes = await invokeTauriNativeHttp({
          url,
          method: (init.method || 'GET').toUpperCase(),
          headers: hdrObj,
          body: bodyStr,
          timeoutMs,
          bypassProxy: true,
        });
        if (nativeRes) {
          return {
            status: nativeRes.status,
            ok: nativeRes.status >= 200 && nativeRes.status < 300,
            text: nativeRes.body || '',
            refreshToken: nativeRes.refresh_token || undefined,
          };
        }
      }
      throw fetchErr;
    } finally {
      window.clearTimeout(timer);
    }
  }

  private cloneFormData(src: FormData): FormData {
    const copy = new FormData();
    src.forEach((value, key) => {
      copy.append(key, value);
    });
    return copy;
  }

  private getFormDataApproxBytes(fd: FormData): number {
    let total = 0;
    fd.forEach((value) => {
      if (value instanceof Blob) total += value.size;
      else total += String(value).length;
    });
    return total;
  }

  public async apiFetch<T = any>(path: string, init: RequestInit = {}, overrideBase?: string): Promise<T> {
    const isFormData = init.body instanceof FormData;
    const formDataBytes = isFormData ? this.getFormDataApproxBytes(init.body as FormData) : 0;
    const isLargeUpload = isFormData && formDataBytes > 5 * 1024 * 1024;
    const timeoutMs = isFormData
      ? Math.max(180000, Math.min(1800000, Math.round(formDataBytes / 20000) * 1000))
      : 10000;
    const method = (init.method || 'GET').toUpperCase();
    const canAutoFailover = !path.startsWith('http') && !isLargeUpload && (
      isFormData
      || method === 'GET'
      || path.includes('/auth/login')
      || path.includes('/auth/register')
      || path.includes('/auth/sms/send')
      || path.includes('/auth/sms/login-or-register')
      || path.includes('/auth/2fa/verify')
    );

    const buildHeaders = () => {
      const headers = new Headers(init.headers || {});
      if (this.token && !headers.has('Authorization')) {
        headers.set('Authorization', `Bearer ${this.token}`);
      }
      if (init.body && !isFormData && !headers.has('Content-Type')) {
        headers.set('Content-Type', 'application/json');
      }
      return headers;
    };

    const base = overrideBase || getServerBaseUrl();
    const url = path.startsWith('http') ? path : `${base}${path}`;

    let rawResp: { status: number; ok: boolean; text: string; refreshToken?: string } | undefined;
    try {
      rawResp = await this.executeRawRequest(url, init, buildHeaders(), timeoutMs);
    } catch (firstErr) {
      if (!canAutoFailover) {
        throw firstErr;
      }
      // Auto-race all compiled endpoints + beacons to self-heal stale/unreachable routes (small requests only)!
      const best = await discoverHealthyEndpoint().catch(() => undefined);
      const retryBases: string[] = [];
      const addRetryBase = (candidate?: string) => {
        if (candidate && !retryBases.includes(candidate)) {
          retryBases.push(candidate);
        }
      };
      if (best?.ok && best.url !== base) {
        addRetryBase(best.url);
      }
      for (const cand of getAllCandidateEndpoints()) {
        if (cand !== base) {
          addRetryBase(cand);
        }
      }
      if (best?.ok && best.url === base) {
        addRetryBase(base);
      } else if (retryBases.length === 0) {
        addRetryBase(base);
      }

      let lastErr: unknown = firstErr;
      for (const retryBase of retryBases.slice(0, 3)) {
        try {
          const retryInit: RequestInit = isFormData
            ? { ...init, body: this.cloneFormData(init.body as FormData) }
            : init;
          rawResp = await this.executeRawRequest(`${retryBase}${path}`, retryInit, buildHeaders(), timeoutMs);
          if (retryBase !== base && !overrideBase) {
            setServerBaseUrl(retryBase);
          }
          break;
        } catch (retryErr) {
          lastErr = retryErr;
        }
      }
      if (!rawResp) {
        throw lastErr;
      }
    }

    // Sliding JWT renewal: silently adopt refreshed token from X-Fdb-Refresh-Token response header
    const nextToken = rawResp.refreshToken?.trim();
    if (nextToken && this.token && nextToken !== this.token) {
      this.token = nextToken;
      this.writeAuthSessionValues({ [STORAGE_TOKEN_KEY]: nextToken });
    }

    let data: any = {};
    if (rawResp.text) {
      try {
        const safeText = rawResp.text.replace(
          /"(call_id|access_hash|key_fingerprint|perm_auth_key_id)"\s*:\s*(-?\d{16,})/g,
          '"$1":"$2"',
        );
        data = JSON.parse(safeText);
      } catch {
        data = { raw: rawResp.text };
      }
    }

    const errCode = String(data.code || '');
    const isAuthRoute = path.includes('/auth/login')
      || path.includes('/auth/register')
      || path.includes('/auth/sms/send')
      || path.includes('/auth/sms/login-or-register')
      || path.includes('/auth/qr')
      || path.includes('/auth/2fa/')
      || path.includes('/auth/logout');

    const isExplicitAccountBanOrFreeze = rawResp.status === 403
      && (errCode === 'ACCOUNT_FROZEN' || errCode === 'ACCOUNT_BANNED');

    if (
      (rawResp.status === 401 || isExplicitAccountBanOrFreeze)
      && this.token
      && !isAuthRoute
      && !this.voluntaryLogoutInFlight
    ) {
      const kickMsg = errCode === 'ACCOUNT_FROZEN'
        ? (data.error || '账号已冻结，请联系客服解冻')
        : (errCode === 'ACCOUNT_BANNED'
          ? (data.error || '账号已被封禁，请联系客服处理')
          : (data.error || '登录状态已失效，请重新登录'));
      this.forceLocalSignOut(kickMsg);
      throw new FdbApiError(kickMsg, rawResp.status, errCode, data);
    }

    if (!rawResp.ok) {
      let friendlyMsg = data.error || data.message || `请求失败 (${rawResp.status})`;
      if (errCode === 'ACCOUNT_FROZEN') {
        friendlyMsg = data.error || '账号已冻结，请联系客服解冻';
      } else if (errCode === 'ACCOUNT_BANNED') {
        friendlyMsg = data.error || '账号已被封禁，请联系客服处理';
      } else if (errCode === 'USERNAME_CHANGE_LOCKED') {
        friendlyMsg = data.error || '用户名仅支持设置一次，已锁定不可修改；如需变更请联系管理员';
      } else if (errCode === 'CHAT_FORWARDS_RESTRICTED') {
        friendlyMsg = '对方已开启禁止转发';
      } else if (errCode === 'STORY_FORWARDS_RESTRICTED') {
        friendlyMsg = '该动态已禁止转发';
      } else if (errCode === 'USER_MUTED') {
        friendlyMsg = data.error || '您已被禁言，暂时无法发送消息';
      }
      throw new FdbApiError(friendlyMsg, rawResp.status, errCode, data);
    }

    return data as T;
  }

  private uploadViaXhr(
    url: string,
    fd: FormData,
    fileBytes: number,
    onProgress?: (fraction: number) => void,
    abortSignal?: AbortSignal,
  ): Promise<{ status: number; ok: boolean; text: string; refreshToken?: string; bytesSent: number }> {
    return new Promise((resolve, reject) => {
      if (abortSignal?.aborted) {
        reject(new Error('上传已取消'));
        return;
      }
      const xhr = new XMLHttpRequest();
      // Dynamic stall/inactivity timeout: 90s base, up to 300s for very large >100MB files; resets whenever bytes flow!
      const stallTimeoutMs = Math.min(300_000, Math.max(90_000, 90_000 + Math.round(fileBytes / (10 * 1024 * 1024)) * 10_000));
      let stallTimer: number | undefined;
      let bytesSent = 0;
      let settled = false;

      const cleanup = () => {
        if (stallTimer !== undefined) {
          window.clearTimeout(stallTimer);
          stallTimer = undefined;
        }
        abortSignal?.removeEventListener('abort', handleAbort);
      };

      const resetStallTimer = () => {
        if (stallTimer !== undefined) window.clearTimeout(stallTimer);
        stallTimer = window.setTimeout(() => {
          if (settled) return;
          settled = true;
          try { xhr.abort(); } catch { /* ignore */ }
          cleanup();
          reject(new Error('上传连接超时，请检查网络后重试'));
        }, stallTimeoutMs);
      };

      const handleAbort = () => {
        if (settled) return;
        settled = true;
        try { xhr.abort(); } catch { /* ignore */ }
        cleanup();
        reject(new Error('上传已取消'));
      };

      abortSignal?.addEventListener('abort', handleAbort);

      xhr.open('POST', url, true);
      if (this.token) {
        xhr.setRequestHeader('Authorization', `Bearer ${this.token}`);
      }

      xhr.upload.onprogress = (ev) => {
        resetStallTimer();
        bytesSent = ev.loaded;
        if (onProgress && ev.lengthComputable && ev.total > 0) {
          onProgress(Math.min(0.99, Math.max(0.01, ev.loaded / ev.total)));
        }
      };

      xhr.onload = () => {
        if (settled) return;
        settled = true;
        cleanup();
        const refreshToken = xhr.getResponseHeader('X-Fdb-Refresh-Token') || undefined;
        resolve({
          status: xhr.status,
          ok: xhr.status >= 200 && xhr.status < 300,
          text: xhr.responseText || '',
          refreshToken,
          bytesSent,
        });
      };

      xhr.onerror = () => {
        if (settled) return;
        settled = true;
        cleanup();
        reject(new Error('网络错误，上传失败'));
      };

      xhr.onabort = () => {
        if (settled) return;
        settled = true;
        cleanup();
        reject(new Error('上传已取消'));
      };

      resetStallTimer();
      xhr.send(fd);
    });
  }

  private adoptRefreshToken(refreshToken?: string) {
    const nextToken = refreshToken?.trim();
    if (nextToken && this.token && nextToken !== this.token) {
      this.token = nextToken;
      this.writeAuthSessionValues({ [STORAGE_TOKEN_KEY]: nextToken });
    }
  }

  private waitWithSignal(ms: number, signal?: AbortSignal): Promise<void> {
    return new Promise<void>((resolve, reject) => {
      if (signal?.aborted) {
        reject(new Error('上传已取消'));
        return;
      }
      const onAbort = () => {
        window.clearTimeout(timer);
        reject(new Error('上传已取消'));
      };
      const timer = window.setTimeout(() => {
        signal?.removeEventListener('abort', onAbort);
        resolve();
      }, ms);
      signal?.addEventListener('abort', onAbort, { once: true });
    });
  }

  private resolveDirectUploadBases(): string[] {
    const out: string[] = [];
    const push = (raw?: string) => {
      const norm = normalizeBaseUrl(String(raw || ''));
      if (norm && !out.includes(norm)) {
        out.push(norm);
      }
    };
    const cfg = fdbFeatureFlags.getDirectUploadConfig();
    if (cfg.baseUrl && !isMediaCdnHostTripped(cfg.baseUrl)) {
      push(cfg.baseUrl);
    }
    for (const cdnUrl of getHealthyMediaCdnUrls()) {
      push(cdnUrl);
    }
    push(getServerBaseUrl());
    return out;
  }

  private async directUploadJsonRequest<T = any>(
    baseUrl: string,
    path: string,
    payload: Record<string, any>,
    timeoutMs: number,
    abortSignal?: AbortSignal,
  ): Promise<{ status: number; ok: boolean; data: T & Record<string, any> }> {
    if (abortSignal?.aborted) {
      throw new Error('上传已取消');
    }
    const cleanBase = normalizeBaseUrl(baseUrl);
    const url = `${cleanBase}${path}`;
    const headers: Record<string, string> = {
      'Content-Type': 'application/json',
    };
    if (this.token) {
      headers.Authorization = `Bearer ${this.token}`;
    }

    const controller = new AbortController();
    let timedOut = false;
    const timer = window.setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, timeoutMs);
    const onExternalAbort = () => controller.abort();
    abortSignal?.addEventListener('abort', onExternalAbort, { once: true });

    try {
      const res = await fetch(url, {
        method: 'POST',
        headers,
        body: JSON.stringify(payload),
        signal: controller.signal,
      });
      this.adoptRefreshToken(res.headers.get('X-Fdb-Refresh-Token') || undefined);
      const text = await res.text();
      let data: any = {};
      if (text) {
        try {
          data = JSON.parse(text);
        } catch {
          data = { raw: text };
        }
      }
      const errCode = String(data.code || '');
      const isExplicitBan = res.status === 403 && (errCode === 'ACCOUNT_FROZEN' || errCode === 'ACCOUNT_BANNED');
      if ((res.status === 401 || isExplicitBan) && this.token && !this.voluntaryLogoutInFlight) {
        const kickMsg = data.error || '登录状态已失效，请重新登录';
        this.forceLocalSignOut(kickMsg);
        throw new FdbApiError(kickMsg, res.status, errCode, data);
      }
      return { status: res.status, ok: res.ok, data };
    } catch (err: any) {
      if (err instanceof FdbApiError) throw err;
      if (abortSignal?.aborted) {
        throw new Error('上传已取消');
      }
      if (timedOut) {
        throw new Error('上传控制请求超时，请检查网络');
      }
      throw err instanceof Error ? err : new Error(String(err || '网络错误'));
    } finally {
      window.clearTimeout(timer);
      abortSignal?.removeEventListener('abort', onExternalAbort);
    }
  }

  private uploadChunkViaXhr(params: {
    url: string;
    chunk: Blob;
    includeAuth: boolean;
    onChunkProgress?: (loadedBytes: number) => void;
    signal?: AbortSignal;
  }): Promise<{
    status: number;
    ok: boolean;
    text: string;
    etagHeader: string;
    refreshToken?: string;
    networkError?: boolean;
    aborted?: boolean;
  }> {
    const { url, chunk, includeAuth, onChunkProgress, signal } = params;
    return new Promise((resolve) => {
      if (signal?.aborted) {
        resolve({ status: 0, ok: false, text: '', etagHeader: '', aborted: true });
        return;
      }
      const xhr = new XMLHttpRequest();
      const stallTimeoutMs = 90_000;
      let stallTimer: number | undefined;
      let settled = false;

      const cleanup = () => {
        if (stallTimer !== undefined) {
          window.clearTimeout(stallTimer);
          stallTimer = undefined;
        }
        signal?.removeEventListener('abort', handleAbort);
      };

      const finish = (res: {
        status: number;
        ok: boolean;
        text: string;
        etagHeader: string;
        refreshToken?: string;
        networkError?: boolean;
        aborted?: boolean;
      }) => {
        if (settled) return;
        settled = true;
        cleanup();
        resolve(res);
      };

      const resetStallTimer = () => {
        if (stallTimer !== undefined) window.clearTimeout(stallTimer);
        stallTimer = window.setTimeout(() => {
          try { xhr.abort(); } catch { /* ignore */ }
          finish({ status: 408, ok: false, text: '', etagHeader: '', networkError: true });
        }, stallTimeoutMs);
      };

      const handleAbort = () => {
        try { xhr.abort(); } catch { /* ignore */ }
        finish({ status: 0, ok: false, text: '', etagHeader: '', aborted: true });
      };

      signal?.addEventListener('abort', handleAbort, { once: true });

      try {
        xhr.open('PUT', url, true);
        if (includeAuth && this.token) {
          xhr.setRequestHeader('Authorization', `Bearer ${this.token}`);
        }
        xhr.setRequestHeader('Content-Type', 'application/octet-stream');

        xhr.upload.onprogress = (ev) => {
          resetStallTimer();
          if (onChunkProgress) {
            onChunkProgress(Math.min(chunk.size, Math.max(0, ev.loaded)));
          }
        };

        xhr.onload = () => {
          let etagHeader = '';
          let refreshToken: string | undefined;
          try {
            etagHeader = xhr.getResponseHeader('ETag') || xhr.getResponseHeader('etag') || '';
            if (includeAuth) {
              refreshToken = xhr.getResponseHeader('X-Fdb-Refresh-Token') || undefined;
            }
          } catch {
            // ignore inaccessible CORS headers
          }
          finish({
            status: xhr.status,
            ok: xhr.status >= 200 && xhr.status < 300,
            text: xhr.responseText || '',
            etagHeader,
            refreshToken,
          });
        };

        xhr.onerror = () => {
          finish({ status: 0, ok: false, text: '', etagHeader: '', networkError: true });
        };

        xhr.onabort = () => {
          finish({ status: 0, ok: false, text: '', etagHeader: '', aborted: Boolean(signal?.aborted), networkError: !signal?.aborted });
        };

        resetStallTimer();
        xhr.send(chunk);
      } catch {
        finish({ status: 0, ok: false, text: '', etagHeader: '', networkError: true });
      }
    });
  }

  private async abortChunkedUpload(uploadBase: string, uploadId: string): Promise<void> {
    if (!uploadBase || !uploadId) return;
    const cleanBase = normalizeBaseUrl(uploadBase);
    if (!cleanBase) return;
    const controller = typeof AbortController !== 'undefined' ? new AbortController() : undefined;
    const timer = window.setTimeout(() => controller?.abort(), 5000);
    try {
      const headers: Record<string, string> = {
        'Content-Type': 'application/json',
      };
      if (this.token) {
        headers.Authorization = `Bearer ${this.token}`;
      }
      await fetch(`${cleanBase}/api/v1/media/upload/abort`, {
        method: 'POST',
        headers,
        body: JSON.stringify({ upload_id: uploadId }),
        keepalive: true,
        signal: controller?.signal,
      });
    } catch {
      // Best-effort abort cleanup; never throw
    } finally {
      window.clearTimeout(timer);
    }
  }

  public async uploadMediaChunked(
    file: Blob,
    fileName: string,
    kind = 'file',
    durationMs = 0,
    poster?: UploadPosterInput,
    onProgress?: (fraction: number) => void,
    abortSignal?: AbortSignal,
    extraFields?: Record<string, string | number | undefined>,
  ): Promise<GoUploadedMedia> {
    this.syncFromStorageIfNeeded();
    if (abortSignal?.aborted) {
      throw new Error('上传已取消');
    }

    const mimeType = file.type || 'application/octet-stream';
    const directCfg = fdbFeatureFlags.getDirectUploadConfig();
    const serverBaseNorm = normalizeBaseUrl(getServerBaseUrl());

    // Track parallel video poster capture without stalling upload start!
    let resolvedPosterMeta: UploadPosterMeta | undefined;
    let posterSettled = false;
    let posterPromise: Promise<UploadPosterMeta> | undefined;
    if (poster instanceof Promise) {
      posterPromise = poster
        .then((res) => {
          resolvedPosterMeta = unwrapPosterMeta(res);
          posterSettled = true;
          return resolvedPosterMeta;
        })
        .catch(() => {
          resolvedPosterMeta = {};
          posterSettled = true;
          return resolvedPosterMeta;
        });
    } else {
      resolvedPosterMeta = unwrapPosterMeta(poster);
      posterSettled = true;
    }

    // 1. Compute SHA-256 for <= 256 MB (graceful skip on insecure origin / > 256 MB)
    onProgress?.(0.01);
    const sha256Hex = await computeBlobSha256Hex(file);
    if (abortSignal?.aborted) {
      throw new Error('上传已取消');
    }

    const callInitOnBase = async (base: string, preferMode?: 'cdn_chunked') => {
      const initPayload: Record<string, any> = {
        file_name: fileName,
        mime_type: mimeType,
        size_bytes: file.size,
        kind,
        client_platform: getPlatformTag(),
      };
      if (sha256Hex) initPayload.sha256 = sha256Hex;
      if (durationMs > 0) initPayload.duration_ms = Math.round(durationMs);
      if (preferMode) initPayload.prefer_mode = preferMode;
      if (extraFields) {
        for (const [k, v] of Object.entries(extraFields)) {
          if (v !== undefined && v !== null && String(v).trim() !== '') {
            initPayload[k] = v;
          }
        }
      }
      return this.directUploadJsonRequest<any>(base, '/api/v1/media/upload/init', initPayload, 30_000, abortSignal);
    };

    const isTransientStatus = (status: number) => (
      status === 0 || status === 408 || status === 425 || status === 429 || status === 500 || status === 502 || status === 503 || status === 504
    );

    // 2. Select healthy control-plane base (ESA CDN first, falling back to origin API)
    const candidateBases = this.resolveDirectUploadBases();
    const initialPreferMode = this.ossDirectCorsFallbackUntil > Date.now() ? 'cdn_chunked' : undefined;

    let uploadBase = '';
    let initData: any;
    let sawUnsupported = false;
    let lastInitErr: Error | undefined;

    for (let i = 0; i < candidateBases.length; i += 1) {
      const candBase = candidateBases[i];
      const isLast = i === candidateBases.length - 1;
      const isCdnCand = candBase !== serverBaseNorm;
      try {
        const resp = await callInitOnBase(candBase, initialPreferMode);
        if (resp.ok) {
          uploadBase = candBase;
          initData = resp.data;
          if (isCdnCand) recordMediaCdnSuccess(candBase);
          break;
        }
        if (resp.status === 404 || resp.status === 405 || resp.status === 501) {
          sawUnsupported = true;
          if (!isLast) continue;
          throw new ChunkedUploadUnsupportedError(`chunked upload init HTTP ${resp.status}`);
        }
        if (!isTransientStatus(resp.status)) {
          const msg = resp.data?.error || resp.data?.message || `初始化上传失败 (${resp.status})`;
          throw new FdbApiError(msg, resp.status, String(resp.data?.code || ''), resp.data);
        }
        lastInitErr = new FdbApiError(
          resp.data?.error || resp.data?.message || `服务器繁忙 (${resp.status})`,
          resp.status,
          String(resp.data?.code || ''),
          resp.data,
        );
        if (isCdnCand) recordMediaCdnFailure(candBase, `upload_init_${resp.status}`);
      } catch (err: any) {
        if (err instanceof ChunkedUploadUnsupportedError) throw err;
        if (err instanceof FdbApiError && !isTransientStatus(err.status)) throw err;
        if (abortSignal?.aborted || String(err?.message || '').includes('已取消')) {
          throw new Error('上传已取消');
        }
        lastInitErr = err instanceof Error ? err : new Error(String(err || '初始化上传失败'));
        if (isCdnCand) recordMediaCdnFailure(candBase, lastInitErr.message);
      }
    }

    if (!initData || !uploadBase) {
      if (sawUnsupported) {
        throw new ChunkedUploadUnsupportedError();
      }
      throw lastInitErr || new Error('初始化分片上传失败，请检查网络后重试');
    }

    // 3. Same-account SHA-256 instant-hit dedup (< 0.3s)
    if (initData.instant_hit) {
      const hitMedia = extractUploadedMediaFromPayload(initData, fileName, mimeType, file.size);
      if (hitMedia) {
        onProgress?.(1);
        return hitMedia;
      }
    }

    let activeUploadId = String(initData.upload_id || '').trim();
    if (!activeUploadId) {
      throw new ChunkedUploadUnsupportedError('upload_id missing from init response');
    }

    let completedSuccessfully = false;
    try {
      let currentInit = initData;
      let didFallbackToCdn = false;
      let completedPartsList: Array<{ part_number: number; etag: string }> = [];

      while (true) {
        const mode: 'oss_presigned' | 'cdn_chunked' = currentInit.mode === 'oss_presigned'
          ? 'oss_presigned'
          : 'cdn_chunked';
        activeUploadId = String(currentInit.upload_id || '').trim();
        if (!activeUploadId) {
          throw new Error('服务端未返回有效的分片上传会话 ID');
        }

        const partSize = Math.max(
          256 * 1024,
          Number(currentInit.part_size || directCfg.chunkBytes || 4 * 1024 * 1024),
        );
        const totalParts = Math.max(
          1,
          Number(currentInit.total_parts || Math.ceil(file.size / partSize)),
        );
        const concurrency = Math.min(
          totalParts,
          Math.max(1, Math.min(8, Number(currentInit.concurrency || directCfg.concurrency || 4))),
        );
        const partUrlTemplate = String(
          currentInit.part_url_template || currentInit.fallback_part_url_template || '',
        );

        const presignedUrls = parsePresignedUrlMap(currentInit.presigned_urls);
        let presignInFlight: Promise<void> | undefined;

        const phaseAbortController = new AbortController();
        const onOuterAbort = () => phaseAbortController.abort();
        if (abortSignal?.aborted) {
          phaseAbortController.abort();
        } else {
          abortSignal?.addEventListener('abort', onOuterAbort, { once: true });
        }

        const ensurePresignedUrl = async (partNumber: number, forceRefresh = false): Promise<string> => {
          if (!forceRefresh) {
            const existing = presignedUrls.get(partNumber);
            if (existing) return existing;
          } else {
            presignedUrls.delete(partNumber);
          }
          while (!presignedUrls.has(partNumber)) {
            if (presignInFlight) {
              await presignInFlight;
              if (presignedUrls.has(partNumber)) break;
            }
            const missingBatch: number[] = [];
            for (let p = partNumber; p <= totalParts && missingBatch.length < PRESIGN_BATCH_SIZE; p += 1) {
              if (!presignedUrls.has(p)) {
                missingBatch.push(p);
              }
            }
            if (missingBatch.length === 0) break;
            const requestBatch = async () => {
              const resp = await this.directUploadJsonRequest<any>(
                uploadBase,
                '/api/v1/media/upload/presign',
                {
                  upload_id: activeUploadId,
                  part_numbers: missingBatch,
                },
                30_000,
                phaseAbortController.signal,
              );
              if (!resp.ok) {
                throw new FdbApiError(
                  resp.data?.error || resp.data?.message || `签发分片上传地址失败 (${resp.status})`,
                  resp.status,
                  String(resp.data?.code || ''),
                  resp.data,
                );
              }
              const fresh = parsePresignedUrlMap(resp.data?.presigned_urls || resp.data?.urls || resp.data);
              fresh.forEach((u, k) => presignedUrls.set(k, u));
            };
            presignInFlight = requestBatch().finally(() => {
              presignInFlight = undefined;
            });
            await presignInFlight;
            if (!presignedUrls.has(partNumber)) {
              throw new Error(`未获取到第 ${partNumber} 片的预签名上传地址`);
            }
          }
          return presignedUrls.get(partNumber)!;
        };

        const partLoadedBytes = new Array<number>(totalParts).fill(0);
        const completedEtags = new Map<number, string>();
        let maxReportedFraction = 0.01;
        let nextPartCursor = 1;
        let completedPartsCount = 0;
        let corsFallbackTriggered = false;
        let fatalErr: Error | undefined;

        const emitAggregatedProgress = (force = false) => {
          if (!onProgress || corsFallbackTriggered || phaseAbortController.signal.aborted) return;
          let sumLoaded = 0;
          for (let i = 0; i < totalParts; i += 1) {
            sumLoaded += partLoadedBytes[i];
          }
          const rawFraction = file.size > 0 ? (sumLoaded / file.size) * 0.98 : 0.98;
          const clamped = Math.min(0.98, Math.max(0.01, rawFraction));
          if (clamped > maxReportedFraction && (force || clamped - maxReportedFraction >= 0.002)) {
            maxReportedFraction = clamped;
            onProgress(clamped);
          }
        };

        const triggerOssCorsFallback = () => {
          if (corsFallbackTriggered) return;
          corsFallbackTriggered = true;
          this.ossDirectCorsFallbackUntil = Date.now() + OSS_DIRECT_CORS_FALLBACK_TTL_MS;
          phaseAbortController.abort();
        };

        const runWorker = async () => {
          while (!phaseAbortController.signal.aborted && !fatalErr && !corsFallbackTriggered) {
            const partNumber = nextPartCursor;
            if (partNumber > totalParts) break;
            nextPartCursor += 1;

            const partIdx = partNumber - 1;
            const start = partIdx * partSize;
            const end = Math.min(file.size, start + partSize);
            // Empty content-type on slice prevents mismatched Content-Type against V4 presigned OSS PUTs
            const chunk = file.slice(start, end, '');
            const maxAttempts = CHUNK_RETRY_BACKOFF_MS.length + 1;
            let partDone = false;
            let refreshedExpiredPresign = false;
            let lastChunkErr: Error | undefined;

            for (let attempt = 0; attempt < maxAttempts; attempt += 1) {
              if (phaseAbortController.signal.aborted || corsFallbackTriggered || fatalErr) break;
              if (attempt > 0) {
                partLoadedBytes[partIdx] = 0;
                const delayMs = CHUNK_RETRY_BACKOFF_MS[Math.min(attempt - 1, CHUNK_RETRY_BACKOFF_MS.length - 1)];
                try {
                  await this.waitWithSignal(delayMs, phaseAbortController.signal);
                } catch {
                  break;
                }
              }

              let targetUrl = '';
              try {
                if (mode === 'oss_presigned') {
                  targetUrl = await ensurePresignedUrl(partNumber, refreshedExpiredPresign);
                } else {
                  targetUrl = buildCdnChunkPartUrl(uploadBase, activeUploadId, partNumber, partUrlTemplate);
                }
              } catch (urlErr: any) {
                if (phaseAbortController.signal.aborted) break;
                if (mode === 'oss_presigned' && completedPartsCount === 0 && !didFallbackToCdn) {
                  triggerOssCorsFallback();
                  break;
                }
                lastChunkErr = urlErr instanceof Error ? urlErr : new Error(String(urlErr || '获取分片地址失败'));
                if (urlErr instanceof FdbApiError && !isTransientStatus(urlErr.status)) {
                  fatalErr = urlErr;
                  phaseAbortController.abort();
                  break;
                }
                continue;
              }

              const resp = await this.uploadChunkViaXhr({
                url: targetUrl,
                chunk,
                includeAuth: mode !== 'oss_presigned',
                signal: phaseAbortController.signal,
                onChunkProgress: (loaded) => {
                  partLoadedBytes[partIdx] = loaded;
                  emitAggregatedProgress(false);
                },
              });

              if (resp.aborted || phaseAbortController.signal.aborted) {
                break;
              }

              if (mode === 'oss_presigned') {
                if (resp.ok) {
                  const etag = normalizeEtagValue(resp.etagHeader);
                  if (!etag) {
                    // OSS PUT succeeded but ETag header is unexposed by Bucket CORS -> instant ESA fallback
                    if (!didFallbackToCdn) {
                      triggerOssCorsFallback();
                      break;
                    }
                    fatalErr = new Error('对象存储未暴露 ETag 响应头，无法完成分片合并');
                    phaseAbortController.abort();
                    break;
                  }
                  partLoadedBytes[partIdx] = chunk.size;
                  completedEtags.set(partNumber, etag);
                  completedPartsCount += 1;
                  emitAggregatedProgress(true);
                  partDone = true;
                  break;
                }

                // Zero-config CORS / network / policy auto-fallback on 1st OSS part before any part succeeds
                if (
                  completedPartsCount === 0
                  && !didFallbackToCdn
                  && (resp.networkError || resp.status === 0 || resp.status === 403)
                ) {
                  triggerOssCorsFallback();
                  break;
                }

                // Refresh expired presigned URL once if mid-upload hits 403
                if (resp.status === 403 && completedPartsCount > 0 && !refreshedExpiredPresign) {
                  refreshedExpiredPresign = true;
                  lastChunkErr = new Error('分片签名已过期，正在续签');
                  continue;
                }

                lastChunkErr = new Error(resp.networkError ? '分片上传网络波动' : `直传分片失败 (${resp.status})`);
                if (!resp.networkError && !isTransientStatus(resp.status)) {
                  fatalErr = lastChunkErr;
                  phaseAbortController.abort();
                  break;
                }
                continue;
              }

              // cdn_chunked mode
              this.adoptRefreshToken(resp.refreshToken);
              let parsed: any = {};
              if (resp.text) {
                try {
                  parsed = JSON.parse(resp.text);
                } catch {
                  parsed = {};
                }
              }
              const errCode = String(parsed.code || '');
              const isExplicitBan = resp.status === 403 && (errCode === 'ACCOUNT_FROZEN' || errCode === 'ACCOUNT_BANNED');
              if ((resp.status === 401 || isExplicitBan) && this.token && !this.voluntaryLogoutInFlight) {
                const kickMsg = parsed.error || '登录状态已失效，请重新登录';
                this.forceLocalSignOut(kickMsg);
                fatalErr = new FdbApiError(kickMsg, resp.status, errCode, parsed);
                phaseAbortController.abort();
                break;
              }

              if (resp.ok) {
                const etag = normalizeEtagValue(parsed.etag || parsed.ETag || resp.etagHeader);
                partLoadedBytes[partIdx] = chunk.size;
                completedEtags.set(partNumber, etag);
                completedPartsCount += 1;
                emitAggregatedProgress(true);
                partDone = true;
                break;
              }

              lastChunkErr = new FdbApiError(
                parsed.error || parsed.message || (resp.networkError ? '分片上传网络中断' : `分片上传失败 (${resp.status})`),
                resp.status,
                errCode,
                parsed,
              );
              if (!resp.networkError && !isTransientStatus(resp.status)) {
                fatalErr = lastChunkErr;
                phaseAbortController.abort();
                break;
              }
            }

            if (!partDone && !corsFallbackTriggered && !phaseAbortController.signal.aborted && !fatalErr) {
              fatalErr = lastChunkErr || new Error(`第 ${partNumber} 片上传失败，已自动重试 3 次，请检查网络后重试`);
              phaseAbortController.abort();
              break;
            }
          }
        };

        try {
          const workers: Array<Promise<void>> = [];
          for (let w = 0; w < concurrency; w += 1) {
            workers.push(runWorker());
          }
          await Promise.all(workers);
        } finally {
          abortSignal?.removeEventListener('abort', onOuterAbort);
        }

        if (abortSignal?.aborted) {
          throw new Error('上传已取消');
        }

        if (corsFallbackTriggered && !didFallbackToCdn) {
          didFallbackToCdn = true;
          const staleOssUploadId = activeUploadId;
          activeUploadId = '';
          void this.abortChunkedUpload(uploadBase, staleOssUploadId);

          const fallbackResp = await callInitOnBase(uploadBase, 'cdn_chunked');
          if (!fallbackResp.ok) {
            const msg = fallbackResp.data?.error || fallbackResp.data?.message || `切换加速通道失败 (${fallbackResp.status})`;
            throw new FdbApiError(msg, fallbackResp.status, String(fallbackResp.data?.code || ''), fallbackResp.data);
          }
          if (fallbackResp.data?.instant_hit) {
            const hitMedia = extractUploadedMediaFromPayload(fallbackResp.data, fileName, mimeType, file.size);
            if (hitMedia) {
              completedSuccessfully = true;
              onProgress?.(1);
              return hitMedia;
            }
          }
          currentInit = fallbackResp.data;
          continue;
        }

        if (fatalErr) {
          throw fatalErr;
        }

        if (completedEtags.size < totalParts) {
          throw new Error('分片上传未完成，请重试');
        }

        completedPartsList = [];
        for (let p = 1; p <= totalParts; p += 1) {
          completedPartsList.push({
            part_number: p,
            etag: completedEtags.get(p) || '',
          });
        }
        break;
      }

      if (abortSignal?.aborted) {
        throw new Error('上传已取消');
      }

      // 4. Finalize upload: emit 0.99, attach captured video poster if ready without stalling
      onProgress?.(0.99);
      if (!posterSettled && posterPromise) {
        await Promise.race([
          posterPromise,
          new Promise<void>((resolve) => {
            window.setTimeout(resolve, 200);
          }),
        ]);
      }

      let posterBase64 = '';
      if (resolvedPosterMeta?.poster && resolvedPosterMeta.poster.size > 0 && resolvedPosterMeta.poster.size <= 250 * 1024) {
        posterBase64 = await blobToBase64(resolvedPosterMeta.poster);
      }

      const effectiveDurationMs = durationMs > 0
        ? Math.round(durationMs)
        : (resolvedPosterMeta?.duration && resolvedPosterMeta.duration > 0
          ? Math.round(resolvedPosterMeta.duration * 1000)
          : 0);

      const completePayload: Record<string, any> = {
        upload_id: activeUploadId,
        parts: completedPartsList,
      };
      if (sha256Hex) completePayload.sha256 = sha256Hex;
      if (effectiveDurationMs > 0) completePayload.duration_ms = effectiveDurationMs;
      if (resolvedPosterMeta?.width && resolvedPosterMeta.width > 0) {
        completePayload.width = Math.round(resolvedPosterMeta.width);
      }
      if (resolvedPosterMeta?.height && resolvedPosterMeta.height > 0) {
        completePayload.height = Math.round(resolvedPosterMeta.height);
      }
      if (posterBase64) completePayload.poster_base64 = posterBase64;
      if (extraFields) {
        for (const [k, v] of Object.entries(extraFields)) {
          if (v !== undefined && v !== null && String(v).trim() !== '') {
            completePayload[k] = v;
          }
        }
      }

      const COMPLETE_RETRY_MS = [800, 1600];
      let completeResp: { status: number; ok: boolean; data: any } | undefined;
      let lastCompleteErr: Error | undefined;

      for (let attempt = 0; attempt <= COMPLETE_RETRY_MS.length; attempt += 1) {
        if (abortSignal?.aborted) {
          throw new Error('上传已取消');
        }
        if (attempt > 0) {
          await this.waitWithSignal(COMPLETE_RETRY_MS[attempt - 1], abortSignal);
        }
        try {
          const resp = await this.directUploadJsonRequest<any>(
            uploadBase,
            '/api/v1/media/upload/complete',
            completePayload,
            120_000,
            abortSignal,
          );
          if (resp.ok || !isTransientStatus(resp.status) || attempt === COMPLETE_RETRY_MS.length) {
            completeResp = resp;
            break;
          }
          lastCompleteErr = new FdbApiError(
            resp.data?.error || resp.data?.message || `完成上传失败 (${resp.status})`,
            resp.status,
            String(resp.data?.code || ''),
            resp.data,
          );
        } catch (err: any) {
          if (err instanceof FdbApiError && !isTransientStatus(err.status)) throw err;
          if (abortSignal?.aborted || String(err?.message || '').includes('已取消')) {
            throw new Error('上传已取消');
          }
          lastCompleteErr = err instanceof Error ? err : new Error(String(err || '合并分片失败'));
          if (attempt === COMPLETE_RETRY_MS.length) {
            throw lastCompleteErr;
          }
        }
      }

      if (!completeResp) {
        throw lastCompleteErr || new Error('合并分片失败，请重试');
      }
      if (!completeResp.ok) {
        throw new FdbApiError(
          completeResp.data?.error || completeResp.data?.message || `上传完成确认失败 (${completeResp.status})`,
          completeResp.status,
          String(completeResp.data?.code || ''),
          completeResp.data,
        );
      }

      const uploadedMedia = extractUploadedMediaFromPayload(completeResp.data, fileName, mimeType, file.size);
      if (!uploadedMedia) {
        throw new Error('媒体上传响应异常');
      }

      completedSuccessfully = true;
      activeUploadId = '';
      onProgress?.(1);
      return uploadedMedia;
    } catch (err) {
      if (!completedSuccessfully && activeUploadId && uploadBase) {
        void this.abortChunkedUpload(uploadBase, activeUploadId);
      }
      throw err;
    }
  }

  private async uploadMediaLegacy(
    file: Blob,
    fileName: string,
    kind = 'file',
    durationMs = 0,
    poster?: UploadPosterInput,
    onProgress?: (fraction: number) => void,
    abortSignal?: AbortSignal,
    extraFields?: Record<string, string | number | undefined>,
  ): Promise<GoUploadedMedia> {
    this.syncFromStorageIfNeeded();
    let resolvedPosterBlob: Blob | undefined;
    if (poster instanceof Promise) {
      const meta = await poster.then((r) => unwrapPosterMeta(r)).catch(() => ({} as UploadPosterMeta));
      resolvedPosterBlob = meta.poster;
    } else if (poster) {
      resolvedPosterBlob = unwrapPosterMeta(poster).poster;
    }
    if (abortSignal?.aborted) {
      throw new Error('上传已取消');
    }

    const buildFd = () => {
      const fd = new FormData();
      fd.append('file', file, fileName);
      fd.append('kind', kind);
      if (durationMs > 0) {
        fd.append('duration_ms', String(Math.round(durationMs)));
      }
      if (resolvedPosterBlob) {
        fd.append('poster', resolvedPosterBlob, 'poster.jpg');
      }
      if (extraFields) {
        for (const [k, v] of Object.entries(extraFields)) {
          if (v !== undefined && v !== null && String(v).trim() !== '') {
            fd.append(k, String(v));
          }
        }
      }
      return fd;
    };

    const MAX_ATTEMPTS = 3;
    const BACKOFF_MS = [1000, 2000, 4000];
    const isTransientStatus = (status: number) => (
      status === 0 || status === 408 || status === 429 || status === 502 || status === 503 || status === 504
    );
    let currentBase = getServerBaseUrl();
    const uploadPath = '/api/v1/media/upload';

    if (typeof XMLHttpRequest === 'undefined') {
      const res = await this.apiFetch<{ file?: GoUploadedMedia }>(uploadPath, { method: 'POST', body: buildFd() });
      if (!res?.file || (!res.file.file_id && !res.file.url)) {
        throw new Error('媒体上传响应异常');
      }
      onProgress?.(1);
      return res.file;
    }

    let rawResp: { status: number; ok: boolean; text: string; refreshToken?: string; bytesSent: number } | undefined;
    let lastTransientErr: Error | undefined;

    for (let attempt = 0; attempt < MAX_ATTEMPTS; attempt++) {
      if (abortSignal?.aborted) {
        throw new Error('上传已取消');
      }
      if (attempt > 0) {
        onProgress?.(0);
        const delayMs = BACKOFF_MS[Math.min(attempt - 1, BACKOFF_MS.length - 1)];
        await this.waitWithSignal(delayMs, abortSignal);
        const best = await discoverHealthyEndpoint().catch(() => undefined);
        if (best?.ok && best.url) {
          currentBase = best.url;
          setServerBaseUrl(best.url);
        }
      }
      try {
        const resp = await this.uploadViaXhr(`${currentBase}${uploadPath}`, buildFd(), file.size, onProgress, abortSignal);
        if (resp.ok || !isTransientStatus(resp.status) || attempt === MAX_ATTEMPTS - 1) {
          rawResp = resp;
          break;
        }
        lastTransientErr = new Error(`服务器繁忙 (${resp.status})`);
      } catch (err: any) {
        if (abortSignal?.aborted || String(err?.message || '').includes('已取消')) {
          throw err;
        }
        lastTransientErr = err instanceof Error ? err : new Error(String(err || '网络错误，上传失败'));
        if (attempt === MAX_ATTEMPTS - 1) {
          throw new Error('网络波动导致上传失败，已自动重试 3 次，请检查网络后重试');
        }
      }
    }

    if (!rawResp) {
      throw lastTransientErr || new Error('网络波动导致上传失败，请检查网络后重试');
    }

    this.adoptRefreshToken(rawResp.refreshToken);

    let data: any = {};
    if (rawResp.text) {
      try {
        data = JSON.parse(rawResp.text);
      } catch {
        data = { raw: rawResp.text };
      }
    }

    const errCode = String(data.code || '');
    const isExplicitBan = rawResp.status === 403 && (errCode === 'ACCOUNT_FROZEN' || errCode === 'ACCOUNT_BANNED');
    if ((rawResp.status === 401 || isExplicitBan) && this.token && !this.voluntaryLogoutInFlight) {
      const kickMsg = data.error || '登录状态已失效，请重新登录';
      this.forceLocalSignOut(kickMsg);
      throw new FdbApiError(kickMsg, rawResp.status, errCode, data);
    }

    if (!rawResp.ok) {
      const fallbackMsg = isTransientStatus(rawResp.status)
        ? `服务器繁忙 (${rawResp.status})，已自动重试 3 次，请稍后再试`
        : `上传失败 (${rawResp.status})`;
      throw new FdbApiError(data.error || data.message || fallbackMsg, rawResp.status, errCode, data);
    }

    const res = data as { file?: GoUploadedMedia };
    if (!res?.file || (!res.file.file_id && !res.file.url)) {
      throw new Error('媒体上传响应异常');
    }
    onProgress?.(1);
    return res.file;
  }

  public async uploadFile(
    file: Blob,
    fileName: string,
    kind = 'file',
    durationMs = 0,
    poster?: UploadPosterInput,
    onProgress?: (fraction: number) => void,
    abortSignal?: AbortSignal,
    extraFields?: Record<string, string | number | undefined>,
  ): Promise<GoUploadedMedia> {
    this.syncFromStorageIfNeeded();
    const directCfg = fdbFeatureFlags.getDirectUploadConfig();
    if (
      directCfg.enabled
      && file.size >= directCfg.minBytes
      && typeof XMLHttpRequest !== 'undefined'
    ) {
      try {
        return await this.uploadMediaChunked(
          file,
          fileName,
          kind,
          durationMs,
          poster,
          onProgress,
          abortSignal,
          extraFields,
        );
      } catch (err) {
        if (!(err instanceof ChunkedUploadUnsupportedError)) {
          throw err;
        }
      }
    }
    return this.uploadMediaLegacy(
      file,
      fileName,
      kind,
      durationMs,
      poster,
      onProgress,
      abortSignal,
      extraFields,
    );
  }

  public async uploadMedia(
    file: Blob,
    fileName: string,
    kind = 'file',
    durationMs = 0,
    poster?: UploadPosterInput,
    onProgress?: (fraction: number) => void,
    abortSignal?: AbortSignal,
    extraFields?: Record<string, string | number | undefined>,
  ): Promise<GoUploadedMedia> {
    return this.uploadFile(file, fileName, kind, durationMs, poster, onProgress, abortSignal, extraFields);
  }

  public async bootstrapSession() {
    this.isSigningOut = false;
    this.voluntaryLogoutInFlight = false;
    this.restoreFromStorage();

    this.emit({
      '@type': 'updateConnectionState',
      connectionState: 'connectionStateReady',
    });

    void fdbFeatureFlags.fetchPublicConfig();

    if (!this.token) {
      this.emit({
        '@type': 'updateAuthorizationState',
        authorizationState: 'authorizationStateWaitPhoneNumber',
      });
      return;
    }

    try {
      const me = await this.apiFetch<{ user: GoUser; settings?: any }>('/api/v1/auth/me');
      if (me?.user) {
        this.needsMeRetry = false;
        this.currentUser = me.user;
        fdbFeatureFlags.setCurrentRole(me.user.role);
        if (me.settings) {
          if (me.settings.anti_recall_policy) {
            this.antiRecallPolicy = me.settings.anti_recall_policy;
          }
          fdbFeatureFlags.applyServerSettings(me.settings);
        }
        this.saveAuthToStorage(this.token, me.user, this.sessionId);
        this.finishAuthenticatedBootstrap(me.user, false);
        return;
      }
    } catch (err: any) {
      // CRITICAL (Module 1): NEVER call clearAuthStorage() on network error, timeout, or 5xx!
      // Only log out on explicit 401 or 403 ACCOUNT_FROZEN / ACCOUNT_BANNED.
      const isExplicitRevoke = err instanceof FdbApiError && (
        err.status === 401
        || (err.status === 403 && (err.code === 'ACCOUNT_FROZEN' || err.code === 'ACCOUNT_BANNED'))
      );
      if (isExplicitRevoke) {
        // forceLocalSignOut already ran inside apiFetch; ensure login screen shows cleanly.
        this.emit({
          '@type': 'updateAuthorizationState',
          authorizationState: 'authorizationStateWaitPhoneNumber',
        });
        return;
      }

      // Transient network/5xx/timeout failure: boot from cached localStorage['fdb_current_user'] in reconnecting mode!
      if (this.currentUser && this.token) {
        this.needsMeRetry = true;
        this.finishAuthenticatedBootstrap(this.currentUser, true);
        return;
      }
    }

    // Fallback when token exists without a cached user profile and /auth/me could not return a user
    if (this.currentUser && this.token) {
      this.needsMeRetry = true;
      this.finishAuthenticatedBootstrap(this.currentUser, true);
      return;
    }

    this.emit({
      '@type': 'updateAuthorizationState',
      authorizationState: 'authorizationStateWaitPhoneNumber',
    });
  }

  private handleTwoFaChallengePayload(
    data: any,
    serverUrl?: string,
  ): { required: true; pendingToken: string; hint: string } | undefined {
    if (!data || typeof data !== 'object') return undefined;
    const code = String(data.code || data.error || '').toUpperCase();
    const status = String(data.status || '').toLowerCase();
    const isTwoFa = code === 'SESSION_PASSWORD_NEEDED'
      || Boolean(data.two_fa_required)
      || status === 'two_fa_required';
    if (!isTwoFa) return undefined;
    const pendingToken = String(data.pending_token || data.two_fa_pending_token || '').trim();
    const hint = String(data.hint || '').trim();
    if (!pendingToken) return undefined;
    this.pending2FAToken = pendingToken;
    this.pending2FAHint = hint;
    this.pending2FAServerUrl = serverUrl;
    this.emit({
      '@type': 'updateAuthorizationState',
      authorizationState: 'authorizationStateWaitPassword',
      hint,
    });
    return { required: true, pendingToken, hint };
  }

  public async verifyTwoFactorLogin(
    password: string,
    pendingTokenOverride?: string,
    serverUrlOverride?: string,
  ): Promise<GoUser> {
    const pendingToken = (pendingTokenOverride || this.pending2FAToken || '').trim();
    if (!pendingToken) {
      throw new FdbApiError('两步验证会话已失效，请重新登录', 400, 'SESSION_PASSWORD_EXPIRED');
    }
    const targetServerUrl = serverUrlOverride || this.pending2FAServerUrl;
    this.isSigningOut = false;
    this.voluntaryLogoutInFlight = false;
    const res = await this.apiFetch<{
      token: string;
      refresh_token?: string;
      session_id?: string;
      user: GoUser;
      settings?: any;
    }>('/api/v1/auth/2fa/verify', {
      method: 'POST',
      body: JSON.stringify({
        pending_token: pendingToken,
        password,
        device_flag: 1,
        install_id: getOrCreateInstallId(),
        platform: getPlatformTag(),
        device_name: isTauriRuntime() ? '发电报桌面端' : '发电报网页端',
      }),
    }, targetServerUrl);

    this.clearPending2FA();
    if (targetServerUrl) {
      setServerBaseUrl(targetServerUrl);
    }
    fdbFeatureFlags.setCurrentRole(res.user.role);
    if (res.settings) {
      if (res.settings.anti_recall_policy) {
        this.antiRecallPolicy = res.settings.anti_recall_policy;
      }
      fdbFeatureFlags.applyServerSettings(res.settings);
    }
    this.saveAuthToStorage(res.token, res.user, res.session_id);
    this.finishAuthenticatedBootstrap(res.user);
    return res.user;
  }

  public async login(creds: AuthCredentials): Promise<GoUser> {
    this.isSigningOut = false;
    this.voluntaryLogoutInFlight = false;
    this.clearPending2FA();
    // Never poison localStorage with an unreachable serverUrl before login succeeds!
    let res: {
      token?: string;
      session_id?: string;
      user?: GoUser;
      settings?: any;
      two_fa_required?: boolean;
      pending_token?: string;
      hint?: string;
      code?: string;
      error?: string;
    };
    try {
      res = await this.apiFetch<typeof res>('/api/v1/auth/login', {
        method: 'POST',
        body: JSON.stringify({
          login: creds.username.trim(),
          username: creds.username.trim(),
          password: creds.password,
          device_flag: 1,
          install_id: getOrCreateInstallId(),
          platform: getPlatformTag(),
          device_name: isTauriRuntime() ? '发电报桌面端' : '发电报网页端',
        }),
      }, creds.serverUrl);
    } catch (err: any) {
      const challenge = this.handleTwoFaChallengePayload(err?.data, creds.serverUrl);
      if (challenge) {
        throw new FdbApiError('SESSION_PASSWORD_NEEDED', 401, 'SESSION_PASSWORD_NEEDED', {
          ...(err?.data || {}),
          two_fa_required: true,
          pending_token: challenge.pendingToken,
          hint: challenge.hint,
        });
      }
      throw err;
    }

    const bodyChallenge = this.handleTwoFaChallengePayload(res, creds.serverUrl);
    if (bodyChallenge) {
      throw new FdbApiError('SESSION_PASSWORD_NEEDED', 401, 'SESSION_PASSWORD_NEEDED', {
        ...res,
        two_fa_required: true,
        pending_token: bodyChallenge.pendingToken,
        hint: bodyChallenge.hint,
      });
    }

    if (creds.serverUrl) {
      setServerBaseUrl(creds.serverUrl);
    }
    const user = res.user!;
    fdbFeatureFlags.setCurrentRole(user.role);
    if (res.settings) {
      if (res.settings.anti_recall_policy) {
        this.antiRecallPolicy = res.settings.anti_recall_policy;
      }
      fdbFeatureFlags.applyServerSettings(res.settings);
    }
    this.saveAuthToStorage(res.token!, user, res.session_id);
    this.finishAuthenticatedBootstrap(user);
    return user;
  }

  public async sendRegisterSmsCode(
    phone: string,
    serverUrl?: string,
    scene = 'login_or_register',
    forceSms?: boolean,
  ): Promise<{
    ok: boolean;
    delivery_channel?: 'app' | 'sms';
    can_fallback_sms?: boolean;
    cooldown_sec: number;
    expires_in_sec: number;
  }> {
    return this.apiFetch<{
      ok: boolean;
      delivery_channel?: 'app' | 'sms';
      can_fallback_sms?: boolean;
      cooldown_sec: number;
      expires_in_sec: number;
    }>(
      '/api/v1/auth/sms/send',
      {
        method: 'POST',
        body: JSON.stringify({
          phone: phone.trim(),
          scene,
          ...(forceSms ? { force_sms: true } : {}),
        }),
      },
      serverUrl,
    );
  }

  public async smsLoginOrRegister(params: {
    phone: string;
    code: string;
    inviteCode?: string;
    nickname?: string;
    serverUrl?: string;
  }): Promise<GoUser> {
    this.isSigningOut = false;
    this.voluntaryLogoutInFlight = false;
    this.clearPending2FA();
    const cleanPhone = params.phone.trim();
    const cleanCode = params.code.trim();
    const cleanInvite = (params.inviteCode || '').trim();
    let res: {
      token?: string;
      session_id?: string;
      user?: GoUser;
      settings?: any;
      is_new_user?: boolean;
      two_fa_required?: boolean;
      pending_token?: string;
      hint?: string;
      code?: string;
      error?: string;
    };
    try {
      res = await this.apiFetch<typeof res>('/api/v1/auth/sms/login-or-register', {
        method: 'POST',
        body: JSON.stringify({
          phone: cleanPhone,
          code: cleanCode,
          sms_code: cleanCode,
          invite_code: cleanInvite || undefined,
          nickname: (params.nickname || '').trim() || undefined,
          device_flag: 1,
          install_id: getOrCreateInstallId(),
          platform: getPlatformTag(),
          device_name: isTauriRuntime() ? '发电报桌面端' : '发电报网页端',
        }),
      }, params.serverUrl);
    } catch (err: any) {
      const challenge = this.handleTwoFaChallengePayload(err?.data, params.serverUrl);
      if (challenge) {
        throw new FdbApiError('SESSION_PASSWORD_NEEDED', 401, 'SESSION_PASSWORD_NEEDED', {
          ...(err?.data || {}),
          two_fa_required: true,
          pending_token: challenge.pendingToken,
          hint: challenge.hint,
        });
      }
      throw err;
    }

    const bodyChallenge = this.handleTwoFaChallengePayload(res, params.serverUrl);
    if (bodyChallenge) {
      throw new FdbApiError('SESSION_PASSWORD_NEEDED', 401, 'SESSION_PASSWORD_NEEDED', {
        ...res,
        two_fa_required: true,
        pending_token: bodyChallenge.pendingToken,
        hint: bodyChallenge.hint,
      });
    }

    if (params.serverUrl) {
      setServerBaseUrl(params.serverUrl);
    }
    const user = res.user!;
    fdbFeatureFlags.setCurrentRole(user.role);
    if (res.settings) {
      if (res.settings.anti_recall_policy) {
        this.antiRecallPolicy = res.settings.anti_recall_policy;
      }
      fdbFeatureFlags.applyServerSettings(res.settings);
    }
    this.saveAuthToStorage(res.token!, user, res.session_id);
    this.finishAuthenticatedBootstrap(user);
    return user;
  }

  public async register(creds: AuthCredentials): Promise<GoUser> {
    this.isSigningOut = false;
    this.voluntaryLogoutInFlight = false;
    const cleanUsername = (creds.username || '').trim();
    const cleanPhone = (creds.phone || '').trim();
    const cleanSmsCode = (creds.smsCode || '').trim();
    const res = await this.apiFetch<{
      token: string;
      session_id?: string;
      user: GoUser;
      settings?: any;
    }>('/api/v1/auth/register', {
      method: 'POST',
      body: JSON.stringify({
        username: cleanUsername,
        phone: cleanPhone || undefined,
        sms_code: cleanSmsCode || undefined,
        password: creds.password,
        nickname: (creds.nickname || cleanUsername || cleanPhone).trim(),
        invite_code: (creds.inviteCode || '').trim(),
        device_flag: 1,
        install_id: getOrCreateInstallId(),
        platform: getPlatformTag(),
        device_name: isTauriRuntime() ? '发电报桌面端' : '发电报网页端',
      }),
    }, creds.serverUrl);

    if (creds.serverUrl) {
      setServerBaseUrl(creds.serverUrl);
    }
    fdbFeatureFlags.setCurrentRole(res.user.role);
    if (res.settings) {
      if (res.settings.anti_recall_policy) {
        this.antiRecallPolicy = res.settings.anti_recall_policy;
      }
      fdbFeatureFlags.applyServerSettings(res.settings);
    }
    this.saveAuthToStorage(res.token, res.user, res.session_id);
    this.finishAuthenticatedBootstrap(res.user);
    return res.user;
  }

  public async createQrLoginToken(serverUrl?: string): Promise<{
    token: string;
    qr_url?: string;
    expires_at?: number;
    expires_in?: number;
  }> {
    const body = JSON.stringify({
      install_id: getOrCreateInstallId(),
      platform: getPlatformTag(),
      device_name: isTauriRuntime() ? '发电报桌面端' : '发电报网页端',
    });
    try {
      return await this.apiFetch<{
        token: string;
        qr_url?: string;
        expires_at?: number;
        expires_in?: number;
      }>('/api/v1/auth/qr/create', { method: 'POST', body }, serverUrl);
    } catch (err) {
      if (err instanceof FdbApiError && err.status === 404) {
        return this.apiFetch<{
          token: string;
          qr_url?: string;
          expires_at?: number;
          expires_in?: number;
        }>('/api/v1/auth/qr', { method: 'POST', body }, serverUrl);
      }
      throw err;
    }
  }

  public async pollQrLoginStatus(token: string, serverUrl?: string): Promise<{
    status: string;
    user?: GoUser;
    pendingToken?: string;
    hint?: string;
  }> {
    let res: {
      status?: string;
      token?: string;
      session_id?: string;
      user?: GoUser;
      settings?: any;
      two_fa_required?: boolean;
      pending_token?: string;
      hint?: string;
      code?: string;
      error?: string;
    };
    try {
      res = await this.apiFetch(
        `/api/v1/auth/qr/status?token=${encodeURIComponent(token)}`,
        { method: 'GET' },
        serverUrl,
      );
    } catch (err: any) {
      const challenge = this.handleTwoFaChallengePayload(err?.data, serverUrl);
      if (challenge) {
        return { status: 'two_fa_required', pendingToken: challenge.pendingToken, hint: challenge.hint };
      }
      if (err instanceof FdbApiError && err.status === 404) {
        try {
          res = await this.apiFetch(
            `/api/v1/auth/qr/${encodeURIComponent(token)}`,
            { method: 'GET' },
            serverUrl,
          );
        } catch (fallbackErr: any) {
          const fallbackChallenge = this.handleTwoFaChallengePayload(fallbackErr?.data, serverUrl);
          if (fallbackChallenge) {
            return {
              status: 'two_fa_required',
              pendingToken: fallbackChallenge.pendingToken,
              hint: fallbackChallenge.hint,
            };
          }
          throw fallbackErr;
        }
      } else {
        throw err;
      }
    }

    const bodyChallenge = this.handleTwoFaChallengePayload(res, serverUrl);
    if (bodyChallenge) {
      return { status: 'two_fa_required', pendingToken: bodyChallenge.pendingToken, hint: bodyChallenge.hint };
    }

    const status = String(res?.status || 'pending').toLowerCase();
    if (
      (status === 'authorized' || status === 'confirmed' || status === 'success' || status === 'approved')
      && res?.token
      && res?.user
    ) {
      this.isSigningOut = false;
      this.voluntaryLogoutInFlight = false;
      this.clearPending2FA();
      if (serverUrl) {
        setServerBaseUrl(serverUrl);
      }
      fdbFeatureFlags.setCurrentRole(res.user.role);
      if (res.settings) {
        if (res.settings.anti_recall_policy) {
          this.antiRecallPolicy = res.settings.anti_recall_policy;
        }
        fdbFeatureFlags.applyServerSettings(res.settings);
      }
      this.saveAuthToStorage(res.token, res.user, res.session_id);
      this.finishAuthenticatedBootstrap(res.user);
      return { status: 'authorized', user: res.user };
    }

    return { status };
  }

  private finishAuthenticatedBootstrap(user: GoUser, isReconnecting = false) {
    this.isSigningOut = false;
    this.usersByUid.set(user.uid, user);
    fdbFeatureFlags.setCurrentRole(user.role);
    const { user: apiUser, fullInfo } = mapGoUserToApiUser(user, user.uid);

    this.emit({
      '@type': 'updateConnectionState',
      connectionState: isReconnecting ? 'connectionStateConnecting' : 'connectionStateReady',
    });
    this.emit({
      '@type': 'updateAuthorizationState',
      authorizationState: 'authorizationStateReady',
    });
    this.emit({
      '@type': 'updateSession',
      sessionData: {
        mainDcId: 1,
        keys: { 1: this.token.slice(0, 64) },
      },
    });
    this.emit({
      '@type': 'updateCurrentUser',
      currentUser: apiUser,
      currentUserFullInfo: fullInfo,
    });
    this.emit({ '@type': 'updateApiReady' });

    this.connectWS();
    fdbAppUpdater.startMonitor();
    void fdbFeatureFlags.fetchPublicConfig();
    void this.refreshContactsCache();
    void loadRemoteStickerPacks({
      force: true,
      fetcher: () => this.apiFetch('/api/v1/stickers/packs'),
      baseUrl: getServerBaseUrl(),
    });
  }

  public async refreshContactsCache() {
    try {
      const [res, cfRes] = await Promise.all([
        this.apiFetch<{ contacts?: GoContact[] }>('/api/v1/contacts?limit=200'),
        fdbFeatureFlags.isAllowed('allow_stories')
          ? this.apiFetch<{ user_ids?: any[]; close_friends?: any[]; users?: any[] }>('/api/v1/stories/close-friends')
            .catch(() => undefined)
          : Promise.resolve(undefined),
      ]);
      const closeFriendSet = new Set<string>();
      if (cfRes) {
        const rawCf = Array.isArray(cfRes.user_ids)
          ? cfRes.user_ids
          : (Array.isArray(cfRes.close_friends)
            ? cfRes.close_friends
            : (Array.isArray(cfRes.users) ? cfRes.users : []));
        for (const item of rawCf) {
          const uid = typeof item === 'string' ? item.trim() : String(item?.uid || item?.user_uid || '').trim();
          if (uid) closeFriendSet.add(uid);
        }
        setKnownCloseFriends(Array.from(closeFriendSet));
      }
      for (const c of res?.contacts || []) {
        markKnownContact(c.uid, true);
        const existing = this.usersByUid.get(c.uid) as (GoUser & GoContact) | undefined;
        const merged: GoContact = {
          ...(existing || {}),
          ...c,
          fdb_id: c.fdb_id ?? existing?.fdb_id,
          is_contact: true,
          is_mutual_contact: c.is_mutual_contact ?? existing?.is_mutual_contact,
          is_close_friend: cfRes
            ? closeFriendSet.has(c.uid)
            : (c.is_close_friend ?? existing?.is_close_friend),
          remark: c.remark ?? c.contact_remark ?? existing?.remark,
          contact_remark: c.contact_remark ?? c.remark ?? existing?.contact_remark,
        };
        this.usersByUid.set(c.uid, merged);
        const mapped = mapGoUserToApiUser(merged, this.currentUser?.uid);
        this.enqueueEmit({
          '@type': 'updateUser',
          id: mapped.user.id,
          user: mapped.user,
          fullInfo: mapped.fullInfo,
        });
      }
    } catch {
      // ignore background contact sync errors
    }
  }

  public syncUserProfile(
    patch: Partial<GoUser> & { uid: string },
    seedAvatarBlob?: Blob,
    seedVideoBlob?: Blob,
  ): { user: ApiUser; fullInfo: any } {
    const existing = this.usersByUid.get(patch.uid) as (GoUser & GoContact) | undefined;
    const merged: GoUser = {
      ...(existing as GoUser | undefined),
      ...patch,
      uid: patch.uid,
      fdb_id: patch.fdb_id ?? existing?.fdb_id,
      username: patch.username ?? existing?.username ?? '',
      nickname: patch.nickname ?? existing?.nickname ?? '',
      avatar_photo_id: patch.avatar_photo_id !== undefined
        ? patch.avatar_photo_id
        : (patch.avatar_url === '' && !patch.avatar_video_url && !patch.video_file_id
          ? ''
          : (patch.avatar_url !== undefined && patch.avatar_url !== existing?.avatar_url
            ? ''
            : existing?.avatar_photo_id)),
      avatar_url: patch.avatar_url !== undefined ? patch.avatar_url : (existing?.avatar_url || ''),
      avatar_video_url: patch.avatar_video_url !== undefined
        ? patch.avatar_video_url
        : (existing?.avatar_video_url || ''),
      video_file_id: patch.video_file_id !== undefined
        ? patch.video_file_id
        : (patch.avatar_video_url === '' ? '' : (existing?.video_file_id || '')),
      has_video_avatar: patch.has_video_avatar !== undefined
        ? patch.has_video_avatar
        : (patch.avatar_video_url === '' ? false : existing?.has_video_avatar),
      video_start_ts: patch.video_start_ts !== undefined
        ? patch.video_start_ts
        : (patch.avatar_video_start_ts !== undefined
          ? patch.avatar_video_start_ts
          : (patch.avatar_video_url === '' ? 0 : (existing?.video_start_ts ?? existing?.avatar_video_start_ts))),
      avatar_video_start_ts: patch.video_start_ts !== undefined
        ? patch.video_start_ts
        : (patch.avatar_video_start_ts !== undefined
          ? patch.avatar_video_start_ts
          : (patch.avatar_video_url === '' ? 0 : (existing?.avatar_video_start_ts ?? existing?.video_start_ts))),
      bio: patch.bio !== undefined ? patch.bio : (existing?.bio || ''),
      role: patch.role ?? existing?.role ?? 'member',
      status: (patch as GoUser).status ?? (existing as GoUser | undefined)?.status ?? 'active',
      is_contact: patch.is_contact !== undefined ? patch.is_contact : existing?.is_contact,
      is_mutual_contact: patch.is_mutual_contact !== undefined
        ? patch.is_mutual_contact
        : existing?.is_mutual_contact,
      contact_remark: patch.contact_remark !== undefined
        ? patch.contact_remark
        : (patch.remark !== undefined ? patch.remark : existing?.contact_remark),
      remark: patch.remark !== undefined
        ? patch.remark
        : (patch.contact_remark !== undefined ? patch.contact_remark : existing?.remark),
    };
    this.usersByUid.set(merged.uid, merged);

    const isSelf = Boolean(this.currentUser && this.currentUser.uid === merged.uid);
    if (isSelf) {
      this.currentUser = merged;
      this.writeAuthSessionValues({ [STORAGE_USER_KEY]: JSON.stringify(merged) });
    }

    const mapped = mapGoUserToApiUser(merged, this.currentUser?.uid);
    const tgId = mapped.user.id;
    const avatarPhotoId = mapped.user.avatarPhotoId;
    if (seedAvatarBlob && avatarPhotoId) {
      seedMemoryBlob(`avatar${tgId}?${avatarPhotoId}`, seedAvatarBlob);
      seedMemoryBlob(`profile${tgId}?${avatarPhotoId}`, seedAvatarBlob);
      seedMemoryBlob(`photo${avatarPhotoId}`, seedAvatarBlob);
      seedMemoryBlob(`photo${avatarPhotoId}?size=c`, seedAvatarBlob);
      seedMemoryBlob(`photo${avatarPhotoId}?size=x`, seedAvatarBlob);
      seedMemoryBlob(`photo${avatarPhotoId}?size=m`, seedAvatarBlob);
      seedMemoryBlob(`avatar${tgId}`, seedAvatarBlob);
      seedMemoryBlob(`profile${tgId}`, seedAvatarBlob);
    }
    if (seedVideoBlob && avatarPhotoId) {
      seedMemoryBlob(`photo${avatarPhotoId}?size=u`, seedVideoBlob);
      seedMemoryBlob(`avatar${tgId}?${avatarPhotoId}&size=u`, seedVideoBlob);
    }

    const chat = mapGoUserToPrivateChat(merged, this.currentUser?.uid);
    this.emit({
      '@type': 'updateUser',
      id: tgId,
      user: mapped.user,
      fullInfo: mapped.fullInfo,
    });
    this.emit({
      '@type': 'updateChat',
      id: chat.id,
      chat: {
        title: chat.title,
        avatarPhotoId: chat.avatarPhotoId,
        usernames: chat.usernames,
        hasUsername: chat.hasUsername,
      },
      noTopChatsRequest: true,
    });
    if (isSelf) {
      this.emit({
        '@type': 'updateCurrentUser',
        currentUser: mapped.user,
        currentUserFullInfo: mapped.fullInfo,
      });
    }
    return { user: mapped.user, fullInfo: mapped.fullInfo };
  }

  private async syncActiveChatGap() {
    const active = this.activeChatPeer;
    if (!active || !this.currentUser) return;
    try {
      const existing = this.messagesByChatTgId.get(active.tgChatId);
      const res = await this.apiFetch<{ messages?: GoAuditMessage[] }>(
        `/api/v1/messages/history?channel_id=${encodeURIComponent(active.channelId)}&channel_type=${active.channelType}&limit=100`,
      );
      if (!res || !Array.isArray(res.messages)) return;
      const groupId = active.channelType === 2 ? active.channelId : undefined;
      let latestMsg: ApiMessage | undefined;
      const serverMsgIds = new Set<number>();
      let minServerId = Number.POSITIVE_INFINITY;
      let minServerDate = Number.POSITIVE_INFINITY;

      for (const m of res.messages) {
        const apiMsg = mapGoAuditMessageToApiMessage(m, active.tgChatId, this.currentUser.uid, groupId);
        serverMsgIds.add(apiMsg.id);
        if (apiMsg.id > 0 && apiMsg.id < minServerId) minServerId = apiMsg.id;
        if (apiMsg.date > 0 && apiMsg.date < minServerDate) minServerDate = apiMsg.date;
        if (
          !latestMsg
          || apiMsg.id > latestMsg.id
          || (apiMsg.id === latestMsg.id && apiMsg.date >= latestMsg.date)
        ) {
          latestMsg = apiMsg;
        }
        const prev = existing?.get(apiMsg.id);
        const prevRaw = this.rawMessagesByGoId.get(m.message_id);
        if (!prev) {
          this.rememberMessage(active.tgChatId, apiMsg, m);
          this.enqueueEmit({
            '@type': 'newMessage',
            chatId: active.tgChatId,
            id: apiMsg.id,
            message: apiMsg,
          });
        } else {
          const editedChanged = Boolean(m.is_edited) !== Boolean(prev.isEdited)
            || Boolean(m.is_edited) !== Boolean(prevRaw?.is_edited);
          const recalledChanged = Boolean(m.is_recalled) !== Boolean(prevRaw?.is_recalled);
          const textChanged = (apiMsg.content?.text?.text || '') !== (prev.content?.text?.text || '');
          if (editedChanged || recalledChanged || textChanged) {
            this.rememberMessage(active.tgChatId, apiMsg, m);
            this.enqueueEmit({
              '@type': 'updateMessage',
              chatId: active.tgChatId,
              id: apiMsg.id,
              message: {
                content: apiMsg.content,
                isEdited: apiMsg.isEdited,
                editDate: apiMsg.editDate,
              },
            });
          }
        }
      }

      // Prune locally cached messages within the synced window that were hard-deleted on server while offline
      if (existing && existing.size > 0) {
        const prunedIds: number[] = [];
        if (res.messages.length === 0) {
          existing.forEach((msg, msgId) => {
            if (msgId > 0 && !msg.sendingState) {
              prunedIds.push(msgId);
            }
          });
        } else if (Number.isFinite(minServerId)) {
          existing.forEach((msg, msgId) => {
            if (msgId > 0 && !msg.sendingState && !serverMsgIds.has(msgId)) {
              const withinWindow = msgId >= minServerId
                || (Number.isFinite(minServerDate) && msg.date >= minServerDate);
              if (withinWindow) {
                prunedIds.push(msgId);
              }
            }
          });
        }
        if (prunedIds.length > 0) {
          for (const id of prunedIds) {
            existing.delete(id);
          }
          this.enqueueEmit({
            '@type': 'deleteMessages',
            ids: prunedIds,
            chatId: active.tgChatId,
          });
        }
      }

      if (latestMsg) {
        this.ensureChatListedInActive(active.tgChatId);
        this.enqueueEmit({
          '@type': 'updateChatLastMessage',
          id: active.tgChatId,
          lastMessage: latestMsg,
        });
      }
    } catch {
      // ignore catch-up errors
    }
  }

  public connectWS() {
    this.disconnectWS();
    if (!this.token) return;
    if (typeof navigator !== 'undefined' && navigator.onLine === false) {
      this.closedManually = false;
      this.emit({
        '@type': 'updateConnectionState',
        connectionState: 'connectionStateConnecting',
      });
      return;
    }
    this.closedManually = false;

    const wsUrl = getWebSocketUrl(this.token);
    try {
      const ws = new WebSocket(wsUrl);
      this.ws = ws;

      // 10s CONNECTING timeout so half-open sockets fail fast and trigger reconnect/failover
      if (this.connectTimeoutTimer) {
        window.clearTimeout(this.connectTimeoutTimer);
      }
      this.connectTimeoutTimer = window.setTimeout(() => {
        this.connectTimeoutTimer = undefined;
        if (this.ws === ws && ws.readyState === WebSocket.CONNECTING) {
          this.recordDiagnosticError('ws', 'ws_connect_timeout_10s');
          try {
            ws.close(4000, 'connect_timeout');
          } catch {
            // ignore
          }
        }
      }, 10_000);

      ws.onopen = () => {
        if (this.ws !== ws) return;
        if (this.connectTimeoutTimer) {
          window.clearTimeout(this.connectTimeoutTimer);
          this.connectTimeoutTimer = undefined;
        }
        const isReconnect = this.hasConnectedOnce;
        this.hasConnectedOnce = true;
        this.wsConnectedAt = Date.now();
        this.reconnectAttempts = 0;
        this.consecutiveWsFailures = 0;
        this.consecutive1006Count = 0;
        this.isMarkedConnecting = false;
        this.emit({
          '@type': 'updateConnectionState',
          connectionState: 'connectionStateReady',
        });
        if (this.needsMeRetry) {
          void this.refreshCurrentUserMe();
        }
        if (this.subscribedPresenceUids.length > 0) {
          this.sendWSJson({
            type: 'presence.subscribe',
            uids: this.subscribedPresenceUids,
          });
        }
        if (isReconnect) {
          this.reconnectCount += 1;
          this.emit({ '@type': 'requestSync' });
          void this.syncActiveChatGap();
        }
        // China ISP/4G/5G NAT-safe heartbeat: 15s ping + 6s dead-link detection
        if (this.pingTimer) window.clearInterval(this.pingTimer);
        this.pingTimer = window.setInterval(() => {
          if (this.ws !== ws) return;
          if (this.ws?.readyState === WebSocket.OPEN) {
            try {
              this.ws.send(JSON.stringify({ type: 'ping' }));
              if (this.pongTimeoutTimer) window.clearTimeout(this.pongTimeoutTimer);
              this.pongTimeoutTimer = window.setTimeout(() => {
                if (this.ws !== ws) return;
                this.recordDiagnosticError('ws', 'ping_timeout');
                // Socket went silent across NAT — force clean reconnect immediately!
                try {
                  this.ws?.close(4000, 'ping_timeout');
                } catch {
                  // ignore
                }
              }, 6000);
            } catch {
              // ignore
            }
          }
        }, 15000);
      };

      ws.onmessage = (ev) => {
        if (this.ws !== ws) return;
        if (this.pongTimeoutTimer) {
          window.clearTimeout(this.pongTimeoutTimer);
          this.pongTimeoutTimer = undefined;
        }
        if (this.isMarkedConnecting) {
          this.isMarkedConnecting = false;
          this.emit({
            '@type': 'updateConnectionState',
            connectionState: 'connectionStateReady',
          });
        }
        try {
          const safeRaw = String(ev.data).replace(
            /"(call_id|access_hash|key_fingerprint|perm_auth_key_id)"\s*:\s*(-?\d{16,})/g,
            '"$1":"$2"',
          );
          const evt = JSON.parse(safeRaw) as GoWSEvent;
          this.handleWSEvent(evt);
        } catch {
          // ignore malformed frames
        }
      };

      ws.onclose = (ev: CloseEvent) => {
        if (this.ws !== ws) return;
        this.lastDisconnectAt = Date.now();
        if (this.connectTimeoutTimer) {
          window.clearTimeout(this.connectTimeoutTimer);
          this.connectTimeoutTimer = undefined;
        }
        if (this.pingTimer) {
          window.clearInterval(this.pingTimer);
          this.pingTimer = undefined;
        }
        if (this.pongTimeoutTimer) {
          window.clearTimeout(this.pongTimeoutTimer);
          this.pongTimeoutTimer = undefined;
        }

        // Handle explicit server kick/revocation/ban close codes immediately
        if (ev.code === 4001) {
          if (this.voluntaryLogoutInFlight || this.closedManually) return;
          this.forceLocalSignOut(ev.reason || '当前设备已被下线，请重新登录');
          return;
        }
        if (ev.code === 4003) {
          if (this.voluntaryLogoutInFlight) return;
          this.forceLocalSignOut(ev.reason || '账号已冻结或封禁，请联系客服处理');
          return;
        }

        if (this.closedManually || !this.token) return;
        if (ev.code !== 1000) {
          this.recordDiagnosticError('ws', `close code=${ev.code} reason=${ev.reason || 'none'}`);
        }

        // Detect revoked/banned session behind opaque proxy 1006 close on 2nd consecutive 1006
        if (ev.code === 1006) {
          this.consecutive1006Count += 1;
          if (this.consecutive1006Count === 2 || (this.consecutive1006Count > 2 && this.consecutive1006Count % 3 === 0)) {
            void this.refreshCurrentUserMe();
          }
        } else {
          this.consecutive1006Count = 0;
        }

        this.isMarkedConnecting = true;
        this.emit({
          '@type': 'updateConnectionState',
          connectionState: 'connectionStateConnecting',
        });

        // Pause reconnect loop when browser is offline; `online` listener resumes immediately
        if (typeof navigator !== 'undefined' && navigator.onLine === false) {
          return;
        }

        this.consecutiveWsFailures += 1;
        const capDelay = WS_BACKOFF_CAPS_MS[Math.min(this.reconnectAttempts, WS_BACKOFF_CAPS_MS.length - 1)];
        // Truncated exponential backoff (1s -> 2s -> 4s -> 8s -> 15s -> 30s) with full jitter
        const delayMs = Math.max(350, Math.round(Math.random() * capDelay));
        this.reconnectAttempts += 1;
        const shouldFailover = this.consecutiveWsFailures >= 2;

        if (this.reconnectTimer) {
          window.clearTimeout(this.reconnectTimer);
        }
        this.reconnectTimer = window.setTimeout(() => {
          this.reconnectTimer = undefined;
          if (this.closedManually || !this.token) return;
          if (typeof navigator !== 'undefined' && navigator.onLine === false) return;
          if (shouldFailover) {
            void discoverHealthyEndpoint()
              .catch(() => undefined)
              .finally(() => {
                if (!this.closedManually && this.token) {
                  this.connectWS();
                }
              });
            return;
          }
          this.connectWS();
        }, delayMs);
      };

      ws.onerror = () => {
        if (this.ws !== ws) return;
        this.recordDiagnosticError('ws', 'ws_error_event');
        // onclose will trigger backoff / failover reconnect
      };
    } catch {
      // ignore
    }
  }

  public disconnectWS() {
    this.closedManually = true;
    if (this.connectTimeoutTimer) {
      window.clearTimeout(this.connectTimeoutTimer);
      this.connectTimeoutTimer = undefined;
    }
    if (this.reconnectTimer) {
      window.clearTimeout(this.reconnectTimer);
      this.reconnectTimer = undefined;
    }
    if (this.pingTimer) {
      window.clearInterval(this.pingTimer);
      this.pingTimer = undefined;
    }
    if (this.pongTimeoutTimer) {
      window.clearTimeout(this.pongTimeoutTimer);
      this.pongTimeoutTimer = undefined;
    }
    if (this.presenceSubTimer) {
      window.clearTimeout(this.presenceSubTimer);
      this.presenceSubTimer = undefined;
    }
    if (this.ws) {
      const oldWs = this.ws;
      this.ws = undefined;
      try {
        oldWs.close(1000, 'client_close');
      } catch {
        // ignore
      }
    }
  }

  public sendWSJson(data: Record<string, any>) {
    if (this.ws?.readyState === WebSocket.OPEN) {
      try {
        this.ws.send(JSON.stringify(data));
      } catch {
        // ignore
      }
    }
  }

  private resolveTgChatIdFromEvent(evt: GoWSEvent): { tgChatId: string; groupId?: string } {
    if (evt.channel_type === 2 && evt.channel_id) {
      return { tgChatId: goGroupIdToTgId(evt.channel_id), groupId: evt.channel_id };
    }
    const myUid = this.currentUser?.uid;
    let peerUid = evt.from_uid || '';
    if (evt.channel_id?.startsWith('p:')) {
      const parts = evt.channel_id.split(':');
      if (parts.length === 3) {
        peerUid = parts[1] === myUid ? parts[2] : parts[1];
      }
    } else if (
      evt.channel_id && (
        evt.type === 'draft.updated'
        || evt.from_uid === myUid
        || (!evt.from_uid && evt.channel_type === 1)
      )
    ) {
      peerUid = evt.channel_id;
    }
    return { tgChatId: goUserIdToTgId(peerUid || myUid || 'u_unknown') };
  }

  private ensurePeerUserKnown(uid?: string, fallbackName?: string) {
    if (!uid || uid === this.currentUser?.uid || this.usersByUid.has(uid)) return;
    const stub: GoUser = {
      uid,
      username: uid,
      nickname: fallbackName || uid,
      role: 'member',
      online: true,
    };
    this.usersByUid.set(uid, stub);
    const { user, fullInfo } = mapGoUserToApiUser(stub, this.currentUser?.uid);
    this.emit({ '@type': 'updateUser', id: user.id, user, fullInfo });
  }

  private handleWSEvent(evt: GoWSEvent) {
    if (!evt?.type) return;

    switch (evt.type) {
      case 'ws.ready': {
        if (evt.payload?.session_id) {
          this.sessionId = String(evt.payload.session_id);
          this.writeAuthSessionValues({ [STORAGE_SESSION_ID_KEY]: this.sessionId });
        }
        break;
      }

      case 'config.updated': {
        if (evt.payload) {
          const prevAllowMiniApps = fdbFeatureFlags.isAllowed('allow_mini_apps');
          if (evt.payload.anti_recall_policy) {
            this.antiRecallPolicy = String(evt.payload.anti_recall_policy);
          }
          fdbFeatureFlags.applyServerSettings(evt.payload);
          const globalProtect = fdbFeatureFlags.isAllowed('global_protect_content');
          const allowViewGroupMembers = fdbFeatureFlags.isAllowed('allow_view_group_members');
          const allowGroupCall = fdbFeatureFlags.isAllowed('allow_group_call');
          const allowVideoCall = fdbFeatureFlags.isAllowed('allow_video_call');
          const allowScreenShare = fdbFeatureFlags.isAllowed('allow_screen_share');
          const allowMiniApps = fdbFeatureFlags.isAllowed('allow_mini_apps');
          this.groupsById.forEach((g) => {
            const tgId = goGroupIdToTgId(g.group_id);
            this.enqueueEmit({
              '@type': 'updateChat',
              id: tgId,
              chat: { isProtected: Boolean(g.protect_content || globalProtect) },
            });
            const myRole = String(g.my_role || '').trim().toLowerCase();
            const isGroupAdmin = Boolean(
              myRole === 'owner'
              || myRole === 'admin'
              || (this.currentUser?.uid && g.owner_uid === this.currentUser.uid)
              || this.currentUser?.role === 'admin'
              || this.currentUser?.role === 'super_admin',
            );
            if (!allowViewGroupMembers) {
              this.enqueueEmit({
                '@type': 'updateChatFullInfo',
                id: tgId,
                fullInfo: {
                  members: undefined,
                  adminMembersById: undefined,
                  canViewMembers: false,
                  areParticipantsHidden: true,
                },
              });
            } else {
              this.enqueueEmit({
                '@type': 'updateChatFullInfo',
                id: tgId,
                fullInfo: {
                  canViewMembers: !g.participants_hidden || isGroupAdmin,
                  areParticipantsHidden: g.participants_hidden || undefined,
                },
              });
            }
          });
          this.usersByUid.forEach((u) => {
            const tgId = goUserIdToTgId(u.uid, u.fdb_id);
            this.enqueueEmit({
              '@type': 'updateChat',
              id: tgId,
              chat: {
                isProtected: Boolean(
                  u.no_forwards_my_enabled || u.no_forwards_peer_enabled || globalProtect,
                ),
              },
            });
          });

          const meshCallId = groupCallMesh.getActiveCallId();
          const reduxCallId = (() => {
            try {
              return getGlobal()?.groupCalls?.activeGroupCallId || '';
            } catch {
              return '';
            }
          })();
          const activeCallId = meshCallId || reduxCallId;
          if (!allowGroupCall && activeCallId) {
            groupCallMesh.leave();
            let dispatchedLeave = false;
            try {
              const actions = getActions();
              if ('leaveGroupCall' in actions && reduxCallId) {
                actions.leaveGroupCall({ isFromLibrary: true, tabId: getCurrentTabId() });
                dispatchedLeave = true;
              }
            } catch {
              // ignore when global/actions uninitialized in tests
            }
            if (!dispatchedLeave) {
              void this.apiFetch(`/api/v1/calls/group/${encodeURIComponent(activeCallId)}/leave`, {
                method: 'POST',
              }).catch(() => undefined);
            }
          } else if (activeCallId) {
            if (!allowVideoCall && groupCallMesh.isStreamEnabled('video')) {
              void groupCallMesh.toggleStream('video', false);
              let syncedVideo = false;
              try {
                const actions = getActions();
                if ('toggleGroupCallVideo' in actions && reduxCallId) {
                  actions.toggleGroupCallVideo({ value: false });
                  syncedVideo = true;
                }
              } catch {
                // ignore
              }
              if (!syncedVideo && this.currentUser?.uid) {
                void this.apiFetch(
                  `/api/v1/calls/group/${encodeURIComponent(activeCallId)}/participants/${encodeURIComponent(this.currentUser.uid)}`,
                  {
                    method: 'PATCH',
                    body: JSON.stringify({ is_video_on: false }),
                  },
                ).catch(() => undefined);
              }
            }
            if (!allowScreenShare && groupCallMesh.isStreamEnabled('presentation')) {
              groupCallMesh.stopScreenShare(true);
              this.enqueueEmit({ '@type': 'updateGroupCallLeavePresentation' });
            }
          }
          if (!allowVideoCall && webrtcCallManager.getState()?.isVideo && !webrtcCallManager.getState()?.isCameraOff) {
            webrtcCallManager.disableCamera();
          }
          if (!allowScreenShare && webrtcCallManager.getState()?.isScreenSharing) {
            void webrtcCallManager.stopScreenShare();
          }
          if (allowMiniApps !== prevAllowMiniApps) {
            this.enqueueEmit({ '@type': 'updateAttachMenuBots' });
          }
          if (!fdbFeatureFlags.isAllowed('allow_group_call_comments')) {
            this.clearGroupCallComments();
          }
          try {
            const actions = getActions();
            const tabId = getCurrentTabId();
            if (!fdbFeatureFlags.isAiComposeEnabled()) {
              if ('closeAiMessageEditorModal' in actions) actions.closeAiMessageEditorModal({ tabId });
              if ('closeAiToneEditorModal' in actions) actions.closeAiToneEditorModal({ tabId });
              if ('closeAiTonePreview' in actions) actions.closeAiTonePreview({ tabId });
            }
            if (!fdbFeatureFlags.isAllowed('allow_member_tags')) {
              if ('closeEditRankModal' in actions) actions.closeEditRankModal({ tabId });
              if ('closeRankModal' in actions) actions.closeRankModal({ tabId });
            }
          } catch {
            // ignore when global/actions uninitialized in tests
          }

          this.enqueueEmit({ '@type': 'updateConfig' });
        }
        this.scheduleMeRefresh();
        break;
      }

      case 'user.updated': {
        const u = evt.payload?.user;
        if (u?.uid) {
          this.syncUserProfile(u);
          if (this.currentUser && u.uid === this.currentUser.uid) {
            this.scheduleMeRefresh();
          } else if (this.usersByUid.has(u.uid) || evt.payload?.avatar_updated) {
            this.schedulePeerProfileRefresh(u.uid);
          }
        }
        break;
      }

      case 'contact.updated': {
        const payload = evt.payload || {};
        const myUid = this.currentUser?.uid;
        const rawUser = (payload.user || payload.contact) as (GoUser & GoContact) | undefined;
        const actorUid = String(payload.actor_uid || evt.from_uid || '');
        const rawPeerUid = String(
          rawUser?.uid
          || payload.peer_uid
          || payload.target_uid
          || payload.uid
          || evt.target_uid
          || '',
        );

        // Peer-side notification: another user (actorUid) added/deleted us; only our mutual status with actorUid changes.
        if (myUid && actorUid && actorUid !== myUid && rawPeerUid === myUid) {
          const existingActor = this.usersByUid.get(actorUid) as (GoUser & GoContact) | undefined;
          const myHasActor = existingActor?.is_contact !== undefined
            ? Boolean(existingActor.is_contact)
            : knownContactUids.has(actorUid);
          const nextMutual = myHasActor && Boolean(payload.is_mutual_contact ?? payload.mutual);
          if (existingActor) {
            existingActor.is_mutual_contact = nextMutual;
          }
          const tgId = goUserIdToTgId(actorUid, existingActor?.fdb_id);
          if (getGlobal()?.users?.byId?.[tgId]) {
            this.emit({
              '@type': 'updateUser',
              id: tgId,
              user: {
                isMutualContact: nextMutual ? true : undefined,
              },
            });
          }
          break;
        }

        const peerUid = rawPeerUid || actorUid;
        if (!peerUid || peerUid === myUid) break;

        const action = String(payload.action || '').toLowerCase();
        const isDeleted = action === 'delete' || action === 'deleted' || action === 'remove' || action === 'removed';
        const existing = this.usersByUid.get(peerUid) as (GoUser & GoContact) | undefined;
        const isContact: boolean = typeof payload.is_contact === 'boolean'
          ? payload.is_contact
          : (typeof rawUser?.is_contact === 'boolean'
            ? rawUser.is_contact
            : (isDeleted
              ? false
              : (action === 'add' || action === 'added' || action === 'update' || action === 'updated'
                ? true
                : Boolean(existing?.is_contact ?? knownContactUids.has(peerUid)))));
        const isMutual: boolean = typeof payload.is_mutual_contact === 'boolean'
          ? payload.is_mutual_contact
          : (typeof payload.mutual === 'boolean'
            ? payload.mutual
            : (typeof rawUser?.is_mutual_contact === 'boolean'
              ? rawUser.is_mutual_contact
              : (isContact ? Boolean(existing?.is_mutual_contact) : false)));

        const explicitRemark = payload.contact_remark !== undefined
          ? String(payload.contact_remark || '').trim()
          : (payload.remark !== undefined
            ? String(payload.remark || '').trim()
            : (rawUser?.contact_remark !== undefined
              ? String(rawUser.contact_remark || '').trim()
              : (rawUser?.remark !== undefined ? String(rawUser.remark || '').trim() : undefined)));
        const nextRemark = isContact
          ? (explicitRemark !== undefined ? explicitRemark : (existing?.contact_remark ?? existing?.remark ?? ''))
          : '';

        const explicitNote = payload.contact_note !== undefined
          ? String(payload.contact_note || '')
          : (payload.note !== undefined
            ? String(payload.note || '')
            : (rawUser?.contact_note !== undefined
              ? String(rawUser.contact_note || '')
              : (rawUser?.note !== undefined ? String(rawUser.note || '') : undefined)));

        markKnownContact(peerUid, isContact);
        const fdbId = rawUser?.fdb_id ?? payload.fdb_id ?? existing?.fdb_id;
        if (fdbId) {
          registerGoUserFdbId(peerUid, fdbId);
        }

        if (existing || rawUser) {
          const merged: GoUser & GoContact = {
            ...(existing || {}),
            ...(rawUser || {}),
            uid: peerUid,
            fdb_id: fdbId,
            username: rawUser?.username ?? existing?.username ?? '',
            nickname: rawUser?.nickname ?? existing?.nickname ?? '',
            role: rawUser?.role ?? existing?.role ?? 'member',
            is_contact: isContact,
            is_mutual_contact: isMutual,
            remark: nextRemark,
            contact_remark: nextRemark,
            ...(explicitNote !== undefined ? { note: explicitNote, contact_note: explicitNote } : {}),
          };
          this.usersByUid.set(peerUid, merged);

          const mapped = mapGoUserToApiUser(merged, myUid);
          const settings = this.buildPeerSettings(peerUid);
          mapped.fullInfo.settings = settings;
          const chat = mapGoUserToPrivateChat(merged, myUid);
          const globalState = getGlobal();

          if (!isContact && globalState?.users?.byId?.[mapped.user.id]) {
            this.emit({ '@type': 'deleteContact', id: mapped.user.id });
          }
          this.emit({
            '@type': 'updateUser',
            id: mapped.user.id,
            user: mapped.user,
            fullInfo: mapped.fullInfo,
          });
          this.emit({
            '@type': 'updateUserFullInfo',
            id: mapped.user.id,
            fullInfo: {
              settings,
              ...(explicitNote !== undefined
                ? { note: explicitNote ? { text: explicitNote, entities: [] } : undefined }
                : {}),
            },
          });
          if (globalState?.chats?.byId?.[chat.id]) {
            this.emit({
              '@type': 'updateChat',
              id: chat.id,
              chat: { title: chat.title, avatarPhotoId: chat.avatarPhotoId },
              noTopChatsRequest: true,
            });
          } else if (isContact) {
            this.emit({
              '@type': 'updateChat',
              id: chat.id,
              chat,
              noTopChatsRequest: true,
            });
          }
        } else {
          const tgId = goUserIdToTgId(peerUid, fdbId);
          const globalState = getGlobal();
          if (globalState?.users?.byId?.[tgId]) {
            const settings = this.buildPeerSettings(peerUid);
            if (!isContact) {
              this.emit({ '@type': 'deleteContact', id: tgId });
            }
            this.emit({
              '@type': 'updateUser',
              id: tgId,
              user: {
                isContact: isContact ? true : undefined,
                isMutualContact: isContact && isMutual ? true : undefined,
              },
            });
            this.emit({
              '@type': 'updateUserFullInfo',
              id: tgId,
              fullInfo: { settings },
            });
          }
        }
        break;
      }

      case 'group.updated': {
        const action = String(evt.payload?.action || '').trim().toLowerCase();
        const g = evt.payload?.group as GoGroup | undefined;
        const targetGroupId = String(g?.group_id || evt.payload?.group_id || evt.channel_id || '').trim();
        const myUid = this.currentUser?.uid;
        const affectedUid = String(
          evt.payload?.target_uid
          || evt.target_uid
          || evt.payload?.member_uid
          || evt.payload?.admin_uid
          || evt.payload?.uid
          || '',
        );

        if (
          targetGroupId
          && (action === 'kicked' || action === 'removed' || action === 'banned' || action === 'dissolved')
          && (action === 'dissolved' || (myUid && affectedUid === myUid))
        ) {
          this.markGroupMembershipRevoked(
            targetGroupId,
            action === 'dissolved' ? '该群组已解散' : '您已被移出该群组',
          );
          break;
        }

        if (g?.group_id) {
          const prev = this.groupsById.get(g.group_id);
          const merged: GoGroup = prev ? { ...prev, ...g } : { ...g };
          if (prev) {
            if (!g.my_role && prev.my_role) {
              merged.my_role = prev.my_role;
            }
            if (g.my_admin_rights === undefined && g.my_admin_rights_json === undefined && !g.my_role) {
              if (prev.my_admin_rights !== undefined) merged.my_admin_rights = prev.my_admin_rights;
              if (prev.my_admin_rights_json !== undefined) merged.my_admin_rights_json = prev.my_admin_rights_json;
            }
            if (g.my_banned_rights === undefined && g.my_banned_rights_json === undefined && g.my_is_muted === undefined) {
              if (prev.my_banned_rights !== undefined) merged.my_banned_rights = prev.my_banned_rights;
              if (prev.my_banned_rights_json !== undefined) merged.my_banned_rights_json = prev.my_banned_rights_json;
              if (prev.my_is_muted !== undefined) merged.my_is_muted = prev.my_is_muted;
              if (prev.my_banned_until !== undefined) merged.my_banned_until = prev.my_banned_until;
            }
          }
          this.groupsById.set(g.group_id, merged);
          const { chat, fullInfo } = mapGoGroupToApiChat(merged, this.currentUser?.uid, this.currentUser?.role);
          this.emit({ '@type': 'updateChat', id: chat.id, chat });
          this.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });

          if (myUid && (affectedUid === myUid || (prev && prev.owner_uid !== g.owner_uid))) {
            void this.apiFetch<{ group?: GoGroup } & Partial<GoGroup>>(`/api/v1/groups/${encodeURIComponent(g.group_id)}`)
              .then((res) => {
                const candidate = res?.group || res;
                if (!candidate?.group_id) return;
                const freshGroup = candidate as GoGroup;
                this.groupsById.set(freshGroup.group_id, freshGroup);
                const fresh = mapGoGroupToApiChat(freshGroup, this.currentUser?.uid, this.currentUser?.role);
                this.emit({ '@type': 'updateChat', id: fresh.chat.id, chat: fresh.chat });
                this.emit({ '@type': 'updateChatFullInfo', id: fresh.chat.id, fullInfo: fresh.fullInfo });
              })
              .catch((err: unknown) => {
                if (err instanceof FdbApiError && (err.status === 403 || err.status === 404)) {
                  this.markGroupMembershipRevoked(g.group_id, '您已不在该群组中');
                }
              });
          }
        }
        break;
      }

      case 'app.update_available': {
        fdbAppUpdater.handleWsUpdateAvailable(evt.payload);
        break;
      }

      case 'mini_apps.updated': {
        const updatedAppId = evt.payload?.id ?? evt.payload?.app_id ?? evt.payload?.mini_app_id;
        invalidateMiniAppLaunchCache(updatedAppId !== undefined ? String(updatedAppId) : undefined);
        this.emit({ '@type': 'updateAttachMenuBots' });
        break;
      }

      case 'service.banner': {
        const bannerTitle = String(evt.payload?.title || '').trim();
        const rawBannerText = String(evt.payload?.message || bannerTitle || '').trim();
        if (rawBannerText) {
          const looksLikeOtp = /(?:登录验证码|验证码|登录码|login\s*code|verification\s*code)/i.test(`${bannerTitle}\n${rawBannerText}`)
            && /(?:^|[^\d])\d{5,8}(?:$|[^\d])/.test(rawBannerText);
          const safeBannerText = looksLikeOtp
            ? '收到一条登录验证码，请打开「发电报」服务通知查看'
            : rawBannerText;
          this.emit({ '@type': 'fdbToast', message: safeBannerText } as any);
        }
        break;
      }

      case 'presence.snapshot': {
        if (!fdbFeatureFlags.isAllowed('allow_online_presence')) break;
        const statuses: Record<string, boolean> = evt.payload?.online || evt.payload?.statuses || {};
        const nowExp = Math.floor(Date.now() / 1000) + 600;
        Object.entries(statuses).forEach(([uid, online]) => {
          const tgId = goUserIdToTgId(uid);
          const cached = this.usersByUid.get(uid);
          if (cached) cached.online = Boolean(online);
          this.enqueueEmit({
            '@type': 'updateUserStatus',
            userId: tgId,
            status: online
              ? { type: 'userStatusOnline', expires: nowExp }
              : (cached?.last_seen_at
                ? { type: 'userStatusOffline', wasOnline: isoToUnixSec(cached.last_seen_at) }
                : { type: 'userStatusRecently' }),
          });
        });
        break;
      }

      case 'draft.updated': {
        if (!fdbFeatureFlags.isAllowed('allow_cloud_drafts')) break;
        const originSessionId = String(evt.payload?.origin_session_id || '').trim();
        if (originSessionId && this.sessionId && originSessionId === this.sessionId) {
          break;
        }
        const { tgChatId } = this.resolveTgChatIdFromEvent(evt);
        const text = String(evt.payload?.text || '');
        const draftReplyRaw = String(evt.payload?.reply_to_msg_id || '').trim();
        if (this.consumeLocalDraftEcho(tgChatId, text, draftReplyRaw)) {
          break;
        }
        let replyInfo: { type: 'message'; replyToMsgId: number } | undefined;
        if (draftReplyRaw) {
          const numericReply = Number(draftReplyRaw);
          const replyToMsgId = Number.isSafeInteger(numericReply) && numericReply > 0
            ? numericReply
            : goMsgIdToTgNum(tgChatId, draftReplyRaw);
          if (replyToMsgId > 0) {
            replyInfo = { type: 'message', replyToMsgId };
          }
        }
        this.enqueueEmit({
          '@type': 'draftMessage',
          chatId: tgChatId,
          threadId: -1,
          draft: (text || replyInfo) ? {
            ...(text ? { text: { text } } : {}),
            ...(replyInfo ? { replyInfo } : {}),
            date: Math.floor(Date.now() / 1000),
          } : undefined,
        });
        break;
      }

      case 'presence.update': {
        if (!fdbFeatureFlags.isAllowed('allow_online_presence')) return;
        const uid = String(evt.payload?.uid || evt.from_uid || '');
        if (!uid) return;
        const tgId = goUserIdToTgId(uid);
        const online = Boolean(evt.payload?.online);
        const cached = this.usersByUid.get(uid);
        if (cached) {
          cached.online = online;
          if (evt.payload?.last_seen_at) cached.last_seen_at = evt.payload.last_seen_at;
        }
        const status: ApiUserStatus = online
          ? { type: 'userStatusOnline', expires: Math.floor(Date.now() / 1000) + 600 }
          : { type: 'userStatusOffline', wasOnline: isoToUnixSec(evt.payload?.last_seen_at) };
        this.enqueueEmit({
          '@type': 'updateUserStatus',
          userId: tgId,
          status,
        });
        break;
      }

      case 'typing.update': {
        if (!fdbFeatureFlags.isAllowed('allow_typing_indicator')) return;
        const fromUid = String(evt.from_uid || evt.payload?.from_uid || '');
        if (!fromUid || fromUid === this.currentUser?.uid) return;
        const { tgChatId } = this.resolveTgChatIdFromEvent(evt);
        const peerTgId = goUserIdToTgId(fromUid);
        const action = String(evt.payload?.action || 'typing');
        const isCancel = action.toLowerCase() === 'cancel';
        this.emit({
          '@type': 'updateChatTypingStatus',
          id: tgChatId,
          peerId: peerTgId,
          typingStatus: isCancel ? undefined : {
            type: mapGoTypingActionToApiType(action),
            timestamp: Date.now(),
          },
        });
        const timerKey = `${tgChatId}:${peerTgId}`;
        if (this.typingTimers.has(timerKey)) {
          window.clearTimeout(this.typingTimers.get(timerKey));
          this.typingTimers.delete(timerKey);
        }
        if (!isCancel) {
          const t = window.setTimeout(() => {
            this.typingTimers.delete(timerKey);
            this.emit({
              '@type': 'updateChatTypingStatus',
              id: tgChatId,
              peerId: peerTgId,
              typingStatus: undefined,
            });
          }, 5000);
          this.typingTimers.set(timerKey, t);
        }
        break;
      }

      case 'call.signal': {
        const fromUid = String(evt.from_uid || '');
        if (!fromUid || fromUid === this.currentUser?.uid) return;
        const fromUser = this.usersByUid.get(fromUid);
        webrtcCallManager.handleIncomingSignal(
          fromUid,
          goUserIdToTgId(fromUid),
          fromUser?.nickname || fromUser?.username || fromUid,
          evt.payload || {},
        );
        break;
      }

      case 'phone.call': {
        const rawCall = evt.payload?.call || evt.payload;
        const mappedCall = mapServerPhoneCallToApiPhoneCall(rawCall);
        if (!mappedCall) break;

        // Ensure caller/participant exists in Redux store before updatePhoneCall triggers UI
        if (rawCall?.admin_uid) {
          this.ensurePeerUserKnown(String(rawCall.admin_uid), rawCall.admin_name || rawCall.caller_name);
        }
        if (rawCall?.participant_uid) {
          this.ensurePeerUserKnown(String(rawCall.participant_uid), rawCall.participant_name);
        }

        const myTgId = this.currentUser?.uid ? goUserIdToTgId(this.currentUser.uid) : '';
        const isIncomingRequest = mappedCall.state === 'requested' && mappedCall.adminId !== myTgId;
        if (isIncomingRequest) {
          const allowed = mappedCall.isVideo
            ? fdbFeatureFlags.isAllowed('allow_video_call')
            : fdbFeatureFlags.canAcceptIncomingVoiceCall();
          if (!allowed) {
            void this.apiFetch(`/api/v1/calls/mtproto/${encodeURIComponent(String(mappedCall.id))}/discard`, {
              method: 'POST',
              body: JSON.stringify({
                call_id: mappedCall.id,
                access_hash: mappedCall.accessHash,
                reason: 'busy',
                duration: 0,
              }),
            }).catch(() => undefined);
            break;
          }
        }

        this.emit({
          '@type': 'updatePhoneCall',
          call: mappedCall,
        });
        break;
      }

      case 'phone.signaling': {
        const rawData = decodeBase64OrBytes(evt.payload?.data ?? evt.payload?.data_b64 ?? evt.payload?.bytes);
        if (rawData && rawData.length > 0) {
          this.emit({
            '@type': 'updatePhoneCallSignalingData',
            callId: String(evt.payload?.call_id ?? evt.payload?.callId ?? ''),
            data: rawData,
          });
        }
        break;
      }

      case 'session.new_authorization':
      case 'session.confirmed':
      case 'session.authorization_confirmed': {
        const hash = String(evt.payload?.session_id || evt.payload?.hash || '');
        this.emit({
          '@type': 'updateNewAuthorization',
          hash,
          date: evt.payload?.date
            ? Number(evt.payload.date)
            : (evt.payload?.created_at ? isoToUnixSec(evt.payload.created_at) : Math.floor(Date.now() / 1000)),
          device: String(evt.payload?.device_name || evt.payload?.device || '新设备'),
          location: '安全加密连接',
          isUnconfirmed: evt.type === 'session.new_authorization' ? true : undefined,
        } as any);
        break;
      }

      case 'session.revoked': {
        if (this.voluntaryLogoutInFlight) break;
        const targetSid = evt.payload?.session_id;
        const revokeReason = String(evt.payload?.reason || evt.payload?.code || '').toLowerCase();
        if (!targetSid || targetSid === this.sessionId) {
          let noticeMsg = '当前设备已被下线，请重新登录';
          if (revokeReason.includes('frozen') || revokeReason.includes('freeze')) {
            noticeMsg = '账号已冻结，请联系客服解冻';
          } else if (revokeReason.includes('ban') || revokeReason.includes('disabled')) {
            noticeMsg = '账号已被封禁，请联系客服处理';
          } else if (revokeReason.includes('password')) {
            noticeMsg = '账号密码已修改，请重新登录';
          }
          this.forceLocalSignOut(noticeMsg);
        }
        break;
      }

      case 'user.muted': {
        const payload = evt.payload || {};
        const mutedUntil = payload.muted_until ?? null;
        const reason = String(payload.reason || '').trim();
        if (this.currentUser) {
          this.currentUser = {
            ...this.currentUser,
            muted_until: mutedUntil,
            muted_reason: reason,
          };
          this.writeAuthSessionValues({ [STORAGE_USER_KEY]: JSON.stringify(this.currentUser) });
        }
        if (!mutedUntil) {
          this.showToast('您的禁言已解除，现可正常发送消息');
        } else {
          const t = Date.parse(String(mutedUntil));
          const isPerm = !Number.isNaN(t) && new Date(t).getUTCFullYear() >= 9999;
          let msg = '您已被管理员禁言';
          if (isPerm) {
            msg = '您已被管理员永久禁言';
          } else if (!Number.isNaN(t) && t > Date.now()) {
            const totalMin = Math.max(1, Math.ceil((t - Date.now()) / 60000));
            const hours = Math.floor(totalMin / 60);
            const mins = totalMin % 60;
            msg = hours > 0
              ? `您已被管理员禁言，剩余 ${hours} 小时 ${mins} 分钟`
              : `您已被管理员禁言，剩余 ${mins} 分钟`;
          }
          if (reason) {
            msg = `${msg}（原因：${reason}）`;
          }
          this.showToast(msg);
        }
        break;
      }

      case 'history.cleared': {
        const payload = evt.payload || {};
        const channelId = String(payload.channel_id || evt.channel_id || '');
        const channelType = Number(payload.channel_type || evt.channel_type || 0);
        const peerUid = String(payload.peer_uid || '');
        const scope = String(payload.scope || '');
        const rawIds: string[] = Array.isArray(payload.message_ids) ? payload.message_ids : [];
        const rawTgIds: number[] = Array.isArray(payload.tg_msg_ids) ? payload.tg_msg_ids : [];
        const clearAll = Boolean(payload.clear_all) || (rawIds.length === 0 && rawTgIds.length === 0);

        let tgChatId = '';
        if (channelType === 2 && channelId) {
          tgChatId = goGroupIdToTgId(channelId);
        } else if (peerUid) {
          tgChatId = goUserIdToTgId(peerUid);
        } else if (channelId) {
          tgChatId = this.resolveTgChatIdFromEvent({
            ...evt,
            channel_id: channelId,
            channel_type: channelType || 1,
          }).tgChatId;
        }

        const clearOneChat = (chatId: string, isGroupChat: boolean) => {
          const cachedMap = this.messagesByChatTgId.get(chatId);
          if (!clearAll && (rawIds.length > 0 || rawTgIds.length > 0)) {
            const numIds: number[] = [];
            rawIds.forEach((goId, idx) => {
              const srvId = Number(rawTgIds[idx] || 0);
              const num = goMsgIdToTgNum(chatId, String(goId), undefined, srvId > 0 ? srvId : undefined);
              numIds.push(num);
              cachedMap?.delete(num);
            });
            if (rawIds.length === 0 && rawTgIds.length > 0) {
              rawTgIds.forEach((id) => {
                const n = Number(id);
                if (Number.isSafeInteger(n) && n > 0) {
                  numIds.push(n);
                  cachedMap?.delete(n);
                }
              });
            }
            if (numIds.length > 0) {
              this.emit({
                '@type': 'deleteMessages',
                chatId,
                ids: numIds,
              });
            }
            return;
          }
          const existingIds = cachedMap ? Array.from(cachedMap.keys()) : [];
          this.messagesByChatTgId.delete(chatId);
          if (existingIds.length > 0) {
            this.emit({
              '@type': 'deleteMessages',
              chatId,
              ids: existingIds,
            });
          }
          if (!isGroupChat) {
            this.emit({
              '@type': 'deleteHistory',
              chatId,
            });
          }
        };

        if (tgChatId) {
          clearOneChat(tgChatId, channelType === 2);
        } else if (clearAll) {
          const allChats = Array.from(this.messagesByChatTgId.keys());
          for (const cid of allChats) {
            const isGroupChat = cid.startsWith('-');
            if (scope === 'private' && isGroupChat) continue;
            if (scope === 'group' && !isGroupChat) continue;
            clearOneChat(cid, isGroupChat);
          }
        }
        break;
      }

      case 'noforwards.updated':
      case 'channel.noforwards': {
        const payload = evt.payload || {};
        const channelId = String(payload.channel_id || evt.channel_id || '');
        const channelType = Number(payload.channel_type || evt.channel_type || 1);
        if (channelType === 2 && channelId) {
          const g = this.groupsById.get(channelId);
          const enabled = Boolean(payload.enabled ?? payload.protect_content);
          if (g) g.protect_content = enabled;
          this.emit({
            '@type': 'updateChat',
            id: goGroupIdToTgId(channelId),
            chat: { isProtected: enabled },
          });
        } else {
          const myUid = this.currentUser?.uid || '';
          const rawPeerUid = String(payload.peer_uid || '');
          const resolvedPeerUid = (rawPeerUid && rawPeerUid !== myUid)
            ? rawPeerUid
            : (evt.from_uid && evt.from_uid !== myUid ? evt.from_uid : '');
          const tgId = resolvedPeerUid
            ? goUserIdToTgId(resolvedPeerUid)
            : this.resolveTgChatIdFromEvent(evt).tgChatId;
          const uid = resolvedPeerUid || tgIdToGoUserId(tgId);
          const cached = uid ? (this.usersByUid.get(uid) as GoUser | undefined) : undefined;
          const isFromSelf = Boolean(evt.from_uid && myUid && evt.from_uid === myUid);
          const shouldSwapMtprotoPerspective = Boolean(
            payload.from_mtproto && !isFromSelf && payload.perspective !== 'peer',
          );
          const rawMyEnabled = shouldSwapMtprotoPerspective
            ? payload.no_forwards_peer_enabled
            : payload.no_forwards_my_enabled;
          const rawPeerEnabled = shouldSwapMtprotoPerspective
            ? payload.no_forwards_my_enabled
            : payload.no_forwards_peer_enabled;

          const myEnabled = rawMyEnabled !== undefined
            ? Boolean(rawMyEnabled)
            : (isFromSelf && payload.enabled !== undefined
              ? Boolean(payload.enabled)
              : cached?.no_forwards_my_enabled);
          const peerEnabled = rawPeerEnabled !== undefined
            ? Boolean(rawPeerEnabled)
            : (!isFromSelf && evt.from_uid && payload.enabled !== undefined
              ? Boolean(payload.enabled)
              : cached?.no_forwards_peer_enabled);

          if (cached) {
            if (myEnabled !== undefined) cached.no_forwards_my_enabled = myEnabled;
            if (peerEnabled !== undefined) cached.no_forwards_peer_enabled = peerEnabled;
          }
          const effectiveMy = myEnabled ?? Boolean(cached?.no_forwards_my_enabled);
          const effectivePeer = peerEnabled ?? Boolean(cached?.no_forwards_peer_enabled);
          const isProtected = Boolean(
            effectiveMy || effectivePeer || fdbFeatureFlags.isAllowed('global_protect_content'),
          );
          this.emit({
            '@type': 'updateUserFullInfo',
            id: tgId,
            fullInfo: {
              ...(myEnabled !== undefined ? { noForwardsMyEnabled: myEnabled } : {}),
              ...(peerEnabled !== undefined ? { noForwardsPeerEnabled: peerEnabled } : {}),
            },
          });
          this.emit({
            '@type': 'updateChat',
            id: tgId,
            chat: { isProtected },
          });
        }
        break;
      }

      case 'message.deleted': {
        const { tgChatId } = this.resolveTgChatIdFromEvent(evt);
        const ids: number[] = [];
        const rawIds: string[] = Array.isArray(evt.payload?.message_ids)
          ? evt.payload.message_ids
          : (evt.payload?.message_id ? [String(evt.payload.message_id)] : []);
        const rawTgIds: number[] = Array.isArray(evt.payload?.tg_msg_ids)
          ? evt.payload.tg_msg_ids
          : (evt.payload?.tg_msg_id ? [Number(evt.payload.tg_msg_id)] : []);
        rawIds.forEach((goId, idx) => {
          const srvId = Number(rawTgIds[idx] || 0);
          const num = goMsgIdToTgNum(tgChatId, goId, undefined, srvId > 0 ? srvId : undefined);
          ids.push(num);
          this.messagesByChatTgId.get(tgChatId)?.delete(num);
        });
        if (rawIds.length === 0 && rawTgIds.length > 0) {
          rawTgIds.forEach((id) => {
            const n = Number(id);
            if (Number.isSafeInteger(n) && n > 0) {
              ids.push(n);
              this.messagesByChatTgId.get(tgChatId)?.delete(n);
            }
          });
        }
        if (ids.length) {
          this.emit({
            '@type': 'deleteMessages',
            chatId: tgChatId,
            ids,
          });
        }
        break;
      }

      case 'message.contents_read': {
        const payload = evt.payload || {};
        const channelId = String(payload.channel_id || evt.channel_id || '').trim();
        const channelType = Number(payload.channel_type ?? evt.channel_type ?? (channelId.startsWith('g_') ? 2 : 1));
        const readerUid = String(payload.reader_uid || evt.from_uid || '').trim();
        const normalizedEvt: GoWSEvent = {
          ...evt,
          channel_id: channelId || evt.channel_id,
          channel_type: channelType,
          from_uid: readerUid || evt.from_uid,
        };
        const rawIds: string[] = Array.isArray(payload.message_ids)
          ? payload.message_ids.map((v: unknown) => String(v || '').trim()).filter(Boolean)
          : (payload.message_id ? [String(payload.message_id).trim()].filter(Boolean) : []);
        const rawTgIds: number[] = Array.isArray(payload.tg_msg_ids)
          ? payload.tg_msg_ids.map((v: unknown) => Number(v)).filter((n: number) => Number.isSafeInteger(n) && n > 0)
          : (payload.tg_msg_id && Number.isSafeInteger(Number(payload.tg_msg_id)) && Number(payload.tg_msg_id) > 0
            ? [Number(payload.tg_msg_id)]
            : []);

        let { tgChatId } = this.resolveTgChatIdFromEvent(normalizedEvt);
        if (channelType === 1 && rawIds.length > 0) {
          const hasInResolved = (() => {
            const m = this.messagesByChatTgId.get(tgChatId);
            if (!m) return false;
            for (const mid of m.keys()) {
              const goId = tgMsgNumToGoId(tgChatId, mid);
              if (goId && rawIds.includes(goId)) return true;
            }
            return false;
          })();
          if (!hasInResolved) {
            for (const [candidateChatId, msgMap] of this.messagesByChatTgId.entries()) {
              let found = false;
              for (const mid of msgMap.keys()) {
                const goId = tgMsgNumToGoId(candidateChatId, mid);
                if (goId && rawIds.includes(goId)) {
                  tgChatId = candidateChatId;
                  found = true;
                  break;
                }
              }
              if (found) break;
            }
          }
        }

        const ids: number[] = [];
        const addUniqueId = (num: number) => {
          if (Number.isSafeInteger(num) && num > 0 && !ids.includes(num)) {
            ids.push(num);
          }
        };
        rawIds.forEach((goId, idx) => {
          const srvId = Number(rawTgIds[idx] || 0);
          const num = goMsgIdToTgNum(tgChatId, goId, undefined, srvId > 0 ? srvId : undefined);
          addUniqueId(num);
        });
        if (rawIds.length === 0 && rawTgIds.length > 0) {
          rawTgIds.forEach((id) => addUniqueId(id));
        }

        if (ids.length && tgChatId) {
          const cachedMap = this.messagesByChatTgId.get(tgChatId);
          if (cachedMap) {
            for (const mid of ids) {
              const cached = cachedMap.get(mid);
              if (cached) {
                let nextContent = cached.content;
                if (cached.content?.ttlSeconds) {
                  if (cached.content.voice) {
                    nextContent = { action: { mediaType: 'action', type: 'expired', isVoice: true } };
                  } else if (cached.content.video?.isRound) {
                    nextContent = { action: { mediaType: 'action', type: 'expired', isRoundVideo: true } };
                  } else if (cached.content.photo) {
                    nextContent = { action: { mediaType: 'action', type: 'expired', isPhoto: true } };
                  } else if (cached.content.video) {
                    nextContent = { action: { mediaType: 'action', type: 'expired', isVideo: true } };
                  }
                }
                cachedMap.set(mid, {
                  ...cached,
                  content: nextContent,
                  hasUnreadMention: false,
                  isMediaUnread: false,
                });
              }
            }
          }
          this.emit({
            '@type': 'updateChannelMessages',
            channelId: tgChatId,
            ids,
            messageUpdate: {
              hasUnreadMention: false,
              isMediaUnread: false,
            },
          });
        }
        break;
      }

      case 'topic.updated':
      case 'topic.deleted': {
        const rawTopic = (evt.payload?.topic || evt.payload) as (Partial<GoForumTopic> & {
          action?: string;
          deleted?: boolean;
        }) | undefined;
        const groupId = String(rawTopic?.group_id || evt.channel_id || '');
        if (!groupId) break;
        const tgChatId = goGroupIdToTgId(groupId);
        const rawTopicId = String(rawTopic?.topic_id || '');
        const isDeleted = evt.type === 'topic.deleted'
          || rawTopic?.action === 'deleted'
          || rawTopic?.deleted === true;

        if (rawTopicId && !isDeleted) {
          const tgTopicId = goTopicIdToTgId(groupId, rawTopicId);
          this.emit({
            '@type': 'updateTopicEdit',
            chatId: tgChatId,
            topicId: tgTopicId,
            topicEdit: {
              ...(rawTopic?.title !== undefined ? { title: rawTopic.title } : {}),
              ...(rawTopic?.is_pinned !== undefined ? { isPinned: Boolean(rawTopic.is_pinned) } : {}),
              ...(rawTopic?.is_closed !== undefined ? { isClosed: Boolean(rawTopic.is_closed) } : {}),
            },
          });
        }
        this.emit({
          '@type': 'updateTopics',
          chatId: tgChatId,
        });
        break;
      }

      case 'todo.updated': {
        const todo = evt.payload?.todo;
        const msgIdStr = String(evt.payload?.message_id || todo?.message_id || '');
        if (todo && msgIdStr) {
          const isGroup = todo.channel_type === 2;
          const tgChatId = isGroup
            ? goGroupIdToTgId(todo.channel_id)
            : goUserIdToTgId(todo.channel_id === this.currentUser?.uid ? todo.creator_uid : todo.channel_id);
          const srvTgId = Number(evt.payload?.tg_msg_id || todo?.tg_msg_id || 0);
          const tgMsgId = goMsgIdToTgNum(tgChatId, msgIdStr, todo.created_at, srvTgId > 0 ? srvTgId : undefined);
          const mappedTodo = mapGoTodoToApiMediaTodo(todo);
          const existing = this.messagesByChatTgId.get(tgChatId)?.get(tgMsgId);
          if (existing) {
            existing.content = { ...existing.content, todo: mappedTodo };
          }
          this.emit({
            '@type': 'updateMessage',
            chatId: tgChatId,
            id: tgMsgId,
            message: {
              content: { todo: mappedTodo },
            },
          });
        }
        break;
      }

      case 'story.updated': {
        const st = evt.payload?.story;
        const action = String(evt.payload?.action || 'created').toLowerCase();
        const ownerUid = String(st?.user_uid || evt.payload?.owner_uid || '').trim();
        const storyIdStr = String(st?.story_id || st?.id || evt.payload?.story_id || '').trim();
        const storyIntId = Number(st?.story_int_id || evt.payload?.story_int_id || 0);
        if (!ownerUid) break;
        const peerId = goUserIdToTgId(ownerUid);
        if (action === 'deleted') {
          if (storyIdStr || storyIntId > 0) {
            const numId = storyIdStr
              ? goStoryIdToNum(storyIdStr, storyIntId > 0 ? storyIntId : undefined)
              : storyIntId;
            this.emit({
              '@type': 'deleteStory',
              peerId,
              storyId: numId,
            } as any);
          }
          break;
        }
        if (!fdbFeatureFlags.isAllowed('allow_stories')) break;
        const emitSingleStory = (rawStory: any) => {
          if (!rawStory) return;
          if (!this.usersByUid.has(ownerUid)) {
            const stub: GoUser = {
              uid: ownerUid,
              username: rawStory.username || ownerUid,
              nickname: rawStory.nickname || rawStory.username || ownerUid,
              avatar_url: rawStory.avatar_url,
              role: 'member',
            };
            this.usersByUid.set(ownerUid, stub);
            const mappedU = mapGoUserToApiUser(stub, this.currentUser?.uid);
            this.emit({
              '@type': 'updateUser',
              id: mappedU.user.id,
              user: mappedU.user,
              fullInfo: mappedU.fullInfo,
            });
          }
          const apiStory = mapGoStoryToApiStory({ ...rawStory, user_uid: ownerUid }, this.currentUser?.uid);
          this.emit({
            '@type': 'updateStory',
            peerId: apiStory.peerId,
            story: apiStory,
          } as any);
        };
        if (st) {
          emitSingleStory(st);
        } else {
          // Lightweight WS event (from MTProto or privacy-safe REST fanout): pull privacy-checked peer stories.
          void this.apiFetch<{ stories?: any[] }>(`/api/v1/stories/peer/${encodeURIComponent(ownerUid)}`)
            .then((res) => {
              const list = Array.isArray(res?.stories) ? res.stories : [];
              for (const item of list) {
                emitSingleStory(item);
              }
            })
            .catch(() => undefined);
        }
        break;
      }

      case 'group_call.updated':
      case 'group_call.ended': {
        const gc = evt.payload?.call;
        if (gc && gc.call_id) {
          for (const part of Array.isArray(gc.participants) ? gc.participants : []) {
            const pUid = String(part?.uid || part?.user_uid || '').trim();
            if (pUid && !this.usersByUid.has(pUid)) {
              const stub: GoUser = {
                uid: pUid,
                username: part.username || pUid,
                nickname: part.nickname || part.username || pUid,
                avatar_url: part.avatar_url,
                role: 'member',
              };
              this.usersByUid.set(stub.uid, stub);
              const mappedU = mapGoUserToApiUser(stub, this.currentUser?.uid);
              this.emit({
                '@type': 'updateUser',
                id: mappedU.user.id,
                user: mappedU.user,
                fullInfo: mappedU.fullInfo,
              });
            }
          }
          const apiCall = mapGoGroupCallToApiGroupCall(gc, this.currentUser?.uid);
          if (evt.type === 'group_call.ended') {
            apiCall.connectionState = 'discarded';
          }
          const prevParticipants = (() => {
            try {
              return getGlobal()?.groupCalls?.byId?.[apiCall.id]?.participants || {};
            } catch {
              return {};
            }
          })();
          const nextParticipantList = Object.values(apiCall.participants);
          const departedParticipants = Object.values(prevParticipants)
            .filter((prev) => prev?.id && !apiCall.participants[prev.id])
            .map((prev) => ({ ...prev, isLeft: true }));
          this.emit({
            '@type': 'updateGroupCall',
            call: apiCall,
          });
          this.emit({
            '@type': 'updateGroupCallParticipants',
            groupCallId: apiCall.id,
            participants: [...nextParticipantList, ...departedParticipants],
          });
          if (groupCallMesh.getActiveCallId() === apiCall.id) {
            if (evt.type === 'group_call.ended') {
              groupCallMesh.leave();
            } else {
              void groupCallMesh.syncParticipants(nextParticipantList);
            }
          }
        }
        break;
      }

      case 'group_call.signal': {
        if (evt.payload) {
          const evtCallId = (evt as any).call_id;
          const signalMsg = {
            ...evt.payload,
            ...(evt.payload.call_id ? {} : (evtCallId ? { call_id: evtCallId } : {})),
          };
          void groupCallMesh.handleSignal(signalMsg);
        }
        break;
      }

      case 'group_call.comment': {
        if (evt.payload && fdbFeatureFlags.isAllowed('allow_group_call_comments')) {
          const comment = evt.payload.comment && typeof evt.payload.comment === 'object'
            ? { ...evt.payload, ...evt.payload.comment }
            : evt.payload;
          this.pushGroupCallComment({
            ...comment,
            call_id: comment.call_id || evt.payload.call_id || (evt as any).call_id || '',
            from_uid: comment.from_uid || evt.from_uid || '',
          });
        }
        break;
      }

      case 'group_call.comment_deleted': {
        const callId = String(evt.payload?.call_id || (evt as any).call_id || '').trim();
        const rawIds: Array<string | number> = [];
        if (Array.isArray(evt.payload?.comment_ids)) rawIds.push(...evt.payload.comment_ids);
        if (Array.isArray(evt.payload?.message_ids)) rawIds.push(...evt.payload.message_ids);
        if (Array.isArray(evt.payload?.ids)) rawIds.push(...evt.payload.ids);
        if (evt.payload?.comment_id !== undefined) rawIds.push(evt.payload.comment_id);
        if (evt.payload?.id !== undefined) rawIds.push(evt.payload.id);
        if (callId && rawIds.length > 0) {
          this.removeGroupCallComments(callId, rawIds);
        }
        break;
      }

      case 'ephemeral.message': {
        if (!fdbFeatureFlags.isAllowed('allow_welcome_messages')) break;
        const pay = evt.payload || {};
        const groupId = String(pay.group_id || pay.channel_id || evt.channel_id || '').trim();
        if (!groupId) break;
        const tgChatId = goGroupIdToTgId(groupId);
        const items: any[] = Array.isArray(pay.messages)
          ? pay.messages
          : [pay.message && typeof pay.message === 'object' ? { ...pay, ...pay.message } : pay];
        for (const item of items) {
          if (!item || typeof item !== 'object') continue;
          const ephemeralMsg = mapGoWelcomeMessageToEphemeralApiMessage(item, tgChatId, this.currentUser?.uid);
          this.emit({
            '@type': 'newEphemeralMessage',
            message: ephemeralMsg,
          });
        }
        break;
      }

      case 'group.member_updated': {
        const pay = evt.payload || {};
        const groupId = String(pay.group_id || pay.channel_id || evt.channel_id || '').trim();
        const targetUid = String(pay.uid || pay.user_uid || evt.target_uid || evt.from_uid || '').trim();
        if (!groupId) break;
        const tgChatId = goGroupIdToTgId(groupId);
        const cached = this.groupsById.get(groupId);
        const rankRaw = pay.custom_rank ?? pay.custom_title ?? pay.rank ?? pay.title;
        const hasRank = typeof rankRaw === 'string';
        const nextRank = hasRank && fdbFeatureFlags.isAllowed('allow_member_tags') ? rankRaw.trim() : '';
        if (cached) {
          if (typeof pay.allow_member_edit_rank === 'boolean') {
            cached.allow_member_edit_rank = pay.allow_member_edit_rank;
          }
          if (targetUid && hasRank) {
            cached.member_titles = { ...(cached.member_titles || {}) };
            if (nextRank) {
              cached.member_titles[targetUid] = nextRank;
            } else {
              delete cached.member_titles[targetUid];
            }
          }
          const remapped = mapGoGroupToApiChat(cached, this.currentUser?.uid, this.currentUser?.role);
          this.enqueueEmit({
            '@type': 'updateChat',
            id: tgChatId,
            chat: {
              defaultBannedRights: remapped.chat.defaultBannedRights,
              adminRights: remapped.chat.adminRights,
            },
            noTopChatsRequest: true,
          });
        }
        if (targetUid && hasRank) {
          const targetTgId = goUserIdToTgId(targetUid);
          try {
            const global = getGlobal();
            const fullInfo = global?.chats?.fullInfoById?.[tgChatId];
            if (fullInfo) {
              const updatedMembers = fullInfo.members?.map((m) => (
                m.userId === targetTgId ? { ...m, rank: nextRank || undefined } : m
              ));
              const updatedAdmins = fullInfo.adminMembersById?.[targetTgId]
                ? {
                  ...fullInfo.adminMembersById,
                  [targetTgId]: { ...fullInfo.adminMembersById[targetTgId], rank: nextRank || undefined },
                }
                : fullInfo.adminMembersById;
              this.enqueueEmit({
                '@type': 'updateChatFullInfo',
                id: tgChatId,
                fullInfo: {
                  ...(updatedMembers ? { members: updatedMembers } : {}),
                  ...(updatedAdmins ? { adminMembersById: updatedAdmins } : {}),
                },
              });
            }
          } catch {
            // ignore when global uninitialized in unit tests
          }
        }
        break;
      }

      case 'block.updated': {
        const targetUid = String(evt.payload?.target_uid || evt.target_uid || '').trim();
        if (!targetUid) break;
        const isBlocked = Boolean(evt.payload?.blocked);
        if (isBlocked) {
          this.blockedUids.add(targetUid);
        } else {
          this.blockedUids.delete(targetUid);
        }
        const tgId = goUserIdToTgId(targetUid);
        this.enqueueEmit({
          '@type': 'updateUserFullInfo',
          id: tgId,
          fullInfo: { isBlocked },
        });
        this.enqueueEmit({
          '@type': 'updatePeerBlocked',
          id: tgId,
          isBlocked,
        });
        break;
      }

      case 'saved_gifs.updated': {
        this.enqueueEmit({ '@type': 'updateSavedGifs' });
        break;
      }

      case 'recent_stickers.updated': {
        this.enqueueEmit({ '@type': 'updateRecentStickers' });
        break;
      }

      case 'sticker_pack.updated':
      case 'sticker_pack.deleted': {
        invalidateRemoteStickerPacksCache();
        this.enqueueEmit({ '@type': 'updateStickerSets' });
        break;
      }

      case 'message.reactions_updated': {
        const payload = evt.payload || {};
        const channelId = String(evt.channel_id || payload.channel_id || '').trim();
        const channelType = Number(evt.channel_type ?? payload.channel_type ?? (channelId.startsWith('g_') ? 2 : 1));
        const normalizedEvt: GoWSEvent = {
          ...evt,
          channel_id: channelId || evt.channel_id,
          channel_type: channelType,
        };
        const { tgChatId } = this.resolveTgChatIdFromEvent(normalizedEvt);
        const goMsgId = String(payload.message_id || payload.target_msg_id || payload.target_message_id || '').trim();
        const srvMsgId = Number(payload.tg_msg_id || 0);
        const tgMsgId = goMsgId
          ? goMsgIdToTgNum(tgChatId, goMsgId, undefined, srvMsgId > 0 ? srvMsgId : undefined)
          : (Number.isSafeInteger(srvMsgId) && srvMsgId > 0 ? srvMsgId : 0);
        if (tgMsgId <= 0) break;
        const rawReactions = payload.reactions;
        const grouped: Record<string, string[]> = {};
        if (Array.isArray(rawReactions)) {
          for (const item of rawReactions) {
            const em = String(item?.emoji || '').trim();
            const uid = String(item?.uid || item?.user_uid || '').trim();
            if (!em || !uid) continue;
            if (!grouped[em]) grouped[em] = [];
            if (!grouped[em].includes(uid)) grouped[em].push(uid);
          }
        } else if (rawReactions && typeof rawReactions === 'object') {
          for (const [em, rawUids] of Object.entries(rawReactions)) {
            if (!Array.isArray(rawUids)) continue;
            const uids = rawUids.map((u) => String(u || '').trim()).filter(Boolean);
            if (uids.length) grouped[em] = uids;
          }
        }
        this.applyReactionsMap(tgChatId, tgMsgId, grouped);
        break;
      }

      case 'group.deleted': {
        const groupId = String(evt.payload?.group_id || evt.channel_id || '').trim();
        if (!groupId) break;
        const tgChatId = goGroupIdToTgId(groupId);
        this.groupsById.delete(groupId);
        this.messagesByChatTgId.delete(tgChatId);
        this.emit({
          '@type': 'updateChat',
          id: tgChatId,
          chat: { isForbidden: true, isNotJoined: true },
          noTopChatsRequest: true,
        });
        this.emit({
          '@type': 'updateChatLeave',
          id: tgChatId,
        });
        break;
      }

      case 'pin.updated': {
        const payload = evt.payload || {};
        const rawChId = String(
          (evt.channel_id && (evt.channel_id.startsWith('p:') || evt.channel_id.startsWith('g_')))
            ? evt.channel_id
            : (payload.channel_id || evt.channel_id || ''),
        ).trim();
        const chType = Number(payload.channel_type ?? evt.channel_type ?? (rawChId.startsWith('g_') ? 2 : 1));
        const normalizedEvt: GoWSEvent = {
          ...evt,
          channel_id: rawChId || evt.channel_id,
          channel_type: chType,
        };
        const { tgChatId } = this.resolveTgChatIdFromEvent(normalizedEvt);
        const action = String(payload.action || '').toLowerCase();
        const isPinned = action === 'pin'
          ? true
          : (action === 'unpin' || action === 'unpin_all'
            ? false
            : Boolean(payload.is_pinned ?? payload.pinned));
        const rawGoIds: string[] = Array.isArray(payload.message_ids)
          ? payload.message_ids.map((id: any) => String(id || '').trim()).filter(Boolean)
          : (payload.message_id ? [String(payload.message_id).trim()] : []);
        const rawTgIds: number[] = Array.isArray(payload.tg_msg_ids)
          ? payload.tg_msg_ids.map((id: any) => Number(id || 0)).filter((n: number) => Number.isSafeInteger(n) && n > 0)
          : (Number(payload.tg_msg_id || 0) > 0 ? [Number(payload.tg_msg_id)] : []);
        const messageIds: number[] = [];
        rawGoIds.forEach((goId, idx) => {
          const srvId = rawTgIds[idx];
          const num = goMsgIdToTgNum(tgChatId, goId, undefined, srvId && srvId > 0 ? srvId : undefined);
          if (num > 0 && !messageIds.includes(num)) messageIds.push(num);
        });
        if (rawGoIds.length === 0 && rawTgIds.length > 0) {
          rawTgIds.forEach((n) => {
            if (!messageIds.includes(n)) messageIds.push(n);
          });
        }
        const chatCache = this.messagesByChatTgId.get(tgChatId);
        if (messageIds.length === 0 && !isPinned && chatCache) {
          chatCache.forEach((msg, id) => {
            if (msg.isPinned) {
              messageIds.push(id);
            }
          });
        }
        if (chatCache) {
          messageIds.forEach((id) => {
            const cached = chatCache.get(id);
            if (cached) cached.isPinned = isPinned;
          });
        }
        this.emit({
          '@type': 'updatePinnedIds',
          chatId: tgChatId,
          isPinned,
          messageIds,
        });
        break;
      }

      case 'channel.theme_updated': {
        const payload = evt.payload || {};
        const channelId = String(payload.channel_id || evt.channel_id || '').trim();
        const channelType = Number(payload.channel_type ?? evt.channel_type ?? (channelId.startsWith('g_') ? 2 : 1));
        if (!channelId) break;
        const normalizedEvt: GoWSEvent = {
          ...evt,
          channel_id: channelId,
          channel_type: channelType,
        };
        const { tgChatId } = this.resolveTgChatIdFromEvent(normalizedEvt);
        const emoticon = String(payload.theme_emoticon ?? payload.emoticon ?? '').trim();
        const peerTheme = emoticon ? { type: 'emoticon' as const, emoticon } : undefined;
        this.emit({
          '@type': 'updateChatFullInfo',
          id: tgChatId,
          fullInfo: { peerTheme },
        });
        this.emit({
          '@type': 'updatePeerTheme',
          id: tgChatId,
          peerTheme,
        });
        break;
      }

      case 'scheduled.sent': {
        const payload = evt.payload || {};
        const channelId = String(payload.channel_id || evt.channel_id || '').trim();
        const channelType = Number(payload.channel_type ?? evt.channel_type ?? (channelId.startsWith('g_') ? 2 : 1));
        const normalizedEvt: GoWSEvent = {
          ...evt,
          channel_id: channelId || evt.channel_id,
          channel_type: channelType,
        };
        const { tgChatId } = this.resolveTgChatIdFromEvent(normalizedEvt);
        const rawSchedId = String(payload.scheduled_id || payload.id || '').trim();
        const schedGoId = rawSchedId
          ? (rawSchedId.startsWith('sched_') ? rawSchedId : `sched_${rawSchedId}`)
          : '';
        const schedTgId = schedGoId
          ? goMsgIdToTgNum(tgChatId, schedGoId)
          : Number(payload.scheduled_tg_msg_id || 0);
        const newGoId = String(payload.message_id || '').trim();
        const srvNewTgId = Number(payload.tg_msg_id || 0);
        const newTgId = newGoId
          ? goMsgIdToTgNum(tgChatId, newGoId, undefined, srvNewTgId > 0 ? srvNewTgId : undefined)
          : (Number.isSafeInteger(srvNewTgId) && srvNewTgId > 0 ? srvNewTgId : 0);
        if (schedTgId > 0) {
          this.emit({
            '@type': 'deleteScheduledMessages',
            chatId: tgChatId,
            ids: [schedTgId],
            ...(newTgId > 0 ? { newIds: [newTgId] } : {}),
          });
        }
        break;
      }

      case 'scheduled.created': {
        const payload = evt.payload || {};
        const channelId = String(payload.channel_id || evt.channel_id || '').trim();
        const channelType = Number(payload.channel_type ?? evt.channel_type ?? (channelId.startsWith('g_') ? 2 : 1));
        if (!channelId) break;
        const normalizedEvt: GoWSEvent = {
          ...evt,
          channel_id: channelId,
          channel_type: channelType,
        };
        const { tgChatId } = this.resolveTgChatIdFromEvent(normalizedEvt);
        const rawSchedId = String(payload.scheduled_id || payload.id || '').trim();
        const emitScheduledItem = (sm: any) => {
          const itemId = String(sm?.id || sm?.scheduled_id || rawSchedId || '').trim();
          if (!itemId) return;
          let pay: Record<string, any> = {};
          if (typeof sm?.payload_json === 'string' && sm.payload_json.trim()) {
            try { pay = JSON.parse(sm.payload_json); } catch { /* ignore */ }
          } else if (sm?.payload && typeof sm.payload === 'object') {
            pay = sm.payload;
          }
          const isWhenOnline = Boolean(sm?.send_when_online || pay.schedule_when_online || pay.send_when_online);
          const sendAtRaw = sm?.send_at;
          const sendAtSec = typeof sendAtRaw === 'number' && Number.isFinite(sendAtRaw)
            ? Math.floor(sendAtRaw)
            : isoToUnixSec(typeof sendAtRaw === 'string' ? sendAtRaw : undefined, Math.floor(Date.now() / 1000));
          const sendAtIso = typeof sendAtRaw === 'string' && sendAtRaw
            ? sendAtRaw
            : new Date(sendAtSec * 1000).toISOString();
          const schedGoId = itemId.startsWith('sched_') ? itemId : `sched_${itemId}`;
          const num = goMsgIdToTgNum(tgChatId, schedGoId, sm?.created_at || sendAtIso);
          const syntheticAudit: GoAuditMessage = {
            message_id: schedGoId,
            channel_id: channelId,
            channel_type: channelType,
            from_uid: this.currentUser?.uid || evt.from_uid || '',
            msg_type: Number(pay.type || 1),
            payload_json: typeof sm?.payload_json === 'string' ? sm.payload_json : JSON.stringify(pay),
            created_at: sm?.created_at || sendAtIso,
          };
          const mapped = mapGoAuditMessageToApiMessage(
            syntheticAudit,
            tgChatId,
            this.currentUser?.uid,
            channelType === 2 ? channelId : undefined,
          );
          let previewPoll: any;
          if (Number(pay.type) === 5 && pay.poll && typeof pay.poll === 'object') {
            const previewPollId = String(pay.poll.poll_id || schedGoId);
            previewPoll = mapGoPollToApiPoll({
              poll_id: previewPollId,
              channel_id: channelId,
              channel_type: channelType,
              creator_uid: this.currentUser?.uid || '',
              ...pay.poll,
              created_at: sm?.created_at || sendAtIso,
            }, this.currentUser?.uid);
            this.emit({ '@type': 'updateMessagePoll', pollId: previewPollId, pollUpdate: previewPoll });
          }
          const repeatSec = Number(sm?.repeat_period_sec ?? pay.repeat_period_sec ?? 0);
          const isSilentSched = Boolean(sm?.silent || pay.silent || pay.is_silent);
          const apiMsg: ApiMessage = {
            ...mapped,
            id: num,
            chatId: tgChatId,
            date: isWhenOnline ? SCHEDULED_WHEN_ONLINE : sendAtSec,
            isScheduled: true,
            isOutgoing: true,
            ...(Number.isFinite(repeatSec) && repeatSec >= 86400 ? { scheduleRepeatPeriod: Math.round(repeatSec) } : {}),
            ...(isSilentSched ? { isSilent: true } : {}),
            senderId: this.currentUser ? goUserIdToTgId(this.currentUser.uid) : mapped.senderId,
          };
          this.emit({
            '@type': 'newScheduledMessage',
            chatId: tgChatId,
            id: apiMsg.id,
            message: apiMsg,
            ...(previewPoll ? { poll: { mediaType: 'poll' as const, ...previewPoll } } : {}),
          });
        };

        if (payload.payload_json || payload.payload) {
          emitScheduledItem(payload);
        } else if (rawSchedId) {
          void this.apiFetch<{ scheduled?: any[] }>(
            `/api/v1/scheduled?channel_id=${encodeURIComponent(channelId)}&channel_type=${channelType}`,
          ).then((res) => {
            const list = Array.isArray(res?.scheduled) ? res.scheduled : [];
            const matched = list.find((sm) => String(sm?.id || '') === rawSchedId);
            if (matched) {
              emitScheduledItem(matched);
            } else if (payload.send_at) {
              emitScheduledItem(payload);
            }
          }).catch(() => undefined);
        }
        break;
      }

      case 'peer.translations_updated': {
        const payload = evt.payload || {};
        const channelId = String(payload.channel_id || evt.channel_id || '').trim();
        const channelType = Number(payload.channel_type ?? evt.channel_type ?? (channelId.startsWith('g_') ? 2 : 1));
        if (!channelId) break;
        const normalizedEvt: GoWSEvent = {
          ...evt,
          channel_id: channelId,
          channel_type: channelType,
        };
        const { tgChatId } = this.resolveTgChatIdFromEvent(normalizedEvt);
        const isTranslationDisabled = Boolean(payload.disabled) ? (true as const) : undefined;
        const hasAutoTranslation = Boolean(payload.auto_translate) ? (true as const) : undefined;
        this.emit({
          '@type': 'updateChatFullInfo',
          id: tgChatId,
          fullInfo: { isTranslationDisabled },
        });
        if (channelType === 1) {
          this.emit({
            '@type': 'updateUserFullInfo',
            id: tgChatId,
            fullInfo: { isTranslationDisabled },
          });
        }
        if (payload.auto_translate !== undefined) {
          this.emit({
            '@type': 'updateChat',
            id: tgChatId,
            chat: { hasAutoTranslation },
          });
        }
        break;
      }

      case 'folders.updated': {
        if (!fdbFeatureFlags.isAllowed('allow_chat_folders')) break;
        try {
          const actions = getActions();
          if (typeof actions?.loadChatFolders === 'function') {
            actions.loadChatFolders();
          }
        } catch {
          // Ignore when global action store is unavailable (e.g. headless unit test)
        }
        break;
      }

      case 'saved_dialog.pinned': {
        const payload = evt.payload || {};
        const rawKey = String(payload.peer_key || payload.peerKey || '').trim();
        if (!rawKey) break;
        let tgId = '';
        if (rawKey.startsWith('g:') || rawKey.startsWith('c:')) {
          tgId = goGroupIdToTgId(rawKey.slice(2));
        } else if (rawKey.startsWith('u:')) {
          tgId = goUserIdToTgId(rawKey.slice(2));
        } else if (rawKey.startsWith('g_')) {
          tgId = goGroupIdToTgId(rawKey);
        } else {
          tgId = goUserIdToTgId(rawKey);
        }
        if (tgId) {
          this.emit({
            '@type': 'updateSavedDialogPinned',
            id: tgId,
            isPinned: Boolean(payload.pinned ?? payload.is_pinned),
          });
        }
        break;
      }

      case 'profile.updated': {
        const payload = evt.payload || {};
        const uid = String(payload.uid || evt.from_uid || this.currentUser?.uid || '').trim();
        if (!uid) break;
        const isSelf = Boolean(this.currentUser?.uid && this.currentUser.uid === uid);
        const existing = (isSelf ? this.currentUser : this.usersByUid.get(uid)) as GoUser | undefined;
        const merged: GoUser = {
          ...(existing || {
            uid,
            username: String(payload.username || uid),
            nickname: String(payload.nickname || payload.username || uid),
            role: 'member',
          }),
          uid,
          ...(payload.nickname !== undefined ? { nickname: String(payload.nickname) } : {}),
          ...(payload.username !== undefined ? { username: String(payload.username) } : {}),
          ...(payload.bio !== undefined ? { bio: String(payload.bio) } : {}),
          ...(payload.birthday !== undefined ? { birthday: String(payload.birthday) } : {}),
          ...(payload.avatar_url !== undefined ? { avatar_url: String(payload.avatar_url) } : {}),
        };
        this.usersByUid.set(uid, merged);
        if (isSelf) {
          this.currentUser = merged;
        }
        const mapped = mapGoUserToApiUser(merged, this.currentUser?.uid);
        this.emit({
          '@type': 'updateUser',
          id: mapped.user.id,
          user: mapped.user,
          fullInfo: mapped.fullInfo,
        });
        this.emit({
          '@type': 'updateUserFullInfo',
          id: mapped.user.id,
          fullInfo: mapped.fullInfo,
        });
        if (isSelf) {
          this.emit({
            '@type': 'updateCurrentUser',
            currentUser: mapped.user,
            currentUserFullInfo: mapped.fullInfo,
          });
        }
        break;
      }

      case 'privacy.updated': {
        this.privacyCacheInvalidatedAt = Date.now();
        const payload = evt.payload || {};
        const rawKey = String(payload.key || '').trim();
        const apiKey = (rawKey === 'addedByPhone' ? 'addByPhone' : rawKey) as ApiPrivacyKey;
        const VALID_PRIVACY_KEYS = new Set<string>([
          'phoneNumber', 'addByPhone', 'lastSeen', 'profilePhoto', 'voiceMessages',
          'forwards', 'chatInvite', 'phoneCall', 'phoneP2P', 'bio', 'birthday',
          'gifts', 'noPaidMessages', 'savedMusic',
        ]);
        if (!apiKey || !VALID_PRIVACY_KEYS.has(apiKey)) break;
        const rule = payload.rule || {};
        const visibility: PrivacyVisibility = rule.visibility === 'nobody'
          ? 'nobody'
          : rule.visibility === 'contacts'
            ? 'contacts'
            : 'everybody';
        this.emit({
          '@type': 'updatePrivacy',
          key: apiKey,
          rules: {
            visibility,
            allowUserIds: Array.isArray(rule.allow_user_ids)
              ? rule.allow_user_ids.map((u: string) => goUserIdToTgId(u))
              : [],
            allowChatIds: Array.isArray(rule.allow_chat_ids)
              ? rule.allow_chat_ids.map((g: string) => goGroupIdToTgId(g))
              : [],
            blockUserIds: Array.isArray(rule.block_user_ids)
              ? rule.block_user_ids.map((u: string) => goUserIdToTgId(u))
              : [],
            blockChatIds: Array.isArray(rule.block_chat_ids)
              ? rule.block_chat_ids.map((g: string) => goGroupIdToTgId(g))
              : [],
          },
        });
        break;
      }

      case 'message.event': {
        this.handleIncomingMessageEvent(evt);
        break;
      }

      default:
        break;
    }
  }

  private handleIncomingMessageEvent(evt: GoWSEvent) {
    const payload = evt.payload || {};
    const msgType = Number(payload.type || 1);
    if (evt.from_uid && payload.from_fdb_id) {
      registerGoUserFdbId(evt.from_uid, payload.from_fdb_id);
    }
    const { tgChatId, groupId } = this.resolveTgChatIdFromEvent(evt);

    // Ensure sender user exists in global store so name/avatar render immediately (never auto-add as contact).
    // Skip sys_777000 here so the dedicated system-service block below always creates both sysUser AND sysChat.
    const isSystemServiceSender = evt.from_uid === 'sys_777000' || evt.from_uid === '777000';
    const isNewSender = Boolean(evt.from_uid && !isSystemServiceSender && !this.usersByUid.has(evt.from_uid));
    if (evt.from_uid && isNewSender) {
      const stub: GoUser = {
        uid: evt.from_uid,
        fdb_id: payload.from_fdb_id ? Number(payload.from_fdb_id) : undefined,
        username: payload.from_username || evt.from_uid,
        nickname: payload.from_name || evt.from_uid,
        role: 'member',
        online: true,
      };
      this.usersByUid.set(evt.from_uid, stub);
      const { user, fullInfo } = mapGoUserToApiUser(stub, this.currentUser?.uid);
      this.emit({ '@type': 'updateUser', id: user.id, user, fullInfo });
    }

    if (msgType === 101) {
      // Message Edited (propagate updated entities cleanly and preserve media attachments even after LRU eviction)
      const targetGoId = String(payload.target_message_id || payload.target_msg_id || payload.message_id || '');
      if (!targetGoId) return;
      const srvTgId = Number(payload.target_tg_msg_id || payload.tg_msg_id || 0);
      const tgMsgId = goMsgIdToTgNum(
        tgChatId,
        targetGoId,
        payload.target_created_at || payload.created_at,
        srvTgId > 0 ? srvTgId : undefined,
      );
      const newText = String(payload.new_text ?? payload.text ?? '');
      const parsedEntities = serverEntitiesToApiEntities(payload.entities);
      const existing = this.messagesByChatTgId.get(tgChatId)?.get(tgMsgId);
      const reduxContent = existing
        ? undefined
        : getGlobal()?.messages?.byChatId?.[tgChatId]?.byId?.[tgMsgId]?.content;
      const updatedContent = {
        ...(existing?.content || reduxContent || {}),
        text: parsedEntities?.length
          ? { text: newText, entities: parsedEntities }
          : { text: newText },
      };
      if (existing) {
        existing.content = updatedContent;
        existing.isEdited = true;
      }
      this.emit({
        '@type': 'updateMessage',
        chatId: tgChatId,
        id: tgMsgId,
        message: {
          content: updatedContent,
          isEdited: true,
          editDate: payload.edited_at ? isoToUnixSec(payload.edited_at) : Math.floor(Date.now() / 1000),
        },
      });
      return;
    }

    if (msgType === 102) {
      // Anti-Recall Retained or Redacted
      const targetGoId = String(payload.target_message_id || payload.target_msg_id || payload.message_id || '');
      if (!targetGoId) return;
      const srvTgId = Number(payload.target_tg_msg_id || payload.tg_msg_id || 0);
      const tgMsgId = goMsgIdToTgNum(tgChatId, targetGoId, undefined, srvTgId > 0 ? srvTgId : undefined);
      if (payload.hard_delete === true || payload.deleted === true) {
        this.messagesByChatTgId.get(tgChatId)?.delete(tgMsgId);
        this.emit({
          '@type': 'deleteMessages',
          chatId: tgChatId,
          ids: [tgMsgId],
        });
        return;
      }
      this.applyLocalRecall(
        tgChatId,
        tgMsgId,
        payload.anti_recall_policy ? String(payload.anti_recall_policy) : undefined,
      );
      return;
    }

    if (msgType === 104) {
      // Pin / Unpin (supports REST `action: 'pin'|'unpin'` and MTProto `unpin: true|false`)
      const targetGoId = String(payload.target_message_id || payload.target_msg_id || payload.message_id || '');
      const isUnpin = payload.action === 'unpin' || payload.unpin === true;
      const isPinned = !isUnpin;
      if (targetGoId) {
        const srvTgId = Number(payload.target_tg_msg_id || payload.tg_msg_id || 0);
        const tgMsgId = goMsgIdToTgNum(tgChatId, targetGoId, undefined, srvTgId > 0 ? srvTgId : undefined);
        const existing = this.messagesByChatTgId.get(tgChatId)?.get(tgMsgId);
        if (existing) {
          existing.isPinned = isPinned || undefined;
        }
        this.emit({
          '@type': 'updateMessage',
          chatId: tgChatId,
          id: tgMsgId,
          message: { isPinned },
        });
      } else if (isUnpin) {
        const chatMap = this.messagesByChatTgId.get(tgChatId);
        if (chatMap) {
          chatMap.forEach((m) => {
            if (m.isPinned) {
              m.isPinned = undefined;
              this.emit({
                '@type': 'updateMessage',
                chatId: tgChatId,
                id: m.id,
                message: { isPinned: false },
              });
            }
          });
        }
      }
      return;
    }

    if (msgType === 105) {
      // Reaction update (full reactions map from REST or refresh from MTProto bridge)
      const targetGoId = String(payload.target_message_id || payload.target_msg_id || payload.message_id || '');
      if (!targetGoId) return;
      const srvTgId = Number(payload.target_tg_msg_id || payload.tg_msg_id || 0);
      const tgMsgId = goMsgIdToTgNum(tgChatId, targetGoId, undefined, srvTgId > 0 ? srvTgId : undefined);
      if (payload.reactions && typeof payload.reactions === 'object' && !Array.isArray(payload.reactions)) {
        this.applyReactionsMap(tgChatId, tgMsgId, payload.reactions as Record<string, string[]>);
      } else if (payload.emoji) {
        const parsedReaction = parseGoReactionKey(String(payload.emoji));
        const targetKey = serializeApiReactionToGoKey(parsedReaction);
        if (!parsedReaction || !targetKey) return;
        const count = Number(payload.count ?? 1);
        const existing = this.messagesByChatTgId.get(tgChatId)?.get(tgMsgId);
        const baseReactions = existing?.reactions
          ?? getGlobal()?.messages?.byChatId?.[tgChatId]?.byId?.[tgMsgId]?.reactions;
        const prevResults = baseReactions?.results ? [...baseReactions.results] : [];
        const prevRecent = baseReactions?.recentReactions ? [...baseReactions.recentReactions] : [];
        const actorUid = String(
          evt.from_uid || payload.uid || payload.user_uid || payload.operator_uid || payload.actor_uid || '',
        ).trim();
        const isSelfActor = Boolean(actorUid && actorUid === this.currentUser?.uid);
        const isRemoval = payload.removed === true || payload.action === 'remove' || payload.toggled === false;
        const idx = prevResults.findIndex((r) => serializeApiReactionToGoKey(r.reaction) === targetKey);
        if (count > 0) {
          const prevChosenOrder = idx >= 0 ? prevResults[idx].chosenOrder : undefined;
          const nextEntry = {
            reaction: parsedReaction,
            count,
            chosenOrder: isSelfActor
              ? (isRemoval ? undefined : (prevChosenOrder ?? 0))
              : prevChosenOrder,
          };
          if (idx >= 0) {
            prevResults[idx] = nextEntry;
          } else {
            prevResults.push(nextEntry);
          }
        } else if (idx >= 0) {
          prevResults.splice(idx, 1);
        }
        const actorTgId = actorUid ? goUserIdToTgId(actorUid) : undefined;
        let nextRecent = prevRecent;
        if (actorTgId) {
          nextRecent = prevRecent.filter((rr) => !(
            rr.peerId === actorTgId && serializeApiReactionToGoKey(rr.reaction) === targetKey
          ));
          if (count > 0 && !isRemoval) {
            nextRecent.unshift({
              peerId: actorTgId,
              reaction: parsedReaction,
              isOwn: isSelfActor || undefined,
              addedDate: Math.floor(Date.now() / 1000),
            });
            if (nextRecent.length > 10) nextRecent = nextRecent.slice(0, 10);
          }
        }
        const reactions = {
          canSeeList: baseReactions?.canSeeList ?? true,
          results: prevResults,
          recentReactions: nextRecent.length ? nextRecent : undefined,
        };
        if (existing) {
          existing.reactions = reactions;
        }
        this.emit({
          '@type': 'updateMessageReactions',
          chatId: tgChatId,
          id: tgMsgId,
          reactions,
        });
      } else {
        void this.apiFetch<{ reactions?: Record<string, string[]> | any[] }>(
          `/api/v1/messages/${encodeURIComponent(targetGoId)}/reactions`,
        ).then((res) => {
          if (!res?.reactions) return;
          if (Array.isArray(res.reactions)) {
            const grouped: Record<string, string[]> = {};
            for (const r of res.reactions) {
              const em = String(r?.emoji || '').trim();
              const uid = String(r?.uid || r?.user_uid || '').trim();
              if (!em || !uid) continue;
              if (!grouped[em]) grouped[em] = [];
              if (!grouped[em].includes(uid)) grouped[em].push(uid);
            }
            this.applyReactionsMap(tgChatId, tgMsgId, grouped);
          } else if (typeof res.reactions === 'object') {
            this.applyReactionsMap(tgChatId, tgMsgId, res.reactions);
          }
        }).catch(() => undefined);
      }
      return;
    }

    if (msgType === 103) {
      // v3.2.0: Native Double-Check Read Receipt (✓ -> ✓✓) + Multi-device Inbox Read Sync
      const lastGoMsgId = String(payload.last_msg_id || payload.last_read_message_id || '');
      const lastMsgCreatedAt = payload.last_msg_created_at || payload.read_at;
      const readerUid = String(payload.reader_uid || evt.from_uid || '');
      const srvTgId = Number(payload.last_tg_msg_id || payload.tg_msg_id || 0);
      const tgMsgId = lastGoMsgId
        ? goMsgIdToTgNum(tgChatId, lastGoMsgId, lastMsgCreatedAt, srvTgId > 0 ? srvTgId : undefined)
        : (srvTgId > 0 ? srvTgId : 0);
      if (tgMsgId > 0) {
        if (readerUid && readerUid !== this.currentUser?.uid) {
          this.emit({
            '@type': 'updateThreadReadState',
            chatId: tgChatId,
            threadId: MAIN_THREAD_ID,
            readState: {
              lastReadOutboxMessageId: tgMsgId,
            },
          });
        } else if (readerUid && readerUid === this.currentUser?.uid) {
          this.emit({
            '@type': 'updateThreadReadState',
            chatId: tgChatId,
            threadId: MAIN_THREAD_ID,
            readState: {
              lastReadInboxMessageId: tgMsgId,
              unreadCount: 0,
            },
          });
        }
      }
      return;
    }

    if (msgType === 106) {
      // Live poll vote / close update
      if (payload.poll?.poll_id) {
        this.emit({
          '@type': 'updateMessagePoll',
          pollId: String(payload.poll.poll_id),
          pollUpdate: mapGoPollToApiPoll(payload.poll, this.currentUser?.uid),
        });
      }
      return;
    }

    if (msgType === 5 && payload.poll?.poll_id) {
      this.emit({
        '@type': 'updateMessagePoll',
        pollId: String(payload.poll.poll_id),
        pollUpdate: mapGoPollToApiPoll(payload.poll, this.currentUser?.uid),
      });
    }

    // Normal message (1..10)
    const senderUid = evt.from_uid || payload.from_uid || '';
    if (tgChatId === '777000' || senderUid === 'sys_777000' || senderUid === '777000') {
      const sysUid = 'sys_777000';
      const hasSysChatInRedux = Boolean(getGlobal()?.chats?.byId?.['777000']);
      if (!this.usersByUid.has(sysUid) || !hasSysChatInRedux) {
        const existingSys = this.usersByUid.get(sysUid);
        const sysUser: GoUser = {
          ...(existingSys || {}),
          uid: sysUid,
          fdb_id: 777000,
          username: existingSys?.username || 'fadianbao_service',
          nickname: existingSys?.nickname || String(payload.from_name || '发电报'),
          role: 'system',
          bio: existingSys?.bio || '发电报官方服务通知与安全提醒',
        };
        this.usersByUid.set(sysUid, sysUser);
        const mapped = mapGoUserToApiUser(sysUser, this.currentUser?.uid);
        const sysChat = mapGoUserToPrivateChat(sysUser, this.currentUser?.uid, true);
        this.enqueueEmit({
          '@type': 'updateUser',
          id: mapped.user.id,
          user: mapped.user,
          fullInfo: mapped.fullInfo,
        });
        this.enqueueEmit({
          '@type': 'updateChat',
          id: sysChat.id,
          chat: sysChat,
        });
        this.enqueueEmit({
          '@type': 'updateChatListType',
          id: sysChat.id,
          folderId: 0,
        });
      }
    }
    const goMsgId = String(payload.message_id || `ws_${evt.ts || Date.now()}`);
    const rawSrvTgId = Number(payload.tg_msg_id || (evt as any).tg_msg_id || 0);
    const auditMsg: GoAuditMessage = {
      message_id: goMsgId,
      tg_msg_id: Number.isSafeInteger(rawSrvTgId) && rawSrvTgId > 0 ? rawSrvTgId : undefined,
      channel_id: evt.channel_id || '',
      channel_type: evt.channel_type || 1,
      topic_id: payload.topic_id,
      from_uid: senderUid,
      msg_type: msgType,
      payload_json: JSON.stringify(payload),
      comment_count: Number(payload.comment_count || 0) || undefined,
      created_at: payload.sent_at || new Date(evt.ts || Date.now()).toISOString(),
    };
    const groupObj = groupId ? this.groupsById.get(groupId) : undefined;
    const linkedChatTgId = groupObj?.linked_discussion_group_id
      ? goGroupIdToTgId(groupObj.linked_discussion_group_id)
      : undefined;
    const apiMsg = mapGoAuditMessageToApiMessage(
      auditMsg,
      tgChatId,
      this.currentUser?.uid,
      groupId,
      Boolean(linkedChatTgId),
    );
    if (
      fdbFeatureFlags.isAllowed('allow_channel_comments')
      && (Number(auditMsg.comment_count || 0) > 0 || Boolean(linkedChatTgId))
    ) {
      const commentsInfo: ApiCommentsInfo = {
        isCommentsInfo: true,
        chatId: linkedChatTgId || tgChatId,
        originChannelId: tgChatId,
        originMessageId: apiMsg.id,
        messagesCount: Number(auditMsg.comment_count || 0),
      };
      this.enqueueEmit({
        '@type': 'updateEntities',
        threadInfos: [commentsInfo],
      });
    }

    if (msgType === 13 && groupId) {
      const svcAction = String(payload.service_action || '').trim();
      const cachedGroup = this.groupsById.get(groupId);
      if (cachedGroup && svcAction === 'chat_edit_photo') {
        const nextAvatarUrl = String(payload.avatar_url || payload.url || '').trim()
          || (payload.file_id ? `/api/v1/media/${encodeURIComponent(String(payload.file_id).trim())}` : '');
        const nextVideoFileId = String(payload.video_file_id || '').trim();
        const nextVideoUrl = String(payload.avatar_video_url || payload.video_url || '').trim()
          || (nextVideoFileId ? `/api/v1/media/${encodeURIComponent(nextVideoFileId)}` : '');
        const nextCoverUrl = nextAvatarUrl
          || (nextVideoFileId ? `/api/v1/media/${encodeURIComponent(nextVideoFileId)}/poster` : '');
        const nextStartTs = Number(payload.video_start_ts ?? payload.avatar_video_start_ts ?? 0);
        const nextPhotoId = String(payload.photo_id || payload.avatar_photo_id || '').trim();
        const updatedGroup: GoGroup = {
          ...cachedGroup,
          avatar_photo_id: nextPhotoId,
          avatar_url: nextCoverUrl,
          avatar_video_url: nextVideoUrl,
          video_file_id: nextVideoFileId,
          video_start_ts: nextVideoUrl ? (Number.isFinite(nextStartTs) ? nextStartTs : 0) : 0,
          avatar_video_start_ts: nextVideoUrl ? (Number.isFinite(nextStartTs) ? nextStartTs : 0) : 0,
          has_video_avatar: Boolean(nextVideoUrl || nextVideoFileId || payload.is_video),
        };
        this.groupsById.set(groupId, updatedGroup);
        const mappedGroup = mapGoGroupToApiChat(updatedGroup, this.currentUser?.uid, this.currentUser?.role);
        this.enqueueEmit({ '@type': 'updateChat', id: mappedGroup.chat.id, chat: mappedGroup.chat });
        this.enqueueEmit({ '@type': 'updateChatFullInfo', id: mappedGroup.chat.id, fullInfo: mappedGroup.fullInfo });
      } else if (cachedGroup && svcAction === 'chat_delete_photo') {
        const updatedGroup: GoGroup = {
          ...cachedGroup,
          avatar_photo_id: '',
          avatar_url: '',
          avatar_video_url: '',
          video_file_id: '',
          video_start_ts: 0,
          avatar_video_start_ts: 0,
          has_video_avatar: false,
        };
        this.groupsById.set(groupId, updatedGroup);
        const mappedGroup = mapGoGroupToApiChat(updatedGroup, this.currentUser?.uid, this.currentUser?.role);
        this.enqueueEmit({ '@type': 'updateChat', id: mappedGroup.chat.id, chat: mappedGroup.chat });
        this.enqueueEmit({ '@type': 'updateChatFullInfo', id: mappedGroup.chat.id, fullInfo: mappedGroup.fullInfo });
      }
    }

    // Avoid duplicate echo of our own just-sent message if already stored OR in-flight optimistic send
    const pendingClient = this.pendingClientMsgs.get(goMsgId);
    const existingMap = this.messagesByChatTgId.get(tgChatId);
    const alreadyHad = Boolean(existingMap?.has(apiMsg.id));

    if (pendingClient && !pendingClient.consumedByWs) {
      pendingClient.consumedByWs = true;
      const confirmedMsg: ApiMessage = {
        ...apiMsg,
        sendingState: undefined,
      };
      if (pendingClient.voiceBlob && confirmedMsg.content.voice) {
        seedMemoryBlob(`msg${tgChatId}-${confirmedMsg.id}`, pendingClient.voiceBlob);
        seedMemoryBlob(`document${confirmedMsg.content.voice.id}`, pendingClient.voiceBlob);
      }
      this.rememberMessage(tgChatId, confirmedMsg, auditMsg);
      this.ensureChatListedInActive(tgChatId);
      this.emit({
        '@type': 'updateMessageSendSucceeded',
        chatId: pendingClient.chatId || tgChatId,
        localId: pendingClient.localId,
        message: confirmedMsg,
      });
      this.enqueueEmit({
        '@type': 'updateChatLastMessage',
        id: tgChatId,
        lastMessage: confirmedMsg,
      });
      return;
    }

    this.rememberMessage(tgChatId, apiMsg, auditMsg);

    if (!alreadyHad) {
      this.ensureChatListedInActive(tgChatId);
      this.enqueueEmit({
        '@type': 'newMessage',
        chatId: tgChatId,
        id: apiMsg.id,
        message: apiMsg,
        shouldForceReply: false,
      });
      this.enqueueEmit({
        '@type': 'updateChatLastMessage',
        id: tgChatId,
        lastMessage: apiMsg,
      });
    }
  }

  public rememberMessage(tgChatId: string, apiMsg: ApiMessage, goMsg?: GoAuditMessage) {
    let chatMap = this.messagesByChatTgId.get(tgChatId);
    if (!chatMap) {
      chatMap = new Map<number, ApiMessage>();
      this.messagesByChatTgId.set(tgChatId, chatMap);
    } else {
      // Touch chat for LRU recency
      this.messagesByChatTgId.delete(tgChatId);
      this.messagesByChatTgId.set(tgChatId, chatMap);
    }
    chatMap.set(apiMsg.id, apiMsg);

    // Cap per-chat cached messages to 200 (evict oldest entries)
    if (chatMap.size > MAX_CACHED_MSGS_PER_CHAT) {
      const overflow = chatMap.size - MAX_CACHED_MSGS_PER_CHAT;
      let removed = 0;
      for (const oldKey of chatMap.keys()) {
        chatMap.delete(oldKey);
        removed += 1;
        if (removed >= overflow) break;
      }
    }

    // Cap total cached chats to 50 (LRU eviction)
    if (this.messagesByChatTgId.size > MAX_CACHED_CHATS) {
      const oldestChat = this.messagesByChatTgId.keys().next().value;
      if (oldestChat && oldestChat !== tgChatId) {
        this.messagesByChatTgId.delete(oldestChat);
      }
    }

    if (goMsg) {
      this.rawMessagesByGoId.set(goMsg.message_id, goMsg);
      if (this.rawMessagesByGoId.size > MAX_RAW_MSGS) {
        const oldestRaw = this.rawMessagesByGoId.keys().next().value;
        if (oldestRaw) this.rawMessagesByGoId.delete(oldestRaw);
      }
    }
  }

  public applyLocalRecall(tgChatId: string, tgMsgId: number, policyOverride?: string) {
    if (policyOverride) {
      this.antiRecallPolicy = policyOverride;
    }
    const existing = this.messagesByChatTgId.get(tgChatId)?.get(tgMsgId);
    const fallbackContent = existing
      ? undefined
      : getGlobal()?.messages?.byChatId?.[tgChatId]?.byId?.[tgMsgId]?.content;
    const baseContent = existing?.content || fallbackContent;
    const allowOriginal = this.antiRecallPolicy === 'all_users'
      || this.currentUser?.role === 'admin'
      || this.currentUser?.role === 'super_admin';
    const origText = baseContent?.text?.text || '';
    const updatedText = allowOriginal
      ? (origText.includes('防撤回已保留')
        ? origText
        : `${origText ? `${origText}\n\n` : ''}🛡️ [对方已尝试撤回 · 发电报防撤回已保留]`)
      : '[对方已撤回一条消息]';
    const updatedContent = {
      ...(allowOriginal ? (baseContent || {}) : {}),
      text: { text: updatedText },
    };
    if (existing) {
      existing.content = updatedContent;
    }
    this.emit({
      '@type': 'updateMessage',
      chatId: tgChatId,
      id: tgMsgId,
      message: {
        content: updatedContent,
      },
    });
  }

  public applyReactionsMap(tgChatId: string, tgMsgId: number, reactionsMap: Record<string, string[]>) {
    const myUid = this.currentUser?.uid || '';
    const mapped = mapGoReactionsToApiReactions(reactionsMap, myUid);
    const apiReactions: NonNullable<ApiMessage['reactions']> = {
      canSeeList: true,
      results: mapped?.results || [],
      recentReactions: mapped?.recentReactions || [],
    };

    const existing = this.messagesByChatTgId.get(tgChatId)?.get(tgMsgId);
    if (existing) {
      existing.reactions = apiReactions;
    }

    this.emit({
      '@type': 'updateMessageReactions',
      chatId: tgChatId,
      id: tgMsgId,
      reactions: apiReactions,
    });
  }

  public getGoMsgId(tgChatId: string, tgMsgId: number): string | undefined {
    return tgMsgNumToGoId(tgChatId, tgMsgId);
  }

  public getCurrentApiUser(): ApiUser | undefined {
    if (!this.currentUser) return undefined;
    return mapGoUserToApiUser(this.currentUser, this.currentUser.uid).user;
  }
}

export const fdbClient = new FdbClient();
