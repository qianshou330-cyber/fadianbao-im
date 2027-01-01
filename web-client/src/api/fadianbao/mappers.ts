// Maps FaDianBao Go v3.4 DTOs into official Telegram Web A Api* types
import type {
  ApiAiComposeStyle,
  ApiAudio,
  ApiChat,
  ApiChatAdminRights,
  ApiChatBannedRights,
  ApiChatFullInfo,
  ApiChatMember,
  ApiContact,
  ApiGroupCall,
  ApiLocation,
  ApiMediaTodo,
  ApiMessage,
  ApiMessageEntity,
  ApiMessageForwardInfo,
  ApiPeerReaction,
  ApiPhoneCallDiscardReason,
  ApiPhoto,
  ApiPoll,
  ApiPollResults,
  ApiReaction,
  ApiReactionCount,
  ApiReactions,
  ApiSession,
  ApiSticker,
  ApiStory,
  ApiTopicWithState,
  ApiUser,
  ApiUserFullInfo,
  ApiUserStatus,
  ApiWebPageFull,
  MediaContent,
} from '../types';
import { ApiMessageEntityTypes } from '../types';
import type { GroupCallParticipant } from '../../lib/vibecalls/types';
import type {
  GoAuditMessage,
  GoContact,
  GoForumTopic,
  GoGroup,
  GoLinkPreview,
  GoPoll,
  GoUser,
  GoUserSession,
} from './types';

import { FDB_CLIENT_VERSION } from './appUpdater';
import {
  buildMediaCdnFallbackUrls,
  clearOssMediaFallbacks,
  getServerBaseUrl,
  isMediaCdnHostTripped,
  isOssMediaPath,
  normalizeBaseUrl,
  registerOssMediaFallback,
  resolveMediaUrl,
} from './endpointRouter';
import { fdbFeatureFlags } from './featureFlags';
import {
  goGroupIdToTgId,
  goMsgIdToTgNum,
  goTopicIdToTgId,
  goUserIdToTgId,
} from './idMap';
import { BUILTIN_STICKER_BY_ID, isBundledBuiltinStickerId } from './stickers';

const MAX_MEDIA_URL_REGISTRY_ENTRIES = 1500;
const MAX_DIRECT_STREAM_ENTRIES = 500;
const MAX_WEBPAGE_PREVIEW_ENTRIES = 250;

export const mediaUrlRegistry = new Map<string, { url: string; mimeType?: string; fallbackUrl?: string }>();
export const directStreamUrlRegistry = new Map<string, string>();
export const knownContactUids = new Set<string>();
export const knownCloseFriendUids = new Set<string>();
export const knownStoriesHiddenUids = new Set<string>();
const webPagePreviewByUrl = new Map<string, { webPage: ApiWebPageFull; raw: GoLinkPreview }>();
let onWebPageMappedCallback: ((webPage: ApiWebPageFull) => void) | undefined;

function setBoundedMapEntry<K, V>(map: Map<K, V>, key: K, value: V, maxEntries: number) {
  if (map.has(key)) {
    map.delete(key);
  }
  map.set(key, value);
  while (map.size > maxEntries) {
    const oldest = map.keys().next().value;
    if (oldest === undefined) break;
    map.delete(oldest);
  }
}

export function clearMediaRegistries() {
  mediaUrlRegistry.clear();
  directStreamUrlRegistry.clear();
  webPagePreviewByUrl.clear();
  clearOssMediaFallbacks();
}

export function setOnWebPageMapped(cb: (webPage: ApiWebPageFull) => void) {
  onWebPageMappedCallback = cb;
}

export function getCachedLinkPreviewForUrl(url: string): GoLinkPreview | undefined {
  if (!url) return undefined;
  return webPagePreviewByUrl.get(url.trim())?.raw;
}

export function mapGoLinkPreviewToWebPage(
  preview: GoLinkPreview,
  fallbackUrl?: string,
): ApiWebPageFull {
  const finalUrl = String(preview.url || fallbackUrl || '').trim();
  const hashNum = Math.abs(finalUrl.split('').reduce((a, c) => ((a * 31) + c.charCodeAt(0)) | 0, 7));
  const id = `wp_${hashNum}`;
  let hostFallback = finalUrl;
  try {
    hostFallback = new URL(finalUrl).hostname || finalUrl;
  } catch {
    // keep raw url
  }

  let photo: ApiPhoto | undefined;
  const rawImg = String(preview.image_url || '').trim();
  if (rawImg) {
    const resolvedImg = /^https?:\/\//i.test(rawImg) ? rawImg : resolveMediaUrl(rawImg);
    if (resolvedImg) {
      const photoId = `fdbwp_${id}`;
      registerMediaUrl(`photo${photoId}`, resolvedImg, 'image/jpeg');
      registerMediaUrl(`photo${photoId}?size=x`, resolvedImg, 'image/jpeg');
      registerMediaUrl(`photo${photoId}?size=m`, resolvedImg, 'image/jpeg');
      registerMediaUrl(`photo${photoId}?size=s`, resolvedImg, 'image/jpeg');
      photo = {
        mediaType: 'photo',
        id: photoId,
        date: Math.floor(Date.now() / 1000),
        sizes: [
          { type: 'm', width: 320, height: 180 },
          { type: 'x', width: 640, height: 360 },
        ],
      };
    }
  }

  const wp: ApiWebPageFull = {
    mediaType: 'webpage',
    webpageType: 'full',
    id,
    url: finalUrl,
    hash: 0,
    displayUrl: finalUrl,
    siteName: preview.site_name || hostFallback,
    title: preview.title || hostFallback,
    description: preview.description || '',
    ...(photo ? { photo } : {}),
  };

  if (finalUrl) {
    setBoundedMapEntry(webPagePreviewByUrl, finalUrl, { webPage: wp, raw: { ...preview, url: finalUrl } }, MAX_WEBPAGE_PREVIEW_ENTRIES);
    if (fallbackUrl && fallbackUrl.trim() !== finalUrl) {
      setBoundedMapEntry(webPagePreviewByUrl, fallbackUrl.trim(), { webPage: wp, raw: { ...preview, url: finalUrl } }, MAX_WEBPAGE_PREVIEW_ENTRIES);
    }
  }
  return wp;
}

export function markKnownContact(uid: string, isContact = true) {
  if (!uid) return;
  if (isContact) knownContactUids.add(uid);
  else knownContactUids.delete(uid);
}

export function clearKnownContacts() {
  knownContactUids.clear();
}

export function setKnownCloseFriends(uids: string[]) {
  knownCloseFriendUids.clear();
  for (const uid of uids) {
    const clean = String(uid || '').trim();
    if (clean) knownCloseFriendUids.add(clean);
  }
}

export function clearKnownCloseFriends() {
  knownCloseFriendUids.clear();
}

export function markStoriesHiddenUid(uid: string, hidden: boolean) {
  const clean = String(uid || '').trim();
  if (!clean) return;
  if (hidden) knownStoriesHiddenUids.add(clean);
  else knownStoriesHiddenUids.delete(clean);
}

export function setKnownStoriesHiddenUids(uids: string[]) {
  knownStoriesHiddenUids.clear();
  for (const uid of uids) {
    const clean = String(uid || '').trim();
    if (clean) knownStoriesHiddenUids.add(clean);
  }
}

export function clearKnownStoriesHiddenUids() {
  knownStoriesHiddenUids.clear();
}

function extractAvatarVersionToken(url?: string): string {
  if (!url) return '';
  const clean = url.split('?')[0].replace(/\/+$/, '');
  const mediaMatch = clean.match(/\/api\/v1\/media\/([^/]+)/i);
  const raw = mediaMatch?.[1] || clean.split('/').pop() || '1';
  return raw.replace(/[^a-zA-Z0-9_-]/g, '').slice(0, 24) || '1';
}

export function buildVersionedAvatarId(
  prefix: 'av' | 'gav',
  tgId: string,
  avatarUrl?: string,
  videoAvatarUrl?: string,
): string | undefined {
  if (!avatarUrl && !videoAvatarUrl) return undefined;
  const imgTok = extractAvatarVersionToken(avatarUrl || videoAvatarUrl);
  const vidTok = videoAvatarUrl ? extractAvatarVersionToken(videoAvatarUrl) : '';
  const suffix = vidTok && vidTok !== imgTok ? `${imgTok}_v${vidTok.slice(0, 10)}` : (vidTok ? `${imgTok}_v` : imgTok);
  return `${prefix}_${tgId}_${suffix}`;
}

export function resolveAvatarPhotoId(
  prefix: 'av' | 'gav',
  tgId: string,
  serverPhotoId?: string,
  avatarUrl?: string,
  videoAvatarUrl?: string,
): string | undefined {
  if (!avatarUrl && !videoAvatarUrl) return undefined;
  const cleanServerId = String(serverPhotoId || '').trim();
  if (cleanServerId) return cleanServerId;
  return buildVersionedAvatarId(prefix, tgId, avatarUrl || videoAvatarUrl, videoAvatarUrl);
}

export function isVideoAvatarUrl(url?: string): boolean {
  if (!url) return false;
  const clean = url.split('?')[0].toLowerCase();
  return clean.endsWith('.mp4') || clean.endsWith('.webm') || clean.endsWith('.mov');
}

