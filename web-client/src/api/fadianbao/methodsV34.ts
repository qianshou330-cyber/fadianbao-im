// FaDianBao v3.4.0 Complete P0 + P1 Official Parity Dispatcher
import type {
  ApiAiComposeTone,
  ApiAiComposeToneDefault,
  ApiAiComposeToneExample,
  ApiAiComposeToneType,
  ApiChat,
  ApiChatFolder,
  ApiFormattedText,
  ApiInputAiComposeTone,
  ApiMessage,
  ApiOnProgress,
  ApiPeerStories,
  ApiPrivacySettings,
  ApiRichMessage,
  ApiStory,
  ApiUser,
  ApiWebPageFull,
  StatisticsGraph,
  TypeStatisticsGraph,
} from '../types';
import type { GoAuditMessage, GoGroup, GoLinkPreview, GoUser } from './types';

import { fdbClient } from './client';
import { resolveMediaUrl } from './endpointRouter';
import { fdbFeatureFlags } from './featureFlags';
import { groupCallMesh } from './groupCallMesh';
import {
  deleteGoFolderIdMapping,
  goGroupIdToTgId,
  goUserIdToTgId,
  resolveGoFolderId,
  resolveGoPeer,
  tgIdToGoGroupId,
  tgIdToGoUserId,
  tgMsgNumToGoId,
} from './idMap';
import {
  apiEntitiesToServerEntities,
  buildAvatarApiPhoto,
  buildVersionedAvatarId,
  isoToUnixSec,
  mapGoAuditMessageToApiMessage,
  mapGoGroupCallToApiGroupCall,
  mapGoGroupToApiChat,
  mapGoLinkPreviewToWebPage,
  mapGoStoryToApiStory,
  mapGoTodoToApiMediaTodo,
  mapGoUserToApiUser,
  mapGoUserToPrivateChat,
  markStoriesHiddenUid,
  numStoryIdToGo,
  parseGoReactionKey,
  registerAvatarUrls,
  registerMediaUrl,
  serializeApiReactionToGoKey,
  serverEntitiesToApiEntities,
  setDefaultQuickReactionKey,
  setKnownCloseFriends,
  setKnownStoriesHiddenUids,
} from './mappers';

function mapServerAiToneToApi(raw: any): ApiAiComposeToneType | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const rawToneKey = String(raw.tone || raw.slug || '').trim();
  const rawId = raw.id !== undefined && raw.id !== null ? String(raw.id).trim() : '';
  if (raw.is_default || raw.type === 'default' || (!rawId && rawToneKey)) {
    const defaultTone: ApiAiComposeToneDefault = {
      tone: rawToneKey || 'formal',
      title: String(raw.title || rawToneKey || '风格'),
      emojiId: String(raw.emoji_id ?? raw.emojiId ?? '0'),
    };
    return defaultTone;
  }
  if (!rawId) return undefined;
  const authorUid = String(raw.author_uid || raw.owner_uid || '').trim();
  const displayAuthor = Boolean(raw.display_author ?? raw.shouldDisplayAuthor);
  const customTone: ApiAiComposeTone = {
    id: rawId,
    accessHash: String(raw.access_hash ?? raw.accessHash ?? rawId),
    slug: String(raw.slug || `tone_${rawId}`),
    title: String(raw.title || '自定义风格'),
    prompt: String(raw.prompt || ''),
    emojiId: String(raw.emoji_id ?? raw.emojiId ?? '0'),
    isCreator: Boolean(raw.is_creator ?? raw.isCreator ?? (fdbClient.currentUser?.uid && raw.owner_uid === fdbClient.currentUser.uid))
      ? true
      : undefined,
    ...(displayAuthor && authorUid ? { authorId: goUserIdToTgId(authorUid) } : {}),
    installsCount: Number(raw.installs_count ?? raw.installsCount ?? 0) || undefined,
  };
  return customTone;
}

function serializeInputAiToneForChatStyle(tone?: ApiInputAiComposeTone): Record<string, any> | undefined {
  if (!tone) return undefined;
  if (tone.type === 'default') return { type: 'default', tone: tone.tone, slug: tone.tone };
  if (tone.type === 'id') return { type: 'id', id: tone.id };
  if (tone.type === 'slug') return { type: 'slug', slug: tone.slug };
  if (tone.type === 'singleUse') return { type: 'single_use', prompt: tone.customPrompt };
  return undefined;
}

function serializeInputAiToneFieldsForCompose(
  tone?: ApiInputAiComposeTone,
): { tone?: string; tone_id?: number; tone_slug?: string; custom_prompt?: string } {
  if (!tone) return {};
  if (tone.type === 'default') {
    const key = String(tone.tone || '').trim();
    return key ? { tone: key } : {};
  }
  if (tone.type === 'id') {
    const rawId = String(tone.id || '').trim();
    const numId = Number(rawId);
    if (Number.isSafeInteger(numId) && numId > 0) {
      return { tone_id: numId };
    }
    return rawId ? { tone_slug: rawId } : {};
  }
  if (tone.type === 'slug') {
    const slug = String(tone.slug || '').trim();
    return slug ? { tone_slug: slug } : {};
  }
  if (tone.type === 'singleUse') {
    const prompt = String(tone.customPrompt || '').trim();
    return prompt ? { custom_prompt: prompt } : {};
  }
  return {};
}

function resolveAiToneIdentifier(tone?: ApiInputAiComposeTone | string | number): string {
  if (typeof tone === 'string' || typeof tone === 'number') return String(tone).trim();
  if (!tone || typeof tone !== 'object') return '';
  if (tone.type === 'id') return String(tone.id || '').trim();
  if (tone.type === 'slug') return String(tone.slug || '').trim();
  if (tone.type === 'default') return String(tone.tone || '').trim();
  return '';
}

function extractPlainTextFromRichMessage(rich?: any): string {
  if (!rich || !Array.isArray(rich.blocks)) return '';
  const parts: string[] = [];
  const visit = (node: any) => {
    if (!node) return;
    if (typeof node === 'string') {
      if (node.trim()) parts.push(node);
      return;
    }
    if (typeof node.text === 'string' && node.text.trim()) {
      parts.push(node.text);
    } else if (node.text && typeof node.text === 'object') {
      visit(node.text);
    }
    if (Array.isArray(node.blocks)) node.blocks.forEach(visit);
    if (Array.isArray(node.items)) node.items.forEach(visit);
    if (Array.isArray(node.rows)) node.rows.forEach(visit);
    if (Array.isArray(node.cells)) node.cells.forEach(visit);
  };
  rich.blocks.forEach(visit);
  return parts.join('\n').trim();
}

function mapAiHttpError(err: any): 'floodPremium' | 'aiError' | 'toneInvalid' | 'generic' {
  const status = Number(err?.status || 0);
  const code = String(err?.code || err?.data?.code || err?.message || '').toUpperCase();
  if (status === 429 || code.includes('FLOOD') || code.includes('RATE_LIMIT') || code.includes('DAILY_LIMIT')) {
    return 'floodPremium';
  }
  if (code.includes('TONE_INVALID') || code.includes('TONE_NOT_FOUND')) {
    return 'toneInvalid';
  }
  if (status >= 500 || code.includes('AI_ERROR') || code.includes('UPSTREAM')) {
    return 'aiError';
  }
  return 'generic';
}

const AVAILABLE_REACTION_EMOJIS = [
  '👍', '❤️', '🔥', '😂', '😮', '😢', '🎉', '👏', '🙏', '👎',
  '💯', '👌', '🤝', '😍', '🤯', '⭐', '💎', '❤️‍🔥',
];

// Short coalesced cache so 14 parallel fetchPrivacySettings calls hit the backend once
let privacyCachePromise: Promise<Record<string, any>> | undefined;
let privacyCacheExpiry = 0;
let privacyCacheFetchedAt = 0;

async function fetchAllPrivacyRulesCoalesced(forceRefresh = false): Promise<Record<string, any>> {
  const now = Date.now();
  const invalidatedAt = fdbClient.privacyCacheInvalidatedAt || 0;
  if (!forceRefresh && privacyCachePromise && now < privacyCacheExpiry && invalidatedAt <= privacyCacheFetchedAt) {
    return privacyCachePromise;
  }
  privacyCacheFetchedAt = now;
  privacyCacheExpiry = now + 2000;
  privacyCachePromise = fdbClient.apiFetch<{ rules?: Record<string, any> }>('/api/v1/account/privacy')
    .then((res) => res?.rules || {})
    .catch(() => ({}));
  return privacyCachePromise;
}

function invalidatePrivacyCache() {
  privacyCachePromise = undefined;
  privacyCacheExpiry = 0;
  privacyCacheFetchedAt = 0;
}

function emitTwoFaFailure(err: any) {
  const errCode = String(err?.code || err?.data?.code || err?.message || '').toUpperCase();
  const serverMsg = String(err?.data?.message || err?.data?.error || err?.message || '').trim();
  const isWrongPw = errCode.includes('PASSWORD_HASH_INVALID');
  fdbClient.emit({
    '@type': 'updateTwoFaError',
    messageKey: { key: isWrongPw ? 'ErrorIncorrectPassword' : 'ErrorUnexpected' },
  });
  if (!isWrongPw && serverMsg) {
    fdbClient.showToast(serverMsg);
  }
}

function mapGoPrivacyRuleToApi(raw: any): ApiPrivacySettings {
  const vis = raw?.visibility === 'nobody'
    ? 'nobody'
    : raw?.visibility === 'contacts'
      ? 'contacts'
      : 'everybody';
  return {
    visibility: vis,
    allowUserIds: Array.isArray(raw?.allow_user_ids) ? raw.allow_user_ids.map((u: string) => goUserIdToTgId(u)) : [],
    allowChatIds: Array.isArray(raw?.allow_chat_ids) ? raw.allow_chat_ids.map((g: string) => goGroupIdToTgId(g)) : [],
    blockUserIds: Array.isArray(raw?.block_user_ids) ? raw.block_user_ids.map((u: string) => goUserIdToTgId(u)) : [],
    blockChatIds: Array.isArray(raw?.block_chat_ids) ? raw.block_chat_ids.map((g: string) => goGroupIdToTgId(g)) : [],
    botsPrivacy: 'none',
  };
}

export function mapSearchTypeToMediaFilter(searchType?: string): string {
  switch (searchType) {
    case 'media': return 'media';
    case 'photos':
    case 'photo': return 'photo';
    case 'videos':
    case 'video': return 'video';
    case 'documents':
    case 'document': return 'document';
    case 'links':
    case 'link': return 'link';
    case 'audio': return 'audio';
    case 'voice': return 'voice';
    case 'round': return 'round';
    case 'gif':
    case 'gifs': return 'gif';
    case 'polls':
    case 'poll': return 'polls';
    default: return '';
  }
}

function resolveTgChatIdFromAuditMsg(m: GoAuditMessage, myUid: string): { tgChatId: string; groupId?: string } {
  if (m.channel_type === 2) {
    return { tgChatId: goGroupIdToTgId(m.channel_id), groupId: m.channel_id };
  }
  let peerUid = m.from_uid || '';
  if (m.channel_id.startsWith('p:')) {
    const parts = m.channel_id.split(':');
    if (parts.length === 3) {
      peerUid = parts[1] === myUid ? parts[2] : parts[1];
    }
  } else if (m.channel_id) {
    peerUid = m.channel_id === myUid ? m.from_uid : m.channel_id;
  }
  return { tgChatId: goUserIdToTgId(peerUid || myUid) };
}

function buildLovelyLineGraph(
  series: { date: string; value: number }[],
  datasetName: string,
  color: string,
  chartType: 'line' | 'bar' | 'area' = 'line',
): StatisticsGraph {
  const safeSeries = series && series.length >= 2
    ? series
    : [
      { date: new Date(Date.now() - 86400 * 1000).toISOString().slice(0, 10), value: 0 },
      { date: new Date().toISOString().slice(0, 10), value: 0 },
    ];
  const labels = safeSeries.map((pt) => {
    const parsed = Date.parse(pt.date);
    return Number.isNaN(parsed) ? Date.now() : parsed;
  });
  const values = safeSeries.map((pt) => Number(pt.value || 0));
  return {
    graphType: 'graph',
    type: chartType,
    labelFormatter: "statsFormat('day')",
    tooltipFormatter: "statsTooltipFormat('day')",
    labels,
    noCaption: false,
    withMinimap: labels.length > 4,
    hasSecondYAxis: false,
    isStacked: false,
    datasets: [{
      name: datasetName,
      color,
      values,
    }],
    minimapRange: [0, 1],
    labelFromIndex: 0,
    labelToIndex: Math.max(0, labels.length - 1),
  };
}

function buildHourlyGraph(topHours: number[]): StatisticsGraph {
  const hours = Array.isArray(topHours) && topHours.length === 24 ? topHours : new Array(24).fill(0);
  const baseDay = new Date();
  baseDay.setUTCHours(0, 0, 0, 0);
  const startMs = baseDay.getTime();
  const labels = hours.map((_, h) => startMs + h * 3600 * 1000);
  return {
    graphType: 'graph',
    type: 'line',
    labelFormatter: "statsFormat('hour')",
    tooltipFormatter: "statsTooltipFormat('hour')",
    labels,
    noCaption: false,
    withMinimap: false,
    hasSecondYAxis: false,
    isStacked: false,
    datasets: [{
      name: '每小时活跃消息',
      color: '#389ce9',
      values: hours.map((v) => Number(v || 0)),
    }],
    minimapRange: [0, 1],
    labelFromIndex: 0,
    labelToIndex: 23,
  };
}

function buildOverviewItem(current: number, previous: number) {
  const change = current - previous;
  const pct = previous > 0 ? ((Math.abs(change) / previous) * 100).toFixed(1) : (current > 0 ? '100.0' : '0.0');
  return { current, change, percentage: pct };
}

function extractFirstUrl(text: string): string | undefined {
  const m = text.match(/https?:\/\/[^\s<>"{}|\\^`[\]]+/i);
  return m ? m[0].replace(/[.,!?;:)\]]+$/, '') : undefined;
}

const quickReplyCache = new Map<number, { id: string; shortcut: string; text: string }>();

interface UploadedStoryMedia {
  mediaUrl: string;
  mediaFileId: string;
  thumbUrl: string;
  thumbFileId: string;
  mediaType: 'photo' | 'video';
  durationMs: number;
  width: number;
  height: number;
}

async function uploadStoryMediaAttachment(
  attachment: any,
  onProgress?: ApiOnProgress,
): Promise<{ media?: UploadedStoryMedia; error?: string; canceled?: boolean }> {
  if (!attachment?.blobUrl) {
    return { error: '请先选择要发布的图片或视频' };
  }
  const blob = await fetch(attachment.blobUrl).then((r) => r.blob());
  if (onProgress?.isCanceled) return { canceled: true };
  const isVideo = (attachment.mimeType || blob.type || '').startsWith('video/');
  const mediaType: 'photo' | 'video' = isVideo ? 'video' : 'photo';
  let width = Number(attachment.quick?.width || 0);
  let height = Number(attachment.quick?.height || 0);
  let durationMs = 0;
  if (isVideo) {
    const rawDurSec = Number(attachment.quick?.duration || 0);
    if (rawDurSec > 0) {
      durationMs = Math.round(rawDurSec * 1000);
    }
    const maxVideoSec = fdbFeatureFlags.getStoryMaxVideoSec();
    if (durationMs > 0 && durationMs > (maxVideoSec + 0.5) * 1000) {
      return { error: `动态视频时长不能超过 ${maxVideoSec} 秒` };
    }
  }
  let posterBlob: Blob | undefined;
  if (isVideo && attachment.previewBlobUrl) {
    posterBlob = await fetch(attachment.previewBlobUrl).then((r) => r.blob()).catch(() => undefined);
  }
  if (onProgress?.isCanceled) return { canceled: true };
  if (onProgress) onProgress(0.3);
  const uploaded = await fdbClient.uploadFile(
    blob,
    attachment.filename || (isVideo ? 'story.mp4' : 'story.jpg'),
    isVideo ? 'video' : 'image',
    durationMs,
    posterBlob,
    (fraction) => {
      if (onProgress) onProgress(0.3 + fraction * 0.6);
    },
    onProgress?.abortController?.signal,
  );
  if (onProgress?.isCanceled) return { canceled: true };
  if (onProgress) onProgress(0.92);
  const mediaUrl = uploaded.url;
  const mediaFileId = uploaded.file_id || '';
  const thumbFileId = String((uploaded as any).thumb_file_id || (uploaded as any).poster_file_id || '');
  const thumbUrl = isVideo
    ? (uploaded.poster_url || uploaded.thumb_url || uploaded.preview_url || '')
    : (uploaded.thumb_url || uploaded.preview_url || uploaded.poster_url || uploaded.url);
  if (!width && uploaded.width) width = Number(uploaded.width);
  if (!height && uploaded.height) height = Number(uploaded.height);
  if (isVideo && durationMs <= 0 && (uploaded as any).duration_ms) {
    durationMs = Number((uploaded as any).duration_ms);
  }
  return {
    media: {
      mediaUrl,
      mediaFileId,
      thumbUrl,
      thumbFileId,
      mediaType,
      durationMs,
      width,
      height,
    },
  };
}

async function syncStoryCloseFriendsCache(meUid: string): Promise<void> {
  if (!fdbFeatureFlags.isAllowed('allow_stories')) return;
  const cfRes = await fdbClient.apiFetch<{
    user_ids?: any[];
    close_friends?: any[];
    users?: any[];
  }>('/api/v1/stories/close-friends').catch(() => undefined);
  if (!cfRes) return;
  const rawList = Array.isArray(cfRes.user_ids)
    ? cfRes.user_ids
    : (Array.isArray(cfRes.close_friends)
      ? cfRes.close_friends
      : (Array.isArray(cfRes.users) ? cfRes.users : []));
  const uids: string[] = [];
  for (const item of rawList) {
    const uid = typeof item === 'string' ? item.trim() : String(item?.uid || item?.user_uid || '').trim();
    if (uid) uids.push(uid);
  }
  const cfSet = new Set(uids);
  setKnownCloseFriends(uids);
  fdbClient.usersByUid.forEach((cached, uid) => {
    const nextFlag = cfSet.has(uid);
    if (Boolean((cached as GoUser).is_close_friend) !== nextFlag) {
      (cached as GoUser).is_close_friend = nextFlag;
      const mapped = mapGoUserToApiUser(cached, meUid);
      fdbClient.emit({
        '@type': 'updateUser',
        id: mapped.user.id,
        user: { isCloseFriend: nextFlag ? true : undefined },
      });
    }
  });
}