export function resolveVideoAvatarUrl(
  avatarVideoUrl?: string,
  videoFileId?: string,
  avatarUrl?: string,
): string | undefined {
  const direct = String(avatarVideoUrl || '').trim();
  if (direct) return direct;
  const fid = String(videoFileId || '').trim();
  if (fid) {
    if (/^https?:\/\//i.test(fid) || fid.startsWith('/')) return fid;
    return `/api/v1/media/${encodeURIComponent(fid)}`;
  }
  return isVideoAvatarUrl(avatarUrl) ? avatarUrl : undefined;
}

export function registerAvatarUrls(
  tgId: string,
  avatarPhotoId: string | undefined,
  avatarUrl?: string,
  avatarVideoUrl?: string,
  includeUnversionedPeerKeys = true,
) {
  if (!avatarPhotoId || (!avatarUrl && !avatarVideoUrl)) return;
  const rawVideoUrl = avatarVideoUrl || (isVideoAvatarUrl(avatarUrl) ? avatarUrl : undefined);
  const resolvedImage = avatarUrl && !isVideoAvatarUrl(avatarUrl) ? resolveMediaUrl(avatarUrl) : '';
  const resolvedVideo = rawVideoUrl ? resolveMediaUrl(rawVideoUrl) : '';

  if (resolvedImage) {
    registerMediaUrl(`avatar${tgId}?${avatarPhotoId}`, resolvedImage, 'image/jpeg');
    registerMediaUrl(`profile${tgId}?${avatarPhotoId}`, resolvedImage, 'image/jpeg');
    if (includeUnversionedPeerKeys) {
      registerMediaUrl(`avatar${tgId}`, resolvedImage, 'image/jpeg');
      registerMediaUrl(`avatar${tgId}?size=big`, resolvedImage, 'image/jpeg');
      registerMediaUrl(`profile${tgId}`, resolvedImage, 'image/jpeg');
    }
    registerMediaUrl(`photo${avatarPhotoId}`, resolvedImage, 'image/jpeg');
    registerMediaUrl(`photo${avatarPhotoId}?size=a`, resolvedImage, 'image/jpeg');
    registerMediaUrl(`photo${avatarPhotoId}?size=b`, resolvedImage, 'image/jpeg');
    registerMediaUrl(`photo${avatarPhotoId}?size=c`, resolvedImage, 'image/jpeg');
    registerMediaUrl(`photo${avatarPhotoId}?size=x`, resolvedImage, 'image/jpeg');
    registerMediaUrl(`photo${avatarPhotoId}?size=m`, resolvedImage, 'image/jpeg');
  }
  if (resolvedVideo) {
    const videoMime = resolvedVideo.split('?')[0].toLowerCase().endsWith('.webm')
      ? 'video/webm'
      : 'video/mp4';
    registerMediaUrl(`photo${avatarPhotoId}?size=u`, resolvedVideo, videoMime);
    registerMediaUrl(`avatar${tgId}?${avatarPhotoId}&size=u`, resolvedVideo, videoMime);
  }
}

export function buildAvatarApiPhoto(
  avatarPhotoId: string | undefined,
  avatarVideoUrl?: string,
  videoStartTs?: number,
): ApiPhoto | undefined {
  if (!avatarPhotoId) return undefined;
  const isVideo = Boolean(avatarVideoUrl);
  return {
    mediaType: 'photo',
    id: avatarPhotoId,
    date: Math.floor(Date.now() / 1000),
    sizes: [{ type: 'x', width: 640, height: 640 }],
    ...(isVideo ? {
      isVideo: true,
      videoSizes: [{
        type: 'u',
        width: 640,
        height: 640,
        size: 0,
        videoStartTs: Number(videoStartTs || 0),
      }],
    } : {}),
  };
}

export function registerMediaUrl(key: string, url: string, mimeType?: string, fallbackUrl?: string) {
  if (!key || !url) return;
  if (fallbackUrl && isOssMediaPath(url)) {
    registerOssMediaFallback(url, fallbackUrl);
  }
  setBoundedMapEntry(mediaUrlRegistry, key, { url, mimeType, fallbackUrl }, MAX_MEDIA_URL_REGISTRY_ENTRIES);
}

export function registerDirectStreamUrl(key: string, url: string) {
  if (!key || !url) return;
  setBoundedMapEntry(directStreamUrlRegistry, key, url, MAX_DIRECT_STREAM_ENTRIES);
}

function canDirectStreamUrl(url: string): boolean {
  if (!url) return false;
  try {
    const parsed = new URL(url, typeof window !== 'undefined' ? window.location.origin : 'http://localhost');
    const isApiMedia = /^\/api\/v1\/media\//i.test(parsed.pathname);
    const isOssMedia = /^\/oss-media\//i.test(parsed.pathname);
    if (!isApiMedia && !isOssMedia) {
      return true;
    }
    if (isOssMedia) {
      // Never direct-stream /oss-media/ against API origin server (only ESA/CDN edges serve /oss-media/)
      const serverBase = normalizeBaseUrl(getServerBaseUrl());
      if (serverBase) {
        try {
          if (parsed.origin === new URL(serverBase).origin) return false;
        } catch {
          // ignore
        }
      }
      const exp = Number(parsed.searchParams.get('exp') || 0);
      if (exp > 0) {
        return exp > Math.floor(Date.now() / 1000) + 30;
      }
      return true;
    }
    const sig = parsed.searchParams.get('sig');
    const exp = Number(parsed.searchParams.get('exp') || 0);
    if (!sig || !exp) return false;
    return exp > Math.floor(Date.now() / 1000) + 30;
  } catch {
    return false;
  }
}

function pickHealthyDirectUrl(rawUrl?: string): string | undefined {
  if (!rawUrl || !canDirectStreamUrl(rawUrl)) return undefined;
  if (!isMediaCdnHostTripped(rawUrl)) return rawUrl;
  const fallbacks = buildMediaCdnFallbackUrls(rawUrl);
  return fallbacks.find((u) => canDirectStreamUrl(u) && !isMediaCdnHostTripped(u));
}

export function resolveDirectStreamUrl(mediaHash: string): string | undefined {
  if (!mediaHash) return undefined;
  const exact = directStreamUrlRegistry.get(mediaHash);
  if (exact) return pickHealthyDirectUrl(exact);
  const [baseKey, qs = ''] = mediaHash.split('?');
  // Never bypass thumbnail/poster image fetches (?size=m|x|s|a|b|c|v)
  if (/(?:^|&)size=/.test(qs)) return undefined;
  const fallback = directStreamUrlRegistry.get(baseKey);
  return pickHealthyDirectUrl(fallback);
}

export function isoToUnixSec(iso?: string, fallback = 0): number {
  if (!iso) return fallback;
  const ms = Date.parse(iso);
  return Number.isNaN(ms) || ms <= 0 ? fallback : Math.floor(ms / 1000);
}

export function parseServerUnixTimestamp(value: unknown, fallback = 0): number {
  if (typeof value === 'number') {
    if (!Number.isFinite(value) || value <= 0) return fallback;
    return value > 1e12 ? Math.floor(value / 1000) : Math.floor(value);
  }
  if (typeof value === 'string') {
    const trimmed = value.trim();
    if (!trimmed) return fallback;
    if (/^\d+(\.\d+)?$/.test(trimmed)) {
      const num = Number(trimmed);
      if (!Number.isFinite(num) || num <= 0) return fallback;
      return num > 1e12 ? Math.floor(num / 1000) : Math.floor(num);
    }
    return isoToUnixSec(trimmed, fallback);
  }
  return fallback;
}

export interface ServerEntityDTO {
  type: string;
  offset: number;
  length: number;
  url?: string;
  language?: string;
  document_id?: string;
  user_id?: string;
  collapsed?: boolean;
  date?: number;
  relative?: boolean;
  short_time?: boolean;
  long_time?: boolean;
  short_date?: boolean;
  long_date?: boolean;
  day_of_week?: boolean;
}

const API_TO_SERVER_ENTITY: Record<string, string> = {
  [ApiMessageEntityTypes.Bold]: 'bold',
  [ApiMessageEntityTypes.Italic]: 'italic',
  [ApiMessageEntityTypes.Underline]: 'underline',
  [ApiMessageEntityTypes.Strike]: 'strikethrough',
  [ApiMessageEntityTypes.Code]: 'code',
  [ApiMessageEntityTypes.Pre]: 'pre',
  [ApiMessageEntityTypes.TextUrl]: 'text_url',
  [ApiMessageEntityTypes.Url]: 'url',
  [ApiMessageEntityTypes.Spoiler]: 'spoiler',
  [ApiMessageEntityTypes.Blockquote]: 'blockquote',
  [ApiMessageEntityTypes.Mention]: 'mention',
  [ApiMessageEntityTypes.Hashtag]: 'hashtag',
  [ApiMessageEntityTypes.Email]: 'email',
  [ApiMessageEntityTypes.Phone]: 'phone',
  [ApiMessageEntityTypes.BotCommand]: 'bot_command',
  [ApiMessageEntityTypes.CustomEmoji]: 'custom_emoji',
  [ApiMessageEntityTypes.MentionName]: 'mention_name',
  [ApiMessageEntityTypes.FormattedDate]: 'formatted_date',
};

const SERVER_TO_API_ENTITY: Record<string, ApiMessageEntityTypes> = {
  bold: ApiMessageEntityTypes.Bold,
  messageentitybold: ApiMessageEntityTypes.Bold,
  italic: ApiMessageEntityTypes.Italic,
  messageentityitalic: ApiMessageEntityTypes.Italic,
  underline: ApiMessageEntityTypes.Underline,
  messageentityunderline: ApiMessageEntityTypes.Underline,
  strike: ApiMessageEntityTypes.Strike,
  strikethrough: ApiMessageEntityTypes.Strike,
  messageentitystrike: ApiMessageEntityTypes.Strike,
  code: ApiMessageEntityTypes.Code,
  messageentitycode: ApiMessageEntityTypes.Code,
  pre: ApiMessageEntityTypes.Pre,
  messageentitypre: ApiMessageEntityTypes.Pre,
  text_url: ApiMessageEntityTypes.TextUrl,
  texturl: ApiMessageEntityTypes.TextUrl,
  messageentitytexturl: ApiMessageEntityTypes.TextUrl,
  url: ApiMessageEntityTypes.Url,
  messageentityurl: ApiMessageEntityTypes.Url,
  spoiler: ApiMessageEntityTypes.Spoiler,
  messageentityspoiler: ApiMessageEntityTypes.Spoiler,
  blockquote: ApiMessageEntityTypes.Blockquote,
  messageentityblockquote: ApiMessageEntityTypes.Blockquote,
  mention: ApiMessageEntityTypes.Mention,
  messageentitymention: ApiMessageEntityTypes.Mention,
  hashtag: ApiMessageEntityTypes.Hashtag,
  messageentityhashtag: ApiMessageEntityTypes.Hashtag,
  email: ApiMessageEntityTypes.Email,
  messageentityemail: ApiMessageEntityTypes.Email,
  phone: ApiMessageEntityTypes.Phone,
  messageentityphone: ApiMessageEntityTypes.Phone,
  bot_command: ApiMessageEntityTypes.BotCommand,
  botcommand: ApiMessageEntityTypes.BotCommand,
  messageentitybotcommand: ApiMessageEntityTypes.BotCommand,
  custom_emoji: ApiMessageEntityTypes.CustomEmoji,
  customemoji: ApiMessageEntityTypes.CustomEmoji,
  messageentitycustomemoji: ApiMessageEntityTypes.CustomEmoji,
  mention_name: ApiMessageEntityTypes.MentionName,
  mentionname: ApiMessageEntityTypes.MentionName,
  messageentitymentionname: ApiMessageEntityTypes.MentionName,
  formatted_date: ApiMessageEntityTypes.FormattedDate,
  formatteddate: ApiMessageEntityTypes.FormattedDate,
  messageentityformatteddate: ApiMessageEntityTypes.FormattedDate,
};

export function apiEntitiesToServerEntities(entities?: ApiMessageEntity[]): ServerEntityDTO[] {
  if (!Array.isArray(entities) || entities.length === 0) return [];
  const out: ServerEntityDTO[] = [];
  for (const ent of entities) {
    if (!ent || typeof ent.offset !== 'number' || typeof ent.length !== 'number' || ent.length <= 0) continue;
    const mappedType = API_TO_SERVER_ENTITY[ent.type] || String(ent.type);
    const dto: ServerEntityDTO = {
      type: mappedType,
      offset: ent.offset,
      length: ent.length,
    };
    if ('url' in ent && ent.url) dto.url = String(ent.url);
    if ('language' in ent && ent.language) dto.language = String(ent.language);
    if ('documentId' in ent && ent.documentId) dto.document_id = String(ent.documentId);
    if ('userId' in ent && ent.userId) dto.user_id = String(ent.userId);
    if (
      ent.type === ApiMessageEntityTypes.Blockquote
      && (
        ('canCollapse' in ent && Boolean(ent.canCollapse))
        || ('collapsed' in ent && Boolean((ent as { collapsed?: boolean }).collapsed))
      )
    ) {
      dto.collapsed = true;
    }
    if (ent.type === ApiMessageEntityTypes.FormattedDate && 'date' in ent) {
      const rawDate = Number(ent.date);
      if (Number.isFinite(rawDate)) {
        dto.date = Math.floor(rawDate);
      }
      if (ent.relative) dto.relative = true;
      if (ent.shortTime) dto.short_time = true;
      if (ent.longTime) dto.long_time = true;
      if (ent.shortDate) dto.short_date = true;
      if (ent.longDate) dto.long_date = true;
      if (ent.dayOfWeek) dto.day_of_week = true;
    }
    out.push(dto);
  }
  return out;
}

export function serverEntitiesToApiEntities(raw?: any[]): ApiMessageEntity[] | undefined {
  if (!Array.isArray(raw) || raw.length === 0) return undefined;
  const out: ApiMessageEntity[] = [];
  for (const ent of raw) {
    if (!ent || typeof ent !== 'object') continue;
    const rawOffset = ent.offset ?? ent.o;
    const rawLength = ent.length ?? ent.l;
    const offset = typeof rawOffset === 'number' ? rawOffset : Number(rawOffset);
    const length = typeof rawLength === 'number' ? rawLength : Number(rawLength);
    if (!Number.isFinite(offset) || !Number.isFinite(length) || offset < 0 || length <= 0) continue;
    const rawType = String(ent.type ?? ent.t ?? '').trim();
    const apiType = SERVER_TO_API_ENTITY[rawType.toLowerCase()];
    if (!apiType) continue;
    const rawLang = ent.language ?? ent.lang;
    const rawDocId = ent.document_id ?? ent.documentId ?? ent.doc_id;
    const rawUserId = ent.user_id ?? ent.userId ?? ent.uid;
    if (apiType === ApiMessageEntityTypes.TextUrl) {
      const url = String(ent.url || '').trim();
      if (!url || !/^(?:https?|mailto|fdb):/i.test(url)) continue;
      out.push({
        type: ApiMessageEntityTypes.TextUrl,
        offset,
        length,
        url,
      });
    } else if (apiType === ApiMessageEntityTypes.Pre) {
      out.push({
        type: ApiMessageEntityTypes.Pre,
        offset,
        length,
        language: rawLang ? String(rawLang) : undefined,
      });
    } else if (apiType === ApiMessageEntityTypes.CustomEmoji) {
      if (rawDocId === undefined || rawDocId === null || String(rawDocId) === '') continue;
      out.push({
        type: ApiMessageEntityTypes.CustomEmoji,
        offset,
        length,
        documentId: String(rawDocId),
      });
    } else if (apiType === ApiMessageEntityTypes.MentionName) {
      if (rawUserId === undefined || rawUserId === null || String(rawUserId) === '') continue;
      out.push({
        type: ApiMessageEntityTypes.MentionName,
        offset,
        length,
        userId: String(rawUserId),
      });
    } else if (apiType === ApiMessageEntityTypes.Blockquote) {
      out.push({
        type: ApiMessageEntityTypes.Blockquote,
        offset,
        length,
        ...(ent.collapsed || ent.can_collapse || ent.canCollapse ? { canCollapse: true } : {}),
      });
    } else if (apiType === ApiMessageEntityTypes.FormattedDate) {
      const rawDate = Number(ent.date ?? ent.timestamp ?? ent.unix_time ?? 0);
      if (!Number.isFinite(rawDate) || rawDate <= 0) continue;
      out.push({
        type: ApiMessageEntityTypes.FormattedDate,
        offset,
        length,
        date: Math.floor(rawDate),
        ...(ent.relative ? { relative: true as const } : {}),
        ...(ent.short_time || ent.shortTime ? { shortTime: true as const } : {}),
        ...(ent.long_time || ent.longTime ? { longTime: true as const } : {}),
        ...(ent.short_date || ent.shortDate ? { shortDate: true as const } : {}),
        ...(ent.long_date || ent.longDate ? { longDate: true as const } : {}),
        ...(ent.day_of_week || ent.dayOfWeek ? { dayOfWeek: true as const } : {}),
      });
    } else {
      out.push({
        type: apiType as any,
        offset,
        length,
      });
    }
  }
  return out.length > 0 ? out : undefined;
}

export function isServiceNotificationsUid(uid?: string): boolean {
  return uid === 'sys_777000' || uid === '777000';
}

export function mapGoUserToApiUser(
  u: GoUser | GoContact,
  currentUid?: string,
): { user: ApiUser; status: ApiUserStatus; fullInfo: ApiUserFullInfo } {
  const isServiceNotice = isServiceNotificationsUid(u.uid);
  const tgId = goUserIdToTgId(u.uid, u.fdb_id);
  const isSelf = !isServiceNotice && Boolean(currentUid && u.uid === currentUid);
  const rawRemark = !isSelf && !isServiceNotice
    ? String((u as GoUser).contact_remark ?? (u as GoContact).remark ?? '').trim()
    : '';
  const fullName = isServiceNotice
    ? (u.nickname || '发电报 服务通知').trim()
    : (rawRemark || (u.nickname || u.username || u.uid).trim());
  const videoAvatarUrl = resolveVideoAvatarUrl(u.avatar_video_url, u.video_file_id, u.avatar_url);
  const avatarPhotoId = resolveAvatarPhotoId(
    'av',
    tgId,
    u.avatar_photo_id,
    u.avatar_url || videoAvatarUrl,
    videoAvatarUrl,
  );
  if (avatarPhotoId && (u.avatar_url || videoAvatarUrl)) {
    registerAvatarUrls(tgId, avatarPhotoId, u.avatar_url, videoAvatarUrl);
  }
  const videoStartTs = u.video_start_ts ?? u.avatar_video_start_ts;
  const profilePhoto = buildAvatarApiPhoto(avatarPhotoId, videoAvatarUrl, videoStartTs);

  const peerColorIdx = Math.abs(Number(tgId.slice(-6))) % 7;
  const explicitIsContact = (u as GoUser).is_contact;
  if (!isSelf && !isServiceNotice && explicitIsContact !== undefined) {
    markKnownContact(u.uid, Boolean(explicitIsContact));
  }
  const isFriend = !isSelf && !isServiceNotice && (
    explicitIsContact !== undefined
      ? Boolean(explicitIsContact)
      : knownContactUids.has(u.uid)
  );
  const isMutualFriend = isFriend && Boolean((u as GoUser).is_mutual_contact);
  const explicitIsCloseFriend = (u as GoUser).is_close_friend;
  const isCloseFriend = !isSelf && !isServiceNotice && (
    explicitIsCloseFriend !== undefined
      ? Boolean(explicitIsCloseFriend)
      : knownCloseFriendUids.has(u.uid)
  );
  const explicitStoriesHidden = (u as GoUser).are_stories_hidden;
  const areStoriesHidden = !isSelf && !isServiceNotice && (
    explicitStoriesHidden !== undefined
      ? Boolean(explicitStoriesHidden)
      : knownStoriesHiddenUids.has(u.uid)
  );
  const role = (u as GoUser).role || '';
  const isAdmin = role === 'super_admin' || role === 'admin';
  const phoneVisible = (u as GoUser).phone_visible;
  const resolvedPhone = isServiceNotice || phoneVisible === false ? '' : ((u as GoUser).phone || '');

  const user: ApiUser = {
    id: tgId,
    isMin: false,
    isSelf: isSelf ? true : undefined,
    isContact: isFriend ? true : undefined,
    isMutualContact: isMutualFriend ? true : undefined,
    isCloseFriend: isCloseFriend ? true : undefined,
    areStoriesHidden: areStoriesHidden ? true : undefined,
    isVerified: isServiceNotice || isAdmin ? true : undefined,
    isSupport: isServiceNotice ? true : undefined,
    isPremium: undefined,
    isUsernameLocked: !isAdmin && Boolean((u as GoUser).username_locked) ? true : undefined,
    fdbRole: role || undefined,
    type: 'userTypeRegular',
    firstName: fullName,
    lastName: '',
    usernames: !isServiceNotice && u.username ? [{ username: u.username, isActive: true, isEditable: isSelf }] : undefined,
    hasUsername: !isServiceNotice && Boolean(u.username),
    phoneNumber: resolvedPhone,
    accessHash: tgId,
    avatarPhotoId,
    color: { type: 'regular', color: isServiceNotice ? 5 : peerColorIdx },
  };

  let status: ApiUserStatus;
  if (isServiceNotice) {
    status = { type: 'userStatusEmpty' };
  } else if (u.online || isSelf) {
    status = {
      type: 'userStatusOnline',
      expires: Math.floor(Date.now() / 1000) + 600,
    };
  } else if (u.last_seen_at) {
    status = {
      type: 'userStatusOffline',
      wasOnline: isoToUnixSec(u.last_seen_at),
    };
  } else {
    status = { type: 'userStatusRecently' };
  }

  let birthday: ApiUserFullInfo['birthday'];
  const rawBday = (u as GoUser).birthday;
  if (rawBday) {
    const parts = rawBday.split('-');
    if (parts.length === 3) {
      const y = Number(parts[0]);
      const m = Number(parts[1]);
      const d = Number(parts[2]);
      if (m >= 1 && m <= 12 && d >= 1 && d <= 31) {
        birthday = { day: d, month: m, ...(y > 1900 ? { year: y } : {}) };
      }
    }
  }

  const rawNote = !isSelf
    ? ((u as GoUser).contact_note ?? (u as GoContact).note)
    : undefined;
  const trimmedNote = typeof rawNote === 'string' ? rawNote : undefined;
  const noForwardsMy = (u as GoUser).no_forwards_my_enabled;
  const noForwardsPeer = (u as GoUser).no_forwards_peer_enabled;

  const fullInfo: ApiUserFullInfo = {
    bio: isServiceNotice ? (u.bio || '发电报官方服务通知与安全提醒') : (u.bio || ''),
    hasPinnedStories: Boolean((u as any).has_pinned_stories),
    ...(profilePhoto ? { profilePhoto } : {}),
    ...(birthday ? { birthday } : {}),
    ...(trimmedNote !== undefined
      ? { note: trimmedNote ? { text: trimmedNote, entities: [] } : undefined }
      : {}),
    ...(noForwardsMy !== undefined ? { noForwardsMyEnabled: Boolean(noForwardsMy) } : {}),
    ...(noForwardsPeer !== undefined ? { noForwardsPeerEnabled: Boolean(noForwardsPeer) } : {}),
  };

  return { user, status, fullInfo };
}

export function mapGoUserToPrivateChat(
  u: GoUser | GoContact,
  currentUid?: string,
  isListed?: boolean,
): ApiChat {
  const isServiceNotice = isServiceNotificationsUid(u.uid);
  const tgId = goUserIdToTgId(u.uid, u.fdb_id);
  const isSelf = !isServiceNotice && Boolean(currentUid && u.uid === currentUid);
  const videoAvatarUrl = resolveVideoAvatarUrl(u.avatar_video_url, u.video_file_id, u.avatar_url);
  const avatarPhotoId = resolveAvatarPhotoId(
    'av',
    tgId,
    u.avatar_photo_id,
    u.avatar_url || videoAvatarUrl,
    videoAvatarUrl,
  );
  if (avatarPhotoId && (u.avatar_url || videoAvatarUrl)) {
    registerAvatarUrls(tgId, avatarPhotoId, u.avatar_url, videoAvatarUrl);
  }
  const peerColorIdx = Math.abs(Number(tgId.slice(-6))) % 7;
  const remark = !isServiceNotice ? ((u as GoUser).contact_remark || (u as GoContact).remark || '') : '';
  const isProtected = Boolean(
    (u as GoUser).no_forwards_my_enabled
    || (u as GoUser).no_forwards_peer_enabled
    || fdbFeatureFlags.isAllowed('global_protect_content'),
  );
  return {
    id: tgId,
    type: 'chatTypePrivate',
    title: isServiceNotice
      ? (u.nickname || '发电报 服务通知')
      : (isSelf ? '收藏夹' : (remark || u.nickname || u.username || u.uid)),
    isVerified: isServiceNotice || (u as GoUser).role === 'super_admin' || (u as GoUser).role === 'admin' ? true : undefined,
    isProtected: isProtected || undefined,
    usernames: !isServiceNotice && u.username ? [{ username: u.username, isActive: true }] : undefined,
    hasUsername: !isServiceNotice && Boolean(u.username),
    accessHash: tgId,
    avatarPhotoId,
    color: { type: 'regular', color: isServiceNotice ? 5 : peerColorIdx },
    ...(isListed ? { isListed: true } : {}),
    ...(isServiceNotice ? {
      defaultBannedRights: {
        sendMessages: true,
        sendMedia: true,
        sendStickers: true,
        sendGifs: true,
        sendPhotos: true,
        sendVideos: true,
        sendVoices: true,
        sendDocs: true,
      },
    } : {}),
  };
}

function parseEnabledReactions(raw?: string): ApiChatFullInfo['enabledReactions'] {
  if (!raw || raw === 'all') return { type: 'all' };
  if (raw === 'none') return undefined;
  try {
    const parsed = JSON.parse(raw);
    if (parsed?.type === 'all') return { type: 'all' };
    if (parsed?.type === 'some' && Array.isArray(parsed.allowed)) return parsed;
    if (Array.isArray(parsed)) {
      return {
        type: 'some',
        allowed: parsed.map((em: any) => (
          typeof em === 'string' ? { type: 'emoji', emoticon: em } : em
        )),
      };
    }
  } catch {
    // default all
  }
  return { type: 'all' };
}

export function parseServerBannedRights(
  raw: unknown,
  isMutedFallback?: boolean,
  untilIso?: string,
): ApiChatBannedRights | undefined {
  const nowSec = Math.floor(Date.now() / 1000);
  let obj: Record<string, any> = {};
  if (typeof raw === 'string' && raw.trim()) {
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object') {
        obj = parsed as Record<string, any>;
      }
    } catch {
      // ignore malformed banned rights JSON
    }
  } else if (raw && typeof raw === 'object') {
    obj = raw as Record<string, any>;
  }

  let untilDate = Number(obj.until_date ?? obj.untilDate ?? 0);
  if (!Number.isFinite(untilDate) || untilDate < 0) untilDate = 0;
  if (!untilDate && untilIso) {
    const parsedUntil = isoToUnixSec(untilIso, 0);
    if (parsedUntil > 0) untilDate = parsedUntil;
  }
  if (untilDate > 0 && untilDate < 2147483600 && untilDate <= nowSec) {
    return undefined;
  }

  const pick = (snake: string, camel: string) => Boolean(obj[snake] ?? obj[camel]);
  const mutedAll = Boolean(isMutedFallback);
  const sendMessages = mutedAll || pick('send_messages', 'sendMessages');
  const sendPlain = mutedAll || sendMessages || pick('send_plain', 'sendPlain');
  const sendMedia = mutedAll || pick('send_media', 'sendMedia');
  const sendStickers = mutedAll || pick('send_stickers', 'sendStickers');
  const sendGifs = mutedAll || pick('send_gifs', 'sendGifs');
  const sendGames = pick('send_games', 'sendGames');
  const sendInline = pick('send_inline', 'sendInline');
  const embedLinks = pick('embed_links', 'embedLinks');
  const sendPolls = mutedAll || pick('send_polls', 'sendPolls');
  const changeInfo = pick('change_info', 'changeInfo');
  const inviteUsers = pick('invite_users', 'inviteUsers');
  const pinMessages = pick('pin_messages', 'pinMessages');
  const manageTopics = pick('manage_topics', 'manageTopics');
  const sendPhotos = mutedAll || pick('send_photos', 'sendPhotos');
  const sendVideos = mutedAll || pick('send_videos', 'sendVideos');
  const sendRoundvideos = mutedAll || pick('send_roundvideos', 'sendRoundvideos');
  const sendAudios = mutedAll || pick('send_audios', 'sendAudios');
  const sendVoices = mutedAll || pick('send_voices', 'sendVoices');
  const sendDocs = mutedAll || pick('send_docs', 'sendDocs');
  const sendReactions = pick('send_reactions', 'sendReactions');
  const editRank = pick('edit_rank', 'editRank');
  const viewMessages = pick('view_messages', 'viewMessages');

  const rights: ApiChatBannedRights = {};
  if (viewMessages) rights.viewMessages = true;
  if (sendMessages) rights.sendMessages = true;
  if (sendMedia) rights.sendMedia = true;
  if (sendStickers) rights.sendStickers = true;
  if (sendGifs) rights.sendGifs = true;
  if (sendGames) rights.sendGames = true;
  if (sendInline) rights.sendInline = true;
  if (embedLinks) rights.embedLinks = true;
  if (sendPolls) rights.sendPolls = true;
  if (changeInfo) rights.changeInfo = true;
  if (inviteUsers) rights.inviteUsers = true;
  if (pinMessages) rights.pinMessages = true;
  if (manageTopics) rights.manageTopics = true;
  if (sendPhotos) rights.sendPhotos = true;
  if (sendVideos) rights.sendVideos = true;
  if (sendRoundvideos) rights.sendRoundvideos = true;
  if (sendAudios) rights.sendAudios = true;
  if (sendVoices) rights.sendVoices = true;
  if (sendDocs) rights.sendDocs = true;
  if (sendPlain) rights.sendPlain = true;
  if (sendReactions) rights.sendReactions = true;
  if (editRank) rights.editRank = true;

  if (Object.keys(rights).length === 0) {
    return undefined;
  }
  if (untilDate > 0) {
    rights.untilDate = untilDate;
  }
  return rights;
}

export function parseServerAdminRights(raw: unknown): ApiChatAdminRights | undefined {
  let obj: Record<string, any> | undefined;
  if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    obj = raw as Record<string, any>;
  } else if (typeof raw === 'string' && raw.trim()) {
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        obj = parsed as Record<string, any>;
      }
    } catch {
      // ignore malformed JSON
    }
  }
  if (!obj) return undefined;

  const pick = (snake: string, camel: string) => Boolean(obj?.[snake] ?? obj?.[camel]);
  const rights: ApiChatAdminRights = {};
  if (pick('change_info', 'changeInfo')) rights.changeInfo = true;
  if (pick('post_messages', 'postMessages')) rights.postMessages = true;
  if (pick('edit_messages', 'editMessages')) rights.editMessages = true;
  if (pick('delete_messages', 'deleteMessages')) rights.deleteMessages = true;
  if (pick('ban_users', 'banUsers')) rights.banUsers = true;
  if (pick('invite_users', 'inviteUsers')) rights.inviteUsers = true;
  if (pick('pin_messages', 'pinMessages')) rights.pinMessages = true;
  if (pick('add_admins', 'addAdmins')) rights.addAdmins = true;
  if (pick('anonymous', 'anonymous')) rights.anonymous = true;
  if (pick('manage_call', 'manageCall')) rights.manageCall = true;
  if (pick('manage_topics', 'manageTopics')) rights.manageTopics = true;
  if (pick('post_stories', 'postStories')) rights.postStories = true;
  if (pick('edit_stories', 'editStories')) rights.editStories = true;
  if (pick('delete_stories', 'deleteStories')) rights.deleteStories = true;
  if (pick('manage_direct_messages', 'manageDirectMessages')) rights.manageDirectMessages = true;
  if (pick('manage_ranks', 'manageRanks')) rights.manageRanks = true;
  if (pick('manage_linked_peers', 'manageLinkedPeers')) rights.manageLinkedPeers = true;
  if (pick('manage_welcome_messages', 'manageWelcomeMessages')) rights.manageWelcomeMessages = true;
  if (pick('other', 'other')) rights.other = true;

  return Object.keys(rights).length > 0 ? rights : undefined;
}

const ADMIN_RIGHTS_CAMEL_TO_SNAKE: ReadonlyArray<[keyof ApiChatAdminRights, string]> = [
  ['changeInfo', 'change_info'],
  ['postMessages', 'post_messages'],
  ['editMessages', 'edit_messages'],
  ['deleteMessages', 'delete_messages'],
  ['banUsers', 'ban_users'],
  ['inviteUsers', 'invite_users'],
  ['pinMessages', 'pin_messages'],
  ['addAdmins', 'add_admins'],
  ['anonymous', 'anonymous'],
  ['other', 'other'],
  ['manageCall', 'manage_call'],
  ['manageTopics', 'manage_topics'],
  ['postStories', 'post_stories'],
  ['editStories', 'edit_stories'],
  ['deleteStories', 'delete_stories'],
  ['manageDirectMessages', 'manage_direct_messages'],
  ['manageRanks', 'manage_ranks'],
  ['manageLinkedPeers', 'manage_linked_peers'],
  ['manageWelcomeMessages', 'manage_welcome_messages'],
];

export function mapApiAdminRightsToServer(
  raw?: Record<string, unknown> | ApiChatAdminRights,
): Record<string, boolean> {
  const src = (raw && typeof raw === 'object') ? (raw as Record<string, unknown>) : {};
  const out: Record<string, boolean> = {};
  for (const [camel, snake] of ADMIN_RIGHTS_CAMEL_TO_SNAKE) {
    if (camel in src) {
      out[snake] = Boolean(src[camel]);
    } else if (snake in src) {
      out[snake] = Boolean(src[snake]);
    }
  }
  return out;
}

export function mapServerAiChatStyleToApi(raw: any): ApiAiComposeStyle | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  let tone: ApiAiComposeStyle['tone'];
  const rawTone = raw.tone;
  if (typeof rawTone === 'string' && rawTone.trim()) {
    tone = { type: 'default', tone: rawTone.trim() };
  } else if (rawTone && typeof rawTone === 'object') {
    const tType = String(rawTone.type || '').trim();
    if (tType === 'default' && (rawTone.tone || rawTone.slug)) {
      tone = { type: 'default', tone: String(rawTone.tone || rawTone.slug).trim() };
    } else if (tType === 'id' && rawTone.id !== undefined && rawTone.id !== null && String(rawTone.id).trim()) {
      const idStr = String(rawTone.id).trim();
      tone = {
        type: 'id',
        id: idStr,
        accessHash: String(rawTone.accessHash ?? rawTone.access_hash ?? idStr),
      };
    } else if (tType === 'slug' && rawTone.slug) {
      tone = { type: 'slug', slug: String(rawTone.slug).trim() };
    } else if (!tType && (rawTone.tone || rawTone.slug)) {
      tone = { type: 'default', tone: String(rawTone.tone || rawTone.slug).trim() };
    }
  }
  const translateToLang = String(raw.translate_to_lang ?? raw.translateToLang ?? '').trim() || undefined;
  const isEmojify = Boolean(raw.emojify ?? raw.isEmojify) ? (true as const) : undefined;
  const shouldProofread = Boolean(raw.proofread ?? raw.shouldProofread) ? (true as const) : undefined;
  if (!tone && !translateToLang && !isEmojify && !shouldProofread) {
    return undefined;
  }
  return {
    ...(tone ? { tone } : {}),
    ...(translateToLang ? { translateToLang } : {}),
    ...(isEmojify ? { isEmojify } : {}),
    ...(shouldProofread ? { shouldProofread } : {}),
  };
}

const FULL_GROUP_ADMIN_RIGHTS: ApiChatAdminRights = {
  changeInfo: true,
  postMessages: true,
  editMessages: true,
  deleteMessages: true,
  banUsers: true,
  inviteUsers: true,
  pinMessages: true,
  addAdmins: true,
  manageTopics: true,
  manageCall: true,
  manageRanks: true,
  manageWelcomeMessages: true,
};

const DEFAULT_DELEGATED_ADMIN_RIGHTS: ApiChatAdminRights = {
  changeInfo: true,
  postMessages: true,
  editMessages: true,
  deleteMessages: true,
  banUsers: true,
  inviteUsers: true,
  pinMessages: true,
  manageTopics: true,
  manageCall: true,
  manageRanks: true,
  manageWelcomeMessages: true,
};