export async function dispatchFdbV34Method(
  fnName: string,
  args: any[],
  onProgress?: ApiOnProgress,
): Promise<{ handled: boolean; value?: any }> {
  const p = args[0] ?? {};
  const meUid = fdbClient.currentUser?.uid || '';

  switch (fnName) {
    // ==================== 1. Real Server-Side Full-Text & Shared Media Search ====================
    case 'searchMessagesInChat': {
      const chat: ApiChat | undefined = p?.peer || p?.chat;
      if (!chat?.id) {
        return { handled: true, value: { messages: [], topics: [], userStatusesById: {}, totalCount: 0 } };
      }
      const peer = resolveGoPeer(chat.id);
      if (!peer) {
        return { handled: true, value: { messages: [], topics: [], userStatusesById: {}, totalCount: 0 } };
      }

      const qs = new URLSearchParams();
      qs.set('channel_id', peer.channelId);
      qs.set('channel_type', String(peer.channelType));
      if (p?.query) qs.set('q', String(p.query).trim());
      const mf = mapSearchTypeToMediaFilter(p?.type);
      if (mf) qs.set('media_filter', mf);
      if (p?.fromPeer?.id) {
        const fromUid = tgIdToGoUserId(p.fromPeer.id);
        if (fromUid) qs.set('from_uid', fromUid);
      }
      if (p?.minDate) qs.set('min_date', String(Number(p.minDate)));
      if (p?.maxDate) qs.set('max_date', String(Number(p.maxDate)));
      const limit = Math.min(Number(p?.limit || 40), 100);
      const rawOffsetId = Number(p?.offsetId || 0);
      const rawAddOffset = Number(p?.addOffset || 0);
      const isEdgeAnchor = rawOffsetId <= 1 || rawOffsetId >= 2_000_000_000;
      if (rawOffsetId > 0 && !isEdgeAnchor) {
        const goId = tgMsgNumToGoId(chat.id, rawOffsetId);
        if (goId) {
          qs.set('anchor_id', goId);
          if (rawAddOffset <= -limit) {
            qs.set('direction', 'after');
          } else if (rawAddOffset < 0) {
            qs.set('direction', 'around');
          } else {
            qs.set('direction', 'before');
          }
        }
      }
      qs.set('limit', String(limit));

      const res = await fdbClient.apiFetch<{
        messages?: GoAuditMessage[];
        total_count?: number;
        users?: GoUser[];
      }>(`/api/v1/messages/search?${qs.toString()}`).catch(() => ({ messages: [], total_count: 0, users: [] }));

      for (const u of res?.users || []) {
        fdbClient.usersByUid.set(u.uid, u);
        const mappedU = mapGoUserToApiUser(u, meUid);
        fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: mappedU.user, fullInfo: mappedU.fullInfo });
      }
      const groupId = peer.channelType === 2 ? peer.channelId : undefined;
      const messages = (res?.messages || []).map((m) => {
        const apiMsg = mapGoAuditMessageToApiMessage(m, chat.id, meUid, groupId);
        fdbClient.rememberMessage(chat.id, apiMsg, m);
        return apiMsg;
      });
      const last = messages[messages.length - 1];
      return {
        handled: true,
        value: {
          messages,
          topics: [],
          userStatusesById: {},
          totalCount: Number(res?.total_count ?? messages.length),
          nextOffsetId: messages.length >= Number(p?.limit || 40) ? last?.id : undefined,
        },
      };
    }

    case 'searchMessagesGlobal': {
      if (!fdbFeatureFlags.isAllowed('allow_global_search')) {
        return { handled: true, value: { messages: [], topics: [], userStatusesById: {}, totalCount: 0 } };
      }
      const qs = new URLSearchParams();
      if (p?.query) qs.set('q', String(p.query).trim());
      const mf = mapSearchTypeToMediaFilter(p?.type);
      if (mf) qs.set('media_filter', mf);
      if (p?.minDate) qs.set('min_date', String(Number(p.minDate)));
      if (p?.maxDate) qs.set('max_date', String(Number(p.maxDate)));
      qs.set('limit', String(Math.min(Number(p?.limit || 40), 100)));

      if (!qs.get('q') && !qs.get('media_filter')) {
        return { handled: true, value: { messages: [], topics: [], userStatusesById: {}, totalCount: 0 } };
      }

      const res = await fdbClient.apiFetch<{
        messages?: GoAuditMessage[];
        total_count?: number;
        users?: GoUser[];
      }>(`/api/v1/messages/search?${qs.toString()}`).catch(() => ({ messages: [], total_count: 0, users: [] }));

      for (const u of res?.users || []) {
        fdbClient.usersByUid.set(u.uid, u);
        const mappedU = mapGoUserToApiUser(u, meUid);
        fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: mappedU.user, fullInfo: mappedU.fullInfo });
      }
      const messages = (res?.messages || []).map((m) => {
        const { tgChatId, groupId } = resolveTgChatIdFromAuditMsg(m, meUid);
        const apiMsg = mapGoAuditMessageToApiMessage(m, tgChatId, meUid, groupId);
        fdbClient.rememberMessage(tgChatId, apiMsg, m);
        return apiMsg;
      });
      return {
        handled: true,
        value: {
          messages,
          topics: [],
          userStatusesById: {},
          totalCount: Number(res?.total_count ?? messages.length),
        },
      };
    }

    // ==================== 2. Composer Real-Time Link Preview & Real Message Views ====================
    case 'fetchWebPagePreview': {
      if (!fdbFeatureFlags.isAllowed('allow_link_preview')) {
        return { handled: true, value: undefined };
      }
      const rawText = typeof p?.text === 'string' ? p.text : String(p?.text?.text || '');
      const url = extractFirstUrl(rawText);
      if (!url) return { handled: true, value: undefined };

      const res = await fdbClient.apiFetch<{ preview?: GoLinkPreview }>(
        `/api/v1/links/preview?url=${encodeURIComponent(url)}`,
      ).catch(() => undefined);
      if (!res?.preview) return { handled: true, value: undefined };
      const wp: ApiWebPageFull = mapGoLinkPreviewToWebPage(res.preview, url);
      return { handled: true, value: wp };
    }

    case 'fetchMessageViews': {
      const chat: ApiChat = p?.chat;
      const ids: number[] = p?.ids || [];
      const goIds = chat?.id ? ids.map((n) => ({ n, go: tgMsgNumToGoId(chat.id, n) })).filter((x) => Boolean(x.go)) : [];
      if (!goIds.length) {
        return { handled: true, value: { viewsInfo: ids.map((id) => ({ id, views: 1, forwards: 0 })) } };
      }
      const res = await fdbClient.apiFetch<{ views?: Record<string, number> }>('/api/v1/messages/views', {
        method: 'POST',
        body: JSON.stringify({ message_ids: goIds.map((x) => x.go), increment: false }),
      }).catch(() => ({ views: {} as Record<string, number> }));
      const viewsMap = res?.views || {};
      return {
        handled: true,
        value: {
          viewsInfo: ids.map((id) => {
            const goId = chat?.id ? tgMsgNumToGoId(chat.id, id) : undefined;
            const v = (goId && viewsMap[goId]) || fdbClient.messagesByChatTgId.get(chat?.id || '')?.get(id)?.viewsCount || 1;
            return { id, views: v, forwards: 0 };
          }),
        },
      };
    }

    case 'incrementMessageViews': {
      const chat: ApiChat = p?.chat;
      const ids: number[] = p?.ids || [];
      const goIds = chat?.id ? ids.map((n) => tgMsgNumToGoId(chat.id, n)).filter(Boolean) : [];
      if (goIds.length) {
        void fdbClient.apiFetch('/api/v1/messages/views', {
          method: 'POST',
          body: JSON.stringify({ message_ids: goIds, increment: true }),
        }).catch(() => undefined);
      }
      return { handled: true, value: undefined };
    }

    // ==================== 3. Privacy, Global Privacy, Notifications, TTL, Password, Wallpapers ====================
    case 'fetchPrivacySettings': {
      const rawKey = String(args[0] || p?.privacyKey || 'lastSeen');
      const canonicalKey = rawKey === 'addByPhone' ? 'addedByPhone' : rawKey;
      const allRules = await fetchAllPrivacyRulesCoalesced();
      const rule = allRules[canonicalKey]
        || (canonicalKey === 'addedByPhone' ? allRules.addByPhone : undefined)
        || allRules[rawKey];
      return {
        handled: true,
        value: { rules: mapGoPrivacyRuleToApi(rule) },
      };
    }

    case 'setPrivacySettings': {
      const rawKey = String(args[0] || p?.privacyKey || 'lastSeen');
      const key = rawKey === 'addByPhone' ? 'addedByPhone' : rawKey;
      const inputRules = args[1] || p?.rules || {};
      const vis = inputRules.visibility === 'nobody'
        ? 'nobody'
        : inputRules.visibility === 'contacts'
          ? 'contacts'
          : 'everybody';
      const allowUserIds = (inputRules.allowedUsers || []).map((u: any) => tgIdToGoUserId(u.id)).filter(Boolean);
      const blockUserIds = (inputRules.blockedUsers || []).map((u: any) => tgIdToGoUserId(u.id)).filter(Boolean);
      const allowChatIds = (inputRules.allowedChats || []).map((c: any) => tgIdToGoGroupId(c.id)).filter(Boolean);
      const blockChatIds = (inputRules.blockedChats || []).map((c: any) => tgIdToGoGroupId(c.id)).filter(Boolean);

      const res = await fdbClient.apiFetch<{ rule?: any }>('/api/v1/account/privacy', {
        method: 'PUT',
        body: JSON.stringify({
          key,
          visibility: vis,
          allow_user_ids: allowUserIds,
          block_user_ids: blockUserIds,
          allow_chat_ids: allowChatIds,
          block_chat_ids: blockChatIds,
        }),
      }).catch(() => undefined);
      invalidatePrivacyCache();
      if (!res) return { handled: true, value: undefined };
      return {
        handled: true,
        value: { rules: mapGoPrivacyRuleToApi(res.rule || { visibility: vis }) },
      };
    }

    case 'fetchGlobalPrivacySettings': {
      const res = await fdbClient.apiFetch<{ global_privacy?: any }>('/api/v1/account/global-privacy').catch(() => ({ global_privacy: {} }));
      const g = res?.global_privacy || {};
      return {
        handled: true,
        value: {
          shouldArchiveAndMuteNewNonContact: Boolean(g.archive_and_mute_new_non_contact),
          shouldHideReadMarks: Boolean(g.hide_read_marks),
          shouldNewNonContactPeersRequirePremium: false,
        },
      };
    }

    case 'updateGlobalPrivacySettings': {
      const body = {
        archive_and_mute_new_non_contact: Boolean(p?.shouldArchiveAndMuteNewNonContact),
        hide_read_marks: Boolean(p?.shouldHideReadMarks),
      };
      const res = await fdbClient.apiFetch<{ global_privacy?: any }>('/api/v1/account/global-privacy', {
        method: 'PATCH',
        body: JSON.stringify(body),
      }).catch(() => undefined);
      const g = res?.global_privacy || body;
      return {
        handled: true,
        value: {
          shouldArchiveAndMuteNewNonContact: Boolean(g.archive_and_mute_new_non_contact),
          shouldHideReadMarks: Boolean(g.hide_read_marks),
          shouldNewNonContactPeersRequirePremium: false,
        },
      };
    }

    case 'fetchContactSignUpSetting': {
      return { handled: true, value: false };
    }

    case 'updateContactSignUpNotification': {
      return { handled: true, value: true };
    }

    case 'fetchNotifyDefaultSettings': {
      const res = await fdbClient.apiFetch<{ notifications?: any }>('/api/v1/account/notifications').catch(() => ({ notifications: undefined }));
      const n = res?.notifications || {};
      const mapScope = (sc: any) => ({
        isSilent: Boolean(sc?.silent),
        hasSound: !Boolean(sc?.silent),
        shouldShowPreviews: sc?.show_previews !== false,
        mutedUntil: Number(sc?.mute_until || 0),
      });
      return {
        handled: true,
        value: {
          users: mapScope(n.private),
          groups: mapScope(n.group),
          channels: mapScope(n.channels),
        },
      };
    }

    case 'updateNotificationSettings': {
      const peerType = String(args[0] || 'users');
      const opts = args[1] || {};
      const scope = peerType === 'groups' ? 'group' : peerType === 'channels' ? 'channels' : 'private';
      await fdbClient.apiFetch('/api/v1/account/notifications', {
        method: 'PATCH',
        body: JSON.stringify({
          scope,
          ...(opts.shouldShowPreviews !== undefined ? { show_previews: Boolean(opts.shouldShowPreviews) } : {}),
          ...(opts.isMuted !== undefined ? { silent: Boolean(opts.isMuted), mute_until: opts.isMuted ? 2147483647 : 0 } : {}),
        }),
      }).catch(() => undefined);
      return { handled: true, value: true };
    }

    case 'fetchDefaultHistoryTtl': {
      const res = await fdbClient.apiFetch<{ period?: number }>('/api/v1/account/default-ttl').catch(() => ({ period: 0 }));
      return { handled: true, value: Number(res?.period || 0) };
    }

    case 'setDefaultHistoryTtl': {
      if (!fdbFeatureFlags.isAllowed('allow_auto_delete')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用自动删除消息设置', isSlowMode: false } });
        return { handled: true, value: false };
      }
      const period = Number(p?.period || 0);
      await fdbClient.apiFetch('/api/v1/account/default-ttl', {
        method: 'PUT',
        body: JSON.stringify({ period }),
      }).catch(() => undefined);
      return { handled: true, value: true };
    }

    case 'setDefaultReaction': {
      if (!fdbFeatureFlags.isAllowed('allow_reactions')) {
        return { handled: true, value: false };
      }
      const emoji = serializeApiReactionToGoKey(p?.reaction) || '👍';
      setDefaultQuickReactionKey(emoji);
      await fdbClient.apiFetch('/api/v1/account/default-reaction', {
        method: 'PUT',
        body: JSON.stringify({ emoji }),
      }).catch(() => undefined);
      return { handled: true, value: true };
    }

    case 'updateBirthday': {
      const b = args[0];
      let bStr = '';
      if (b && b.month && b.day) {
        const y = b.year ? String(b.year).padStart(4, '0') : '0000';
        const m = String(b.month).padStart(2, '0');
        const d = String(b.day).padStart(2, '0');
        bStr = `${y}-${m}-${d}`;
      }
      try {
        await fdbClient.apiFetch('/api/v1/account/birthday', {
          method: 'PUT',
          body: JSON.stringify({ birthday: bStr }),
        });
      } catch (err: any) {
        fdbClient.showToast(String(err?.data?.message || err?.message || '更新生日失败'));
        return { handled: true, value: false };
      }
      if (fdbClient.currentUser) {
        fdbClient.currentUser.birthday = bStr;
        const mapped = mapGoUserToApiUser(fdbClient.currentUser, meUid);
        fdbClient.emit({ '@type': 'updateCurrentUser', currentUser: mapped.user, currentUserFullInfo: mapped.fullInfo });
      }
      return { handled: true, value: true };
    }

    // Two-Step Verification (2FA Cloud Password -> /api/v1/account/2fa, isolated from login password)
    case 'getPasswordInfo': {
      const res = await fdbClient.apiFetch<{
        enabled?: boolean;
        has_password?: boolean;
        hint?: string;
      }>('/api/v1/account/2fa').catch(() => undefined);
      return {
        handled: true,
        value: {
          hasPassword: Boolean(res?.enabled ?? res?.has_password),
          hint: String(res?.hint || ''),
          hasRecovery: false,
          noRecoveryEmail: true,
        },
      };
    }

    case 'checkPassword': {
      const currentPassword = String(args[0] ?? p?.currentPassword ?? '');
      try {
        await fdbClient.apiFetch('/api/v1/account/2fa', {
          method: 'POST',
          body: JSON.stringify({
            current_password: currentPassword,
            check_only: true,
          }),
        });
        return { handled: true, value: true };
      } catch (err: any) {
        emitTwoFaFailure(err);
        return { handled: true, value: false };
      }
    }

    case 'updatePassword': {
      const currentPassword = String(args[0] ?? p?.currentPassword ?? '');
      const newPassword = String(args[1] ?? p?.password ?? p?.newPassword ?? '');
      const hint = String(args[2] ?? p?.hint ?? '');
      try {
        await fdbClient.apiFetch('/api/v1/account/2fa', {
          method: 'POST',
          body: JSON.stringify({
            current_password: currentPassword,
            new_password: newPassword,
            hint,
            disable: false,
          }),
        });
        return { handled: true, value: true };
      } catch (err: any) {
        emitTwoFaFailure(err);
        return { handled: true, value: false };
      }
    }

    case 'clearPassword': {
      const currentPassword = String(args[0] ?? p?.currentPassword ?? '');
      try {
        await fdbClient.apiFetch('/api/v1/account/2fa', {
          method: 'POST',
          body: JSON.stringify({
            current_password: currentPassword,
            disable: true,
          }),
        });
        return { handled: true, value: true };
      } catch (err: any) {
        emitTwoFaFailure(err);
        return { handled: true, value: false };
      }
    }

    case 'fetchWallpapers': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_themes')) {
        return { handled: true, value: { wallpapers: [] } };
      }
      const res = await fdbClient.apiFetch<{ wallpapers?: any[] }>('/api/v1/account/wallpapers').catch(() => ({ wallpapers: [] }));
      const userWallpapers = (res?.wallpapers || []).map((w: any) => {
        const slug = String(w.slug || `wp_${w.id}`);
        const resolved = resolveMediaUrl(w.url || '');
        if (resolved) {
          registerMediaUrl(`document${slug}`, resolved, 'image/jpeg');
        }
        return {
          slug,
          isDark: Boolean(w.is_dark),
          document: {
            mediaType: 'document',
            id: slug,
            fileName: `${slug}.jpg`,
            size: 102400,
            mimeType: 'image/jpeg',
          },
        };
      });
      const builtinGradientPresets = [
        // Classic Official-Style Light Gradient Presets
        {
          slug: 'fdb_grad_meadow',
          isDefault: true,
          isDark: false,
          settings: {
            backgroundColor: 0xDBDDBB,
            secondBackgroundColor: 0x6BA587,
            thirdBackgroundColor: 0xD5D88D,
            fourthBackgroundColor: 0x88B884,
            rotation: 45,
          },
        },
        {
          slug: 'fdb_grad_arctic',
          isDefault: true,
          isDark: false,
          settings: {
            backgroundColor: 0xD4E8FF,
            secondBackgroundColor: 0x7EB4E2,
            thirdBackgroundColor: 0xB8DCFF,
            fourthBackgroundColor: 0x5E9CD3,
            rotation: 45,
          },
        },
        {
          slug: 'fdb_grad_sunset',
          isDefault: true,
          isDark: false,
          settings: {
            backgroundColor: 0xFEE1C6,
            secondBackgroundColor: 0xF59F7F,
            thirdBackgroundColor: 0xFAD0C4,
            fourthBackgroundColor: 0xE67E8A,
            rotation: 135,
          },
        },
        {
          slug: 'fdb_grad_lavender',
          isDefault: true,
          isDark: false,
          settings: {
            backgroundColor: 0xE6DCFA,
            secondBackgroundColor: 0xA895E8,
            thirdBackgroundColor: 0xD5C8F7,
            fourthBackgroundColor: 0x8E79D9,
            rotation: 45,
          },
        },
        {
          slug: 'fdb_grad_mint_sky',
          isDefault: true,
          isDark: false,
          settings: {
            backgroundColor: 0xCFEFE7,
            secondBackgroundColor: 0x6EC4B5,
            thirdBackgroundColor: 0xA7E3DC,
            fourthBackgroundColor: 0x4EA8A1,
            rotation: 90,
          },
        },
        {
          slug: 'fdb_grad_golden',
          isDefault: true,
          isDark: false,
          settings: {
            backgroundColor: 0xFBF0C9,
            secondBackgroundColor: 0xE8BE6B,
            thirdBackgroundColor: 0xF5DE9B,
            fourthBackgroundColor: 0xD99E4E,
            rotation: 135,
          },
        },
        // Classic Official-Style Dark Gradient Presets
        {
          slug: 'fdb_grad_midnight_aurora',
          isDefault: true,
          isDark: true,
          settings: {
            backgroundColor: 0x131B2E,
            secondBackgroundColor: 0x1E3A5F,
            thirdBackgroundColor: 0x0F2942,
            fourthBackgroundColor: 0x264A73,
            rotation: 45,
          },
        },
        {
          slug: 'fdb_grad_obsidian_violet',
          isDefault: true,
          isDark: true,
          settings: {
            backgroundColor: 0x1A132B,
            secondBackgroundColor: 0x352259,
            thirdBackgroundColor: 0x231942,
            fourthBackgroundColor: 0x4A2E7A,
            rotation: 135,
          },
        },
        {
          slug: 'fdb_grad_emerald_night',
          isDefault: true,
          isDark: true,
          settings: {
            backgroundColor: 0x0E1F1C,
            secondBackgroundColor: 0x1A423A,
            thirdBackgroundColor: 0x122E29,
            fourthBackgroundColor: 0x22574C,
            rotation: 45,
          },
        },
        {
          slug: 'fdb_grad_crimson_dusk',
          isDefault: true,
          isDark: true,
          settings: {
            backgroundColor: 0x24131B,
            secondBackgroundColor: 0x4D2234,
            thirdBackgroundColor: 0x331826,
            fourthBackgroundColor: 0x632D42,
            rotation: 135,
          },
        },
      ];
      const wallpapers = userWallpapers.length < 4
        ? [...builtinGradientPresets, ...userWallpapers]
        : userWallpapers;
      return { handled: true, value: { wallpapers } };
    }

    case 'uploadWallpaper': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_themes')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用聊天主题与背景设置', isSlowMode: false } });
        return { handled: true, value: undefined };
      }
      const file: File | Blob | undefined = p?.file || p;
      if (!(file instanceof Blob)) return { handled: true, value: undefined };
      const uploaded = await fdbClient.uploadFile(file, 'wallpaper.jpg', 'image');
      const slug = `wp_${uploaded.file_id}`;
      await fdbClient.apiFetch('/api/v1/account/wallpapers', {
        method: 'POST',
        body: JSON.stringify({ slug, url: uploaded.url, is_dark: false }),
      }).catch(() => undefined);
      const resolved = resolveMediaUrl(uploaded.url);
      registerMediaUrl(`document${slug}`, resolved, uploaded.mime_type || 'image/jpeg');
      return {
        handled: true,
        value: {
          wallpaper: {
            slug,
            document: {
              mediaType: 'document',
              id: slug,
              fileName: uploaded.file_name || 'wallpaper.jpg',
              size: uploaded.size_bytes || file.size,
              mimeType: uploaded.mime_type || 'image/jpeg',
            },
          },
        },
      };
    }

    case 'uploadContactProfilePhoto': {
      const user: ApiUser | undefined = p?.user;
      const file: File | Blob | undefined = p?.photo || p?.file;
      const targetUid = user?.id ? tgIdToGoUserId(user.id) : undefined;
      if (targetUid && file instanceof Blob) {
        const uploaded = await fdbClient.uploadFile(file, 'contact-avatar.jpg', 'avatar');
        await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(targetUid)}/photo`, {
          method: 'POST',
          body: JSON.stringify({ photo_url: uploaded.url }),
        }).catch(() => undefined);
        const avatarPhotoId = buildVersionedAvatarId('av', user!.id, uploaded.url) || `av_${user!.id}_${Date.now()}`;
        registerAvatarUrls(user!.id, avatarPhotoId, uploaded.url);
        const cached = fdbClient.usersByUid.get(targetUid);
        if (cached) {
          cached.avatar_url = uploaded.url;
          cached.avatar_photo_id = avatarPhotoId;
        }
        const profilePhoto = buildAvatarApiPhoto(avatarPhotoId);
        fdbClient.emit({
          '@type': 'updateUser',
          id: user!.id,
          user: { avatarPhotoId },
          ...(profilePhoto ? { fullInfo: { profilePhoto } } : {}),
        });
        fdbClient.emit({
          '@type': 'updateChat',
          id: user!.id,
          chat: { avatarPhotoId },
          noTopChatsRequest: true,
        });
      }
      return { handled: true, value: true };
    }

    // ==================== 4. Group Governance Complete Parity ====================
    case 'checkChatUsername': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const username = String(p?.username || '').replace(/^@/, '').trim();
      if (!/^[A-Za-z][A-Za-z0-9_]{4,31}$/.test(username)) {
        return {
          handled: true,
          value: {
            result: false,
            error: 'USERNAME_INVALID',
          },
        };
      }
      const res: { available?: boolean; reason?: string; error?: string } = await fdbClient.apiFetch<{
        available?: boolean;
        reason?: string;
        error?: string;
      }>(
        `/api/v1/groups/check-username?username=${encodeURIComponent(username)}${groupId ? `&group_id=${encodeURIComponent(groupId)}` : ''}`,
      ).catch(() => ({ available: false, reason: 'check_failed' }));
      const reasonStr = String(res?.reason || '').trim();
      const mappedError = res?.available
        ? undefined
        : (res?.error
          || (reasonStr && /格式|字母|长度|位|非法|无效|invalid/i.test(reasonStr) ? 'USERNAME_INVALID' : undefined)
          || (reasonStr === 'check_failed' ? '检查公开链接失败，请稍后重试' : undefined)
          || 'USERNAME_OCCUPIED');
      return {
        handled: true,
        value: {
          result: Boolean(res?.available),
          error: mappedError,
        },
      };
    }

    case 'setChatUsername': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const username = String(p?.username || '').replace(/^@/, '').trim();
      if (!groupId) return { handled: true, value: false };
      const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/username`, {
        method: 'PATCH',
        body: JSON.stringify({ username }),
      }).catch(() => undefined);
      if (res?.group) {
        fdbClient.groupsById.set(groupId, res.group);
        const mapped = mapGoGroupToApiChat(res.group, meUid, fdbClient.currentUser?.role);
        fdbClient.emit({ '@type': 'updateChat', id: mapped.chat.id, chat: mapped.chat });
        fdbClient.emit({ '@type': 'updateChatFullInfo', id: mapped.chat.id, fullInfo: mapped.fullInfo });
        return { handled: true, value: true };
      }
      return { handled: true, value: false };
    }

    case 'updatePrivateLink': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (!groupId) return { handled: true, value: undefined };
      const res = await fdbClient.apiFetch<{ invite_slug?: string }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/invite/reset`,
        { method: 'POST' },
      ).catch(() => undefined);
      if (res?.invite_slug) {
        const g = fdbClient.groupsById.get(groupId);
        if (g) g.invite_slug = res.invite_slug;
        const origin = (typeof window !== 'undefined' && /^https?:\/\//i.test(window.location?.origin || ''))
          ? window.location.origin.replace(/\/+$/, '')
          : 'https://aiwl2027.com';
        const link = `${origin}/join/${res.invite_slug}`;
        fdbClient.emit({ '@type': 'updateChatFullInfo', id: p.chat.id, fullInfo: { inviteLink: link } });
      }
      return { handled: true, value: true };
    }

    case 'togglePreHistoryHidden': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const isEnabled = Boolean(p?.isEnabled);
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/v34-settings`, {
          method: 'PATCH',
          body: JSON.stringify({ pre_history_hidden: isEnabled }),
        }).catch(() => undefined);
        const g = fdbClient.groupsById.get(groupId);
        if (g) g.pre_history_hidden = isEnabled;
        fdbClient.emit({ '@type': 'updateChatFullInfo', id: p.chat.id, fullInfo: { isPreHistoryHidden: isEnabled } });
      }
      return { handled: true, value: true };
    }

    case 'setChatEnabledReactions': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const er = p?.enabledReactions;
        const serialized = !er ? 'none' : er.type === 'all' ? 'all' : JSON.stringify(er);
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/v34-settings`, {
          method: 'PATCH',
          body: JSON.stringify({ enabled_reactions_json: serialized }),
        }).catch(() => undefined);
        const g = fdbClient.groupsById.get(groupId);
        if (g) g.enabled_reactions_json = serialized;
        fdbClient.emit({ '@type': 'updateChatFullInfo', id: p.chat.id, fullInfo: { enabledReactions: er } });
      }
      return { handled: true, value: true };
    }

    case 'deleteChat': {
      const groupId = tgIdToGoGroupId(p?.chatId || p?.chat?.id);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}`, { method: 'DELETE' }).catch(() => undefined);
        fdbClient.groupsById.delete(groupId);
      }
      return { handled: true, value: true };
    }

    case 'deleteParticipantHistory': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const targetUid = p?.peer?.id ? tgIdToGoUserId(p.peer.id) : undefined;
      if (groupId && targetUid) {
        await fdbClient.apiFetch(
          `/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}/messages`,
          { method: 'DELETE' },
        ).catch(() => undefined);
      }
      return { handled: true, value: true };
    }

    case 'setViewForumAsMessages': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const isEnabled = Boolean(p?.isEnabled);
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/v34-settings`, {
          method: 'PATCH',
          body: JSON.stringify({ view_forum_as_messages: isEnabled }),
        }).catch(() => undefined);
        const g = fdbClient.groupsById.get(groupId);
        if (g) g.view_forum_as_messages = isEnabled;
        fdbClient.emit({ '@type': 'updateChat', id: p.chat.id, chat: { isForumAsMessages: isEnabled ? true : undefined } });
      }
      return { handled: true, value: true };
    }

    case 'fetchGroupsForDiscussion': {
      const chats: ApiChat[] = [];
      fdbClient.groupsById.forEach((g) => {
        if (g.kind !== 'channel' && (g.owner_uid === meUid || fdbClient.currentUser?.role === 'admin' || fdbClient.currentUser?.role === 'super_admin')) {
          chats.push(mapGoGroupToApiChat(g, meUid, fdbClient.currentUser?.role).chat);
        }
      });
      return { handled: true, value: chats };
    }

    case 'setDiscussionGroup': {
      if (!fdbFeatureFlags.isAllowed('allow_channel_comments')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用频道评论区功能', isSlowMode: false } });
        return { handled: true, value: false };
      }
      const channelGroupId = tgIdToGoGroupId(p?.channel?.id);
      const linkedGroupId = p?.chat?.id ? (tgIdToGoGroupId(p.chat.id) || '') : '';
      if (channelGroupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(channelGroupId)}/v34-settings`, {
          method: 'PATCH',
          body: JSON.stringify({ linked_discussion_group_id: linkedGroupId }),
        }).catch(() => undefined);
        const g = fdbClient.groupsById.get(channelGroupId);
        if (g) g.linked_discussion_group_id = linkedGroupId;
        fdbClient.emit({
          '@type': 'updateChatFullInfo',
          id: p.channel.id,
          fullInfo: { linkedChatId: linkedGroupId ? goGroupIdToTgId(linkedGroupId) : undefined },
        });
      }
      return { handled: true, value: true };
    }

    case 'toggleJoinToSend': {
      const chat: ApiChat = args[0]?.id ? args[0] : p?.chat;
      const isEnabled = typeof args[1] === 'boolean' ? args[1] : Boolean(p?.isEnabled);
      const groupId = tgIdToGoGroupId(chat?.id);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/v34-settings`, {
          method: 'PATCH',
          body: JSON.stringify({ join_to_send: isEnabled }),
        }).catch(() => undefined);
        const g = fdbClient.groupsById.get(groupId);
        if (g) g.join_to_send = isEnabled;
        fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat: { isJoinToSend: isEnabled } });
      }
      return { handled: true, value: true };
    }

    // ==================== 5. Reactions Details & Saved Tags/Dialogs ====================
    case 'fetchMessageReactionsList': {
      if (!fdbFeatureFlags.isAllowed('allow_reactions')) {
        return { handled: true, value: { reactions: [], count: 0, users: [], chats: [] } };
      }
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const goMsgId = chat?.id && messageId ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!goMsgId) return { handled: true, value: { reactions: [], count: 0, users: [], chats: [] } };
      const filterKey = serializeApiReactionToGoKey(p?.reaction);
      const emojiFilter = filterKey ? `?emoji=${encodeURIComponent(filterKey)}` : '';
      const res = await fdbClient.apiFetch<{ reactions?: any[] | Record<string, string[]>; count?: number }>(
        `/api/v1/messages/${encodeURIComponent(goMsgId)}/reactions${emojiFilter}`,
      ).catch(() => ({ reactions: [], count: 0 }));

      const users: ApiUser[] = [];
      const seenUserIds = new Set<string>();
      const reactions: any[] = [];
      const rawReactions = res?.reactions;
      const nowSec = Math.floor(Date.now() / 1000);

      if (Array.isArray(rawReactions)) {
        for (const r of rawReactions) {
          const uid = String(r?.uid || r?.user_uid || '').trim();
          if (!uid) continue;
          const parsedReaction = parseGoReactionKey(String(r?.emoji || ''));
          if (!parsedReaction) continue;
          if (filterKey && serializeApiReactionToGoKey(parsedReaction) !== filterKey) continue;
          const existing = fdbClient.usersByUid.get(uid);
          const u: GoUser = {
            ...(existing || {}),
            uid,
            username: r?.username || existing?.username || uid,
            nickname: r?.nickname || r?.username || existing?.nickname || uid,
            avatar_url: r?.avatar_url || existing?.avatar_url,
            role: existing?.role || 'member',
          };
          fdbClient.usersByUid.set(uid, u);
          const mappedU = mapGoUserToApiUser(u, meUid);
          if (!seenUserIds.has(mappedU.user.id)) {
            seenUserIds.add(mappedU.user.id);
            users.push(mappedU.user);
          }
          reactions.push({
            peerId: mappedU.user.id,
            reaction: parsedReaction,
            addedDate: isoToUnixSec(r?.reacted_at || r?.created_at, nowSec),
            ...(uid === meUid ? { isOwn: true } : {}),
          });
        }
      } else if (rawReactions && typeof rawReactions === 'object') {
        for (const [rawEmojiKey, rawUids] of Object.entries(rawReactions)) {
          if (!Array.isArray(rawUids)) continue;
          const parsedReaction = parseGoReactionKey(rawEmojiKey);
          if (!parsedReaction) continue;
          if (filterKey && serializeApiReactionToGoKey(parsedReaction) !== filterKey) continue;
          for (const rawUid of rawUids) {
            const uid = String(rawUid || '').trim();
            if (!uid) continue;
            const existing = fdbClient.usersByUid.get(uid);
            let peerId = goUserIdToTgId(uid);
            if (existing) {
              const mappedU = mapGoUserToApiUser(existing, meUid);
              peerId = mappedU.user.id;
              if (!seenUserIds.has(peerId)) {
                seenUserIds.add(peerId);
                users.push(mappedU.user);
              }
            }
            reactions.push({
              peerId,
              reaction: parsedReaction,
              addedDate: nowSec,
              ...(uid === meUid ? { isOwn: true } : {}),
            });
          }
        }
      }

      const serverCount = typeof res?.count === 'number' && Number.isFinite(res.count) ? res.count : undefined;
      const count = Array.isArray(rawReactions) && serverCount !== undefined && rawReactions.length === reactions.length
        ? serverCount
        : reactions.length;
      if (users.length > 0) {
        fdbClient.emit({
          '@type': 'updateEntities',
          users: Object.fromEntries(users.map((u) => [u.id, u])),
        });
      }
      return { handled: true, value: { reactions, count, users, chats: [] } };
    }

    case 'deleteParticipantReaction': {
      const chat: ApiChat = p?.chat;
      const msgNum = Number(p?.messageId || 0);
      const goMsgId = chat?.id && msgNum ? tgMsgNumToGoId(chat.id, msgNum) : undefined;
      const targetTgId = p?.peer?.id ? String(p.peer.id) : undefined;
      const targetUid = targetTgId ? tgIdToGoUserId(targetTgId) : undefined;
      if (goMsgId && targetUid) {
        const res = await fdbClient.apiFetch<{ reactions?: Record<string, string[]> | any[] }>(
          `/api/v1/messages/${encodeURIComponent(goMsgId)}/reactions/${encodeURIComponent(targetUid)}`,
          { method: 'DELETE' },
        ).catch(() => undefined);
        if (res?.reactions !== undefined) {
          const grouped: Record<string, string[]> = {};
          if (Array.isArray(res.reactions)) {
            for (const item of res.reactions) {
              const em = String(item?.emoji || '').trim();
              const uid = String(item?.uid || item?.user_uid || '').trim();
              if (!em || !uid) continue;
              if (!grouped[em]) grouped[em] = [];
              if (!grouped[em].includes(uid)) grouped[em].push(uid);
            }
          } else if (res.reactions && typeof res.reactions === 'object') {
            for (const [em, rawUids] of Object.entries(res.reactions)) {
              if (!Array.isArray(rawUids)) continue;
              const uids = rawUids.map((u) => String(u || '').trim()).filter(Boolean);
              if (uids.length) grouped[em] = uids;
            }
          }
          fdbClient.applyReactionsMap(chat.id, msgNum, grouped);
        } else if (chat?.id && msgNum > 0 && targetTgId) {
          const existing = fdbClient.messagesByChatTgId.get(chat.id)?.get(msgNum);
          if (existing?.reactions) {
            const prevRecent = existing.reactions.recentReactions || [];
            const removedKeys = new Set<string>();
            const nextRecent = prevRecent.filter((rr) => {
              if (rr.peerId === targetTgId) {
                const key = serializeApiReactionToGoKey(rr.reaction);
                if (key) removedKeys.add(key);
                return false;
              }
              return true;
            });
            const nextResults = (existing.reactions.results || [])
              .map((resItem) => {
                const key = serializeApiReactionToGoKey(resItem.reaction);
                if (key && removedKeys.has(key)) {
                  const nextCount = Math.max(0, (resItem.count || 0) - 1);
                  const isSelfTarget = fdbClient.currentUser?.uid === targetUid;
                  return {
                    ...resItem,
                    count: nextCount,
                    ...(isSelfTarget ? { chosenOrder: undefined } : {}),
                  };
                }
                return resItem;
              })
              .filter((r) => r.count > 0);
            const nextReactions = {
              ...existing.reactions,
              results: nextResults,
              recentReactions: nextRecent.length ? nextRecent : undefined,
            };
            existing.reactions = nextReactions;
            fdbClient.emit({
              '@type': 'updateMessageReactions',
              chatId: chat.id,
              id: msgNum,
              reactions: nextReactions,
            });
          }
        }
      }
      return { handled: true, value: true };
    }

    case 'deleteParticipantReactions': {
      const chat: ApiChat = p?.chat;
      const groupId = tgIdToGoGroupId(chat?.id || p?.chatId);
      const targetUid = p?.peer?.id
        ? tgIdToGoUserId(p.peer.id)
        : (p?.user?.id ? tgIdToGoUserId(p.user.id) : undefined);
      if (groupId && targetUid) {
        await fdbClient.apiFetch(
          `/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}/reactions`,
          { method: 'DELETE' },
        );
      }
      return { handled: true, value: true };
    }

    case 'fetchTopReactions':
    case 'fetchRecentReactions':
    case 'fetchDefaultTagReactions': {
      return {
        handled: true,
        value: {
          hash: 'fdb_react_v34',
          reactions: AVAILABLE_REACTION_EMOJIS.map((emoticon) => ({ type: 'emoji', emoticon })),
        },
      };
    }

    case 'fetchSavedReactionTags': {
      const res = await fdbClient.apiFetch<{ tags?: any[] }>('/api/v1/saved/tags').catch(() => ({ tags: [] }));
      const tags = (res?.tags || [])
        .map((t: any) => {
          const parsed = parseGoReactionKey(String(t?.emoji || ''));
          if (!parsed) return undefined;
          return {
            reaction: parsed,
            title: String(t.title || ''),
            count: Number(t.count || 0),
          };
        })
        .filter(Boolean);
      return { handled: true, value: { hash: `tags_${tags.length}`, tags } };
    }

    case 'updateSavedReactionTag': {
      const emoji = serializeApiReactionToGoKey(p?.reaction);
      if (emoji) {
        await fdbClient.apiFetch('/api/v1/saved/tags', {
          method: 'PUT',
          body: JSON.stringify({ emoji, title: String(p?.title || '') }),
        }).catch(() => undefined);
      }
      return { handled: true, value: true };
    }

    case 'fetchSavedChats': {
      const me = fdbClient.currentUser;
      if (!me || !fdbFeatureFlags.isAllowed('allow_saved_messages')) {
        return {
          handled: true,
          value: {
            chatIds: [],
            chats: [],
            users: [],
            userStatusesById: {},
            draftsById: {},
            aiStylesById: {},
            threadReadStatesById: {},
            threadInfos: [],
            orderedPinnedIds: [],
            totalChatCount: 0,
            messages: [],
            notifyExceptionById: {},
            lastMessageByChatId: {},
            isFullyLoaded: true,
          },
        };
      }
      const res = await fdbClient.apiFetch<{ dialogs?: any[] }>('/api/v1/saved/dialogs').catch(() => ({ dialogs: [] }));
      const selfChat = mapGoUserToPrivateChat(me, me.uid, true);
      const selfMapped = mapGoUserToApiUser(me, me.uid);
      const chatIds: string[] = [];
      const chats: ApiChat[] = [];
      const users: ApiUser[] = [selfMapped.user];
      const userStatusesById: Record<string, any> = { [selfMapped.user.id]: selfMapped.status };
      const orderedPinnedIds: string[] = [];
      const messages: ApiMessage[] = [];
      const lastMessageByChatId: Record<string, number> = {};
      const seenChatIds = new Set<string>();
      const seenUserIds = new Set<string>([selfMapped.user.id]);

      for (const d of res?.dialogs || []) {
        const peerType = Number(d.peer_type || 1);
        const peerId = String(d.peer_id || '').trim();
        let targetChat: ApiChat | undefined;
        if (peerType === 2 && peerId) {
          const goGroup: GoGroup | undefined = d.group || fdbClient.groupsById.get(peerId);
          if (goGroup) {
            fdbClient.groupsById.set(goGroup.group_id, goGroup);
            targetChat = mapGoGroupToApiChat(goGroup, me.uid, me.role).chat;
          } else {
            const tgId = goGroupIdToTgId(peerId);
            targetChat = {
              id: tgId,
              type: 'chatTypeSuperGroup',
              title: String(d.title || peerId),
              isMin: false,
            } as ApiChat;
          }
        } else if (peerId && peerId !== me.uid) {
          const goUser: GoUser | undefined = d.peer_user || fdbClient.usersByUid.get(peerId);
          if (goUser) {
            fdbClient.usersByUid.set(goUser.uid, goUser);
            const mappedUser = mapGoUserToApiUser(goUser, me.uid);
            if (!seenUserIds.has(mappedUser.user.id)) {
              seenUserIds.add(mappedUser.user.id);
              users.push(mappedUser.user);
              userStatusesById[mappedUser.user.id] = mappedUser.status;
            }
            targetChat = mapGoUserToPrivateChat(goUser, me.uid);
          } else {
            const tgId = goUserIdToTgId(peerId);
            targetChat = {
              id: tgId,
              type: 'chatTypePrivate',
              title: String(d.title || peerId),
              isMin: false,
            } as ApiChat;
          }
        } else {
          targetChat = selfChat;
        }

        if (targetChat && !seenChatIds.has(targetChat.id)) {
          seenChatIds.add(targetChat.id);
          chats.push(targetChat);
          chatIds.push(targetChat.id);
        }
        if (targetChat && (d.is_pinned || d.pinned) && !orderedPinnedIds.includes(targetChat.id)) {
          orderedPinnedIds.push(targetChat.id);
        }
        if (d.last_message && targetChat) {
          const apiMsg = mapGoAuditMessageToApiMessage(d.last_message, selfChat.id, me.uid);
          messages.push(apiMsg);
          lastMessageByChatId[targetChat.id] = apiMsg.id;
        }
      }

      if (!seenChatIds.has(selfChat.id)) {
        chats.unshift(selfChat);
        chatIds.unshift(selfChat.id);
      }

      return {
        handled: true,
        value: {
          chatIds,
          chats,
          users,
          userStatusesById,
          draftsById: {},
          aiStylesById: {},
          threadReadStatesById: {},
          threadInfos: [],
          orderedPinnedIds,
          totalChatCount: chatIds.length,
          messages,
          notifyExceptionById: {},
          lastMessageByChatId,
          isFullyLoaded: true,
        },
      };
    }

    case 'deleteSavedHistory': {
      const chat: ApiChat | undefined = p?.chat;
      if (!chat?.id) return { handled: true, value: false };
      const peerKey = tgIdToGoGroupId(chat.id) || tgIdToGoUserId(chat.id) || chat.id;
      await fdbClient.apiFetch(`/api/v1/saved/dialogs/${encodeURIComponent(peerKey)}`, {
        method: 'DELETE',
      }).catch(() => undefined);
      fdbClient.emit({
        '@type': 'deleteSavedHistory',
        chatId: chat.id,
      });
      return { handled: true, value: true };
    }

    case 'toggleSavedDialogPinned': {
      const chat: ApiChat | undefined = p?.chat;
      if (!chat?.id) return { handled: true, value: false };
      const shouldBePinned = Boolean(p?.shouldBePinned ?? p?.isPinned);
      const gid = tgIdToGoGroupId(chat.id);
      const uid = gid ? undefined : tgIdToGoUserId(chat.id);
      const peerKey = gid ? `g:${gid}` : (uid ? `u:${uid}` : chat.id);
      await fdbClient.apiFetch(`/api/v1/saved/dialogs/${encodeURIComponent(peerKey)}/pin`, {
        method: 'POST',
        body: JSON.stringify({ pinned: shouldBePinned }),
      }).catch(() => undefined);
      fdbClient.emit({
        '@type': 'updateSavedDialogPinned',
        id: chat.id,
        isPinned: shouldBePinned,
      });
      return { handled: true, value: true };
    }

    // ==================== 6. Collaborative TodoLists (Checklists) ====================
    case 'appendTodoList': {
      const chat: ApiChat = p?.chat;
      const msg: ApiMessage = p?.message;
      const items: any[] = p?.items || [];
      const goMsgId = chat?.id && msg?.id ? tgMsgNumToGoId(chat.id, msg.id) : undefined;
      if (goMsgId && items.length) {
        const res = await fdbClient.apiFetch<{ todo?: any }>(`/api/v1/todos/${encodeURIComponent(goMsgId)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            append_items: items.map((it: any) => (typeof it === 'string' ? it : String(it?.title?.text || it?.title || ''))).filter(Boolean),
          }),
        }).catch(() => undefined);
        if (res?.todo) {
          fdbClient.emit({
            '@type': 'updateMessage',
            chatId: chat.id,
            id: msg.id,
            message: { content: { todo: mapGoTodoToApiMediaTodo(res.todo) } },
          });
        }
      }
      return { handled: true, value: true };
    }

    case 'editTodo': {
      const chat: ApiChat = p?.chat;
      const msgId = Number(p?.messageId || p?.message?.id || 0);
      const todo = p?.todo;
      const goMsgId = chat?.id && msgId ? tgMsgNumToGoId(chat.id, msgId) : undefined;
      if (goMsgId && todo) {
        const todoObj = todo.todo || todo;
        const res = await fdbClient.apiFetch<{ todo?: any }>(`/api/v1/todos/${encodeURIComponent(goMsgId)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            title: todoObj?.title?.text || String(todoObj?.title || ''),
            items: (todoObj?.items || []).map((it: any, idx: number) => ({
              item_id: Number(it.id || idx + 1),
              title: it?.title?.text || String(it?.title || ''),
              sort_order: idx,
            })),
          }),
        }).catch(() => undefined);
        if (res?.todo) {
          fdbClient.emit({
            '@type': 'updateMessage',
            chatId: chat.id,
            id: msgId,
            message: { content: { todo: mapGoTodoToApiMediaTodo(res.todo) } },
          });
        }
      }
      return { handled: true, value: true };
    }

    case 'toggleTodoCompleted': {
      const chat: ApiChat = p?.chat;
      const msgId = Number(p?.messageId || 0);
      const goMsgId = chat?.id && msgId ? tgMsgNumToGoId(chat.id, msgId) : undefined;
      if (goMsgId) {
        const res = await fdbClient.apiFetch<{ todo?: any }>(`/api/v1/todos/${encodeURIComponent(goMsgId)}/toggle`, {
          method: 'POST',
          body: JSON.stringify({
            completed_ids: Array.isArray(p?.completedIds) ? p.completedIds : [],
            incompleted_ids: Array.isArray(p?.incompletedIds) ? p.incompletedIds : [],
          }),
        }).catch(() => undefined);
        if (res?.todo) {
          fdbClient.emit({
            '@type': 'updateMessage',
            chatId: chat.id,
            id: msgId,
            message: { content: { todo: mapGoTodoToApiMediaTodo(res.todo) } },
          });
        }
      }
      return { handled: true, value: true };
    }

    // ==================== 7. Customer Service Quick Replies ====================
    case 'fetchQuickReplies': {
      if (!fdbFeatureFlags.isAllowed('allow_quick_replies')) {
        return { handled: true, value: { quickReplies: {}, messages: [] } };
      }
      const res = await fdbClient.apiFetch<{ quick_replies?: any[]; replies?: any[] }>('/api/v1/quick-replies')
        .catch(() => ({ quick_replies: [], replies: [] }));
      const quickReplies: Record<number, any> = {};
      const messages: ApiMessage[] = [];
      quickReplyCache.clear();
      const myTgId = meUid ? goUserIdToTgId(meUid) : '1';
      const rawReplies = Array.isArray(res?.quick_replies) ? res.quick_replies : (res?.replies || []);
      rawReplies.forEach((qr: any, idx: number) => {
        const numId = idx + 1;
        const msgId = 900000 + numId;
        const shortcut = String(qr.shortcut || qr.title || `reply${numId}`);
        const text = String(qr.text || qr.content || '');
        quickReplyCache.set(numId, { id: String(qr.id || numId), shortcut, text });
        quickReplies[numId] = {
          id: numId,
          shortcut,
          topMessageId: msgId,
        };
        messages.push({
          id: msgId,
          chatId: myTgId,
          content: { text: { text } },
          date: isoToUnixSec(qr.created_at),
          isOutgoing: true,
          senderId: myTgId,
          quickReplyShortcutId: numId,
        } as any);
      });
      return { handled: true, value: { quickReplies, messages } };
    }

    case 'sendQuickReply': {
      if (!fdbFeatureFlags.isAllowed('allow_quick_replies')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用快捷回复功能', isSlowMode: false } });
        return { handled: true, value: false };
      }
      const chat: ApiChat = p?.chat;
      const shortcutId = Number(p?.shortcutId || 0);
      const entry = quickReplyCache.get(shortcutId);
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (peer && entry?.text) {
        const sendRes = await fdbClient.apiFetch<{ message?: GoAuditMessage }>('/api/v1/messages/send', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            payload: { type: 1, text: entry.text },
          }),
        }).catch(() => undefined);
        if (sendRes?.message) {
          const apiMsg = mapGoAuditMessageToApiMessage(sendRes.message, chat.id, meUid, peer.channelType === 2 ? peer.channelId : undefined);
          fdbClient.rememberMessage(chat.id, apiMsg, sendRes.message);
          fdbClient.emit({ '@type': 'newMessage', chatId: chat.id, id: apiMsg.id, message: apiMsg });
        }
      }
      return { handled: true, value: true };
    }

    // ==================== 8. Shareable Chat Folder Invites ====================
    case 'fetchChatlistInvites': {
      if (!fdbFeatureFlags.isAllowed('allow_shared_folders')) {
        return { handled: true, value: { invites: [] } };
      }
      const rawFolderId = p?.folderId !== undefined && p?.folderId !== null ? String(p.folderId).trim() : '';
      const resolvedGoFolderId = resolveGoFolderId(p?.folderId);
      const folderId = resolvedGoFolderId || rawFolderId;
      const path = folderId
        ? `/api/v1/chatlists/invites?folder_id=${encodeURIComponent(folderId)}`
        : '/api/v1/chatlists/invites';
      const res = await fdbClient.apiFetch<{ invites?: any[] }>(path).catch(() => ({ invites: [] }));
      const origin = typeof window !== 'undefined' ? window.location.origin : '';
      const invites = (res?.invites || []).map((inv: any) => ({
        title: inv.title || '共享文件夹',
        url: `${origin}/#addlist/${inv.slug}`,
        peerIds: (inv.group_ids || inv.peer_ids || []).map((gid: string) => (
          gid.startsWith('g_') ? goGroupIdToTgId(gid) : goUserIdToTgId(gid)
        )),
      }));
      return { handled: true, value: { invites } };
    }

    case 'createChalistInvite':
    case 'createChatlistInvite': {
      if (!fdbFeatureFlags.isAllowed('allow_shared_folders')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用共享文件夹链接功能', isSlowMode: false } });
        return { handled: true, value: undefined };
      }
      const peers: ApiChat[] = p?.peers || [];
      const groupIds = peers.map((c) => tgIdToGoGroupId(c.id)).filter(Boolean) as string[];
      if (!groupIds.length) return { handled: true, value: undefined };
      const title = String(p?.title || '共享文件夹');
      const resolvedGoFolderId = resolveGoFolderId(p?.folderId);
      const folderIdPayload = resolvedGoFolderId || String(p?.folderId || '').trim();
      const res = await fdbClient.apiFetch<{ invite?: any }>('/api/v1/chatlists/invites', {
        method: 'POST',
        body: JSON.stringify({
          folder_id: folderIdPayload,
          title,
          group_ids: groupIds,
        }),
      }).catch(() => undefined);
      if (!res?.invite) return { handled: true, value: undefined };
      const origin = typeof window !== 'undefined' ? window.location.origin : '';
      const filter: Partial<ApiChatFolder> = {
        id: Number(p?.folderId || 2),
        isChatList: true,
        hasMyInvites: true,
      };
      return {
        handled: true,
        value: {
          filter,
          invite: {
            title: res.invite.title,
            url: `${origin}/#addlist/${res.invite.slug}`,
            peerIds: (res.invite.group_ids || []).map((gid: string) => goGroupIdToTgId(gid)),
          },
        },
      };
    }

    case 'editChatlistInvite': {
      if (!fdbFeatureFlags.isAllowed('allow_shared_folders')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用共享文件夹链接功能', isSlowMode: false } });
        return { handled: true, value: undefined };
      }
      const slug = String(p?.slug || '').replace(/^.*addlist\//, '').trim();
      if (!slug) return { handled: true, value: undefined };
      const peers: ApiChat[] = Array.isArray(p?.peers) ? p.peers : [];
      const goPeerIds = peers
        .map((c) => tgIdToGoGroupId(c?.id) || tgIdToGoUserId(c?.id))
        .filter(Boolean) as string[];
      const title = p?.title !== undefined ? String(p.title) : undefined;
      const res = await fdbClient.apiFetch<{ invite?: any }>(
        `/api/v1/chatlists/invites/${encodeURIComponent(slug)}`,
        {
          method: 'PATCH',
          body: JSON.stringify({
            ...(title !== undefined ? { title } : {}),
            group_ids: goPeerIds,
            peers: goPeerIds,
            peer_ids: goPeerIds,
          }),
        },
      ).catch(() => undefined);
      const origin = typeof window !== 'undefined' ? window.location.origin : '';
      const inv = res?.invite;
      const rawPeerIds: string[] = Array.isArray(inv?.peer_ids)
        ? inv.peer_ids
        : (Array.isArray(inv?.group_ids) ? inv.group_ids : []);
      const mappedPeerIds = rawPeerIds.length
        ? rawPeerIds.map((pid: string) => (pid.startsWith('g_') ? goGroupIdToTgId(pid) : goUserIdToTgId(pid)))
        : peers.map((c) => c.id);
      return {
        handled: true,
        value: {
          title: inv?.title || title || '共享文件夹',
          url: `${origin}/#addlist/${inv?.slug || slug}`,
          peerIds: mappedPeerIds,
        },
      };
    }

    case 'leaveChatlist': {
      if (!fdbFeatureFlags.isAllowed('allow_shared_folders')) {
        return { handled: true, value: false };
      }
      const folderId = Number(p?.folderId || 0);
      const resolvedGoFolderId = resolveGoFolderId(p?.folderId ?? folderId);
      const folderIdPayload = resolvedGoFolderId ?? folderId;
      const peers: ApiChat[] = Array.isArray(p?.peers) ? p.peers : [];
      const leavePeers = peers
        .map((c) => tgIdToGoGroupId(c?.id) || tgIdToGoUserId(c?.id))
        .filter(Boolean) as string[];
      await fdbClient.apiFetch('/api/v1/chatlists/leave', {
        method: 'POST',
        body: JSON.stringify({
          folder_id: folderIdPayload,
          leave_peers: leavePeers.length > 0,
          group_ids: leavePeers,
        }),
      }).catch(() => undefined);
      if (folderId > 0) {
        deleteGoFolderIdMapping(folderId);
        fdbClient.emit({ '@type': 'updateChatFolder', id: folderId, folder: undefined });
      }
      for (const peerChat of peers) {
        const gid = tgIdToGoGroupId(peerChat?.id);
        if (gid) {
          fdbClient.groupsById.delete(gid);
          fdbClient.emit({ '@type': 'updateChatLeave', id: peerChat.id });
        }
      }
      return { handled: true, value: true };
    }

    case 'checkChatlistInvite': {
      if (!fdbFeatureFlags.isAllowed('allow_shared_folders')) {
        return { handled: true, value: undefined };
      }
      const slug = String(p?.slug || '').replace(/^.*addlist\//, '').trim();
      if (!slug) return { handled: true, value: undefined };
      const res = await fdbClient.apiFetch<{ invite?: any }>(`/api/v1/chatlists/invites/${encodeURIComponent(slug)}`).catch(() => undefined);
      if (!res?.invite) return { handled: true, value: undefined };
      return {
        handled: true,
        value: {
          invite: {
            slug: res.invite.slug,
            title: { text: res.invite.title || '共享文件夹' },
            peerIds: (res.invite.group_ids || []).map((gid: string) => goGroupIdToTgId(gid)),
          },
        },
      };
    }

    case 'joinChatlistInvite': {
      if (!fdbFeatureFlags.isAllowed('allow_shared_folders')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用共享文件夹链接功能', isSlowMode: false } });
        return { handled: true, value: false };
      }
      const slug = String(p?.slug || '').replace(/^.*addlist\//, '').trim();
      if (!slug) return { handled: true, value: false };
      await fdbClient.apiFetch(`/api/v1/chatlists/invites/${encodeURIComponent(slug)}/join`, { method: 'POST' });
      return { handled: true, value: true };
    }

    case 'deleteChatlistInvite': {
      if (!fdbFeatureFlags.isAllowed('allow_shared_folders')) {
        return { handled: true, value: false };
      }
      const slug = String(p?.slug || '').replace(/^.*addlist\//, '').trim();
      if (slug) {
        await fdbClient.apiFetch(`/api/v1/chatlists/invites/${encodeURIComponent(slug)}`, { method: 'DELETE' }).catch(() => undefined);
      }
      return { handled: true, value: true };
    }

    // ==================== 9. Channel & Group Analytics Statistics (LovelyChart) ====================
    case 'fetchChannelStatistics':
    case 'fetchGroupStatistics': {
      if (!fdbFeatureFlags.isAllowed('allow_channel_stats')) {
        return { handled: true, value: undefined };
      }
      const chat: ApiChat = p?.chat;
      const groupId = tgIdToGoGroupId(chat?.id);
      if (!groupId) return { handled: true, value: undefined };
      const res = await fdbClient.apiFetch<{ statistics?: any }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/statistics`,
      ).catch(() => undefined);
      const st = res?.statistics;
      if (!st) return { handled: true, value: undefined };

      const dailyPts: any[] = Array.isArray(st.messages_per_day) ? st.messages_per_day : [];
      const msgSeries = dailyPts.map((pt) => ({ date: String(pt.date || ''), value: Number(pt.messages || 0) }));
      const viewSeries = dailyPts.map((pt) => ({ date: String(pt.date || ''), value: Number(pt.views || 0) }));
      const senderSeries = dailyPts.map((pt) => ({ date: String(pt.date || ''), value: Number(pt.senders || 0) }));

      const growthGraph: TypeStatisticsGraph = buildLovelyLineGraph(senderSeries, '活跃成员', '#4ecc5e', 'line');
      const messagesGraph: TypeStatisticsGraph = buildLovelyLineGraph(msgSeries, '日消息数', '#389ce9', 'bar');
      const viewsGraph: TypeStatisticsGraph = buildLovelyLineGraph(viewSeries, '日浏览量', '#f59e0b', 'line');
      const topHoursGraph: TypeStatisticsGraph = buildHourlyGraph(st.hourly_activity || []);
      const emptyLangGraph: TypeStatisticsGraph = buildLovelyLineGraph(msgSeries, '简体中文', '#60a5fa', 'area');
      const nowSec = Math.floor(Date.now() / 1000);
      const totalMsgs = Number(st.total_messages || 0);
      const totalViews = Number(st.total_views || 0);
      const activeSenders = Number(st.active_senders_7d || 0);
      const memberCount = Number(st.member_count || 1);

      if (fnName === 'fetchGroupStatistics') {
        return {
          handled: true,
          value: {
            stats: {
              type: 'group',
              growthGraph,
              membersGraph: growthGraph,
              topHoursGraph,
              languagesGraph: emptyLangGraph,
              messagesGraph,
              actionsGraph: viewsGraph,
              period: { minDate: nowSec - 30 * 86400, maxDate: nowSec },
              members: buildOverviewItem(memberCount, Math.max(1, memberCount - 1)),
              viewers: buildOverviewItem(Math.max(activeSenders, 1), 1),
              messages: buildOverviewItem(totalMsgs, Math.max(1, Math.floor(totalMsgs / 2))),
              posters: buildOverviewItem(activeSenders, Math.max(1, activeSenders)),
            },
          },
        };
      }

      const avgViews = totalMsgs > 0 ? Math.max(1, Math.round(totalViews / totalMsgs)) : 1;
      return {
        handled: true,
        value: {
          stats: {
            type: 'channel',
            growthGraph,
            followersGraph: growthGraph,
            muteGraph: growthGraph,
            topHoursGraph,
            interactionsGraph: viewsGraph,
            viewsBySourceGraph: messagesGraph,
            newFollowersBySourceGraph: growthGraph,
            languagesGraph: emptyLangGraph,
            followers: buildOverviewItem(memberCount, Math.max(1, memberCount - 1)),
            viewsPerPost: buildOverviewItem(avgViews, avgViews),
            sharesPerPost: buildOverviewItem(0, 0),
            enabledNotifications: { part: memberCount, total: Math.max(1, memberCount), percentage: '100.0' },
            reactionsPerPost: buildOverviewItem(0, 0),
            viewsPerStory: buildOverviewItem(0, 0),
            sharesPerStory: buildOverviewItem(0, 0),
            reactionsPerStory: buildOverviewItem(0, 0),
            recentPosts: [],
          },
          users: [],
        },
      };
    }

    case 'fetchMessageStatistics': {
      const chat: ApiChat = p?.chat;
      const goMsgId = chat?.id && p?.messageId ? tgMsgNumToGoId(chat.id, Number(p.messageId)) : undefined;
      if (!goMsgId) return { handled: true, value: undefined };
      const res = await fdbClient.apiFetch<{ views_count?: number; views_series?: any[] }>(
        `/api/v1/messages/${encodeURIComponent(goMsgId)}/statistics`,
      ).catch(() => undefined);
      if (!res) return { handled: true, value: undefined };
      return {
        handled: true,
        value: {
          viewsGraph: buildLovelyLineGraph(res.views_series || [], '浏览量', '#389ce9', 'line'),
          viewsCount: Number(res.views_count || 1),
        },
      };
    }

    case 'fetchMessagePublicForwards': {
      return { handled: true, value: { forwards: [], count: 0 } };
    }

    // ==================== 10. 24h Dynamic Stories (Moments) ====================
    case 'fetchAllStories': {
      if (!fdbFeatureFlags.isAllowed('allow_stories')) {
        return {
          handled: true,
          value: { peerStories: {}, state: 'fdb_v34_empty', stealthMode: {} },
        };
      }
      const isHiddenReq = Boolean(p?.isHidden);
      const feedPath = isHiddenReq ? '/api/v1/stories/feed?hidden=true' : '/api/v1/stories/feed';
      const [res] = await Promise.all([
        fdbClient.apiFetch<{
          stories?: any[];
          hidden_owner_uids?: string[];
          hidden_peer_uids?: string[];
          close_friend_uids?: string[];
        }>(feedPath).catch(() => ({
          stories: [] as any[],
          hidden_owner_uids: undefined,
          hidden_peer_uids: undefined,
          close_friend_uids: undefined,
        })),
        !isHiddenReq ? syncStoryCloseFriendsCache(meUid) : Promise.resolve(),
      ]);

      if (!isHiddenReq && Array.isArray(res?.close_friend_uids)) {
        setKnownCloseFriends(res.close_friend_uids);
      }
      const rawHiddenUids = Array.isArray(res?.hidden_owner_uids)
        ? res.hidden_owner_uids
        : (Array.isArray(res?.hidden_peer_uids) ? res.hidden_peer_uids : undefined);
      const hiddenUidSet = new Set<string>(
        rawHiddenUids
          ? rawHiddenUids.map((u) => String(u || '').trim()).filter(Boolean)
          : [],
      );
      if (!isHiddenReq && rawHiddenUids) {
        setKnownStoriesHiddenUids(Array.from(hiddenUidSet));
      }

      const peerStories: Record<string, ApiPeerStories> = {};
      for (const st of res?.stories || []) {
        if (!st.user_uid) continue;
        const isPeerHidden = Boolean(
          st.stories_hidden
          || st.are_stories_hidden
          || hiddenUidSet.has(st.user_uid),
        );
        // Guard against older servers that ignore `?hidden=true`: only treat explicitly hidden peers as archived
        if (isHiddenReq && !isPeerHidden) continue;
        if (isPeerHidden) {
          markStoriesHiddenUid(st.user_uid, true);
        }
        const existingUser = fdbClient.usersByUid.get(st.user_uid) as GoUser | undefined;
        if (!existingUser) {
          const stub: GoUser = {
            uid: st.user_uid,
            username: st.username || st.user_uid,
            nickname: st.nickname || st.username || st.user_uid,
            avatar_url: st.avatar_url,
            role: 'member',
            ...(isPeerHidden ? { are_stories_hidden: true } : {}),
          };
          fdbClient.usersByUid.set(stub.uid, stub);
          const mappedU = mapGoUserToApiUser(stub, meUid);
          fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: mappedU.user, fullInfo: mappedU.fullInfo });
        } else if (isPeerHidden && !existingUser.are_stories_hidden) {
          existingUser.are_stories_hidden = true;
          const mappedU = mapGoUserToApiUser(existingUser, meUid);
          fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: { areStoriesHidden: true } });
        }
        const apiStory = mapGoStoryToApiStory(st, meUid);
        const bucket = peerStories[apiStory.peerId] || {
          byId: {},
          orderedIds: [],
          profileIds: [],
          lastUpdatedAt: 0,
        };
        bucket.byId[apiStory.id] = apiStory;
        bucket.orderedIds.push(apiStory.id);
        if (apiStory.isInProfile) bucket.profileIds.push(apiStory.id);
        bucket.lastUpdatedAt = Math.max(bucket.lastUpdatedAt || 0, apiStory.date);
        if (st.viewed_by_me) {
          bucket.lastReadId = Math.max(bucket.lastReadId || 0, apiStory.id);
        }
        peerStories[apiStory.peerId] = bucket;
      }
      return {
        handled: true,
        value: {
          peerStories,
          hasMore: undefined,
          state: `fdb_stories_${isHiddenReq ? 'hidden_' : ''}${Date.now()}`,
          stealthMode: {},
        },
      };
    }

    case 'fetchPeerStories': {
      const uid = p?.peer?.id ? tgIdToGoUserId(p.peer.id) : meUid;
      if (!uid || !fdbFeatureFlags.isAllowed('allow_stories')) {
        return { handled: true, value: { stories: {}, lastReadStoryId: undefined } };
      }
      const res = await fdbClient.apiFetch<{ stories?: any[] }>(`/api/v1/stories/peer/${encodeURIComponent(uid)}`).catch(() => ({ stories: [] }));
      const stories: Record<number, ApiStory> = {};
      let lastReadStoryId: number | undefined;
      for (const st of res?.stories || []) {
        const mapped = mapGoStoryToApiStory(st, meUid);
        stories[mapped.id] = mapped;
        if (st.viewed_by_me) lastReadStoryId = Math.max(lastReadStoryId || 0, mapped.id);
      }
      return { handled: true, value: { stories, lastReadStoryId } };
    }

    case 'fetchPeerStoriesByIds': {
      const uid = p?.peer?.id ? tgIdToGoUserId(p.peer.id) : meUid;
      const reqIds: number[] = p?.ids || [];
      if (!uid) return { handled: true, value: { stories: {} } };
      const res = await fdbClient.apiFetch<{ stories?: any[] }>(`/api/v1/stories/peer/${encodeURIComponent(uid)}`).catch(() => ({ stories: [] }));
      const stories: Record<number, any> = {};
      const byNum = new Map<number, ApiStory>();
      for (const st of res?.stories || []) {
        const mapped = mapGoStoryToApiStory(st, meUid);
        byNum.set(mapped.id, mapped);
      }
      for (const id of reqIds) {
        stories[id] = byNum.get(id) || { id, peerId: p.peer.id, isDeleted: true };
      }
      return { handled: true, value: { stories } };
    }

    case 'fetchStoriesArchive': {
      if (!fdbFeatureFlags.isAllowed('allow_stories')) {
        return { handled: true, value: { count: 0, stories: {}, pinnedIds: [] } };
      }
      const res = await fdbClient.apiFetch<{ stories?: any[] }>('/api/v1/stories/archive').catch(() => ({ stories: [] }));
      const stories: Record<number, ApiStory> = {};
      const pinnedIds: number[] = [];
      for (const st of res?.stories || []) {
        const mapped = mapGoStoryToApiStory(st, meUid);
        stories[mapped.id] = mapped;
        if (mapped.isInProfile) pinnedIds.push(mapped.id);
      }
      return { handled: true, value: { count: Object.keys(stories).length, stories, pinnedIds } };
    }

    case 'fetchPeerProfileStories': {
      if (!fdbFeatureFlags.isAllowed('allow_stories')) {
        return { handled: true, value: { count: 0, stories: {}, pinnedIds: [] } };
      }
      const uid = p?.peer?.id ? tgIdToGoUserId(p.peer.id) : meUid;
      if (!uid) {
        return { handled: true, value: { count: 0, stories: {}, pinnedIds: [] } };
      }
      const res = await fdbClient.apiFetch<{ stories?: any[] }>(
        `/api/v1/stories/peer/${encodeURIComponent(uid)}`,
      ).catch(() => ({ stories: [] }));
      const stories: Record<number, ApiStory> = {};
      const pinnedIds: number[] = [];
      for (const st of res?.stories || []) {
        const mapped = mapGoStoryToApiStory(st, meUid);
        stories[mapped.id] = mapped;
        if (mapped.isInProfile) pinnedIds.push(mapped.id);
      }
      return { handled: true, value: { count: Object.keys(stories).length, stories, pinnedIds } };
    }

    case 'fetchCanPostStory': {
      if (!fdbFeatureFlags.isAllowed('allow_stories')) {
        return { handled: true, value: { type: 'error', error: '管理员暂未开启 24 小时动态功能' } };
      }
      return { handled: true, value: { type: 'allowed' } };
    }

    case 'fetchChatsToPostStories': {
      return { handled: true, value: [] };
    }

    case 'postStory': {
      if (!fdbFeatureFlags.isAllowed('allow_stories')) {
        return { handled: true, value: { error: '管理员暂未开启 24 小时动态功能' } };
      }
      const media = p?.media;
      const rawFwdStoryNum = Number(
        p?.fwdFrom?.storyId
        || p?.forwardFromStoryId
        || p?.fwdFromStory
        || 0,
      );
      const explicitRepostId = typeof p?.repostStoryId === 'string' && p.repostStoryId.trim()
        ? p.repostStoryId.trim()
        : (typeof p?.repost_story_id === 'string' && p.repost_story_id.trim()
          ? p.repost_story_id.trim()
          : '');
      let repostStoryId = explicitRepostId
        || (rawFwdStoryNum > 0 ? (numStoryIdToGo(rawFwdStoryNum) || String(rawFwdStoryNum)) : '');
      if (!repostStoryId && media?.type === 'repost') {
        const mediaIdStr = String(media.photo?.id || media.video?.id || '');
        const match = mediaIdStr.match(/^fdbst(?:ph|vid)_(\d+)/);
        if (match) {
          const parsedNum = Number(match[1]);
          repostStoryId = numStoryIdToGo(parsedNum) || String(parsedNum);
        }
      }
      const isRepost = Boolean(
        media?.type === 'repost'
        || p?.fwdFrom?.storyId
        || p?.forwardFromId
        || p?.forwardFromStoryId
        || repostStoryId,
      );

      let uploadedMedia: UploadedStoryMedia | undefined;
      if (isRepost) {
        if (!repostStoryId) {
          return { handled: true, value: { error: '原动态不存在或已过期，无法转发' } };
        }
      } else if (media?.type === 'upload' && media.attachment?.blobUrl) {
        try {
          const uploadRes = await uploadStoryMediaAttachment(media.attachment, onProgress);
          if (uploadRes.canceled) {
            return { handled: true, value: { error: 'USER_CANCELED' } };
          }
          if (uploadRes.error || !uploadRes.media?.mediaUrl) {
            return { handled: true, value: { error: uploadRes.error || '请先选择要发布的图片或视频' } };
          }
          uploadedMedia = uploadRes.media;
        } catch (err: any) {
          return { handled: true, value: { error: err?.message || '动态媒体上传失败，请稍后重试' } };
        }
      } else {
        return { handled: true, value: { error: '请先选择要发布的图片或视频' } };
      }

      const privVis = p?.privacy?.visibility;
      const privacyStr = privVis === 'contacts'
        ? 'contacts'
        : privVis === 'closeFriends'
          ? 'close_friends'
          : privVis === 'nobody'
            ? 'selected'
            : 'everybody';
      const allowUserIds: string[] = Array.isArray(p?.privacy?.allowedUsers)
        ? p.privacy.allowedUsers
          .map((u: any) => tgIdToGoUserId(String(u?.id || u || '')))
          .filter((x: string | undefined): x is string => Boolean(x))
        : [];
      const blockUserIds: string[] = Array.isArray(p?.privacy?.blockedUsers)
        ? p.privacy.blockedUsers
          .map((u: any) => tgIdToGoUserId(String(u?.id || u || '')))
          .filter((x: string | undefined): x is string => Boolean(x))
        : [];
      const ttlHours = p?.period ? Math.max(6, Math.round(Number(p.period) / 3600)) : 24;
      const forceNoForwards = fdbFeatureFlags.isAllowed('global_protect_content')
        || !fdbFeatureFlags.isAllowed('allow_media_download');
      const noForwards = forceNoForwards
        ? true
        : (p?.isNoForwards !== undefined ? Boolean(p.isNoForwards) : fdbFeatureFlags.getStoryDefaultNoForwards());
      const serverEntities = Array.isArray(p?.caption?.entities) && p.caption.entities.length > 0
        ? apiEntitiesToServerEntities(p.caption.entities)
        : [];
      const entitiesJson = serverEntities.length > 0
        ? JSON.stringify(serverEntities)
        : undefined;
      const rawFwdPeerId = String(p?.fwdFrom?.peer?.id || p?.forwardFromId || '').trim();
      const fwdFromUid = rawFwdPeerId
        ? (tgIdToGoUserId(rawFwdPeerId) || (rawFwdPeerId.startsWith('u_') ? rawFwdPeerId : undefined))
        : undefined;

      const reqBody: Record<string, any> = {
        caption: p?.caption?.text || '',
        ...(entitiesJson ? { entities_json: entitiesJson } : {}),
        privacy: privacyStr,
        ...(allowUserIds.length ? { allow_user_ids: allowUserIds } : {}),
        ...(blockUserIds.length ? { block_user_ids: blockUserIds } : {}),
        ttl_hours: ttlHours,
        is_pinned: Boolean(p?.isPinned),
        noforwards: noForwards,
      };
      if (isRepost) {
        reqBody.repost_story_id = repostStoryId;
        if (fwdFromUid) reqBody.repost_from_uid = fwdFromUid;
      } else if (uploadedMedia) {
        reqBody.media_url = uploadedMedia.mediaUrl;
        if (uploadedMedia.mediaFileId) reqBody.media_file_id = uploadedMedia.mediaFileId;
        reqBody.media_type = uploadedMedia.mediaType;
        if (uploadedMedia.thumbUrl) reqBody.thumb_url = uploadedMedia.thumbUrl;
        if (uploadedMedia.thumbFileId) reqBody.thumb_file_id = uploadedMedia.thumbFileId;
        if (uploadedMedia.durationMs > 0) {
          reqBody.duration_ms = uploadedMedia.durationMs;
          reqBody.duration = Math.max(1, Math.round(uploadedMedia.durationMs / 1000));
        }
        if (uploadedMedia.width > 0) reqBody.width = uploadedMedia.width;
        if (uploadedMedia.height > 0) reqBody.height = uploadedMedia.height;
      }

      try {
        const res = await fdbClient.apiFetch<{ story?: any }>('/api/v1/stories', {
          method: 'POST',
          body: JSON.stringify(reqBody),
        });
        if (!res?.story) return { handled: true, value: { error: '发布动态失败' } };
        const apiStory = mapGoStoryToApiStory(res.story, meUid);
        const mediaId = apiStory.content.photo?.id || apiStory.content.video?.id;
        if (isRepost) {
          fdbClient.emit({ '@type': 'updateStory', peerId: apiStory.peerId, story: apiStory } as any);
        }
        if (onProgress) onProgress(1);
        return { handled: true, value: { storyId: apiStory.id, mediaId, story: apiStory } };
      } catch (err: any) {
        const status = Number(err?.status || 0);
        const errCode = String(err?.code || err?.data?.code || '').toUpperCase();
        const rawMsg = String(err?.message || '');
        if (
          errCode === 'STORY_FORWARDS_RESTRICTED'
          || rawMsg.includes('STORY_FORWARDS_RESTRICTED')
          || (status === 403 && isRepost && (!rawMsg || !/[\u4e00-\u9fa5]/.test(rawMsg)))
        ) {
          return {
            handled: true,
            value: { error: '该动态已禁止转发' },
          };
        }
        if (status === 429 || rawMsg.includes('STORIES_TOO_MUCH') || rawMsg.includes('limit')) {
          const dailyLimit = fdbFeatureFlags.getStoryDailyLimit();
          return {
            handled: true,
            value: {
              error: rawMsg && /[\u4e00-\u9fa5]/.test(rawMsg)
                ? rawMsg
                : `今日发布动态已达上限（每日最多 ${dailyLimit} 条），请明天再试`,
            },
          };
        }
        return {
          handled: true,
          value: { error: rawMsg || '发布动态失败，请稍后重试' },
        };
      }
    }

    case 'deleteStory': {
      const goStoryId = numStoryIdToGo(Number(p?.storyId || 0));
      if (goStoryId) {
        await fdbClient.apiFetch(`/api/v1/stories/${encodeURIComponent(goStoryId)}`, { method: 'DELETE' }).catch(() => undefined);
      }
      return { handled: true, value: true };
    }

    case 'deleteCanceledStory': {
      const goStoryId = numStoryIdToGo(Number(p?.storyId || 0));
      if (goStoryId) {
        await fdbClient.apiFetch(`/api/v1/stories/${encodeURIComponent(goStoryId)}`, { method: 'DELETE' }).catch(() => undefined);
      }
      return { handled: true, value: { isDeleted: true } };
    }

    case 'toggleStoryInProfile': {
      const numId = Number(p?.storyId || 0);
      const goStoryId = numStoryIdToGo(numId);
      if (!goStoryId) return { handled: true, value: [] };
      const res = await fdbClient.apiFetch<{ story?: any }>(`/api/v1/stories/${encodeURIComponent(goStoryId)}`, {
        method: 'PATCH',
        body: JSON.stringify({ is_pinned: Boolean(p?.isInProfile) }),
      }).catch(() => undefined);
      if (!res) return { handled: true, value: [] };
      if (res.story) {
        const mapped = mapGoStoryToApiStory(res.story, meUid);
        fdbClient.emit({ '@type': 'updateStory', peerId: mapped.peerId, story: mapped } as any);
      }
      return { handled: true, value: [numId] };
    }

    case 'toggleStoryPinnedToTop': {
      return { handled: true, value: true };
    }

    case 'editStory': {
      const numId = Number(p?.storyId || 0);
      const goStoryId = numStoryIdToGo(numId);
      if (!goStoryId) return { handled: true, value: { error: '动态不存在或已过期' } };
      const body: Record<string, any> = {};
      if (p?.media?.type === 'upload' && p.media.attachment) {
        try {
          const uploadRes = await uploadStoryMediaAttachment(p.media.attachment, onProgress);
          if (uploadRes.canceled) {
            return { handled: true, value: undefined };
          }
          if (uploadRes.error || !uploadRes.media?.mediaUrl) {
            return { handled: true, value: { error: uploadRes.error || '上传编辑后的动态媒体失败' } };
          }
          const uploadedMedia = uploadRes.media;
          body.media_url = uploadedMedia.mediaUrl;
          if (uploadedMedia.mediaFileId) body.media_file_id = uploadedMedia.mediaFileId;
          body.media_type = uploadedMedia.mediaType;
          if (uploadedMedia.thumbUrl) body.thumb_url = uploadedMedia.thumbUrl;
          if (uploadedMedia.thumbFileId) body.thumb_file_id = uploadedMedia.thumbFileId;
          if (uploadedMedia.durationMs > 0) {
            body.duration_ms = uploadedMedia.durationMs;
            body.duration = Math.max(1, Math.round(uploadedMedia.durationMs / 1000));
          }
          if (uploadedMedia.width > 0) body.width = uploadedMedia.width;
          if (uploadedMedia.height > 0) body.height = uploadedMedia.height;
        } catch (err: any) {
          return { handled: true, value: { error: err?.message || '上传编辑后的动态媒体失败' } };
        }
      }
      if (p?.caption !== undefined) {
        body.caption = p.caption?.text ?? '';
        const editServerEntities = Array.isArray(p.caption?.entities) && p.caption.entities.length > 0
          ? apiEntitiesToServerEntities(p.caption.entities)
          : [];
        body.entities_json = editServerEntities.length > 0
          ? JSON.stringify(editServerEntities)
          : '';
      }
      if (p?.isPinned !== undefined) body.is_pinned = Boolean(p.isPinned);
      if (p?.isNoForwards !== undefined) body.noforwards = Boolean(p.isNoForwards);
      try {
        const res = await fdbClient.apiFetch<{ story?: any }>(`/api/v1/stories/${encodeURIComponent(goStoryId)}`, {
          method: 'PATCH',
          body: JSON.stringify(body),
        });
        let mediaId = res?.story?.media_file_id || String(numId);
        if (res?.story) {
          const mapped = mapGoStoryToApiStory(res.story, meUid);
          mediaId = mapped.content.photo?.id || mapped.content.video?.id || mediaId;
          fdbClient.emit({ '@type': 'updateStory', peerId: mapped.peerId, story: mapped } as any);
        }
        if (onProgress) onProgress(1);
        return { handled: true, value: { mediaId } };
      } catch (err: any) {
        return { handled: true, value: { error: err?.message || '更新动态失败' } };
      }
    }

    case 'editStoryPrivacy': {
      const numId = Number(p?.id || p?.storyId || 0);
      const goStoryId = numStoryIdToGo(numId);
      if (!goStoryId) return { handled: true, value: false };
      const privVis = p?.privacy?.visibility;
      const privacyStr = privVis === 'contacts'
        ? 'contacts'
        : privVis === 'closeFriends'
          ? 'close_friends'
          : privVis === 'nobody'
            ? 'selected'
            : 'everybody';
      const allowUserIds: string[] = Array.isArray(p?.privacy?.allowedUsers)
        ? p.privacy.allowedUsers
          .map((u: any) => tgIdToGoUserId(String(u?.id || u || '')))
          .filter((x: string | undefined): x is string => Boolean(x))
        : [];
      const blockUserIds: string[] = Array.isArray(p?.privacy?.blockedUsers)
        ? p.privacy.blockedUsers
          .map((u: any) => tgIdToGoUserId(String(u?.id || u || '')))
          .filter((x: string | undefined): x is string => Boolean(x))
        : [];
      const res = await fdbClient.apiFetch<{ story?: any }>(`/api/v1/stories/${encodeURIComponent(goStoryId)}`, {
        method: 'PATCH',
        body: JSON.stringify({
          privacy: privacyStr,
          allow_user_ids: allowUserIds,
          block_user_ids: blockUserIds,
        }),
      }).catch(() => undefined);
      if (res?.story) {
        const mapped = mapGoStoryToApiStory(res.story, meUid);
        fdbClient.emit({ '@type': 'updateStory', peerId: mapped.peerId, story: mapped } as any);
      }
      return { handled: true, value: Boolean(res) };
    }

    case 'fetchStoriesMaxIds': {
      if (!fdbFeatureFlags.isAllowed('allow_stories')) {
        return { handled: true, value: [] };
      }
      const peers: any[] = Array.isArray(p?.peers) ? p.peers : [];
      const uidByIndex = peers.map((peer) => (peer?.id ? tgIdToGoUserId(String(peer.id)) : undefined));
      const uniqueUids = Array.from(new Set(uidByIndex.filter((u): u is string => Boolean(u))));
      if (!uniqueUids.length) {
        return { handled: true, value: peers.map(() => ({ maxId: 0 })) };
      }
      const res = await fdbClient.apiFetch<{ max_ids?: Record<string, number | string> }>(
        `/api/v1/stories/max-ids?peer_ids=${encodeURIComponent(uniqueUids.join(','))}`,
      ).catch(() => ({ max_ids: {} as Record<string, number | string> }));
      const maxMap = res?.max_ids || {};
      const out = uidByIndex.map((uid) => {
        const rawVal = uid ? maxMap[uid] : 0;
        const maxId = typeof rawVal === 'number' ? rawVal : Number(rawVal || 0);
        return { maxId: Number.isFinite(maxId) && maxId > 0 ? maxId : 0 };
      });
      return { handled: true, value: out };
    }

    case 'fetchStoryLink': {
      const peer = p?.peer;
      const numId = Number(p?.storyId || 0);
      const username = peer?.usernames?.find((u: any) => u.isActive)?.username || peer?.username || '';
      if (!username || !Number.isFinite(numId) || numId <= 0) return { handled: true, value: undefined };
      const origin = (typeof window !== 'undefined' && /^https?:\/\//i.test(window.location?.origin || ''))
        ? window.location.origin.replace(/\/+$/, '')
        : 'https://aiwl2027.com';
      return { handled: true, value: `${origin}/u/${encodeURIComponent(username)}/s/${Math.trunc(numId)}` };
    }

    case 'viewStory':
    case 'markStoryRead': {
      const goStoryId = numStoryIdToGo(Number(p?.storyId || 0));
      if (goStoryId) {
        await fdbClient.apiFetch(`/api/v1/stories/${encodeURIComponent(goStoryId)}/view`, { method: 'POST' }).catch(() => undefined);
      }
      return { handled: true, value: true };
    }

    case 'sendStoryReaction': {
      if (!fdbFeatureFlags.isAllowed('allow_reactions')) {
        return { handled: true, value: false };
      }
      const goStoryId = numStoryIdToGo(Number(p?.storyId || 0));
      const emoji = serializeApiReactionToGoKey(p?.reaction);
      if (goStoryId) {
        await fdbClient.apiFetch(`/api/v1/stories/${encodeURIComponent(goStoryId)}/react`, {
          method: 'POST',
          body: JSON.stringify({ reaction: emoji }),
        }).catch(() => undefined);
      }
      return { handled: true, value: true };
    }

    case 'fetchStoryViewList': {
      const goStoryId = numStoryIdToGo(Number(p?.storyId || 0));
      if (!goStoryId) {
        return {
          handled: true,
          value: { views: [], nextOffset: undefined, viewsCount: 0, reactionsCount: 0 },
        };
      }
      const res = await fdbClient.apiFetch<{
        viewers?: any[];
        count?: number;
        views_count?: number;
        reactions_count?: number;
      }>(`/api/v1/stories/${encodeURIComponent(goStoryId)}/viewers`).catch(() => ({
        viewers: [],
        count: 0,
        views_count: 0,
        reactions_count: 0,
      }));
      const views = (res?.viewers || [])
        .map((v: any) => {
          const viewerUid = String(v.uid || v.viewer_uid || '').trim();
          if (!viewerUid) return undefined;
          const existing = fdbClient.usersByUid.get(viewerUid);
          const u: GoUser = {
            ...(existing || {}),
            uid: viewerUid,
            username: v.username || existing?.username || viewerUid,
            nickname: v.nickname || v.username || existing?.nickname || viewerUid,
            avatar_url: v.avatar_url || existing?.avatar_url,
            role: existing?.role || 'member',
          };
          fdbClient.usersByUid.set(u.uid, u);
          const mappedU = mapGoUserToApiUser(u, meUid);
          fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: mappedU.user, fullInfo: mappedU.fullInfo });
          return {
            type: 'user' as const,
            peerId: mappedU.user.id,
            date: isoToUnixSec(v.viewed_at),
            ...(v.reaction ? { reaction: { type: 'emoji' as const, emoticon: String(v.reaction) } } : {}),
          };
        })
        .filter(Boolean);
      const viewsCount = Number(res?.views_count ?? res?.count ?? views.length);
      const reactionsCount = Number(res?.reactions_count ?? views.filter((v: any) => Boolean(v.reaction)).length);
      return {
        handled: true,
        value: {
          views,
          nextOffset: undefined,
          viewsCount,
          reactionsCount,
        },
      };
    }

    case 'fetchStoriesViews': {
      const reqIds: number[] = Array.isArray(p?.storyIds) ? p.storyIds : [];
      const goIds = reqIds
        .map((id) => numStoryIdToGo(Number(id)))
        .filter((id): id is string => Boolean(id));
      if (!goIds.length) {
        return { handled: true, value: undefined };
      }
      const primaryGoId = goIds[0];
      let viewsCount = 0;
      let reactionsCount = 0;
      let recentViewerIds: string[] = [];

      const batchRes = await fdbClient.apiFetch<{
        views?: Array<{
          story_id?: string;
          views_count?: number;
          reactions_count?: number;
          recent_viewers?: any[];
        }>;
      }>(`/api/v1/stories/views?ids=${encodeURIComponent(goIds.join(','))}`).catch(() => undefined);

      const matched = batchRes?.views?.find((item) => item.story_id === primaryGoId) || batchRes?.views?.[0];
      if (matched) {
        viewsCount = Number(matched.views_count || 0);
        reactionsCount = Number(matched.reactions_count || 0);
        const recent = Array.isArray(matched.recent_viewers) ? matched.recent_viewers : [];
        for (const rv of recent) {
          const uid = typeof rv === 'string' ? rv : String(rv?.uid || rv?.viewer_uid || '').trim();
          if (!uid) continue;
          if (typeof rv === 'object' && rv) {
            const existing = fdbClient.usersByUid.get(uid);
            const u: GoUser = {
              ...(existing || {}),
              uid,
              username: rv.username || existing?.username || uid,
              nickname: rv.nickname || rv.username || existing?.nickname || uid,
              avatar_url: rv.avatar_url || existing?.avatar_url,
              role: existing?.role || 'member',
            };
            fdbClient.usersByUid.set(uid, u);
            const mappedU = mapGoUserToApiUser(u, meUid);
            fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: mappedU.user, fullInfo: mappedU.fullInfo });
            recentViewerIds.push(mappedU.user.id);
          } else {
            recentViewerIds.push(goUserIdToTgId(uid));
          }
        }
      } else {
        // Fallback to single-story viewers endpoint if batch endpoint is unavailable
        const singleRes = await fdbClient.apiFetch<{
          viewers?: any[];
          count?: number;
          views_count?: number;
          reactions_count?: number;
        }>(`/api/v1/stories/${encodeURIComponent(primaryGoId)}/viewers`).catch(() => undefined);
        if (!singleRes) {
          return { handled: true, value: undefined };
        }
        const viewers = Array.isArray(singleRes.viewers) ? singleRes.viewers : [];
        viewsCount = Number(singleRes.views_count ?? singleRes.count ?? viewers.length);
        reactionsCount = Number(singleRes.reactions_count ?? viewers.filter((v) => Boolean(v?.reaction)).length);
        recentViewerIds = viewers
          .slice(0, 3)
          .map((v) => {
            const uid = String(v?.uid || v?.viewer_uid || '').trim();
            if (!uid) return '';
            const existing = fdbClient.usersByUid.get(uid);
            const u: GoUser = {
              ...(existing || {}),
              uid,
              username: v.username || existing?.username || uid,
              nickname: v.nickname || v.username || existing?.nickname || uid,
              avatar_url: v.avatar_url || existing?.avatar_url,
              role: existing?.role || 'member',
            };
            fdbClient.usersByUid.set(uid, u);
            const mappedU = mapGoUserToApiUser(u, meUid);
            fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: mappedU.user, fullInfo: mappedU.fullInfo });
            return mappedU.user.id;
          })
          .filter(Boolean);
      }

      return {
        handled: true,
        value: {
          views: {
            hasViewers: true as const,
            viewsCount,
            reactionsCount,
            forwardsCount: 0,
            ...(recentViewerIds.length ? { recentViewerIds } : {}),
          },
        },
      };
    }

    case 'reportStory': {
      if (!fdbFeatureFlags.isAllowed('allow_user_reports')) {
        fdbClient.showToast('管理员已禁用举报功能');
        return { handled: true, value: undefined };
      }
      const numId = Number(p?.storyId || 0);
      const goStoryId = (numId > 0 ? numStoryIdToGo(numId) : undefined) || String(p?.storyId || '').trim();
      const rawPeerId = String(p?.peer?.id || p?.peerId || '').trim();
      const targetUid = rawPeerId
        ? (tgIdToGoUserId(rawPeerId) || (rawPeerId.startsWith('u_') ? rawPeerId : ''))
        : '';
      const reason = String(p?.reason || p?.option || 'spam').trim() || 'spam';
      const detail = String(p?.detail || p?.description || p?.message || '').trim();
      try {
        await fdbClient.apiFetch('/api/v1/reports', {
          method: 'POST',
          body: JSON.stringify({
            target_type: 'story',
            target_id: goStoryId,
            target_uid: targetUid,
            channel_id: targetUid,
            channel_type: 1,
            reason,
            detail,
            comment: detail,
          }),
        });
        return {
          handled: true,
          value: { result: { type: 'reported' as const }, error: undefined },
        };
      } catch (err: any) {
        fdbClient.showToast(err?.message || '举报提交失败，请稍后重试');
        return { handled: true, value: undefined };
      }
    }

    case 'saveCloseFriends': {
      const rawIds: any[] = Array.isArray(args[0])
        ? args[0]
        : (Array.isArray(p?.userIds)
          ? p.userIds
          : (Array.isArray(p?.user_ids) ? p.user_ids : []));
      const userIds = Array.from(new Set(
        rawIds
          .map((item) => {
            const raw = String(item?.id || item?.uid || item || '').trim();
            if (!raw) return undefined;
            return tgIdToGoUserId(raw) || (raw.startsWith('u_') ? raw : undefined);
          })
          .filter((uid): uid is string => Boolean(uid)),
      ));
      try {
        await fdbClient.apiFetch('/api/v1/stories/close-friends', {
          method: 'PUT',
          body: JSON.stringify({ user_ids: userIds }),
        });
        const cfSet = new Set(userIds);
        setKnownCloseFriends(userIds);
        fdbClient.usersByUid.forEach((cached, uid) => {
          (cached as GoUser).is_close_friend = cfSet.has(uid);
        });
        return { handled: true, value: true };
      } catch (err: any) {
        fdbClient.showToast(err?.message || '保存密友列表失败，请稍后重试');
        return { handled: true, value: false };
      }
    }

    case 'setStoriesBlocklist': {
      const rawPeers: any[] = Array.isArray(p?.peers)
        ? p.peers
        : (Array.isArray(p?.userIds)
          ? p.userIds
          : (Array.isArray(p?.user_ids) ? p.user_ids : []));
      const userIds = Array.from(new Set(
        rawPeers
          .map((item) => {
            const raw = String(item?.id || item?.uid || item || '').trim();
            if (!raw) return undefined;
            return tgIdToGoUserId(raw) || (raw.startsWith('u_') ? raw : undefined);
          })
          .filter((uid): uid is string => Boolean(uid)),
      ));
      try {
        await fdbClient.apiFetch('/api/v1/stories/blocklist', {
          method: 'PUT',
          body: JSON.stringify({ user_ids: userIds }),
        });
        return { handled: true, value: true };
      } catch (err: any) {
        fdbClient.showToast(err?.message || '保存动态屏蔽列表失败，请稍后重试');
        return { handled: true, value: false };
      }
    }

    case 'toggleStoriesHidden': {
      const rawPeerId = String(p?.peer?.id || p?.peerId || '').trim();
      const targetUid = rawPeerId
        ? (tgIdToGoUserId(rawPeerId) || (rawPeerId.startsWith('u_') ? rawPeerId : undefined))
        : undefined;
      const hidden = Boolean(p?.isHidden ?? p?.hidden);
      if (!targetUid) return { handled: true, value: false };
      try {
        await fdbClient.apiFetch(`/api/v1/stories/peers/${encodeURIComponent(targetUid)}/hidden`, {
          method: 'POST',
          body: JSON.stringify({ hidden }),
        });
        markStoriesHiddenUid(targetUid, hidden);
        const cached = fdbClient.usersByUid.get(targetUid) as GoUser | undefined;
        if (cached) {
          cached.are_stories_hidden = hidden;
        }
        return { handled: true, value: true };
      } catch (err: any) {
        fdbClient.showToast(err?.message || '更新动态隐藏状态失败，请稍后重试');
        return { handled: true, value: false };
      }
    }

    // ==================== 11. Multi-Person Group Voice/Video Calls (Unified SFU + WebRTC Mesh Fallback) ====================
    case 'createGroupCall': {
      if (!fdbFeatureFlags.isAllowed('allow_group_call')) {
        return { handled: true, value: undefined };
      }
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      if (!groupId) return { handled: true, value: undefined };
      const res = await fdbClient.apiFetch<{ call?: any }>(`/api/v1/groups/${encodeURIComponent(groupId)}/call`, {
        method: 'POST',
        body: JSON.stringify({ title: p?.title || '', is_video: Boolean(p?.isVideo) }),
      });
      if (!res?.call) return { handled: true, value: undefined };
      const apiCall = mapGoGroupCallToApiGroupCall(res.call, meUid);
      groupCallMesh.setActiveCallContext(apiCall.id, meUid, goUserIdToTgId(meUid), res.call.group_id || groupId);
      return { handled: true, value: apiCall };
    }

    case 'getGroupCall': {
      const callId = String(p?.call?.id || '');
      if (!callId) return { handled: true, value: undefined };
      const res = await fdbClient.apiFetch<{ call?: any }>(`/api/v1/calls/group/${encodeURIComponent(callId)}`).catch(() => undefined);
      if (!res?.call) return { handled: true, value: undefined };
      return { handled: true, value: { groupCall: mapGoGroupCallToApiGroupCall(res.call, meUid) } };
    }

    case 'joinGroupCall': {
      if (!fdbFeatureFlags.isAllowed('allow_group_call')) {
        return { handled: true, value: undefined };
      }
      const callId = String(p?.call?.id || '');
      if (!callId) return { handled: true, value: undefined };
      const res = await fdbClient.apiFetch<{ call?: any; sfu_enabled?: boolean }>(`/api/v1/calls/group/${encodeURIComponent(callId)}/join`, {
        method: 'POST',
        body: JSON.stringify({ is_muted: true, is_video_on: false }),
      }).catch(() => undefined);
      if (!res?.call) return { handled: true, value: undefined };
      const apiCall = mapGoGroupCallToApiGroupCall(res.call, meUid);
      const targetGroupId = String(res.call.group_id || tgIdToGoGroupId(apiCall.chatId || '') || '');
      groupCallMesh.setActiveCallContext(apiCall.id, meUid, goUserIdToTgId(meUid), targetGroupId);
      // Hydrate participants into store (Go GroupCallParticipant serializes `uid`)
      for (const part of res.call.participants || []) {
        const pUid = String(part?.uid || part?.user_uid || '').trim();
        if (pUid && !fdbClient.usersByUid.has(pUid)) {
          const stub: GoUser = {
            uid: pUid,
            username: part.username || pUid,
            nickname: part.nickname || part.username || pUid,
            avatar_url: part.avatar_url,
            role: 'member',
          };
          fdbClient.usersByUid.set(stub.uid, stub);
          const mappedU = mapGoUserToApiUser(stub, meUid);
          fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: mappedU.user, fullInfo: mappedU.fullInfo });
        }
      }
      const participantList = Object.values(apiCall.participants);
      const sfuAllowedByServer = res.sfu_enabled !== false && res.call.sfu_enabled !== false;
      const joinedSfu = sfuAllowedByServer && targetGroupId
        ? await groupCallMesh.tryJoinSfu(targetGroupId)
        : false;
      if (!joinedSfu) {
        void groupCallMesh.syncParticipants(participantList);
      } else {
        // Track participant list for SFU stream-to-peer mapping
        void groupCallMesh.syncParticipants(participantList);
      }
      return { handled: true, value: apiCall };
    }

    case 'leaveGroupCall': {
      const callId = String(p?.call?.id || groupCallMesh.getActiveCallId() || '');
      if (callId) {
        await fdbClient.apiFetch(`/api/v1/calls/group/${encodeURIComponent(callId)}/leave`, { method: 'POST' }).catch(() => undefined);
      }
      groupCallMesh.leave();
      return { handled: true, value: true };
    }

    case 'fetchGroupCallParticipants': {
      const callId = String(p?.call?.id || '');
      if (!callId) return { handled: true, value: undefined };
      const res = await fdbClient.apiFetch<{ call?: any }>(`/api/v1/calls/group/${encodeURIComponent(callId)}`).catch(() => undefined);
      if (res?.call) {
        for (const part of res.call.participants || []) {
          const pUid = String(part?.uid || part?.user_uid || '').trim();
          if (pUid && !fdbClient.usersByUid.has(pUid)) {
            const stub: GoUser = {
              uid: pUid,
              username: part.username || pUid,
              nickname: part.nickname || part.username || pUid,
              avatar_url: part.avatar_url,
              role: 'member',
            };
            fdbClient.usersByUid.set(stub.uid, stub);
            const mappedU = mapGoUserToApiUser(stub, meUid);
            fdbClient.emit({ '@type': 'updateUser', id: mappedU.user.id, user: mappedU.user, fullInfo: mappedU.fullInfo });
          }
        }
        const apiCall = mapGoGroupCallToApiGroupCall(res.call, meUid);
        const list = Object.values(apiCall.participants);
        fdbClient.emit({
          '@type': 'updateGroupCallParticipants',
          groupCallId: apiCall.id,
          participants: list,
        });
        void groupCallMesh.syncParticipants(list);
      }
      return { handled: true, value: undefined };
    }

    case 'editGroupCallParticipant': {
      const callId = String(p?.call?.id || '');
      const targetUid = p?.participant?.id ? tgIdToGoUserId(p.participant.id) : meUid;
      if (callId && targetUid) {
        await fdbClient.apiFetch(`/api/v1/calls/group/${encodeURIComponent(callId)}/participants/${encodeURIComponent(targetUid)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            ...(p?.muted !== undefined ? { is_muted: Boolean(p.muted) } : {}),
            ...(p?.raiseHand !== undefined ? { is_hand_raised: Boolean(p.raiseHand) } : {}),
            ...(p?.videoStopped !== undefined ? { is_video_on: !p.videoStopped } : {}),
            ...(p?.presentationPaused !== undefined ? { is_presenting: !p.presentationPaused } : {}),
          }),
        }).catch(() => undefined);
      }
      return { handled: true, value: true };
    }

    case 'discardGroupCall': {
      const callId = String(p?.call?.id || '');
      if (callId) {
        await fdbClient.apiFetch(`/api/v1/calls/group/${encodeURIComponent(callId)}`, { method: 'DELETE' }).catch(() => undefined);
      }
      groupCallMesh.leave();
      return { handled: true, value: true };
    }

    case 'joinGroupCallPresentation':
    case 'leaveGroupCallPresentation': {
      if (fnName === 'joinGroupCallPresentation' && !fdbFeatureFlags.isAllowed('allow_screen_share')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用屏幕共享功能', isSlowMode: false } });
        return { handled: true, value: false };
      }
      const callId = String(p?.call?.id || '');
      if (callId && meUid) {
        await fdbClient.apiFetch(`/api/v1/calls/group/${encodeURIComponent(callId)}/participants/${encodeURIComponent(meUid)}`, {
          method: 'PATCH',
          body: JSON.stringify({ is_presenting: fnName === 'joinGroupCallPresentation' }),
        }).catch(() => undefined);
      }
      return { handled: true, value: true };
    }

    case 'exportGroupCallInvite': {
      const callId = String(p?.call?.id || '');
      const origin = typeof window !== 'undefined' ? window.location.origin : '';
      return { handled: true, value: `${origin}/#call/${callId}` };
    }

    // ==================== 11B. GAP-08 Group Call Comments ====================
    case 'fetchGroupCallComments': {
      if (!fdbFeatureFlags.isAllowed('allow_group_call_comments')) {
        return { handled: true, value: [] };
      }
      const callId = String(p?.call?.id || p?.callId || '').trim();
      if (!callId) {
        return { handled: true, value: [] };
      }
      const rawLimit = Number(p?.limit || 60);
      const limit = Number.isFinite(rawLimit) && rawLimit > 0 ? Math.min(100, Math.floor(rawLimit)) : 60;
      const res = await fdbClient.apiFetch<{ comments?: any[] }>(
        `/api/v1/group-calls/${encodeURIComponent(callId)}/comments?limit=${limit}`,
      ).catch(() => ({ comments: [] }));
      if (Array.isArray(res?.comments)) {
        fdbClient.hydrateGroupCallComments(callId, res.comments);
      }
      return { handled: true, value: fdbClient.getGroupCallComments(callId) };
    }

    case 'sendGroupCallMessage': {
      if (!fdbFeatureFlags.isAllowed('allow_group_call_comments')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已关闭群通话实时弹幕功能', isSlowMode: false } });
        return { handled: true, value: false };
      }
      const callId = String(p?.call?.id || p?.callId || '').trim();
      const text = typeof p?.message === 'string'
        ? p.message.trim()
        : String(p?.message?.text ?? p?.text ?? '').trim();
      if (!callId || !text) {
        return { handled: true, value: false };
      }
      const entities = typeof p?.message === 'object'
        ? apiEntitiesToServerEntities(p.message?.entities)
        : apiEntitiesToServerEntities(p?.entities);
      try {
        const res = await fdbClient.apiFetch<{ comment?: any }>(
          `/api/v1/group-calls/${encodeURIComponent(callId)}/comments`,
          {
            method: 'POST',
            body: JSON.stringify({
              text,
              message: text,
              ...(entities.length > 0 ? { entities } : {}),
            }),
          },
        );
        if (res?.comment) {
          fdbClient.pushGroupCallComment({ ...res.comment, call_id: res.comment.call_id || callId });
        }
        return { handled: true, value: res?.comment || true };
      } catch (err: any) {
        const errMsg = String(err?.data?.message || err?.message || '发送通话评论失败');
        fdbClient.showToast(errMsg);
        fdbClient.emit({ '@type': 'error', error: { message: errMsg, isSlowMode: false } });
        return { handled: true, value: false };
      }
    }

    case 'deleteGroupCallMessages': {
      const callId = String(p?.call?.id || p?.callId || '').trim();
      const rawIds: Array<string | number> = Array.isArray(p?.messageIds)
        ? p.messageIds
        : (Array.isArray(p?.ids) ? p.ids : (p?.commentId !== undefined ? [p.commentId] : []));
      if (!callId || rawIds.length === 0) {
        return { handled: true, value: false };
      }
      try {
        for (const id of rawIds) {
          await fdbClient.apiFetch(
            `/api/v1/group-calls/${encodeURIComponent(callId)}/comments/${encodeURIComponent(String(id))}`,
            { method: 'DELETE' },
          );
        }
        fdbClient.removeGroupCallComments(callId, rawIds);
        return { handled: true, value: true };
      } catch (err: any) {
        const errMsg = String(err?.data?.message || err?.message || '删除通话评论失败');
        fdbClient.showToast(errMsg);
        fdbClient.emit({ '@type': 'error', error: { message: errMsg, isSlowMode: false } });
        return { handled: true, value: false };
      }
    }

    // ==================== 11C. GAP-09 Suggest Birthday ====================
    case 'suggestBirthday': {
      const targetUid = p?.user?.id ? tgIdToGoUserId(p.user.id) : (p?.userId ? tgIdToGoUserId(p.userId) : undefined);
      const bday = p?.birthday;
      const day = Number(bday?.day || 0);
      const month = Number(bday?.month || 0);
      const year = Number(bday?.year || 0);
      if (!targetUid || day < 1 || day > 31 || month < 1 || month > 12) {
        return { handled: true, value: false };
      }
      try {
        await fdbClient.apiFetch(
          `/api/v1/users/${encodeURIComponent(targetUid)}/suggest-birthday`,
          {
            method: 'POST',
            body: JSON.stringify({
              day,
              month,
              ...(Number.isFinite(year) && year > 0 ? { year } : {}),
            }),
          },
        );
        return { handled: true, value: true };
      } catch (err: any) {
        const errMsg = String(err?.data?.message || err?.message || '发送生日建议失败');
        fdbClient.showToast(errMsg);
        fdbClient.emit({ '@type': 'error', error: { message: errMsg, isSlowMode: false } });
        return { handled: true, value: false };
      }
    }

    // ==================== 11D. GAP-17 Private OpenAI-Compatible AI ====================
    case 'fetchMessageSummary': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: undefined };
      }
      const chat: ApiChat | undefined = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const goMsgId = chat?.id && p?.id ? tgMsgNumToGoId(chat.id, Number(p.id)) : undefined;
      const cachedMsg = chat?.id && p?.id
        ? fdbClient.messagesByChatTgId.get(chat.id)?.get(Number(p.id))
        : undefined;
      const targetText = String(p?.text || cachedMsg?.content?.text?.text || '').trim();
      try {
        const res = await fdbClient.apiFetch<{
          summary?: string | { text?: string; entities?: any[] };
          text?: string;
          entities?: any[];
        }>('/api/v1/ai/summarize', {
          method: 'POST',
          body: JSON.stringify({
            ...(peer ? { channel_id: peer.channelId, channel_type: peer.channelType } : {}),
            ...(goMsgId ? { message_id: goMsgId } : {}),
            ...(targetText ? { text: targetText } : {}),
            ...(p?.toLanguageCode ? { to_lang: String(p.toLanguageCode) } : {}),
            ...(p?.tone ? { tone: String(p.tone) } : {}),
          }),
        });
        const summaryText = typeof res?.summary === 'string'
          ? res.summary
          : String(res?.summary?.text || res?.text || '').trim();
        if (!summaryText) return { handled: true, value: undefined };
        const rawEntities = typeof res?.summary === 'object' ? res.summary?.entities : res?.entities;
        const entities = serverEntitiesToApiEntities(rawEntities);
        const formatted: ApiFormattedText = entities ? { text: summaryText, entities } : { text: summaryText };
        return { handled: true, value: formatted };
      } catch {
        return { handled: true, value: undefined };
      }
    }

    case 'composeMessageWithAI': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: { error: 'aiError' } };
      }
      const textObj: ApiFormattedText | undefined = p?.text;
      const rawText = typeof textObj === 'string' ? textObj : String(textObj?.text || '');
      const entities = typeof textObj === 'object' ? apiEntitiesToServerEntities(textObj?.entities) : [];
      try {
        const res = await fdbClient.apiFetch<{
          result_text?: string | { text?: string; entities?: any[] };
          diff_text?: string | { text?: string; entities?: any[] };
          text?: string;
          entities?: any[];
        }>('/api/v1/ai/compose', {
          method: 'POST',
          body: JSON.stringify({
            text: rawText,
            ...(entities.length > 0 ? { entities } : {}),
            proofread: Boolean(p?.shouldProofread),
            emojify: Boolean(p?.isEmojify),
            ...(p?.translateToLang ? { translate_to_lang: String(p.translateToLang) } : {}),
            ...serializeInputAiToneFieldsForCompose(p?.tone),
          }),
        });
        const outText = typeof res?.result_text === 'string'
          ? res.result_text
          : String(res?.result_text?.text || res?.text || '').trim();
        if (!outText) return { handled: true, value: { error: 'generic' } };
        const outEntities = serverEntitiesToApiEntities(
          typeof res?.result_text === 'object' ? res.result_text?.entities : res?.entities,
        );
        const resultText: ApiFormattedText = outEntities ? { text: outText, entities: outEntities } : { text: outText };
        const diffRaw = typeof res?.diff_text === 'string'
          ? res.diff_text
          : String(res?.diff_text?.text || '').trim();
        const diffEntities = typeof res?.diff_text === 'object'
          ? serverEntitiesToApiEntities(res.diff_text?.entities)
          : undefined;
        const diffText: ApiFormattedText | undefined = diffRaw
          ? (diffEntities ? { text: diffRaw, entities: diffEntities } : { text: diffRaw })
          : undefined;
        return {
          handled: true,
          value: {
            result: {
              resultText,
              ...(diffText ? { diffText } : {}),
            },
          },
        };
      } catch (err: any) {
        return { handled: true, value: { error: mapAiHttpError(err) } };
      }
    }

    case 'composeRichMessageWithAI': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: { error: 'aiError' } };
      }
      const plainText = extractPlainTextFromRichMessage(p?.text);
      try {
        const res = await fdbClient.apiFetch<{
          result_text?: string | { text?: string };
          text?: string;
        }>('/api/v1/ai/compose', {
          method: 'POST',
          body: JSON.stringify({
            text: plainText,
            proofread: Boolean(p?.shouldProofread),
            emojify: Boolean(p?.isEmojify),
            ...(p?.translateToLang ? { translate_to_lang: String(p.translateToLang) } : {}),
            ...serializeInputAiToneFieldsForCompose(p?.tone),
          }),
        });
        const outText = typeof res?.result_text === 'string'
          ? res.result_text
          : String(res?.result_text?.text || res?.text || '').trim();
        if (!outText) return { handled: true, value: { error: 'generic' } };
        const richResult: ApiRichMessage = {
          blocks: [{
            type: 'paragraph',
            text: { type: 'plain', text: outText },
          }],
        };
        return { handled: true, value: { result: richResult } };
      } catch (err: any) {
        return { handled: true, value: { error: mapAiHttpError(err) } };
      }
    }

    case 'fetchAiComposeTones': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: { tones: [], hash: '0' } };
      }
      const res = await fdbClient.apiFetch<{ tones?: any[]; hash?: string | number }>('/api/v1/ai/tones')
        .catch(() => ({ tones: [], hash: '0' }));
      const tones = (Array.isArray(res?.tones) ? res.tones : [])
        .map(mapServerAiToneToApi)
        .filter((t): t is ApiAiComposeToneType => Boolean(t));
      return {
        handled: true,
        value: {
          tones,
          hash: String(res?.hash ?? tones.length),
        },
      };
    }

    case 'createAiTone': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: undefined };
      }
      try {
        const res = await fdbClient.apiFetch<{ tone?: any }>('/api/v1/ai/tones', {
          method: 'POST',
          body: JSON.stringify({
            title: String(p?.title || '').trim(),
            prompt: String(p?.prompt || '').trim(),
            emoji_id: Number(p?.emojiId || 0) || 0,
            display_author: Boolean(p?.shouldDisplayAuthor),
          }),
        });
        return { handled: true, value: mapServerAiToneToApi(res?.tone || res) };
      } catch (err: any) {
        const errMsg = String(err?.data?.message || err?.message || '创建写作风格失败');
        fdbClient.showToast(errMsg);
        fdbClient.emit({ '@type': 'error', error: { message: errMsg, isSlowMode: false } });
        return { handled: true, value: undefined };
      }
    }

    case 'updateAiTone': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: undefined };
      }
      const toneId = resolveAiToneIdentifier(p?.tone ?? p?.id);
      if (!toneId) return { handled: true, value: undefined };
      try {
        const res = await fdbClient.apiFetch<{ tone?: any }>(`/api/v1/ai/tones/${encodeURIComponent(toneId)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            ...(p?.title !== undefined ? { title: String(p.title).trim() } : {}),
            ...(p?.prompt !== undefined ? { prompt: String(p.prompt).trim() } : {}),
            ...(p?.emojiId !== undefined ? { emoji_id: Number(p.emojiId || 0) || 0 } : {}),
            ...(p?.shouldDisplayAuthor !== undefined ? { display_author: Boolean(p.shouldDisplayAuthor) } : {}),
          }),
        });
        return { handled: true, value: mapServerAiToneToApi(res?.tone || res) };
      } catch (err: any) {
        const errMsg = String(err?.data?.message || err?.message || '更新写作风格失败');
        fdbClient.showToast(errMsg);
        fdbClient.emit({ '@type': 'error', error: { message: errMsg, isSlowMode: false } });
        return { handled: true, value: undefined };
      }
    }

    case 'deleteAiTone': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: false };
      }
      const toneId = resolveAiToneIdentifier(p?.tone ?? p?.id);
      if (!toneId) return { handled: true, value: false };
      try {
        await fdbClient.apiFetch(`/api/v1/ai/tones/${encodeURIComponent(toneId)}`, {
          method: 'DELETE',
        });
        return { handled: true, value: true };
      } catch (err: any) {
        const errMsg = String(err?.data?.message || err?.message || '删除写作风格失败');
        fdbClient.showToast(errMsg);
        fdbClient.emit({ '@type': 'error', error: { message: errMsg, isSlowMode: false } });
        return { handled: true, value: false };
      }
    }

    case 'fetchAiTone': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: { tones: [] } };
      }
      const toneId = resolveAiToneIdentifier(p?.tone ?? p?.id ?? p?.slug);
      const queryPath = toneId && p?.tone?.type === 'slug'
        ? `/api/v1/ai/tones?slug=${encodeURIComponent(toneId)}`
        : '/api/v1/ai/tones';
      const res = await fdbClient.apiFetch<{ tones?: any[]; tone?: any }>(queryPath)
        .catch((): { tones?: any[]; tone?: any } => ({ tones: [] }));
      const all = (Array.isArray(res?.tones) ? res.tones : (res?.tone ? [res.tone] : []))
        .map(mapServerAiToneToApi)
        .filter((t): t is ApiAiComposeToneType => Boolean(t));
      const matched = toneId
        ? all.filter((t) => ('id' in t ? (t.id === toneId || t.slug === toneId) : t.tone === toneId))
        : all;
      return { handled: true, value: { tones: matched } };
    }

    case 'fetchAiToneExample': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: undefined };
      }
      const toneId = resolveAiToneIdentifier(p?.tone ?? p?.id);
      if (!toneId) return { handled: true, value: undefined };
      const num = Number(p?.num || 0) || 0;
      const res = await fdbClient.apiFetch<{
        from?: string | { text?: string; entities?: any[] };
        to?: string | { text?: string; entities?: any[] };
        before?: string | { text?: string; entities?: any[] };
        after?: string | { text?: string; entities?: any[] };
        example?: { from?: any; to?: any; before?: any; after?: any };
      }>(`/api/v1/ai/tones/${encodeURIComponent(toneId)}/example?num=${num}`).catch(() => undefined);
      const src = res?.example || res;
      if (!src) return { handled: true, value: undefined };
      const rawFrom = src.from ?? src.before;
      const rawTo = src.to ?? src.after;
      const fromText = typeof rawFrom === 'string' ? rawFrom : String(rawFrom?.text || '');
      const toText = typeof rawTo === 'string' ? rawTo : String(rawTo?.text || '');
      if (!fromText && !toText) return { handled: true, value: undefined };
      const fromEntities = typeof rawFrom === 'object' ? serverEntitiesToApiEntities(rawFrom?.entities) : undefined;
      const toEntities = typeof rawTo === 'object' ? serverEntitiesToApiEntities(rawTo?.entities) : undefined;
      const example: ApiAiComposeToneExample = {
        from: fromEntities ? { text: fromText, entities: fromEntities } : { text: fromText },
        to: toEntities ? { text: toText, entities: toEntities } : { text: toText },
      };
      return { handled: true, value: example };
    }

    case 'saveAiTone': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: false };
      }
      const toneId = resolveAiToneIdentifier(p?.tone ?? p?.id);
      if (!toneId) return { handled: true, value: false };
      try {
        await fdbClient.apiFetch(`/api/v1/ai/tones/${encodeURIComponent(toneId)}`, {
          method: 'PATCH',
          body: JSON.stringify(p?.unsave ? { unsave: true } : { save: true }),
        });
        return { handled: true, value: true };
      } catch {
        return { handled: true, value: false };
      }
    }

    case 'setAiChatStyle': {
      if (!fdbFeatureFlags.isAiComposeEnabled()) {
        return { handled: true, value: false };
      }
      const peerObj = p?.peer || p?.chat;
      const peer = peerObj?.id ? resolveGoPeer(peerObj.id) : undefined;
      if (!peer) return { handled: true, value: false };
      try {
        await fdbClient.apiFetch('/api/v1/ai/chat-style', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            style: p?.style
              ? {
                tone: serializeInputAiToneForChatStyle(p.style.tone),
                translate_to_lang: p.style.translateToLang || '',
                emojify: Boolean(p.style.isEmojify),
                proofread: Boolean(p.style.shouldProofread),
              }
              : null,
          }),
        });
      } catch (err: any) {
        const errMsg = String(err?.data?.message || err?.message || '').trim();
        if (errMsg) {
          fdbClient.showToast(errMsg);
        }
        return { handled: true, value: false };
      }
      if (p?.style) {
        fdbClient.aiStylesByChatId.set(peerObj.id, p.style);
      } else {
        fdbClient.aiStylesByChatId.delete(peerObj.id);
      }
      fdbClient.emit({
        '@type': 'updateAiChatStyle',
        chatId: peerObj.id,
        style: p?.style || undefined,
      });
      return { handled: true, value: true };
    }

    // ==================== 12. Offline Web Push (VAPID) ====================
    case 'registerDevice': {
      try {
        const sub = typeof p?.token === 'string' ? JSON.parse(p.token) : p?.token;
        if (sub?.endpoint) {
          const authKey = sub.keys?.auth || '';
          await fdbClient.apiFetch('/api/v1/push/subscribe', {
            method: 'POST',
            body: JSON.stringify({
              endpoint: sub.endpoint,
              p256dh: sub.keys?.p256dh || '',
              auth: authKey,
              auth_secret: authKey,
              user_agent: typeof navigator !== 'undefined' ? navigator.userAgent : '',
            }),
          });
          return { handled: true, value: true };
        }
      } catch {
        // ignore invalid subscription payload
      }
      return { handled: true, value: false };
    }

    case 'unregisterDevice': {
      try {
        const sub = typeof p?.token === 'string' ? JSON.parse(p.token) : p?.token;
        if (sub?.endpoint) {
          await fdbClient.apiFetch('/api/v1/push/subscribe', {
            method: 'DELETE',
            body: JSON.stringify({ endpoint: sub.endpoint }),
          });
        }
      } catch {
        // ignore
      }
      return { handled: true, value: true };
    }

    default:
      return { handled: false };
  }
}