export function mapGoGroupToApiChat(
  g: GoGroup,
  currentUid?: string,
  currentUserRole?: string,
): { chat: ApiChat; fullInfo: ApiChatFullInfo } {
  const tgId = goGroupIdToTgId(g.group_id);
  const myRole = String(g.my_role || '').trim().toLowerCase();
  const isOwner = Boolean(currentUid && g.owner_uid === currentUid) || myRole === 'owner';
  const isSystemAdmin = currentUserRole === 'admin' || currentUserRole === 'super_admin';
  const parsedMyAdminRights = parseServerAdminRights(g.my_admin_rights ?? g.my_admin_rights_json);
  const isGroupAdmin = myRole === 'admin' || myRole === 'owner' || Boolean(parsedMyAdminRights);
  const isAdmin = isOwner || isSystemAdmin || isGroupAdmin;
  const adminRights: ApiChatAdminRights | undefined = (isOwner || isSystemAdmin)
    ? { ...FULL_GROUP_ADMIN_RIGHTS }
    : (isGroupAdmin ? (parsedMyAdminRights || { ...DEFAULT_DELEGATED_ADMIN_RIGHTS }) : undefined);
  const kind = g.kind || 'group';
  const isChannel = kind === 'channel';
  const isForum = kind === 'forum';
  const videoAvatarUrl = resolveVideoAvatarUrl(g.avatar_video_url, g.video_file_id, g.avatar_url);
  const avatarPhotoId = resolveAvatarPhotoId(
    'gav',
    tgId,
    g.avatar_photo_id,
    g.avatar_url || videoAvatarUrl,
    videoAvatarUrl,
  );
  if (avatarPhotoId && (g.avatar_url || videoAvatarUrl)) {
    registerAvatarUrls(tgId, avatarPhotoId, g.avatar_url, videoAvatarUrl);
  }
  const groupVideoStartTs = g.video_start_ts ?? g.avatar_video_start_ts;
  const profilePhoto = buildAvatarApiPhoto(avatarPhotoId, videoAvatarUrl, groupVideoStartTs);
  const groupColorIdx = Math.abs(Number(tgId.slice(-6))) % 7;

  const uidLen = Array.isArray(g.member_uids) ? g.member_uids.length : 0;
  const membersCount = (typeof g.member_count === 'number' && g.member_count > 0)
    ? g.member_count
    : (uidLen > 0 ? uidLen : 1);
  const pubUser = (g.public_username || '').trim();
  const creationDateSec = isoToUnixSec(g.created_at, 0);
  const parsedDefaultBannedRights = parseServerBannedRights(
    g.default_banned_rights ?? g.default_banned_rights_json,
    g.is_muted_all,
  );
  // ChatBannedRights.editRank is inverted: true = restricted, undefined = allowed (allow_member_edit_rank=true)
  let defaultBannedRights = parsedDefaultBannedRights;
  if (g.allow_member_edit_rank === false) {
    defaultBannedRights = { ...(defaultBannedRights || {}), editRank: true };
  } else if (g.allow_member_edit_rank === true && defaultBannedRights?.editRank) {
    const rest = { ...defaultBannedRights };
    delete rest.editRank;
    defaultBannedRights = Object.keys(rest).length > 0 ? rest : undefined;
  }
  const currentUserBannedRights = !isAdmin
    ? parseServerBannedRights(
      g.my_banned_rights ?? g.my_banned_rights_json,
      g.my_is_muted,
      g.my_banned_until,
    )
    : undefined;
  const chat: ApiChat = {
    id: tgId,
    type: isChannel ? 'chatTypeChannel' : 'chatTypeSuperGroup',
    title: g.name || '未命名群组',
    accessHash: tgId,
    avatarPhotoId,
    color: { type: 'regular', color: groupColorIdx },
    membersCount,
    creationDate: creationDateSec > 0 ? creationDateSec : undefined,
    isForum: isForum || undefined,
    isForumAsMessages: g.view_forum_as_messages || undefined,
    isJoinToSend: g.join_to_send || undefined,
    isProtected: g.protect_content || undefined,
    isListed: true,
    isOwner: isOwner || undefined,
    adminRights,
    defaultBannedRights,
    currentUserBannedRights,
    usernames: pubUser ? [{ username: pubUser, isActive: true, isEditable: isAdmin }] : undefined,
    hasUsername: Boolean(pubUser),
  };

  const allowViewMembers = fdbFeatureFlags.isAllowed('allow_view_group_members');
  const allowMemberTags = fdbFeatureFlags.isAllowed('allow_member_tags');
  const members: ApiChatMember[] | undefined = allowViewMembers
    ? (g.member_uids || []).map((uid) => ({
      userId: goUserIdToTgId(uid),
      isOwner: uid === g.owner_uid ? true : undefined,
      isAdmin: uid === g.owner_uid ? true : undefined,
      rank: allowMemberTags ? g.member_titles?.[uid] : undefined,
    }))
    : undefined;

  const fullInfo: ApiChatFullInfo = {
    about: [g.description, g.announcement ? `公告：${g.announcement}` : ''].filter(Boolean).join('\n'),
    hasPinnedStories: false,
    ...(profilePhoto ? { profilePhoto } : {}),
    members,
    canViewMembers: allowViewMembers && (!g.participants_hidden || isAdmin),
    areParticipantsHidden: (!allowViewMembers || g.participants_hidden) || undefined,
    isPreHistoryHidden: g.pre_history_hidden || undefined,
    linkedChatId: g.linked_discussion_group_id ? goGroupIdToTgId(g.linked_discussion_group_id) : undefined,
    canViewStatistics: isAdmin ? true : undefined,
    statisticsDcId: 1,
    inviteLink: g.invite_slug
      ? `${(typeof window !== 'undefined' && /^https?:\/\//i.test(window.location?.origin || '') ? window.location.origin.replace(/\/+$/, '') : 'https://aiwl2027.com')}/join/${g.invite_slug}`
      : undefined,
    slowMode: g.slow_mode_sec ? { seconds: g.slow_mode_sec } : undefined,
    enabledReactions: parseEnabledReactions(g.enabled_reactions_json),
  };

  return { chat, fullInfo };
}

export function mapGoTopicToApiTopicWithState(
  groupId: string,
  t: GoForumTopic,
  lastMsgId?: number,
): ApiTopicWithState {
  const tgTopicId = goTopicIdToTgId(groupId, t.topic_id);
  const colorInt = t.icon_color
    ? parseInt(t.icon_color.replace('#', ''), 16) || 0x6FB9F0
    : 0x6FB9F0;
  return {
    topic: {
      id: tgTopicId,
      title: t.title || '综合讨论',
      iconColor: colorInt,
      isPinned: t.is_pinned || undefined,
      isClosed: t.is_closed || undefined,
      isOwner: false,
      date: isoToUnixSec(t.created_at),
      fromId: t.creator_uid ? goUserIdToTgId(t.creator_uid) : '',
      notifySettings: {
        shouldShowPreviews: true,
      },
    },
    readState: {
      unreadCount: 0,
      unreadMentionsCount: 0,
      unreadReactionsCount: 0,
    },
    lastMessageId: lastMsgId || tgTopicId,
  };
}

export function mapGoPollToApiPoll(
  p: GoPoll,
  currentUid?: string,
): { summary: ApiPoll; results: ApiPollResults } {
  const uniqueVoters = new Set<string>();
  let fallbackSum = 0;
  const resultByOption: NonNullable<ApiPollResults['resultByOption']> = {};

  const correctSet = new Set<string>();
  const rawCorrectAnswers = (p as any).correct_answers ?? (p as any).correctAnswers;
  if (Array.isArray(rawCorrectAnswers)) {
    rawCorrectAnswers.forEach((v: unknown) => {
      if (v !== undefined && v !== null && String(v).trim() !== '') {
        correctSet.add(String(v).trim());
      }
    });
  }
  const rawCorrectOpt = (p as any).correct_option ?? (p as any).correctOption;
  if (typeof rawCorrectOpt === 'number' && Number.isFinite(rawCorrectOpt) && rawCorrectOpt >= 0) {
    correctSet.add(String(rawCorrectOpt));
  }

  let optionMetaMap: Record<string, any> = {};
  if (p.option_meta && typeof p.option_meta === 'object') {
    optionMetaMap = p.option_meta;
  } else if (typeof p.option_meta_json === 'string' && p.option_meta_json.trim()) {
    try {
      const parsed = JSON.parse(p.option_meta_json);
      if (parsed && typeof parsed === 'object') optionMetaMap = parsed;
    } catch {
      // ignore malformed option_meta_json
    }
  }

  const myVotesSet = new Set<number>(
    Array.isArray((p as any).my_votes)
      ? (p as any).my_votes.map((v: unknown) => Number(v)).filter((n: number) => Number.isFinite(n))
      : [],
  );

  const answers = (p.options || []).slice(0, 12).map((opt) => {
    const key = String(opt.index);
    const voters = opt.voter_uids || [];
    voters.forEach((uid) => {
      if (uid) uniqueVoters.add(uid);
    });
    const count = Math.max(opt.vote_count || 0, voters.length);
    fallbackSum += count;
    const isChosen = Boolean(
      (opt as any).is_chosen
      || myVotesSet.has(Number(opt.index))
      || (currentUid && voters.includes(currentUid)),
    );
    const isCorrect = correctSet.has(key);
    resultByOption[key] = {
      option: key,
      votersCount: count,
      isChosen: isChosen ? true : undefined,
      isCorrect: isCorrect ? true : undefined,
    };
    const meta = opt.meta || optionMetaMap[key] || {};
    let rawOptEntities: any[] | undefined = Array.isArray(meta.entities)
      ? meta.entities
      : (Array.isArray(opt.entities) ? opt.entities : undefined);
    if (!rawOptEntities) {
      const rawEntitiesJson = opt.entities_json ?? meta.entities_json;
      if (typeof rawEntitiesJson === 'string' && rawEntitiesJson.trim()) {
        try {
          const parsed = JSON.parse(rawEntitiesJson);
          if (Array.isArray(parsed)) {
            rawOptEntities = parsed;
          }
        } catch {
          // ignore malformed poll option entities_json
        }
      }
    }
    const optEntities = serverEntitiesToApiEntities(rawOptEntities);
    const addedByUid = String(opt.added_by || meta.added_by || '').trim();
    const rawOptDate = parseServerUnixTimestamp(
      (opt as any).added_at ?? opt.date ?? meta.added_at ?? meta.date,
      0,
    );
    return {
      option: key,
      text: optEntities ? { text: opt.text || '', entities: optEntities } : { text: opt.text || '' },
      ...(addedByUid ? { addedByPeerId: goUserIdToTgId(addedByUid) } : {}),
      ...(rawOptDate > 0 ? { date: rawOptDate } : {}),
    };
  });

  const allowPollExtensions = fdbFeatureFlags.isAllowed('allow_poll_extensions');
  const isClosed = Boolean((p as any).is_closed ?? p.closed);
  const isAnonymous = Boolean((p as any).is_anonymous ?? p.anonymous);
  const isMultiple = Boolean((p as any).allow_multiple ?? p.multi_select);
  const isQuiz = Boolean((p as any).is_quiz ?? (p as any).quiz ?? correctSet.size > 0);
  const canAddAnswers = allowPollExtensions && Boolean(p.open_answers ?? (p as any).openAnswers);
  const isRevoteDisabled = allowPollExtensions && Boolean(p.revoting_disabled ?? (p as any).revotingDisabled);
  const shouldShuffleAnswers = allowPollExtensions && Boolean(p.shuffle_answers ?? (p as any).shuffleAnswers);
  const shouldHideResultsUntilClose = allowPollExtensions
    && Boolean(p.hide_results_until_close ?? (p as any).hideResultsUntilClose);
  const rawClosePeriod = Number((p as any).close_period ?? (p as any).closePeriod ?? 0);
  const closePeriod = Number.isFinite(rawClosePeriod) && rawClosePeriod > 0 ? Math.round(rawClosePeriod) : undefined;
  const parsedCloseDate = parseServerUnixTimestamp(
    (p as any).close_date ?? (p as any).closeDate ?? (p as any).close_at,
    0,
  );
  const closeDate = parsedCloseDate > 0 ? parsedCloseDate : undefined;
  const rawSolution = (p as any).solution;
  const solution = typeof rawSolution === 'string' && rawSolution.trim() ? rawSolution.trim() : undefined;

  const serverTotalVoters = Number((p as any).total_voters ?? (p as any).totalVoters);
  const totalVoters = Number.isFinite(serverTotalVoters) && serverTotalVoters >= 0
    ? Math.floor(serverTotalVoters)
    : (uniqueVoters.size > 0 ? uniqueVoters.size : fallbackSum);
  const recentVoterIds = !isAnonymous && uniqueVoters.size > 0
    ? Array.from(uniqueVoters).slice(0, 3).map((uid) => goUserIdToTgId(uid))
    : undefined;
  const isCreator = Boolean(currentUid && p.creator_uid && p.creator_uid === currentUid);

  return {
    summary: {
      id: p.poll_id,
      hash: '0',
      question: { text: p.question || '' },
      answers,
      isClosed: isClosed ? true : undefined,
      isPublic: isAnonymous ? undefined : true,
      isMultipleChoice: isMultiple ? true : undefined,
      isQuiz: isQuiz ? true : undefined,
      canAddAnswers: canAddAnswers ? true : undefined,
      isRevoteDisabled: isRevoteDisabled ? true : undefined,
      shouldShuffleAnswers: shouldShuffleAnswers ? true : undefined,
      shouldHideResultsUntilClose: shouldHideResultsUntilClose ? true : undefined,
      isCreator: isCreator || undefined,
      ...(closePeriod ? { closePeriod } : {}),
      ...(closeDate ? { closeDate } : {}),
    },
    results: {
      totalVoters,
      recentVoterIds,
      resultByOption,
      ...(solution ? { solution } : {}),
    },
  };
}

export function mapGoSessionToApiSession(
  s: GoUserSession,
  currentSessionId?: string,
): ApiSession {
  const isCurrent = Boolean(currentSessionId && s.session_id === currentSessionId);
  return {
    hash: isCurrent ? '0' : s.session_id,
    isCurrent,
    isOfficialApp: true,
    isPasswordPending: false,
    isUnconfirmed: Boolean(s.unconfirmed) || undefined,
    deviceModel: s.device_name || '发电报客户端',
    platform: s.platform || 'Web',
    systemVersion: s.platform || 'Desktop',
    appName: '发电报',
    appVersion: FDB_CLIENT_VERSION,
    dateCreated: isoToUnixSec(s.created_at),
    dateActive: isoToUnixSec(s.last_active_at),
    ip: '安全加密连接',
    country: '',
    region: '',
    areCallsEnabled: s.calls_enabled ?? true,
    areSecretChatsEnabled: s.secret_chats_enabled ?? false,
  };
}

export function mapGoTodoToApiMediaTodo(t: any): ApiMediaTodo {
  const items = Array.isArray(t?.items) ? t.items : [];
  const completions: NonNullable<ApiMediaTodo['completions']> = [];
  const apiItems = items.map((it: any, idx: number) => {
    const id = Number(it.item_id || it.id || idx + 1);
    if (it.completed || it.completed_by) {
      completions.push({
        itemId: id,
        completedBy: it.completed_by ? goUserIdToTgId(it.completed_by) : '',
        completedAt: isoToUnixSec(it.completed_at),
      });
    }
    return {
      id,
      title: { text: String(it.title || '') },
    };
  });
  return {
    mediaType: 'todo',
    todo: {
      title: { text: String(t?.title || '待办清单') },
      items: apiItems,
      othersCanAppend: Boolean(t?.others_can_append),
      othersCanComplete: Boolean(t?.others_can_complete),
    },
    completions,
  };
}

const storyGoToNum = new Map<string, number>();
const storyNumToGo = new Map<number, string>();
let storyNumSeq = 10000;

export function goStoryIdToNum(storyId: string, preferredIntId?: number): number {
  const pref = Number(preferredIntId || 0);
  if (Number.isSafeInteger(pref) && pref > 0) {
    const prevNum = storyGoToNum.get(storyId);
    if (prevNum && prevNum !== pref) {
      storyNumToGo.delete(prevNum);
    }
    storyGoToNum.set(storyId, pref);
    storyNumToGo.set(pref, storyId);
    return pref;
  }
  const existing = storyGoToNum.get(storyId);
  if (existing) return existing;
  while (storyNumToGo.has(storyNumSeq + 1)) {
    storyNumSeq += 1;
  }
  storyNumSeq += 1;
  storyGoToNum.set(storyId, storyNumSeq);
  storyNumToGo.set(storyNumSeq, storyId);
  return storyNumSeq;
}

export function numStoryIdToGo(numId: number): string | undefined {
  return storyNumToGo.get(numId);
}

export function mapGoStoryToApiStory(st: any, currentUid?: string): ApiStory {
  const peerId = goUserIdToTgId(String(st.user_uid || ''));
  const rawStoryId = String(st.story_id || st.id || `st_${Date.now()}`);
  const preferredIntId = Number(st.story_int_id || 0);
  const numId = goStoryIdToNum(rawStoryId, preferredIntId > 0 ? preferredIntId : undefined);
  const isOut = Boolean(currentUid && st.user_uid === currentUid);
  const nowSec = Math.floor(Date.now() / 1000);
  const date = isoToUnixSec(st.created_at, nowSec);
  const expireDate = st.expires_at ? isoToUnixSec(st.expires_at, date + 86400) : (date + 86400);
  const mediaUrl = resolveMediaUrl(st.media_url || '');
  const posterRaw = st.poster_url || st.thumb_url || '';
  const posterUrl = posterRaw ? resolveMediaUrl(posterRaw) : '';
  const photoThumbUrl = posterUrl || mediaUrl;
  const mediaVer = String(st.media_file_id || extractAvatarVersionToken(mediaUrl) || '')
    .replace(/[^a-zA-Z0-9_-]/g, '')
    .slice(0, 24);
  const content: MediaContent = {};

  if (st.media_type === 'video' && mediaUrl) {
    const vidId = mediaVer ? `fdbstvid_${numId}_${mediaVer}` : `fdbstvid_${numId}`;
    const durationMs = Number(st.duration_ms || 0);
    const durationSec = durationMs > 0 ? Math.max(1, Math.round(durationMs / 1000)) : 15;
    const width = Number(st.width || 0) || 720;
    const height = Number(st.height || 0) || 1280;
    registerMediaUrl(`document${vidId}`, mediaUrl, 'video/mp4');
    if (posterUrl) {
      registerMediaUrl(`document${vidId}?size=m`, posterUrl, 'image/jpeg');
      registerMediaUrl(`document${vidId}?size=x`, posterUrl, 'image/jpeg');
    }
    registerDirectStreamUrl(`document${vidId}`, mediaUrl);
    content.video = {
      mediaType: 'video',
      id: vidId,
      mimeType: 'video/mp4',
      duration: durationSec,
      fileName: `story_${numId}.mp4`,
      width,
      height,
      size: Number(st.size_bytes || 0) || 512000,
      supportsStreaming: true,
    };
  } else if (mediaUrl) {
    const photoId = mediaVer ? `fdbstph_${numId}_${mediaVer}` : `fdbstph_${numId}`;
    const width = Number(st.width || 0) || 1080;
    const height = Number(st.height || 0) || 1920;
    registerMediaUrl(`photo${photoId}`, mediaUrl, 'image/jpeg');
    registerMediaUrl(`photo${photoId}?size=x`, mediaUrl, 'image/jpeg');
    registerMediaUrl(`photo${photoId}?size=m`, photoThumbUrl, 'image/jpeg');
    registerMediaUrl(`photo${photoId}?size=s`, photoThumbUrl, 'image/jpeg');
    registerDirectStreamUrl(`photo${photoId}`, mediaUrl);
    content.photo = {
      mediaType: 'photo',
      id: photoId,
      date,
      sizes: [
        { type: 'm', width: Math.min(480, width), height: Math.min(854, height) },
        { type: 'x', width, height },
      ],
    };
  }
  if (st.caption) {
    let entities: ApiMessageEntity[] | undefined;
    if (typeof st.entities_json === 'string' && st.entities_json.trim()) {
      try {
        const parsed = JSON.parse(st.entities_json);
        entities = serverEntitiesToApiEntities(parsed);
      } catch {
        // ignore invalid entities json
      }
    } else if (Array.isArray(st.entities)) {
      entities = serverEntitiesToApiEntities(st.entities);
    }
    content.text = entities?.length ? { text: String(st.caption), entities } : { text: String(st.caption) };
  }

  const allowUserIds = Array.isArray(st.allow_user_ids)
    ? st.allow_user_ids.map((u: any) => goUserIdToTgId(String(u))).filter(Boolean)
    : [];
  const blockUserIds = Array.isArray(st.block_user_ids)
    ? st.block_user_ids.map((u: any) => goUserIdToTgId(String(u))).filter(Boolean)
    : [];
  const privacyRaw = String(st.privacy || 'everybody');
  const visibilityMode = privacyRaw === 'contacts'
    ? 'contacts'
    : privacyRaw === 'close_friends'
      ? 'closeFriends'
      : privacyRaw === 'selected'
        ? 'nobody'
        : 'everybody';

  const recentViewerIds = Array.isArray(st.recent_viewers)
    ? st.recent_viewers
      .map((rv: any) => {
        const uid = typeof rv === 'string' ? rv : String(rv?.uid || rv?.viewer_uid || '');
        return uid ? goUserIdToTgId(uid) : '';
      })
      .filter(Boolean)
    : undefined;

  const repostFromUid = String(st.repost_from_uid || st.fwd_from_uid || '').trim();
  const repostStoryStr = String(st.repost_story_id || st.fwd_from_story_id || '').trim();
  const repostFromName = String(st.repost_from_name || st.fwd_from_name || '').trim();
  const forwardInfo = (repostFromUid || repostStoryStr || repostFromName)
    ? {
      ...(repostFromUid ? { fromPeerId: goUserIdToTgId(repostFromUid) } : {}),
      ...(repostFromName ? { fromName: repostFromName } : {}),
      ...(repostStoryStr ? { storyId: goStoryIdToNum(repostStoryStr) } : {}),
    }
    : undefined;

  return {
    '@type': 'story',
    id: numId,
    peerId,
    date,
    expireDate,
    content,
    ...(forwardInfo ? { forwardInfo } : {}),
    isOut: isOut ? true : undefined,
    isInProfile: Boolean(st.is_pinned),
    isEdited: Boolean(st.is_edited) || undefined,
    noForwards: Boolean(st.noforwards) || undefined,
    isPublic: privacyRaw === 'everybody' || !st.privacy,
    isForContacts: privacyRaw === 'contacts' || undefined,
    isForCloseFriends: privacyRaw === 'close_friends' || undefined,
    isForSelectedContacts: privacyRaw === 'selected' || undefined,
    visibility: {
      visibility: visibilityMode,
      allowUserIds,
      allowChatIds: [],
      blockUserIds,
      blockChatIds: [],
      botsPrivacy: 'none',
    },
    sentReaction: st.my_reaction ? { type: 'emoji', emoticon: String(st.my_reaction) } : undefined,
    views: {
      hasViewers: isOut ? true : undefined,
      viewsCount: Number(st.views_count || 0),
      reactionsCount: Number(st.reactions_count || 0),
      forwardsCount: 0,
      ...(recentViewerIds?.length ? { recentViewerIds } : {}),
    },
  };
}

export function mapGoGroupCallToApiGroupCall(gc: any, currentUid?: string): ApiGroupCall {
  const callId = String(gc.call_id || gc.id || '');
  const chatId = gc.group_id ? goGroupIdToTgId(gc.group_id) : undefined;
  const participants: Record<string, GroupCallParticipant> = {};
  const list = Array.isArray(gc.participants) ? gc.participants : [];
  list.forEach((p: any, idx: number) => {
    const rawUid = String(p?.uid || p?.user_uid || '').trim();
    if (!rawUid) return;
    const tgUid = goUserIdToTgId(rawUid);
    const isSelf = Boolean(currentUid && rawUid === currentUid);
    const sourceNum = (typeof p?.source === 'number' && p.source > 0)
      ? p.source
      : (Math.abs(Number(tgUid.slice(-6))) + idx + 100);
    const raiseHandRating = p?.raise_hand_rating
      ? String(p.raise_hand_rating)
      : (p?.is_hand_raised ? String(Date.now()) : undefined);
    participants[tgUid] = {
      id: tgUid,
      isSelf,
      isUser: true,
      isMuted: Boolean(p?.is_muted),
      canSelfUnmute: p?.can_self_unmute !== undefined ? Boolean(p.can_self_unmute) : true,
      isVideoJoined: Boolean(p?.is_video_on),
      raiseHandRating,
      ...(typeof p?.volume === 'number' && p.volume > 0 ? { volume: p.volume } : {}),
      source: sourceNum,
      date: new Date(p?.joined_at || Date.now()),
    };
  });
  const mappedCount = Object.keys(participants).length;

  return {
    id: callId,
    accessHash: callId,
    chatId,
    title: gc.title || '群组语音通话',
    isLoaded: true,
    joinMuted: gc.join_muted ? true : undefined,
    canStartVideo: true,
    canChangeJoinMuted: true,
    participantsCount: mappedCount || Number(gc.participant_count || 0),
    participants,
    version: (typeof gc.version === 'number' && gc.version > 0) ? gc.version : 1,
    connectionState: gc.is_active === false ? 'discarded' : 'connected',
  };
}

export function parseGoReactionKey(rawKey: string): ApiReaction | undefined {
  const trimmed = String(rawKey || '').trim();
  if (!trimmed) return undefined;
  const customMatch = trimmed.match(/^(?:ce|custom):(.*)$/i);
  if (customMatch) {
    const docId = customMatch[1].trim();
    if (!docId) return undefined;
    return { type: 'custom', documentId: docId };
  }
  return { type: 'emoji', emoticon: trimmed };
}

export function serializeApiReactionToGoKey(reaction: any): string {
  if (!reaction || typeof reaction !== 'object') return '';
  if (reaction.type === 'custom') {
    const docId = String(reaction.documentId || '').trim();
    return docId ? `ce:${docId}` : '';
  }
  if (reaction.type === 'emoji') {
    return String(reaction.emoticon || '').trim();
  }
  return '';
}

let defaultQuickReactionKey = '👍';

export function getDefaultQuickReactionKey(): string {
  return defaultQuickReactionKey;
}

export function setDefaultQuickReactionKey(rawKey?: string): void {
  const trimmed = String(rawKey || '').trim();
  if (trimmed) {
    defaultQuickReactionKey = trimmed;
  }
}

export function mapGoReactionsToApiReactions(
  raw: Record<string, string[]> | undefined,
  currentUid?: string,
  addedDate = Math.floor(Date.now() / 1000),
): ApiReactions | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const grouped = new Map<string, { reaction: ApiReaction; uids: Set<string> }>();

  for (const [rawKey, rawUids] of Object.entries(raw)) {
    const key = String(rawKey || '').trim();
    if (!key || !Array.isArray(rawUids)) continue;
    const reaction = parseGoReactionKey(key);
    if (!reaction) continue;
    const trimmedUids = rawUids.map((u) => String(u || '').trim()).filter(Boolean);
    if (trimmedUids.length === 0) continue;
    const canonicalKey = reaction.type === 'custom'
      ? `ce:${reaction.documentId}`
      : `emoji:${reaction.emoticon}`;
    let entry = grouped.get(canonicalKey);
    if (!entry) {
      entry = { reaction, uids: new Set<string>() };
      grouped.set(canonicalKey, entry);
    }
    for (const uid of trimmedUids) {
      entry.uids.add(uid);
    }
  }

  const results: ApiReactionCount[] = [];
  const recentReactions: ApiPeerReaction[] = [];
  let chosenIdx = 0;

  for (const { reaction, uids: uidSet } of grouped.values()) {
    const uids = Array.from(uidSet);
    if (uids.length === 0) continue;
    const isChosen = Boolean(currentUid && uidSet.has(currentUid));
    results.push({
      reaction,
      count: uids.length,
      ...(isChosen ? { chosenOrder: chosenIdx++ } : {}),
    });
    for (const uid of uids.slice(0, 3)) {
      if (recentReactions.length >= 10) break;
      recentReactions.push({
        peerId: goUserIdToTgId(uid),
        reaction,
        addedDate,
        ...(uid === currentUid ? { isOwn: true } : {}),
      });
    }
  }

  if (results.length === 0) return undefined;
  return {
    canSeeList: true,
    results,
    ...(recentReactions.length > 0 ? { recentReactions } : {}),
  };
}

function inferAudioMimeType(fileNameOrPath: string, rawMime: string): string {
  const lowerMime = String(rawMime || '').toLowerCase();
  if (lowerMime.startsWith('audio/')) return rawMime;
  const lower = String(fileNameOrPath || '').split('?')[0].toLowerCase();
  if (lower.endsWith('.mp3')) return 'audio/mpeg';
  if (lower.endsWith('.m4a') || lower.endsWith('.mp4')) return 'audio/mp4';
  if (lower.endsWith('.flac')) return 'audio/flac';
  if (lower.endsWith('.wav')) return 'audio/wav';
  if (lower.endsWith('.aac')) return 'audio/aac';
  if (lower.endsWith('.opus')) return 'audio/opus';
  if (lower.endsWith('.ogg')) return 'audio/ogg';
  return 'audio/mpeg';
}

function normalizePhoneCallDiscardReason(raw: unknown): ApiPhoneCallDiscardReason | undefined {
  const s = String(raw || '').trim().toLowerCase();
  if (!s) return undefined;
  if (s === 'missed' || s === 'timeout' || s === 'no_answer') return 'missed';
  if (s === 'busy' || s === 'declined' || s === 'rejected' || s === 'canceled' || s === 'cancelled') return 'busy';
  if (s === 'disconnect' || s === 'disconnected' || s === 'failed' || s === 'error') return 'disconnect';
  if (s === 'hangup' || s === 'ended' || s === 'completed' || s === 'normal') return 'hangup';
  return undefined;
}

function parseLocationPayload(payload: Record<string, any>, msgType: number): ApiLocation | undefined {
  const rawLoc = (payload.location && typeof payload.location === 'object' ? payload.location : undefined)
    || (payload.geo && typeof payload.geo === 'object' ? payload.geo : undefined);
  const kindLower = String(payload.kind || payload.media_type || '').toLowerCase();
  const hasTopCoords = typeof payload.lat === 'number' && typeof (payload.long ?? payload.lng ?? payload.longitude) === 'number';
  const hasTopLatLong = typeof payload.latitude === 'number' && typeof (payload.longitude ?? payload.lng ?? payload.long) === 'number';
  if (!rawLoc && !hasTopCoords && !hasTopLatLong && kindLower !== 'location' && msgType !== 14) {
    return undefined;
  }
  const src = rawLoc || payload;
  const lat = Number(src.lat ?? src.latitude);
  const long = Number(src.long ?? src.lng ?? src.longitude);
  if (!Number.isFinite(lat) || !Number.isFinite(long)) return undefined;
  const accuracyRaw = Number(src.accuracy_radius ?? src.accuracyRadius);
  const geo = {
    lat,
    long,
    accessHash: String(src.access_hash ?? src.accessHash ?? '0'),
    ...(Number.isFinite(accuracyRaw) && accuracyRaw > 0 ? { accuracyRadius: Math.round(accuracyRaw) } : {}),
  };
  const periodRaw = Number(src.period ?? src.live_period ?? payload.period ?? 0);
  if (Number.isFinite(periodRaw) && periodRaw > 0) {
    const headingRaw = Number(src.heading ?? payload.heading);
    return {
      mediaType: 'geoLive',
      geo,
      period: Math.round(periodRaw),
      ...(Number.isFinite(headingRaw) && headingRaw >= 0 ? { heading: Math.round(headingRaw) } : {}),
    };
  }
  const title = String(src.title ?? payload.venue_title ?? '').trim();
  const address = String(src.address ?? payload.venue_address ?? '').trim();
  if (title || address) {
    return {
      mediaType: 'venue',
      geo,
      title: title || address,
      address: address || title,
      provider: String(src.provider ?? ''),
      venueId: String(src.venue_id ?? src.venueId ?? ''),
      venueType: String(src.venue_type ?? src.venueType ?? ''),
    };
  }
  return {
    mediaType: 'geo',
    geo,
  };
}

function parseContactPayload(payload: Record<string, any>, msgType: number): ApiContact | undefined {
  const rawContact = payload.contact && typeof payload.contact === 'object' ? payload.contact : undefined;
  const kindLower = String(payload.kind || payload.media_type || '').toLowerCase();
  if (!rawContact && kindLower !== 'contact' && msgType !== 15) {
    return undefined;
  }
  const src = rawContact || payload;
  const firstName = String(src.first_name ?? src.firstName ?? src.name ?? '').trim();
  const lastName = String(src.last_name ?? src.lastName ?? '').trim();
  const phoneNumber = String(src.phone_number ?? src.phoneNumber ?? src.phone ?? '').trim();
  if (!firstName && !lastName && !phoneNumber) return undefined;
  const rawUid = String(src.user_uid ?? src.uid ?? '').trim();
  const rawUserId = String(src.user_id ?? src.userId ?? '').trim();
  let userId = '0';
  if (rawUid) {
    userId = goUserIdToTgId(rawUid);
  } else if (rawUserId && rawUserId !== '0') {
    userId = /^-?\d+$/.test(rawUserId) ? rawUserId : goUserIdToTgId(rawUserId);
  }
  return {
    mediaType: 'contact',
    firstName: firstName || phoneNumber || '联系人',
    lastName,
    phoneNumber,
    userId,
  };
}

export function mapGoAuditMessageToApiMessage(
  msg: GoAuditMessage,
  tgChatId: string,
  currentUid?: string,
  groupId?: string,
  hasLinkedDiscussion?: boolean,
): ApiMessage {
  let payload: Record<string, any> = {};
  try {
    payload = JSON.parse(msg.payload_json || '{}') || {};
  } catch {
    payload = { text: msg.payload_json || '' };
  }

  const rawServerTgId = Number(msg.tg_msg_id || payload.tg_msg_id || 0);
  const serverTgMsgId = Number.isSafeInteger(rawServerTgId) && rawServerTgId > 0 ? rawServerTgId : undefined;
  const tgMsgId = goMsgIdToTgNum(tgChatId, msg.message_id, msg.created_at || payload.sent_at, serverTgMsgId);
  const senderTgId = msg.from_uid ? goUserIdToTgId(msg.from_uid) : undefined;
  const isOutgoing = Boolean(currentUid && msg.from_uid === currentUid);
  const nowSec = Math.floor(Date.now() / 1000);
  const date = isoToUnixSec(msg.created_at || payload.sent_at, nowSec);
  const msgType = Number(payload.type || msg.msg_type || 1);

  const content: MediaContent = {};
  let rawText = typeof payload.text === 'string' ? payload.text : '';

  // Anti-Recall Retained Banner: visibly mark recalled-but-preserved messages inside the official bubble
  if (msg.is_recalled && !payload.redacted) {
    const marker = '🛡️ [对方已尝试撤回 · 发电报防撤回已保留]';
    rawText = rawText ? `${rawText}\n\n${marker}` : marker;
  }

  const mediaFileId = String(payload.file_id || payload.media_id || '').trim();
  const apiMediaBase = mediaFileId ? `/api/v1/media/${encodeURIComponent(mediaFileId)}` : '';
  const explicitOriginFallback = String(payload.fallback_url || payload.origin_url || payload.signed_url || '').trim();
  const origFallbackUrl = (explicitOriginFallback && !isOssMediaPath(explicitOriginFallback))
    ? explicitOriginFallback
    : (apiMediaBase ? `${apiMediaBase}/orig` : undefined);
  const previewFallbackUrl = apiMediaBase ? `${apiMediaBase}/m` : origFallbackUrl;
  const displayFallbackUrl = apiMediaBase ? `${apiMediaBase}/x` : origFallbackUrl;
  const posterFallbackUrl = apiMediaBase ? `${apiMediaBase}/poster` : origFallbackUrl;

  const mediaUrl = resolveMediaUrl(payload.url || mediaFileId, undefined, origFallbackUrl);
  const previewUrl = payload.preview_url
    ? resolveMediaUrl(payload.preview_url, undefined, previewFallbackUrl)
    : (payload.thumb_url ? resolveMediaUrl(payload.thumb_url, undefined, previewFallbackUrl) : mediaUrl);
  const displayUrl = payload.display_url
    ? resolveMediaUrl(payload.display_url, undefined, displayFallbackUrl)
    : mediaUrl;
  const posterUrl = payload.poster_url
    ? resolveMediaUrl(payload.poster_url, undefined, posterFallbackUrl)
    : (payload.thumb_url ? resolveMediaUrl(payload.thumb_url, undefined, posterFallbackUrl) : '');
  const thumbDataUri = typeof payload.thumb_data_uri === 'string' && payload.thumb_data_uri.startsWith('data:image/')
    ? payload.thumb_data_uri
    : undefined;
  const fileName = payload.file_name || payload.filename || 'file';
  const fileSize = Number(payload.size_bytes || payload.file_size || payload.size || 0);
  const mimeType = payload.mime_type || 'application/octet-stream';
  // Globally unique immutable media key per message (prevents cross-chat cache collisions when tgMsgId repeats!)
  const safeMediaKeyBase = String(payload.media_cache_key || msg.message_id || '').replace(/[^a-zA-Z0-9_-]/g, '');
  const uniqueMediaKey = safeMediaKeyBase || `${tgChatId.replace(/[^a-zA-Z0-9_-]/g, '_')}_${tgMsgId}`;

  const lowerMime = String(mimeType || '').toLowerCase();
  const lowerFileName = String(fileName || '').toLowerCase();
  const lowerMediaPath = String(mediaUrl || '').split('?')[0].toLowerCase();
  const isGifMessage = Boolean(
    (mediaUrl || mediaFileId) && (
      payload.is_animated === true
      || payload.is_gif === true
      || String(payload.kind || '').toLowerCase() === 'gif'
      || ((msgType === 9 || msgType === 3 || msgType === 2) && (
        lowerMime === 'image/gif'
        || lowerFileName.endsWith('.gif')
        || lowerMediaPath.endsWith('.gif')
      ))
    ),
  );

  const hasSpoiler = Boolean(payload.has_spoiler || payload.spoiler);
  const rawTtlSeconds = Number(payload.ttl_seconds || payload.media_ttl || 0);
  const mediaTtlSeconds = Number.isFinite(rawTtlSeconds) && rawTtlSeconds > 0 ? Math.round(rawTtlSeconds) : undefined;
  const isTtlRead = Boolean(payload.ttl_read);
  const isRoundVideo = Boolean(
    payload.is_round
    || String(payload.msg_type || '').toLowerCase() === 'video_note'
    || String(payload.kind || '').toLowerCase() === 'video_note',
  );

  const serviceActionName = String(payload.service_action || '').trim();
  const isKnownServiceAction = serviceActionName === 'change_creator'
    || serviceActionName === 'changeCreator'
    || serviceActionName === 'new_creator_pending'
    || serviceActionName === 'newCreatorPending'
    || serviceActionName === 'suggest_birthday'
    || serviceActionName === 'suggestBirthday';

  if (msgType === 13 || isKnownServiceAction) {
    // Standard centered group/channel/DM system notification
    const serviceAction = serviceActionName;
    if (serviceAction === 'channel_create') {
      content.action = {
        mediaType: 'action',
        type: 'channelCreate',
        title: String(payload.title || payload.name || ''),
      };
    } else if (serviceAction === 'chat_add_user') {
      const rawUids = (Array.isArray(payload.added_uids) && payload.added_uids.length > 0 ? payload.added_uids : undefined)
        || (Array.isArray(payload.member_uids) && payload.member_uids.length > 0 ? payload.member_uids : undefined)
        || (Array.isArray(payload.user_ids) ? payload.user_ids : []);
      const userIds = rawUids
        .map((uid: any) => String(uid || '').trim())
        .filter(Boolean)
        .map((uid: string) => goUserIdToTgId(uid));
      if (userIds.length > 0) {
        content.action = {
          mediaType: 'action',
          type: 'chatAddUser',
          userIds,
        };
      }
    } else if (serviceAction === 'screenshot_taken') {
      content.action = {
        mediaType: 'action',
        type: 'screenshotTaken',
      };
    } else if (serviceAction === 'change_creator' || serviceAction === 'changeCreator') {
      const newCreatorUid = String(
        payload.new_creator_uid || payload.new_owner_uid || payload.newCreatorUid || payload.newCreatorId || '',
      ).trim();
      if (newCreatorUid) {
        content.action = {
          mediaType: 'action',
          type: 'changeCreator',
          newCreatorId: goUserIdToTgId(newCreatorUid),
        };
      }
    } else if (serviceAction === 'new_creator_pending' || serviceAction === 'newCreatorPending') {
      const pendingUid = String(
        payload.new_creator_uid || payload.pending_creator_uid || payload.newCreatorUid || payload.newCreatorId || '',
      ).trim();
      if (pendingUid) {
        content.action = {
          mediaType: 'action',
          type: 'newCreatorPending',
          newCreatorId: goUserIdToTgId(pendingUid),
        };
      }
    } else if (serviceAction === 'suggest_birthday' || serviceAction === 'suggestBirthday') {
      const bday = payload.birthday || payload;
      const day = Number(bday?.day || 0);
      const month = Number(bday?.month || 0);
      const year = Number(bday?.year || 0);
      if (day >= 1 && day <= 31 && month >= 1 && month <= 12) {
        content.action = {
          mediaType: 'action',
          type: 'suggestBirthday',
          birthday: {
            day,
            month,
            ...(Number.isFinite(year) && year > 0 ? { year } : {}),
          },
        };
      }
    } else if (serviceAction === 'chat_edit_photo') {
      const rawAvatarUrl = String(payload.avatar_url || payload.url || '').trim();
      const rawFileId = String(payload.file_id || payload.media_id || '').trim();
      const rawVideoFileId = String(payload.video_file_id || '').trim();
      const rawVideoUrl = resolveVideoAvatarUrl(
        payload.avatar_video_url || payload.video_url,
        rawVideoFileId,
        payload.is_video
          ? (rawAvatarUrl || (rawFileId ? `/api/v1/media/${encodeURIComponent(rawFileId)}` : undefined))
          : rawAvatarUrl,
      ) || '';
      const rawCoverUrl = (rawAvatarUrl && !isVideoAvatarUrl(rawAvatarUrl))
        ? rawAvatarUrl
        : (rawFileId && rawFileId !== rawVideoFileId
          ? `/api/v1/media/${encodeURIComponent(rawFileId)}`
          : (rawVideoFileId
            ? `/api/v1/media/${encodeURIComponent(rawVideoFileId)}/poster`
            : rawAvatarUrl));
      const videoStartTs = Number(payload.video_start_ts ?? payload.avatar_video_start_ts ?? 0);
      const isVideo = Boolean(rawVideoUrl || payload.is_video || rawVideoFileId);
      const rawPhotoId = String(payload.photo_id || payload.avatar_photo_id || '').trim();
      const photoId = rawPhotoId
        || resolveAvatarPhotoId('gav', tgChatId, undefined, rawCoverUrl || rawVideoUrl, rawVideoUrl)
        || `gav_${uniqueMediaKey}`;
      let photo: ApiPhoto | undefined;
      if (photoId && (rawCoverUrl || rawVideoUrl)) {
        registerAvatarUrls(tgChatId, photoId, rawCoverUrl || undefined, rawVideoUrl || undefined, false);
        const w = Math.max(1, Number(payload.width || 640));
        const h = Math.max(1, Number(payload.height || 640));
        photo = {
          mediaType: 'photo',
          id: photoId,
          date,
          thumbnail: thumbDataUri ? { dataUri: thumbDataUri, width: 32, height: 32 } : undefined,
          sizes: [
            { type: 'm', width: 320, height: 320 },
            { type: 'x', width: w, height: h },
          ],
          ...(isVideo ? {
            isVideo: true,
            videoSizes: [{
              type: 'u',
              width: w,
              height: h,
              size: fileSize || 0,
              videoStartTs: Number.isFinite(videoStartTs) ? videoStartTs : 0,
            }],
          } : {}),
        };
      }
      content.action = {
        mediaType: 'action',
        type: 'chatEditPhoto',
        ...(photo ? { photo } : {}),
      };
    } else if (serviceAction === 'chat_delete_photo') {
      content.action = {
        mediaType: 'action',
        type: 'chatDeletePhoto',
      };
    }
  } else if (msgType === 10 || payload.call_event === true) {
    // Native clickable phone/video call history bubble (MessagePhoneCall)
    const rawDuration = Number(payload.call_duration ?? payload.duration ?? 0);
    const duration = Number.isFinite(rawDuration) && rawDuration > 0 ? Math.round(rawDuration) : undefined;
    const reason = normalizePhoneCallDiscardReason(payload.reason ?? payload.discard_reason ?? payload.call_status);
    content.action = {
      mediaType: 'action',
      type: 'phoneCall',
      callId: String(payload.call_id || msg.message_id || tgMsgId),
      ...(payload.is_video ? { isVideo: true as const } : {}),
      ...(reason ? { reason } : {}),
      ...(duration !== undefined ? { duration } : {}),
    };
  } else if (msgType === 12 || (payload.dice_emoticon && payload.dice_value !== undefined)) {
    // Native 3D animated Dice / Dart / Basketball / Football / Bowling / Slot Machine
    const emoticon = String(payload.dice_emoticon || payload.emoticon || payload.emoji || '🎲').trim() || '🎲';
    const rawDiceVal = Math.trunc(Number(payload.dice_value ?? payload.value ?? 1));
    const maxDiceVal = emoticon === '🎰' ? 64 : (emoticon === '🏀' || emoticon === '⚽' ? 5 : 6);
    const value = Number.isFinite(rawDiceVal) && rawDiceVal >= 1 ? Math.min(maxDiceVal, rawDiceVal) : 1;
    content.dice = {
      mediaType: 'dice',
      emoticon,
      value,
    };
  } else if (msgType === 11 && payload.todo) {
    // Collaborative TodoList (Checklist)
    content.todo = mapGoTodoToApiMediaTodo(payload.todo);
  } else if (msgType === 5 && (payload.poll?.poll_id || payload.poll?.question)) {
    // Native Interactive Poll (live poll_id or inline scheduled poll preview)
    content.pollId = String(payload.poll.poll_id || msg.message_id);
    // NEVER fall back to rawText ("[投票] " + question preview placeholder from server_v2.go:1640)
    const pollDesc = String(payload.poll?.description || payload.description || '').trim();
    if (pollDesc) {
      const descEntities = serverEntitiesToApiEntities(payload.entities);
      content.text = descEntities ? { text: pollDesc, entities: descEntities } : { text: pollDesc };
    }
  } else if (isTtlRead && (mediaTtlSeconds || msgType === 2 || msgType === 4 || msgType === 9 || isRoundVideo)) {
    content.action = {
      mediaType: 'action',
      type: 'expired',
      ...(msgType === 4
        ? { isVoice: true as const }
        : isRoundVideo
          ? { isRoundVideo: true as const }
          : msgType === 2
            ? { isPhoto: true as const }
            : { isVideo: true as const }),
    };
  } else if ((isGifMessage || msgType === 9 || isRoundVideo) && (mediaUrl || mediaFileId)) {
    // Animated GIF (transcoded silent MP4 or legacy raw .gif) OR Video / Video Note
    const vidId = isGifMessage ? `fdbgif_${uniqueMediaKey}` : `fdbvid_${uniqueMediaKey}`;
    const isLegacyRawGif = isGifMessage && (
      lowerMime === 'image/gif'
      || (!lowerMime.startsWith('video/') && (lowerMediaPath.endsWith('.gif') || lowerFileName.endsWith('.gif')))
    );
    const resolvedVideoMime = isLegacyRawGif
      ? 'image/gif'
      : (lowerMime.startsWith('video/') ? mimeType : 'video/mp4');
    registerMediaUrl(`document${vidId}`, mediaUrl, resolvedVideoMime, origFallbackUrl);
    registerMediaUrl(`msg${tgChatId}-${tgMsgId}`, mediaUrl, resolvedVideoMime, origFallbackUrl);
    if (!isLegacyRawGif && !mediaTtlSeconds) {
      registerDirectStreamUrl(`document${vidId}`, mediaUrl);
    }
    const gifPoster = posterUrl || (isLegacyRawGif ? mediaUrl : '');
    if (gifPoster) {
      const gifPosterFallback = posterUrl ? posterFallbackUrl : origFallbackUrl;
      registerMediaUrl(`document${vidId}?size=m`, gifPoster, isLegacyRawGif ? 'image/gif' : 'image/jpeg', gifPosterFallback);
      registerMediaUrl(`document${vidId}?size=x`, gifPoster, isLegacyRawGif ? 'image/gif' : 'image/jpeg', gifPosterFallback);
    }
    content.video = {
      mediaType: 'video',
      id: vidId,
      mimeType: resolvedVideoMime,
      duration: Math.max(1, Math.round(Number(payload.duration_ms || (isGifMessage ? 2000 : 5000)) / 1000)),
      fileName: fileName && fileName !== 'file'
        ? fileName
        : (isGifMessage ? (isLegacyRawGif ? 'animation.gif' : 'animation.mp4') : 'video.mp4'),
      width: Number(payload.width || (isRoundVideo ? 400 : (isGifMessage ? 320 : 640))),
      height: Number(payload.height || (isRoundVideo ? 400 : (isGifMessage ? 240 : 360))),
      size: fileSize || 102400,
      isRound: isRoundVideo || undefined,
      isSpoiler: hasSpoiler || undefined,
      isGif: isGifMessage ? true : undefined,
      noSound: isGifMessage ? true : undefined,
      supportsStreaming: !isLegacyRawGif,
      thumbnail: thumbDataUri ? { dataUri: thumbDataUri, width: 32, height: 32 } : undefined,
    };
    if (mediaTtlSeconds) content.ttlSeconds = mediaTtlSeconds;
    if (rawText) content.text = { text: rawText };
  } else if (msgType === 2 && (mediaUrl || mediaFileId)) {
    // Photo (v3.2.0 3-tier pyramid: 0ms micro Base64 -> m 480px -> x 1280px -> orig lossless)
    const photoId = `fdbp_${uniqueMediaKey}`;
    const width = Number(payload.width || 1280);
    const height = Number(payload.height || 960);
    registerMediaUrl(`photo${photoId}`, mediaUrl, mimeType || 'image/jpeg', origFallbackUrl);
    registerMediaUrl(`photo${photoId}?size=x`, displayUrl, 'image/jpeg', displayFallbackUrl);
    registerMediaUrl(`photo${photoId}?size=y`, displayUrl, 'image/jpeg', displayFallbackUrl);
    registerMediaUrl(`photo${photoId}?size=m`, previewUrl, 'image/jpeg', previewFallbackUrl);
    registerMediaUrl(`photo${photoId}?size=s`, previewUrl, 'image/jpeg', previewFallbackUrl);
    registerMediaUrl(`msg${tgChatId}-${tgMsgId}`, mediaUrl, mimeType || 'image/jpeg', origFallbackUrl);
    if (!mediaTtlSeconds) {
      registerDirectStreamUrl(`photo${photoId}`, mediaUrl);
    }
    const scaleToFit = (w: number, h: number, maxDim: number) => {
      const safeW = Math.max(1, Math.round(w));
      const safeH = Math.max(1, Math.round(h));
      const longest = Math.max(safeW, safeH);
      if (longest <= maxDim) return { width: safeW, height: safeH };
      const ratio = maxDim / longest;
      return {
        width: Math.max(1, Math.round(safeW * ratio)),
        height: Math.max(1, Math.round(safeH * ratio)),
      };
    };
    const sizeM = scaleToFit(width, height, 480);
    const sizeX = scaleToFit(width, height, 1280);
    const photo: ApiPhoto = {
      mediaType: 'photo',
      id: photoId,
      date,
      isSpoiler: hasSpoiler || undefined,
      thumbnail: thumbDataUri ? { dataUri: thumbDataUri, width: 32, height: 32 } : undefined,
      sizes: [
        { type: 'm', width: sizeM.width, height: sizeM.height },
        { type: 'x', width: sizeX.width, height: sizeX.height },
      ],
    };
    content.photo = photo;
    if (mediaTtlSeconds) content.ttlSeconds = mediaTtlSeconds;
    if (rawText) content.text = { text: rawText };
  } else if (msgType === 3 && (mediaUrl || mediaFileId)) {
    const audioExtRe = /\.(mp3|m4a|flac|wav|aac|opus|ogg)$/i;
    const hasAudioNameExt = audioExtRe.test(lowerFileName);
    const hasAudioPathExt = audioExtRe.test(lowerMediaPath);
    const isAudioFile = lowerMime.startsWith('audio/')
      || String(payload.kind || '').toLowerCase() === 'audio'
      || hasAudioNameExt
      || hasAudioPathExt;
    if (isAudioFile) {
      // Music / Audio file wired into global AudioPlayer
      const audioId = `fdba_${uniqueMediaKey}`;
      const resolvedAudioMime = inferAudioMimeType(hasAudioNameExt ? lowerFileName : lowerMediaPath, mimeType);
      let resolvedAudioFileName = fileName;
      if ((!resolvedAudioFileName || resolvedAudioFileName === 'file') && hasAudioPathExt) {
        const rawBase = String(mediaUrl || '').split('?')[0].split('/').pop() || '';
        if (rawBase) {
          try {
            resolvedAudioFileName = decodeURIComponent(rawBase);
          } catch {
            resolvedAudioFileName = rawBase;
          }
        }
      }
      registerMediaUrl(`document${audioId}`, mediaUrl, resolvedAudioMime, origFallbackUrl);
      registerMediaUrl(`msg${tgChatId}-${tgMsgId}`, mediaUrl, resolvedAudioMime, origFallbackUrl);
      registerDirectStreamUrl(`document${audioId}`, mediaUrl);
      const rawDurMs = Number(payload.duration_ms || 0);
      const rawDurSec = Number(payload.duration || 0);
      const duration = rawDurMs > 0
        ? Math.max(1, Math.round(rawDurMs / 1000))
        : (rawDurSec > 0 ? Math.max(1, Math.round(rawDurSec)) : 0);
      const audio: ApiAudio = {
        mediaType: 'audio',
        id: audioId,
        size: fileSize || 1024,
        mimeType: resolvedAudioMime,
        fileName: resolvedAudioFileName,
        duration,
        ...(payload.title ? { title: String(payload.title) } : {}),
        ...(payload.performer ? { performer: String(payload.performer) } : {}),
      };
      content.audio = audio;
    } else {
      // Uncompressed Original File / Document
      const docId = `fdbd_${uniqueMediaKey}`;
      registerMediaUrl(`document${docId}`, mediaUrl, mimeType, origFallbackUrl);
      registerMediaUrl(`msg${tgChatId}-${tgMsgId}`, mediaUrl, mimeType, origFallbackUrl);
      registerDirectStreamUrl(`document${docId}`, mediaUrl);
      content.document = {
        mediaType: 'document',
        id: docId,
        fileName,
        size: fileSize || 1024,
        mimeType,
        timestamp: date,
      };
    }
    if (rawText) content.text = { text: rawText };
  } else if (msgType === 4 && (mediaUrl || mediaFileId)) {
    // Voice message (direct Range streaming + 1x / 1.5x / 2x speed playback!)
    const voiceId = `fdbv_${uniqueMediaKey}`;
    registerMediaUrl(`document${voiceId}`, mediaUrl, mimeType || 'audio/ogg', origFallbackUrl);
    registerMediaUrl(`msg${tgChatId}-${tgMsgId}`, mediaUrl, mimeType || 'audio/ogg', origFallbackUrl);
    if (!mediaTtlSeconds) {
      registerDirectStreamUrl(`document${voiceId}`, mediaUrl);
    }
    if (mediaTtlSeconds) content.ttlSeconds = mediaTtlSeconds;
    const decodedWaveformBytes = Array.isArray(payload.waveform) && payload.waveform.length > 0
      ? payload.waveform.map((v: unknown) => Math.max(0, Math.min(255, Math.trunc(Number(v) || 0))))
      : (typeof payload.waveform === 'string' && payload.waveform.trim()
        ? decodeBase64OrBytes(payload.waveform.trim())
        : undefined);
    content.voice = {
      mediaType: 'voice',
      id: voiceId,
      duration: Math.max(1, Math.round(Number(payload.duration_ms || 3000) / 1000)),
      size: fileSize || 4096,
      // Omit fake waveform placeholder when server did not supply one so TrackRow decodes real waveform
      ...(decodedWaveformBytes && decodedWaveformBytes.length > 0 ? { waveform: decodedWaveformBytes } : {}),
    };
    if (rawText) content.text = { text: rawText };
  } else if (msgType === 7) {
    // Animated .tgs / .webm / .webp / .png / .gif built-in or public DB sticker
    const sid = String(payload.sticker_id || payload.file_id || '900101');
    const builtin = BUILTIN_STICKER_BY_ID.get(sid);
    if (builtin) {
      content.sticker = builtin;
    } else if (isBundledBuiltinStickerId(sid)) {
      content.sticker = {
        mediaType: 'sticker',
        id: sid,
        stickerSetInfo: { shortName: 'fdb_official_tgs' },
        emoji: payload.emoji || '✨',
        isLottie: true,
        isVideo: false,
        width: Number(payload.width || 512),
        height: Number(payload.height || 512),
        isFree: true,
      };
    } else {
      const stickerMediaUrl = mediaUrl
        || resolveMediaUrl(String(payload.sticker_url || payload.media_url || ''), undefined, origFallbackUrl);
      const stickerId = stickerMediaUrl ? `fdbs_${uniqueMediaKey}` : sid;
      const hint = `${payload.mime_type || ''} ${payload.file_name || ''} ${payload.format || ''} ${stickerMediaUrl}`.toLowerCase();
      const isLottie = hint.includes('tgs') || hint.includes('tgsticker') || hint.includes('lottie');
      const isVideo = !isLottie && (hint.includes('webm') || hint.includes('video/'));
      const resolvedMime = isLottie
        ? 'application/x-tgsticker'
        : (isVideo ? 'video/webm' : (mimeType !== 'application/octet-stream' ? mimeType : 'image/webp'));
      if (stickerMediaUrl) {
        registerMediaUrl(`document${stickerId}`, stickerMediaUrl, resolvedMime, origFallbackUrl);
        registerMediaUrl(`sticker${stickerId}`, stickerMediaUrl, resolvedMime, origFallbackUrl);
      }
      const sticker: ApiSticker = {
        mediaType: 'sticker',
        id: stickerId,
        stickerSetInfo: { shortName: 'fdb_official_tgs' },
        emoji: payload.emoji || '✨',
        isLottie,
        isVideo,
        width: Number(payload.width || 512),
        height: Number(payload.height || 512),
        isFree: true,
      };
      content.sticker = sticker;
    }
  } else {
    const parsedLocation = parseLocationPayload(payload, msgType);
    if (parsedLocation) {
      content.location = parsedLocation;
    } else {
      const parsedContact = parseContactPayload(payload, msgType);
      if (parsedContact) {
        content.contact = parsedContact;
      }
    }
  }
  const parsedEntities = serverEntitiesToApiEntities(payload.entities);

  // Parse rich link preview card from `msg.link_preview_json` or `payload.link_preview`
  let rawLinkPreview: GoLinkPreview | undefined;
  if (payload.link_preview && typeof payload.link_preview === 'object') {
    rawLinkPreview = payload.link_preview as GoLinkPreview;
  } else if (typeof msg.link_preview_json === 'string' && msg.link_preview_json.trim()) {
    try {
      const parsedLp = JSON.parse(msg.link_preview_json);
      if (parsedLp && typeof parsedLp === 'object' && (parsedLp.url || parsedLp.title || parsedLp.description)) {
        rawLinkPreview = parsedLp as GoLinkPreview;
      }
    } catch {
      // ignore malformed link_preview_json
    }
  }
  if (rawLinkPreview && (rawLinkPreview.url || rawLinkPreview.title || rawLinkPreview.description)) {
    const wp = mapGoLinkPreviewToWebPage(rawLinkPreview, rawLinkPreview.url);
    content.webPage = {
      id: wp.id,
      isSafe: true,
    };
    onWebPageMappedCallback?.(wp);
  }

  const hasRichMedia = Boolean(
    content.action
    || content.photo
    || content.document
    || content.audio
    || content.voice
    || content.sticker
    || content.video
    || content.dice
    || content.location
    || content.contact
    || content.pollId
    || content.todo
    || content.webPage,
  );
  if (content.text && parsedEntities && !msg.is_recalled) {
    content.text = { text: content.text.text, entities: parsedEntities };
  } else if (!hasRichMedia || (msgType === 1 && rawText && !content.location && !content.contact && !content.action && !content.dice)) {
    const diceEmoticon = typeof payload.emoticon === 'string' && payload.emoticon.trim()
      ? payload.emoticon.trim()
      : (typeof payload.emoji === 'string' && payload.emoji.trim() ? payload.emoji.trim() : '');
    const fallbackTextCandidate = rawText
      || (typeof payload.content === 'string' ? payload.content : '')
      || (typeof payload.message === 'string' ? payload.message : '')
      || (typeof payload.caption === 'string' ? payload.caption : '')
      || (typeof payload.system_notice === 'string' ? payload.system_notice : '')
      || (typeof payload.notice === 'string' ? payload.notice : '')
      || (payload.call_summary ? `📞 ${payload.call_summary}` : '')
      || (msgType === 10 ? (
        payload.call_duration
          ? `📞 通话时长 ${Math.max(1, Math.round(Number(payload.call_duration)))} 秒`
          : (payload.is_video ? '📹 视频通话' : '[语音通话]')
      ) : '')
      || (typeof payload.summary === 'string' ? payload.summary : '')
      || (typeof payload.title === 'string' ? payload.title : '')
      || (typeof payload.question === 'string' ? `[投票] ${payload.question}` : '')
      || (payload.redacted || payload.deleted || msg.is_recalled ? '[消息已撤回]' : '')
      || (msgType === 2 ? '[图片]' : '')
      || (msgType === 3 ? (fileName && fileName !== 'file' ? `[文件] ${fileName}` : '[文件]') : '')
      || (msgType === 4 ? '[语音消息]' : '')
      || (msgType === 5 ? '[投票]' : '')
      || (msgType === 6 ? '[聊天记录]' : '')
      || (msgType === 7 ? (payload.emoji ? `[贴纸] ${payload.emoji}` : '[贴纸]') : '')
      || (msgType === 8 ? '[相册]' : '')
      || (msgType === 9 ? (isGifMessage ? '[动图 GIF]' : '[视频]') : '')
      || (msgType === 11 ? '[待办清单]' : '')
      || (msgType === 12 ? (diceEmoticon || '[骰子]') : '')
      || (msgType === 13 ? '[系统通知]' : '')
      || (fileName && fileName !== 'file' ? `[文件] ${fileName}` : '')
      || '[消息]';
    const rawCandidateStr = String(fallbackTextCandidate);
    const hasNonWhitespace = Boolean(rawCandidateStr.trim());
    const finalText = hasNonWhitespace ? rawCandidateStr : '[消息]';
    content.text = hasNonWhitespace && parsedEntities && !msg.is_recalled
      ? { text: finalText, entities: parsedEntities }
      : { text: finalText };
  }

  let replyInfo: ApiMessage['replyInfo'];
  if (payload.reply_to_msg_id) {
    const rawReplyTgId = Number(payload.reply_to_tg_msg_id || 0);
    const replyNum = goMsgIdToTgNum(
      tgChatId,
      String(payload.reply_to_msg_id),
      payload.reply_to_created_at || undefined,
      Number.isSafeInteger(rawReplyTgId) && rawReplyTgId > 0 ? rawReplyTgId : undefined,
    );
    const rawQuoteText = !msg.is_recalled && typeof payload.reply_quote_text === 'string'
      ? payload.reply_quote_text
      : '';
    const quoteEntities = rawQuoteText
      ? serverEntitiesToApiEntities(payload.reply_quote_entities)
      : undefined;
    const rawQuoteOffset = Number(payload.reply_quote_offset || 0);
    const quoteOffset = rawQuoteText && Number.isFinite(rawQuoteOffset) && rawQuoteOffset > 0
      ? Math.floor(rawQuoteOffset)
      : undefined;
    replyInfo = {
      type: 'message',
      replyToMsgId: replyNum,
      replyToTopId: msg.topic_id && groupId ? goTopicIdToTgId(groupId, msg.topic_id) : undefined,
      isForumTopic: msg.topic_id ? true : undefined,
      ...(rawQuoteText ? {
        isQuote: true as const,
        quoteText: quoteEntities ? { text: rawQuoteText, entities: quoteEntities } : { text: rawQuoteText },
        ...(quoteOffset !== undefined ? { quoteOffset } : {}),
      } : {}),
    };
  } else if (msg.topic_id && groupId) {
    replyInfo = {
      type: 'message',
      replyToTopId: goTopicIdToTgId(groupId, msg.topic_id),
      isForumTopic: true,
    };
  }

  // Map Forward Header from both MTProto (fwd_from_*) and REST (forwarded_from) payloads
  let forwardInfo: ApiMessageForwardInfo | undefined;
  const fwdFromName = String(payload.fwd_from_name || payload.forwarded_from || '').trim();
  const fwdFromUid = String(payload.fwd_from_uid || '').trim();
  const fwdFromChannelId = String(payload.fwd_from_channel_id || '').trim();
  const fwdFromIsBroadcast = Boolean(payload.fwd_from_is_broadcast);
  const fwdPostAuthor = String(payload.fwd_post_author || '').trim();
  const rawFwdDate = Number(payload.fwd_date || 0);
  const fwdDate = Number.isFinite(rawFwdDate) && rawFwdDate > 0 ? Math.floor(rawFwdDate) : date;
  if (fwdFromName || fwdFromUid || fwdFromChannelId) {
    const fromChatId = fwdFromChannelId ? goGroupIdToTgId(fwdFromChannelId) : undefined;
    const fromId = fwdFromIsBroadcast && fromChatId
      ? fromChatId
      : (fwdFromUid ? goUserIdToTgId(fwdFromUid) : fromChatId);
    const channelPostId = Number(payload.fwd_from_post_id || 0) || undefined;
    forwardInfo = {
      date: fwdDate,
      isChannelPost: fwdFromIsBroadcast,
      ...(channelPostId ? { channelPostId } : {}),
      ...(fromChatId ? { fromChatId } : {}),
      ...(fromId ? { fromId } : {}),
      ...(fwdFromName ? { hiddenUserName: fwdFromName } : {}),
      ...(fwdPostAuthor ? { postAuthorTitle: fwdPostAuthor } : {}),
    };
  }

  // Backfill persisted message reactions (standard emoji + "ce:<docId>" custom emoji)
  const rawReactions = (msg.reactions && typeof msg.reactions === 'object' && Object.keys(msg.reactions).length > 0)
    ? msg.reactions
    : (payload.reactions && typeof payload.reactions === 'object' && !Array.isArray(payload.reactions)
      ? (payload.reactions as Record<string, string[]>)
      : undefined);
  const reactions = mapGoReactionsToApiReactions(rawReactions, currentUid, date);

  const allowChannelComments = fdbFeatureFlags.isAllowed('allow_channel_comments');
  const hasComments = allowChannelComments && (Number(msg.comment_count || 0) > 0 || Boolean(hasLinkedDiscussion));

  const isMsgProtected = Boolean(payload.noforwards || (msg as any).noforwards);
  const rawEffectId = payload.effect_id ?? payload.effectId;
  const effectId = rawEffectId !== undefined && rawEffectId !== null && String(rawEffectId).trim()
    ? String(rawEffectId).trim()
    : undefined;
  const isSilent = Boolean(payload.silent || payload.is_silent || payload.isSilent);
  const rawRepeatSec = Number(payload.repeat_period_sec ?? payload.schedule_repeat_period ?? payload.scheduleRepeatPeriod ?? 0);
  const scheduleRepeatPeriod = Number.isFinite(rawRepeatSec) && rawRepeatSec >= 86400
    ? Math.round(rawRepeatSec)
    : undefined;
  const rawFromRank = String(
    payload.from_rank || payload.fromRank || payload.sender_rank || payload.custom_rank || (msg as any).from_rank || '',
  ).trim();
  const fromRank = (fdbFeatureFlags.isAllowed('allow_member_tags') && rawFromRank)
    ? rawFromRank
    : undefined;
  const rawSummaryLang = String(
    payload.summary_from_language || payload.summaryFromLanguage || (msg as any).summary_from_language || '',
  ).trim();
  const summaryLanguageCode = rawSummaryLang
    || (fdbFeatureFlags.isAiComposeEnabled() && msgType === 1 && !content.action && rawText.length >= 200 ? 'zh' : undefined);

  const apiMessage: ApiMessage = {
    id: tgMsgId,
    chatId: tgChatId,
    content,
    date,
    isOutgoing,
    senderId: senderTgId,
    isEdited: msg.is_edited || undefined,
    editDate: msg.is_edited ? date : undefined,
    isProtected: isMsgProtected || undefined,
    isForwardingAllowed: !isMsgProtected,
    isSilent: isSilent || undefined,
    ...(scheduleRepeatPeriod ? { scheduleRepeatPeriod } : {}),
    ...(fromRank ? { fromRank } : {}),
    ...(summaryLanguageCode ? { summaryLanguageCode } : {}),
    effectId,
    viewsCount: msg.views_count || undefined,
    replyInfo,
    ...(forwardInfo ? { forwardInfo } : {}),
    ...(reactions ? { reactions } : {}),
    ...(hasComments ? { hasComments: true } : {}),
    ...(mediaTtlSeconds && !isTtlRead && !isOutgoing ? { isMediaUnread: true } : {}),
    groupedId: payload.grouped_id ? String(payload.grouped_id) : undefined,
    isInAlbum: Boolean(payload.grouped_id) || undefined,
    areReactionsPossible: fdbFeatureFlags.isAllowed('allow_reactions') ? true : undefined,
  };

  return apiMessage;
}

export function mapGoWelcomeMessageToEphemeralApiMessage(
  raw: Record<string, any>,
  tgChatId: string,
  currentUid?: string,
): ApiMessage {
  let payload: Record<string, any> = {};
  if (raw.payload && typeof raw.payload === 'object') {
    payload = raw.payload;
  } else if (typeof raw.payload_json === 'string' && raw.payload_json.trim()) {
    try {
      payload = JSON.parse(raw.payload_json) || {};
    } catch {
      payload = { text: raw.payload_json };
    }
  } else {
    payload = raw;
  }
  const text = String(payload.text || raw.text || raw.message || '').trim() || '欢迎加入！';
  const entities = serverEntitiesToApiEntities(payload.entities || raw.entities);
  const seq = Number(raw.msg_seq ?? raw.seq ?? raw.id ?? 1);
  const ephemeralId = Number.isFinite(seq) && seq > 0 ? Math.floor(seq) : 1;
  const date = typeof raw.date === 'number' && Number.isFinite(raw.date) && raw.date > 0
    ? Math.floor(raw.date)
    : isoToUnixSec(raw.updated_at || raw.created_at, Math.floor(Date.now() / 1000));
  const fromUid = String(raw.from_uid || raw.created_by || '').trim();
  const receiverUid = String(raw.receiver_uid || currentUid || '').trim();
  return {
    id: ephemeralId,
    ephemeralId,
    isEphemeral: true,
    chatId: tgChatId,
    content: {
      text: entities ? { text, entities } : { text },
    },
    date,
    isOutgoing: false,
    senderId: fromUid ? goUserIdToTgId(fromUid) : tgChatId,
    ephemeralReceiverId: receiverUid ? goUserIdToTgId(receiverUid) : undefined,
  };
}

export function decodeBase64OrBytes(raw: unknown): number[] | undefined {
  if (!raw) return undefined;
  if (Array.isArray(raw)) {
    return raw.map((v) => Number(v) & 0xff);
  }
  if (raw instanceof Uint8Array) {
    return Array.from(raw);
  }
  if (typeof raw === 'string') {
    const trimmed = raw.trim();
    if (!trimmed) return undefined;
    try {
      const clean = trimmed.replace(/-/g, '+').replace(/_/g, '/');
      const pad = clean.length % 4 === 0 ? '' : '='.repeat(4 - (clean.length % 4));
      const bin = atob(clean + pad);
      const out: number[] = new Array(bin.length);
      for (let i = 0; i < bin.length; i += 1) {
        out[i] = bin.charCodeAt(i);
      }
      return out;
    } catch {
      return undefined;
    }
  }
  return undefined;
}

export function bytesToBase64(bytes: number[] | Uint8Array): string {
  const arr = bytes instanceof Uint8Array ? bytes : Uint8Array.from(bytes);
  let bin = '';
  for (let i = 0; i < arr.length; i += 1) {
    bin += String.fromCharCode(arr[i]);
  }
  return btoa(bin);
}

export function mapServerPhoneCallToApiPhoneCall(raw: any): any {
  if (!raw || typeof raw !== 'object') return undefined;
  const id = String(raw.id ?? raw.call_id ?? '');
  if (!id) return undefined;

  const adminUid = raw.admin_uid ? String(raw.admin_uid) : undefined;
  const participantUid = raw.participant_uid ? String(raw.participant_uid) : undefined;
  const adminId = raw.admin_id !== undefined
    ? String(raw.admin_id)
    : (adminUid ? goUserIdToTgId(adminUid) : undefined);
  const participantId = raw.participant_id !== undefined
    ? String(raw.participant_id)
    : (participantUid ? goUserIdToTgId(participantUid) : undefined);

  const rawProto = raw.protocol && typeof raw.protocol === 'object' ? raw.protocol : undefined;
  const protocol = rawProto ? {
    minLayer: Number(rawProto.min_layer ?? rawProto.minLayer ?? 65),
    maxLayer: Number(rawProto.max_layer ?? rawProto.maxLayer ?? 92),
    isUdpP2p: Boolean(rawProto.udp_p2p ?? rawProto.isUdpP2p ?? true),
    isUdpReflector: Boolean(rawProto.udp_reflector ?? rawProto.isUdpReflector ?? true),
    libraryVersions: Array.isArray(rawProto.library_versions || rawProto.libraryVersions)
      ? (rawProto.library_versions || rawProto.libraryVersions).map(String)
      : ['13.0.0'],
  } : {
    minLayer: 65,
    maxLayer: 92,
    isUdpP2p: true,
    isUdpReflector: true,
    libraryVersions: ['13.0.0'],
  };

  const rawConns = Array.isArray(raw.connections) ? raw.connections : undefined;
  const connections = rawConns?.map((c: any) => ({
    ip: String(c.ip || ''),
    ipv6: String(c.ipv6 || ''),
    port: Number(c.port || 3478),
    username: String(c.username || ''),
    password: String(c.password || ''),
    isTurn: Boolean(c.turn ?? c.is_turn ?? c.isTurn ?? true),
    isStun: Boolean(c.stun ?? c.is_stun ?? c.isStun ?? true),
  }));

  const stateRaw = String(raw.state || '').toLowerCase();
  const stateMap: Record<string, string> = {
    requesting: 'requesting',
    requested: 'requested',
    waiting: 'waiting',
    ringing: 'waiting',
    accepted: 'accepted',
    active: 'active',
    discarded: 'discarded',
    ended: 'discarded',
  };
  const state = stateMap[stateRaw] || (stateRaw || undefined);

  const gAHash = decodeBase64OrBytes(raw.g_a_hash ?? raw.gAHash ?? raw.g_a_hash_b64);
  const gB = decodeBase64OrBytes(raw.g_b ?? raw.gB ?? raw.g_b_b64);
  const gAOrB = decodeBase64OrBytes(raw.g_a_or_b ?? raw.gAOrB ?? raw.g_a_or_b_b64 ?? raw.g_a_b64 ?? raw.g_a);
  const receiveDate = raw.receive_date
    ? Number(raw.receive_date)
    : (stateRaw === 'ringing' ? Math.floor(Date.now() / 1000) : undefined);
  const reason = raw.reason ?? raw.discard_reason;

  return {
    id,
    accessHash: raw.access_hash !== undefined
      ? String(raw.access_hash)
      : (raw.accessHash !== undefined ? String(raw.accessHash) : '0'),
    adminId,
    participantId,
    isVideo: Boolean(raw.is_video ?? raw.video ?? raw.isVideo ?? false),
    state,
    date: raw.date ? Number(raw.date) : Math.floor(Date.now() / 1000),
    receiveDate,
    startDate: raw.start_date ? Number(raw.start_date) : undefined,
    duration: raw.duration !== undefined ? Number(raw.duration) : undefined,
    reason: reason ? String(reason) : undefined,
    isP2pAllowed: raw.p2p_allowed !== undefined ? Boolean(raw.p2p_allowed) : true,
    keyFingerprint: raw.key_fingerprint !== undefined
      ? String(raw.key_fingerprint)
      : (raw.keyFingerprint !== undefined ? String(raw.keyFingerprint) : undefined),
    gAHash,
    gB,
    gAOrB,
    connections,
    protocol,
  };
}
