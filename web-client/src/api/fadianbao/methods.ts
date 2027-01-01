// Complete Telegram Web A `callApi(...)` method dispatcher backed by FaDianBao Go v3.0 REST + WebSocket API
import type {
  ApiAttachment,
  ApiAudio,
  ApiAvailableEffect,
  ApiAvailableReaction,
  ApiChat,
  ApiChatFolder,
  ApiChatTheme,
  ApiCommentsInfo,
  ApiConfig,
  ApiDocument,
  ApiExportedInvite,
  ApiMessage,
  ApiOnProgress,
  ApiPeerNotifySettings,
  ApiPhoto,
  ApiSticker,
  ApiUser,
  ApiUserStatus,
  ApiVideo,
  ApiWebPageFull,
} from '../types';
import { ApiMediaFormat, ApiMessageEntityTypes, MAIN_THREAD_ID } from '../types';
import type {
  GoAuditMessage,
  GoContact,
  GoDialogSummary,
  GoFolder,
  GoForumTopic,
  GoGroup,
  GoGroupMemberInfo,
  GoLinkPreview,
  GoMessageSeenBy,
  GoPinnedMessage,
  GoUser,
  GoUserSession,
} from './types';

import { ALL_FOLDER_ID, SCHEDULED_WHEN_ONLINE } from '../../config';
import { getGlobal } from '../../global';
import { fdbClient, FdbApiError } from './client';
import {
  getHealthyMediaCdnUrls,
  getOssMediaFallback,
  getServerBaseUrl,
  invokeTauriNativeBinary,
  isKnownMediaCdnUrl,
  isOssMediaPath,
  isTauriRuntime,
  normalizeBaseUrl,
  recordMediaCdnFailure,
  recordMediaCdnSuccess,
  resolveMediaUrl,
  swapUrlOrigin,
} from './endpointRouter';
import { fdbFeatureFlags } from './featureFlags';
import {
  cacheChatMessages,
  cacheDialogsSnapshot,
  readCachedChatMessages,
} from './localCache';
import {
  clearGoFolderIdMappings,
  deleteGoFolderIdMapping,
  goGroupIdToTgId,
  goMsgIdToTgNum,
  goTopicIdToTgId,
  goUserIdToTgId,
  resolveGoFolderId,
  resolveGoPeer,
  setGoFolderIdMapping,
  tgIdToGoGroupId,
  tgIdToGoUserId,
  tgMsgNumToGoId,
  tgTopicIdToGoId,
} from './idMap';
import {
  apiEntitiesToServerEntities,
  buildAvatarApiPhoto,
  buildVersionedAvatarId,
  bytesToBase64,
  decodeBase64OrBytes,
  directStreamUrlRegistry,
  getCachedLinkPreviewForUrl,
  getDefaultQuickReactionKey,
  isoToUnixSec,
  isVideoAvatarUrl,
  knownContactUids,
  mapApiAdminRightsToServer,
  mapGoAuditMessageToApiMessage,
  mapGoGroupCallToApiGroupCall,
  mapGoGroupToApiChat,
  mapGoLinkPreviewToWebPage,
  mapGoPollToApiPoll,
  mapGoSessionToApiSession,
  mapGoTodoToApiMediaTodo,
  mapGoTopicToApiTopicWithState,
  mapGoUserToApiUser,
  mapGoUserToPrivateChat,
  mapServerAiChatStyleToApi,
  mapServerPhoneCallToApiPhoneCall,
  markKnownContact,
  mediaUrlRegistry,
  parseGoReactionKey,
  parseServerBannedRights,
  registerAvatarUrls,
  registerDirectStreamUrl,
  registerMediaUrl,
  resolveAvatarPhotoId,
  resolveVideoAvatarUrl,
  serializeApiReactionToGoKey,
  serverEntitiesToApiEntities,
  setDefaultQuickReactionKey,
  setKnownCloseFriends,
} from './mappers';

export { resolveGoFolderId } from './idMap';
export { mapApiAdminRightsToServer, mapServerAiChatStyleToApi } from './mappers';
import {
  acceptPhoneCall as phoneCallAcceptDh,
  confirmPhoneCall as phoneCallConfirmDh,
  createPhoneCallState as phoneCallCreateState,
  decodePhoneCallData as phoneCallDecodeData,
  destroyPhoneCallState as phoneCallDestroyState,
  drainPhoneCallSignalingData as phoneCallDrainSignaling,
  encodePhoneCallData as phoneCallEncodeData,
  requestPhoneCall as phoneCallRequestDh,
  setPhoneCallSctpEnabled as phoneCallSetSctpEnabled,
  verifyPhoneCallKeyFingerprint as phoneCallVerifyFingerprint,
} from '../gramjs/methods/phoneCallState';
import {
  createMiniAppProxySession,
  fetchMiniAppLaunchMetadata,
  getInlineMiniAppSvg,
  getMiniAppByBotId,
  getMiniAppDisplayName,
  type GoMiniApp,
  isMiniAppFullscreenMode,
  resolveMiniAppRoutes,
  setMiniAppHiddenLocally,
  syncMiniAppsCatalog,
} from './miniApps';
import { readSessionValue } from '../../util/passcode/sessionStore';
import { seedMemoryBlob } from '../../util/mediaLoader';
import buildUploadingMedia from '../../util/buildUploadingMedia';
import { getMessageKey } from '../../util/keys/messageKey';
import { dispatchFdbV34Method } from './methodsV34';
import {
  BUILTIN_STICKER_BY_ID,
  findBuiltinStickerSet,
  getAllStickers,
  getAllStickerSets,
  getBuiltinAnimatedEmojiEffectsSet,
  getBuiltinAnimatedEmojiSet,
  getBuiltinDiceStickerSet,
  getCustomEmojiSetsHash,
  getCustomEmojiStickerSets,
  getRegularStickerSets,
  getStickerSetsHash,
  isBundledBuiltinStickerId,
  loadRemoteStickerPacks,
  resolveStickerAssetInfo,
} from './stickers';
import { webrtcCallManager } from './webrtcCall';
import { EN_LANGUAGE, ZH_HANS_LANGUAGE, ZH_HANS_STRINGS } from './zhHansPack';

const ALLOWED_SCHEDULE_REPEAT_PERIODS = new Set([0, 86400, 604800, 1209600, 2592000, 31536000]);
const AVAILABLE_REACTION_EMOJIS = [
  '👍', '❤️', '🔥', '😂', '😮', '😢', '🎉', '👏', '🙏', '👎',
  '💯', '👌', '🤝', '😍', '🤯', '⭐', '💎', '❤️‍🔥',
];
export const REACTION_TGS_BY_EMOJI: Record<string, {
  iconDocId: string;
  centerDocId: string;
  aroundDocId?: string;
  title: string;
}> = {
  '👍': { iconDocId: '900611', centerDocId: '905001', aroundDocId: '900313', title: '赞' },
  '❤️': { iconDocId: '900601', centerDocId: '905002', aroundDocId: '900104', title: '红心' },
  '❤': { iconDocId: '900601', centerDocId: '905002', aroundDocId: '900104', title: '红心' },
  '🔥': { iconDocId: '900708', centerDocId: '905003', aroundDocId: '900314', title: '火热' },
  '😂': { iconDocId: '900501', centerDocId: '905004', aroundDocId: '900316', title: '大笑' },
  '😮': { iconDocId: '900527', centerDocId: '905005', aroundDocId: '900313', title: '惊讶' },
  '😢': { iconDocId: '900525', centerDocId: '905006', aroundDocId: '900313', title: '难过' },
  '🎉': { iconDocId: '900714', centerDocId: '905007', aroundDocId: '900316', title: '庆祝' },
  '👏': { iconDocId: '900613', centerDocId: '905008', aroundDocId: '900316', title: '鼓掌' },
  '🙏': { iconDocId: '900615', centerDocId: '905009', aroundDocId: '900103', title: '感谢' },
  '👎': { iconDocId: '900612', centerDocId: '905010', aroundDocId: '900313', title: '踩' },
  '💯': { iconDocId: '900707', centerDocId: '905011', aroundDocId: '900313', title: '满分' },
  '👌': { iconDocId: '900617', centerDocId: '905012', aroundDocId: '900103', title: 'OK' },
  '🤝': { iconDocId: '900616', centerDocId: '905013', aroundDocId: '900103', title: '合作' },
  '😍': { iconDocId: '900511', centerDocId: '905014', aroundDocId: '900104', title: '喜欢' },
  '🤯': { iconDocId: '900529', centerDocId: '905015', aroundDocId: '900315', title: '震撼' },
  '⭐': { iconDocId: '900311', centerDocId: '905016', aroundDocId: '900313', title: '星标' },
  '💎': { iconDocId: '900704', centerDocId: '905017', aroundDocId: '900103', title: '钻石' },
  '❤️‍🔥': { iconDocId: '900104', centerDocId: '905018', aroundDocId: '900314', title: '炽热' },
};

// Matches official MTProto & server free TGS message send effects 1:1
const BUILTIN_FREE_MESSAGE_EFFECTS: ReadonlyArray<{ id: string; emoticon: string; docId: string }> = [
  { id: '5104841245755180586', emoticon: '❤️', docId: '900104' },
  { id: '5104841245755180587', emoticon: '🎉', docId: '900316' },
  { id: '5104841245755180588', emoticon: '🔥', docId: '900314' },
  { id: '5104841245755180589', emoticon: '👍', docId: '900611' },
  { id: '5104841245755180590', emoticon: '⭐', docId: '900313' },
  { id: '5104841245755180591', emoticon: '💎', docId: '900106' },
];

function buildReactionTgsDocument(docId: string): ApiDocument {
  return {
    mediaType: 'document',
    id: docId,
    fileName: `${docId}.tgs`,
    size: 8192,
    mimeType: 'application/x-tgsticker',
  };
}

function buildEffectSticker(docId: string, emoticon: string): ApiSticker {
  return {
    mediaType: 'sticker',
    id: docId,
    stickerSetInfo: { shortName: 'fdb_official_tgs' },
    emoji: emoticon,
    isLottie: true,
    isVideo: false,
    width: 512,
    height: 512,
    isFree: true,
  };
}

interface StoredFolderFilters {
  contacts?: boolean;
  nonContacts?: boolean;
  groups?: boolean;
  channels?: boolean;
  bots?: boolean;
  excludeMuted?: boolean;
  excludeRead?: boolean;
  excludeArchived?: boolean;
  excludedPeers?: Array<{ channel_id: string; channel_type: number }>;
  pinnedPeers?: Array<{ channel_id: string; channel_type: number }>;
  emoticon?: string;
  color?: number;
}

function getFolderFiltersStorageKey(): string {
  const uid = fdbClient.currentUser?.uid || 'anon';
  return `fdb_folder_filters_v1_${uid}`;
}

function readLocalFolderFiltersMap(): Record<string, StoredFolderFilters> {
  try {
    const raw = localStorage.getItem(getFolderFiltersStorageKey());
    if (!raw) return {};
    const parsed = JSON.parse(raw);
    return parsed && typeof parsed === 'object' ? parsed : {};
  } catch {
    return {};
  }
}

function saveLocalFolderFilters(goFolderId: string, filters: StoredFolderFilters) {
  try {
    const map = readLocalFolderFiltersMap();
    map[goFolderId] = filters;
    localStorage.setItem(getFolderFiltersStorageKey(), JSON.stringify(map));
  } catch {
    // ignore storage errors
  }
}

function deleteLocalFolderFilters(goFolderId: string) {
  try {
    const map = readLocalFolderFiltersMap();
    if (goFolderId in map) {
      delete map[goFolderId];
      localStorage.setItem(getFolderFiltersStorageKey(), JSON.stringify(map));
    }
  } catch {
    // ignore storage errors
  }
}

function serializeFolderFilters(folder: ApiChatFolder): StoredFolderFilters {
  const mapPeers = (ids?: string[]) => (ids || [])
    .map((cid) => resolveGoPeer(cid))
    .filter(Boolean)
    .map((peer) => ({ channel_id: peer!.channelId, channel_type: peer!.channelType }));
  return {
    ...(folder.contacts ? { contacts: true } : {}),
    ...(folder.nonContacts ? { nonContacts: true } : {}),
    ...(folder.groups ? { groups: true } : {}),
    ...(folder.channels ? { channels: true } : {}),
    ...(folder.bots ? { bots: true } : {}),
    ...(folder.excludeMuted ? { excludeMuted: true } : {}),
    ...(folder.excludeRead ? { excludeRead: true } : {}),
    ...(folder.excludeArchived ? { excludeArchived: true } : {}),
    ...(folder.excludedChatIds?.length ? { excludedPeers: mapPeers(folder.excludedChatIds) } : {}),
    ...(folder.pinnedChatIds?.length ? { pinnedPeers: mapPeers(folder.pinnedChatIds) } : {}),
    ...(folder.emoticon ? { emoticon: folder.emoticon } : {}),
    ...(typeof folder.color === 'number' ? { color: folder.color } : {}),
  };
}

function deserializeFolderFilters(rawJson?: string, fallback?: StoredFolderFilters): Partial<ApiChatFolder> {
  let obj: StoredFolderFilters | undefined = fallback;
  if (typeof rawJson === 'string' && rawJson.trim()) {
    try {
      const parsed = JSON.parse(rawJson);
      if (parsed && typeof parsed === 'object') {
        obj = parsed as StoredFolderFilters;
      }
    } catch {
      // ignore malformed filters_json
    }
  }
  if (!obj) return {};
  const mapToTgIds = (peers?: Array<{ channel_id: string; channel_type: number }>) => (
    Array.isArray(peers)
      ? peers
        .filter((it) => it && it.channel_id)
        .map((it) => (it.channel_type === 2 ? goGroupIdToTgId(it.channel_id) : goUserIdToTgId(it.channel_id)))
      : []
  );
  return {
    ...(obj.contacts ? { contacts: true as const } : {}),
    ...(obj.nonContacts ? { nonContacts: true as const } : {}),
    ...(obj.groups ? { groups: true as const } : {}),
    ...(obj.channels ? { channels: true as const } : {}),
    ...(obj.bots ? { bots: true as const } : {}),
    ...(obj.excludeMuted ? { excludeMuted: true as const } : {}),
    ...(obj.excludeRead ? { excludeRead: true as const } : {}),
    ...(obj.excludeArchived ? { excludeArchived: true as const } : {}),
    excludedChatIds: mapToTgIds(obj.excludedPeers),
    pinnedChatIds: mapToTgIds(obj.pinnedPeers),
    ...(obj.emoticon ? { emoticon: String(obj.emoticon) } : {}),
    ...(typeof obj.color === 'number' ? { color: obj.color } : {}),
  };
}

const SEND_FAILED_TOAST = '发送失败，请点击消息旁重试';
const miniAppWriteAccessByBotId = new Map<string, boolean>();
const dialogsCursorByFolder = new Map<string, string>();
const avatarPhotoAliasToDbId = new Map<string, string>();
const faveStickerIds = new Set<string>(['900101', '900102', '900103', '900104']);
const uploadedWallpapers: any[] = [];
const gifMetaRegistry = new Map<string, {
  file_id?: string;
  url: string;
  raw_url?: string;
  thumb_url?: string;
  poster_url?: string;
  mime_type: string;
  width: number;
  height: number;
  size_bytes: number;
  file_name: string;
}>();
const retryClientMsgIdMap = new Map<string, string>();
let defaultHistoryTtlSec = 0;
let localMessageSeq = 0;
let lastWebRtcCallStartAt = 0;

type MasterCommitBarrierEntry = {
  waitPromise?: Promise<void>;
  chainPromise: Promise<void>;
  settle: () => void;
};

const masterCommitBarriers = new Map<string, MasterCommitBarrierEntry>();
let masterCommitBarrierEpoch = 0;

export function registerMasterCommitBarrier(barrierId: string, waitForId?: string): void {
  if (!barrierId || masterCommitBarriers.has(barrierId)) return;
  const prevChain = waitForId ? masterCommitBarriers.get(waitForId)?.chainPromise : undefined;
  let settled = false;
  let resolveOwn!: () => void;
  const ownPromise = new Promise<void>((resolve) => {
    resolveOwn = resolve;
  });
  const settle = () => {
    if (!settled) {
      settled = true;
      resolveOwn();
    }
  };
  const chainPromise = prevChain
    ? Promise.all([prevChain, ownPromise]).then(() => undefined)
    : ownPromise;
  const entry: MasterCommitBarrierEntry = {
    waitPromise: prevChain,
    chainPromise,
    settle,
  };
  masterCommitBarriers.set(barrierId, entry);
  void chainPromise.finally(() => {
    if (masterCommitBarriers.get(barrierId) === entry) {
      masterCommitBarriers.delete(barrierId);
    }
  });
}

export function getMasterCommitWaitPromise(barrierId: string): Promise<void> | undefined {
  return masterCommitBarriers.get(barrierId)?.waitPromise;
}

export function getMasterCommitChainPromise(barrierId: string): Promise<void> | undefined {
  return masterCommitBarriers.get(barrierId)?.chainPromise;
}

export function settleMasterCommitBarrier(barrierId?: string): void {
  if (!barrierId) return;
  masterCommitBarriers.get(barrierId)?.settle();
}

export function getMasterCommitBarrierCount(): number {
  return masterCommitBarriers.size;
}

export function settleAllMasterCommitBarriers(): void {
  masterCommitBarrierEpoch += 1;
  masterCommitBarriers.forEach((entry) => entry.settle());
  masterCommitBarriers.clear();
}

function buildPeerSettingsForUid(uid: string | undefined) {
  return fdbClient.buildPeerSettings(uid);
}

function serializeBannedRights(rights?: Record<string, any>): Record<string, any> {
  if (!rights || typeof rights !== 'object') return {};
  const out: Record<string, any> = {
    view_messages: Boolean(rights.viewMessages),
    send_messages: Boolean(rights.sendMessages),
    send_plain: Boolean(rights.sendPlain),
    send_media: Boolean(rights.sendMedia),
    send_photos: Boolean(rights.sendPhotos),
    send_videos: Boolean(rights.sendVideos),
    send_roundvideos: Boolean(rights.sendRoundvideos),
    send_audios: Boolean(rights.sendAudios),
    send_voices: Boolean(rights.sendVoices),
    send_docs: Boolean(rights.sendDocs),
    send_stickers: Boolean(rights.sendStickers),
    send_gifs: Boolean(rights.sendGifs),
    send_games: Boolean(rights.sendGames),
    send_inline: Boolean(rights.sendInline),
    embed_links: Boolean(rights.embedLinks),
    send_polls: Boolean(rights.sendPolls),
    change_info: Boolean(rights.changeInfo),
    invite_users: Boolean(rights.inviteUsers),
    pin_messages: Boolean(rights.pinMessages),
    manage_topics: Boolean(rights.manageTopics),
    send_reactions: Boolean(rights.sendReactions),
    edit_rank: Boolean(rights.editRank),
  };
  if (typeof rights.untilDate === 'number' && Number.isFinite(rights.untilDate) && rights.untilDate > 0) {
    out.until_date = Math.floor(rights.untilDate);
  }
  return out;
}

let contentSensitiveEnabled = false;

export function normalizeDownloadMediaUrl(rawUrl: string): string {
  const trimmed = String(rawUrl || '').trim();
  if (!trimmed) return '';
  const swMatch = trimmed.match(/\/(?:progressive|download)\/([^?#]+)(?:\?([^#]*))?/);
  if (!swMatch) return trimmed;
  let decoded = swMatch[1];
  try {
    decoded = decodeURIComponent(decoded);
  } catch {
    // Keep raw path segment when percent-encoding is malformed
  }
  const [decodedBase, decodedQuery = ''] = decoded.split('?');
  const innerParams = new URLSearchParams(decodedQuery);
  const outerParams = new URLSearchParams(swMatch[2] || '');
  const sizeParam = innerParams.get('size') || outerParams.get('size');
  return sizeParam ? `${decodedBase}?size=${encodeURIComponent(sizeParam)}` : decodedBase;
}

function getInviteLinkOrigin(): string {
  return (typeof window !== 'undefined' && /^https?:\/\//i.test(window.location?.origin || ''))
    ? window.location.origin.replace(/\/+$/, '')
    : 'https://aiwl2027.com';
}

function mapGoGroupInviteToApiExportedInvite(inv: any, fallbackOrigin?: string): ApiExportedInvite {
  const baseOrigin = fallbackOrigin || getInviteLinkOrigin();
  const slug = String(inv?.slug || inv?.invite_slug || '').trim();
  const link = inv?.link
    ? String(inv.link)
    : `${baseOrigin}/join/${slug}`;
  const creatorUid = String(inv?.creator_uid || inv?.admin_uid || '').trim();
  return {
    link,
    adminId: creatorUid ? goUserIdToTgId(creatorUid) : (fdbClient.currentUser?.uid ? goUserIdToTgId(fdbClient.currentUser.uid) : ''),
    date: isoToUnixSec(inv?.created_at, Math.floor(Date.now() / 1000)),
    ...(inv?.expires_at ? { expireDate: isoToUnixSec(inv.expires_at) } : (inv?.expire_date ? { expireDate: Number(inv.expire_date) } : {})),
    ...(inv?.usage_limit ? { usageLimit: Number(inv.usage_limit) } : {}),
    usage: Number(inv?.usage_count ?? inv?.usage ?? 0),
    ...(inv?.title ? { title: String(inv.title) } : {}),
    isRequestNeeded: Boolean(inv?.request_needed),
    isRevoked: Boolean(inv?.is_revoked),
    isPermanent: Boolean(inv?.is_permanent),
  };
}

function buildDefaultApiConfig(): ApiConfig {
  return {
    expiresAt: Math.floor(Date.now() / 1000) + 3600,
    defaultReaction: parseGoReactionKey(getDefaultQuickReactionKey()) || { type: 'emoji', emoticon: '👍' },
    maxGroupSize: 200000,
    maxMessageLength: 4096,
    editTimeLimit: 172800,
    maxForwardedCount: 100,
    ratingEDecay: 2419200,
    isTestServer: false,
  };
}

function buildDefaultAppConfig() {
  const allowStories = fdbFeatureFlags.isAllowed('allow_stories');
  const storyDailyLimit = Math.max(1, fdbFeatureFlags.getStoryDailyLimit());
  return {
    hash: 2,
    emojiSounds: {},
    defaultEmojiStatusesStickerSetId: '9001',
    defaultReaction: parseGoReactionKey(getDefaultQuickReactionKey()) || { type: 'emoji', emoticon: '👍' },
    seenByMaxChatMembers: 200,
    seenByExpiresAt: 604800,
    readDateExpiresAt: 604800,
    autologinDomains: [],
    urlAuthDomains: [],
    whitelistedDomains: [],
    webAppAllowedProtocols: ['http', 'https'],
    premiumInvoiceSlug: '',
    isPremiumPurchaseBlocked: true,
    isSponsoredDisabled: true,
    premiumBotUsername: '',
    premiumPromoOrder: [],
    isGiveawayGiftsPurchaseAvailable: false,
    giveawayAddPeersMax: 10,
    giveawayBoostsPerPremium: 4,
    giveawayCountriesMax: 10,
    boostsPerSentGift: 3,
    premiumGiftAttachMenuIcon: false,
    premiumGiftTextFieldIcon: false,
    maxUniqueReactions: 11,
    maxUniqueReactionsDefault: 11,
    maxUniqueReactionsPremium: 11,
    topicsPinnedLimit: 10,
    maxUserReactionsDefault: 5,
    maxUserReactionsPremium: 5,
    hiddenMembersMinCount: 2,
    canDisplayAutoarchiveSetting: true,
    richMessageLengthLimit: 8192,
    richMessageMaxBlocks: 100,
    richMessageMaxDepth: 5,
    richMessageMaxMedia: 10,
    richMessageMaxTableColumns: 10,
    storyViewersExpirePeriod: 604800,
    storyChangelogUserId: '777000',
    storiesPosting: allowStories ? 'enabled' : 'disabled',
    storiesEntities: allowStories ? 'enabled' : 'disabled',
    storyLinksLimit: 5,
    weatherSearchUsername: '',
    maxPinnedStoriesCount: 6,
    groupTranscribeLevelMin: 99,
    canLimitNewMessagesWithoutPremium: true,
    starsUsdWithdrawRateX1000: 0,
    channelLevelMax: 100,
    starsSuggestedPostAmountMax: 0,
    starsSuggestedPostAmountMin: 0,
    starsSuggestedPostCommissionPermille: 0,
    starsSuggestedPostAgeMin: 0,
    starsSuggestedPostFutureMax: 0,
    starsSuggestedPostFutureMin: 0,
    noForwardsRequestExpirePeriod: 86400,
    tonSuggestedPostCommissionPermille: 0,
    tonSuggestedPostAmountMax: 0n,
    tonSuggestedPostAmountMin: 0n,
    tonTopupUrl: '',
    isWalletAvailable: false,
    pollMaxAnswers: 12,
    pollClosePeriodMax: 2628000,
    pollCountriesMax: 10,
    todoItemsMax: 30,
    todoTitleLengthMax: 128,
    todoItemLengthMax: 256,
    contactNoteLimit: 256,
    quoteLengthMax: 1024,
    typingDraftTtl: 60,
    isMessagePrimaryEditedDateEnabled: true,
    arePasskeysAvailable: false,
    passkeysMaxCount: 0,
    aiComposeToneExamplesNum: 3,
    aiComposeToneTitleLengthMax: 32,
    aiComposeTonePromptLengthMax: 512,
    diceEmojies: fdbFeatureFlags.isAllowed('allow_dice_games') ? ['🎲', '🎯', '🏀', '⚽', '🎳', '🎰'] : [],
    diceEmojiesSuccess: {
      '🎲': { value: 6, frameStart: 20 },
      '🎯': { value: 6, frameStart: 62 },
      '🏀': { value: 5, frameStart: 110 },
      '⚽': { value: 5, frameStart: 110 },
      '🎳': { value: 6, frameStart: 110 },
      '🎰': { value: 64, frameStart: 110 },
    },
    limits: {
      uploadMaxFileparts: [1000, 1000],
      stickersFaved: [50, 50],
      savedGifs: [400, 400],
      dialogFiltersChats: [200, 200],
      dialogFilters: [30, 30],
      dialogFolderPinned: [20, 20],
      captionLength: [4096, 4096],
      channels: [1000, 1000],
      channelsPublic: [50, 50],
      aboutLength: [280, 280],
      chatlistInvites: [20, 20],
      chatlistJoined: [20, 20],
      recommendedChannels: [100, 100],
      savedDialogsPinned: [100, 100],
      moreAccounts: [6, 6],
      storyCaptionLength: [2048, 2048],
      storiesExpiring: [50, 100],
      storiesWeekly: [storyDailyLimit * 7, storyDailyLimit * 7],
      storiesMonthly: [storyDailyLimit * 30, storyDailyLimit * 30],
      storySuggestedReactions: [5, 5],
      aiComposeToneSaved: [20, 20],
    },
  };
}

function buildOfficialPeerColors() {
  const palette = [
    ['#e17076', '#ee7a7f'],
    ['#faa774', '#f7b267'],
    ['#a695e7', '#b49df0'],
    ['#7bc862', '#82d173'],
    ['#6ec9cb', '#68d3d6'],
    ['#65aadd', '#5eb5f7'],
    ['#ee7aae', '#f48fb1'],
  ];
  const colors: Record<number, any> = {};
  palette.forEach(([light, dark], idx) => {
    colors[idx] = {
      isHidden: false,
      colors: [light],
      darkColors: [dark],
    };
  });
  return { hash: 1, colors };
}

async function getImageDimensions(blob: Blob): Promise<{ width: number; height: number }> {
  return new Promise((resolve) => {
    try {
      const url = URL.createObjectURL(blob);
      const img = new Image();
      img.onload = () => {
        URL.revokeObjectURL(url);
        resolve({ width: img.naturalWidth || 1280, height: img.naturalHeight || 960 });
      };
      img.onerror = () => {
        URL.revokeObjectURL(url);
        resolve({ width: 1280, height: 960 });
      };
      img.src = url;
    } catch {
      resolve({ width: 1280, height: 960 });
    }
  });
}

async function captureVideoPoster(
  blob: Blob,
): Promise<{ poster?: Blob; width?: number; height?: number; duration?: number }> {
  if (typeof document === 'undefined') return {};
  return new Promise((resolve) => {
    let settled = false;
    let url = '';
    const finish = (res: { poster?: Blob; width?: number; height?: number; duration?: number }) => {
      if (settled) return;
      settled = true;
      if (url) {
        try { URL.revokeObjectURL(url); } catch { /* ignore */ }
      }
      resolve(res);
    };
    const timer = window.setTimeout(() => finish({}), 3500);
    try {
      url = URL.createObjectURL(blob);
      const video = document.createElement('video');
      video.muted = true;
      video.playsInline = true;
      video.preload = 'auto';
      video.src = url;
      let drewFrame = false;

      const drawFrame = () => {
        if (drewFrame || settled) return;
        drewFrame = true;
        const vw = video.videoWidth || 640;
        const vh = video.videoHeight || 360;
        const duration = Number.isFinite(video.duration) && video.duration > 0 ? Math.round(video.duration) : undefined;
        try {
          const maxDim = 480;
          const scale = Math.min(1, maxDim / Math.max(vw, vh));
          const cw = Math.max(1, Math.round(vw * scale));
          const ch = Math.max(1, Math.round(vh * scale));
          const canvas = document.createElement('canvas');
          canvas.width = cw;
          canvas.height = ch;
          const ctx = canvas.getContext('2d');
          if (ctx) {
            ctx.drawImage(video, 0, 0, cw, ch);
            canvas.toBlob((posterBlob) => {
              window.clearTimeout(timer);
              finish({ poster: posterBlob || undefined, width: vw, height: vh, duration });
            }, 'image/jpeg', 0.78);
            return;
          }
        } catch {
          // fallback without poster
        }
        window.clearTimeout(timer);
        finish({ width: vw, height: vh, duration });
      };

      video.onerror = () => {
        window.clearTimeout(timer);
        finish({});
      };
      video.onseeked = drawFrame;
      video.onloadeddata = () => {
        const dur = Number.isFinite(video.duration) && video.duration > 0 ? video.duration : 0;
        const seekTarget = dur > 0.12 ? Math.min(0.5, dur / 4) : 0;
        if (seekTarget > 0.05 && Math.abs(video.currentTime - seekTarget) > 0.05) {
          try {
            video.currentTime = seekTarget;
            // Fallback in case onseeked does not fire for malformed containers
            window.setTimeout(drawFrame, 1200);
            return;
          } catch {
            // draw current frame directly
          }
        }
        drawFrame();
      };
    } catch {
      window.clearTimeout(timer);
      finish({});
    }
  });
}

async function fetchBlobFromUrl(url: string): Promise<Blob> {
  const res = await fetch(url);
  if (!res.ok) {
    throw new Error(`读取本地附件失败 (${res.status})`);
  }
  const blob = await res.blob();
  if (!blob || blob.size === 0) {
    throw new Error('附件内容为空');
  }
  return blob;
}

function buildAndEmitLocalMessage(p: any): ApiMessage | undefined {
  const chat: ApiChat = p?.chat;
  if (!chat?.id) return undefined;

  let maxCachedId = 0;
  const chatMap = fdbClient.messagesByChatTgId.get(chat.id);
  if (chatMap) {
    chatMap.forEach((_m, id) => {
      const floorId = Math.floor(id);
      if (floorId > maxCachedId) maxCachedId = floorId;
    });
  }
  const baseId = Math.max(Math.floor(Number(p?.lastMessageId || 0)), maxCachedId, 100);
  localMessageSeq = (localMessageSeq % 899_999) + 1;
  const localId = Number((baseId + 0.0001 + localMessageSeq / 1_000_000).toFixed(6));

  let uploadingMedia: ApiMessage['content'] | undefined;
  if (p?.attachment) {
    const rawAttachment = p.attachment;
    const normalizedAttachment = rawAttachment.voice
      ? {
        ...rawAttachment,
        voice: {
          ...rawAttachment.voice,
          duration: Math.max(1, Math.round(Number(rawAttachment.voice.duration || 1))),
          ...(Array.isArray(rawAttachment.voice.waveform) && rawAttachment.voice.waveform.length > 0
            ? { waveform: rawAttachment.voice.waveform }
            : {}),
        },
      }
      : rawAttachment;
    uploadingMedia = buildUploadingMedia(normalizedAttachment);
  }

  const includeLocalText = Boolean(p?.text) && (!p?.poll || fdbFeatureFlags.isAllowed('allow_poll_extensions'));
  const content: ApiMessage['content'] = {
    ...(uploadingMedia || {}),
    ...(includeLocalText ? { text: { text: String(p.text), ...(p?.entities ? { entities: p.entities } : {}) } } : {}),
    ...(p?.sticker ? { sticker: p.sticker } : {}),
    ...(p?.gif ? { video: p.gif } : {}),
    ...(p?.audio ? { audio: p.audio } : {}),
    ...(p?.contact ? { contact: p.contact } : {}),
    ...(p?.location ? { location: p.location } : {}),
    ...(p?.dice ? { dice: { mediaType: 'dice' as const, emoticon: String(p.dice).trim(), value: -1 } } : {}),
  };

  const rawLocalQuoteText = typeof p?.replyInfo?.quoteText?.text === 'string'
    ? p.replyInfo.quoteText.text
    : '';
  const localQuoteEntities = rawLocalQuoteText && Array.isArray(p?.replyInfo?.quoteText?.entities)
    && p.replyInfo.quoteText.entities.length > 0
    ? p.replyInfo.quoteText.entities
    : undefined;
  const localQuoteOffset = rawLocalQuoteText
    && typeof p?.replyInfo?.quoteOffset === 'number'
    && p.replyInfo.quoteOffset > 0
    ? Math.floor(p.replyInfo.quoteOffset)
    : undefined;
  const replyInfo: ApiMessage['replyInfo'] = p?.replyInfo?.replyToMsgId
    ? {
      type: 'message',
      replyToMsgId: Number(p.replyInfo.replyToMsgId),
      replyToTopId: p.replyInfo.replyToTopId ? Number(p.replyInfo.replyToTopId) : undefined,
      isForumTopic: chat.isForum || undefined,
      ...(rawLocalQuoteText ? {
        isQuote: true as const,
        quoteText: localQuoteEntities
          ? { text: rawLocalQuoteText, entities: localQuoteEntities }
          : { text: rawLocalQuoteText },
        ...(localQuoteOffset !== undefined ? { quoteOffset: localQuoteOffset } : {}),
      } : {}),
    }
    : undefined;

  const isScheduled = Boolean(p?.scheduledAt);
  const groupedId = p?.groupedId ? String(p.groupedId) : undefined;
  const localMsg: ApiMessage = {
    id: localId,
    chatId: chat.id,
    content,
    date: isScheduled ? Number(p.scheduledAt) : Math.floor(Date.now() / 1000),
    isOutgoing: chat.type !== 'chatTypeChannel',
    senderId: fdbClient.currentUser ? goUserIdToTgId(fdbClient.currentUser.uid) : undefined,
    sendingState: 'messageSendingStatePending',
    replyInfo,
    groupedId,
    ...(groupedId && uploadingMedia && (uploadingMedia.photo || uploadingMedia.video) ? { isInAlbum: true } : {}),
    ...(isScheduled ? { isScheduled: true } : {}),
    ...(p?.isSilent ? { isSilent: true } : {}),
    ...(p?.effectId && fdbFeatureFlags.isAllowed('allow_message_effects') ? { effectId: String(p.effectId) } : {}),
  };

  fdbClient.emit({
    '@type': isScheduled ? 'newScheduledMessage' : 'newMessage',
    id: localMsg.id,
    chatId: chat.id,
    message: localMsg,
  });
  return localMsg;
}

export async function dispatchFdbMethod(
  fnName: string,
  args: any[],
  onProgress?: ApiOnProgress,
): Promise<any> {
  const barrierEpoch = masterCommitBarrierEpoch;
  const v34Res = await dispatchFdbV34Method(fnName, args, onProgress);
  if (v34Res.handled) {
    return v34Res.value;
  }

  const p = args[0] ?? {};

  switch (fnName) {
    // --- Lifecycle & Connection ---
    case 'destroy': {
      const noLogOut = Boolean(args[0]);
      // Multi-tab master role switch calls destroy(noLogOut=true, noClearLocalDb=true):
      // ONLY detach WebSocket so we never revoke the shared session or clear auth storage.
      if (noLogOut) {
        fdbClient.disconnectWS();
        return true;
      }
      fdbClient.beginVoluntaryLogout();
      const token = fdbClient.token || (() => {
        try {
          return readSessionValue('fdb_jwt_token') || '';
        } catch {
          return '';
        }
      })();
      fdbClient.disconnectWS();
      const baseUrl = getServerBaseUrl();
      if (token && baseUrl) {
        const controller = typeof AbortController !== 'undefined' ? new AbortController() : undefined;
        const timer = window.setTimeout(() => controller?.abort(), 1500);
        try {
          await fetch(`${baseUrl.replace(/\/+$/, '')}/api/v1/auth/logout`, {
            method: 'POST',
            headers: {
              Authorization: `Bearer ${token}`,
              'Content-Type': 'application/json',
            },
            body: '{}',
            signal: controller?.signal,
          });
        } catch {
          // Best-effort revocation; never block local logout when offline/weak-network
        } finally {
          window.clearTimeout(timer);
        }
      }
      fdbClient.clearAuthStorage();
      return true;
    }
    case 'disconnect': {
      fdbClient.disconnectWS();
      return true;
    }
    case 'abortChatRequests':
    case 'abortRequestGroup':
    case 'setForceHttpTransport':
    case 'setShouldDebugExportedSenders':
    case 'setAllowHttpTransport':
    case 'requestChannelDifference':
    case 'setOpenedChannelIds':
    case 'setLanguageCode':
    case 'setIsPremium':
    case 'broadcastLocalDbUpdateFull':
    case 'cancelWebTokenAuthorization':
    case 'repairFileReference':
    case 'provideAuthPhoneNumber':
    case 'provideAuthCode':
    case 'provideAuthRegistration':
    case 'restartAuthWithQr':
    case 'restartAuthWithPasskey': {
      return undefined;
    }

    case 'provideAuthPassword': {
      const password = String(args[0] ?? p?.password ?? '');
      try {
        const user = await fdbClient.verifyTwoFactorLogin(password);
        return Boolean(user);
      } catch (err: any) {
        const errCode = String(err?.code || err?.data?.code || err?.message || '').toUpperCase();
        fdbClient.emit({
          '@type': 'updateAuthorizationError',
          errorKey: { key: errCode.includes('PASSWORD_HASH_INVALID') ? 'ErrorIncorrectPassword' : 'ErrorUnexpected' },
          errorCode: errCode || 'PASSWORD_HASH_INVALID',
        });
        return false;
      }
    }

    case 'restartAuth': {
      fdbClient.clearPending2FA();
      fdbClient.emit({
        '@type': 'updateAuthorizationState',
        authorizationState: 'authorizationStateWaitPhoneNumber',
      });
      return true;
    }

    // --- Localization (Bundled Simplified Chinese zh-hans, zero telegram.org access) ---
    case 'fetchLanguages': {
      return [ZH_HANS_LANGUAGE, EN_LANGUAGE];
    }
    case 'fetchLanguage': {
      const langCode = p?.langCode || 'zh-hans';
      if (langCode === 'en') return EN_LANGUAGE;
      return { ...ZH_HANS_LANGUAGE, langCode };
    }
    case 'fetchLangPack': {
      const langCode = p?.langCode || 'zh-hans';
      return {
        langCode,
        fromVersion: 0,
        version: 469,
        strings: langCode === 'en' ? {} : ZH_HANS_STRINGS,
        keysToRemove: [],
      };
    }
    case 'fetchLangDifference': {
      const langCode = p?.langCode || 'zh-hans';
      const fromV = Number(p?.fromVersion || 0);
      return {
        langCode,
        fromVersion: fromV,
        version: 469,
        strings: (langCode !== 'en' && fromV < 469) ? ZH_HANS_STRINGS : {},
        keysToRemove: [],
      };
    }
    case 'fetchLangStrings': {
      const keys: string[] = p?.keys || [];
      const out: Record<string, any> = {};
      keys.forEach((k) => {
        if (ZH_HANS_STRINGS[k]) out[k] = ZH_HANS_STRINGS[k];
      });
      return out;
    }

    // --- App Config & Account Defaults ---
    case 'fetchAppConfig': {
      return buildDefaultAppConfig();
    }
    case 'fetchConfig': {
      return buildDefaultApiConfig();
    }
    case 'fetchNearestCountry': {
      return 'CN';
    }
    case 'fetchCountryList': {
      return {
        phoneCodes: [{ iso2: 'CN', countryCode: '86', defaultName: 'China', name: '中国' }],
        general: [{ iso2: 'CN', countryCode: '86', defaultName: 'China', name: '中国' }],
      };
    }
    case 'fetchCurrentUser': {
      if (!fdbClient.isAuthenticated()) return undefined;
      try {
        const res = await fdbClient.apiFetch<{ user: GoUser }>('/api/v1/auth/me');
        if (res?.user) {
          fdbClient.currentUser = res.user;
          fdbClient.usersByUid.set(res.user.uid, res.user);
        }
      } catch {
        // use cached user
      }
      if (!fdbClient.currentUser) return undefined;
      const mapped = mapGoUserToApiUser(fdbClient.currentUser, fdbClient.currentUser.uid);
      fdbClient.emit({
        '@type': 'updateCurrentUser',
        currentUser: mapped.user,
        currentUserFullInfo: mapped.fullInfo,
      });
      return { user: mapped.user, fullInfo: mapped.fullInfo };
    }
    case 'fetchNotifyDefaultSettings': {
      return {
        users: { hasSound: true, isSilent: false, shouldShowPreviews: true },
        groups: { hasSound: true, isSilent: false, shouldShowPreviews: true },
        channels: { hasSound: true, isSilent: false, shouldShowPreviews: true },
      };
    }
    case 'fetchNotificationExceptions': {
      return {};
    }
    case 'fetchWallpapers': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_themes')) {
        return { wallpapers: [] };
      }
      return { wallpapers: uploadedWallpapers };
    }
    case 'fetchChatThemes': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_themes')) {
        return { chatThemes: [] };
      }
      const chatThemes: ApiChatTheme[] = [
        {
          emoticon: '🌊',
          settings: [
            {
              baseTheme: 'classic',
              accentColor: '#2AABEE',
              outgoingColors: ['#2AABEE', '#1E88E5'],
              wallpaper: {
                slug: 'fdb_theme_ocean_light',
                isDark: false,
                settings: {
                  backgroundColor: 0xD4E8FF,
                  secondBackgroundColor: 0x8EC5F6,
                  thirdBackgroundColor: 0xC4E1FF,
                  fourthBackgroundColor: 0x6AAAE8,
                  rotation: 45,
                  emoticon: '🌊',
                },
              },
            },
            {
              baseTheme: 'night',
              accentColor: '#38BDF8',
              outgoingColors: ['#0284C7', '#0369A1'],
              wallpaper: {
                slug: 'fdb_theme_ocean_dark',
                isDark: true,
                settings: {
                  backgroundColor: 0x0B1E33,
                  secondBackgroundColor: 0x102E4A,
                  thirdBackgroundColor: 0x0D243C,
                  fourthBackgroundColor: 0x163B5C,
                  rotation: 45,
                  emoticon: '🌊',
                },
              },
            },
          ],
        },
        {
          emoticon: '🌲',
          settings: [
            {
              baseTheme: 'classic',
              accentColor: '#16A34A',
              outgoingColors: ['#22C55E', '#15803D'],
              wallpaper: {
                slug: 'fdb_theme_forest_light',
                isDark: false,
                settings: {
                  backgroundColor: 0xDCFCE7,
                  secondBackgroundColor: 0x86EFAC,
                  thirdBackgroundColor: 0xD1FAE5,
                  fourthBackgroundColor: 0x6EE7B7,
                  rotation: 135,
                  emoticon: '🌲',
                },
              },
            },
            {
              baseTheme: 'night',
              accentColor: '#4ADE80',
              outgoingColors: ['#15803D', '#166534'],
              wallpaper: {
                slug: 'fdb_theme_forest_dark',
                isDark: true,
                settings: {
                  backgroundColor: 0x0A1F16,
                  secondBackgroundColor: 0x123324,
                  thirdBackgroundColor: 0x0D291C,
                  fourthBackgroundColor: 0x18422F,
                  rotation: 135,
                  emoticon: '🌲',
                },
              },
            },
          ],
        },
        {
          emoticon: '🌅',
          settings: [
            {
              baseTheme: 'classic',
              accentColor: '#EA580C',
              outgoingColors: ['#F97316', '#EA580C'],
              wallpaper: {
                slug: 'fdb_theme_sunset_light',
                isDark: false,
                settings: {
                  backgroundColor: 0xFFEDD5,
                  secondBackgroundColor: 0xFDBA74,
                  thirdBackgroundColor: 0xFEE2E2,
                  fourthBackgroundColor: 0xFDA4AF,
                  rotation: 45,
                  emoticon: '🌅',
                },
              },
            },
            {
              baseTheme: 'night',
              accentColor: '#FB923C',
              outgoingColors: ['#C2410C', '#9A3412'],
              wallpaper: {
                slug: 'fdb_theme_sunset_dark',
                isDark: true,
                settings: {
                  backgroundColor: 0x26140D,
                  secondBackgroundColor: 0x3D1E13,
                  thirdBackgroundColor: 0x2E1614,
                  fourthBackgroundColor: 0x4A2318,
                  rotation: 45,
                  emoticon: '🌅',
                },
              },
            },
          ],
        },
        {
          emoticon: '🌌',
          settings: [
            {
              baseTheme: 'classic',
              accentColor: '#7C3AED',
              outgoingColors: ['#8B5CF6', '#6D28D9'],
              wallpaper: {
                slug: 'fdb_theme_galaxy_light',
                isDark: false,
                settings: {
                  backgroundColor: 0xEDE9FE,
                  secondBackgroundColor: 0xC4B5FD,
                  thirdBackgroundColor: 0xE0E7FF,
                  fourthBackgroundColor: 0xA5B4FC,
                  rotation: 225,
                  emoticon: '🌌',
                },
              },
            },
            {
              baseTheme: 'night',
              accentColor: '#A78BFA',
              outgoingColors: ['#6D28D9', '#5B21B6'],
              wallpaper: {
                slug: 'fdb_theme_galaxy_dark',
                isDark: true,
                settings: {
                  backgroundColor: 0x16102B,
                  secondBackgroundColor: 0x261B47,
                  thirdBackgroundColor: 0x1D1438,
                  fourthBackgroundColor: 0x31235C,
                  rotation: 225,
                  emoticon: '🌌',
                },
              },
            },
          ],
        },
        {
          emoticon: '🌸',
          settings: [
            {
              baseTheme: 'classic',
              accentColor: '#DB2777',
              outgoingColors: ['#EC4899', '#DB2777'],
              wallpaper: {
                slug: 'fdb_theme_sakura_light',
                isDark: false,
                settings: {
                  backgroundColor: 0xFCE7F3,
                  secondBackgroundColor: 0xF9A8D4,
                  thirdBackgroundColor: 0xFDF2F8,
                  fourthBackgroundColor: 0xFBCFE8,
                  rotation: 90,
                  emoticon: '🌸',
                },
              },
            },
            {
              baseTheme: 'night',
              accentColor: '#F472B6',
              outgoingColors: ['#BE185D', '#9D174D'],
              wallpaper: {
                slug: 'fdb_theme_sakura_dark',
                isDark: true,
                settings: {
                  backgroundColor: 0x29111E,
                  secondBackgroundColor: 0x421A30,
                  thirdBackgroundColor: 0x331425,
                  fourthBackgroundColor: 0x52213B,
                  rotation: 90,
                  emoticon: '🌸',
                },
              },
            },
          ],
        },
        {
          emoticon: '🔥',
          settings: [
            {
              baseTheme: 'classic',
              accentColor: '#DC2626',
              outgoingColors: ['#EF4444', '#DC2626'],
              wallpaper: {
                slug: 'fdb_theme_flame_light',
                isDark: false,
                settings: {
                  backgroundColor: 0xFEE2E2,
                  secondBackgroundColor: 0xFCA5A5,
                  thirdBackgroundColor: 0xFFEDD5,
                  fourthBackgroundColor: 0xFDBA74,
                  rotation: 315,
                  emoticon: '🔥',
                },
              },
            },
            {
              baseTheme: 'night',
              accentColor: '#F87171',
              outgoingColors: ['#B91C1C', '#991B1B'],
              wallpaper: {
                slug: 'fdb_theme_flame_dark',
                isDark: true,
                settings: {
                  backgroundColor: 0x2A0F0F,
                  secondBackgroundColor: 0x451717,
                  thirdBackgroundColor: 0x361311,
                  fourthBackgroundColor: 0x571E1A,
                  rotation: 315,
                  emoticon: '🔥',
                },
              },
            },
          ],
        },
      ];
      return { chatThemes };
    }
    case 'fetchContentSettings': {
      const res = await fdbClient.apiFetch<{
        sensitive_enabled?: boolean;
        sensitive_can_change?: boolean;
        can_change_sensitive?: boolean;
      }>('/api/v1/account/content-settings').catch(() => undefined);
      if (typeof res?.sensitive_enabled === 'boolean') {
        contentSensitiveEnabled = res.sensitive_enabled;
      }
      const canChange = res?.sensitive_can_change ?? res?.can_change_sensitive;
      return {
        isSensitiveEnabled: Boolean(res?.sensitive_enabled ?? contentSensitiveEnabled),
        canChangeSensitive: canChange !== false,
      };
    }
    case 'updateContentSettings': {
      const sensitiveEnabled = Boolean(
        typeof args[0] === 'boolean'
          ? args[0]
          : (p?.isSensitiveEnabled ?? p?.sensitiveEnabled ?? p?.sensitive_enabled),
      );
      await fdbClient.apiFetch('/api/v1/account/content-settings', {
        method: 'PUT',
        body: JSON.stringify({ sensitive_enabled: sensitiveEnabled }),
      });
      contentSensitiveEnabled = sensitiveEnabled;
      return true;
    }
    case 'fetchPrivacySettings': {
      return { visibility: 'everybody', allowUserIds: [], allowChatIds: [], blockUserIds: [], blockChatIds: [] };
    }
    case 'fetchGlobalPrivacySettings': {
      return {
        shouldArchiveAndMuteNewNonContact: false,
        shouldHideReadMarks: false,
        shouldNewNonContactPeersRequirePremium: false,
      };
    }
    case 'setPrivacySettings': {
      const privacy = p?.visibility === 'nobody' ? 'nobody' : p?.visibility === 'contacts' ? 'contacts' : 'everyone';
      await fdbClient.apiFetch('/api/v1/account/profile', {
        method: 'PATCH',
        body: JSON.stringify({ online_privacy: privacy }),
      }).catch(() => undefined);
      return true;
    }

    // --- Chats, Contacts & Presence (v3.1 Paginated 50K Scale) ---
    case 'fetchChats': {
      if (!fdbClient.isAuthenticated()) return undefined;
      const archived = Boolean(p?.archived);
      const limit = Math.min(Math.max(Number(p?.limit || 30), 10), 100);
      const folderKey = archived ? 'archived' : 'active';
      const isNextPage = Boolean(p?.offsetDate || p?.offsetId || p?.offsetPeer);
      const cursor = isNextPage ? (dialogsCursorByFolder.get(folderKey) || '') : '';
      if (!isNextPage) {
        dialogsCursorByFolder.delete(folderKey);
      } else if (!cursor) {
        return {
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
        };
      }

      const me = fdbClient.currentUser!;
      const globalProtect = fdbFeatureFlags.isAllowed('global_protect_content');
      const [dialogRes] = await Promise.all([
        fdbClient.apiFetch<{
          dialogs?: GoDialogSummary[];
          next_cursor?: string;
          has_more?: boolean;
        }>(
          `/api/v1/dialogs?archived=${archived ? 'true' : 'false'}&limit=${limit}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}`,
        ).catch(() => ({ dialogs: [], next_cursor: '', has_more: false })),
        !isNextPage && !archived ? fdbClient.refreshContactsCache() : Promise.resolve(),
      ]);

      const dialogs = dialogRes?.dialogs || [];
      const nextCursor = dialogRes?.next_cursor || '';
      if (nextCursor) {
        dialogsCursorByFolder.set(folderKey, nextCursor);
      } else {
        dialogsCursorByFolder.delete(folderKey);
      }

      const users: ApiUser[] = [];
      const userStatusesById: Record<string, ApiUserStatus> = {};
      const chats: ApiChat[] = [];
      const chatIds: string[] = [];
      const messages: ApiMessage[] = [];
      const lastMessageByChatId: Record<string, number> = {};
      const threadReadStatesById: Record<string, any> = {};
      const threadInfos: any[] = [];
      const draftsById: Record<string, any> = {};
      const orderedPinnedIds: string[] = [];
      const notifyExceptionById: Record<string, any> = {};
      const visiblePresenceUids: string[] = [];

      if (!isNextPage && !archived) {
        const selfMapped = mapGoUserToApiUser(me, me.uid);
        users.push(selfMapped.user);
        userStatusesById[selfMapped.user.id] = selfMapped.status;
      }

      for (const d of dialogs) {
        let chat: ApiChat | undefined;
        let groupId: string | undefined;
        if (d.channel_type === 2 && d.group) {
          groupId = d.group.group_id;
          fdbClient.groupsById.set(d.group.group_id, d.group);
          const mapped = mapGoGroupToApiChat(d.group, me.uid, me.role);
          chat = mapped.chat;
        } else if (d.peer_user) {
          if (d.peer_user.uid === me.uid && !fdbFeatureFlags.isAllowed('allow_saved_messages')) {
            continue;
          }
          const existingPeer = fdbClient.usersByUid.get(d.peer_user.uid) as (GoUser & GoContact) | undefined;
          const mergedPeer: GoContact = {
            ...(existingPeer as GoContact | undefined),
            ...d.peer_user,
            fdb_id: d.peer_user.fdb_id ?? existingPeer?.fdb_id,
            is_contact: d.peer_user.is_contact !== undefined ? d.peer_user.is_contact : existingPeer?.is_contact,
            is_mutual_contact: d.peer_user.is_mutual_contact !== undefined
              ? d.peer_user.is_mutual_contact
              : existingPeer?.is_mutual_contact,
            remark: d.peer_user.remark ?? d.peer_user.contact_remark ?? (existingPeer as GoContact | undefined)?.remark,
            note: d.peer_user.note ?? d.peer_user.contact_note ?? (existingPeer as GoContact | undefined)?.note,
          };
          fdbClient.usersByUid.set(d.peer_user.uid, mergedPeer);
          visiblePresenceUids.push(d.peer_user.uid);
          const mapped = mapGoUserToApiUser(mergedPeer, me.uid);
          users.push(mapped.user);
          userStatusesById[mapped.user.id] = mapped.status;
          chat = mapGoUserToPrivateChat(mergedPeer, me.uid, true);
        }
        if (!chat) continue;

        if (d.is_archived) chat.folderId = 1;
        const nowSec = Math.floor(Date.now() / 1000);
        const muteUntilSec = d.mute_until ? isoToUnixSec(d.mute_until, 0) : 0;
        const isTimedMuteActive = d.is_muted !== false && muteUntilSec > nowSec;
        const isIndefiniteMute = Boolean(d.is_muted) && muteUntilSec === 0;
        if (isTimedMuteActive || isIndefiniteMute) {
          notifyExceptionById[chat.id] = {
            mutedUntil: isTimedMuteActive ? muteUntilSec : 2147483647,
            hasSound: false,
          } satisfies ApiPeerNotifySettings;
        }
        if (d.ttl_sec) chat.ttlPeriod = d.ttl_sec;
        if (globalProtect || d.protect_content || d.group?.protect_content) chat.isProtected = true;

        chats.push(chat);
        chatIds.push(chat.id);
        if (d.is_pinned) {
          orderedPinnedIds.push(chat.id);
        }
        if (d.last_message) {
          const apiMsg = mapGoAuditMessageToApiMessage(d.last_message, chat.id, me.uid, groupId);
          fdbClient.rememberMessage(chat.id, apiMsg, d.last_message);
          messages.push(apiMsg);
          lastMessageByChatId[chat.id] = apiMsg.id;
        }
        const lastReadOutboxMessageId = d.last_read_outbox_msg_id
          ? goMsgIdToTgNum(chat.id, d.last_read_outbox_msg_id, d.last_read_outbox_msg_at, d.last_read_outbox_tg_msg_id)
          : (d.last_read_outbox_tg_msg_id || undefined);
        const lastReadInboxMessageId = d.last_read_inbox_msg_id
          ? goMsgIdToTgNum(chat.id, d.last_read_inbox_msg_id, d.last_read_inbox_msg_at, d.last_read_inbox_tg_msg_id)
          : (d.last_read_inbox_tg_msg_id || undefined);
        threadReadStatesById[chat.id] = {
          unreadCount: d.unread_count || 0,
          hasUnreadMark: Boolean(d.marked_unread),
          unreadMentionsCount: Number(d.unread_mentions_count || 0),
          unreadReactionsCount: Number(d.unread_reactions_count || 0),
          ...(lastReadOutboxMessageId ? { lastReadOutboxMessageId } : {}),
          ...(lastReadInboxMessageId ? { lastReadInboxMessageId } : {}),
        };
        threadInfos.push({
          isCommentsInfo: false,
          chatId: chat.id,
          threadId: MAIN_THREAD_ID,
          lastMessageId: lastMessageByChatId[chat.id],
        });
        if (fdbFeatureFlags.isAllowed('allow_cloud_drafts')) {
          const draftText = d.draft?.text || d.draft_text || '';
          const draftReplyRaw = d.draft?.reply_to_msg_id || d.draft_reply_to || '';
          if (draftText || draftReplyRaw) {
            let replyInfo: { type: 'message'; replyToMsgId: number } | undefined;
            if (draftReplyRaw) {
              const numericReply = Number(draftReplyRaw);
              const replyToMsgId = Number.isSafeInteger(numericReply) && numericReply > 0
                ? numericReply
                : goMsgIdToTgNum(chat.id, draftReplyRaw);
              if (replyToMsgId > 0) {
                replyInfo = { type: 'message', replyToMsgId };
              }
            }
            draftsById[chat.id] = {
              ...(draftText ? { text: { text: draftText } } : {}),
              ...(replyInfo ? { replyInfo } : {}),
              date: isoToUnixSec(
                d.draft?.updated_at || d.last_message_at || d.last_message?.created_at,
                Math.floor(Date.now() / 1000),
              ),
            };
          }
        }
        const rawAiStyle = (d as any).ai_style;
        const mappedAiStyle = mapServerAiChatStyleToApi(rawAiStyle);
        if (mappedAiStyle) {
          fdbClient.aiStylesByChatId.set(chat.id, mappedAiStyle);
        } else if (rawAiStyle === null) {
          fdbClient.aiStylesByChatId.delete(chat.id);
        }
        if (!d.last_message && d.last_message_at && !chat.creationDate) {
          const lastAtSec = isoToUnixSec(d.last_message_at, 0);
          if (lastAtSec > 0) {
            chat.creationDate = lastAtSec;
          }
        }
      }

      // Include Saved Messages on first page of active chat list only if allow_saved_messages is enabled
      if (!isNextPage && !archived && fdbFeatureFlags.isAllowed('allow_saved_messages')) {
        const savedChat = mapGoUserToPrivateChat(me, me.uid, true);
        if (!chatIds.includes(savedChat.id)) {
          chats.push(savedChat);
          chatIds.push(savedChat.id);
          threadReadStatesById[savedChat.id] = {
            unreadCount: 0,
            unreadMentionsCount: 0,
            unreadReactionsCount: 0,
          };
          threadInfos.push({
            isCommentsInfo: false,
            chatId: savedChat.id,
            threadId: MAIN_THREAD_ID,
          });
        }
      }

      // Subscribe viewport contacts to live presence (eliminating 50K BroadcastAll storms!)
      if (visiblePresenceUids.length > 0 && fdbFeatureFlags.isAllowed('allow_online_presence')) {
        fdbClient.subscribePresence(visiblePresenceUids);
      }
      if (!isNextPage && !archived && chats.length > 0) {
        void cacheDialogsSnapshot(me.uid, chats);
      }

      const aiStylesById: Record<string, any> = {};
      for (const cid of chatIds) {
        const cachedStyle = fdbClient.aiStylesByChatId.get(cid);
        if (cachedStyle) {
          aiStylesById[cid] = cachedStyle;
        }
      }

      const lastMsg = messages[messages.length - 1];
      return {
        chatIds,
        chats,
        users,
        userStatusesById,
        draftsById,
        aiStylesById,
        threadReadStatesById,
        threadInfos,
        orderedPinnedIds,
        totalChatCount: chatIds.length,
        messages,
        notifyExceptionById,
        lastMessageByChatId,
        nextOffsetDate: nextCursor ? (lastMsg?.date || Math.floor(Date.now() / 1000)) : undefined,
        isFullyLoaded: !nextCursor,
      };
    }

    case 'fetchPinnedDialogs': {
      const me = fdbClient.currentUser;
      const listType = String(p?.listType || 'active');
      const archived = listType === 'archived';
      const res = await fdbClient.apiFetch<{ dialogs?: GoDialogSummary[] }>(
        `/api/v1/dialogs?archived=${archived ? 'true' : 'false'}&limit=50`,
      ).catch(() => ({ dialogs: [] }));
      const dialogIds: string[] = [];
      const chats: ApiChat[] = [];
      const users: ApiUser[] = [];
      const messages: ApiMessage[] = [];
      const seenChatIds = new Set<string>();
      const seenUserIds = new Set<string>();
      const globalProtect = fdbFeatureFlags.isAllowed('global_protect_content');

      for (const d of res?.dialogs || []) {
        if (!d.is_pinned) continue;
        let chat: ApiChat | undefined;
        let groupId: string | undefined;

        if (d.channel_type === 2 && d.group) {
          groupId = d.group.group_id;
          fdbClient.groupsById.set(d.group.group_id, d.group);
          chat = mapGoGroupToApiChat(d.group, me?.uid, me?.role).chat;
        } else if (d.peer_user) {
          fdbClient.usersByUid.set(d.peer_user.uid, d.peer_user);
          const mappedUser = mapGoUserToApiUser(d.peer_user, me?.uid);
          if (!seenUserIds.has(mappedUser.user.id)) {
            seenUserIds.add(mappedUser.user.id);
            users.push(mappedUser.user);
          }
          chat = mapGoUserToPrivateChat(d.peer_user, me?.uid);
        }

        if (!chat || seenChatIds.has(chat.id)) continue;
        if (d.is_archived) chat.folderId = 1;
        if (d.ttl_sec) chat.ttlPeriod = d.ttl_sec;
        if (globalProtect || d.protect_content || d.group?.protect_content) chat.isProtected = true;

        seenChatIds.add(chat.id);
        dialogIds.push(chat.id);
        chats.push(chat);

        if (d.last_message) {
          const apiMsg = mapGoAuditMessageToApiMessage(d.last_message, chat.id, me?.uid, groupId);
          fdbClient.rememberMessage(chat.id, apiMsg, d.last_message);
          messages.push(apiMsg);
        }
      }

      return { dialogIds, chats, users, messages };
    }

    case 'fetchContactList': {
      const [res, cfRes] = await Promise.all([
        fdbClient.apiFetch<{ contacts?: GoContact[] }>('/api/v1/contacts?limit=100').catch(() => ({ contacts: [] })),
        fdbFeatureFlags.isAllowed('allow_stories')
          ? fdbClient.apiFetch<{ user_ids?: any[]; close_friends?: any[]; users?: any[] }>('/api/v1/stories/close-friends')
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
      const users: ApiUser[] = [];
      const userStatusesById: Record<string, ApiUserStatus> = {};
      for (const c of res?.contacts || []) {
        markKnownContact(c.uid, true);
        const existing = fdbClient.usersByUid.get(c.uid) as GoUser | undefined;
        const merged: GoContact = {
          ...existing,
          ...c,
          fdb_id: c.fdb_id ?? existing?.fdb_id,
          is_contact: true,
          is_mutual_contact: c.is_mutual_contact ?? existing?.is_mutual_contact,
          is_close_friend: cfRes
            ? closeFriendSet.has(c.uid)
            : (c.is_close_friend ?? existing?.is_close_friend),
          contact_remark: c.remark ?? c.contact_remark ?? existing?.contact_remark,
          contact_note: c.note ?? c.contact_note ?? existing?.contact_note,
          phone: c.phone !== undefined ? c.phone : existing?.phone,
          phone_visible: c.phone_visible !== undefined ? c.phone_visible : existing?.phone_visible,
        };
        fdbClient.usersByUid.set(c.uid, merged);
        const mapped = mapGoUserToApiUser(merged, fdbClient.currentUser?.uid);
        users.push(mapped.user);
        userStatusesById[mapped.user.id] = mapped.status;
      }
      return { users, userStatusesById };
    }

    case 'fetchFullChat': {
      const chat: ApiChat = p?.chat || p;
      if (!chat?.id) return undefined;
      const peer = resolveGoPeer(chat.id);
      if (!peer) return undefined;

      const [pinsRes, translationsRes] = await Promise.all([
        fdbClient.apiFetch<{ pins?: GoPinnedMessage[] }>(
          `/api/v1/channels/pins?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
        ).catch(() => ({ pins: [] })),
        fdbClient.apiFetch<{ disabled?: boolean; auto_translate?: boolean }>(
          `/api/v1/channels/translations?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
        ).catch(() => undefined),
      ]);
      const isTranslationDisabled = translationsRes?.disabled ? (true as const) : undefined;
      const hasAutoTranslation = translationsRes?.auto_translate ? (true as const) : undefined;

      const topPin = pinsRes?.pins?.[0];
      const pinnedMessageId = topPin
        ? goMsgIdToTgNum(chat.id, topPin.message_id, topPin.created_at || topPin.pinned_at, topPin.tg_msg_id)
        : undefined;

      if (peer.channelType === 2) {
        const allowViewMembers = fdbFeatureFlags.isAllowed('allow_view_group_members');
        const [gMembersRes, activeCallRes] = await Promise.all([
          allowViewMembers
            ? fdbClient.apiFetch<{ members?: GoGroupMemberInfo[]; total?: number }>(
              `/api/v1/groups/${encodeURIComponent(peer.channelId)}/members?limit=50`,
            ).catch(() => ({ members: [], total: 0 }))
            : Promise.resolve({ members: [] as GoGroupMemberInfo[], total: 0 }),
          fdbFeatureFlags.isAllowed('allow_group_call')
            ? fdbClient.apiFetch<{ call?: any }>(`/api/v1/groups/${encodeURIComponent(peer.channelId)}/call`).catch(() => ({ call: undefined }))
            : Promise.resolve({ call: undefined }),
        ]);
        const g = fdbClient.groupsById.get(peer.channelId);
        if (g) {
          const { fullInfo } = mapGoGroupToApiChat(g, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          if (pinnedMessageId) {
            (fullInfo as any).pinnedMessageId = pinnedMessageId;
          }
          if (translationsRes) {
            fullInfo.isTranslationDisabled = isTranslationDisabled;
          }
          if (!fdbFeatureFlags.isAllowed('allow_group_invite_link')) {
            fullInfo.inviteLink = undefined;
          }
          let groupCall: any;
          if (activeCallRes?.call?.is_active) {
            groupCall = mapGoGroupCallToApiGroupCall(activeCallRes.call, fdbClient.currentUser?.uid);
            fullInfo.groupCallId = groupCall.id;
            fdbClient.emit({ '@type': 'updateGroupCall', call: groupCall });
          }
          const userStatusesById: Record<string, ApiUserStatus> = {};
          const pageMembers = (gMembersRes?.members || []).map((m) => {
            const existing = fdbClient.usersByUid.get(m.uid) as GoUser | undefined;
            const goU: GoUser = {
              ...existing,
              uid: m.uid,
              username: m.username,
              nickname: m.nickname,
              phone: m.phone !== undefined ? m.phone : existing?.phone,
              avatar_url: m.avatar_url,
              role: existing?.role || 'user',
              online: m.online,
            };
            fdbClient.usersByUid.set(m.uid, goU);
            const mapped = mapGoUserToApiUser(goU, fdbClient.currentUser?.uid);
            userStatusesById[mapped.user.id] = mapped.status;
            fdbClient.emit({
              '@type': 'updateUser',
              id: mapped.user.id,
              user: mapped.user,
              fullInfo: mapped.fullInfo,
            });
            const memberBannedRights = parseServerBannedRights(
              (m as any).banned_rights ?? m.banned_rights_json,
              m.is_muted,
              m.banned_until,
            );
            if (fdbClient.currentUser && m.uid === fdbClient.currentUser.uid) {
              const prevRole = g.my_role;
              const prevRights = g.my_admin_rights;
              g.my_role = m.role || (m.uid === g.owner_uid ? 'owner' : 'member');
              g.my_admin_rights = m.admin_rights;
              if (prevRole !== g.my_role || JSON.stringify(prevRights) !== JSON.stringify(g.my_admin_rights)) {
                const remapped = mapGoGroupToApiChat(g, fdbClient.currentUser.uid, fdbClient.currentUser.role);
                fdbClient.emit({
                  '@type': 'updateChat',
                  id: remapped.chat.id,
                  chat: {
                    isOwner: remapped.chat.isOwner,
                    adminRights: remapped.chat.adminRights,
                    currentUserBannedRights: remapped.chat.currentUserBannedRights,
                  },
                  noTopChatsRequest: true,
                });
              }
            }
            const allowMemberTags = fdbFeatureFlags.isAllowed('allow_member_tags');
            const resolvedRank = m.custom_rank || m.custom_title || m.title || g.member_titles?.[m.uid];
            return {
              userId: mapped.user.id,
              isOwner: (m.role === 'owner' || m.uid === g.owner_uid ? true : undefined) as true | undefined,
              isAdmin: (m.role === 'owner' || m.role === 'admin' ? true : undefined) as true | undefined,
              rank: allowMemberTags ? resolvedRank : undefined,
              ...(memberBannedRights ? { bannedRights: memberBannedRights } : {}),
            };
          });
          if (allowViewMembers && pageMembers.length > 0) {
            fullInfo.members = pageMembers;
          } else if (!allowViewMembers) {
            fullInfo.members = [];
            (fullInfo as any).areParticipantsHidden = true;
          }
          // Keep chat header membersCount consistent with actual Right Info member list count
          const reportedTotal = Number(gMembersRes?.total || 0);
          const actualCount = (allowViewMembers && pageMembers.length > 0 && pageMembers.length < 50)
            ? pageMembers.length
            : (Math.max(reportedTotal, pageMembers.length) || g.member_count || g.member_uids?.length || 1);
          g.member_count = actualCount;
          fdbClient.groupsById.set(peer.channelId, g);
          fdbClient.emit({
            '@type': 'updateChat',
            id: chat.id,
            chat: {
              membersCount: actualCount,
              isCallActive: Boolean(groupCall) || undefined,
              ...(translationsRes ? { hasAutoTranslation } : {}),
            },
          });
          return {
            fullInfo,
            chats: [{
              ...chat,
              membersCount: actualCount,
              isCallActive: Boolean(groupCall) || undefined,
              ...(translationsRes ? { hasAutoTranslation } : {}),
            }],
            userStatusesById,
            membersCount: actualCount,
            ...(groupCall ? { groupCall } : {}),
          };
        }
      }

      if (translationsRes) {
        fdbClient.emit({
          '@type': 'updateUserFullInfo',
          id: chat.id,
          fullInfo: { isTranslationDisabled },
        });
        fdbClient.emit({
          '@type': 'updateChat',
          id: chat.id,
          chat: { hasAutoTranslation },
        });
      }

      return {
        fullInfo: {
          about: fdbClient.usersByUid.get(peer.channelId)?.bio || '',
          hasPinnedStories: false,
          enabledReactions: { type: 'all' },
          ...(pinnedMessageId ? { pinnedMessageId } : {}),
          ...(translationsRes ? { isTranslationDisabled } : {}),
        },
        chats: [{ ...chat, ...(translationsRes ? { hasAutoTranslation } : {}) }],
        userStatusesById: {},
      };
    }

    case 'fetchPeerSettings': {
      const peerObj = p?.peer || p?.user || p?.chat || p;
      const peerId = String(peerObj?.id || p?.peerId || '');
      const uid = tgIdToGoUserId(peerId);
      if (!uid) {
        return {
          settings: {
            canAddContact: false,
            canBlockContact: false,
            canReportSpam: false,
          },
        };
      }
      if (!fdbClient.usersByUid.has(uid)) {
        try {
          const res = await fdbClient.apiFetch<any>(`/api/v1/users/${encodeURIComponent(uid)}`);
          const remote = res?.user ? res.user : res;
          if (remote?.uid) {
            if (typeof remote.is_contact === 'boolean') {
              markKnownContact(remote.uid, remote.is_contact);
            }
            fdbClient.usersByUid.set(remote.uid, remote);
          }
        } catch {
          // Best-effort lookup; fall back to knownContactUids
        }
      }
      return {
        settings: buildPeerSettingsForUid(uid),
      };
    }

    case 'fetchMembers': {
      if (!fdbFeatureFlags.isAllowed('allow_view_group_members')) {
        return { members: [], users: [], userStatusesById: {} };
      }
      const chat: ApiChat = p?.chat;
      const groupId = tgIdToGoGroupId(chat?.id);
      if (!groupId) return { members: [], users: [], userStatusesById: {} };
      const q = String(p?.query || '').trim();
      const offset = Number(p?.offset || 0);
      const limit = Math.min(Number(p?.limit || 50), 200);
      const res = await fdbClient.apiFetch<{ members?: GoGroupMemberInfo[]; total?: number }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/members?limit=${limit}&cursor=${offset}${q ? `&q=${encodeURIComponent(q)}` : ''}`,
      ).catch(() => ({ members: [], total: 0 }));

      const users: ApiUser[] = [];
      const userStatusesById: Record<string, ApiUserStatus> = {};
      const members = (res?.members || []).map((m) => {
        const existing = fdbClient.usersByUid.get(m.uid) as GoUser | undefined;
        const goU: GoUser = {
          ...existing,
          uid: m.uid,
          fdb_id: m.fdb_id ?? existing?.fdb_id,
          username: m.username,
          nickname: m.nickname,
          phone: m.phone !== undefined ? m.phone : existing?.phone,
          avatar_url: m.avatar_url,
          role: existing?.role || 'user',
          online: m.online,
        };
        fdbClient.usersByUid.set(m.uid, goU);
        const mapped = mapGoUserToApiUser(goU, fdbClient.currentUser?.uid);
        users.push(mapped.user);
        userStatusesById[mapped.user.id] = mapped.status;
        const memberBannedRights = parseServerBannedRights(
          (m as any).banned_rights ?? m.banned_rights_json,
          m.is_muted,
          m.banned_until,
        );
        const allowMemberTags = fdbFeatureFlags.isAllowed('allow_member_tags');
        const resolvedRank = m.custom_rank || m.custom_title || m.title;
        return {
          userId: mapped.user.id,
          isOwner: m.role === 'owner' ? true : undefined,
          isAdmin: m.role === 'owner' || m.role === 'admin' ? true : undefined,
          rank: allowMemberTags ? resolvedRank : undefined,
          ...(memberBannedRights ? { bannedRights: memberBannedRights } : {}),
        };
      });
      return { members, users, userStatusesById };
    }

    case 'fetchChat': {
      const me = fdbClient.currentUser;
      const chatType = String(p?.type || '').trim();
      const buildResult = (chat: ApiChat) => {
        const aiStyle = fdbClient.aiStylesByChatId.get(chat.id);
        fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat, noTopChatsRequest: true });
        return {
          chatId: chat.id,
          chat,
          peerDialog: aiStyle ? { aiStyle } : {},
        };
      };

      if (chatType === 'self') {
        if (!me) return undefined;
        const selfChat = mapGoUserToPrivateChat(me, me.uid, true);
        return buildResult(selfChat);
      }

      if (chatType === 'support') {
        const existingSys = fdbClient.usersByUid.get('sys_777000')
          || fdbClient.usersByUid.get('777000');
        const sysGoUser: GoUser = existingSys
          ? { ...existingSys, role: existingSys.role || 'super_admin' }
          : {
            uid: 'sys_777000',
            fdb_id: 777000,
            username: 'fadianbao',
            nickname: '发电报官方通知',
            role: 'super_admin',
            online: true,
          };
        fdbClient.usersByUid.set(sysGoUser.uid, sysGoUser);
        const mappedUser = mapGoUserToApiUser(sysGoUser, me?.uid);
        mappedUser.user.id = '777000';
        mappedUser.user.type = 'userTypeRegular';
        mappedUser.user.isVerified = true;
        fdbClient.emit({
          '@type': 'updateUser',
          id: '777000',
          user: mappedUser.user,
          fullInfo: mappedUser.fullInfo,
        });
        const supportChat = mapGoUserToPrivateChat(sysGoUser, me?.uid);
        supportChat.id = '777000';
        supportChat.isVerified = true;
        return buildResult(supportChat);
      }

      const user: ApiUser | undefined = p?.user;
      if (user?.id) {
        if (me && user.id === goUserIdToTgId(me.uid, me.fdb_id)) {
          return buildResult(mapGoUserToPrivateChat(me, me.uid, true));
        }
        const uid = tgIdToGoUserId(user.id);
        let goUser = uid ? fdbClient.usersByUid.get(uid) : undefined;
        if (!goUser && uid) {
          const res = await fdbClient.apiFetch<{ user?: GoUser } & Partial<GoUser>>(
            `/api/v1/users/${encodeURIComponent(uid)}`,
          ).catch(() => undefined);
          const candidate = res?.user || res;
          if (candidate?.uid) {
            goUser = candidate as GoUser;
            fdbClient.usersByUid.set(goUser.uid, goUser);
          }
        }
        if (goUser) {
          return buildResult(mapGoUserToPrivateChat(goUser, me?.uid));
        }
      }
      return undefined;
    }

    case 'fetchFullUser': {
      const id = String(p?.id || '');
      const uid = tgIdToGoUserId(id);
      if (!uid) return undefined;
      const existing = fdbClient.usersByUid.get(uid) as GoUser | undefined;
      let remote: any;
      let peerTransRes: { disabled?: boolean; auto_translate?: boolean } | undefined;
      try {
        const [res, trRes] = await Promise.all([
          fdbClient.apiFetch<any>(`/api/v1/users/${encodeURIComponent(uid)}`).catch(() => undefined),
          fdbClient.apiFetch<{ disabled?: boolean; auto_translate?: boolean }>(
            `/api/v1/channels/translations?channel_id=${encodeURIComponent(uid)}&channel_type=1`,
          ).catch(() => undefined),
        ]);
        remote = res?.user ? res.user : res;
        peerTransRes = trRes;
      } catch {
        remote = undefined;
      }
      if (!remote && !existing) return undefined;

      const merged: GoUser = {
        ...(existing || {}),
        ...(remote || {}),
        uid,
        fdb_id: remote?.fdb_id ?? existing?.fdb_id,
        username: remote?.username ?? existing?.username ?? '',
        nickname: remote?.nickname ?? existing?.nickname ?? '',
        role: remote?.role ?? existing?.role ?? 'member',
        phone: remote
          ? (remote.phone_visible === false ? '' : (remote.phone ?? ''))
          : (existing?.phone || ''),
        phone_visible: remote?.phone_visible ?? existing?.phone_visible,
        is_contact: remote?.is_contact ?? existing?.is_contact,
        is_mutual_contact: remote?.is_mutual_contact ?? existing?.is_mutual_contact,
        contact_remark: remote?.contact_remark !== undefined
          ? String(remote.contact_remark || '')
          : (existing?.contact_remark ?? existing?.remark),
        remark: remote?.contact_remark !== undefined
          ? String(remote.contact_remark || '')
          : (existing?.remark ?? existing?.contact_remark),
        contact_note: remote?.contact_note !== undefined
          ? String(remote.contact_note || '')
          : (existing?.contact_note ?? existing?.note),
        note: remote?.contact_note !== undefined
          ? String(remote.contact_note || '')
          : (existing?.note ?? existing?.contact_note),
        no_forwards_my_enabled: remote?.no_forwards_my_enabled !== undefined
          ? Boolean(remote.no_forwards_my_enabled)
          : existing?.no_forwards_my_enabled,
        no_forwards_peer_enabled: remote?.no_forwards_peer_enabled !== undefined
          ? Boolean(remote.no_forwards_peer_enabled)
          : existing?.no_forwards_peer_enabled,
        username_locked: remote?.username_locked !== undefined
          ? Boolean(remote.username_locked)
          : existing?.username_locked,
        avatar_photo_id: remote?.avatar_photo_id !== undefined
          ? String(remote.avatar_photo_id || '')
          : (remote?.avatar_url !== undefined && remote.avatar_url !== existing?.avatar_url
            ? ''
            : existing?.avatar_photo_id),
        avatar_video_url: remote?.avatar_video_url !== undefined
          ? String(remote.avatar_video_url || '')
          : (remote?.has_video_avatar === false ? '' : existing?.avatar_video_url),
        video_file_id: remote?.video_file_id !== undefined
          ? String(remote.video_file_id || '')
          : (remote?.has_video_avatar === false ? '' : existing?.video_file_id),
        video_start_ts: remote?.video_start_ts !== undefined
          ? Number(remote.video_start_ts || 0)
          : (remote?.avatar_video_start_ts !== undefined
            ? Number(remote.avatar_video_start_ts || 0)
            : (remote?.has_video_avatar === false ? 0 : (existing?.video_start_ts ?? existing?.avatar_video_start_ts))),
        avatar_video_start_ts: remote?.video_start_ts !== undefined
          ? Number(remote.video_start_ts || 0)
          : (remote?.avatar_video_start_ts !== undefined
            ? Number(remote.avatar_video_start_ts || 0)
            : (remote?.has_video_avatar === false ? 0 : (existing?.avatar_video_start_ts ?? existing?.video_start_ts))),
        has_video_avatar: remote?.has_video_avatar !== undefined
          ? Boolean(remote.has_video_avatar)
          : existing?.has_video_avatar,
      };
      if (remote && typeof remote.is_contact === 'boolean') {
        markKnownContact(uid, remote.is_contact);
      }
      fdbClient.usersByUid.set(uid, merged);
      if (fdbClient.currentUser && fdbClient.currentUser.uid === uid) {
        fdbClient.currentUser = { ...fdbClient.currentUser, ...merged };
      }

      const mapped = mapGoUserToApiUser(merged, fdbClient.currentUser?.uid);
      mapped.fullInfo.settings = buildPeerSettingsForUid(uid);
      if (peerTransRes) {
        mapped.fullInfo.isTranslationDisabled = peerTransRes.disabled ? true : undefined;
      }
      if (fdbClient.blockedUids.has(uid)) {
        mapped.fullInfo.isBlocked = true;
      }
      if (typeof remote?.has_pinned_stories === 'boolean') {
        mapped.fullInfo.hasPinnedStories = remote.has_pinned_stories;
      } else if (fdbFeatureFlags.isAllowed('allow_stories')) {
        const peerStoriesRes = await fdbClient.apiFetch<{ stories?: any[] }>(
          `/api/v1/stories/peer/${encodeURIComponent(uid)}`,
        ).catch(() => undefined);
        if (Array.isArray(peerStoriesRes?.stories)) {
          mapped.fullInfo.hasPinnedStories = peerStoriesRes.stories.some((st) => Boolean(st?.is_pinned));
          if (peerStoriesRes.stories.length > 0) {
            mapped.user.hasStories = true;
          }
        }
      }
      const chat = mapGoUserToPrivateChat(merged, fdbClient.currentUser?.uid);
      fdbClient.emit({
        '@type': 'updateUser',
        id: mapped.user.id,
        user: mapped.user,
        fullInfo: mapped.fullInfo,
      });
      fdbClient.emit({
        '@type': 'updateUserFullInfo',
        id: mapped.user.id,
        fullInfo: mapped.fullInfo,
      });
      if (uid !== fdbClient.currentUser?.uid) {
        fdbClient.emit({
          '@type': 'updateChat',
          id: chat.id,
          chat: { title: chat.title, avatarPhotoId: chat.avatarPhotoId },
          noTopChatsRequest: true,
        });
      }
      return {
        user: mapped.user,
        fullInfo: mapped.fullInfo,
        users: [mapped.user],
        chats: [],
        userStatusesById: { [mapped.user.id]: mapped.status },
      };
    }

    case 'fetchUsers': {
      const reqUsers: ApiUser[] = p?.users || [];
      const users: ApiUser[] = [];
      const userStatusesById: Record<string, ApiUserStatus> = {};
      reqUsers.forEach((u) => {
        const uid = tgIdToGoUserId(u.id);
        const cached = uid ? fdbClient.usersByUid.get(uid) : undefined;
        if (cached) {
          const mapped = mapGoUserToApiUser(cached, fdbClient.currentUser?.uid);
          users.push(mapped.user);
          userStatusesById[mapped.user.id] = mapped.status;
        }
      });
      return { users, userStatusesById };
    }

    case 'searchChats': {
      if (!fdbFeatureFlags.isAllowed('allow_global_search')) {
        return { accountResultIds: [], globalResultIds: [], chats: [], users: [] };
      }
      const query = String(p?.query || '').trim().replace(/^[@＠]+/, '');
      if (!query) {
        return { accountResultIds: [], globalResultIds: [], chats: [], users: [] };
      }
      const res = await fdbClient.apiFetch<{ users?: GoUser[] }>(
        `/api/v1/users/search?q=${encodeURIComponent(query)}`,
      ).catch(() => ({ users: [] }));

      const myUid = fdbClient.currentUser?.uid;
      const users: ApiUser[] = [];
      const userEntries: Array<{ user: ApiUser; status: ApiUserStatus; fullInfo: any }> = [];
      const chats: ApiChat[] = [];
      const globalResultIds: string[] = [];
      const accountResultIds: string[] = [];
      const addedIds = new Set<string>();

      for (const u of res?.users || []) {
        if (!u?.uid || (myUid && u.uid === myUid)) continue;
        const prev = fdbClient.usersByUid.get(u.uid) as (GoUser & GoContact) | undefined;
        const merged: GoUser = {
          ...(prev || {}),
          ...u,
          fdb_id: u.fdb_id ?? prev?.fdb_id,
          is_contact: u.is_contact !== undefined ? u.is_contact : prev?.is_contact,
          is_mutual_contact: u.is_mutual_contact !== undefined ? u.is_mutual_contact : prev?.is_mutual_contact,
        };
        if (typeof u.is_contact === 'boolean') {
          markKnownContact(u.uid, u.is_contact);
        }
        fdbClient.usersByUid.set(u.uid, merged);
        const mapped = mapGoUserToApiUser(merged, myUid);
        const chat = mapGoUserToPrivateChat(merged, myUid);
        if (addedIds.has(chat.id)) continue;
        addedIds.add(chat.id);
        users.push(mapped.user);
        userEntries.push(mapped);
        chats.push(chat);
        const isContact = merged.is_contact === true
          || (merged.is_contact === undefined && knownContactUids.has(merged.uid));
        if (isContact) {
          accountResultIds.push(chat.id);
        } else {
          globalResultIds.push(chat.id);
        }
      }

      // Also match local groups by title / public username / invite slug
      const qLower = query.toLowerCase();
      fdbClient.groupsById.forEach((g) => {
        if (
          g.name.toLowerCase().includes(qLower)
          || (g.public_username || '').toLowerCase().includes(qLower)
          || (g.invite_slug || '').toLowerCase().includes(qLower)
        ) {
          const { chat } = mapGoGroupToApiChat(g, myUid, fdbClient.currentUser?.role);
          if (!addedIds.has(chat.id)) {
            addedIds.add(chat.id);
            chats.push(chat);
            accountResultIds.push(chat.id);
          }
        }
      });

      // Also resolve remote public @groupname
      if (/^[a-zA-Z][a-zA-Z0-9_]{3,31}$/.test(query)) {
        const pubRes = await fdbClient.apiFetch<{ group?: GoGroup }>(
          `/api/v1/groups/resolve/${encodeURIComponent(query)}`,
        ).catch(() => undefined);
        if (pubRes?.group) {
          fdbClient.groupsById.set(pubRes.group.group_id, pubRes.group);
          const { chat } = mapGoGroupToApiChat(pubRes.group, myUid, fdbClient.currentUser?.role);
          if (!addedIds.has(chat.id)) {
            addedIds.add(chat.id);
            chats.push(chat);
            globalResultIds.push(chat.id);
          }
        }
      }

      // Hydrate Redux global state before returning IDs so stranger search rows render immediately (Web P0-1)
      for (const entry of userEntries) {
        fdbClient.emit({
          '@type': 'updateUser',
          id: entry.user.id,
          user: entry.user,
          fullInfo: entry.fullInfo,
        });
        fdbClient.emit({
          '@type': 'updateUserStatus',
          userId: entry.user.id,
          status: entry.status,
        });
      }
      for (const chat of chats) {
        fdbClient.emit({
          '@type': 'updateChat',
          id: chat.id,
          chat,
          noTopChatsRequest: true,
        });
      }

      return { accountResultIds, globalResultIds, chats, users };
    }

    case 'getChatByUsername': {
      const username = String(p || '').replace(/^[@＠]+/, '').trim();
      if (!username) return undefined;

      const userRes = await fdbClient.apiFetch<{ user?: GoUser } & Partial<GoUser>>(
        `/api/v1/users/resolve/${encodeURIComponent(username)}`,
      ).catch(() => undefined);
      const exactUser: GoUser | undefined = userRes?.user?.uid
        ? userRes.user
        : (userRes?.uid ? (userRes as GoUser) : undefined);
      if (exactUser?.uid) {
        const prev = fdbClient.usersByUid.get(exactUser.uid) as (GoUser & GoContact) | undefined;
        const merged: GoUser = {
          ...(prev || {}),
          ...exactUser,
          fdb_id: exactUser.fdb_id ?? prev?.fdb_id,
          is_contact: exactUser.is_contact !== undefined ? exactUser.is_contact : prev?.is_contact,
          is_mutual_contact: exactUser.is_mutual_contact !== undefined
            ? exactUser.is_mutual_contact
            : prev?.is_mutual_contact,
        };
        if (typeof exactUser.is_contact === 'boolean') {
          markKnownContact(exactUser.uid, exactUser.is_contact);
        }
        fdbClient.usersByUid.set(exactUser.uid, merged);
        const mapped = mapGoUserToApiUser(merged, fdbClient.currentUser?.uid);
        const chat = mapGoUserToPrivateChat(merged, fdbClient.currentUser?.uid);
        fdbClient.emit({
          '@type': 'updateUser',
          id: mapped.user.id,
          user: mapped.user,
          fullInfo: mapped.fullInfo,
        });
        fdbClient.emit({
          '@type': 'updateChat',
          id: chat.id,
          chat,
          noTopChatsRequest: true,
        });
        return { chat, user: mapped.user };
      }

      const pubGroup = await fdbClient.apiFetch<{ group?: GoGroup }>(
        `/api/v1/groups/resolve/${encodeURIComponent(username)}`,
      ).catch(() => undefined);
      if (pubGroup?.group) {
        fdbClient.groupsById.set(pubGroup.group.group_id, pubGroup.group);
        const { chat } = mapGoGroupToApiChat(pubGroup.group, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
        fdbClient.emit({
          '@type': 'updateChat',
          id: chat.id,
          chat,
          noTopChatsRequest: true,
        });
        return { chat };
      }
      return undefined;
    }

    case 'importContact':
    case 'addContact': {
      const isAdminViewer = fdbClient.currentUser?.role === 'admin' || fdbClient.currentUser?.role === 'super_admin';
      if (!isAdminViewer && !fdbFeatureFlags.isAllowed('allow_add_contact')) {
        fdbClient.emit({
          '@type': 'error',
          error: { message: '当前暂不支持添加好友', isSlowMode: false },
        });
        return undefined;
      }
      const remark = [p?.firstName, p?.lastName].filter(Boolean).join(' ').trim().slice(0, 128);
      const rawPhone = String(p?.phone || '').trim();
      const targetUsername = rawPhone || p?.firstName || '';
      let targetUserId = p?.id ? tgIdToGoUserId(p.id) : undefined;
      if (!targetUserId && rawPhone) {
        const cleanDigits = rawPhone.replace(/\D/g, '');
        const clean11 = cleanDigits.length === 13 && cleanDigits.startsWith('86') ? cleanDigits.slice(2) : cleanDigits;
        fdbClient.usersByUid.forEach((u) => {
          if (targetUserId) return;
          const uDigits = String(u.phone || '').replace(/\D/g, '');
          const u11 = uDigits.length === 13 && uDigits.startsWith('86') ? uDigits.slice(2) : uDigits;
          if (u11 && clean11 && u11 === clean11) {
            targetUserId = u.uid;
          }
        });
      }
      const emitAddedContactUpdates = (contactObj: GoUser & GoContact) => {
        markKnownContact(contactObj.uid, true);
        fdbClient.usersByUid.set(contactObj.uid, contactObj);
        const mapped = mapGoUserToApiUser(contactObj, fdbClient.currentUser?.uid);
        const settings = buildPeerSettingsForUid(contactObj.uid);
        mapped.fullInfo.settings = settings;
        const chat = mapGoUserToPrivateChat(contactObj, fdbClient.currentUser?.uid);
        const hasChatInStore = Boolean(getGlobal()?.chats?.byId?.[chat.id]);
        fdbClient.emit({
          '@type': 'updateUser',
          id: mapped.user.id,
          user: mapped.user,
          fullInfo: mapped.fullInfo,
        });
        fdbClient.emit({
          '@type': 'updateUserFullInfo',
          id: mapped.user.id,
          fullInfo: { settings },
        });
        fdbClient.emit({
          '@type': 'updateChat',
          id: chat.id,
          chat: hasChatInStore ? { title: chat.title, avatarPhotoId: chat.avatarPhotoId } : chat,
          noTopChatsRequest: true,
        });
        return mapped.user.id;
      };
      if (targetUserId) {
        const res = await fdbClient.apiFetch<{ contact?: GoContact }>('/api/v1/contacts/add', {
          method: 'POST',
          body: JSON.stringify({
            peer_uid: targetUserId,
            target_uid: targetUserId,
            ...(remark ? { remark } : {}),
          }),
        });
        markKnownContact(targetUserId, true);
        if (remark) {
          await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(targetUserId)}`, {
            method: 'PATCH',
            body: JSON.stringify({ remark }),
          }).catch(() => undefined);
        }
        const existing = fdbClient.usersByUid.get(targetUserId) as (GoUser & GoContact) | undefined;
        const baseContact = res?.contact
          ? { ...(existing || {}), ...res.contact }
          : existing;
        if (baseContact) {
          const nextRemark = remark || baseContact.contact_remark || baseContact.remark || '';
          const mergedContact: GoUser & GoContact = {
            ...baseContact,
            uid: baseContact.uid || targetUserId,
            fdb_id: res?.contact?.fdb_id ?? existing?.fdb_id,
            role: baseContact.role || 'member',
            is_contact: true,
            is_mutual_contact: res?.contact?.is_mutual_contact ?? existing?.is_mutual_contact,
            ...(nextRemark ? { remark: nextRemark, contact_remark: nextRemark } : {}),
          };
          return emitAddedContactUpdates(mergedContact);
        }
        const fallbackId = p.id || goUserIdToTgId(targetUserId);
        fdbClient.emit({
          '@type': 'updateUserFullInfo',
          id: fallbackId,
          fullInfo: { settings: buildPeerSettingsForUid(targetUserId) },
        });
        return fallbackId;
      }
      if (targetUsername) {
        const res = await fdbClient.apiFetch<{ contact?: GoContact }>('/api/v1/contacts/add', {
          method: 'POST',
          body: JSON.stringify({
            username: targetUsername.replace(/^[@＠]+/, ''),
            ...(rawPhone ? { phone: rawPhone } : {}),
            ...(remark ? { remark } : {}),
          }),
        });
        if (res?.contact) {
          const existing = fdbClient.usersByUid.get(res.contact.uid) as (GoUser & GoContact) | undefined;
          const nextRemark = remark || res.contact.contact_remark || res.contact.remark || existing?.contact_remark || existing?.remark || '';
          const mergedContact: GoUser & GoContact = {
            ...(existing || {}),
            ...res.contact,
            fdb_id: res.contact.fdb_id ?? existing?.fdb_id,
            role: res.contact.role || existing?.role || 'member',
            is_contact: true,
            is_mutual_contact: res.contact.is_mutual_contact ?? existing?.is_mutual_contact,
            ...(nextRemark ? { remark: nextRemark, contact_remark: nextRemark } : {}),
          };
          return emitAddedContactUpdates(mergedContact);
        }
      }
      return undefined;
    }

    case 'updateContact': {
      const targetUid = p?.id ? tgIdToGoUserId(p.id) : undefined;
      const remark = [p?.firstName, p?.lastName].filter(Boolean).join(' ').trim().slice(0, 128);
      const hasNoteArg = p?.note !== undefined;
      const noteText = hasNoteArg
        ? (typeof p.note === 'string' ? p.note : String(p.note?.text || '')).slice(0, 256)
        : undefined;
      if (targetUid) {
        const isAdminViewer = fdbClient.currentUser?.role === 'admin' || fdbClient.currentUser?.role === 'super_admin';
        const existing = fdbClient.usersByUid.get(targetUid) as (GoUser & GoContact) | undefined;
        const wasContact = existing?.is_contact === true
          || (existing?.is_contact === undefined && knownContactUids.has(targetUid));
        let addedContactResp: GoContact | undefined;

        if (!wasContact) {
          if (!isAdminViewer && !fdbFeatureFlags.isAllowed('allow_add_contact')) {
            fdbClient.emit({
              '@type': 'error',
              error: { message: '当前暂不支持添加好友', isSlowMode: false },
            });
            return false;
          }
          const addRes = await fdbClient.apiFetch<{ contact?: GoContact }>('/api/v1/contacts/add', {
            method: 'POST',
            body: JSON.stringify({
              peer_uid: targetUid,
              target_uid: targetUid,
              ...(remark ? { remark } : {}),
            }),
          });
          addedContactResp = addRes?.contact;
          if (remark) {
            await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(targetUid)}`, {
              method: 'PATCH',
              body: JSON.stringify({
                remark,
                ...(noteText !== undefined ? { note: noteText } : {}),
              }),
            }).catch(() => undefined);
          }
        } else {
          try {
            await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(targetUid)}`, {
              method: 'PATCH',
              body: JSON.stringify({
                remark,
                ...(noteText !== undefined ? { note: noteText } : {}),
              }),
            });
          } catch (err) {
            if (err instanceof FdbApiError && err.status !== 404) {
              throw err;
            }
            const addRes = await fdbClient.apiFetch<{ contact?: GoContact }>('/api/v1/contacts/add', {
              method: 'POST',
              body: JSON.stringify({ peer_uid: targetUid, target_uid: targetUid, remark }),
            });
            addedContactResp = addRes?.contact;
            if (remark) {
              await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(targetUid)}`, {
                method: 'PATCH',
                body: JSON.stringify({ remark }),
              }).catch(() => undefined);
            }
          }
        }
        if (noteText !== undefined) {
          await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(targetUid)}/note`, {
            method: 'PATCH',
            body: JSON.stringify({ note: noteText }),
          }).catch(() => undefined);
        }
        markKnownContact(targetUid, true);
        const cached = fdbClient.usersByUid.get(targetUid) as (GoUser & GoContact) | undefined;
        const mergedCached: (GoUser & GoContact) | undefined = (cached || addedContactResp)
          ? {
            ...(cached || {}),
            ...(addedContactResp || {}),
            uid: targetUid,
            fdb_id: addedContactResp?.fdb_id ?? cached?.fdb_id,
            username: addedContactResp?.username ?? cached?.username ?? '',
            nickname: addedContactResp?.nickname ?? cached?.nickname ?? '',
            role: addedContactResp?.role ?? cached?.role ?? 'member',
            is_contact: true,
            is_mutual_contact: addedContactResp?.is_mutual_contact ?? cached?.is_mutual_contact,
            remark,
            contact_remark: remark,
            ...(noteText !== undefined ? { note: noteText, contact_note: noteText } : {}),
          }
          : undefined;
        const settings = buildPeerSettingsForUid(targetUid);
        if (mergedCached) {
          fdbClient.usersByUid.set(targetUid, mergedCached);
          const mapped = mapGoUserToApiUser(mergedCached, fdbClient.currentUser?.uid);
          mapped.fullInfo.settings = settings;
          const displayName = remark || mergedCached.nickname || mergedCached.username || mergedCached.uid;
          fdbClient.emit({
            '@type': 'updateUser',
            id: p.id,
            user: {
              ...mapped.user,
              isContact: true,
              firstName: displayName,
              lastName: '',
            },
            fullInfo: mapped.fullInfo,
          });
          fdbClient.emit({
            '@type': 'updateUserFullInfo',
            id: p.id,
            fullInfo: {
              settings,
              ...(noteText !== undefined
                ? { note: noteText ? { text: noteText, entities: [] } : undefined }
                : {}),
            },
          });
          fdbClient.emit({
            '@type': 'updateChat',
            id: p.id,
            chat: { title: displayName },
            noTopChatsRequest: true,
          });
        } else {
          fdbClient.emit({
            '@type': 'updateUserFullInfo',
            id: p.id,
            fullInfo: { settings },
          });
        }
      }
      return true;
    }

    case 'deleteContact': {
      const targetUid = p?.id ? tgIdToGoUserId(p.id) : undefined;
      if (targetUid) {
        await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(targetUid)}`, {
          method: 'DELETE',
        });
        markKnownContact(targetUid, false);
        const cached = fdbClient.usersByUid.get(targetUid) as (GoUser & GoContact) | undefined;
        if (cached) {
          cached.is_contact = false;
          cached.is_mutual_contact = false;
          cached.remark = '';
          cached.contact_remark = '';
        }
        const tgId = p.id || goUserIdToTgId(targetUid, cached?.fdb_id);
        const restoredName = cached
          ? (cached.nickname || cached.username || cached.uid).trim()
          : undefined;
        const settings = buildPeerSettingsForUid(targetUid);
        if (getGlobal()?.users?.byId?.[tgId]) {
          fdbClient.emit({ '@type': 'deleteContact', id: tgId });
        }
        fdbClient.emit({
          '@type': 'updateUser',
          id: tgId,
          user: {
            isContact: undefined,
            isMutualContact: undefined,
            ...(restoredName ? { firstName: restoredName, lastName: '' } : {}),
          },
        });
        if (restoredName) {
          fdbClient.emit({
            '@type': 'updateChat',
            id: tgId,
            chat: { title: restoredName },
            noTopChatsRequest: true,
          });
        }
        fdbClient.emit({
          '@type': 'updateUserFullInfo',
          id: tgId,
          fullInfo: { settings },
        });
      }
      return true;
    }

    case 'blockUser': {
      const rawId = p?.id || p?.user?.id;
      const targetUid = rawId ? tgIdToGoUserId(rawId) : undefined;
      if (targetUid) {
        await fdbClient.apiFetch(`/api/v1/blocks/${encodeURIComponent(targetUid)}`, {
          method: 'POST',
        }).catch(() => undefined);
        fdbClient.blockedUids.add(targetUid);
      }
      return true;
    }

    case 'unblockUser': {
      const rawId = p?.id || p?.user?.id;
      const targetUid = rawId ? tgIdToGoUserId(rawId) : undefined;
      if (targetUid) {
        await fdbClient.apiFetch(`/api/v1/blocks/${encodeURIComponent(targetUid)}`, {
          method: 'DELETE',
        }).catch(() => undefined);
        fdbClient.blockedUids.delete(targetUid);
      }
      return true;
    }

    case 'fetchBlockedUsers': {
      if (p?.isOnlyStories) {
        if (Number(p?.offset || 0) > 0) {
          return { blockedIds: [], totalCount: 0, users: [] };
        }
        const res = await fdbClient.apiFetch<{
          user_ids?: any[];
          blocked_users?: GoUser[];
          users?: GoUser[];
        }>('/api/v1/stories/blocklist').catch(() => undefined);
        const blockedIds: string[] = [];
        const users: ApiUser[] = [];
        const rawObjects = Array.isArray(res?.blocked_users)
          ? res.blocked_users
          : (Array.isArray(res?.users) ? res.users : undefined);
        if (rawObjects) {
          for (const u of rawObjects) {
            if (!u?.uid) continue;
            fdbClient.usersByUid.set(u.uid, u);
            const mapped = mapGoUserToApiUser(u, fdbClient.currentUser?.uid);
            users.push(mapped.user);
            blockedIds.push(mapped.user.id);
          }
        } else if (Array.isArray(res?.user_ids)) {
          for (const rawItem of res.user_ids) {
            const uid = typeof rawItem === 'string'
              ? rawItem.trim()
              : String(rawItem?.uid || rawItem?.user_uid || '').trim();
            if (!uid) continue;
            const cached = fdbClient.usersByUid.get(uid) as GoUser | undefined;
            if (cached) {
              const mapped = mapGoUserToApiUser(cached, fdbClient.currentUser?.uid);
              users.push(mapped.user);
              blockedIds.push(mapped.user.id);
            } else {
              blockedIds.push(goUserIdToTgId(uid));
            }
          }
        }
        return { blockedIds, totalCount: blockedIds.length, users };
      }
      const res = await fdbClient.apiFetch<{ blocked_users?: GoUser[] }>('/api/v1/blocks').catch(() => ({ blocked_users: [] }));
      const blockedIds: string[] = [];
      const users: ApiUser[] = [];
      fdbClient.blockedUids.clear();
      for (const u of res?.blocked_users || []) {
        fdbClient.usersByUid.set(u.uid, u);
        fdbClient.blockedUids.add(u.uid);
        const mapped = mapGoUserToApiUser(u, fdbClient.currentUser?.uid);
        users.push(mapped.user);
        blockedIds.push(mapped.user.id);
      }
      return { blockedIds, totalCount: blockedIds.length, users };
    }

    // --- Groups, Channels, Permissions, Invites & Forum Topics ---
    case 'createGroupChat':
    case 'createChannel': {
      const title = String(p?.title || '新建群组').trim();
      const about = String(p?.about || '').trim();
      const usersList: ApiUser[] = p?.users || [];
      const memberUids = usersList.map((u) => tgIdToGoUserId(u.id)).filter(Boolean) as string[];
      const kind = fnName === 'createChannel'
        ? ((p?.isMegagroup || p?.isSuperGroup) ? (p?.isForum ? 'forum' : 'group') : 'channel')
        : 'group';
      if (kind === 'channel' && !fdbFeatureFlags.isAllowed('allow_create_channel')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止创建频道', isSlowMode: false } });
        return undefined;
      }
      if (kind !== 'channel' && !fdbFeatureFlags.isAllowed('allow_create_group')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止创建群组', isSlowMode: false } });
        return undefined;
      }

      const res = await fdbClient.apiFetch<{ group: GoGroup }>('/api/v1/groups', {
        method: 'POST',
        body: JSON.stringify({
          name: title,
          kind,
          description: about,
          member_uids: memberUids,
        }),
      });
      if (!res?.group) return undefined;
      fdbClient.groupsById.set(res.group.group_id, res.group);
      const { chat, fullInfo } = mapGoGroupToApiChat(res.group, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
      fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
      fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
      return fnName === 'createChannel'
        ? { channel: chat, missingUsers: [] }
        : { chat, missingUsers: [] };
    }

    case 'addChatMembers': {
      const chatArg: ApiChat | undefined = p?.chat || (p?.id ? p : args[0]);
      const usersList: ApiUser[] = Array.isArray(p?.users)
        ? p.users
        : (Array.isArray(args[1]) ? args[1] : []);
      const groupId = chatArg?.id ? tgIdToGoGroupId(chatArg.id) : undefined;
      const memberUids = usersList.map((u) => tgIdToGoUserId(u?.id)).filter(Boolean) as string[];
      if (groupId && memberUids.length) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/members`, {
          method: 'POST',
          body: JSON.stringify({ member_uids: memberUids }),
        });
      }
      return [];
    }

    case 'deleteChatUser':
    case 'deleteChatMember':
    case 'leaveChannel': {
      const chatArg = p?.chat || (p?.id ? p : undefined);
      const userArg = p?.user || (args[1]?.id ? args[1] : undefined);
      const groupId = tgIdToGoGroupId(chatArg?.id || p?.channelId);
      const targetUid = fnName === 'leaveChannel'
        ? fdbClient.currentUser?.uid
        : (userArg ? tgIdToGoUserId(userArg.id) : (p?.userId ? tgIdToGoUserId(p.userId) : fdbClient.currentUser?.uid));
      if (groupId && targetUid) {
        await fdbClient.apiFetch(
          `/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}`,
          { method: 'DELETE' },
        );
        if (fnName === 'leaveChannel' || targetUid === fdbClient.currentUser?.uid) {
          fdbClient.groupsById.delete(groupId);
        }
      }
      return true;
    }

    case 'deleteChannel': {
      const groupId = tgIdToGoGroupId(p?.channelId || p?.chat?.id);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}`, {
          method: 'DELETE',
        });
        fdbClient.groupsById.delete(groupId);
      }
      return true;
    }

    case 'deleteHistory': {
      if (!fdbFeatureFlags.isAllowed('allow_clear_history')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止清空聊天记录', isSlowMode: false } });
        return false;
      }
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (peer) {
        await fdbClient.apiFetch('/api/v1/messages/clear-history', {
          method: 'POST',
          body: JSON.stringify({ channel_id: peer.channelId, channel_type: peer.channelType }),
        }).catch(() => undefined);
        fdbClient.messagesByChatTgId.delete(chat.id);
        fdbClient.emit({ '@type': 'deleteHistory', chatId: chat.id });
      }
      return true;
    }

    case 'editChatTitle':
    case 'updateChatTitle':
    case 'editChatAbout':
    case 'updateChatAbout': {
      const chatArg: ApiChat | undefined = p?.chat || (p?.id ? p : args[0]);
      const groupId = chatArg?.id ? tgIdToGoGroupId(chatArg.id) : undefined;
      const isTitleFn = fnName === 'editChatTitle' || fnName === 'updateChatTitle';
      const isAboutFn = fnName === 'editChatAbout' || fnName === 'updateChatAbout';
      const titleVal = p?.title !== undefined
        ? p.title
        : (isTitleFn && typeof args[1] === 'string' ? args[1] : undefined);
      const aboutVal = p?.about !== undefined
        ? p.about
        : (isAboutFn && typeof args[1] === 'string' ? args[1] : undefined);
      if (groupId) {
        const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({
            ...(titleVal !== undefined ? { name: titleVal } : {}),
            ...(aboutVal !== undefined ? { description: aboutVal } : {}),
          }),
        });
        if (res?.group) {
          fdbClient.groupsById.set(groupId, res.group);
          const { chat, fullInfo } = mapGoGroupToApiChat(res.group, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
          fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
        }
      }
      return true;
    }

    case 'editChatPhoto': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const rawFile: File | Blob | undefined = p?.photo?.file || p?.photo;
      const videoBlob: Blob | undefined = p?.photo?.video instanceof Blob
        ? p.photo.video
        : (rawFile instanceof Blob && rawFile.type.startsWith('video/') ? rawFile : undefined);
      const imageBlob: Blob | undefined = rawFile instanceof Blob && !rawFile.type.startsWith('video/')
        ? rawFile
        : undefined;
      if (groupId && (imageBlob || videoBlob)) {
        let avatarUrl = '';
        let avatarVideoUrl = '';
        let avatarVideoFileId = '';
        if (videoBlob) {
          const isWebm = videoBlob.type.includes('webm')
            || (videoBlob instanceof File && /\.webm$/i.test(videoBlob.name));
          const trimExtraFields: Record<string, string | number | undefined> = {};
          if (typeof p?.photo?.videoTrimStartSec === 'number') {
            trimExtraFields.start_sec = p.photo.videoTrimStartSec;
          }
          if (typeof p?.photo?.videoTrimEndSec === 'number') {
            trimExtraFields.end_sec = p.photo.videoTrimEndSec;
          }
          if (typeof p?.photo?.videoCoverSec === 'number') {
            trimExtraFields.cover_sec = p.photo.videoCoverSec;
          }
          const uploadedVid = await fdbClient.uploadFile(
            videoBlob,
            isWebm ? 'group-avatar.webm' : 'group-avatar.mp4',
            'avatar',
            0,
            imageBlob,
            undefined,
            undefined,
            trimExtraFields,
          );
          avatarVideoUrl = uploadedVid.url;
          avatarVideoFileId = uploadedVid.file_id || '';
          avatarUrl = uploadedVid.poster_url || uploadedVid.thumb_url || '';
          if (!avatarUrl && imageBlob) {
            const uploadedImg = await fdbClient.uploadFile(imageBlob, 'group-avatar.jpg', 'avatar');
            avatarUrl = uploadedImg.url;
          }
          if (!avatarUrl) avatarUrl = avatarVideoUrl;
        } else if (imageBlob) {
          const uploaded = await fdbClient.uploadFile(imageBlob, 'group-avatar.jpg', 'avatar');
          avatarUrl = uploaded.url;
        }
        const groupVideoStartTs = avatarVideoUrl ? Number(p?.photo?.videoStartTs || 0) : 0;
        const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({
            avatar_url: avatarUrl,
            avatar_video_url: avatarVideoUrl,
            video_file_id: avatarVideoFileId,
            video_start_ts: groupVideoStartTs,
            has_video_avatar: Boolean(avatarVideoUrl),
          }),
        });
        if (res?.group) {
          const nextGroup: GoGroup = {
            ...res.group,
            avatar_video_url: res.group.avatar_video_url || avatarVideoUrl || '',
            video_file_id: res.group.video_file_id || avatarVideoFileId || '',
            video_start_ts: res.group.video_start_ts ?? groupVideoStartTs,
            avatar_video_start_ts: res.group.video_start_ts ?? groupVideoStartTs,
            has_video_avatar: Boolean(res.group.avatar_video_url || avatarVideoUrl),
          };
          fdbClient.groupsById.set(groupId, nextGroup);
          const { chat, fullInfo } = mapGoGroupToApiChat(nextGroup, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          registerMediaUrl(`avatar${chat.id}`, resolveMediaUrl(avatarUrl), 'image/jpeg');
          fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
          fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
        }
      }
      return true;
    }

    case 'updateChatDefaultBannedRights': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const serializedRights = serializeBannedRights(p?.bannedRights);
        const isMutedAll = Boolean(serializedRights.send_messages || serializedRights.send_plain);
        const allowMemberEditRank = !Boolean(serializedRights.edit_rank);
        const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({
            is_muted_all: isMutedAll,
            default_banned_rights: serializedRights,
            allow_member_edit_rank: allowMemberEditRank,
          }),
        });
        if (res?.group) {
          const mergedGroup: GoGroup = {
            ...res.group,
            default_banned_rights: res.group.default_banned_rights ?? serializedRights,
            allow_member_edit_rank: res.group.allow_member_edit_rank ?? allowMemberEditRank,
          };
          fdbClient.groupsById.set(groupId, mergedGroup);
          const { chat, fullInfo } = mapGoGroupToApiChat(mergedGroup, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
          fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
        } else {
          const cached = fdbClient.groupsById.get(groupId);
          if (cached) {
            cached.is_muted_all = isMutedAll;
            cached.default_banned_rights = serializedRights;
            cached.default_banned_rights_json = JSON.stringify(serializedRights);
            cached.allow_member_edit_rank = allowMemberEditRank;
            const { chat } = mapGoGroupToApiChat(cached, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
            fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
          }
        }
      }
      return true;
    }

    case 'updateChatMemberBannedRights': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const targetPeer = p?.peer || p?.user;
      const targetUid = targetPeer?.id ? tgIdToGoUserId(targetPeer.id) : undefined;
      if (groupId && targetUid) {
        const serializedRights = serializeBannedRights(p?.bannedRights);
        const isMuted = Boolean(serializedRights.send_messages || serializedRights.send_plain);
        const untilDateRaw = p?.untilDate ?? p?.bannedRights?.untilDate;
        const untilDate = typeof untilDateRaw === 'number' && Number.isFinite(untilDateRaw) && untilDateRaw > 0
          ? Math.floor(untilDateRaw)
          : 0;
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            is_muted: isMuted,
            banned_rights: serializedRights,
            until_date: untilDate,
          }),
        });
      }
      return true;
    }

    case 'toggleSlowMode': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (!groupId) return false;
      const rawSeconds = Number(p?.seconds ?? 0);
      const seconds = Number.isFinite(rawSeconds) ? Math.max(0, Math.min(3600, Math.round(rawSeconds))) : 0;
      const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
        method: 'PATCH',
        body: JSON.stringify({
          slow_mode_seconds: seconds,
          slow_mode_sec: seconds,
        }),
      });
      const baseGroup = res?.group || fdbClient.groupsById.get(groupId);
      if (baseGroup) {
        const nextGroup: GoGroup = { ...baseGroup, slow_mode_sec: seconds };
        fdbClient.groupsById.set(groupId, nextGroup);
        const { chat, fullInfo } = mapGoGroupToApiChat(nextGroup, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
        fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
        fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
      }
      return true;
    }

    case 'fetchChannelAdminLog': {
      const groupId = tgIdToGoGroupId(p?.chat?.id || p?.chatId);
      if (!groupId) return { events: [] };
      const limit = Math.max(1, Math.min(100, Number(p?.limit || 50)));
      const offset = Math.max(0, Number(p?.offset || 0));
      const q = String(p?.q || p?.query || '').trim();
      const url = `/api/v1/groups/${encodeURIComponent(groupId)}/admin-log?limit=${limit}&offset=${offset}`
        + (q ? `&q=${encodeURIComponent(q)}` : '');
      const res = await fdbClient.apiFetch<{ events?: any[] }>(url).catch(() => ({ events: [] }));
      return { events: Array.isArray(res?.events) ? res.events : [] };
    }

    case 'editChatParticipantRank': {
      if (!fdbFeatureFlags.isAllowed('allow_member_tags')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已关闭群成员标签功能', isSlowMode: false } });
        return false;
      }
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const targetUid = p?.peer?.id
        ? tgIdToGoUserId(p.peer.id)
        : (p?.participant?.id
          ? tgIdToGoUserId(p.participant.id)
          : (p?.user?.id ? tgIdToGoUserId(p.user.id) : undefined));
      if (!groupId || !targetUid) return false;
      const cleanRank = Array.from(String(p?.rank || '').trim()).slice(0, 16).join('');
      try {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            custom_title: cleanRank,
            custom_rank: cleanRank,
          }),
        });
        const cached = fdbClient.groupsById.get(groupId);
        if (cached) {
          cached.member_titles = { ...(cached.member_titles || {}) };
          if (cleanRank) {
            cached.member_titles[targetUid] = cleanRank;
          } else {
            delete cached.member_titles[targetUid];
          }
        }
        return true;
      } catch (err: any) {
        fdbClient.emit({ '@type': 'error', error: { message: err?.message || '更新群成员标签失败', isSlowMode: false } });
        return false;
      }
    }

    case 'fetchWelcomeMessages': {
      if (!fdbFeatureFlags.isAllowed('allow_welcome_messages')) {
        return { messages: [] };
      }
      const groupId = tgIdToGoGroupId(p?.chat?.id || p?.chatId || p?.groupId) || String(p?.groupId || '');
      if (!groupId) return { messages: [] };
      const res = await fdbClient.apiFetch<{ messages?: any[]; welcome_messages?: any[] }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/welcome-messages`,
      ).catch((): { messages?: any[]; welcome_messages?: any[] } => ({ messages: [] }));
      const list = Array.isArray(res?.messages)
        ? res.messages
        : (Array.isArray(res?.welcome_messages) ? res.welcome_messages : []);
      return { messages: list };
    }

    case 'saveWelcomeMessages':
    case 'putWelcomeMessages': {
      if (!fdbFeatureFlags.isAllowed('allow_welcome_messages')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已关闭入群欢迎消息功能', isSlowMode: false } });
        return false;
      }
      const groupId = tgIdToGoGroupId(p?.chat?.id || p?.chatId || p?.groupId) || String(p?.groupId || '');
      if (!groupId) return false;
      const items = (Array.isArray(p?.messages) ? p.messages : []).slice(0, 5);
      const res = await fdbClient.apiFetch<{ ok?: boolean; messages?: any[] }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/welcome-messages`,
        {
          method: 'PUT',
          body: JSON.stringify({ messages: items }),
        },
      );
      return Array.isArray(res?.messages) ? { ok: true, messages: res.messages } : true;
    }

    case 'deleteWelcomeMessage': {
      if (!fdbFeatureFlags.isAllowed('allow_welcome_messages')) return false;
      const groupId = tgIdToGoGroupId(p?.chat?.id || p?.chatId || p?.groupId) || String(p?.groupId || '');
      const seq = Number(p?.seq ?? p?.msgSeq ?? p?.id ?? 0);
      if (!groupId || !Number.isFinite(seq) || seq <= 0) return false;
      const res = await fdbClient.apiFetch<{ ok?: boolean; messages?: any[] }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/welcome-messages/${encodeURIComponent(String(Math.floor(seq)))}`,
        { method: 'DELETE' },
      );
      return Array.isArray(res?.messages) ? { ok: true, messages: res.messages } : true;
    }

    case 'deleteAllWelcomeMessages': {
      if (!fdbFeatureFlags.isAllowed('allow_welcome_messages')) return false;
      const groupId = tgIdToGoGroupId(p?.chat?.id || p?.chatId || p?.groupId) || String(p?.groupId || '');
      if (!groupId) return false;
      await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/welcome-messages`, {
        method: 'DELETE',
      });
      return true;
    }

    case 'toggleIsProtected': {
      const peerId = p?.chat?.id || p?.user?.id;
      const peer = peerId ? resolveGoPeer(peerId) : undefined;
      if (peer) {
        const protect = Boolean(p?.isProtected);
        try {
          const res = await fdbClient.apiFetch<{
            ok?: boolean;
            no_forwards_my_enabled?: boolean;
            no_forwards_peer_enabled?: boolean;
          }>('/api/v1/messages/toggle-noforwards', {
            method: 'POST',
            body: JSON.stringify({
              channel_id: peer.channelId,
              channel_type: peer.channelType,
              enabled: protect,
            }),
          });
          if (peer.channelType === 2) {
            const g = fdbClient.groupsById.get(peer.channelId);
            if (g) g.protect_content = protect;
            const isProtected = Boolean(protect || fdbFeatureFlags.isAllowed('global_protect_content'));
            fdbClient.emit({ '@type': 'updateChat', id: peerId, chat: { isProtected } });
          } else {
            const myEnabled = res?.no_forwards_my_enabled ?? protect;
            const peerEnabled = res?.no_forwards_peer_enabled ?? false;
            const cached = fdbClient.usersByUid.get(peer.channelId) as GoUser | undefined;
            if (cached) {
              cached.no_forwards_my_enabled = myEnabled;
              cached.no_forwards_peer_enabled = peerEnabled;
            }
            const isProtected = Boolean(myEnabled || peerEnabled || fdbFeatureFlags.isAllowed('global_protect_content'));
            fdbClient.emit({
              '@type': 'updateUserFullInfo',
              id: peerId,
              fullInfo: { noForwardsMyEnabled: myEnabled, noForwardsPeerEnabled: peerEnabled },
            });
            fdbClient.emit({
              '@type': 'updateChat',
              id: peerId,
              chat: { isProtected },
            });
          }
        } catch {
          if (peer.channelType === 2) {
            await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(peer.channelId)}/settings`, {
              method: 'PATCH',
              body: JSON.stringify({ protect_content: protect }),
            });
            const g = fdbClient.groupsById.get(peer.channelId);
            if (g) g.protect_content = protect;
            const isProtected = Boolean(protect || fdbFeatureFlags.isAllowed('global_protect_content'));
            fdbClient.emit({ '@type': 'updateChat', id: peerId, chat: { isProtected } });
          }
        }
      }
      return true;
    }

    case 'toggleNoForwards': {
      const peerId = p?.user?.id || p?.chat?.id;
      const peer = peerId ? resolveGoPeer(peerId) : undefined;
      if (!peer) return false;
      const enabled = Boolean(p?.isEnabled);
      try {
        const res = await fdbClient.apiFetch<{
          ok?: boolean;
          no_forwards_my_enabled?: boolean;
          no_forwards_peer_enabled?: boolean;
        }>('/api/v1/messages/toggle-noforwards', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            enabled,
          }),
        });
        if (peer.channelType === 1) {
          const myEnabled = res?.no_forwards_my_enabled ?? enabled;
          const peerEnabled = res?.no_forwards_peer_enabled ?? false;
          const cached = fdbClient.usersByUid.get(peer.channelId) as GoUser | undefined;
          if (cached) {
            cached.no_forwards_my_enabled = myEnabled;
            cached.no_forwards_peer_enabled = peerEnabled;
          }
          const isProtected = Boolean(myEnabled || peerEnabled || fdbFeatureFlags.isAllowed('global_protect_content'));
          fdbClient.emit({
            '@type': 'updateUserFullInfo',
            id: peerId,
            fullInfo: {
              noForwardsMyEnabled: myEnabled,
              noForwardsPeerEnabled: peerEnabled,
            },
          });
          fdbClient.emit({
            '@type': 'updateChat',
            id: peerId,
            chat: { isProtected },
          });
        } else {
          const g = fdbClient.groupsById.get(peer.channelId);
          if (g) g.protect_content = enabled;
          const isProtected = Boolean(enabled || fdbFeatureFlags.isAllowed('global_protect_content'));
          fdbClient.emit({
            '@type': 'updateChat',
            id: peerId,
            chat: { isProtected },
          });
        }
        fdbClient.showToast(enabled ? '已开启禁止转发保护' : '已关闭禁止转发保护');
        return true;
      } catch (err: any) {
        fdbClient.showToast(err?.message || '设置禁止转发失败');
        return false;
      }
    }

    case 'toggleForum': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const isEnabled = Boolean(p?.isEnabled);
        if (isEnabled && !fdbFeatureFlags.isAllowed('allow_forum_topics')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已关闭论坛话题模式', isSlowMode: false } });
          return false;
        }
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({ kind: isEnabled ? 'forum' : 'group' }),
        });
        const g = fdbClient.groupsById.get(groupId);
        if (g) g.kind = isEnabled ? 'forum' : 'group';
        fdbClient.emit({ '@type': 'updateChat', id: p.chat.id, chat: { isForum: isEnabled } });
      }
      return true;
    }

    case 'exportChatInvite': {
      if (!fdbFeatureFlags.isAllowed('allow_group_invite_link')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止查看或分享群邀请链接', isSlowMode: false } });
        return undefined;
      }
      if (p?.isRequestNeeded && !fdbFeatureFlags.isAllowed('allow_group_join_requests')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用入群审批链接', isSlowMode: false } });
        return undefined;
      }
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      if (!groupId) return undefined;
      const res = await fdbClient.apiFetch<{ invite?: any; invite_slug?: string }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/invites`,
        {
          method: 'POST',
          body: JSON.stringify({
            ...(p?.title !== undefined ? { title: String(p.title) } : {}),
            ...(p?.usageLimit !== undefined ? { usage_limit: Number(p.usageLimit) } : {}),
            ...(p?.expireDate !== undefined ? { expire_date: Number(p.expireDate) } : {}),
            ...(p?.isRequestNeeded !== undefined ? { request_needed: Boolean(p.isRequestNeeded) } : {}),
          }),
        },
      );
      if (res?.invite) {
        return mapGoGroupInviteToApiExportedInvite(res.invite);
      }
      const slug = res?.invite_slug || '';
      if (!slug) return undefined;
      return mapGoGroupInviteToApiExportedInvite({
        slug,
        creator_uid: fdbClient.currentUser?.uid || '',
        title: p?.title,
        usage_limit: p?.usageLimit,
        expire_date: p?.expireDate,
        request_needed: p?.isRequestNeeded,
        is_permanent: false,
      });
    }

    case 'checkChatInvite': {
      const slug = String(p?.hash || (typeof p === 'string' ? p : '')).replace(/^.*join\//, '').trim();
      if (!slug) return undefined;
      const res = await fdbClient.apiFetch<{
        group?: GoGroup & { request_needed?: boolean };
        already_member?: boolean;
        is_member?: boolean;
      }>(`/api/v1/groups/invite/${encodeURIComponent(slug)}`).catch(() => undefined);
      if (!res?.group) return undefined;
      const g = res.group;
      const cachedGroup = fdbClient.groupsById.get(g.group_id);
      const isAlreadyJoined = Boolean(res.already_member || res.is_member || cachedGroup?.my_role);
      if (isAlreadyJoined) {
        const mergedGroup: GoGroup = { ...(cachedGroup || {}), ...g };
        fdbClient.groupsById.set(mergedGroup.group_id, mergedGroup);
        const { chat, fullInfo } = mapGoGroupToApiChat(mergedGroup, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
        fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
        fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
        return { chat, users: [] };
      }
      const tgChatId = goGroupIdToTgId(g.group_id);
      const photoId = g.avatar_url
        ? (buildVersionedAvatarId('gav', tgChatId, g.avatar_url) || `gav_${tgChatId}`)
        : undefined;
      if (photoId && g.avatar_url) {
        registerAvatarUrls(tgChatId, photoId, g.avatar_url);
      }
      const photo = photoId ? buildAvatarApiPhoto(photoId) : undefined;
      return {
        invite: {
          title: g.name || '',
          about: g.description || undefined,
          participantsCount: g.member_count || 1,
          isChannel: g.kind === 'channel',
          isSupergroup: g.kind !== 'channel',
          isPublic: Boolean((g as any).is_public || g.public_username),
          isRequestNeeded: Boolean(g.request_needed || g.join_request_required),
          ...(photo ? { photo } : {}),
        },
      };
    }

    case 'importChatInvite': {
      const slug = String(p?.hash || '').replace(/^.*join\//, '').trim();
      if (!slug) return undefined;
      const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/join/${encodeURIComponent(slug)}`, {
        method: 'POST',
      }).catch(() => undefined);
      if (res?.group) {
        fdbClient.groupsById.set(res.group.group_id, res.group);
        const { chat, fullInfo } = mapGoGroupToApiChat(res.group, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
        fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
        fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
        return chat;
      }
      return undefined;
    }

    case 'joinChannel': {
      const rawChannelId = String(p?.channelId || p?.chat?.id || '').trim();
      const groupId = rawChannelId ? tgIdToGoGroupId(rawChannelId) : undefined;
      const cachedGroup = groupId ? fdbClient.groupsById.get(groupId) : undefined;
      const inviteSlug = cachedGroup?.invite_slug?.trim();

      let res: { group?: GoGroup } | undefined;
      if (inviteSlug) {
        res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/join/${encodeURIComponent(inviteSlug)}`, {
          method: 'POST',
        }).catch(() => undefined);
      }
      if (!res?.group && groupId) {
        res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/join`, {
          method: 'POST',
        }).catch(() => undefined);
      }
      if (!res?.group && !groupId && rawChannelId) {
        const cleanSlug = rawChannelId.replace(/^.*join\//, '').trim();
        if (cleanSlug) {
          res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/join/${encodeURIComponent(cleanSlug)}`, {
            method: 'POST',
          }).catch(() => undefined);
        }
      }
      if (res?.group) {
        fdbClient.groupsById.set(res.group.group_id, res.group);
        const { chat, fullInfo } = mapGoGroupToApiChat(res.group, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
        fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
        fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
        return chat;
      }
      return undefined;
    }

    case 'fetchTopics': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (!groupId) return { topics: [], messages: [], count: 0, draftsById: {} };
      const res = await fdbClient.apiFetch<{ topics?: GoForumTopic[] }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/topics`,
      ).catch(() => ({ topics: [] }));
      const topics = (res?.topics || []).map((t) => mapGoTopicToApiTopicWithState(groupId, t));
      return {
        topics,
        messages: [],
        count: topics.length,
        draftsById: {},
      };
    }

    case 'fetchTopicById': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (!groupId) return undefined;
      const res = await fdbClient.apiFetch<{ topics?: GoForumTopic[] }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/topics`,
      ).catch(() => ({ topics: [] }));
      const targetGoTid = tgTopicIdToGoId(groupId, Number(p?.topicId || 0));
      const found = (res?.topics || []).find((t) => t.topic_id === targetGoTid);
      return found ? { topic: mapGoTopicToApiTopicWithState(groupId, found), messages: [], users: [], chats: [] } : undefined;
    }

    case 'createTopic': {
      if (!fdbFeatureFlags.isAllowed('allow_forum_topics')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已关闭论坛话题模式，无法创建话题', isSlowMode: false } });
        return undefined;
      }
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (!groupId) return undefined;
      const res = await fdbClient.apiFetch<{ topic: GoForumTopic }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/topics`,
        {
          method: 'POST',
          body: JSON.stringify({ title: p?.title || '新话题', icon_emoji: '💬' }),
        },
      );
      if (!res?.topic) return undefined;
      return goTopicIdToTgId(groupId, res.topic.topic_id);
    }

    case 'editTopic':
    case 'togglePinnedTopic': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const goTid = groupId ? tgTopicIdToGoId(groupId, Number(p?.topicId || 0)) : undefined;
      if (groupId && goTid) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/topics/${encodeURIComponent(goTid)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            ...(p?.title !== undefined ? { title: p.title } : {}),
            ...(p?.isClosed !== undefined ? { is_closed: Boolean(p.isClosed) } : {}),
            ...(p?.isPinned !== undefined ? { is_pinned: Boolean(p.isPinned) } : {}),
          }),
        });
      }
      return true;
    }

    case 'deleteTopic': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const goTid = groupId ? tgTopicIdToGoId(groupId, Number(p?.topicId || 0)) : undefined;
      if (groupId && goTid) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/topics/${encodeURIComponent(goTid)}`, {
          method: 'DELETE',
        });
      }
      return true;
    }

    case 'updateTopicMutedState': {
      return true;
    }

    // --- Messages, Single-RTT Bootstrap, IndexedDB Instant Open, Media Upload & Anti-Recall ---
    case 'fetchMessages': {
      const chat: ApiChat = p?.chat;
      if (!chat?.id) return undefined;
      const peer = resolveGoPeer(chat.id);
      if (!peer) {
        return { messages: [], users: [], chats: [], count: 0, topics: [] };
      }

      const meUid = fdbClient.currentUser?.uid || '';
      const activeThreadId = p?.threadId ?? MAIN_THREAD_ID;
      const groupId = peer.channelType === 2 ? peer.channelId : undefined;
      const isTopicThread = Boolean(groupId && activeThreadId !== MAIN_THREAD_ID);
      const isGeneralTopic = isTopicThread && Number(activeThreadId) === 1;
      const filterTopicId = (isTopicThread && !isGeneralTopic)
        ? tgTopicIdToGoId(groupId!, Number(activeThreadId))
        : undefined;
      const topicQuery = isGeneralTopic
        ? '&topic_id=general'
        : (filterTopicId ? `&topic_id=${encodeURIComponent(filterTopicId)}` : '');

      fdbClient.activeChatPeer = {
        tgChatId: chat.id,
        channelId: peer.channelId,
        channelType: peer.channelType as 1 | 2,
      };

      const limit = Math.min(Number(p?.limit || 40), 200);
      const addOffsetVal = Number(p?.addOffset || 0);
      const offsetIdNum = Number(p?.offsetId || 0);
      const hasValidOffsetId = Number.isFinite(offsetIdNum) && offsetIdNum > 0;
      let cursorQuery = '';
      let isAroundAnchor = false;
      let isBackwardsLoad = false;
      let isForwardsLoad = false;
      let aroundAnchorDate = 0;
      if (hasValidOffsetId) {
        const anchorMsg = fdbClient.messagesByChatTgId.get(chat.id)?.get(offsetIdNum);
        // Telegram Web-A addOffset conventions (see src/global/actions/api/messages.ts):
        // - LoadMoreDirection.Backwards: addOffset = -1 (or 0) -> older messages including/before anchor
        // - LoadMoreDirection.Around:    addOffset = -(round(slice/2) + 1) -> messages around anchor
        // - LoadMoreDirection.Forwards:  addOffset = -(slice + 1) (<= -(limit - 2)) -> strictly newer messages
        if (addOffsetVal <= -(limit - 2)) {
          isForwardsLoad = true;
          cursorQuery = `&after_tg_msg_id=${Math.floor(offsetIdNum)}&include_offset=1`;
          if (anchorMsg?.date) {
            cursorQuery += `&after_ts=${anchorMsg.date}`;
          }
        } else if (addOffsetVal < -2) {
          isAroundAnchor = true;
          aroundAnchorDate = anchorMsg?.date || 0;
        } else {
          isBackwardsLoad = true;
          const includeOffsetQuery = addOffsetVal === -1 ? '&include_offset=1' : '';
          cursorQuery = `&before_tg_msg_id=${Math.floor(offsetIdNum)}${includeOffsetQuery}`;
          if (anchorMsg?.date) {
            cursorQuery += `&before_ts=${anchorMsg.date + (addOffsetVal === -1 ? 1 : 0)}`;
          }
        }
      }

      const isInitialLoad = !hasValidOffsetId && (!p?.threadId || p.threadId === MAIN_THREAD_ID);

      // Instant-open <10ms SWR hydration from IndexedDB before cross-border network round-trip completes!
      if (isInitialLoad && meUid && !fdbClient.messagesByChatTgId.has(chat.id)) {
        const cachedMsgs = await readCachedChatMessages(meUid, chat.id);
        if (cachedMsgs.length > 0) {
          fdbClient.emit({
            '@type': 'updateThreadInfo',
            threadInfo: {
              isCommentsInfo: false,
              chatId: chat.id,
              threadId: MAIN_THREAD_ID,
              lastMessageId: cachedMsgs[cachedMsgs.length - 1]?.id,
            },
          });
        }
      }

      // Single-RTT /api/v1/channels/bootstrap for initial chat open (messages + pins + scheduled in 1 RTT!)
      const baseHistoryUrl = `/api/v1/messages/history?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}${topicQuery}`;
      let networkFailed = false;
      let res: {
        messages?: GoAuditMessage[];
        pins?: GoPinnedMessage[];
        anti_recall_policy?: string;
        anti_recall_mode?: string;
      };
      const handleGroupFetchErr = (err: unknown): {
        messages?: GoAuditMessage[];
        pins?: GoPinnedMessage[];
        anti_recall_policy?: string;
        anti_recall_mode?: string;
      } => {
        networkFailed = true;
        if (groupId && err instanceof FdbApiError && (err.status === 403 || err.status === 404)) {
          fdbClient.markGroupMembershipRevoked(groupId);
        }
        return { messages: [] };
      };
      if (isAroundAnchor) {
        // Monotonic tg_msg_id around-anchor pagination (works even when jumping >200 messages away!)
        const aroundRes = await fdbClient.apiFetch<{
          messages?: GoAuditMessage[];
          anti_recall_policy?: string;
          anti_recall_mode?: string;
        }>(`${baseHistoryUrl}&limit=${limit}&around_tg_msg_id=${Math.floor(offsetIdNum)}`).catch(handleGroupFetchErr);
        if ((aroundRes?.messages?.length || 0) > 0 || aroundAnchorDate <= 0) {
          res = aroundRes || { messages: [] };
        } else {
          // Legacy backward fallback if server did not return around_tg_msg_id results
          const halfLimit = Math.min(Math.max(Math.ceil(limit / 2) + 5, 20), 200);
          const [olderRes, newerRes] = await Promise.all([
            fdbClient.apiFetch<{ messages?: GoAuditMessage[]; anti_recall_policy?: string; anti_recall_mode?: string }>(
              `${baseHistoryUrl}&limit=${limit}&before_ts=${aroundAnchorDate + 1}`,
            ).catch(handleGroupFetchErr),
            fdbClient.apiFetch<{ messages?: GoAuditMessage[]; anti_recall_policy?: string; anti_recall_mode?: string }>(
              `${baseHistoryUrl}&limit=${halfLimit}&after_ts=${aroundAnchorDate}`,
            ).catch((): { messages?: GoAuditMessage[]; anti_recall_policy?: string; anti_recall_mode?: string } => ({
              messages: [],
            })),
          ]);
          const mergedMap = new Map<string, GoAuditMessage>();
          for (const m of (olderRes?.messages || [])) mergedMap.set(m.message_id, m);
          for (const m of (newerRes?.messages || [])) mergedMap.set(m.message_id, m);
          const merged = Array.from(mergedMap.values()).sort((a, b) => {
            if (a.tg_msg_id && b.tg_msg_id && a.tg_msg_id !== b.tg_msg_id) {
              return a.tg_msg_id - b.tg_msg_id;
            }
            return new Date(a.created_at || 0).getTime() - new Date(b.created_at || 0).getTime();
          });
          res = {
            messages: merged,
            anti_recall_policy: olderRes?.anti_recall_policy || newerRes?.anti_recall_policy,
            anti_recall_mode: olderRes?.anti_recall_mode || newerRes?.anti_recall_mode,
          };
        }
      } else {
        const endpoint = isInitialLoad
          ? `/api/v1/channels/bootstrap?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}&limit=${limit}`
          : `${baseHistoryUrl}&limit=${limit}${cursorQuery}`;
        res = await fdbClient.apiFetch<{
          messages?: GoAuditMessage[];
          pins?: GoPinnedMessage[];
          anti_recall_policy?: string;
          anti_recall_mode?: string;
        }>(endpoint).catch(handleGroupFetchErr);
      }

      if (res?.anti_recall_policy) {
        fdbClient.antiRecallPolicy = res.anti_recall_policy;
      }
      if (res?.anti_recall_mode) {
        fdbFeatureFlags.applyServerSettings({ anti_recall_mode: res.anti_recall_mode });
      }

      const rawMsgs = res?.messages || [];

      let mapped: ApiMessage[] = [];
      const pollIdsToRefresh = new Set<string>();
      const groupObj = groupId ? fdbClient.groupsById.get(groupId) : undefined;
      const linkedChatTgId = groupObj?.linked_discussion_group_id
        ? goGroupIdToTgId(groupObj.linked_discussion_group_id)
        : undefined;
      const allowChannelComments = fdbFeatureFlags.isAllowed('allow_channel_comments');
      const commentsThreadInfos: ApiCommentsInfo[] = [];

      for (const m of rawMsgs) {
        if (filterTopicId && m.topic_id !== filterTopicId) continue;
        if (isGeneralTopic && m.topic_id && m.topic_id !== 'general') continue;
        const apiMsg = mapGoAuditMessageToApiMessage(m, chat.id, meUid, groupId, Boolean(linkedChatTgId));
        if (allowChannelComments && (Number(m.comment_count || 0) > 0 || Boolean(linkedChatTgId))) {
          commentsThreadInfos.push({
            isCommentsInfo: true,
            chatId: linkedChatTgId || chat.id,
            originChannelId: chat.id,
            originMessageId: apiMsg.id,
            messagesCount: Number(m.comment_count || 0),
          });
        }
        if (apiMsg.content.pollId) {
          pollIdsToRefresh.add(apiMsg.content.pollId);
          try {
            const parsed = JSON.parse(m.payload_json || '{}');
            if (parsed?.poll?.poll_id) {
              const initialPoll = mapGoPollToApiPoll(parsed.poll, meUid);
              fdbClient.emit({
                '@type': 'updateMessagePoll',
                pollId: String(parsed.poll.poll_id),
                pollUpdate: initialPoll,
              });
            }
          } catch {
            // ignore
          }
        }
        fdbClient.rememberMessage(chat.id, apiMsg, m);
        mapped.push(apiMsg);
      }

      if (pollIdsToRefresh.size > 0) {
        await Promise.all(Array.from(pollIdsToRefresh).slice(-10).map(async (pollId) => {
          const pollRes = await fdbClient.apiFetch<{ poll?: any }>(`/api/v1/polls/${encodeURIComponent(pollId)}`).catch(() => undefined);
          if (pollRes?.poll) {
            fdbClient.emit({
              '@type': 'updateMessagePoll',
              pollId,
              pollUpdate: mapGoPollToApiPoll(pollRes.poll, meUid),
            });
          }
        }));
      }

      // If cross-border network failed on initial load, fall back cleanly to IndexedDB cached messages instead of spinning!
      if (networkFailed && isInitialLoad && meUid && mapped.length === 0) {
        mapped = await readCachedChatMessages(meUid, chat.id);
      } else if (isInitialLoad && meUid && mapped.length > 0) {
        void cacheChatMessages(meUid, chat.id, mapped);
      }

      let filtered = mapped;
      if (hasValidOffsetId && (!p?.addOffset || p.addOffset === 0)) {
        filtered = mapped.filter((m) => m.id < offsetIdNum);
      }

      // CRITICAL: NEVER overwrite threadInfo.lastMessageId during Backwards, Around, or Forwards pagination,
      // otherwise jumping to older history and scrolling forward locks `offsetId >= threadInfo.lastMessageId`!
      const shouldUpdateLastMessageId = !isBackwardsLoad && !isAroundAnchor && !isForwardsLoad && (
        isInitialLoad || !hasValidOffsetId
      );
      const newestIdInBatch = filtered[filtered.length - 1]?.id;
      fdbClient.emit({
        '@type': 'updateThreadInfo',
        threadInfo: {
          isCommentsInfo: false,
          chatId: chat.id,
          threadId: activeThreadId,
          ...(shouldUpdateLastMessageId && newestIdInBatch ? { lastMessageId: newestIdInBatch } : {}),
        },
      });
      if (commentsThreadInfos.length > 0) {
        fdbClient.emit({
          '@type': 'updateEntities',
          threadInfos: commentsThreadInfos,
        });
      }

      return {
        messages: filtered,
        users: [],
        chats: [],
        count: filtered.length,
        topics: [],
      };
    }

    case 'fetchMessagesById': {
      const chatId = p?.chat?.id;
      const ids: number[] = Array.isArray(p?.messageIds)
        ? p.messageIds.map(Number).filter((n: number) => Number.isFinite(n) && n > 0)
        : [];
      if (!chatId || !ids.length) return [];
      const existingMap = fdbClient.messagesByChatTgId.get(chatId);
      const missingIds = ids.filter((id) => !existingMap?.has(id));
      if (missingIds.length > 0) {
        const peer = resolveGoPeer(chatId);
        if (peer) {
          const meUid = fdbClient.currentUser?.uid || '';
          const groupId = peer.channelType === 2 ? peer.channelId : undefined;
          const baseHistoryUrl = `/api/v1/messages/history?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`;
          for (const targetId of missingIds.slice(0, 10)) {
            if (fdbClient.messagesByChatTgId.get(chatId)?.has(targetId)) continue;
            const aroundRes = await fdbClient.apiFetch<{ messages?: GoAuditMessage[] }>(
              `${baseHistoryUrl}&limit=20&around_tg_msg_id=${Math.floor(targetId)}`,
            ).catch(() => undefined);
            for (const m of aroundRes?.messages || []) {
              const apiMsg = mapGoAuditMessageToApiMessage(m, chatId, meUid, groupId);
              fdbClient.rememberMessage(chatId, apiMsg, m);
            }
          }
        }
      }
      const chatMap = fdbClient.messagesByChatTgId.get(chatId);
      if (!chatMap) return [];
      return ids.map((id) => chatMap.get(id)).filter(Boolean);
    }

    case 'fetchMessage': {
      const chatId = p?.chat?.id;
      const targetId = Number(p?.messageId);
      if (!chatId || !Number.isFinite(targetId) || targetId <= 0) return undefined;
      let msg = fdbClient.messagesByChatTgId.get(chatId)?.get(targetId);
      if (!msg) {
        const peer = resolveGoPeer(chatId);
        if (peer) {
          const meUid = fdbClient.currentUser?.uid || '';
          const groupId = peer.channelType === 2 ? peer.channelId : undefined;
          const aroundRes = await fdbClient.apiFetch<{ messages?: GoAuditMessage[] }>(
            `/api/v1/messages/history?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}&limit=20&around_tg_msg_id=${Math.floor(targetId)}`,
          ).catch(() => undefined);
          for (const m of aroundRes?.messages || []) {
            const apiMsg = mapGoAuditMessageToApiMessage(m, chatId, meUid, groupId);
            fdbClient.rememberMessage(chatId, apiMsg, m);
          }
          msg = fdbClient.messagesByChatTgId.get(chatId)?.get(targetId);
        }
      }
      return msg ? { message: msg, users: [] } : undefined;
    }

    case 'sendMessageLocal': {
      if (masterCommitBarrierEpoch !== barrierEpoch) {
        return undefined;
      }
      if (p?.location && !fdbFeatureFlags.isAllowed('allow_location_share')) {
        return undefined;
      }
      if (p?.contact && !fdbFeatureFlags.isAllowed('allow_contact_share')) {
        return undefined;
      }
      if (p?.audio && !fdbFeatureFlags.isAllowed('allow_send_file')) {
        return undefined;
      }
      return buildAndEmitLocalMessage(p);
    }

    case 'sendMessage':
    case 'sendApiMessage': {
      const waitBeforeSend: Promise<void> | undefined = p?.waitBeforeSend
        ? Promise.resolve(p.waitBeforeSend).catch(() => undefined)
        : undefined;
      const onSendSettled: (() => void) | undefined = typeof p?.onSendSettled === 'function'
        ? p.onSendSettled
        : undefined;
      const commitBarrierId = typeof p?.commitBarrierId === 'string' && p.commitBarrierId
        ? p.commitBarrierId
        : undefined;
      const commitBarrierWaitId = typeof p?.commitBarrierWaitId === 'string' && p.commitBarrierWaitId
        ? p.commitBarrierWaitId
        : undefined;

      try {
        if (masterCommitBarrierEpoch !== barrierEpoch) {
          return undefined;
        }
        if (commitBarrierId) {
          registerMasterCommitBarrier(commitBarrierId, commitBarrierWaitId);
        }
        const masterWaitBeforeSend: Promise<void> | undefined = commitBarrierId
          ? getMasterCommitWaitPromise(commitBarrierId)
          : (commitBarrierWaitId ? getMasterCommitChainPromise(commitBarrierWaitId) : undefined);

        const chat: ApiChat = p?.chat;
        if (!chat?.id) return undefined;
        if (p?.location && !fdbFeatureFlags.isAllowed('allow_location_share')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用分享位置功能', isSlowMode: false } });
          return undefined;
        }
        if (p?.contact && !fdbFeatureFlags.isAllowed('allow_contact_share')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用分享名片功能', isSlowMode: false } });
          return undefined;
        }
        if (p?.audio && !fdbFeatureFlags.isAllowed('allow_send_file')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止发送文件', isSlowMode: false } });
          return undefined;
        }
        const isScheduled = Boolean(p?.scheduledAt);
        const existingLocal: ApiMessage | undefined = p?.localMessage || (args[1]?.id ? args[1] : undefined);
        const localMessageArg: ApiMessage | undefined = existingLocal
          || (!isScheduled ? buildAndEmitLocalMessage(p) : undefined);

      const reportProgress = (progress: number) => {
        if (!onProgress) return;
        if (localMessageArg) {
          onProgress(progress, getMessageKey(localMessageArg));
        } else {
          onProgress(progress);
        }
      };

      try {
        const peer = resolveGoPeer(chat.id);
        if (!peer) {
          throw new Error('无法解析目标会话');
        }

        const text = String(p?.text || '');
        const attachment = p?.attachment;
        const sticker = p?.sticker;
        const poll = p?.poll;
        const todo = p?.todo;
        const groupedId = p?.groupedId ? String(p.groupedId) : undefined;
        const groupId = peer.channelType === 2 ? peer.channelId : undefined;
        const topicId = (groupId && p?.replyInfo?.replyToTopId)
          ? tgTopicIdToGoId(groupId, Number(p.replyInfo.replyToTopId))
          : undefined;

        const replyToGoMsgId = p?.replyInfo?.replyToMsgId
          ? tgMsgNumToGoId(chat.id, Number(p.replyInfo.replyToMsgId))
          : undefined;

        // 0. Collaborative TodoList (Checklist) creation
        if (todo) {
          if (!fdbFeatureFlags.isAllowed('allow_todo_lists')) {
            throw new Error('管理员已禁用协作待办清单功能');
          }
          const todoObj = todo.todo || todo;
          const todoRes = await fdbClient.apiFetch<{ todo?: any; message_id?: string; tg_msg_id?: number }>('/api/v1/todos', {
            method: 'POST',
            body: JSON.stringify({
              channel_id: peer.channelId,
              channel_type: peer.channelType,
              title: todoObj?.title?.text || String(todoObj?.title || '协作待办清单'),
              items: (todoObj?.items || []).map((it: any) => it?.title?.text || String(it?.title || '')).filter(Boolean),
              others_can_append: Boolean(todoObj?.othersCanAppend ?? true),
              others_can_complete: Boolean(todoObj?.othersCanComplete ?? true),
            }),
          });
          if (masterCommitBarrierEpoch !== barrierEpoch) {
            return undefined;
          }
          if (!todoRes?.todo || !todoRes.message_id) {
            throw new Error('创建待办清单失败');
          }
          const msgNum = goMsgIdToTgNum(chat.id, todoRes.message_id, todoRes.todo.created_at, todoRes.tg_msg_id);
          const apiMsg: ApiMessage = {
            id: msgNum,
            chatId: chat.id,
            content: { todo: mapGoTodoToApiMediaTodo(todoRes.todo) },
            date: Math.floor(Date.now() / 1000),
            isOutgoing: true,
            senderId: goUserIdToTgId(fdbClient.currentUser!.uid),
            sendingState: undefined,
            areReactionsPossible: fdbFeatureFlags.isAllowed('allow_reactions') ? true : undefined,
          };
          fdbClient.rememberMessage(chat.id, apiMsg);
          fdbClient.ensureChatListedInActive(chat.id);
          if (localMessageArg?.id) {
            fdbClient.emit({ '@type': 'updateMessageSendSucceeded', chatId: chat.id, localId: localMessageArg.id, message: apiMsg });
          } else {
            fdbClient.emit({ '@type': 'newMessage', chatId: chat.id, id: apiMsg.id, message: apiMsg });
          }
          fdbClient.emit({ '@type': 'updateChatLastMessage', id: chat.id, lastMessage: apiMsg });
          return undefined;
        }

        // 1. Poll creation (standard + quiz polls with correctAnswers, solution, closePeriod/closeDate)
        if (poll) {
          if (!fdbFeatureFlags.isAllowed('allow_create_poll')) {
            throw new Error('管理员已禁止发起投票');
          }
          const isQuiz = Boolean(poll.summary?.isQuiz);
          const allowPollExt = fdbFeatureFlags.isAllowed('allow_poll_extensions');
          const answerOptions = (poll.summary?.answers || [])
            .slice(0, allowPollExt ? 12 : 10)
            .map((a: any) => a.text?.text || String(a.text || ''));
          const correctAnswerKeys: string[] = [];
          if (Array.isArray(poll.correctAnswers)) {
            poll.correctAnswers.forEach((v: unknown) => {
              if (v !== undefined && v !== null) correctAnswerKeys.push(String(v));
            });
          } else if (poll.results?.resultByOption && typeof poll.results.resultByOption === 'object') {
            Object.entries(poll.results.resultByOption).forEach(([k, v]: [string, any]) => {
              if (v?.isCorrect) correctAnswerKeys.push(String(k));
            });
          }
          const correctIndices = correctAnswerKeys
            .map((key) => {
              const foundIdx = (poll.summary?.answers || []).findIndex((a: any, idx: number) => (
                String(a?.option ?? idx) === key
              ));
              return foundIdx >= 0 ? foundIdx : Number.parseInt(key, 10);
            })
            .filter((n) => Number.isFinite(n) && n >= 0);
          const solutionText = typeof poll.results?.solution === 'string'
            ? poll.results.solution.trim()
            : (typeof poll.solution === 'string' ? poll.solution.trim() : '');
          const descriptionText = allowPollExt ? String(p?.text || poll.description || '').trim() : '';
          const closePeriod = Number(poll.summary?.closePeriod || 0) || undefined;
          const closeDate = Number(poll.summary?.closeDate || 0) || undefined;

          if (isScheduled) {
            if (!fdbFeatureFlags.isAllowed('allow_scheduled_messages')) {
              throw new Error('管理员已禁用定时消息功能');
            }
            const scheduledTs = Number(p.scheduledAt);
            const isWhenOnline = scheduledTs === SCHEDULED_WHEN_ONLINE;
            const rawRepeatPeriod = Number(p?.scheduleRepeatPeriod || p?.repeatPeriodSec || 0);
            const repeatPeriodSec = Number.isFinite(rawRepeatPeriod) && rawRepeatPeriod > 0
              ? Math.round(rawRepeatPeriod)
              : 0;
            if (repeatPeriodSec > 0) {
              if (!fdbFeatureFlags.isAllowed('allow_repeat_scheduled')) {
                throw new Error('管理员已禁用重复定时消息功能');
              }
              if (!ALLOWED_SCHEDULE_REPEAT_PERIODS.has(repeatPeriodSec)) {
                throw new Error('不支持的重复定时间隔，仅支持每天/每周/每两周/每月/每年');
              }
            }
            const isSilentScheduled = Boolean(p?.isSilent || p?.silent);
            const closeDateIso = closeDate ? new Date(closeDate * 1000).toISOString() : undefined;
            const scheduledPollObj: Record<string, any> = {
              question: poll.summary?.question?.text || '投票',
              ...(descriptionText ? { description: descriptionText } : {}),
              options: answerOptions.map((optText: string, index: number) => ({ index, text: optText })),
              allow_multiple: Boolean(poll.summary?.isMultipleChoice),
              is_anonymous: !poll.summary?.isPublic,
              ...(isQuiz ? { is_quiz: true } : {}),
              ...(allowPollExt && poll.summary?.canAddAnswers ? { open_answers: true } : {}),
              ...(allowPollExt && poll.summary?.shouldShuffleAnswers ? { shuffle_answers: true } : {}),
              ...(allowPollExt && poll.summary?.isRevoteDisabled ? { revoting_disabled: true } : {}),
              ...(allowPollExt && poll.summary?.shouldHideResultsUntilClose ? { hide_results_until_close: true } : {}),
              ...(correctIndices.length > 0 ? { correct_answers: correctIndices, correct_option: correctIndices[0] } : {}),
              ...(solutionText ? { solution: solutionText } : {}),
              ...(closePeriod ? { close_period: closePeriod } : {}),
              ...(closeDateIso ? { close_date: closeDateIso } : {}),
            };
            const schedPayload: Record<string, any> = {
              type: 5,
              poll: scheduledPollObj,
              ...(descriptionText ? { text: descriptionText } : {}),
              ...(replyToGoMsgId ? { reply_to_msg_id: replyToGoMsgId } : {}),
              ...(topicId ? { topic_id: topicId } : {}),
              ...(repeatPeriodSec > 0 ? { repeat_period_sec: repeatPeriodSec } : {}),
              ...(isSilentScheduled ? { silent: true, is_silent: true } : {}),
              ...(isWhenOnline ? { schedule_when_online: true } : {}),
            };
            const sendAtIso = isWhenOnline
              ? new Date(Date.now() + 7 * 24 * 3600 * 1000).toISOString()
              : new Date(scheduledTs * 1000).toISOString();
            const schedRes = await fdbClient.apiFetch<{
              scheduled?: {
                id: string;
                send_at: string;
                send_when_online?: boolean;
                repeat_period_sec?: number;
                silent?: boolean;
              };
            }>('/api/v1/scheduled', {
              method: 'POST',
              body: JSON.stringify({
                channel_id: peer.channelId,
                channel_type: peer.channelType,
                payload: schedPayload,
                send_at: sendAtIso,
                ...(isWhenOnline ? { send_when_online: true } : {}),
                ...(repeatPeriodSec > 0 ? { repeat_period_sec: repeatPeriodSec } : {}),
                ...(isSilentScheduled ? { silent: true } : {}),
              }),
            });
            if (masterCommitBarrierEpoch !== barrierEpoch) {
              return undefined;
            }
            if (!schedRes?.scheduled) {
              throw new Error('创建定时投票失败');
            }
            const schedMsgId = `sched_${schedRes.scheduled.id}`;
            const msgNum = goMsgIdToTgNum(chat.id, schedMsgId, schedRes.scheduled.send_at || sendAtIso);
            const previewPoll = mapGoPollToApiPoll({
              poll_id: schedMsgId,
              channel_id: peer.channelId,
              channel_type: peer.channelType,
              creator_uid: fdbClient.currentUser?.uid || '',
              ...scheduledPollObj,
              total_voters: 0,
              created_at: schedRes.scheduled.send_at || sendAtIso,
            } as any, fdbClient.currentUser?.uid);
            const effectiveRepeatSec = Number(schedRes.scheduled.repeat_period_sec || repeatPeriodSec || 0) || undefined;
            const effectiveSilent = Boolean(schedRes.scheduled.silent || isSilentScheduled) || undefined;
            const apiMsg: ApiMessage = {
              id: msgNum,
              chatId: chat.id,
              content: {
                pollId: schedMsgId,
                ...(descriptionText ? { text: { text: descriptionText } } : {}),
              },
              date: isWhenOnline ? SCHEDULED_WHEN_ONLINE : scheduledTs,
              isScheduled: true,
              isOutgoing: true,
              ...(effectiveRepeatSec ? { scheduleRepeatPeriod: effectiveRepeatSec } : {}),
              ...(effectiveSilent ? { isSilent: true } : {}),
              senderId: goUserIdToTgId(fdbClient.currentUser!.uid),
              sendingState: undefined,
            };
            fdbClient.emit({ '@type': 'updateMessagePoll', pollId: schedMsgId, pollUpdate: previewPoll });
            fdbClient.emit({
              '@type': 'newScheduledMessage',
              chatId: chat.id,
              id: apiMsg.id,
              message: apiMsg,
              poll: { mediaType: 'poll', ...previewPoll },
            });
            return undefined;
          }

          const pollRes = await fdbClient.apiFetch<{ poll: any; message_id?: string; tg_msg_id?: number; message?: GoAuditMessage }>('/api/v1/polls', {
            method: 'POST',
            body: JSON.stringify({
              channel_id: peer.channelId,
              channel_type: peer.channelType,
              question: poll.summary?.question?.text || '投票',
              ...(descriptionText ? { description: descriptionText } : {}),
              options: answerOptions,
              multi_select: Boolean(poll.summary?.isMultipleChoice),
              allow_multiple: Boolean(poll.summary?.isMultipleChoice),
              anonymous: !poll.summary?.isPublic,
              is_anonymous: !poll.summary?.isPublic,
              ...(isQuiz ? { is_quiz: true, quiz: true } : {}),
              ...(allowPollExt && poll.summary?.canAddAnswers ? { open_answers: true } : {}),
              ...(allowPollExt && poll.summary?.shouldShuffleAnswers ? { shuffle_answers: true } : {}),
              ...(allowPollExt && poll.summary?.isRevoteDisabled ? { revoting_disabled: true } : {}),
              ...(allowPollExt && poll.summary?.shouldHideResultsUntilClose ? { hide_results_until_close: true } : {}),
              ...(correctIndices.length > 0 ? { correct_answers: correctIndices, correct_option: correctIndices[0] } : {}),
              ...(solutionText ? { solution: solutionText } : {}),
              ...(closePeriod ? { close_period: closePeriod } : {}),
              ...(closeDate ? { close_date: closeDate } : {}),
            }),
          });
          if (masterCommitBarrierEpoch !== barrierEpoch) {
            return undefined;
          }
          if (!pollRes?.poll) {
            throw new Error('发起投票失败');
          }
          const apiPoll = mapGoPollToApiPoll(pollRes.poll, fdbClient.currentUser?.uid);
          const realGoMsgId = String(
            pollRes.message_id || pollRes.message?.message_id || pollRes.poll.message_id || `poll_${pollRes.poll.poll_id}`,
          );
          const createdAt = pollRes.message?.created_at || pollRes.poll.created_at;
          const pollTgId = Number(pollRes.message?.tg_msg_id || pollRes.tg_msg_id || 0);
          const msgNum = goMsgIdToTgNum(chat.id, realGoMsgId, createdAt, pollTgId > 0 ? pollTgId : undefined);
          const resolvedPollDesc = String(pollRes.poll.description || descriptionText || '').trim();
          const apiMsg: ApiMessage = {
            id: msgNum,
            chatId: chat.id,
            content: {
              pollId: pollRes.poll.poll_id,
              ...(resolvedPollDesc ? { text: { text: resolvedPollDesc } } : {}),
            },
            date: isoToUnixSec(createdAt, Math.floor(Date.now() / 1000)),
            isOutgoing: true,
            senderId: goUserIdToTgId(fdbClient.currentUser!.uid),
            sendingState: undefined,
            areReactionsPossible: fdbFeatureFlags.isAllowed('allow_reactions') ? true : undefined,
          };
          fdbClient.rememberMessage(chat.id, apiMsg, pollRes.message);
          fdbClient.ensureChatListedInActive(chat.id);
          fdbClient.emit({ '@type': 'updateMessagePoll', pollId: pollRes.poll.poll_id, pollUpdate: apiPoll });
          if (localMessageArg?.id) {
            fdbClient.emit({
              '@type': 'updateMessageSendSucceeded',
              chatId: chat.id,
              localId: localMessageArg.id,
              message: apiMsg,
            });
          } else {
            fdbClient.emit({ '@type': 'newMessage', chatId: chat.id, id: apiMsg.id, message: apiMsg });
          }
          fdbClient.emit({ '@type': 'updateChatLastMessage', id: chat.id, lastMessage: apiMsg });
          return undefined;
        }

        // 2. Build payload (Text / Compressed Photo / Original Uncompressed File / Voice / Video / Video Note / Sticker / Dice)
        const serverEntities = apiEntitiesToServerEntities(p?.entities);
        const rawQuoteText = replyToGoMsgId && typeof p?.replyInfo?.quoteText?.text === 'string'
          ? p.replyInfo.quoteText.text
          : '';
        const replyQuoteEntities = rawQuoteText
          ? apiEntitiesToServerEntities(p?.replyInfo?.quoteText?.entities)
          : [];
        const replyQuoteOffset = rawQuoteText
          && typeof p?.replyInfo?.quoteOffset === 'number'
          && p.replyInfo.quoteOffset > 0
          ? Math.floor(p.replyInfo.quoteOffset)
          : undefined;
        const requestedEffectId = p?.effectId && fdbFeatureFlags.isAllowed('allow_message_effects')
          ? String(p.effectId).trim()
          : '';
        const payload: Record<string, any> = {
          type: 1,
          text,
          ...(serverEntities.length > 0 ? { entities: serverEntities } : {}),
          ...(groupedId ? { grouped_id: groupedId } : {}),
          ...(replyToGoMsgId ? { reply_to_msg_id: replyToGoMsgId } : {}),
          ...(rawQuoteText ? { reply_quote_text: rawQuoteText } : {}),
          ...(rawQuoteText && replyQuoteEntities.length > 0 ? { reply_quote_entities: replyQuoteEntities } : {}),
          ...(replyQuoteOffset !== undefined ? { reply_quote_offset: replyQuoteOffset } : {}),
          ...(p?.isSilent ? { is_silent: true } : {}),
          ...(requestedEffectId ? { effect_id: requestedEffectId } : {}),
        };

        if (!p?.noWebPage && fdbFeatureFlags.isAllowed('allow_link_preview')) {
          const wpParam = p?.webPage;
          if (wpParam && typeof wpParam === 'object' && wpParam.url) {
            const cachedLp = getCachedLinkPreviewForUrl(String(wpParam.url));
            payload.link_preview = cachedLp || {
              url: String(wpParam.url),
              title: String(wpParam.title || ''),
              description: String(wpParam.description || ''),
              site_name: String(wpParam.siteName || ''),
            };
          } else if (text) {
            const urlMatch = text.match(/https?:\/\/[^\s<>"{}|\\^`[\]]+/i);
            if (urlMatch?.[0]) {
              const cachedLp = getCachedLinkPreviewForUrl(urlMatch[0]);
              if (cachedLp) {
                payload.link_preview = cachedLp;
              }
            }
          }
        }

        let uploadedVoiceBlob: Blob | undefined;
        const directGif = p?.gif;
        const diceEmoji = p?.dice ? String(p.dice).trim() : '';
        if (diceEmoji) {
          if (!fdbFeatureFlags.isAllowed('allow_dice_games')) {
            throw new Error('管理员已禁用骰子小游戏');
          }
          const maxDiceValue = diceEmoji === '🎰' ? 64 : (diceEmoji === '🏀' || diceEmoji === '⚽' ? 5 : 6);
          const diceValue = Math.floor(Math.random() * maxDiceValue) + 1;
          payload.type = 12;
          payload.dice_emoticon = diceEmoji;
          payload.dice_value = diceValue;
          payload.emoticon = diceEmoji;
          payload.emoji = diceEmoji;
          payload.text = diceEmoji;
        } else if (p?.location) {
          if (!fdbFeatureFlags.isAllowed('allow_location_share')) {
            throw new Error('管理员已禁用分享位置功能');
          }
          const loc = p.location;
          const lat = Number(loc.geo?.lat ?? loc.lat ?? loc.latitude);
          const long = Number(loc.geo?.long ?? loc.long ?? loc.lng ?? loc.longitude);
          if (!Number.isFinite(lat) || !Number.isFinite(long)) {
            throw new Error('无效的位置坐标');
          }
          payload.type = 1;
          payload.kind = 'location';
          payload.media_type = 'location';
          payload.lat = lat;
          payload.long = long;
          payload.location = {
            lat,
            long,
            ...(loc.geo?.accuracyRadius ? { accuracy_radius: loc.geo.accuracyRadius } : {}),
            ...(loc.mediaType === 'venue' ? {
              title: loc.title || '',
              address: loc.address || '',
              provider: loc.provider || '',
              venue_id: loc.venueId || '',
              venue_type: loc.venueType || '',
            } : {}),
            ...(loc.mediaType === 'geoLive' ? {
              period: loc.period || 900,
              ...(loc.heading !== undefined ? { heading: loc.heading } : {}),
            } : {}),
          };
          if (!payload.text) {
            payload.text = loc.mediaType === 'venue' && loc.title
              ? `📍 ${loc.title}${loc.address ? ` (${loc.address})` : ''}`
              : `📍 位置 (${lat.toFixed(5)}, ${long.toFixed(5)})`;
          }
        } else if (p?.contact) {
          if (!fdbFeatureFlags.isAllowed('allow_contact_share')) {
            throw new Error('管理员已禁用分享名片功能');
          }
          const c = p.contact;
          const firstName = String(c.firstName || c.first_name || '').trim();
          const lastName = String(c.lastName || c.last_name || '').trim();
          const phoneNumber = String(c.phoneNumber || c.phone_number || '').trim();
          const contactUserId = String(c.userId || c.user_id || '0').trim();
          const contactUid = contactUserId && contactUserId !== '0' ? tgIdToGoUserId(contactUserId) : undefined;
          payload.type = 1;
          payload.kind = 'contact';
          payload.media_type = 'contact';
          payload.first_name = firstName;
          payload.last_name = lastName;
          payload.phone_number = phoneNumber;
          payload.contact = {
            first_name: firstName,
            last_name: lastName,
            phone_number: phoneNumber,
            user_id: contactUserId || '0',
            ...(contactUid ? { user_uid: contactUid } : {}),
          };
          if (!payload.text) {
            const fullName = [firstName, lastName].filter(Boolean).join(' ') || '联系人';
            payload.text = phoneNumber ? `👤 ${fullName} (${phoneNumber})` : `👤 ${fullName}`;
          }
        } else if (sticker) {
          if (!fdbFeatureFlags.isAllowed('allow_stickers_and_gif')) {
            throw new Error('管理员已禁止发送贴纸与动图');
          }
          const asset = resolveStickerAssetInfo('sticker', String(sticker.id || ''));
          payload.type = 7;
          payload.sticker_id = sticker.id;
          payload.emoji = sticker.emoji || '✨';
          payload.mime_type = asset?.mimeType
            || (sticker.isLottie ? 'application/x-tgsticker' : (sticker.isVideo ? 'video/webm' : 'image/webp'));
          if (asset?.format) payload.format = asset.format;
          if (asset?.fileId) payload.file_id = asset.fileId;
          if (asset?.fileName) payload.file_name = asset.fileName;
          if (asset?.rawUrl && !asset.rawUrl.startsWith('./')) {
            payload.url = asset.rawUrl;
            payload.sticker_url = asset.rawUrl;
          }
        } else if (directGif) {
          if (!fdbFeatureFlags.isAllowed('allow_stickers_and_gif')) {
            throw new Error('管理员已禁止发送贴纸与动图');
          }
          const gifId = String(directGif.id || '');
          const meta = gifId ? gifMetaRegistry.get(gifId) : undefined;
          const reg = gifId ? mediaUrlRegistry.get(`document${gifId}`) : undefined;
          const resolvedUrl = meta?.raw_url || meta?.url || reg?.url || '';
          if (!resolvedUrl && !meta?.file_id) {
            throw new Error('动图资源不可用');
          }
          const resolvedMime = directGif.mimeType || meta?.mime_type || reg?.mimeType || 'video/mp4';
          payload.type = 9;
          payload.kind = 'gif';
          payload.is_animated = true;
          payload.is_gif = true;
          payload.no_sound = true;
          if (meta?.file_id) payload.file_id = meta.file_id;
          if (resolvedUrl) payload.url = resolvedUrl;
          if (meta?.thumb_url) payload.thumb_url = meta.thumb_url;
          if (meta?.poster_url) payload.poster_url = meta.poster_url;
          payload.file_name = directGif.fileName || meta?.file_name
            || `${gifId || 'animation'}.${resolvedMime.includes('mp4') ? 'mp4' : 'gif'}`;
          payload.mime_type = resolvedMime;
          payload.width = Number(directGif.width || meta?.width || 320);
          payload.height = Number(directGif.height || meta?.height || 240);
          payload.size_bytes = Number(directGif.size || meta?.size_bytes || 0);
          payload.duration_ms = Math.max(1000, Math.round(Number(directGif.duration || 2) * 1000));
        } else if (p?.audio) {
          if (!fdbFeatureFlags.isAllowed('allow_send_file')) {
            throw new Error('管理员已禁止发送文件');
          }
          const audio = p.audio;
          const audioId = String(audio.id || '');
          const reg = audioId ? mediaUrlRegistry.get(`document${audioId}`) : undefined;
          const directUrl = audioId ? directStreamUrlRegistry.get(`document${audioId}`) : undefined;
          const resolvedUrl = reg?.url || directUrl || String(audio.url || '').trim();
          if (!resolvedUrl) {
            throw new Error('音频资源不可用');
          }
          payload.type = 3;
          payload.kind = 'audio';
          payload.url = resolvedUrl;
          const mediaIdMatch = resolvedUrl.match(/\/api\/v1\/media\/([^/?#]+)/);
          if (mediaIdMatch?.[1]) {
            try {
              payload.file_id = decodeURIComponent(mediaIdMatch[1]);
            } catch {
              payload.file_id = mediaIdMatch[1];
            }
          }
          if (reg?.fallbackUrl) payload.fallback_url = reg.fallbackUrl;
          payload.mime_type = audio.mimeType || reg?.mimeType || 'audio/mpeg';
          payload.file_name = audio.fileName || 'audio.mp3';
          payload.size_bytes = Number(audio.size || 0);
          payload.duration_ms = Math.round(Number(audio.duration || 0) * 1000);
          if (audio.title) payload.title = String(audio.title);
          if (audio.performer) payload.performer = String(audio.performer);
        } else if (attachment) {
          const blobUrl: string = attachment.blobUrl || attachment.compressedBlobUrl;
          let blob: Blob | undefined;
          if (blobUrl) {
            blob = await fetchBlobFromUrl(blobUrl);
          }
          if (!blob || blob.size === 0) {
            if (attachment.gif) {
              if (!fdbFeatureFlags.isAllowed('allow_stickers_and_gif')) {
                throw new Error('管理员已禁止发送贴纸与动图');
              }
              const gifId = String(attachment.gif.id || '');
              const meta = gifId ? gifMetaRegistry.get(gifId) : undefined;
              const reg = gifId ? mediaUrlRegistry.get(`document${gifId}`) : undefined;
              const resolvedUrl = meta?.raw_url || meta?.url || reg?.url || '';
              if (resolvedUrl || meta?.file_id) {
                const resolvedMime = attachment.gif.mimeType || meta?.mime_type || reg?.mimeType || 'video/mp4';
                payload.type = 9;
                payload.kind = 'gif';
                payload.is_animated = true;
                payload.is_gif = true;
                payload.no_sound = true;
                if (attachment.shouldSendAsSpoiler) payload.has_spoiler = true;
                if (meta?.file_id) payload.file_id = meta.file_id;
                if (resolvedUrl) payload.url = resolvedUrl;
                if (meta?.thumb_url) payload.thumb_url = meta.thumb_url;
                if (meta?.poster_url) payload.poster_url = meta.poster_url;
                payload.file_name = attachment.gif.fileName || meta?.file_name
                  || `${gifId || 'animation'}.${resolvedMime.includes('mp4') ? 'mp4' : 'gif'}`;
                payload.mime_type = resolvedMime;
                payload.width = Number(attachment.gif.width || meta?.width || 320);
                payload.height = Number(attachment.gif.height || meta?.height || 240);
                payload.size_bytes = Number(attachment.gif.size || meta?.size_bytes || 0);
                payload.duration_ms = Math.max(1000, Math.round(Number(attachment.gif.duration || 2) * 1000));
              } else {
                throw new Error('附件内容不可用');
              }
            } else {
              throw new Error('附件内容为空或无法读取');
            }
          } else {
            const isVoice = Boolean(attachment.voice);
            const isRoundVideo = Boolean(attachment.isRoundVideo);
            const rawMime = (attachment.mimeType || blob.type || '').toLowerCase();
            const rawName = (attachment.filename || '').toLowerCase();
            const isGifFile = !attachment.shouldSendAsFile && !isRoundVideo
              && (Boolean(attachment.shouldSendAsGif) || rawMime === 'image/gif' || rawName.endsWith('.gif'));
            const isRawImageMime = rawMime.startsWith('image/') && !isGifFile;
            const isRawVideoMime = rawMime.startsWith('video/') && !isGifFile;
            const isImage = !attachment.shouldSendAsFile && !isGifFile && !isRoundVideo && isRawImageMime;
            const isRegularVideo = !attachment.shouldSendAsFile && !isGifFile && !isRoundVideo && isRawVideoMime;
            const isVideo = isRoundVideo || isRegularVideo;

            // Strict zero-bypass media flag enforcement (blocks UI/drag-drop/paste/send-as-file bypasses!)
            if (isVoice && !fdbFeatureFlags.isAllowed('allow_send_voice')) {
              throw new Error('管理员已禁止发送语音消息');
            }
            if (isRoundVideo && !fdbFeatureFlags.isAllowed('allow_video_notes')) {
              throw new Error('管理员已禁止发送圆形视频消息');
            }
            if (isGifFile && !fdbFeatureFlags.isAllowed('allow_stickers_and_gif')) {
              throw new Error('管理员已禁止发送动图');
            }
            if ((isImage || (attachment.shouldSendAsFile && isRawImageMime)) && !fdbFeatureFlags.isAllowed('allow_send_image')) {
              throw new Error('管理员已禁止发送图片');
            }
            if (attachment.shouldSendAsFile && isRawImageMime && !fdbFeatureFlags.isAllowed('allow_send_original_image')) {
              throw new Error('管理员已禁止以原图文件形式发送图片');
            }
            if ((isRegularVideo || (attachment.shouldSendAsFile && !isRoundVideo && isRawVideoMime)) && !fdbFeatureFlags.isAllowed('allow_send_video')) {
              throw new Error('管理员已禁止发送视频');
            }
            if (!isVoice && !isRoundVideo && !isGifFile && !isImage && !isRegularVideo && !fdbFeatureFlags.isAllowed('allow_send_file')) {
              throw new Error('管理员已禁止发送文件');
            }

            if (isVoice) {
              uploadedVoiceBlob = blob;
              if (localMessageArg?.id) {
                seedMemoryBlob(`msg${chat.id}-${localMessageArg.id}`, blob);
              }
            }
            const kind = isVoice
              ? 'voice'
              : isRoundVideo
                ? 'video_note'
                : isGifFile
                  ? 'gif'
                  : isImage
                    ? 'image'
                    : isRegularVideo
                      ? 'video'
                      : 'file';
            const fname = attachment.filename
              || (isVoice ? 'voice.ogg' : isRoundVideo ? 'video_note.mp4' : isGifFile ? (rawMime.startsWith('video/') ? 'animation.mp4' : 'animation.gif') : isImage ? 'photo.jpg' : isVideo ? 'video.mp4' : 'file.bin');
            const durationMs = attachment.voice?.duration ? Math.max(1000, Math.round(attachment.voice.duration * 1000)) : 0;

            const isUploadCanceled = () => Boolean(
              onProgress?.isCanceled
              || onProgress?.abortController?.signal.aborted
              || masterCommitBarrierEpoch !== barrierEpoch,
            );
            if (isUploadCanceled()) {
              throw new Error('上传已取消');
            }

            let videoMeta: { poster?: Blob; width?: number; height?: number; duration?: number } = {};
            let videoMetaSettled = true;
            let videoMetaPromise: Promise<{ poster?: Blob; width?: number; height?: number; duration?: number }> | undefined;
            if (isVideo || (isGifFile && rawMime.startsWith('video/'))) {
              videoMetaSettled = false;
              videoMetaPromise = captureVideoPoster(blob)
                .then((meta) => {
                  videoMeta = meta || {};
                  videoMetaSettled = true;
                  return videoMeta;
                })
                .catch(() => {
                  videoMetaSettled = true;
                  return videoMeta;
                });
            }

            if (isUploadCanceled()) {
              throw new Error('上传已取消');
            }

            reportProgress(0.02);
            const uploaded = await fdbClient.uploadFile(
              blob,
              fname,
              kind,
              durationMs,
              videoMetaPromise,
              (pct) => reportProgress(0.02 + pct * 0.95),
              onProgress?.abortController?.signal,
            );
            if (isUploadCanceled()) {
              throw new Error('上传已取消');
            }
            if (
              videoMetaPromise
              && !videoMetaSettled
              && (!uploaded.width || !uploaded.height)
              && !attachment.quick?.width
            ) {
              await Promise.race([
                videoMetaPromise,
                new Promise<void>((resolve) => {
                  window.setTimeout(resolve, 250);
                }),
              ]);
            }
            reportProgress(0.98);

            payload.file_id = uploaded.file_id;
            payload.url = uploaded.url;
            if (uploaded.thumb_url) payload.thumb_url = uploaded.thumb_url;
            if (uploaded.preview_url) payload.preview_url = uploaded.preview_url;
            if (uploaded.display_url) payload.display_url = uploaded.display_url;
            if (uploaded.poster_url) payload.poster_url = uploaded.poster_url;
            if (uploaded.thumb_data_uri) payload.thumb_data_uri = uploaded.thumb_data_uri;
            payload.file_name = uploaded.file_name || fname;
            payload.mime_type = uploaded.mime_type || attachment.mimeType || blob.type;
            payload.size_bytes = uploaded.size_bytes || blob.size;
            if (attachment.shouldSendAsSpoiler) {
              payload.has_spoiler = true;
            }
            if (typeof attachment.ttlSeconds === 'number' && Number.isFinite(attachment.ttlSeconds) && attachment.ttlSeconds > 0) {
              payload.ttl_seconds = Math.round(attachment.ttlSeconds);
            }

            if (isVoice) {
              payload.type = 4;
              payload.duration_ms = durationMs || 3000;
              if (attachment.voice?.waveform) payload.waveform = attachment.voice.waveform;
            } else if (isGifFile) {
              const dims = attachment.quick || (rawMime.startsWith('video/') ? videoMeta : await getImageDimensions(blob));
              payload.type = 9;
              payload.kind = 'gif';
              payload.is_animated = true;
              payload.is_gif = true;
              payload.no_sound = true;
              payload.width = uploaded.width || dims.width || 320;
              payload.height = uploaded.height || dims.height || 240;
              payload.duration_ms = Number((uploaded as any).duration_ms || ((videoMeta.duration || attachment.quick?.duration || 2) * 1000));
              if (uploaded.file_id) {
                gifMetaRegistry.set(uploaded.file_id, {
                  file_id: uploaded.file_id,
                  url: resolveMediaUrl(uploaded.url),
                  raw_url: uploaded.url,
                  thumb_url: uploaded.thumb_url || uploaded.poster_url,
                  poster_url: uploaded.poster_url || uploaded.thumb_url,
                  mime_type: uploaded.mime_type || 'video/mp4',
                  width: payload.width,
                  height: payload.height,
                  size_bytes: payload.size_bytes,
                  file_name: payload.file_name,
                });
              }
            } else if (isImage) {
              payload.type = 2;
              const dims = attachment.quick || await getImageDimensions(blob);
              payload.width = uploaded.width || dims.width || 1280;
              payload.height = uploaded.height || dims.height || 960;
            } else if (isVideo) {
              payload.type = 9;
              if (isRoundVideo) {
                payload.is_round = true;
                payload.msg_type = 'video_note';
                payload.kind = 'video_note';
              }
              payload.width = uploaded.width || videoMeta.width || attachment.quick?.width || (isRoundVideo ? 400 : 640);
              payload.height = uploaded.height || videoMeta.height || attachment.quick?.height || (isRoundVideo ? 400 : 360);
              payload.duration_ms = Number((uploaded as any).duration_ms || ((videoMeta.duration || attachment.quick?.duration || 5) * 1000));
            } else {
              // Uncompressed original image, audio music file, OR arbitrary file (1:1 "Send as File" parity!)
              payload.type = 3;
              const isAudioAttachment = rawMime.startsWith('audio/')
                || /\.(mp3|m4a|flac|wav|aac|opus|ogg)$/i.test(rawName);
              if (isAudioAttachment) {
                payload.kind = 'audio';
                if (attachment.audio?.duration) {
                  payload.duration_ms = Math.max(1000, Math.round(Number(attachment.audio.duration) * 1000));
                }
                if (attachment.audio?.title) payload.title = String(attachment.audio.title);
                if (attachment.audio?.performer) payload.performer = String(attachment.audio.performer);
              }
            }
          }
        }

        // Guard: NEVER proceed to send message if the user canceled the upload or closeApi tore down barriers!
        if (
          onProgress?.isCanceled
          || onProgress?.abortController?.signal.aborted
          || masterCommitBarrierEpoch !== barrierEpoch
        ) {
          throw new Error('上传已取消');
        }

        // Sequential commit barrier: file uploads run concurrently above, while
        // POST /api/v1/messages/send (or /api/v1/scheduled) commits in strict order
        // so intra-group tg_msg_id span stays <= MAX_ALBUM_ID_DISTANCE (9).
        if (waitBeforeSend || masterWaitBeforeSend) {
          if (waitBeforeSend && masterWaitBeforeSend) {
            await Promise.all([waitBeforeSend, masterWaitBeforeSend]);
          } else if (waitBeforeSend) {
            await waitBeforeSend;
          } else if (masterWaitBeforeSend) {
            await masterWaitBeforeSend;
          }
          if (
            onProgress?.isCanceled
            || onProgress?.abortController?.signal.aborted
            || masterCommitBarrierEpoch !== barrierEpoch
          ) {
            throw new Error('上传已取消');
          }
        }

        // Support Scheduled Messages when `scheduledAt` is specified
        if (isScheduled) {
          if (!fdbFeatureFlags.isAllowed('allow_scheduled_messages')) {
            throw new Error('管理员已禁用定时消息功能');
          }
          const scheduledTs = Number(p.scheduledAt);
          const isWhenOnline = scheduledTs === SCHEDULED_WHEN_ONLINE;
          const rawRepeatPeriod = Number(p?.scheduleRepeatPeriod || p?.repeatPeriodSec || 0);
          const repeatPeriodSec = Number.isFinite(rawRepeatPeriod) && rawRepeatPeriod > 0
            ? Math.round(rawRepeatPeriod)
            : 0;
          if (repeatPeriodSec > 0) {
            if (!fdbFeatureFlags.isAllowed('allow_repeat_scheduled')) {
              throw new Error('管理员已禁用重复定时消息功能');
            }
            if (!ALLOWED_SCHEDULE_REPEAT_PERIODS.has(repeatPeriodSec)) {
              throw new Error('不支持的重复定时间隔，仅支持每天/每周/每两周/每月/每年');
            }
            payload.repeat_period_sec = repeatPeriodSec;
          }
          const isSilentScheduled = Boolean(p?.isSilent || p?.silent || payload.is_silent || payload.silent);
          if (isSilentScheduled) {
            payload.silent = true;
            payload.is_silent = true;
          }
          if (isWhenOnline) {
            payload.schedule_when_online = true;
          }
          // Avoid turning SCHEDULED_WHEN_ONLINE (0x7FFFFFFE) into year 2038 timestamp on backend
          const sendAtIso = isWhenOnline
            ? new Date(Date.now() + 7 * 24 * 3600 * 1000).toISOString()
            : new Date(scheduledTs * 1000).toISOString();
          const schedRes = await fdbClient.apiFetch<{
            scheduled?: {
              id: string;
              send_at: string;
              send_when_online?: boolean;
              repeat_period_sec?: number;
              silent?: boolean;
            };
          }>('/api/v1/scheduled', {
            method: 'POST',
            body: JSON.stringify({
              channel_id: peer.channelId,
              channel_type: peer.channelType,
              payload,
              send_at: sendAtIso,
              ...(isWhenOnline ? { send_when_online: true } : {}),
              ...(repeatPeriodSec > 0 ? { repeat_period_sec: repeatPeriodSec } : {}),
              ...(isSilentScheduled ? { silent: true } : {}),
            }),
          });
          if (masterCommitBarrierEpoch !== barrierEpoch) {
            return undefined;
          }
          if (!schedRes?.scheduled) {
            throw new Error('创建定时消息失败');
          }
          const schedMsgId = `sched_${schedRes.scheduled.id}`;
          const msgNum = goMsgIdToTgNum(
            chat.id,
            schedMsgId,
            schedRes.scheduled.send_at || sendAtIso,
          );
          const syntheticAudit: GoAuditMessage = {
            message_id: schedMsgId,
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            from_uid: fdbClient.currentUser!.uid,
            msg_type: Number(payload.type || 1),
            payload_json: JSON.stringify(payload),
            created_at: schedRes.scheduled.send_at || sendAtIso,
          };
          const mappedScheduled = mapGoAuditMessageToApiMessage(
            syntheticAudit,
            chat.id,
            fdbClient.currentUser!.uid,
            peer.channelType === 2 ? peer.channelId : undefined,
          );
          const effectiveRepeatSec = Number(schedRes.scheduled.repeat_period_sec || repeatPeriodSec || 0) || undefined;
          const effectiveSilent = Boolean(schedRes.scheduled.silent || isSilentScheduled) || undefined;
          const apiMsg: ApiMessage = {
            ...mappedScheduled,
            id: msgNum,
            chatId: chat.id,
            date: isWhenOnline ? SCHEDULED_WHEN_ONLINE : scheduledTs,
            isScheduled: true,
            isOutgoing: true,
            ...(effectiveRepeatSec ? { scheduleRepeatPeriod: effectiveRepeatSec } : {}),
            ...(effectiveSilent ? { isSilent: true } : {}),
            senderId: goUserIdToTgId(fdbClient.currentUser!.uid),
            sendingState: undefined,
          };
          fdbClient.emit({
            '@type': 'newScheduledMessage',
            chatId: chat.id,
            id: apiMsg.id,
            message: apiMsg,
          });
          return undefined;
        }

        // Idempotent retry: reuse clientMsgId when retrying the same failed localMessage!
        const retryKey = localMessageArg?.id ? `${chat.id}:${localMessageArg.id}` : '';
        let clientMessageId = (retryKey ? retryClientMsgIdMap.get(retryKey) : undefined) || '';
        if (!clientMessageId) {
          const clientRand = typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
            ? crypto.randomUUID().replace(/-/g, '').slice(0, 16)
            : `${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 10)}`;
          clientMessageId = `web_${clientRand}`;
          if (retryKey) {
            retryClientMsgIdMap.set(retryKey, clientMessageId);
            if (retryClientMsgIdMap.size > 500) {
              const oldest = retryClientMsgIdMap.keys().next().value;
              if (oldest !== undefined) retryClientMsgIdMap.delete(oldest);
            }
          }
        }
        if (!payload.message_id) {
          payload.message_id = clientMessageId;
        }

        if (localMessageArg?.id) {
          fdbClient.registerPendingClientMsg(clientMessageId, {
            chatId: chat.id,
            localId: localMessageArg.id,
            voiceBlob: uploadedVoiceBlob,
          });
        }

        try {
          fdbClient.recordLocalDraftWrite(chat.id, '', '');
          const sendRes = await fdbClient.apiFetch<{ message?: GoAuditMessage; tg_msg_id?: number }>('/api/v1/messages/send', {
            method: 'POST',
            body: JSON.stringify({
              message_id: clientMessageId,
              channel_id: peer.channelId,
              channel_type: peer.channelType,
              topic_id: topicId || '',
              ttl_sec: p?.chat?.ttlPeriod || 0,
              payload,
            }),
          });

          if (masterCommitBarrierEpoch !== barrierEpoch) {
            return undefined;
          }

          if (!sendRes?.message) {
            throw new Error('服务端未确认消息发送');
          }

          if (retryKey) {
            retryClientMsgIdMap.delete(retryKey);
          }

          const msgWithTgId: GoAuditMessage = sendRes.tg_msg_id && !sendRes.message.tg_msg_id
            ? { ...sendRes.message, tg_msg_id: sendRes.tg_msg_id }
            : sendRes.message;

          const mappedMsg = mapGoAuditMessageToApiMessage(msgWithTgId, chat.id, fdbClient.currentUser?.uid, groupId);
          // Explicitly clear sendingState so updateMessageSendSucceeded never inherits local pending state
          const apiMsg: ApiMessage = {
            ...mappedMsg,
            sendingState: undefined,
          };
          if (uploadedVoiceBlob && apiMsg.content.voice) {
            seedMemoryBlob(`msg${chat.id}-${apiMsg.id}`, uploadedVoiceBlob);
            seedMemoryBlob(`document${apiMsg.content.voice.id}`, uploadedVoiceBlob);
          }
          fdbClient.rememberMessage(chat.id, apiMsg, sendRes.message);
          reportProgress(1);
          fdbClient.ensureChatListedInActive(chat.id);

          const pendingState = fdbClient.getPendingClientMsg(clientMessageId);
          if (localMessageArg?.id) {
            if (!pendingState?.consumedByWs) {
              fdbClient.emit({
                '@type': 'updateMessageSendSucceeded',
                chatId: chat.id,
                localId: localMessageArg.id,
                message: apiMsg,
              });
            }
          } else if (!pendingState?.consumedByWs) {
            fdbClient.emit({
              '@type': 'newMessage',
              chatId: chat.id,
              id: apiMsg.id,
              message: apiMsg,
            });
          }
          fdbClient.emit({
            '@type': 'updateChatLastMessage',
            id: chat.id,
            lastMessage: apiMsg,
          });
          return undefined;
        } finally {
          fdbClient.clearPendingClientMsg(clientMessageId);
        }
      } catch (err: any) {
        const isCloseTeardown = masterCommitBarrierEpoch !== barrierEpoch
          || Boolean((onProgress as { __isTeardownCancel?: boolean } | undefined)?.__isTeardownCancel);
        const isCanceled = Boolean(
          onProgress?.isCanceled
          || onProgress?.abortController?.signal.aborted
          || isCloseTeardown
          || String(err?.message || '') === '上传已取消',
        );
        if (isCanceled) {
          if (localMessageArg?.id && !isCloseTeardown) {
            retryClientMsgIdMap.delete(`${chat.id}:${localMessageArg.id}`);
          }
          return undefined;
        }
        // eslint-disable-next-line no-console
        console.warn('[FaDianBao] sendMessage failed:', err);
        fdbClient.recordDiagnosticError('sendMessage', String(err?.message || err || 'send_failed'));
        const errCode = err instanceof FdbApiError ? err.code : String(err?.code || '');
        const rawErrMsg = String(err?.message || '');
        const revokedGroupId = tgIdToGoGroupId(chat.id);
        if (
          revokedGroupId
          && err instanceof FdbApiError
          && (
            err.status === 404
            || (
              err.status === 403
              && errCode !== 'USER_MUTED'
              && errCode !== 'ACCOUNT_FROZEN'
              && errCode !== 'ACCOUNT_BANNED'
              && (
                errCode === 'NOT_GROUP_MEMBER'
                || errCode === 'GROUP_NOT_FOUND'
                || /不在.*群|移出|踢出|已解散|非群成员|无权访问该群|not.*member|kicked|removed|group.*not.*found/i.test(rawErrMsg)
              )
            )
          )
        ) {
          fdbClient.markGroupMembershipRevoked(revokedGroupId);
        }
        const isPolicyRejection = errCode === 'USER_MUTED'
          || errCode === 'ACCOUNT_FROZEN'
          || errCode === 'ACCOUNT_BANNED'
          || (err instanceof FdbApiError && err.status === 403);
        const errMsg = errCode === 'ACCOUNT_FROZEN'
          ? '账号已冻结，请联系客服解冻'
          : (isPolicyRejection && err?.message ? String(err.message) : SEND_FAILED_TOAST);

        if (isPolicyRejection) {
          fdbClient.showToast(errMsg);
        }

        if (localMessageArg?.id) {
          fdbClient.emit({
            '@type': localMessageArg.isScheduled ? 'updateScheduledMessageSendFailed' : 'updateMessageSendFailed',
            chatId: chat.id,
            localId: localMessageArg.id,
            error: errMsg,
          });
        } else if (!isPolicyRejection) {
          fdbClient.emit({
            '@type': 'error',
            error: { message: errMsg, isSlowMode: false },
          });
        }
        return undefined;
      }
      } finally {
        settleMasterCommitBarrier(commitBarrierId);
        onSendSettled?.();
      }
    }

    case 'fetchScheduledHistory': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return { messages: [] };
      const res = await fdbClient.apiFetch<{ scheduled?: any[] }>(
        `/api/v1/scheduled?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
      ).catch(() => ({ scheduled: [] }));
      const messages: ApiMessage[] = (res?.scheduled || []).map((sm) => {
        let pay: Record<string, any> = {};
        try { pay = JSON.parse(sm.payload_json || '{}'); } catch { /* ignore */ }
        const isWhenOnline = Boolean(sm.send_when_online || pay.schedule_when_online || pay.send_when_online);
        const num = goMsgIdToTgNum(chat.id, `sched_${sm.id}`, sm.created_at || sm.send_at);
        const syntheticAudit: GoAuditMessage = {
          message_id: `sched_${sm.id}`,
          channel_id: peer.channelId,
          channel_type: peer.channelType,
          from_uid: fdbClient.currentUser?.uid || '',
          msg_type: Number(pay.type || 1),
          payload_json: sm.payload_json || JSON.stringify(pay),
          created_at: sm.created_at || sm.send_at,
        };
        const mapped = mapGoAuditMessageToApiMessage(
          syntheticAudit,
          chat.id,
          fdbClient.currentUser?.uid,
          peer.channelType === 2 ? peer.channelId : undefined,
        );
        if (Number(pay.type) === 5 && pay.poll && typeof pay.poll === 'object') {
          const previewPollId = String(pay.poll.poll_id || `sched_${sm.id}`);
          const previewPoll = mapGoPollToApiPoll({
            poll_id: previewPollId,
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            creator_uid: fdbClient.currentUser?.uid || '',
            ...pay.poll,
            created_at: sm.created_at || sm.send_at,
          }, fdbClient.currentUser?.uid);
          fdbClient.emit({ '@type': 'updateMessagePoll', pollId: previewPollId, pollUpdate: previewPoll });
        }
        const repeatSec = Number(sm.repeat_period_sec ?? pay.repeat_period_sec ?? 0);
        const isSilentSched = Boolean(sm.silent || pay.silent || pay.is_silent);
        return {
          ...mapped,
          id: num,
          chatId: chat.id,
          date: isWhenOnline ? SCHEDULED_WHEN_ONLINE : isoToUnixSec(sm.send_at),
          isScheduled: true,
          isOutgoing: true,
          ...(Number.isFinite(repeatSec) && repeatSec >= 86400 ? { scheduleRepeatPeriod: Math.round(repeatSec) } : {}),
          ...(isSilentSched ? { isSilent: true } : {}),
          senderId: fdbClient.currentUser ? goUserIdToTgId(fdbClient.currentUser.uid) : undefined,
        };
      });
      return { messages };
    }

    case 'rescheduleMessage': {
      if (!fdbFeatureFlags.isAllowed('allow_scheduled_messages')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用定时消息功能', isSlowMode: false } });
        return false;
      }
      const chat: ApiChat = p?.chat;
      const msg: ApiMessage = p?.message;
      const scheduleDate = Number(p?.scheduledAt || p?.scheduleDate || 0);
      const rawRepeat = Number(p?.scheduleRepeatPeriod ?? p?.repeatPeriodSec ?? 0);
      const repeatPeriodSec = Number.isFinite(rawRepeat) && rawRepeat > 0 ? Math.round(rawRepeat) : 0;
      if (repeatPeriodSec > 0) {
        if (!fdbFeatureFlags.isAllowed('allow_repeat_scheduled')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用重复定时消息功能', isSlowMode: false } });
          return false;
        }
        if (!ALLOWED_SCHEDULE_REPEAT_PERIODS.has(repeatPeriodSec)) {
          fdbClient.emit({ '@type': 'error', error: { message: '不支持的重复定时间隔，仅支持每天/每周/每两周/每月/每年', isSlowMode: false } });
          return false;
        }
      }
      const rawId = chat?.id && msg?.id ? tgMsgNumToGoId(chat.id, msg.id) : undefined;
      const schedId = rawId?.replace(/^sched_/, '');
      if (!schedId || scheduleDate <= 0) {
        return false;
      }
      const isWhenOnline = scheduleDate === SCHEDULED_WHEN_ONLINE;
      const sendAtIso = isWhenOnline
        ? new Date(Date.now() + 7 * 24 * 3600 * 1000).toISOString()
        : new Date(scheduleDate * 1000).toISOString();
      try {
        await fdbClient.apiFetch(`/api/v1/scheduled/${encodeURIComponent(schedId)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            send_at: sendAtIso,
            ...(isWhenOnline ? { send_when_online: true } : { send_when_online: false }),
            repeat_period_sec: repeatPeriodSec,
            ...(typeof p?.isSilent === 'boolean' ? { silent: p.isSilent } : {}),
          }),
        });
        if (chat?.id && msg?.id) {
          fdbClient.emit({
            '@type': 'updateScheduledMessage',
            chatId: chat.id,
            id: msg.id,
            message: {
              date: scheduleDate,
              scheduleRepeatPeriod: repeatPeriodSec >= 86400 ? repeatPeriodSec : undefined,
              ...(typeof p?.isSilent === 'boolean' ? { isSilent: p.isSilent } : {}),
            },
          });
        }
        return true;
      } catch (err: any) {
        fdbClient.emit({
          '@type': 'error',
          error: { message: err?.message || '修改定时消息失败', isSlowMode: false },
        });
        return false;
      }
    }

    case 'deleteScheduledMessages': {
      const chat: ApiChat = p?.chat;
      const ids: number[] = p?.messageIds || [];
      for (const id of ids) {
        const rawId = chat?.id ? tgMsgNumToGoId(chat.id, id) : undefined;
        const schedId = rawId?.replace(/^sched_/, '');
        if (schedId) {
          await fdbClient.apiFetch(`/api/v1/scheduled/${encodeURIComponent(schedId)}`, { method: 'DELETE' }).catch(() => undefined);
        }
      }
      if (chat?.id && ids.length) {
        fdbClient.emit({
          '@type': 'deleteScheduledMessages',
          chatId: chat.id,
          ids,
        });
      }
      return true;
    }

    case 'sendScheduledMessages': {
      const chat: ApiChat = p?.chat;
      const ids: number[] = p?.ids || [];
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const newIds: number[] = [];
      const sentScheduledIds: number[] = [];
      if (peer && ids.length) {
        let scheduledList: any[] = [];
        try {
          const res = await fdbClient.apiFetch<{ scheduled?: any[] }>(
            `/api/v1/scheduled?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
          );
          scheduledList = res?.scheduled || [];
        } catch (err: any) {
          fdbClient.showToast(String(err?.message || '').trim() || '获取定时消息失败，请稍后重试');
          return false;
        }
        for (const id of ids) {
          const rawId = tgMsgNumToGoId(chat.id, id);
          const schedId = rawId?.replace(/^sched_/, '');
          const found = scheduledList.find((s) => s.id === schedId);
          if (!found) continue;
          try {
            const pay: any = JSON.parse(found.payload_json || '{}');
            let delivered = false;
            if (Number(pay?.type) === 5 && pay?.poll && typeof pay.poll === 'object') {
              const sp = pay.poll;
              const rawOptions: any[] = Array.isArray(sp.options) ? sp.options : [];
              const mappedOptions = rawOptions
                .map((opt: any) => (typeof opt === 'string' ? opt : String(opt?.text ?? '')))
                .map((t: string) => t.trim())
                .filter(Boolean);

              let closeDateUnix: number | undefined;
              const rawCloseDate = sp.close_date ?? sp.closeDate ?? sp.close_at;
              if (typeof rawCloseDate === 'number' && Number.isFinite(rawCloseDate) && rawCloseDate > 0) {
                closeDateUnix = rawCloseDate > 1e12 ? Math.floor(rawCloseDate / 1000) : Math.floor(rawCloseDate);
              } else if (typeof rawCloseDate === 'string' && rawCloseDate.trim()) {
                const parsedNum = Number(rawCloseDate.trim());
                if (Number.isFinite(parsedNum) && parsedNum > 0) {
                  closeDateUnix = parsedNum > 1e12 ? Math.floor(parsedNum / 1000) : Math.floor(parsedNum);
                } else {
                  const ms = Date.parse(rawCloseDate.trim());
                  if (Number.isFinite(ms) && ms > 0) {
                    closeDateUnix = Math.floor(ms / 1000);
                  }
                }
              }

              let optionMetaJson: string | undefined;
              if (typeof sp.option_meta_json === 'string' && sp.option_meta_json.trim() && sp.option_meta_json.trim() !== '{}') {
                optionMetaJson = sp.option_meta_json.trim();
              } else if (sp.option_meta && typeof sp.option_meta === 'object' && Object.keys(sp.option_meta).length > 0) {
                optionMetaJson = JSON.stringify(sp.option_meta);
              } else {
                const builtMeta: Record<string, any> = {};
                rawOptions.forEach((opt: any, idx: number) => {
                  if (!opt || typeof opt !== 'object') return;
                  const entry: Record<string, any> = {};
                  if (typeof opt.link_url === 'string' && opt.link_url.trim()) entry.link_url = opt.link_url.trim();
                  if (typeof opt.media_json === 'string' && opt.media_json.trim()) entry.media_json = opt.media_json.trim();
                  if (typeof opt.entities_json === 'string' && opt.entities_json.trim()) entry.entities_json = opt.entities_json.trim();
                  if (Object.keys(entry).length > 0) {
                    builtMeta[String(opt.index ?? idx)] = entry;
                  }
                });
                if (Object.keys(builtMeta).length > 0) {
                  optionMetaJson = JSON.stringify(builtMeta);
                }
              }

              const allowMultiple = Boolean(sp.allow_multiple ?? sp.multi_select);
              const isAnonymous = Boolean(sp.is_anonymous ?? sp.anonymous);
              const isQuiz = Boolean(sp.is_quiz ?? sp.quiz);
              const rawClosePeriod = Number(sp.close_period ?? sp.closePeriod ?? 0);
              const closePeriod = Number.isFinite(rawClosePeriod) && rawClosePeriod > 0
                ? Math.round(rawClosePeriod)
                : undefined;
              const rawCorrectAnswers = Array.isArray(sp.correct_answers) ? sp.correct_answers : undefined;
              const rawCorrectOpt = sp.correct_option ?? sp.correctOption;
              const parsedCorrectOpt = (rawCorrectOpt !== undefined && rawCorrectOpt !== null && String(rawCorrectOpt).trim() !== '')
                ? Number(rawCorrectOpt)
                : Number.NaN;
              const hasCorrectOpt = Number.isFinite(parsedCorrectOpt) && parsedCorrectOpt >= 0;
              const replyToId = String(pay.reply_to_id || pay.reply_to_msg_id || '').trim() || undefined;
              const threadId = String(pay.thread_id || pay.topic_id || '').trim() || undefined;
              const isSilent = Boolean(found.silent || pay.silent || pay.is_silent);
              const pollDesc = String(sp.description || pay.description || '').trim();
              const pollSolution = String(sp.solution || '').trim();

              const pollBody: Record<string, any> = {
                channel_id: peer.channelId,
                channel_type: peer.channelType,
                question: String(sp.question || '投票'),
                ...(pollDesc ? { description: pollDesc } : {}),
                options: mappedOptions,
                ...(optionMetaJson ? { option_meta_json: optionMetaJson } : {}),
                allow_multiple: allowMultiple,
                multi_select: allowMultiple,
                is_anonymous: isAnonymous,
                anonymous: isAnonymous,
                ...(isQuiz ? { is_quiz: true } : {}),
                ...(sp.open_answers ? { open_answers: true } : {}),
                ...(sp.shuffle_answers ? { shuffle_answers: true } : {}),
                ...(sp.revoting_disabled ? { revoting_disabled: true } : {}),
                ...(sp.hide_results_until_close ? { hide_results_until_close: true } : {}),
                ...(hasCorrectOpt ? { correct_option: Math.floor(parsedCorrectOpt) } : {}),
                ...(rawCorrectAnswers && rawCorrectAnswers.length > 0 ? { correct_answers: rawCorrectAnswers } : {}),
                ...(pollSolution ? { solution: pollSolution } : {}),
                ...(closePeriod ? { close_period: closePeriod } : {}),
                ...(closeDateUnix ? { close_date: closeDateUnix } : {}),
                ...(replyToId ? { reply_to_id: replyToId } : {}),
                ...(threadId ? { thread_id: threadId } : {}),
                ...(isSilent ? { silent: true } : {}),
              };

              const pollRes = await fdbClient.apiFetch<{
                poll?: any;
                message_id?: string;
                tg_msg_id?: number;
                message?: GoAuditMessage;
              }>('/api/v1/polls', {
                method: 'POST',
                body: JSON.stringify(pollBody),
              });
              if (!pollRes?.poll) {
                throw new Error('立即发送定时投票失败');
              }
              const apiPoll = mapGoPollToApiPoll(pollRes.poll, fdbClient.currentUser?.uid);
              const realGoMsgId = String(
                pollRes.message_id || pollRes.message?.message_id || pollRes.poll.message_id || `poll_${pollRes.poll.poll_id}`,
              );
              const createdAt = pollRes.message?.created_at || pollRes.poll.created_at;
              const pollTgId = Number(pollRes.message?.tg_msg_id || pollRes.tg_msg_id || 0);
              const msgNum = goMsgIdToTgNum(chat.id, realGoMsgId, createdAt, pollTgId > 0 ? pollTgId : undefined);
              const resolvedPollDesc = String(pollRes.poll.description || pollDesc || '').trim();
              const apiMsg: ApiMessage = {
                id: msgNum,
                chatId: chat.id,
                content: {
                  pollId: pollRes.poll.poll_id,
                  ...(resolvedPollDesc ? { text: { text: resolvedPollDesc } } : {}),
                },
                date: isoToUnixSec(createdAt, Math.floor(Date.now() / 1000)),
                isOutgoing: true,
                senderId: fdbClient.currentUser?.uid ? goUserIdToTgId(fdbClient.currentUser.uid) : undefined,
                sendingState: undefined,
                areReactionsPossible: fdbFeatureFlags.isAllowed('allow_reactions') ? true : undefined,
              };
              fdbClient.rememberMessage(chat.id, apiMsg, pollRes.message);
              fdbClient.ensureChatListedInActive(chat.id);
              fdbClient.emit({ '@type': 'updateMessagePoll', pollId: pollRes.poll.poll_id, pollUpdate: apiPoll });
              fdbClient.emit({ '@type': 'newMessage', chatId: chat.id, id: apiMsg.id, message: apiMsg });
              fdbClient.emit({ '@type': 'updateChatLastMessage', id: chat.id, lastMessage: apiMsg });
              newIds.push(apiMsg.id);
              delivered = true;
            } else {
              const sendRes = await fdbClient.apiFetch<{ message?: GoAuditMessage }>('/api/v1/messages/send', {
                method: 'POST',
                body: JSON.stringify({ channel_id: peer.channelId, channel_type: peer.channelType, payload: pay }),
              });
              if (!sendRes?.message) {
                throw new Error('立即发送定时消息失败');
              }
              const apiMsg = mapGoAuditMessageToApiMessage(
                sendRes.message,
                chat.id,
                fdbClient.currentUser?.uid,
                peer.channelType === 2 ? peer.channelId : undefined,
              );
              fdbClient.rememberMessage(chat.id, apiMsg, sendRes.message);
              fdbClient.emit({ '@type': 'newMessage', chatId: chat.id, id: apiMsg.id, message: apiMsg });
              fdbClient.emit({ '@type': 'updateChatLastMessage', id: chat.id, lastMessage: apiMsg });
              newIds.push(apiMsg.id);
              delivered = true;
            }

            if (delivered && schedId) {
              await fdbClient.apiFetch(`/api/v1/scheduled/${encodeURIComponent(schedId)}`, { method: 'DELETE' })
                .catch(() => undefined);
              sentScheduledIds.push(id);
            }
          } catch (err: any) {
            const errMsg = String(err?.message || '').trim() || '立即发送定时消息失败，请稍后重试';
            fdbClient.showToast(errMsg);
          }
        }
        if (sentScheduledIds.length) {
          fdbClient.emit({
            '@type': 'deleteScheduledMessages',
            chatId: chat.id,
            ids: sentScheduledIds,
            ...(newIds.length ? { newIds } : {}),
          });
        }
      }
      return sentScheduledIds.length > 0;
    }

    // --- Cloud Drafts & Chat Preferences (Pin / Archive / Mute / Unread) ---
    case 'saveDraft': {
      if (!fdbFeatureFlags.isAllowed('allow_cloud_drafts')) return false;
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return undefined;
      const text = String(p?.draft?.text?.text || '');
      const replyGoId = p?.draft?.replyInfo?.replyToMsgId
        ? tgMsgNumToGoId(chat.id, Number(p.draft.replyInfo.replyToMsgId))
        : '';
      fdbClient.recordLocalDraftWrite(chat.id, text, replyGoId || '');
      await fdbClient.apiFetch('/api/v1/drafts', {
        method: 'PUT',
        body: JSON.stringify({
          channel_id: peer.channelId,
          channel_type: peer.channelType,
          text,
          reply_to_msg_id: replyGoId || '',
        }),
      }).catch(() => undefined);
      return true;
    }

    case 'clearDraft': {
      if (!fdbFeatureFlags.isAllowed('allow_cloud_drafts')) return false;
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return undefined;
      fdbClient.recordLocalDraftWrite(chat.id, '', '');
      await fdbClient.apiFetch('/api/v1/drafts', {
        method: 'PUT',
        body: JSON.stringify({
          channel_id: peer.channelId,
          channel_type: peer.channelType,
          text: '',
          reply_to_msg_id: '',
        }),
      }).catch(() => undefined);
      return true;
    }

    case 'fetchDrafts':
    case 'loadAllDrafts': {
      if (!fdbFeatureFlags.isAllowed('allow_cloud_drafts')) return [];
      const res = await fdbClient.apiFetch<{ drafts?: any[] }>('/api/v1/drafts').catch(() => ({ drafts: [] }));
      return res?.drafts || [];
    }

    case 'toggleChatPinned': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/prefs', {
          method: 'PUT',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            is_pinned: Boolean(p?.shouldBePinned),
          }),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'toggleChatArchived': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const isArchived = p?.folderId === 1 || Boolean(p?.isArchived);
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/prefs', {
          method: 'PUT',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            is_archived: isArchived,
          }),
        }).catch(() => undefined);
        fdbClient.emit({
          '@type': 'updateChat',
          id: chat.id,
          chat: { folderId: isArchived ? 1 : undefined },
        });
      }
      return true;
    }

    case 'updateChatNotifySettings': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const settings: Partial<ApiPeerNotifySettings> = p?.settings || {};
      const rawMutedUntil = settings.mutedUntil ?? p?.mutedUntil ?? p?.muteUntil;
      const nowSec = Math.floor(Date.now() / 1000);
      const hasExplicitMuteUntil = typeof rawMutedUntil === 'number' && Number.isFinite(rawMutedUntil);
      const hasMuteUpdate = hasExplicitMuteUntil || p?.isSilent !== undefined || settings.hasSound !== undefined;
      if (peer) {
        if (hasMuteUpdate) {
          const isMuted = hasExplicitMuteUntil
            ? rawMutedUntil > nowSec
            : Boolean(p?.isSilent || (settings.hasSound === false));
          const muteUntilPayload = hasExplicitMuteUntil
            ? (rawMutedUntil > nowSec ? Math.floor(rawMutedUntil) : 0)
            : (isMuted ? 2147483647 : 0);
          await fdbClient.apiFetch('/api/v1/channels/prefs', {
            method: 'PUT',
            body: JSON.stringify({
              channel_id: peer.channelId,
              channel_type: peer.channelType,
              is_muted: isMuted,
              mute_until: muteUntilPayload,
            }),
          }).catch(() => undefined);
          fdbClient.emit({
            '@type': 'updateChatNotifySettings',
            chatId: chat.id,
            settings: {
              ...settings,
              mutedUntil: isMuted ? muteUntilPayload : 0,
              hasSound: !isMuted,
            },
          });
        } else {
          fdbClient.emit({
            '@type': 'updateChatNotifySettings',
            chatId: chat.id,
            settings: { ...settings },
          });
        }
      }
      return true;
    }

    case 'toggleDialogUnread': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const hasUnreadMark = Boolean(p?.hasUnreadMark);
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/prefs', {
          method: 'PUT',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            marked_unread: hasUnreadMark,
          }),
        }).catch(() => undefined);
        fdbClient.emit({
          '@type': 'updateThreadReadState',
          chatId: chat.id,
          threadId: MAIN_THREAD_ID,
          readState: { hasUnreadMark },
        });
      }
      return true;
    }

    case 'editMessage': {
      if (!fdbFeatureFlags.isAllowed('allow_message_edit')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止编辑消息', isSlowMode: false } });
        return undefined;
      }
      const chat: ApiChat = p?.chat;
      const msg: ApiMessage = p?.message;
      const newText = String(p?.text || '');
      const nextEntities = Array.isArray(p?.entities) && p.entities.length > 0 ? p.entities : undefined;
      const serverEntities = apiEntitiesToServerEntities(nextEntities);
      const attachment = p?.attachment;
      if (!chat?.id || !msg?.id) return undefined;
      const peer = resolveGoPeer(chat.id);
      const goMsgId = tgMsgNumToGoId(chat.id, msg.id);
      if (!peer || !goMsgId) return undefined;

      const isScheduled = Boolean(msg.isScheduled || goMsgId.startsWith('sched_'));
      const scheduledId = isScheduled ? goMsgId.replace(/^sched_/, '') : undefined;

      const editBody: Record<string, any> = {
        message_id: goMsgId,
        channel_id: peer.channelId,
        channel_type: peer.channelType,
        new_text: newText,
        entities: serverEntities,
        ...(scheduledId ? { scheduled_id: scheduledId } : {}),
      };

      let replacementMediaContent: Partial<ApiMessage['content']> | undefined;
      let hasUploadedReplacement = false;
      let replacementMsgType = 1;
      let replacementWidth = 0;
      let replacementHeight = 0;
      if (attachment) {
        const blobUrl: string = attachment.blobUrl || attachment.compressedBlobUrl || '';
        const blob = blobUrl ? await fetchBlobFromUrl(blobUrl) : undefined;
        if (!blob || blob.size === 0) {
          fdbClient.emit({ '@type': 'error', error: { message: '替换媒体内容为空或无法读取', isSlowMode: false } });
          return undefined;
        }
        const rawMime = (attachment.mimeType || blob.type || 'application/octet-stream').toLowerCase();
        const rawName = (attachment.filename || '').toLowerCase();
        const isGifFile = rawMime === 'image/gif' || /\.gif$/i.test(rawName) || Boolean(attachment.shouldSendAsGif);
        const isGif = !attachment.shouldSendAsFile && isGifFile;
        const isRawImageMime = rawMime.startsWith('image/') && !isGifFile;
        const isRawVideoMime = rawMime.startsWith('video/') && !isGifFile;
        const isImage = !attachment.shouldSendAsFile && !isGif && isRawImageMime;
        const isVideo = !attachment.shouldSendAsFile && !isGif && isRawVideoMime;
        const isAudio = !isImage && !isVideo && !isGif && (rawMime.startsWith('audio/') || /\.(mp3|m4a|flac|wav|aac|opus|ogg)$/i.test(rawName));

        if (isGifFile && !fdbFeatureFlags.isAllowed('allow_stickers_and_gif')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止发送贴纸与动图', isSlowMode: false } });
          return undefined;
        }
        if ((isImage || (attachment.shouldSendAsFile && isRawImageMime)) && !fdbFeatureFlags.isAllowed('allow_send_image')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止发送图片', isSlowMode: false } });
          return undefined;
        }
        if (attachment.shouldSendAsFile && isRawImageMime && !fdbFeatureFlags.isAllowed('allow_send_original_image')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止以原图文件形式发送图片', isSlowMode: false } });
          return undefined;
        }
        if ((isVideo || (attachment.shouldSendAsFile && isRawVideoMime)) && !fdbFeatureFlags.isAllowed('allow_send_video')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止发送视频', isSlowMode: false } });
          return undefined;
        }
        if (!isImage && !isVideo && !isGif && !fdbFeatureFlags.isAllowed('allow_send_file')) {
          fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止发送文件', isSlowMode: false } });
          return undefined;
        }

        const uploadKind = isGif ? 'gif' : isImage ? 'image' : isVideo ? 'video' : 'file';
        const fname = attachment.filename || (isGif ? 'animation.gif' : isImage ? 'photo.jpg' : isVideo ? 'video.mp4' : 'file.bin');
        const uploaded = await fdbClient.uploadFile(
          blob,
          fname,
          uploadKind,
          0,
          undefined,
          (pct) => {
            if (typeof onProgress === 'function') {
              onProgress(Math.max(0, Math.min(1, pct)), getMessageKey(msg));
            }
          },
          onProgress?.abortController?.signal,
        );
        const dims = isImage
          ? (attachment.quick
            || (uploaded.width && uploaded.height ? { width: uploaded.width, height: uploaded.height } : undefined)
            || await getImageDimensions(blob).catch(() => ({ width: 1280, height: 960 })))
          : (attachment.quick || { width: 640, height: 360 });
        replacementWidth = uploaded.width || dims.width || (isImage ? 1280 : 640);
        replacementHeight = uploaded.height || dims.height || (isImage ? 960 : 360);
        replacementMsgType = isImage ? 2 : (isVideo || isGif) ? 9 : 3;

        editBody.file_id = uploaded.file_id;
        editBody.url = uploaded.url;
        editBody.mime_type = uploaded.mime_type || attachment.mimeType || blob.type || 'application/octet-stream';
        editBody.file_name = uploaded.file_name || fname;
        editBody.size_bytes = uploaded.size_bytes || blob.size;
        editBody.width = replacementWidth;
        editBody.height = replacementHeight;
        editBody.msg_type = replacementMsgType;
        if (isGif) {
          editBody.kind = 'gif';
          editBody.is_gif = true;
          editBody.is_animated = true;
          editBody.no_sound = true;
        } else if (isAudio) {
          editBody.kind = 'audio';
        }
        if (uploaded.thumb_url) editBody.thumb_url = uploaded.thumb_url;
        if (uploaded.preview_url) editBody.preview_url = uploaded.preview_url;
        if (uploaded.display_url) editBody.display_url = uploaded.display_url;
        if (uploaded.poster_url) editBody.poster_url = uploaded.poster_url;
        if (uploaded.thumb_data_uri) editBody.thumb_data_uri = uploaded.thumb_data_uri;
        if (attachment.shouldSendAsSpoiler) editBody.has_spoiler = true;
        hasUploadedReplacement = true;
      }

      try {
        await fdbClient.apiFetch('/api/v1/messages/edit', {
          method: 'POST',
          body: JSON.stringify(editBody),
        });
      } catch (err) {
        if (scheduledId && err instanceof FdbApiError && err.status === 404) {
          await fdbClient.apiFetch(`/api/v1/scheduled/${encodeURIComponent(scheduledId)}`, {
            method: 'PATCH',
            body: JSON.stringify({
              send_at: new Date((msg.date || Math.floor(Date.now() / 1000)) * 1000).toISOString(),
              payload: {
                text: newText,
                entities: serverEntities,
                ...(editBody.file_id ? {
                  type: editBody.msg_type,
                  file_id: editBody.file_id,
                  url: editBody.url,
                  mime_type: editBody.mime_type,
                  file_name: editBody.file_name,
                  size_bytes: editBody.size_bytes,
                  width: editBody.width,
                  height: editBody.height,
                  ...(editBody.kind ? { kind: editBody.kind } : {}),
                  ...(editBody.is_gif ? { is_gif: true, is_animated: true, no_sound: true } : {}),
                } : {}),
              },
            }),
          });
        } else {
          throw err;
        }
      }

      // Map replacement media ONLY AFTER the server edit succeeds, using the real `goMsgId`
      // and a cache-busting `media_cache_key` so `idMap` reverse lookups are never corrupted!
      if (hasUploadedReplacement) {
        const mediaCacheKey = editBody.file_id
          ? `${goMsgId}_${String(editBody.file_id).replace(/[^a-zA-Z0-9_-]/g, '')}`
          : `${goMsgId}_e${Date.now()}`;
        const syntheticAudit: GoAuditMessage = {
          message_id: goMsgId,
          tg_msg_id: msg.id,
          channel_id: peer.channelId,
          channel_type: peer.channelType,
          from_uid: fdbClient.currentUser?.uid || '',
          msg_type: replacementMsgType,
          payload_json: JSON.stringify({
            type: replacementMsgType,
            media_cache_key: mediaCacheKey,
            text: newText,
            entities: serverEntities,
            file_id: editBody.file_id,
            url: editBody.url,
            mime_type: editBody.mime_type,
            file_name: editBody.file_name,
            size_bytes: editBody.size_bytes,
            width: replacementWidth,
            height: replacementHeight,
            kind: editBody.kind,
            is_gif: editBody.is_gif,
            is_animated: editBody.is_animated,
            no_sound: editBody.no_sound,
            thumb_url: editBody.thumb_url,
            preview_url: editBody.preview_url,
            display_url: editBody.display_url,
            poster_url: editBody.poster_url,
            thumb_data_uri: editBody.thumb_data_uri,
            has_spoiler: editBody.has_spoiler,
          }),
          is_edited: true,
        };
        const mappedReplacement = mapGoAuditMessageToApiMessage(
          syntheticAudit,
          chat.id,
          fdbClient.currentUser?.uid,
          peer.channelType === 2 ? peer.channelId : undefined,
        );
        goMsgIdToTgNum(chat.id, goMsgId, undefined, msg.id);
        replacementMediaContent = mappedReplacement.content;
      }

      const cached = fdbClient.messagesByChatTgId.get(chat.id)?.get(msg.id);
      const baseContent = replacementMediaContent
        ? { ...replacementMediaContent }
        : { ...(cached?.content || msg.content || {}) };
      const updatedContent: ApiMessage['content'] = {
        ...baseContent,
        ...(newText || !replacementMediaContent
          ? { text: nextEntities ? { text: newText, entities: nextEntities } : { text: newText } }
          : { text: undefined }),
      };
      if (cached) {
        cached.content = updatedContent;
        cached.isEdited = true;
      }
      if (isScheduled) {
        fdbClient.emit({
          '@type': 'updateScheduledMessage',
          chatId: chat.id,
          id: msg.id,
          message: { content: updatedContent, isEdited: true },
        });
      } else {
        fdbClient.emit({
          '@type': 'updateMessage',
          chatId: chat.id,
          id: msg.id,
          message: { content: updatedContent, isEdited: true },
        });
      }
      return undefined;
    }

    case 'deleteMessages': {
      if (!fdbFeatureFlags.isAllowed('allow_message_recall')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止撤回或删除消息', isSlowMode: false } });
        return undefined;
      }
      const chat: ApiChat = p?.chat;
      const messageIds: number[] = p?.messageIds || [];
      if (!chat?.id || !messageIds.length) return undefined;
      const peer = resolveGoPeer(chat.id);
      if (!peer) return undefined;

      const hideMemberRevoke = fdbFeatureFlags.shouldHideMemberRevoke();
      const shouldRevoke = Boolean(p?.shouldDeleteForAll) && !hideMemberRevoke;

      // Under hide_member_revoke, non-admin group deletion is blocked
      if (hideMemberRevoke && peer.channelType === 2 && !chat.isOwner && !chat.adminRights?.deleteMessages) {
        fdbClient.emit({ '@type': 'error', error: { message: '当前防撤回策略不允许普通成员在群聊撤回消息', isSlowMode: false } });
        return undefined;
      }

      for (const mid of messageIds) {
        const cachedMsg = fdbClient.messagesByChatTgId.get(chat.id)?.get(mid);
        if (cachedMsg?.content?.action?.type === 'screenshotTaken' && !fdbFeatureFlags.isCurrentUserAdmin()) {
          if (messageIds.length === 1) {
            fdbClient.showToast('截屏提醒记录不可删除');
          }
          continue;
        }
        const goMsgId = tgMsgNumToGoId(chat.id, mid);
        if (!goMsgId) {
          fdbClient.messagesByChatTgId.get(chat.id)?.delete(mid);
          fdbClient.emit({ '@type': 'deleteMessages', chatId: chat.id, ids: [mid] });
          continue;
        }
        if (!shouldRevoke && peer.channelType === 1) {
          // Local delete only for DM (does not revoke for the peer)
          try {
            await fdbClient.apiFetch('/api/v1/messages/recall', {
              method: 'POST',
              body: JSON.stringify({
                message_id: goMsgId,
                channel_id: peer.channelId,
                channel_type: peer.channelType,
                revoke: false,
                local_only: true,
              }),
            });
            fdbClient.messagesByChatTgId.get(chat.id)?.delete(mid);
            fdbClient.emit({ '@type': 'deleteMessages', chatId: chat.id, ids: [mid] });
          } catch (err: any) {
            if (err instanceof FdbApiError && err.status === 403) {
              if (messageIds.length === 1) {
                fdbClient.showToast(err.message || '该消息不可删除');
              }
            } else {
              fdbClient.messagesByChatTgId.get(chat.id)?.delete(mid);
              fdbClient.emit({ '@type': 'deleteMessages', chatId: chat.id, ids: [mid] });
            }
          }
          continue;
        }
        const res = await fdbClient.apiFetch<{
          status?: string;
          anti_recall_policy?: string;
          anti_recall_mode?: string;
          hard_delete?: boolean;
          local_deleted?: boolean;
        }>('/api/v1/messages/recall', {
          method: 'POST',
          body: JSON.stringify({
            message_id: goMsgId,
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            revoke: shouldRevoke,
          }),
        }).catch(() => undefined);
        if (res) {
          if (res.anti_recall_mode) {
            fdbFeatureFlags.applyServerSettings({ anti_recall_mode: res.anti_recall_mode });
          }
          if (
            res.status === 'deleted_local'
            || res.hard_delete
            || res.local_deleted
            || res.anti_recall_mode === 'allow_normal'
            || res.anti_recall_mode === 'hide_member_revoke'
            || res.anti_recall_policy === 'disabled'
          ) {
            fdbClient.messagesByChatTgId.get(chat.id)?.delete(mid);
            fdbClient.emit({ '@type': 'deleteMessages', chatId: chat.id, ids: [mid] });
          } else {
            fdbClient.applyLocalRecall(chat.id, mid, res.anti_recall_policy);
          }
        }
      }
      return undefined;
    }

    case 'markMessagesRead': {
      const chat: ApiChat = p?.chat;
      const messageIds: number[] = Array.isArray(p?.messageIds)
        ? p.messageIds
          .map((id: unknown) => Number(id))
          .filter((id: number) => Number.isFinite(id) && id > 0)
        : [];
      if (!chat?.id || !messageIds.length) return undefined;
      const cachedMap = fdbClient.messagesByChatTgId.get(chat.id);
      const globalChatMsgs = (() => {
        try {
          return getGlobal()?.messages?.byChatId?.[chat.id]?.byId;
        } catch {
          return undefined;
        }
      })();

      const idsToUpdate: number[] = [];
      const readContentsPromises: Array<Promise<unknown>> = [];
      for (const mid of messageIds) {
        const cached = cachedMap?.get(mid) || globalChatMsgs?.[mid];
        if (cached?.isOutgoing && cached?.content?.ttlSeconds) {
          continue;
        }
        idsToUpdate.push(mid);
        const goMsgId = tgMsgNumToGoId(chat.id, mid);
        if (goMsgId) {
          readContentsPromises.push(
            fdbClient.apiFetch(`/api/v1/messages/${encodeURIComponent(goMsgId)}/read-contents`, {
              method: 'POST',
            }).catch(() => undefined),
          );
        }
      }

      if (readContentsPromises.length > 0) {
        await Promise.allSettled(readContentsPromises);
      }

      if (!idsToUpdate.length) return undefined;

      if (cachedMap) {
        for (const mid of idsToUpdate) {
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
              isMediaUnread: false,
              hasUnreadMention: false,
            });
          }
        }
      }
      // Mark only the played/opened message contents as read without zeroing chat unreadCount or advancing read cursor
      fdbClient.emit({
        '@type': 'updateChannelMessages',
        channelId: chat.id,
        ids: idsToUpdate,
        messageUpdate: {
          hasUnreadMention: false,
          isMediaUnread: false,
        },
      });
      return undefined;
    }

    case 'markMessageListRead': {
      const chat: ApiChat = p?.chat;
      if (!chat?.id) return undefined;
      let maxId = Number(p?.maxId || (Array.isArray(p?.messageIds) && p.messageIds.length ? Math.max(...p.messageIds) : 0));
      if (!maxId) {
        const cachedMap = fdbClient.messagesByChatTgId.get(chat.id);
        if (cachedMap && cachedMap.size > 0) {
          for (const id of cachedMap.keys()) {
            if (id > maxId) maxId = id;
          }
        }
      }
      const peer = resolveGoPeer(chat.id);
      const goMsgId = maxId ? (tgMsgNumToGoId(chat.id, maxId) || '') : '';
      // Optimistically clear local unread badge immediately
      fdbClient.emit({
        '@type': 'updateThreadReadState',
        chatId: chat.id,
        threadId: MAIN_THREAD_ID,
        readState: {
          unreadCount: 0,
          hasUnreadMark: false,
          ...(maxId ? { lastReadInboxMessageId: maxId } : {}),
        },
      });
      // Unified allow_read_receipts semantic: suppress outgoing read-receipt network call when disabled
      if (peer && fdbFeatureFlags.isAllowed('allow_read_receipts')) {
        void fdbClient.apiFetch('/api/v1/messages/read', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            last_msg_id: goMsgId,
            last_read_message_id: goMsgId,
          }),
        }).catch(() => undefined);
      }
      return undefined;
    }

    case 'fetchSeenBy': {
      if (!fdbFeatureFlags.isAllowed('allow_read_receipts')) return undefined;
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const goMsgId = chat?.id && messageId ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!goMsgId) return undefined;
      const res = await fdbClient.apiFetch<{ seen_by?: GoMessageSeenBy[] }>(
        `/api/v1/messages/${encodeURIComponent(goMsgId)}/seen-by`,
      ).catch(() => ({ seen_by: [] }));
      const out: Record<string, number> = {};
      for (const s of res?.seen_by || []) {
        const tgUid = goUserIdToTgId(s.uid);
        out[tgUid] = isoToUnixSec(s.read_at);
      }
      return out;
    }

    case 'fetchOutboxReadDate': {
      if (!fdbFeatureFlags.isAllowed('allow_read_receipts')) return undefined;
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const goMsgId = chat?.id && messageId ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!goMsgId) return undefined;
      const res = await fdbClient.apiFetch<{ seen_by?: GoMessageSeenBy[] }>(
        `/api/v1/messages/${encodeURIComponent(goMsgId)}/seen-by`,
      ).catch(() => ({ seen_by: [] }));
      const first = res?.seen_by?.[0];
      return first ? { date: isoToUnixSec(first.read_at) } : undefined;
    }

    case 'findFirstMessageIdAfterDate': {
      const chat: ApiChat = p?.chat;
      const timestamp = Number(p?.timestamp || 0);
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer || !timestamp) return undefined;
      const res = await fdbClient.apiFetch<{ message?: GoAuditMessage }>(
        `/api/v1/messages/by-date?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}&after_ts=${timestamp}`,
      ).catch(() => ({ message: undefined }));
      if (!res?.message) return undefined;
      const apiMsg = mapGoAuditMessageToApiMessage(res.message, chat.id, fdbClient.currentUser?.uid, peer.channelType === 2 ? peer.channelId : undefined);
      fdbClient.rememberMessage(chat.id, apiMsg, res.message);
      return apiMsg.id;
    }

    case 'pinMessage': {
      if (!fdbFeatureFlags.isAllowed('allow_pin_messages')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止置顶或取消置顶消息', isSlowMode: false } });
        return false;
      }
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const isUnpin = Boolean(p?.isUnpin);
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const goMsgId = chat?.id ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (peer && goMsgId) {
        if (isUnpin) {
          await fdbClient.apiFetch(`/api/v1/channels/pins/${encodeURIComponent(goMsgId)}?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`, {
            method: 'DELETE',
          });
        } else {
          const cached = fdbClient.messagesByChatTgId.get(chat.id)?.get(messageId);
          await fdbClient.apiFetch('/api/v1/channels/pins', {
            method: 'POST',
            body: JSON.stringify({
              channel_id: peer.channelId,
              channel_type: peer.channelType,
              message_id: goMsgId,
              preview_text: cached?.content?.text?.text || '[媒体消息]',
            }),
          });
        }
        fdbClient.emit({
          '@type': 'updateMessage',
          chatId: chat.id,
          id: messageId,
          message: { isPinned: !isUnpin },
        });
      }
      return true;
    }

    case 'unpinAllMessages': {
      if (!fdbFeatureFlags.isAllowed('allow_pin_messages')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止置顶或取消置顶消息', isSlowMode: false } });
        return false;
      }
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (peer) {
        await fdbClient.apiFetch(
          `/api/v1/channels/pins?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
          { method: 'DELETE' },
        ).catch(() => undefined);
      }
      return true;
    }

    case 'fetchPinnedMessages': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return { messages: [], users: [], chats: [] };
      const res = await fdbClient.apiFetch<{ pins?: GoPinnedMessage[] }>(
        `/api/v1/channels/pins?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
      ).catch(() => ({ pins: [] }));
      const chatMap = fdbClient.messagesByChatTgId.get(chat.id);
      const groupId = peer.channelType === 2 ? peer.channelId : undefined;
      const messages = (res?.pins || [])
        .map((pin) => {
          const rawSrvTgId = Number(pin.tg_msg_id || pin.message?.tg_msg_id || 0);
          const srvTgId = Number.isSafeInteger(rawSrvTgId) && rawSrvTgId > 0 ? rawSrvTgId : undefined;
          const num = goMsgIdToTgNum(chat.id, pin.message_id, pin.created_at || pin.pinned_at, srvTgId);
          const cached = chatMap?.get(num);
          if (cached) {
            cached.isPinned = true;
            return cached;
          }
          // Hydrate uncached pinned message from pin payload so pinned header & list always work before scrolling history
          const auditMsg: GoAuditMessage = pin.message || {
            message_id: pin.message_id,
            tg_msg_id: srvTgId,
            channel_id: pin.channel_id || peer.channelId,
            channel_type: pin.channel_type || peer.channelType,
            from_uid: pin.from_uid || pin.pinned_by || '',
            msg_type: pin.msg_type || 1,
            payload_json: pin.payload_json || JSON.stringify({ type: 1, text: pin.preview_text || '[置顶消息]' }),
            created_at: pin.created_at || pin.pinned_at,
          };
          const hydrated = mapGoAuditMessageToApiMessage(auditMsg, chat.id, fdbClient.currentUser?.uid, groupId);
          hydrated.isPinned = true;
          fdbClient.rememberMessage(chat.id, hydrated, auditMsg);
          return hydrated;
        })
        .filter(Boolean) as ApiMessage[];
      return { messages, users: [], chats: [] };
    }

    case 'sendMessageAction': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (peer && fdbFeatureFlags.isAllowed('allow_typing_indicator')) {
        const actionType = p?.action?.type || 'typing';
        void fdbClient.apiFetch('/api/v1/presence/typing', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            action: actionType,
          }),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'forwardMessagesLocal': {
      return [];
    }

    case 'forwardMessages':
    case 'forwardApiMessages': {
      if (masterCommitBarrierEpoch !== barrierEpoch) {
        return undefined;
      }
      if (!fdbFeatureFlags.isAllowed('allow_forward_messages') || fdbFeatureFlags.isAllowed('global_protect_content')) {
        fdbClient.showToast('管理员已禁止转发消息');
        return false;
      }
      const fromChat: ApiChat | undefined = p?.fromChat;
      const toChat: ApiChat = p?.toChat;
      const msgs: ApiMessage[] = p?.messages || [];
      const toPeer = toChat?.id ? resolveGoPeer(toChat.id) : undefined;
      const fromChatId = fromChat?.id || msgs[0]?.chatId;
      const fromPeer = fromChatId ? resolveGoPeer(fromChatId) : undefined;
      if (!toPeer || !msgs.length) return undefined;
      const goMsgIds = msgs
        .map((m) => tgMsgNumToGoId(fromChatId || m.chatId, m.id))
        .filter(Boolean) as string[];
      if (goMsgIds.length === 0) {
        fdbClient.showToast('该消息暂不支持转发');
        return false;
      }
      try {
        await fdbClient.apiFetch('/api/v1/messages/forward', {
          method: 'POST',
          body: JSON.stringify({
            message_ids: goMsgIds,
            from_channel_id: fromPeer?.channelId || '',
            from_channel_type: fromPeer?.channelType || 1,
            target_channel_id: toPeer.channelId,
            target_channel_type: toPeer.channelType,
            hide_sender: Boolean(p?.withoutAuthor),
          }),
        });
        if (masterCommitBarrierEpoch !== barrierEpoch) {
          return undefined;
        }
        fdbClient.ensureChatListedInActive(toChat.id);
        return true;
      } catch (err: any) {
        if (masterCommitBarrierEpoch !== barrierEpoch) {
          return undefined;
        }
        const errCode = err instanceof FdbApiError ? err.code : String(err?.code || '');
        const isRestricted = errCode === 'CHAT_FORWARDS_RESTRICTED'
          || String(err?.message || '').includes('CHAT_FORWARDS_RESTRICTED')
          || String(err?.message || '').includes('禁止转发');
        const message = isRestricted
          ? '对方已开启禁止转发'
          : (errCode === 'USER_MUTED'
            ? (err?.message || '您已被禁言，暂时无法转发消息')
            : (errCode === 'ACCOUNT_FROZEN'
              ? '账号已冻结，请联系客服解冻'
              : (err?.message || '转发失败')));
        fdbClient.showToast(message);
        return false;
      }
    }

    case 'searchMessagesInChat': {
      const chat: ApiChat = p?.chat;
      const query = String(p?.query || '').trim().toLowerCase();
      const chatMap = chat?.id ? fdbClient.messagesByChatTgId.get(chat.id) : undefined;
      const all = chatMap ? Array.from(chatMap.values()) : [];
      const matched = query
        ? all.filter((m) => (m.content?.text?.text || '').toLowerCase().includes(query))
        : all;
      return {
        messages: matched,
        topics: [],
        userStatusesById: {},
        totalCount: matched.length,
      };
    }

    case 'searchMessagesGlobal': {
      if (!fdbFeatureFlags.isAllowed('allow_global_search')) {
        return { messages: [], topics: [], userStatusesById: {}, totalCount: 0 };
      }
      const query = String(p?.query || '').trim().toLowerCase();
      const matched: ApiMessage[] = [];
      if (query) {
        fdbClient.messagesByChatTgId.forEach((chatMap) => {
          chatMap.forEach((m) => {
            if ((m.content?.text?.text || '').toLowerCase().includes(query)) {
              matched.push(m);
            }
          });
        });
      }
      return {
        messages: matched,
        topics: [],
        userStatusesById: {},
        totalCount: matched.length,
      };
    }

    case 'fetchWebPage': {
      if (!fdbFeatureFlags.isAllowed('allow_link_preview')) return undefined;
      const url = String(p?.url || '');
      if (!url) return undefined;
      const res = await fdbClient.apiFetch<{ preview?: GoLinkPreview }>(
        `/api/v1/links/preview?url=${encodeURIComponent(url)}`,
      ).catch(() => undefined);
      if (!res?.preview) return undefined;
      const wp: ApiWebPageFull = mapGoLinkPreviewToWebPage(res.preview, url);
      return wp;
    }

    case 'fetchDefaultHistoryTtl': {
      return { period: defaultHistoryTtlSec };
    }

    case 'setHistoryTtl':
    case 'setChatTtl':
    case 'setDefaultHistoryTtl': {
      if (!fdbFeatureFlags.isAllowed('allow_auto_delete')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用自动删除消息设置', isSlowMode: false } });
        return false;
      }
      const period = Math.max(0, Math.floor(Number(p?.period || 0)));
      if (fnName === 'setDefaultHistoryTtl') {
        defaultHistoryTtlSec = period;
      }
      const targetChatId = String(p?.peer?.id || p?.chat?.id || '').trim();
      const peer = targetChatId ? resolveGoPeer(targetChatId) : undefined;
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/auto-delete', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            auto_delete_ttl_sec: period,
          }),
        }).catch(() => undefined);
        fdbClient.emit({
          '@type': 'updateChat',
          id: targetChatId,
          chat: { ttlPeriod: period },
        });
        fdbClient.emit({
          '@type': 'updatePeerHistoryTtl',
          id: targetChatId,
          ttlPeriod: period || undefined,
        });
      }
      return true;
    }

    // --- Media Download, Rich Media Upload & Custom Wallpapers ---
    case 'uploadRichMedia': {
      const attachment: ApiAttachment | undefined = p?.attachment;
      const rawFile: Blob | undefined = (p?.file instanceof Blob)
        ? p.file
        : ((attachment as any)?.file instanceof Blob ? (attachment as any).file : undefined);
      let blob: Blob | undefined = rawFile;
      if (!blob && attachment?.blobUrl) {
        try {
          const resp = await fetch(attachment.blobUrl);
          if (resp.ok) {
            blob = await resp.blob();
          }
        } catch {
          blob = undefined;
        }
      }
      if (!blob || !attachment) return undefined;
      const mimeType = String(attachment.mimeType || blob.type || 'application/octet-stream').toLowerCase();
      const fileName = String(attachment.filename || 'media');
      const isPhoto = !attachment.shouldSendAsFile && mimeType.startsWith('image/') && !mimeType.includes('gif');
      const isVideo = !attachment.shouldSendAsFile && mimeType.startsWith('video/');
      const isAudio = !attachment.shouldSendAsFile && mimeType.startsWith('audio/');
      if (isPhoto && !fdbFeatureFlags.isAllowed('allow_send_image')) return undefined;
      if (isVideo && !fdbFeatureFlags.isAllowed('allow_send_video')) return undefined;
      if (!isPhoto && !isVideo && !fdbFeatureFlags.isAllowed('allow_send_file')) return undefined;

      const uploadKind = isPhoto ? 'image' : (isVideo ? 'video' : (isAudio ? 'audio' : 'file'));
      const uploaded = await fdbClient.uploadFile(blob, fileName, uploadKind, 0, undefined, (fraction) => {
        onProgress?.(fraction);
      });
      if (onProgress?.isCanceled) return undefined;
      const mediaId = String(uploaded.file_id || `rich_${Date.now()}`);
      const resolvedUrl = resolveMediaUrl(uploaded.url);
      const effectiveMime = uploaded.mime_type || mimeType;
      const effectiveSize = Number(uploaded.size_bytes || attachment.size || blob.size || 0);

      if (isPhoto) {
        const w = Number(attachment.quick?.width || 1280);
        const h = Number(attachment.quick?.height || 720);
        registerMediaUrl(`photo${mediaId}`, resolvedUrl, effectiveMime);
        const photo: ApiPhoto = {
          mediaType: 'photo',
          id: mediaId,
          date: Math.floor(Date.now() / 1000),
          sizes: [
            { type: 'm', width: Math.min(320, w), height: Math.min(320, h) },
            { type: 'x', width: w, height: h },
          ],
        };
        return photo;
      }

      registerMediaUrl(`document${mediaId}`, resolvedUrl, effectiveMime);
      if (isVideo) {
        const video: ApiVideo = {
          mediaType: 'video',
          id: mediaId,
          mimeType: effectiveMime,
          duration: Number(attachment.quick?.duration || 0),
          fileName: uploaded.file_name || fileName,
          width: Number(attachment.quick?.width || 1280),
          height: Number(attachment.quick?.height || 720),
          size: effectiveSize,
          supportsStreaming: true,
        };
        return video;
      }

      if (isAudio) {
        const audio: ApiAudio = {
          mediaType: 'audio',
          id: mediaId,
          size: effectiveSize,
          mimeType: effectiveMime,
          fileName: uploaded.file_name || fileName,
          duration: Number(attachment.audio?.duration || attachment.quick?.duration || 0),
          title: attachment.audio?.title,
          performer: attachment.audio?.performer,
        };
        return audio;
      }

      const doc: ApiDocument = {
        mediaType: 'document',
        id: mediaId,
        fileName: uploaded.file_name || fileName,
        size: effectiveSize,
        mimeType: effectiveMime,
      };
      return doc;
    }

    case 'uploadWallpaper': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_themes')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用聊天主题与背景设置', isSlowMode: false } });
        return undefined;
      }
      const file: File | Blob | undefined = p?.file || p;
      if (file instanceof Blob) {
        const uploaded = await fdbClient.uploadFile(file, 'wallpaper.jpg', 'image');
        const slug = `wp_${uploaded.file_id}`;
        const resolved = resolveMediaUrl(uploaded.url);
        registerMediaUrl(`document${slug}`, resolved, uploaded.mime_type || 'image/jpeg');
        const wp = {
          slug,
          document: {
            mediaType: 'document',
            id: slug,
            fileName: uploaded.file_name || 'wallpaper.jpg',
            size: uploaded.size_bytes || file.size,
            mimeType: uploaded.mime_type || 'image/jpeg',
          },
        };
        uploadedWallpapers.unshift(wp);
        return { wallpaper: wp };
      }
      return undefined;
    }

    case 'downloadMedia': {
      const rawUrl = String(p?.url || '');
      const url = normalizeDownloadMediaUrl(rawUrl);
      const mediaFormat: ApiMediaFormat = p?.mediaFormat ?? ApiMediaFormat.BlobUrl;
      if (!url) return undefined;

      const inlineSvg = getInlineMiniAppSvg(url);
      if (inlineSvg) {
        if (mediaFormat === ApiMediaFormat.Text) {
          return {
            dataBlob: inlineSvg,
            mimeType: 'image/svg+xml',
            fullSize: inlineSvg.length,
          };
        }
        return {
          dataBlob: new Blob([inlineSvg], { type: 'image/svg+xml' }),
          mimeType: 'image/svg+xml',
          fullSize: inlineSvg.length,
        };
      }

      if (url.startsWith('staticMap:')) {
        const queryPart = url.includes('?') ? url.slice(url.indexOf('?') + 1) : '';
        const params = new URLSearchParams(queryPart);
        const parsedLat = Number(params.get('lat'));
        const parsedLng = Number(params.get('long') ?? params.get('lng'));
        const parsedW = Number(params.get('w'));
        const parsedH = Number(params.get('h'));
        const lat = Number.isFinite(parsedLat) ? Math.max(-90, Math.min(90, parsedLat)) : 0;
        const lng = Number.isFinite(parsedLng) ? Math.max(-180, Math.min(180, parsedLng)) : 0;
        const w = Math.max(64, Math.min(2048, Math.round(Number.isFinite(parsedW) && parsedW > 0 ? parsedW : 480)));
        const h = Math.max(64, Math.min(2048, Math.round(Number.isFinite(parsedH) && parsedH > 0 ? parsedH : 360)));
        const coordText = `${lat.toFixed(4)}, ${lng.toFixed(4)}`;
        const svg = [
          `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}" viewBox="0 0 ${w} ${h}">`,
          '<defs><linearGradient id="bg" x1="0" y1="0" x2="1" y2="1">',
          '<stop offset="0%" stop-color="#E6F2EC"/><stop offset="55%" stop-color="#EEF5FA"/><stop offset="100%" stop-color="#E4EEF7"/>',
          '</linearGradient></defs>',
          `<rect width="${w}" height="${h}" fill="url(#bg)"/>`,
          `<g stroke="#CFE0EC" stroke-width="1" opacity="0.8">`,
          `<line x1="0" y1="${Math.round(h * 0.25)}" x2="${w}" y2="${Math.round(h * 0.25)}"/>`,
          `<line x1="0" y1="${Math.round(h * 0.5)}" x2="${w}" y2="${Math.round(h * 0.5)}"/>`,
          `<line x1="0" y1="${Math.round(h * 0.75)}" x2="${w}" y2="${Math.round(h * 0.75)}"/>`,
          `<line x1="${Math.round(w * 0.25)}" y1="0" x2="${Math.round(w * 0.25)}" y2="${h}"/>`,
          `<line x1="${Math.round(w * 0.5)}" y1="0" x2="${Math.round(w * 0.5)}" y2="${h}"/>`,
          `<line x1="${Math.round(w * 0.75)}" y1="0" x2="${Math.round(w * 0.75)}" y2="${h}"/>`,
          '</g>',
          `<path d="M 0 ${Math.round(h * 0.65)} Q ${Math.round(w * 0.35)} ${Math.round(h * 0.45)} ${w} ${Math.round(h * 0.3)}" fill="none" stroke="#FFFFFF" stroke-width="10" stroke-linecap="round"/>`,
          `<path d="M ${Math.round(w * 0.28)} 0 Q ${Math.round(w * 0.48)} ${Math.round(h * 0.55)} ${Math.round(w * 0.68)} ${h}" fill="none" stroke="#FFFFFF" stroke-width="8" stroke-linecap="round"/>`,
          `<circle cx="${Math.round(w * 0.5)}" cy="${Math.round(h * 0.5)}" r="34" fill="#2AABEE" fill-opacity="0.16"/>`,
          `<rect x="${Math.round(w * 0.5 - 82)}" y="${h - 36}" width="164" height="24" rx="12" fill="#0F172A" fill-opacity="0.62"/>`,
          `<text x="${Math.round(w * 0.5)}" y="${h - 20}" text-anchor="middle" font-family="system-ui, -apple-system, sans-serif" font-size="11" fill="#FFFFFF">${coordText}</text>`,
          '</svg>',
        ].join('');
        if (mediaFormat === ApiMediaFormat.Text) {
          return { dataBlob: svg, mimeType: 'image/svg+xml', fullSize: svg.length };
        }
        return {
          dataBlob: new Blob([svg], { type: 'image/svg+xml' }),
          mimeType: 'image/svg+xml',
          fullSize: svg.length,
        };
      }

      const [baseKey, rawQuery = ''] = url.split('?');
      const isThumbSizeLookup = /(?:^|&)size=(?:m|x|s|a|b|c|v)(?:&|$)/i.test(rawQuery);
      const isVideoAvatarLookup = /(?:^|&)size=(?:u|p)(?:&|$)/i.test(rawQuery);
      const exactEntry = mediaUrlRegistry.get(url);
      const baseEntry = mediaUrlRegistry.get(baseKey);
      let targetUrl = exactEntry?.url;
      let mimeType = exactEntry?.mimeType;
      let retainedFallbackUrl = exactEntry?.fallbackUrl;

      if (!targetUrl && baseEntry) {
        const baseMime = String(baseEntry.mimeType || '').toLowerCase();
        const isVideoBase = baseMime.startsWith('video/')
          || /\.(?:mp4|mov|m4v|webm|mkv)(?:[?#]|$)/i.test(baseEntry.url || '');
        const isVideoOrAudioBase = isVideoBase
          || baseMime.startsWith('audio/')
          || /\.(?:mp3|ogg|wav|m4a)(?:[?#]|$)/i.test(baseEntry.url || '');
        // CRITICAL (Module 6): NEVER fall back to a video/* or audio/* file when requesting an image thumbnail!
        if (isThumbSizeLookup && isVideoOrAudioBase) {
          return undefined;
        }
        // CRITICAL (R18 P0-AV-W1): NEVER fall back to a static image/* baseEntry when requesting a video avatar (?size=u / ?size=p)!
        if (!isVideoAvatarLookup || isVideoBase) {
          targetUrl = baseEntry.url;
          mimeType = baseEntry.mimeType;
          retainedFallbackUrl = baseEntry.fallbackUrl;
        }
      }

      if (!targetUrl && isVideoAvatarLookup) {
        const pickVideoMime = (u: string) => (
          u.split('?')[0].toLowerCase().endsWith('.webm') ? 'video/webm' : 'video/mp4'
        );
        const photoMatch = baseKey.match(/^photo(.+)$/);
        const avatarMatch = baseKey.match(/^avatar(-?\d+)$/);

        if (photoMatch) {
          const requestedPhotoId = photoMatch[1];
          const canonicalPhotoId = avatarPhotoAliasToDbId.get(requestedPhotoId) || requestedPhotoId;
          const userCandidates: (GoUser | GoContact)[] = [];
          if (fdbClient.currentUser) userCandidates.push(fdbClient.currentUser);
          fdbClient.usersByUid.forEach((u) => userCandidates.push(u));
          for (const u of userCandidates) {
            const rawVid = resolveVideoAvatarUrl(u.avatar_video_url, u.video_file_id, u.avatar_url);
            if (!rawVid) continue;
            const tgId = goUserIdToTgId(u.uid, u.fdb_id);
            const resolvedPid = resolveAvatarPhotoId('av', tgId, u.avatar_photo_id, u.avatar_url || rawVid, rawVid);
            const synthPid = buildVersionedAvatarId('av', tgId, u.avatar_url || rawVid, rawVid);
            if (
              requestedPhotoId === resolvedPid
              || canonicalPhotoId === resolvedPid
              || requestedPhotoId === synthPid
              || (u.avatar_photo_id && (requestedPhotoId === u.avatar_photo_id || canonicalPhotoId === u.avatar_photo_id))
            ) {
              const resolvedVid = resolveMediaUrl(rawVid);
              const vidMime = pickVideoMime(resolvedVid);
              registerMediaUrl(url, resolvedVid, vidMime);
              registerMediaUrl(`photo${requestedPhotoId}?size=u`, resolvedVid, vidMime);
              targetUrl = resolvedVid;
              mimeType = vidMime;
              break;
            }
          }

          if (!targetUrl) {
            for (const g of fdbClient.groupsById.values()) {
              const rawVid = resolveVideoAvatarUrl(g.avatar_video_url, g.video_file_id, g.avatar_url);
              if (!rawVid) continue;
              const tgId = goGroupIdToTgId(g.group_id);
              const resolvedPid = resolveAvatarPhotoId('gav', tgId, g.avatar_photo_id, g.avatar_url || rawVid, rawVid);
              const synthPid = buildVersionedAvatarId('gav', tgId, g.avatar_url || rawVid, rawVid);
              if (
                requestedPhotoId === resolvedPid
                || canonicalPhotoId === resolvedPid
                || requestedPhotoId === synthPid
                || (g.avatar_photo_id && requestedPhotoId === g.avatar_photo_id)
              ) {
                const resolvedVid = resolveMediaUrl(rawVid);
                const vidMime = pickVideoMime(resolvedVid);
                registerMediaUrl(url, resolvedVid, vidMime);
                registerMediaUrl(`photo${requestedPhotoId}?size=u`, resolvedVid, vidMime);
                targetUrl = resolvedVid;
                mimeType = vidMime;
                break;
              }
            }
          }

          if (!targetUrl) {
            const synthUserMatch = requestedPhotoId.match(/^av_(\d+)_/);
            const synthUid = synthUserMatch ? tgIdToGoUserId(synthUserMatch[1]) : undefined;
            if (synthUid) {
              const photosRes = await fdbClient.apiFetch<{ photos?: any[] }>(
                `/api/v1/users/${encodeURIComponent(synthUid)}/photos`,
              ).catch(() => undefined);
              for (const ph of photosRes?.photos || []) {
                const phUrl = String(ph.url || '');
                const rawVid = resolveVideoAvatarUrl(ph.video_url || ph.avatar_video_url, ph.video_file_id, ph.is_video ? phUrl : phUrl) || '';
                if (!rawVid) continue;
                const resolvedVid = resolveMediaUrl(rawVid);
                const vidMime = pickVideoMime(resolvedVid);
                const pid = String(ph.photo_id || '');
                if (pid) registerMediaUrl(`photo${pid}?size=u`, resolvedVid, vidMime);
                if (!targetUrl && (pid === canonicalPhotoId || pid === requestedPhotoId || ph.is_primary)) {
                  registerMediaUrl(url, resolvedVid, vidMime);
                  targetUrl = resolvedVid;
                  mimeType = vidMime;
                }
              }
            }
          }

          if (!targetUrl) {
            const synthGroupMatch = requestedPhotoId.match(/^gav_(-\d+)_/);
            const synthGid = synthGroupMatch ? tgIdToGoGroupId(synthGroupMatch[1]) : undefined;
            if (synthGid) {
              const gRes = await fdbClient.apiFetch<{ group?: GoGroup } & Partial<GoGroup>>(
                `/api/v1/groups/${encodeURIComponent(synthGid)}`,
              ).catch(() => undefined);
              const candidate = gRes?.group || gRes;
              const g = candidate?.group_id ? (candidate as GoGroup) : undefined;
              if (g) {
                fdbClient.groupsById.set(g.group_id, g);
                const rawVid = resolveVideoAvatarUrl(g.avatar_video_url, g.video_file_id, g.avatar_url);
                if (rawVid) {
                  const resolvedVid = resolveMediaUrl(rawVid);
                  const vidMime = pickVideoMime(resolvedVid);
                  registerMediaUrl(url, resolvedVid, vidMime);
                  targetUrl = resolvedVid;
                  mimeType = vidMime;
                }
              }
            }
          }
        } else if (avatarMatch) {
          const tgId = avatarMatch[1];
          if (tgId.startsWith('-')) {
            const gid = tgIdToGoGroupId(tgId);
            const g = gid ? fdbClient.groupsById.get(gid) : undefined;
            const rawVid = g ? resolveVideoAvatarUrl(g.avatar_video_url, g.video_file_id, g.avatar_url) : undefined;
            if (rawVid) {
              const resolvedVid = resolveMediaUrl(rawVid);
              const vidMime = pickVideoMime(resolvedVid);
              registerMediaUrl(url, resolvedVid, vidMime);
              targetUrl = resolvedVid;
              mimeType = vidMime;
            }
          } else {
            const uid = tgIdToGoUserId(tgId);
            const u = uid ? (fdbClient.usersByUid.get(uid) || (fdbClient.currentUser?.uid === uid ? fdbClient.currentUser : undefined)) : undefined;
            const rawVid = u ? resolveVideoAvatarUrl(u.avatar_video_url, u.video_file_id, u.avatar_url) : undefined;
            if (rawVid) {
              const resolvedVid = resolveMediaUrl(rawVid);
              const vidMime = pickVideoMime(resolvedVid);
              registerMediaUrl(url, resolvedVid, vidMime);
              targetUrl = resolvedVid;
              mimeType = vidMime;
            }
          }
        }
      }

      if (!targetUrl) {
        const stickerMatch = baseKey.match(/^(?:document|sticker|stickerSet)(.+)$/);
        if (stickerMatch) {
          const kind = baseKey.startsWith('stickerSet') ? 'stickerSet' : 'sticker';
          const asset = resolveStickerAssetInfo(kind, stickerMatch[1]);
          if (asset) {
            targetUrl = asset.url;
            mimeType = asset.mimeType;
          }
        }
      }

      if (!targetUrl) return undefined;

      const normalizedServerBase = normalizeBaseUrl(getServerBaseUrl());
      const rangeStart = typeof p?.start === 'number' && p.start >= 0 ? Math.floor(p.start) : undefined;
      const rangeEnd = typeof p?.end === 'number' && p.end >= 0 ? Math.floor(p.end) : undefined;
      const rangeHeaderValue = rangeStart !== undefined
        ? `bytes=${rangeStart}-${rangeEnd !== undefined && rangeEnd >= rangeStart ? rangeEnd : ''}`
        : undefined;

      const expectedLowerMime = String(mimeType || '').toLowerCase();
      const isImageOrThumb = !isVideoAvatarLookup && (
        isThumbSizeLookup
        || expectedLowerMime.startsWith('image/')
        || baseKey.startsWith('avatar')
        || baseKey.startsWith('photo')
      );
      const connectTimeoutMs = isImageOrThumb ? 12_000 : 15_000;
      const readIdleTimeoutMs = isImageOrThumb ? 15_000 : 20_000;
      const tauriTimeoutMs = isImageOrThumb ? 15_000 : 60_000;

      const isMediaSignatureExpired = (rawUrl: string, respHeaders?: Headers | null): boolean => {
        if (respHeaders) {
          const expiredHint = (
            respHeaders.get('X-Media-Signature-Expired')
            || respHeaders.get('X-Fdb-Media-Expired')
            || respHeaders.get('X-Media-Error')
            || ''
          ).trim().toLowerCase();
          if (expiredHint === '1' || expiredHint === 'true' || expiredHint.includes('expired')) {
            return true;
          }
        }
        try {
          const parsed = new URL(rawUrl, typeof window !== 'undefined' ? window.location.origin : 'https://localhost');
          const exp = Number(parsed.searchParams.get('exp') || 0);
          if (Number.isFinite(exp) && exp > 0 && exp <= Math.floor(Date.now() / 1000)) {
            return true;
          }
        } catch {
          // ignore URL parse error
        }
        return false;
      };

      const isDirtyHtmlPayload = (respContentType: string, dataBuf: ArrayBuffer): boolean => {
        const ct = String(respContentType || '').trim().toLowerCase();
        if (ct.includes('text/html') || ct.includes('application/xhtml+xml')) {
          return true;
        }
        if (mediaFormat !== ApiMediaFormat.Text && !expectedLowerMime.includes('svg') && dataBuf.byteLength >= 5) {
          const headBytes = new Uint8Array(dataBuf, 0, Math.min(96, dataBuf.byteLength));
          const headText = new TextDecoder('utf-8', { fatal: false }).decode(headBytes).trimStart().toLowerCase();
          if (
            headText.startsWith('<!doctype html')
            || headText.startsWith('<html')
            || headText.startsWith('<head')
            || headText.startsWith('<script')
          ) {
            return true;
          }
        }
        return false;
      };

      const validateAndExtractMedia = (
        status: number,
        respContentType: string,
        contentRangeHeader: string | null | undefined,
        contentLengthHeader: number,
        dataBuf: ArrayBuffer,
      ): { buf: ArrayBuffer; detectedMime: string; fullSize: number } | { rejectReason: string } => {
        if (status !== 200 && status !== 206) {
          return { rejectReason: `http_${status}` };
        }
        if (!dataBuf || dataBuf.byteLength === 0) {
          return { rejectReason: 'empty_body' };
        }
        if (isDirtyHtmlPayload(respContentType, dataBuf)) {
          return { rejectReason: 'dirty_html_waf' };
        }

        let computedFullSize = dataBuf.byteLength;
        let outBuf = dataBuf;
        if (status === 206) {
          if (!contentRangeHeader) {
            return { rejectReason: 'missing_content_range' };
          }
          const crMatch = /^bytes\s+(\d+)-(\d+)\/(\d+|\*)$/i.exec(contentRangeHeader.trim());
          if (!crMatch) {
            return { rejectReason: 'malformed_content_range' };
          }
          const crStart = Number(crMatch[1]);
          const crEnd = Number(crMatch[2]);
          const crTotal = crMatch[3] === '*' ? undefined : Number(crMatch[3]);
          if (
            !Number.isFinite(crStart)
            || !Number.isFinite(crEnd)
            || crEnd < crStart
            || (crTotal !== undefined && (!Number.isFinite(crTotal) || crTotal <= crEnd))
          ) {
            return { rejectReason: 'invalid_content_range_bounds' };
          }
          if (rangeStart !== undefined && crStart !== rangeStart) {
            return { rejectReason: 'content_range_start_mismatch' };
          }
          const expectedSliceLen = crEnd - crStart + 1;
          if (dataBuf.byteLength < expectedSliceLen) {
            return { rejectReason: 'truncated_range_body' };
          }
          computedFullSize = crTotal ?? Math.max(crEnd + 1, dataBuf.byteLength);
        } else {
          if (Number.isFinite(contentLengthHeader) && contentLengthHeader > 0 && dataBuf.byteLength < contentLengthHeader) {
            return { rejectReason: 'truncated_body' };
          }
          if (Number.isFinite(contentLengthHeader) && contentLengthHeader > computedFullSize) {
            computedFullSize = contentLengthHeader;
          }
          if (rangeStart !== undefined) {
            if (rangeStart >= dataBuf.byteLength) {
              return { rejectReason: 'range_start_out_of_bounds' };
            }
            const sliceEnd = rangeEnd !== undefined && rangeEnd >= rangeStart
              ? Math.min(dataBuf.byteLength, rangeEnd + 1)
              : dataBuf.byteLength;
            if (sliceEnd <= rangeStart) {
              return { rejectReason: 'range_slice_empty' };
            }
            outBuf = dataBuf.slice(rangeStart, sliceEnd);
          }
        }

        // Never overwrite a real response Content-Type with expected MIME to disguise error payloads
        const cleanRespCt = String(respContentType || '').split(';')[0].trim().toLowerCase();
        // CRITICAL (R18 P0-AV-W1): Never accept an image/* response for a video avatar request (?size=u / ?size=p)
        if (isVideoAvatarLookup && cleanRespCt.startsWith('image/')) {
          return { rejectReason: 'video_avatar_returned_image' };
        }
        const isGenericRespCt = !cleanRespCt || cleanRespCt === 'application/octet-stream' || cleanRespCt === 'binary/octet-stream';
        const finalMime = isGenericRespCt
          ? (mimeType || respContentType || 'application/octet-stream')
          : respContentType;

        return {
          buf: outBuf,
          detectedMime: finalMime,
          fullSize: computedFullSize,
        };
      };

      // Fix stripExpiredSig so it works whether original URL was on a CDN origin OR the API origin!
      const stripExpiredSigToOrigin = (rawUrl: string): string | undefined => {
        if (!normalizedServerBase || !rawUrl.includes('/api/v1/media/')) return undefined;
        try {
          const parsed = new URL(rawUrl, typeof window !== 'undefined' ? window.location.origin : normalizedServerBase);
          const originParsed = new URL(normalizedServerBase);
          parsed.protocol = originParsed.protocol;
          parsed.host = originParsed.host;
          parsed.searchParams.delete('sig');
          parsed.searchParams.delete('exp');
          return parsed.toString();
        } catch {
          return undefined;
        }
      };

      type MediaAttempt = { url: string; isCdn: boolean; attachAuth: boolean };
      const attempts: MediaAttempt[] = [];
      const seenUrls = new Set<string>();
      const pushAttempt = (attempt: MediaAttempt) => {
        if (!attempt.url || seenUrls.has(attempt.url)) return;
        seenUrls.add(attempt.url);
        attempts.push(attempt);
      };

      const isApiMediaPath = targetUrl.includes('/api/v1/media/');
      const isOssMedia = isOssMediaPath(targetUrl);
      const isSignedQuery = /[?&]sig=/.test(targetUrl);
      const isTargetSameApiOrigin = Boolean(normalizedServerBase && targetUrl.startsWith(normalizedServerBase));

      if ((isApiMediaPath && isSignedQuery) || isOssMedia) {
        // 1) Try every healthy CDN host from media_cdn_urls[] in priority order (supports both signed /api/v1/media/ and /oss-media/)
        const healthyCdns = getHealthyMediaCdnUrls();
        if (!isTargetSameApiOrigin && isKnownMediaCdnUrl(targetUrl)) {
          const targetHostHealthy = healthyCdns.some((c) => targetUrl.startsWith(c));
          if (targetHostHealthy) {
            pushAttempt({ url: targetUrl, isCdn: true, attachAuth: false });
          }
        }
        for (const cdnBase of healthyCdns) {
          const swapped = swapUrlOrigin(targetUrl, cdnBase);
          if (swapped) {
            pushAttempt({ url: swapped, isCdn: true, attachAuth: false });
          }
        }
        if (!isTargetSameApiOrigin && !isKnownMediaCdnUrl(targetUrl)) {
          pushAttempt({ url: targetUrl, isCdn: true, attachAuth: false });
        }
      } else {
        pushAttempt({
          url: targetUrl,
          isCdn: !isTargetSameApiOrigin && /^https?:\/\//i.test(targetUrl),
          attachAuth: isTargetSameApiOrigin,
        });
      }

      // 2) Origin fallback:
      // - /api/v1/media/: prefer authenticated origin URL (sig-stripped) or signed origin URL
      // - /oss-media/: NEVER rewrite /oss-media/ onto API origin; fall back to retained /api/v1/media/<fid> URL!
      if (isApiMediaPath && normalizedServerBase) {
        const originAuthUrl = stripExpiredSigToOrigin(targetUrl);
        if (originAuthUrl && fdbClient.token) {
          pushAttempt({ url: originAuthUrl, isCdn: false, attachAuth: true });
        } else {
          const originSignedUrl = swapUrlOrigin(targetUrl, normalizedServerBase);
          if (originSignedUrl) {
            pushAttempt({ url: originSignedUrl, isCdn: false, attachAuth: Boolean(fdbClient.token) });
          }
        }
      } else if (isOssMedia && normalizedServerBase) {
        const fallbackCandidate = retainedFallbackUrl || getOssMediaFallback(targetUrl);
        if (fallbackCandidate && !isOssMediaPath(fallbackCandidate)) {
          const resolvedOriginFallback = /^https?:\/\//i.test(fallbackCandidate)
            ? (swapUrlOrigin(fallbackCandidate, normalizedServerBase) || fallbackCandidate)
            : (fallbackCandidate.startsWith('/')
              ? `${normalizedServerBase}${fallbackCandidate}`
              : `${normalizedServerBase}/api/v1/media/${encodeURIComponent(fallbackCandidate)}`);
          if (resolvedOriginFallback.includes('/api/v1/media/') && fdbClient.token) {
            const originAuthUrl = stripExpiredSigToOrigin(resolvedOriginFallback);
            pushAttempt({
              url: originAuthUrl || resolvedOriginFallback,
              isCdn: false,
              attachAuth: true,
            });
          } else {
            pushAttempt({
              url: resolvedOriginFallback,
              isCdn: false,
              attachAuth: Boolean(fdbClient.token),
            });
          }
        }
      }

      let validResult: { buf: ArrayBuffer; detectedMime: string; fullSize: number } | undefined;
      let skipRemainingCdnsForExpiredSig = false;

      for (let idx = 0; idx < attempts.length && !validResult; idx += 1) {
        const attempt = attempts[idx];
        if (onProgress?.isCanceled || onProgress?.abortController?.signal.aborted) {
          return undefined;
        }
        if (skipRemainingCdnsForExpiredSig && attempt.isCdn) {
          continue;
        }

        const headerMap: Record<string, string> = {};
        if (attempt.attachAuth && fdbClient.token && normalizedServerBase && attempt.url.startsWith(normalizedServerBase)) {
          headerMap.Authorization = `Bearer ${fdbClient.token}`;
        }
        if (rangeHeaderValue) {
          headerMap.Range = rangeHeaderValue;
        }

        if (isTauriRuntime() && /^https?:\/\//i.test(attempt.url)) {
          const nativeRes = await invokeTauriNativeBinary({
            url: attempt.url,
            method: 'GET',
            headers: headerMap,
            timeoutMs: tauriTimeoutMs,
          }).catch(() => undefined);
          if (nativeRes) {
            const check = validateAndExtractMedia(
              nativeRes.status,
              nativeRes.contentType || '',
              nativeRes.contentRange,
              Number(nativeRes.contentLength || 0),
              nativeRes.buffer,
            );
            if ('buf' in check) {
              validResult = check;
              if (attempt.isCdn) recordMediaCdnSuccess(attempt.url);
              onProgress?.(1);
              break;
            }
            if (nativeRes.status === 401 || nativeRes.status === 403) {
              if (attempt.isCdn) {
                if (nativeRes.status === 403 && !isMediaSignatureExpired(attempt.url)) {
                  recordMediaCdnFailure(attempt.url, 'tauri_http_403_waf');
                  fdbClient.recordDiagnosticError('media_cdn', 'tauri http_403_waf');
                } else {
                  skipRemainingCdnsForExpiredSig = true;
                }
              }
              continue;
            }
            if (attempt.isCdn) {
              recordMediaCdnFailure(attempt.url, check.rejectReason);
              fdbClient.recordDiagnosticError('media_cdn', `tauri ${check.rejectReason}`);
              continue;
            }
          }
        }

        const controller = new AbortController();
        let activeTimeoutHandle: ReturnType<typeof setTimeout> | number | undefined;
        const resetAttemptTimeout = (ms: number) => {
          if (activeTimeoutHandle !== undefined) globalThis.clearTimeout(activeTimeoutHandle);
          activeTimeoutHandle = globalThis.setTimeout(() => controller.abort(), ms);
        };
        const clearAttemptTimeout = () => {
          if (activeTimeoutHandle !== undefined) {
            globalThis.clearTimeout(activeTimeoutHandle);
            activeTimeoutHandle = undefined;
          }
        };
        const onOuterAbort = () => controller.abort();
        onProgress?.abortController?.signal.addEventListener('abort', onOuterAbort, { once: true });

        try {
          const headers = new Headers(headerMap);
          resetAttemptTimeout(connectTimeoutMs);
          const res = await fetch(attempt.url, {
            headers,
            signal: controller.signal,
          });
          if (res.status === 401 || res.status === 403) {
            if (attempt.isCdn) {
              if (res.status === 403 && !isMediaSignatureExpired(attempt.url, res.headers)) {
                recordMediaCdnFailure(attempt.url, 'http_403_waf');
                fdbClient.recordDiagnosticError('media_cdn', 'http_403_waf');
              } else {
                skipRemainingCdnsForExpiredSig = true;
              }
            }
            continue;
          }
          if (res.status !== 200 && res.status !== 206) {
            if (attempt.isCdn) {
              recordMediaCdnFailure(attempt.url, `http_${res.status}`);
              fdbClient.recordDiagnosticError('media_cdn', `http_${res.status}`);
            }
            continue;
          }
          const respCt = res.headers.get('Content-Type') || '';
          const lowerRespCt = respCt.toLowerCase();
          // Reject HTML WAF/challenge pages BEFORE reading/buffering full body
          if (lowerRespCt.includes('text/html') || lowerRespCt.includes('application/xhtml+xml')) {
            if (attempt.isCdn) {
              recordMediaCdnFailure(attempt.url, 'dirty_html_waf');
              fdbClient.recordDiagnosticError('media_cdn', 'dirty_html_waf');
            }
            continue;
          }

          const contentLengthNum = Number(res.headers.get('Content-Length') || 0);
          const contentRangeHeader = res.headers.get('Content-Range');
          let expectedStreamTotal = Number.isFinite(contentLengthNum) && contentLengthNum > 0 ? contentLengthNum : 0;
          if (!expectedStreamTotal && contentRangeHeader) {
            const crMatch = /^bytes\s+(\d+)-(\d+)\/(\d+|\*)$/i.exec(contentRangeHeader.trim());
            if (crMatch) {
              const s = Number(crMatch[1]);
              const e = Number(crMatch[2]);
              if (Number.isFinite(s) && Number.isFinite(e) && e >= s) {
                expectedStreamTotal = e - s + 1;
              }
            }
          }

          let dataBuf: ArrayBuffer;
          if (res.body && typeof res.body.getReader === 'function') {
            const reader = res.body.getReader();
            const chunks: Uint8Array[] = [];
            let loadedBytes = 0;
            let lastProgressVal = 0;
            let lastProgressTs = 0;
            try {
              while (true) {
                if (onProgress?.isCanceled || onProgress?.abortController?.signal.aborted) {
                  void reader.cancel().catch(() => undefined);
                  return undefined;
                }
                resetAttemptTimeout(readIdleTimeoutMs);
                const { done, value } = await reader.read();
                if (done) break;
                if (value && value.byteLength > 0) {
                  chunks.push(value);
                  loadedBytes += value.byteLength;
                  if (onProgress && expectedStreamTotal > 0) {
                    const nextProgress = Math.min(0.99, loadedBytes / expectedStreamTotal);
                    const nowTs = Date.now();
                    if (nextProgress - lastProgressVal >= 0.01 || nowTs - lastProgressTs >= 80) {
                      lastProgressVal = nextProgress;
                      lastProgressTs = nowTs;
                      onProgress(nextProgress);
                    }
                  }
                }
              }
            } finally {
              clearAttemptTimeout();
            }
            const merged = new Uint8Array(loadedBytes);
            let offset = 0;
            for (const chunk of chunks) {
              merged.set(chunk, offset);
              offset += chunk.byteLength;
            }
            dataBuf = merged.buffer;
          } else {
            resetAttemptTimeout(readIdleTimeoutMs);
            dataBuf = await res.arrayBuffer();
            clearAttemptTimeout();
          }

          const check = validateAndExtractMedia(
            res.status,
            respCt,
            contentRangeHeader,
            contentLengthNum,
            dataBuf,
          );
          if ('buf' in check) {
            validResult = check;
            if (attempt.isCdn) recordMediaCdnSuccess(attempt.url);
            onProgress?.(1);
            break;
          }
          if (attempt.isCdn) {
            recordMediaCdnFailure(attempt.url, check.rejectReason);
            fdbClient.recordDiagnosticError('media_cdn', check.rejectReason);
          }
        } catch (err: any) {
          if (onProgress?.isCanceled || onProgress?.abortController?.signal.aborted) {
            return undefined;
          }
          const reason = err?.name === 'AbortError' ? 'timeout' : (err?.message || 'network_error');
          if (attempt.isCdn) {
            recordMediaCdnFailure(attempt.url, reason);
            fdbClient.recordDiagnosticError('media_cdn', reason);
          }
        } finally {
          clearAttemptTimeout();
          onProgress?.abortController?.signal.removeEventListener('abort', onOuterAbort);
        }
      }

      if (!validResult) return undefined;
      const { buf, detectedMime, fullSize } = validResult;

      if (mediaFormat === ApiMediaFormat.Text) {
        return {
          dataBlob: new TextDecoder().decode(buf),
          mimeType: detectedMime,
          fullSize,
        };
      }
      if (mediaFormat === ApiMediaFormat.Progressive) {
        return {
          dataBlob: '',
          arrayBuffer: buf,
          mimeType: detectedMime,
          fullSize,
        };
      }

      return {
        dataBlob: new Blob([buf], { type: detectedMime }),
        mimeType: detectedMime,
        fullSize,
      };
    }

    // --- Stickers & Emoji ---
    case 'fetchStickerSets': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      return {
        hash: getStickerSetsHash(),
        sets: getRegularStickerSets(),
      };
    }
    case 'fetchStickers': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      const info = p?.stickerSetInfo || p?.stickerSet;
      const found = findBuiltinStickerSet(info?.shortName, info?.id) || getAllStickerSets()[0];
      return {
        set: found,
        stickers: found?.stickers || [],
        packs: found?.packs || {},
      };
    }
    case 'fetchRecentStickers': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      const all = getAllStickers().filter((st) => Boolean(st?.id && resolveStickerAssetInfo('sticker', st.id)?.url));
      const byId = new Map(all.map((st) => [st.id, st]));
      const res = await fdbClient.apiFetch<{ stickers?: { sticker_id: string }[] }>('/api/v1/stickers/user?kind=recent').catch(() => ({ stickers: [] }));
      const ids = Array.from(new Set((res?.stickers || []).map((x) => String(x?.sticker_id || '').trim()).filter(Boolean)));
      const matched = ids.map((id) => byId.get(id)).filter(Boolean);
      const finalStickers = matched.length > 0 ? matched : all.slice(0, 8);
      return {
        hash: `fdb_recent_${finalStickers.length}`,
        stickers: finalStickers,
      };
    }
    case 'clearRecentStickers': {
      await fdbClient.apiFetch('/api/v1/stickers/user/recent', { method: 'DELETE' }).catch(() => undefined);
      return true;
    }
    case 'removeRecentSticker': {
      const stickerId = String(p?.sticker?.id || '');
      if (stickerId) {
        await fdbClient.apiFetch(`/api/v1/stickers/user/recent/${encodeURIComponent(stickerId)}`, { method: 'DELETE' }).catch(() => undefined);
      }
      return true;
    }
    case 'fetchFavoriteStickers': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      const all = getAllStickers().filter((st) => Boolean(st?.id && resolveStickerAssetInfo('sticker', st.id)?.url));
      const validIds = new Set(all.map((st) => st.id));
      const res = await fdbClient.apiFetch<{ stickers?: { sticker_id: string }[] }>('/api/v1/stickers/user?kind=fave').catch(() => ({ stickers: [] }));
      if ((res?.stickers || []).length > 0) {
        faveStickerIds.clear();
        res.stickers!.forEach((x) => {
          const sid = String(x?.sticker_id || '').trim();
          if (sid && validIds.has(sid)) faveStickerIds.add(sid);
        });
      }
      const validFaves = all.filter((st) => faveStickerIds.has(st.id));
      return {
        hash: `fdb_fav_${validFaves.length}`,
        stickers: validFaves,
      };
    }
    case 'faveSticker': {
      const stickerId = String(p?.sticker?.id || '');
      if (stickerId) {
        if (p?.unfave || p?.isUnfave) {
          faveStickerIds.delete(stickerId);
          await fdbClient.apiFetch(`/api/v1/stickers/user/fave/${encodeURIComponent(stickerId)}`, { method: 'DELETE' }).catch(() => undefined);
        } else {
          faveStickerIds.add(stickerId);
          await fdbClient.apiFetch('/api/v1/stickers/user', {
            method: 'POST',
            body: JSON.stringify({ sticker_id: stickerId, kind: 'fave', emoji: p?.sticker?.emoji || '' }),
          }).catch(() => undefined);
        }
      }
      return true;
    }
    case 'searchStickers':
    case 'searchStickersGlobal': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      const q = String(p?.query || '').trim().toLowerCase();
      const all = getAllStickers();
      const matched = q
        ? all.filter((st) => (st.emoji || '').includes(q) || st.id.toLowerCase().includes(q))
        : all;
      const matchedSets = q
        ? getRegularStickerSets().filter(
          (set) => set.title.toLowerCase().includes(q) || set.shortName.toLowerCase().includes(q),
        )
        : [];
      const remoteRes = q
        ? await fdbClient.apiFetch<{ packs?: any[] }>(`/api/v1/stickers/search?q=${encodeURIComponent(q)}`).catch(() => ({ packs: [] }))
        : { packs: [] };
      const remoteSets = (remoteRes?.packs || []).map((pk: any) => {
        const pid = String(pk.pack_id ?? pk.id ?? pk.name ?? '');
        const existing = findBuiltinStickerSet(pk.name || pk.short_name, pid);
        if (existing) return existing;
        return {
          id: pid,
          accessHash: pid,
          shortName: pk.name || pk.short_name || pid,
          title: pk.title || '自定义贴纸包',
          count: (pk.items || []).length,
          stickers: [],
        };
      });
      const mergedSets = [...matchedSets];
      const seenSetIds = new Set(mergedSets.map((s) => s.id));
      for (const rs of remoteSets) {
        if (rs.id && !seenSetIds.has(rs.id)) {
          seenSetIds.add(rs.id);
          mergedSets.push(rs);
        }
      }
      return { hash: `fdb_search_${matched.length}_${mergedSets.length}`, stickers: matched, sets: mergedSets };
    }
    case 'fetchFeaturedStickers': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      return {
        hash: getStickerSetsHash(),
        isPremium: false,
        sets: getRegularStickerSets(),
      };
    }
    case 'fetchStickersForEmoji': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      const emoji = String(p?.emoji || '');
      const matched = getAllStickers().filter((st) => !emoji || st.emoji === emoji);
      return { hash: `fdb_emoji_${matched.length}`, stickers: matched };
    }

    // --- Reactions & Polls ---
    case 'fetchAvailableReactions': {
      const list: ApiAvailableReaction[] = AVAILABLE_REACTION_EMOJIS.map((emoticon) => {
        const tgsInfo = REACTION_TGS_BY_EMOJI[emoticon];
        if (tgsInfo && isBundledBuiltinStickerId(tgsInfo.iconDocId)) {
          const iconDoc = buildReactionTgsDocument(tgsInfo.iconDocId);
          const centerDoc = tgsInfo.centerDocId && isBundledBuiltinStickerId(tgsInfo.centerDocId)
            ? buildReactionTgsDocument(tgsInfo.centerDocId)
            : iconDoc;
          const aroundDoc = tgsInfo.aroundDocId && isBundledBuiltinStickerId(tgsInfo.aroundDocId)
            ? buildReactionTgsDocument(tgsInfo.aroundDocId)
            : undefined;
          return {
            reaction: { type: 'emoji', emoticon },
            title: tgsInfo.title || emoticon,
            appearAnimation: iconDoc,
            selectAnimation: iconDoc,
            centerIcon: centerDoc,
            ...(aroundDoc ? { aroundAnimation: aroundDoc } : {}),
            isLocalCache: true,
          };
        }
        return {
          reaction: { type: 'emoji', emoticon },
          title: emoticon,
          isLocalCache: true,
        };
      });
      return list;
    }
    case 'setDefaultReaction': {
      if (!fdbFeatureFlags.isAllowed('allow_reactions')) {
        return false;
      }
      const key = serializeApiReactionToGoKey(p?.reaction);
      if (key) {
        setDefaultQuickReactionKey(key);
      }
      return true;
    }
    case 'sendReaction': {
      if (!fdbFeatureFlags.isAllowed('allow_reactions')) {
        return false;
      }
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const goMsgId = chat?.id ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!peer || !goMsgId) return true;

      const cachedMsg = fdbClient.messagesByChatTgId.get(chat.id)?.get(messageId);
      const prevChosen = new Set<string>(
        (cachedMsg?.reactions?.results || [])
          .filter((r) => r.chosenOrder !== undefined)
          .map((r) => serializeApiReactionToGoKey(r.reaction))
          .filter(Boolean),
      );
      const hasExplicitList = Array.isArray(p?.reactions);
      const nextChosen = new Set<string>(
        hasExplicitList
          ? (p.reactions as any[])
            .map((r) => serializeApiReactionToGoKey(r))
            .filter(Boolean)
          : [],
      );

      const emojisToToggle: string[] = [];
      if (hasExplicitList) {
        // Toggle off any reaction removed by user
        prevChosen.forEach((em) => {
          if (!nextChosen.has(em)) emojisToToggle.push(em);
        });
        // Toggle on any reaction added by user
        nextChosen.forEach((em) => {
          if (!prevChosen.has(em)) emojisToToggle.push(em);
        });
        // If local cache hadn't recorded prevChosen yet:
        if (emojisToToggle.length === 0) {
          if (nextChosen.size > 0) {
            const arr = Array.from(nextChosen);
            emojisToToggle.push(arr[arr.length - 1]);
          } else {
            // Un-reacting with empty p.reactions: query server for user's actual chosen emoji(s) instead of toggling 👍
            const myUid = fdbClient.currentUser?.uid;
            if (myUid) {
              const curRes = await fdbClient.apiFetch<{ reactions?: any[] | Record<string, string[]> }>(
                `/api/v1/messages/${encodeURIComponent(goMsgId)}/reactions`,
              ).catch(() => undefined);
              if (curRes?.reactions) {
                if (Array.isArray(curRes.reactions)) {
                  curRes.reactions.forEach((r) => {
                    const rUid = String(r?.uid || r?.user_uid || '').trim();
                    const rKey = String(r?.emoji || '').trim();
                    if (rUid === myUid && rKey && !emojisToToggle.includes(rKey)) {
                      emojisToToggle.push(rKey);
                    }
                  });
                } else {
                  Object.entries(curRes.reactions).forEach(([em, uids]) => {
                    if (Array.isArray(uids) && uids.includes(myUid)) {
                      emojisToToggle.push(em);
                    }
                  });
                }
              }
            }
          }
        }
      } else {
        emojisToToggle.push(getDefaultQuickReactionKey());
      }

      let latestMap: Record<string, string[]> | undefined;
      for (const emoji of emojisToToggle) {
        const res = await fdbClient.apiFetch<{ reactions?: Record<string, string[]> }>('/api/v1/messages/react', {
          method: 'POST',
          body: JSON.stringify({
            message_id: goMsgId,
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            emoji,
          }),
        }).catch(() => undefined);
        if (res?.reactions && typeof res.reactions === 'object') {
          latestMap = res.reactions;
        }
      }
      if (latestMap) {
        fdbClient.applyReactionsMap(chat.id, messageId, latestMap);
      }
      return true;
    }
    case 'fetchMessageReactionsList': {
      if (!fdbFeatureFlags.isAllowed('allow_reactions')) {
        return { reactions: [], count: 0, users: [], chats: [] };
      }
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const goMsgId = chat?.id && messageId ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!goMsgId) return { reactions: [], count: 0, users: [], chats: [] };
      const filterKey = serializeApiReactionToGoKey(p?.reaction);
      const emojiFilter = filterKey ? `?emoji=${encodeURIComponent(filterKey)}` : '';
      const res = await fdbClient.apiFetch<{ reactions?: any[] | Record<string, string[]>; count?: number }>(
        `/api/v1/messages/${encodeURIComponent(goMsgId)}/reactions${emojiFilter}`,
      ).catch(() => ({ reactions: [] as any[], count: 0 }));

      const meUid = fdbClient.currentUser?.uid;
      const reactions: any[] = [];
      const users: ApiUser[] = [];
      const seenUserIds = new Set<string>();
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
      return { reactions, count, users, chats: [] };
    }
    case 'sendPollVote': {
      let pollId = String(p?.pollId || p?.poll?.summary?.id || '').trim();
      if (!pollId && p?.chat?.id && p?.messageId) {
        const cachedMsg = fdbClient.messagesByChatTgId.get(p.chat.id)?.get(Number(p.messageId))
          || getGlobal()?.messages?.byChatId?.[p.chat.id]?.byId?.[Number(p.messageId)];
        pollId = String(cachedMsg?.content?.pollId || '').trim();
      }
      const options: string[] = Array.isArray(p?.options) ? p.options : [];
      if (pollId) {
        const idxs = options.map((o) => Number(o)).filter((n) => Number.isFinite(n));
        const res = await fdbClient.apiFetch<{ poll?: any }>(`/api/v1/polls/${encodeURIComponent(pollId)}/vote`, {
          method: 'POST',
          body: JSON.stringify({ option_indices: idxs, option_indexes: idxs }),
        }).catch(() => undefined);
        if (res?.poll) {
          const mapped = mapGoPollToApiPoll(res.poll, fdbClient.currentUser?.uid);
          fdbClient.emit({ '@type': 'updateMessagePoll', pollId, pollUpdate: mapped });
        }
      }
      return true;
    }
    case 'closePoll': {
      let pollId = String(p?.poll?.summary?.id || p?.pollId || '').trim();
      if (!pollId && p?.chat?.id && p?.messageId) {
        const cachedMsg = fdbClient.messagesByChatTgId.get(p.chat.id)?.get(Number(p.messageId))
          || getGlobal()?.messages?.byChatId?.[p.chat.id]?.byId?.[Number(p.messageId)];
        pollId = String(cachedMsg?.content?.pollId || '').trim();
      }
      if (pollId) {
        const res = await fdbClient.apiFetch<{ poll?: any }>(`/api/v1/polls/${encodeURIComponent(pollId)}/close`, {
          method: 'POST',
        }).catch(() => undefined);
        if (res?.poll) {
          const mapped = mapGoPollToApiPoll(res.poll, fdbClient.currentUser?.uid);
          fdbClient.emit({ '@type': 'updateMessagePoll', pollId, pollUpdate: mapped });
        }
      }
      return true;
    }
    case 'appendPollAnswer':
    case 'addPollAnswer': {
      if (!fdbFeatureFlags.isAllowed('allow_poll_extensions')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已关闭超级投票扩展功能', isSlowMode: false } });
        return false;
      }
      let pollId = String(p?.poll?.summary?.id || p?.pollId || '').trim();
      if (!pollId && p?.chat?.id && p?.messageId) {
        const cachedMsg = fdbClient.messagesByChatTgId.get(p.chat.id)?.get(Number(p.messageId))
          || getGlobal()?.messages?.byChatId?.[p.chat.id]?.byId?.[Number(p.messageId)];
        pollId = String(cachedMsg?.content?.pollId || '').trim();
      }
      const text = String(p?.text?.text ?? p?.text ?? '').trim();
      if (!pollId || !text) return false;
      const rawEntities = p?.entities ?? p?.text?.entities;
      let linkUrl = String(p?.linkUrl ?? p?.link_url ?? '').trim();
      if (!linkUrl && Array.isArray(rawEntities)) {
        for (const ent of rawEntities) {
          if (ent?.type === ApiMessageEntityTypes.TextUrl && typeof ent.url === 'string' && ent.url.trim()) {
            linkUrl = ent.url.trim();
            break;
          }
          if (ent?.type === ApiMessageEntityTypes.Url && typeof ent.offset === 'number' && typeof ent.length === 'number') {
            const extracted = text.slice(ent.offset, ent.offset + ent.length).trim();
            if (/^https?:\/\//i.test(extracted)) {
              linkUrl = extracted;
              break;
            }
          }
        }
      }
      const mediaJson = typeof p?.mediaJson === 'string'
        ? p.mediaJson.trim()
        : (typeof p?.media_json === 'string'
          ? p.media_json.trim()
          : (p?.media ? JSON.stringify(p.media) : ''));
      try {
        const res = await fdbClient.apiFetch<{ poll?: any }>(
          `/api/v1/polls/${encodeURIComponent(pollId)}/answers`,
          {
            method: 'POST',
            body: JSON.stringify({
              text,
              ...(linkUrl ? { link_url: linkUrl } : {}),
              ...(mediaJson ? { media_json: mediaJson } : {}),
            }),
          },
        );
        if (res?.poll) {
          const mapped = mapGoPollToApiPoll(res.poll, fdbClient.currentUser?.uid);
          fdbClient.emit({ '@type': 'updateMessagePoll', pollId, pollUpdate: mapped });
        }
        return true;
      } catch (err: any) {
        const errMsg = String(err?.message || '添加投票选项失败');
        fdbClient.showToast(errMsg);
        fdbClient.emit({ '@type': 'error', error: { message: errMsg, isSlowMode: false } });
        return false;
      }
    }
    case 'deletePollAnswer': {
      if (!fdbFeatureFlags.isAllowed('allow_poll_extensions')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已关闭超级投票扩展功能', isSlowMode: false } });
        return false;
      }
      let pollId = String(p?.poll?.summary?.id || p?.pollId || '').trim();
      if (!pollId && p?.chat?.id && p?.messageId) {
        const cachedMsg = fdbClient.messagesByChatTgId.get(p.chat.id)?.get(Number(p.messageId))
          || getGlobal()?.messages?.byChatId?.[p.chat.id]?.byId?.[Number(p.messageId)];
        pollId = String(cachedMsg?.content?.pollId || '').trim();
      }
      const optionIndex = p?.optionIndex ?? p?.option;
      if (!pollId || optionIndex === undefined || optionIndex === null || String(optionIndex).trim() === '') {
        return false;
      }
      try {
        const res = await fdbClient.apiFetch<{ poll?: any }>(
          `/api/v1/polls/${encodeURIComponent(pollId)}/answers/${encodeURIComponent(String(optionIndex))}`,
          { method: 'DELETE' },
        );
        if (res?.poll) {
          const mapped = mapGoPollToApiPoll(res.poll, fdbClient.currentUser?.uid);
          fdbClient.emit({ '@type': 'updateMessagePoll', pollId, pollUpdate: mapped });
        }
        return true;
      } catch (err: any) {
        const errMsg = String(err?.message || '删除投票选项失败');
        fdbClient.showToast(errMsg);
        fdbClient.emit({ '@type': 'error', error: { message: errMsg, isSlowMode: false } });
        return false;
      }
    }
    case 'loadPollOptionResults': {
      let pollId = String(p?.poll?.summary?.id || p?.pollId || '').trim();
      if (!pollId && p?.chat?.id && p?.messageId) {
        const cachedMsg = fdbClient.messagesByChatTgId.get(p.chat.id)?.get(Number(p.messageId))
          || getGlobal()?.messages?.byChatId?.[p.chat.id]?.byId?.[Number(p.messageId)];
        pollId = String(cachedMsg?.content?.pollId || '').trim();
      }
      if (!pollId) return { votes: [], users: [], count: 0 };
      const optIdx = p?.option !== undefined && p?.option !== null && String(p.option).trim() !== ''
        ? Number(p.option)
        : -1;
      const qs = new URLSearchParams();
      if (Number.isFinite(optIdx) && optIdx >= 0) qs.set('option_index', String(optIdx));
      if (p?.offset) qs.set('offset', String(p.offset));
      if (p?.limit) qs.set('limit', String(p.limit));
      const queryStr = qs.toString() ? `?${qs.toString()}` : '';
      const votesRes = await fdbClient.apiFetch<{
        votes?: Array<{
          uid?: string;
          user_uid?: string;
          option_index?: number;
          voted_at?: string | number;
          created_at?: string | number;
          username?: string;
          nickname?: string;
          avatar_url?: string;
        }>;
        count?: number;
        next_offset?: string;
      }>(`/api/v1/polls/${encodeURIComponent(pollId)}/votes${queryStr}`).catch(() => undefined);

      if (votesRes && Array.isArray(votesRes.votes)) {
        const users: ApiUser[] = [];
        const seenUids = new Set<string>();
        const filtered = votesRes.votes.filter((v) => (
          optIdx < 0 || v.option_index === undefined || Number(v.option_index) === optIdx
        ));
        const votes = filtered
          .map((v) => {
            const uid = String(v.uid || v.user_uid || '').trim();
            if (!uid) return undefined;
            if ((v.username || v.nickname) && !seenUids.has(uid)) {
              seenUids.add(uid);
              const existing = fdbClient.usersByUid.get(uid) as GoUser | undefined;
              const goU: GoUser = {
                ...existing,
                uid,
                username: v.username || existing?.username || uid,
                nickname: v.nickname || existing?.nickname || v.username || uid,
                avatar_url: v.avatar_url || existing?.avatar_url,
                role: existing?.role || 'member',
              };
              fdbClient.usersByUid.set(uid, goU);
              users.push(mapGoUserToApiUser(goU, fdbClient.currentUser?.uid).user);
            }
            const rawTs = v.voted_at ?? v.created_at;
            const date = typeof rawTs === 'number' && Number.isFinite(rawTs)
              ? Math.floor(rawTs)
              : isoToUnixSec(typeof rawTs === 'string' ? rawTs : undefined, 0);
            return {
              peerId: goUserIdToTgId(uid),
              date,
            };
          })
          .filter((item): item is { peerId: string; date: number } => Boolean(item));
        if (users.length > 0) {
          fdbClient.emit({
            '@type': 'updateEntities',
            users: Object.fromEntries(users.map((u) => [u.id, u])),
          });
        }
        return {
          count: typeof votesRes.count === 'number' ? votesRes.count : votes.length,
          votes,
          users,
          nextOffset: votesRes.next_offset || '',
          shouldResetVoters: p?.shouldResetVoters,
        };
      }

      const res = await fdbClient.apiFetch<{ poll?: any }>(`/api/v1/polls/${encodeURIComponent(pollId)}`).catch(() => undefined);
      const opt = (res?.poll?.options || []).find((o: any) => Number(o.index) === optIdx);
      const fallbackDate = isoToUnixSec(res?.poll?.created_at, 0);
      const votes = (opt?.voter_uids || []).map((uid: string) => ({
        peerId: goUserIdToTgId(uid),
        date: fallbackDate,
      }));
      return { count: votes.length, votes, users: [], nextOffset: '', shouldResetVoters: p?.shouldResetVoters };
    }

    // --- Folders ---
    case 'fetchChatFolders': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_folders')) {
        return { byId: {}, orderedIds: [] };
      }
      const res = await fdbClient.apiFetch<{ folders?: GoFolder[] }>('/api/v1/folders').catch(() => ({ folders: [] }));
      const byId: Record<number, ApiChatFolder> = {};
      const folders = res?.folders || [];
      const orderedIds: number[] = folders.length > 0 ? [ALL_FOLDER_ID] : [];
      const localFiltersMap = readLocalFolderFiltersMap();
      clearGoFolderIdMappings();
      folders.forEach((f, idx) => {
        const id = idx + 2;
        setGoFolderIdMapping(id, f.id);
        const includedChatIds = (f.items || []).map((item) => (
          item.channel_type === 2 ? goGroupIdToTgId(item.channel_id) : goUserIdToTgId(item.channel_id)
        ));
        const restoredFilters = deserializeFolderFilters(f.filters_json, localFiltersMap[f.id]);
        byId[id] = {
          id,
          title: { text: f.name },
          includedChatIds,
          excludedChatIds: restoredFilters.excludedChatIds || [],
          pinnedChatIds: restoredFilters.pinnedChatIds || [],
          ...(restoredFilters.contacts ? { contacts: true } : {}),
          ...(restoredFilters.nonContacts ? { nonContacts: true } : {}),
          ...(restoredFilters.groups ? { groups: true } : {}),
          ...(restoredFilters.channels ? { channels: true } : {}),
          ...(restoredFilters.bots ? { bots: true } : {}),
          ...(restoredFilters.excludeMuted ? { excludeMuted: true } : {}),
          ...(restoredFilters.excludeRead ? { excludeRead: true } : {}),
          ...(restoredFilters.excludeArchived ? { excludeArchived: true } : {}),
          ...(restoredFilters.emoticon ? { emoticon: restoredFilters.emoticon } : {}),
          ...(typeof restoredFilters.color === 'number' ? { color: restoredFilters.color } : {}),
        };
        orderedIds.push(id);
      });
      return { byId, orderedIds };
    }
    case 'editChatFolder': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_folders')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用聊天分组功能', isSlowMode: false } });
        return false;
      }
      const folder: ApiChatFolder = p?.folderUpdate || p?.folder || p;
      const folderId = Number(p?.id ?? folder?.id);
      const title = folder?.title?.text || '自定义分组';
      const items = (folder?.includedChatIds || [])
        .map((cid) => resolveGoPeer(cid))
        .filter(Boolean)
        .map((peer) => ({ channel_id: peer!.channelId, channel_type: peer!.channelType }));
      const storedFilters = serializeFolderFilters(folder);
      const filtersJson = JSON.stringify(storedFilters);
      const existingGoId = Number.isFinite(folderId) ? resolveGoFolderId(folderId) : undefined;
      let isSuccess = false;
      if (existingGoId) {
        const patchRes = await fdbClient.apiFetch(`/api/v1/folders/${encodeURIComponent(existingGoId)}`, {
          method: 'PATCH',
          body: JSON.stringify({
            name: title,
            filters_json: filtersJson,
            ...(folder?.emoticon ? { icon_name: folder.emoticon } : {}),
          }),
        }).catch(() => undefined);
        const itemsRes = await fdbClient.apiFetch(`/api/v1/folders/${encodeURIComponent(existingGoId)}/items`, {
          method: 'PUT',
          body: JSON.stringify({ items }),
        }).catch(() => undefined);
        isSuccess = Boolean(patchRes && itemsRes);
        if (isSuccess) {
          saveLocalFolderFilters(existingGoId, storedFilters);
        }
      } else {
        const res = await fdbClient.apiFetch<{ folder?: GoFolder; id?: string }>('/api/v1/folders', {
          method: 'POST',
          body: JSON.stringify({
            name: title,
            items,
            filters_json: filtersJson,
            ...(folder?.emoticon ? { icon_name: folder.emoticon } : {}),
          }),
        }).catch(() => undefined);
        const createdGoId = res?.folder?.id || res?.id;
        if (createdGoId) {
          const goIdStr = String(createdGoId);
          if (Number.isFinite(folderId)) {
            setGoFolderIdMapping(folderId, goIdStr);
          }
          saveLocalFolderFilters(goIdStr, storedFilters);
          isSuccess = true;
        }
      }
      if (isSuccess && Number.isFinite(folderId)) {
        fdbClient.emit({
          '@type': 'updateChatFolder',
          id: folderId,
          folder: { ...folder, id: folderId },
        });
      }
      return isSuccess;
    }
    case 'deleteChatFolder': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_folders')) {
        return false;
      }
      const targetId = Number(p?.id ?? p);
      const goId = Number.isFinite(targetId) ? resolveGoFolderId(targetId) : undefined;
      if (goId) {
        const deleted = await fdbClient.apiFetch(`/api/v1/folders/${encodeURIComponent(goId)}`, {
          method: 'DELETE',
        }).then(() => true).catch(() => false);
        if (!deleted) {
          return false;
        }
        deleteLocalFolderFilters(goId);
      }
      if (Number.isFinite(targetId)) {
        deleteGoFolderIdMapping(targetId);
        fdbClient.emit({
          '@type': 'updateChatFolder',
          id: targetId,
          folder: undefined,
        });
      }
      return true;
    }
    case 'sortChatFolders': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_folders')) {
        return false;
      }
      const ids: number[] = Array.isArray(p) ? p : (p?.ids || []);
      await Promise.allSettled(
        ids.map((tgId, idx) => {
          const goId = resolveGoFolderId(tgId);
          if (!goId) return Promise.resolve();
          return fdbClient.apiFetch(`/api/v1/folders/${encodeURIComponent(goId)}`, {
            method: 'PATCH',
            body: JSON.stringify({ sort_order: idx }),
          });
        }),
      );
      return true;
    }

    // --- Profile, Username, Online Status & Active Sessions ---
    case 'checkUsername': {
      const username = String(p?.username || p || '').replace(/^@/, '').trim();
      if (!/^[A-Za-z][A-Za-z0-9_]{4,31}$/.test(username)) {
        return { result: false, error: 'USERNAME_INVALID', locked: false };
      }
      try {
        const res = await fdbClient.apiFetch<{ available?: boolean; locked?: boolean; error?: string; reason?: string }>(
          `/api/v1/account/username/check?username=${encodeURIComponent(username)}`,
        );
        if (res?.locked) {
          if (fdbClient.currentUser) {
            fdbClient.syncUserProfile({ uid: fdbClient.currentUser.uid, username_locked: true });
          }
          return {
            result: false,
            locked: true,
            error: 'USERNAME_CHANGE_LOCKED',
          };
        }
        const reasonStr = String(res?.reason || '').trim();
        const mappedError = res?.available
          ? undefined
          : (res?.error
            || (reasonStr && /格式|字母|长度|位|非法|无效|invalid/i.test(reasonStr) ? 'USERNAME_INVALID' : undefined)
            || reasonStr
            || 'USERNAME_OCCUPIED');
        return {
          result: Boolean(res?.available),
          locked: Boolean(res?.locked),
          error: mappedError,
        };
      } catch (err: any) {
        const errCode = err instanceof FdbApiError ? err.code : String(err?.code || '');
        if (errCode === 'USERNAME_CHANGE_LOCKED') {
          if (fdbClient.currentUser) {
            fdbClient.syncUserProfile({ uid: fdbClient.currentUser.uid, username_locked: true });
          }
          return { result: false, locked: true, error: 'USERNAME_CHANGE_LOCKED' };
        }
        return { result: false, locked: false, error: err?.message || '检查用户名失败' };
      }
    }

    case 'updateUsername': {
      if (!fdbFeatureFlags.isAllowed('allow_change_username')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止修改用户名', isSlowMode: false } });
        return false;
      }
      const username = String(p?.username || p || '').replace(/^@/, '').trim();
      if (!/^[A-Za-z][A-Za-z0-9_]{4,31}$/.test(username)) {
        fdbClient.emit({ '@type': 'error', error: { message: '用户名需为 5~32 位，以字母开头，仅含字母、数字或下划线', isSlowMode: false } });
        return false;
      }
      try {
        const res = await fdbClient.apiFetch<{ user?: GoUser }>('/api/v1/account/username', {
          method: 'PATCH',
          body: JSON.stringify({ username }),
        });
        if (res?.user) {
          fdbClient.syncUserProfile(res.user);
        } else if (fdbClient.currentUser) {
          const isAdmin = fdbClient.currentUser.role === 'admin' || fdbClient.currentUser.role === 'super_admin';
          fdbClient.syncUserProfile({
            uid: fdbClient.currentUser.uid,
            username,
            username_locked: !isAdmin,
          });
        }
        fdbClient.showToast(`用户名已设置为 @${username}`);
        return true;
      } catch (err: any) {
        const errCode = err instanceof FdbApiError ? err.code : String(err?.code || '');
        const isLocked = errCode === 'USERNAME_CHANGE_LOCKED';
        const msg = isLocked
          ? '用户名仅支持设置一次，已锁定不可修改；如需变更请联系管理员'
          : (err?.message || '修改用户名失败');
        if (isLocked && fdbClient.currentUser) {
          fdbClient.syncUserProfile({ uid: fdbClient.currentUser.uid, username_locked: true });
        }
        fdbClient.emit({ '@type': 'error', error: { message: msg, isSlowMode: false } });
        return false;
      }
    }

    case 'updateIsOnline': {
      if (!fdbFeatureFlags.isAllowed('allow_online_presence')) {
        return true;
      }
      if (fdbClient.isAuthenticated()) {
        fdbClient.sendWSJson({ type: 'ping', online: Boolean(p) });
      }
      return true;
    }

    case 'updateProfile': {
      if (!fdbFeatureFlags.isAllowed('allow_change_profile')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止修改昵称与个人简介', isSlowMode: false } });
        return false;
      }
      const hasName = p?.firstName !== undefined || p?.lastName !== undefined;
      const combinedName = [p?.firstName, p?.lastName].filter(Boolean).join(' ').trim();
      const bodyPayload: Record<string, any> = {};
      if (hasName && combinedName) {
        bodyPayload.nickname = combinedName;
      }
      if (p?.about !== undefined) {
        bodyPayload.bio = String(p.about);
      }
      const res = await fdbClient.apiFetch<{ user?: GoUser }>('/api/v1/account/profile', {
        method: 'PATCH',
        body: JSON.stringify(bodyPayload),
      });
      if (res?.user) {
        fdbClient.syncUserProfile(res.user);
      }
      return true;
    }

    case 'uploadProfilePhoto': {
      if (!fdbFeatureFlags.isAllowed('allow_change_avatar')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止更换个人头像', isSlowMode: false } });
        return { photo: undefined };
      }
      const rawFile: File | Blob | undefined = p?.photo?.file || p?.photo;
      const videoBlob: Blob | undefined = p?.photo?.video instanceof Blob
        ? p.photo.video
        : (rawFile instanceof Blob && rawFile.type.startsWith('video/') ? rawFile : undefined);
      if (videoBlob && !fdbFeatureFlags.isAllowed('allow_video_avatar')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止上传动态视频头像', isSlowMode: false } });
        return { photo: undefined };
      }
      const imageBlob: Blob | undefined = rawFile instanceof Blob && !rawFile.type.startsWith('video/')
        ? rawFile
        : undefined;
      const videoStartTs = Number(p?.photo?.videoStartTs || 0);

      if (imageBlob || videoBlob) {
        let avatarUrl = '';
        let avatarVideoUrl = '';
        let avatarVideoFileId = '';

        if (videoBlob) {
          const isWebm = videoBlob.type.includes('webm')
            || (videoBlob instanceof File && /\.webm$/i.test(videoBlob.name));
          const trimExtraFields: Record<string, string | number | undefined> = {};
          if (typeof p?.photo?.videoTrimStartSec === 'number') {
            trimExtraFields.start_sec = p.photo.videoTrimStartSec;
          }
          if (typeof p?.photo?.videoTrimEndSec === 'number') {
            trimExtraFields.end_sec = p.photo.videoTrimEndSec;
          }
          if (typeof p?.photo?.videoCoverSec === 'number') {
            trimExtraFields.cover_sec = p.photo.videoCoverSec;
          }
          const uploadedVid = await fdbClient.uploadFile(
            videoBlob,
            isWebm ? 'avatar.webm' : 'avatar.mp4',
            'avatar',
            0,
            imageBlob,
            undefined,
            undefined,
            trimExtraFields,
          );
          avatarVideoUrl = uploadedVid.url;
          avatarVideoFileId = uploadedVid.file_id || '';
          avatarUrl = uploadedVid.poster_url || uploadedVid.thumb_url || '';
          if (!avatarUrl && imageBlob) {
            const uploadedImg = await fdbClient.uploadFile(imageBlob, 'avatar.jpg', 'avatar');
            avatarUrl = uploadedImg.url;
          }
          if (!avatarUrl) avatarUrl = avatarVideoUrl;
        } else if (imageBlob) {
          const uploaded = await fdbClient.uploadFile(imageBlob, 'avatar.jpg', 'avatar');
          avatarUrl = uploaded.url;
        }

        const effectiveStartTs = avatarVideoUrl ? videoStartTs : 0;
        const res = await fdbClient.apiFetch<{ user?: GoUser }>('/api/v1/account/profile', {
          method: 'PATCH',
          body: JSON.stringify({
            avatar_url: avatarUrl,
            avatar_video_url: avatarVideoUrl,
            video_file_id: avatarVideoFileId,
            video_start_ts: effectiveStartTs,
            has_video_avatar: Boolean(avatarVideoUrl),
          }),
        });
        if (res?.user) {
          const resolvedVideoUrl = res.user.avatar_video_url || avatarVideoUrl || '';
          const resolvedVideoFileId = res.user.video_file_id || avatarVideoFileId || '';
          const resolvedStartTs = res.user.video_start_ts ?? res.user.avatar_video_start_ts ?? effectiveStartTs;
          const userWithVideo: GoUser = {
            ...res.user,
            avatar_url: res.user.avatar_url || avatarUrl,
            avatar_video_url: resolvedVideoUrl,
            video_file_id: resolvedVideoFileId,
            video_start_ts: resolvedStartTs,
            avatar_video_start_ts: resolvedStartTs,
            has_video_avatar: Boolean(resolvedVideoUrl),
          };
          const wasServerTrimmed = typeof p?.photo?.videoTrimStartSec === 'number'
            || typeof p?.photo?.videoTrimEndSec === 'number';
          const synced = fdbClient.syncUserProfile(
            userWithVideo,
            imageBlob,
            wasServerTrimmed ? undefined : videoBlob,
          );
          const photoId = synced.user.avatarPhotoId || `av_${synced.user.id}_${Date.now()}`;
          return {
            photo: buildAvatarApiPhoto(photoId, resolvedVideoUrl || undefined, resolvedStartTs),
          };
        }
      }
      return { photo: undefined };
    }

    case 'fetchProfilePhotos': {
      const peer = p?.peer || p?.user;
      const peerId = String(
        peer?.id || (fdbClient.currentUser ? goUserIdToTgId(fdbClient.currentUser.uid) : ''),
      );
      const isGroup = peerId.startsWith('-')
        || peer?.type === 'chatTypeSuperGroup'
        || peer?.type === 'chatTypeChannel'
        || peer?.type === 'chatTypeBasicGroup';

      if (isGroup) {
        const groupId = tgIdToGoGroupId(peerId);
        let g = groupId ? fdbClient.groupsById.get(groupId) : undefined;
        if (!g && groupId) {
          const gRes = await fdbClient.apiFetch<{ group?: GoGroup } & Partial<GoGroup>>(
            `/api/v1/groups/${encodeURIComponent(groupId)}`,
          ).catch(() => undefined);
          const candidate = gRes?.group || gRes;
          if (candidate?.group_id) {
            g = candidate as GoGroup;
            fdbClient.groupsById.set(g.group_id, g);
          }
        }
        const chatFullPhoto = getGlobal().chats.fullInfoById[peerId]?.profilePhoto;
        if (g && (g.avatar_url || g.avatar_video_url || g.video_file_id || g.has_video_avatar)) {
          const videoAvatarUrl = resolveVideoAvatarUrl(g.avatar_video_url, g.video_file_id, g.avatar_url);
          const avatarPhotoId = String(peer?.avatarPhotoId || chatFullPhoto?.id || '')
            || resolveAvatarPhotoId('gav', peerId, g.avatar_photo_id, g.avatar_url || videoAvatarUrl, videoAvatarUrl);
          if (avatarPhotoId) {
            registerAvatarUrls(peerId, avatarPhotoId, g.avatar_url, videoAvatarUrl);
            const photo = buildAvatarApiPhoto(avatarPhotoId, videoAvatarUrl, g.video_start_ts ?? g.avatar_video_start_ts);
            if (photo) {
              return { photos: [photo], count: 1 };
            }
          }
        }
        if (chatFullPhoto) {
          return { photos: [chatFullPhoto], count: 1 };
        }
        return { photos: [], count: 0 };
      }

      const uid = peerId ? tgIdToGoUserId(peerId) : fdbClient.currentUser?.uid;
      if (!uid) return { photos: [], count: 0 };
      const res = await fdbClient.apiFetch<{ photos?: any[] }>(`/api/v1/users/${encodeURIComponent(uid)}/photos`).catch(() => ({ photos: [] }));
      const rawPhotos = Array.isArray(res?.photos) ? res.photos : [];
      const photos = rawPhotos.map((ph: any) => {
        const rawUrl = String(ph.url || '');
        const rawVideoUrl = resolveVideoAvatarUrl(ph.video_url || ph.avatar_video_url, ph.video_file_id, ph.is_video ? rawUrl : rawUrl) || '';
        const resolved = rawUrl && !isVideoAvatarUrl(rawUrl) ? resolveMediaUrl(rawUrl) : '';
        const resolvedVideo = rawVideoUrl ? resolveMediaUrl(rawVideoUrl) : '';
        const pid = String(ph.photo_id || `av_${uid}`);
        if (resolved) {
          registerMediaUrl(`photo${pid}`, resolved, 'image/jpeg');
          registerMediaUrl(`photo${pid}?size=c`, resolved, 'image/jpeg');
          registerMediaUrl(`photo${pid}?size=x`, resolved, 'image/jpeg');
          registerMediaUrl(`photo${pid}?size=m`, resolved, 'image/jpeg');
        }
        if (resolvedVideo) {
          const videoMime = resolvedVideo.split('?')[0].toLowerCase().endsWith('.webm')
            ? 'video/webm'
            : 'video/mp4';
          registerMediaUrl(`photo${pid}?size=u`, resolvedVideo, videoMime);
        }
        const startTs = Number(ph.video_start_ts || 0);
        return {
          mediaType: 'photo' as const,
          id: pid,
          date: isoToUnixSec(ph.created_at),
          sizes: [{ type: 'x' as const, width: 640, height: 640 }],
          ...(resolvedVideo ? {
            isVideo: true,
            videoSizes: [{
              type: 'u' as const,
              width: 640,
              height: 640,
              size: 0,
              videoStartTs: startTs,
            }],
          } : {}),
        };
      });

      const peerAvatarPhotoId = String(peer?.avatarPhotoId || '').trim();
      if (photos.length > 0) {
        const primaryIdx = Math.max(0, rawPhotos.findIndex((ph: any) => Boolean(ph?.is_primary)));
        const cachedUser = fdbClient.usersByUid.get(uid) || (fdbClient.currentUser?.uid === uid ? fdbClient.currentUser : undefined);
        if (cachedUser && !cachedUser.avatar_photo_id && rawPhotos[primaryIdx]?.photo_id) {
          cachedUser.avatar_photo_id = String(rawPhotos[primaryIdx].photo_id);
        }
        if (peerAvatarPhotoId) {
          const exactIdx = photos.findIndex((ph) => ph.id === peerAvatarPhotoId);
          if (exactIdx > 0) {
            const [matched] = photos.splice(exactIdx, 1);
            photos.unshift(matched);
          } else if (exactIdx === -1) {
            const primaryRaw = rawPhotos[primaryIdx];
            const realDbPid = photos[primaryIdx].id;
            avatarPhotoAliasToDbId.set(peerAvatarPhotoId, realDbPid);
            const rawUrl = String(primaryRaw?.url || '');
            const rawVideoUrl = resolveVideoAvatarUrl(
              primaryRaw?.video_url || primaryRaw?.avatar_video_url,
              primaryRaw?.video_file_id,
              primaryRaw?.is_video ? rawUrl : rawUrl,
            ) || '';
            registerAvatarUrls(peerId, peerAvatarPhotoId, rawUrl || undefined, rawVideoUrl || undefined);
            photos[primaryIdx] = { ...photos[primaryIdx], id: peerAvatarPhotoId };
            if (primaryIdx > 0) {
              const [primaryPhoto] = photos.splice(primaryIdx, 1);
              photos.unshift(primaryPhoto);
            }
          }
        }
      }
      return { photos, count: photos.length };
    }

    case 'updateProfilePhoto': {
      if (!fdbFeatureFlags.isAllowed('allow_change_avatar')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁止更换个人头像', isSlowMode: false } });
        return false;
      }
      const uid = fdbClient.currentUser?.uid;
      const rawPhotoId = String(p?.photo?.id || p?.id || '');
      const photoId = avatarPhotoAliasToDbId.get(rawPhotoId) || rawPhotoId;
      if (uid && photoId) {
        const res = await fdbClient.apiFetch<{
          avatar_photo_id?: string;
          avatar_url?: string;
          video_file_id?: string;
          avatar_video_url?: string;
          video_start_ts?: number;
          avatar_video_start_ts?: number;
          user?: GoUser;
        }>(
          `/api/v1/users/${encodeURIComponent(uid)}/photos/${encodeURIComponent(photoId)}/primary`,
          { method: 'PUT' },
        ).catch(() => undefined);
        const nextAvatarUrl = res?.avatar_url ?? res?.user?.avatar_url;
        if (nextAvatarUrl !== undefined && fdbClient.currentUser) {
          const nextPhotoId = res?.avatar_photo_id ?? res?.user?.avatar_photo_id ?? photoId;
          const nextVideoFileId = res?.video_file_id ?? res?.user?.video_file_id ?? '';
          const nextVid = resolveVideoAvatarUrl(
            res?.avatar_video_url ?? res?.user?.avatar_video_url,
            nextVideoFileId,
            nextAvatarUrl,
          ) || '';
          const nextStartTs = Number(
            res?.video_start_ts
            ?? res?.avatar_video_start_ts
            ?? res?.user?.video_start_ts
            ?? res?.user?.avatar_video_start_ts
            ?? 0,
          );
          fdbClient.syncUserProfile({
            uid,
            avatar_photo_id: nextPhotoId,
            avatar_url: nextAvatarUrl,
            avatar_video_url: nextVid,
            video_file_id: nextVideoFileId,
            video_start_ts: nextVid ? nextStartTs : 0,
            avatar_video_start_ts: nextVid ? nextStartTs : 0,
            has_video_avatar: Boolean(nextVid),
          });
        }
      }
      return true;
    }

    case 'deleteProfilePhotos': {
      const uid = fdbClient.currentUser?.uid;
      const photos: any[] = Array.isArray(args[0])
        ? args[0]
        : (Array.isArray(p?.photos) ? p.photos : (p?.id ? [p] : []));
      if (uid) {
        let lastAvatar: string | undefined;
        let lastAvatarPhotoId = '';
        let lastVideoFileId = '';
        let lastAvatarVideoUrl = '';
        let lastVideoStartTs = 0;
        for (const ph of photos) {
          const rawPid = String(ph?.id || '');
          const pid = avatarPhotoAliasToDbId.get(rawPid) || rawPid;
          if (!pid) continue;
          const res = await fdbClient.apiFetch<{
            avatar_photo_id?: string;
            avatar_url?: string;
            video_file_id?: string;
            avatar_video_url?: string;
            video_start_ts?: number;
            avatar_video_start_ts?: number;
            user?: GoUser;
          }>(
            `/api/v1/users/${encodeURIComponent(uid)}/photos/${encodeURIComponent(pid)}`,
            { method: 'DELETE' },
          ).catch(() => undefined);
          if (res) {
            if (rawPid && rawPid !== pid) avatarPhotoAliasToDbId.delete(rawPid);
            lastAvatar = res.avatar_url ?? res.user?.avatar_url ?? '';
            lastAvatarPhotoId = res.avatar_photo_id ?? res.user?.avatar_photo_id ?? '';
            lastVideoFileId = res.video_file_id ?? res.user?.video_file_id ?? '';
            lastAvatarVideoUrl = resolveVideoAvatarUrl(
              res.avatar_video_url ?? res.user?.avatar_video_url,
              lastVideoFileId,
              lastAvatar,
            ) || '';
            lastVideoStartTs = Number(
              res.video_start_ts
              ?? res.avatar_video_start_ts
              ?? res.user?.video_start_ts
              ?? res.user?.avatar_video_start_ts
              ?? 0,
            );
          }
        }
        if (lastAvatar !== undefined && fdbClient.currentUser) {
          fdbClient.syncUserProfile({
            uid,
            avatar_photo_id: lastAvatarPhotoId,
            avatar_url: lastAvatar,
            avatar_video_url: lastAvatarVideoUrl,
            video_file_id: lastVideoFileId,
            video_start_ts: lastAvatarVideoUrl ? lastVideoStartTs : 0,
            avatar_video_start_ts: lastAvatarVideoUrl ? lastVideoStartTs : 0,
            has_video_avatar: Boolean(lastAvatarVideoUrl),
          });
        }
      }
      return true;
    }

    case 'fetchAuthorizations': {
      const [res, ttlRes] = await Promise.all([
        fdbClient.apiFetch<{ sessions?: GoUserSession[]; ttl_days?: number; current_session_id?: string }>('/api/v1/account/sessions')
          .catch(() => ({ sessions: [], ttl_days: undefined, current_session_id: undefined })),
        fdbClient.apiFetch<{ ttl_days?: number }>('/api/v1/account/sessions/ttl')
          .catch(() => undefined),
      ]);
      const serverCurrentSid = String(res?.current_session_id || '').trim();
      if (serverCurrentSid) {
        fdbClient.sessionId = serverCurrentSid;
      }
      const resolvedCurrentSid = serverCurrentSid || String(fdbClient.sessionId || '').trim();
      const authorizations: Record<string, any> = {};
      (res?.sessions || []).forEach((s) => {
        const mapped = mapGoSessionToApiSession(s, resolvedCurrentSid);
        authorizations[mapped.hash] = mapped;
      });
      const resolvedTtl = Number(ttlRes?.ttl_days ?? res?.ttl_days ?? 365);
      return { authorizations, ttlDays: Number.isFinite(resolvedTtl) && resolvedTtl > 0 ? resolvedTtl : 365 };
    }

    case 'changeSessionTtl': {
      const ttlDays = Math.floor(Number(p?.days ?? p?.ttlDays ?? p?.ttl_days ?? args[0] ?? 0));
      if (!Number.isFinite(ttlDays) || ttlDays <= 0) return false;
      await fdbClient.apiFetch('/api/v1/account/sessions/ttl', {
        method: 'PUT',
        body: JSON.stringify({ ttl_days: ttlDays }),
      });
      return true;
    }

    case 'changeSessionSettings': {
      const hash = String(p?.hash || '').trim();
      const targetSid = hash === '0'
        ? String(fdbClient.sessionId || '').trim()
        : hash;
      if (!targetSid || targetSid === '0') {
        return false;
      }
      const body: Record<string, any> = {};
      if (p?.isConfirmed !== undefined) body.confirmed = Boolean(p.isConfirmed);
      if (p?.areCallsEnabled !== undefined) body.calls_enabled = Boolean(p.areCallsEnabled);
      if (p?.areSecretChatsEnabled !== undefined) body.secret_chats_enabled = Boolean(p.areSecretChatsEnabled);
      await fdbClient.apiFetch(`/api/v1/account/sessions/${encodeURIComponent(targetSid)}`, {
        method: 'PATCH',
        body: JSON.stringify(body),
      });
      return true;
    }

    case 'terminateAuthorization': {
      const hash = String(args[0] || p?.hash || '');
      if (hash && hash !== '0') {
        await fdbClient.apiFetch(`/api/v1/account/sessions/${encodeURIComponent(hash)}`, {
          method: 'DELETE',
        });
      }
      return true;
    }

    case 'terminateAllAuthorizations': {
      await fdbClient.apiFetch('/api/v1/account/sessions/revoke-others', { method: 'POST' });
      return true;
    }

    // --- 1v1 MTProto Voice Calls (Web <-> Native Android/iOS/Windows via vibecalls) + WebRTC Fallback ---
    case 'createPhoneCallState': {
      phoneCallCreateState({
        isOutgoing: Boolean(p?.isOutgoing),
        shouldUseSctp: p?.shouldUseSctp ?? true,
      });
      return true;
    }

    case 'setPhoneCallSctpEnabled': {
      phoneCallSetSctpEnabled(Boolean(args[0] ?? p));
      return true;
    }

    case 'destroyPhoneCallState': {
      phoneCallDestroyState();
      return true;
    }

    case 'requestPhoneCall': {
      return phoneCallRequestDh(p);
    }

    case 'acceptPhoneCall': {
      return phoneCallAcceptDh(p);
    }

    case 'confirmPhoneCall': {
      return phoneCallConfirmDh(p);
    }

    case 'verifyPhoneCallKeyFingerprint': {
      phoneCallVerifyFingerprint(p);
      return true;
    }

    case 'encodePhoneCallData': {
      return phoneCallEncodeData(p);
    }

    case 'decodePhoneCallData': {
      return phoneCallDecodeData(p);
    }

    case 'drainPhoneCallSignalingData': {
      return phoneCallDrainSignaling();
    }

    case 'fetchDhConfig': {
      try {
        const res = await fdbClient.apiFetch<{
          g?: number;
          p?: string | number[];
          p_b64?: string;
          random?: string | number[];
          random_b64?: string;
        }>('/api/v1/calls/mtproto/dh-config');
        const pBytes = decodeBase64OrBytes(res?.p ?? res?.p_b64);
        const randBytes = decodeBase64OrBytes(res?.random ?? res?.random_b64);
        if (res?.g && pBytes?.length && randBytes?.length) {
          return {
            g: Number(res.g),
            p: pBytes,
            random: randBytes,
          };
        }
      } catch {
        // Fallback when MTProto call bridge is not active on this node
      }
      return undefined;
    }

    case 'fetchCallConfig': {
      return { shouldUseSctp: true };
    }

    case 'requestCall': {
      const user: ApiUser | undefined = p?.user;
      const isVideo = Boolean(p?.isVideo);
      if (isVideo ? !fdbFeatureFlags.isAllowed('allow_video_call') : !fdbFeatureFlags.isAllowed('allow_voice_call')) {
        fdbClient.emit({
          '@type': 'error',
          error: {
            message: isVideo ? '管理员已关闭视频通话功能' : '当前仅管理员可发起语音呼叫',
            isSlowMode: false,
          },
        });
        return undefined;
      }
      if (!user?.id) return undefined;
      const targetUid = tgIdToGoUserId(user.id);
      if (!targetUid) return undefined;

      // Primary path: MTProto / vibecalls bridge (works across Web <-> Web AND Web Admin <-> Android/iOS/Windows!)
      const gAHash: number[] | undefined = Array.isArray(p?.gAHash) ? p.gAHash : undefined;
      if (gAHash && gAHash.length > 0 && !isVideo) {
        try {
          const res = await fdbClient.apiFetch<{ call?: any; phone_call?: any }>('/api/v1/calls/mtproto/request', {
            method: 'POST',
            body: JSON.stringify({
              target_uid: targetUid,
              user_uid: targetUid,
              g_a_hash: bytesToBase64(gAHash),
              g_a_hash_b64: bytesToBase64(gAHash),
              g_a_hash_bytes: gAHash,
              is_video: false,
              video: false,
              protocol: {
                min_layer: 65,
                max_layer: 92,
                udp_p2p: true,
                udp_reflector: true,
                library_versions: ['13.0.0'],
              },
            }),
          });
          const rawCall = res?.call || res?.phone_call || res;
          const mapped = mapServerPhoneCallToApiPhoneCall(rawCall);
          if (mapped) {
            fdbClient.emit({
              '@type': 'updatePhoneCall',
              call: mapped,
            });
            return true;
          }
        } catch (err: any) {
          if (!(err instanceof FdbApiError && err.status === 404)) {
            fdbClient.showToast(err?.message || '发起语音通话失败，请稍后重试');
            return undefined;
          }
          // Fall through to legacy WebRTC call overlay ONLY when MTProto endpoint returns 404
        }
      }

      lastWebRtcCallStartAt = Date.now();
      void webrtcCallManager.startCall(
        targetUid,
        user.id,
        user.firstName || user.usernames?.[0]?.username || targetUid,
        isVideo,
      );
      return { handledByWebRtc: true };
    }

    case 'acceptCall': {
      const call = p?.call;
      const gB: number[] | undefined = Array.isArray(p?.gB) ? p.gB : undefined;
      if (!call?.id || !gB?.length) return undefined;
      const callPathId = encodeURIComponent(String(call.id));
      try {
        const res = await fdbClient.apiFetch<{ call?: any; phone_call?: any }>(`/api/v1/calls/mtproto/${callPathId}/accept`, {
          method: 'POST',
          body: JSON.stringify({
            g_b_b64: bytesToBase64(gB),
          }),
        });
        const rawCall = res?.call || res?.phone_call || res;
        const mapped = mapServerPhoneCallToApiPhoneCall(rawCall);
        if (mapped) {
          fdbClient.emit({
            '@type': 'updatePhoneCall',
            call: mapped,
          });
        }
        return true;
      } catch {
        return undefined;
      }
    }

    case 'confirmCall': {
      const call = p?.call;
      const gA: number[] | undefined = Array.isArray(p?.gA) ? p.gA : undefined;
      const rawFp = String(p?.keyFingerprint ?? '0').trim();
      if (!call?.id || !gA?.length) return undefined;
      const callPathId = encodeURIComponent(String(call.id));
      // Preserve exact 64-bit signed integer in JSON for Go's int64 decoder without JS float rounding
      const fpLiteral = /^-?\d+$/.test(rawFp) ? rawFp : '0';
      const bodyStr = `{"g_a_b64":${JSON.stringify(bytesToBase64(gA))},"key_fingerprint":${fpLiteral}}`;
      try {
        const res = await fdbClient.apiFetch<{ call?: any; phone_call?: any }>(`/api/v1/calls/mtproto/${callPathId}/confirm`, {
          method: 'POST',
          body: bodyStr,
        });
        const rawCall = res?.call || res?.phone_call || res;
        const mapped = mapServerPhoneCallToApiPhoneCall(rawCall);
        if (mapped) {
          fdbClient.emit({
            '@type': 'updatePhoneCall',
            call: mapped,
          });
        }
        return true;
      } catch {
        return undefined;
      }
    }

    case 'receivedCall': {
      const call = p?.call;
      if (!call?.id) return false;
      const callPathId = encodeURIComponent(String(call.id));
      await fdbClient.apiFetch(`/api/v1/calls/mtproto/${callPathId}/received`, {
        method: 'POST',
        body: '{}',
      }).catch(() => undefined);
      return true;
    }

    case 'sendSignalingData': {
      const call = p?.call;
      const data: number[] | undefined = Array.isArray(p?.data) ? p.data : undefined;
      if (!call?.id || !data?.length) return false;
      const callPathId = encodeURIComponent(String(call.id));
      await fdbClient.apiFetch(`/api/v1/calls/mtproto/${callPathId}/signaling`, {
        method: 'POST',
        body: JSON.stringify({
          data_b64: bytesToBase64(data),
        }),
      }).catch(() => undefined);
      return true;
    }

    case 'discardCall': {
      const call = p?.call;
      if (call?.id) {
        const callPathId = encodeURIComponent(String(call.id));
        await fdbClient.apiFetch(`/api/v1/calls/mtproto/${callPathId}/discard`, {
          method: 'POST',
          body: JSON.stringify({
            reason: p?.isBusy ? 'busy' : 'hangup',
            duration: Number(call.duration || 0),
          }),
        }).catch(() => undefined);
      }
      // Never kill a WebRTC overlay that was just initiated by requestCall fallback/video handoff
      if (webrtcCallManager.getState() && (Date.now() - lastWebRtcCallStartAt) > 2500) {
        webrtcCallManager.hangUp();
      }
      return true;
    }

    case 'setCallRating': {
      return true;
    }

    // --- Channel Views & Post Comments ---
    case 'incrementMessageViews': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const ids: number[] = p?.ids || [];
      if (peer && ids.length) {
        const goIds = ids.map((n) => tgMsgNumToGoId(chat.id, n)).filter(Boolean);
        if (goIds.length) {
          void fdbClient.apiFetch('/api/v1/channels/views', {
            method: 'POST',
            body: JSON.stringify({
              channel_id: peer.channelId,
              message_ids: goIds,
            }),
          }).catch(() => undefined);
        }
      }
      return undefined;
    }

    case 'fetchMessageViews': {
      const chat: ApiChat = p?.chat;
      const ids: number[] = p?.ids || [];
      const chatMap = chat?.id ? fdbClient.messagesByChatTgId.get(chat.id) : undefined;
      return {
        viewsInfo: ids.map((id) => ({
          id,
          views: chatMap?.get(id)?.viewsCount || 1,
          forwards: 0,
        })),
      };
    }

    case 'fetchDiscussionMessage': {
      if (!fdbFeatureFlags.isAllowed('allow_channel_comments')) {
        return undefined;
      }
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const goMsgId = chat?.id && messageId ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!peer || !goMsgId) return undefined;
      const res = await fdbClient.apiFetch<{ comments?: any[] }>(
        `/api/v1/channels/${encodeURIComponent(peer.channelId)}/posts/${encodeURIComponent(goMsgId)}/comments`,
      ).catch(() => ({ comments: [] }));
      const messages: ApiMessage[] = (res?.comments || []).map((c) => ({
        id: goMsgIdToTgNum(chat.id, `cmt_${c.comment_id}`, c.created_at),
        chatId: chat.id,
        content: { text: { text: String(c.text || '') } },
        date: isoToUnixSec(c.created_at),
        isOutgoing: c.from_uid === fdbClient.currentUser?.uid,
        senderId: c.from_uid ? goUserIdToTgId(c.from_uid) : undefined,
      }));
      return {
        chatId: chat.id,
        threadId: messageId,
        messages,
        topMessages: [],
        threadInfo: {
          isCommentsInfo: false,
          chatId: chat.id,
          threadId: messageId,
          fromChannelId: chat.id,
          fromMessageId: messageId,
          messagesCount: messages.length,
        },
        threadReadState: {
          unreadCount: 0,
        },
        lastMessageId: messages[messages.length - 1]?.id,
        topMessageId: messageId,
      };
    }

    case 'fetchPeerColors': {
      return buildOfficialPeerColors();
    }

    // ==================== v3.3.0 Official Telegram Web A 12-Feature Parity ====================

    // 1. Multi-Admin Rights, Owner Transfer, Hidden Members, Channel Signatures & Join Requests
    case 'updateChatAdmin': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const targetUid = p?.user?.id ? tgIdToGoUserId(p.user.id) : undefined;
      if (groupId && targetUid) {
        const normalizedRights = mapApiAdminRightsToServer(p?.adminRights);
        const hasAnyRight = Object.values(normalizedRights).some(Boolean);
        const body: Record<string, any> = {
          role: hasAnyRight ? 'admin' : 'member',
          admin_rights: normalizedRights,
        };
        const hasExplicitTitle = (p?.rank !== undefined && p?.rank !== null)
          || (p?.customTitle !== undefined && p?.customTitle !== null);
        if (hasExplicitTitle) {
          body.custom_title = String(p?.rank ?? p?.customTitle);
        }
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/admins/${encodeURIComponent(targetUid)}`, {
          method: 'PUT',
          body: JSON.stringify(body),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'fetchTwoFactorStatus': {
      const res = await fdbClient.apiFetch<{
        enabled?: boolean;
        has_password?: boolean;
        hint?: string;
      }>('/api/v1/account/2fa').catch(() => undefined);
      return {
        enabled: Boolean(res?.enabled ?? res?.has_password),
        hint: String(res?.hint || ''),
      };
    }

    case 'updateTwoFactorPassword': {
      const res = await fdbClient.apiFetch<any>('/api/v1/account/2fa', {
        method: 'POST',
        body: JSON.stringify({
          current_password: String(p?.currentPassword || p?.current_password || ''),
          new_password: String(p?.newPassword || p?.new_password || ''),
          hint: String(p?.hint || ''),
          ...(p?.disable ? { disable: true } : {}),
        }),
      });
      return res ?? true;
    }

    case 'fetchFutureCreatorAfterLeave': {
      const groupId = tgIdToGoGroupId(p?.chat?.id || p?.peer?.id);
      if (!groupId) return undefined;
      const res = await fdbClient.apiFetch<{ user?: GoUser }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/future-creator`,
      ).catch(() => undefined);
      if (!res?.user?.uid) return undefined;
      fdbClient.usersByUid.set(res.user.uid, res.user);
      const mapped = mapGoUserToApiUser(res.user, fdbClient.currentUser?.uid);
      fdbClient.emit({
        '@type': 'updateUser',
        id: mapped.user.id,
        user: mapped.user,
        fullInfo: mapped.fullInfo,
      });
      return mapped.user;
    }

    case 'verifyTransferOwnership': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const newOwnerUid = p?.user?.id ? tgIdToGoUserId(p.user.id) : undefined;
      if (!groupId || !newOwnerUid) return undefined;
      try {
        const status = await fdbClient.apiFetch<{ enabled?: boolean; has_password?: boolean }>('/api/v1/account/2fa');
        if (status && (status.enabled === false || status.has_password === false)) {
          return { errorMessage: 'PASSWORD_MISSING' };
        }
        if (status && (status.enabled === true || status.has_password === true)) {
          return { canTransfer: true };
        }
      } catch {
        // fallback to server preflight below
      }
      try {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/transfer-owner`, {
          method: 'POST',
          body: JSON.stringify({ new_owner_uid: newOwnerUid, password: '' }),
        });
        return { canTransfer: true };
      } catch (err: any) {
        const errCode = String(err?.code || err?.data?.code || err?.data?.error || err?.message || '').toUpperCase();
        if (errCode.includes('PASSWORD_HASH_INVALID')) {
          return { canTransfer: true };
        }
        if (errCode.includes('PASSWORD_MISSING') || errCode.includes('SESSION_PASSWORD_NEEDED')) {
          return { errorMessage: 'PASSWORD_MISSING' };
        }
        return { errorMessage: err?.message || 'TRANSFER_FAILED' };
      }
    }

    case 'editChatCreator': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const newOwnerUid = p?.user?.id ? tgIdToGoUserId(p.user.id) : undefined;
      if (!groupId || !newOwnerUid) return false;
      const password = String(p?.password || '');
      try {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/transfer-owner`, {
          method: 'POST',
          body: JSON.stringify({
            new_owner_uid: newOwnerUid,
            password,
          }),
        });
        const cached = fdbClient.groupsById.get(groupId);
        if (cached) {
          cached.owner_uid = newOwnerUid;
          if (fdbClient.currentUser?.uid && cached.owner_uid !== fdbClient.currentUser.uid) {
            cached.my_role = 'admin';
          }
          const { chat } = mapGoGroupToApiChat(cached, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
        }
        return true;
      } catch (err: any) {
        const errCode = String(err?.code || err?.data?.code || err?.data?.error || err?.message || '').toUpperCase();
        if (errCode.includes('PASSWORD_MISSING') || errCode.includes('SESSION_PASSWORD_NEEDED')) {
          fdbClient.emit({
            '@type': 'error',
            error: { message: '请先开启账号二步验证密码后再转让群主', isSlowMode: false },
          });
          return { error: 'PASSWORD_MISSING' };
        }
        if (errCode.includes('PASSWORD_HASH_INVALID')) {
          fdbClient.emit({
            '@type': 'error',
            error: { message: '二步验证密码错误，请重新输入', isSlowMode: false },
          });
          return { error: 'PASSWORD_HASH_INVALID' };
        }
        fdbClient.emit({
          '@type': 'error',
          error: { message: err?.message || '转让群主失败', isSlowMode: false },
        });
        return { error: err?.message || 'TRANSFER_FAILED' };
      }
    }

    case 'toggleParticipantsHidden': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({ participants_hidden: Boolean(p?.isEnabled) }),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'toggleSignatures': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const signaturesEnabled = Boolean(p?.areSignaturesEnabled ?? p?.isEnabled);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({
            signatures_enabled: signaturesEnabled,
            ...(p?.areProfilesEnabled !== undefined ? { signature_profiles_enabled: Boolean(p.areProfilesEnabled) } : {}),
          }),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'toggleJoinRequest': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({ join_request_required: Boolean(p?.isEnabled) }),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'hideChatJoinRequest': {
      if (!fdbFeatureFlags.isAllowed('allow_group_join_requests')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用入群审批功能', isSlowMode: false } });
        return false;
      }
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      const userUid = p?.user?.id ? tgIdToGoUserId(p.user.id) : undefined;
      if (groupId && userUid) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/join-requests/review`, {
          method: 'POST',
          body: JSON.stringify({ user_uid: userUid, approve: Boolean(p?.isApproved) }),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'hideAllChatJoinRequests': {
      if (!fdbFeatureFlags.isAllowed('allow_group_join_requests')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用入群审批功能', isSlowMode: false } });
        return false;
      }
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/join-requests/review`, {
          method: 'POST',
          body: JSON.stringify({ all: true, approve: Boolean(p?.isApproved) }),
        }).catch(() => undefined);
      }
      return true;
    }

    // 2. Multi-Link Group Invites & Importers
    case 'fetchExportedChatInvites': {
      if (!fdbFeatureFlags.isAllowed('allow_group_invite_link')) {
        return { invites: [] };
      }
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      if (!groupId) return { invites: [] };
      const isRevoked = Boolean(p?.isRevoked);
      const res = await fdbClient.apiFetch<{ invites?: any[] }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/invites?revoked=${isRevoked ? 'true' : 'false'}`,
      ).catch(() => ({ invites: [] }));
      const baseOrigin = getInviteLinkOrigin();
      const invites = (res?.invites || []).map((inv: any) => mapGoGroupInviteToApiExportedInvite(inv, baseOrigin));
      return { invites };
    }

    case 'editExportedChatInvite': {
      if (!fdbFeatureFlags.isAllowed('allow_group_invite_link') || !fdbFeatureFlags.isAllowed('allow_multi_invites')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用多链接群邀请管理', isSlowMode: false } });
        return undefined;
      }
      if (p?.isRequestNeeded && !fdbFeatureFlags.isAllowed('allow_group_join_requests')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用入群审批链接', isSlowMode: false } });
        return undefined;
      }
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      const originalLink = String(p?.link || '').trim();
      const slug = originalLink.split('/').pop() || '';
      if (!groupId || !slug) return undefined;
      const res = await fdbClient.apiFetch<{ invite?: any }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/invites/${encodeURIComponent(slug)}`,
        {
          method: 'PATCH',
          body: JSON.stringify({
            ...(p?.title !== undefined ? { title: p.title } : {}),
            ...(p?.usageLimit !== undefined ? { usage_limit: Number(p.usageLimit) } : {}),
            ...(p?.expireDate !== undefined ? { expire_date: Number(p.expireDate) } : {}),
            ...(p?.isRequestNeeded !== undefined ? { request_needed: Boolean(p.isRequestNeeded) } : {}),
            ...(p?.isRevoked !== undefined ? { is_revoked: Boolean(p.isRevoked) } : {}),
          }),
        },
      ).catch(() => undefined);
      if (!res?.invite) return undefined;
      const baseOrigin = getInviteLinkOrigin();
      const newInvite = mapGoGroupInviteToApiExportedInvite({
        ...res.invite,
        ...(p?.isRevoked !== undefined && res.invite.is_revoked === undefined
          ? { is_revoked: Boolean(p.isRevoked) }
          : {}),
      }, baseOrigin);
      const oldInvite: ApiExportedInvite = {
        ...newInvite,
        link: originalLink || newInvite.link,
        isRevoked: false,
      };
      return { oldInvite, newInvite };
    }

    case 'deleteExportedChatInvite': {
      if (!fdbFeatureFlags.isAllowed('allow_group_invite_link') || !fdbFeatureFlags.isAllowed('allow_multi_invites')) {
        return false;
      }
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      const slug = String(p?.link || '').split('/').pop() || '';
      if (groupId && slug) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/invites/${encodeURIComponent(slug)}`, {
          method: 'DELETE',
        }).catch(() => undefined);
      }
      return true;
    }

    case 'deleteRevokedExportedChatInvites': {
      if (!fdbFeatureFlags.isAllowed('allow_group_invite_link') || !fdbFeatureFlags.isAllowed('allow_multi_invites')) {
        return false;
      }
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/invites/revoked`, {
          method: 'DELETE',
        }).catch(() => undefined);
      }
      return true;
    }

    case 'fetchChatInviteImporters': {
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      if (!groupId) return { importers: [], users: [] };
      const isRequested = Boolean(p?.isRequested);
      if (isRequested) {
        if (!fdbFeatureFlags.isAllowed('allow_group_join_requests')) {
          return { importers: [], users: [] };
        }
        const res = await fdbClient.apiFetch<{ requests?: any[] }>(
          `/api/v1/groups/${encodeURIComponent(groupId)}/join-requests?status=pending`,
        ).catch(() => ({ requests: [] }));
        const users: ApiUser[] = [];
        const importers = (res?.requests || []).map((r: any) => {
          const u: GoUser = { uid: r.user_uid, username: r.username || r.user_uid, nickname: r.nickname || r.username || r.user_uid, avatar_url: r.avatar_url, bio: r.bio, role: 'member' };
          fdbClient.usersByUid.set(u.uid, u);
          const mapped = mapGoUserToApiUser(u, fdbClient.currentUser?.uid);
          users.push(mapped.user);
          return { userId: mapped.user.id, date: isoToUnixSec(r.created_at), about: r.bio || undefined };
        });
        return { importers, users };
      }
      if (!fdbFeatureFlags.isAllowed('allow_group_invite_link')) {
        return { importers: [], users: [] };
      }
      const slug = String(p?.link || '').split('/').pop() || '';
      if (!slug) return { importers: [], users: [] };
      const res = await fdbClient.apiFetch<{ importers?: any[] }>(
        `/api/v1/groups/${encodeURIComponent(groupId)}/invites/${encodeURIComponent(slug)}/importers`,
      ).catch(() => ({ importers: [] }));
      const users: ApiUser[] = [];
      const importers = (res?.importers || []).map((im: any) => {
        const u: GoUser = { uid: im.user_uid, username: im.username || im.user_uid, nickname: im.nickname || im.username || im.user_uid, avatar_url: im.avatar_url, role: 'member' };
        fdbClient.usersByUid.set(u.uid, u);
        const mapped = mapGoUserToApiUser(u, fdbClient.currentUser?.uid);
        users.push(mapped.user);
        return { userId: mapped.user.id, date: isoToUnixSec(im.joined_at) };
      });
      return { importers, users };
    }

    // 3. Zero-Wall Built-in & Saved GIFs
    case 'fetchSavedGifs':
    case 'searchGifs': {
      if (fnName === 'searchGifs' && (!fdbFeatureFlags.isAllowed('allow_gif_search') || !fdbFeatureFlags.isAllowed('allow_stickers_and_gif'))) {
        return { gifs: [], nextOffset: undefined };
      }
      if (fnName === 'fetchSavedGifs' && !fdbFeatureFlags.isAllowed('allow_stickers_and_gif')) {
        return { hash: '0', gifs: [] };
      }
      const q = fnName === 'searchGifs' ? String(p?.query || '').trim() : '';
      let rawList: any[] = [];
      if (fnName === 'searchGifs') {
        const res = await fdbClient.apiFetch<{ gifs?: any[]; items?: any[] }>(
          `/api/v1/gifs/search?q=${encodeURIComponent(q)}`,
        ).catch(() => ({} as { gifs?: any[]; items?: any[] }));
        rawList = Array.isArray(res?.gifs) ? res.gifs : (Array.isArray(res?.items) ? res.items : []);
      } else {
        // Fetch both user's saved GIFs AND the full curated built-in catalog so the panel is always populated cleanly
        const [savedRes, builtinRes] = await Promise.all([
          fdbClient.apiFetch<{ gifs?: any[]; items?: any[] }>('/api/v1/gifs/saved')
            .catch(() => ({} as { gifs?: any[]; items?: any[] })),
          fdbClient.apiFetch<{ gifs?: any[]; items?: any[] }>('/api/v1/gifs/search?q=')
            .catch(() => ({} as { gifs?: any[]; items?: any[] })),
        ]);
        const savedList = Array.isArray(savedRes?.gifs) ? savedRes.gifs : (Array.isArray(savedRes?.items) ? savedRes.items : []);
        const builtinList = Array.isArray(builtinRes?.gifs) ? builtinRes.gifs : (Array.isArray(builtinRes?.items) ? builtinRes.items : []);
        const seenIds = new Set<string>();
        const pushUnique = (item: any) => {
          const gid = String(item?.gif_id || item?.id || item?.file_id || '').trim();
          const rawUrl = String(item?.url || '').trim();
          if (!gid || !rawUrl || seenIds.has(gid)) return;
          seenIds.add(gid);
          rawList.push(item);
        };
        savedList.forEach(pushUnique);
        builtinList.forEach(pushUnique);
      }

      const gifs = rawList
        .filter((g: any) => Boolean(String(g?.url || '').trim()))
        .map((g: any) => {
          const gid = String(g.gif_id || g.id || g.file_id || '');
          const rawUrl = String(g.url || '').trim();
          const resolved = resolveMediaUrl(rawUrl);
          const rawThumb = String(g.thumb_url || g.poster_url || '').trim();
          const resolvedThumb = rawThumb ? resolveMediaUrl(rawThumb) : '';
          const lowerPath = resolved.split('?')[0].toLowerCase();
          const rawMime = String(g.mime_type || '').toLowerCase();
          const isVideoMime = rawMime.startsWith('video/')
            || (!rawMime && (lowerPath.endsWith('.mp4') || lowerPath.endsWith('.webm')));
          const finalMime = isVideoMime ? (rawMime || 'video/mp4') : (rawMime || 'image/gif');
          const ext = finalMime.includes('mp4') ? 'mp4' : (finalMime.includes('webm') ? 'webm' : 'gif');
          const fileName = String(g.file_name || g.title || `${gid}.${ext}`);
          const width = Number(g.width || 240);
          const height = Number(g.height || 180);
          const sizeBytes = Number(g.size_bytes || 4096);

          if (resolved) {
            registerMediaUrl(`document${gid}`, resolved, finalMime);
            if (isVideoMime) {
              registerDirectStreamUrl(`document${gid}`, resolved);
            }
            const previewUrl = resolvedThumb || resolved;
            const previewMime = resolvedThumb ? (isVideoMime ? 'image/jpeg' : finalMime) : finalMime;
            registerMediaUrl(`document${gid}?size=m`, previewUrl, previewMime);
            registerMediaUrl(`document${gid}?size=x`, previewUrl, previewMime);
          }
          gifMetaRegistry.set(gid, {
            file_id: g.file_id ? String(g.file_id) : undefined,
            url: resolved,
            raw_url: rawUrl,
            thumb_url: rawThumb || undefined,
            poster_url: (g.poster_url || rawThumb || undefined) as string | undefined,
            mime_type: finalMime,
            width,
            height,
            size_bytes: sizeBytes,
            file_name: fileName,
          });
          return {
            mediaType: 'video' as const,
            id: gid,
            mimeType: finalMime,
            duration: Math.max(1, Math.round(Number(g.duration_ms || 2000) / 1000)),
            fileName,
            size: sizeBytes,
            width,
            height,
            isGif: true,
            noSound: true,
            supportsStreaming: isVideoMime,
          };
        });
      return fnName === 'searchGifs'
        ? { gifs, nextOffset: '' }
        : { hash: `fdb_gifs_${gifs.length}_${gifs[0]?.id || ''}`, gifs };
    }

    case 'saveGif': {
      const video = p?.gif;
      const gid = String(video?.id || '');
      if (gid) {
        if (p?.shouldUnsave) {
          await fdbClient.apiFetch(`/api/v1/gifs/saved/${encodeURIComponent(gid)}`, { method: 'DELETE' }).catch(() => undefined);
        } else {
          const meta = gifMetaRegistry.get(gid);
          const reg = mediaUrlRegistry.get(`document${gid}`);
          const targetUrl = meta?.raw_url || meta?.url || reg?.url || '';
          if (targetUrl) {
            await fdbClient.apiFetch('/api/v1/gifs/saved', {
              method: 'POST',
              body: JSON.stringify({
                gif_id: gid,
                file_id: meta?.file_id || undefined,
                title: video?.fileName || meta?.file_name || gid,
                url: targetUrl,
                thumb_url: meta?.thumb_url || undefined,
                mime_type: video?.mimeType || meta?.mime_type || reg?.mimeType || 'video/mp4',
                is_animated: true,
                width: video?.width || meta?.width || 240,
                height: video?.height || meta?.height || 180,
                size_bytes: video?.size || meta?.size_bytes || 0,
              }),
            }).catch(() => undefined);
          }
        }
      }
      return true;
    }

    // 4. Unread @Mentions & Reactions Jump + Mark All Read
    case 'fetchUnreadMentions': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return { messages: [], topics: [], totalCount: 0 };
      const res = await fdbClient.apiFetch<{ messages?: GoAuditMessage[] }>(
        `/api/v1/channels/unread-mentions?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
      ).catch(() => ({ messages: [] }));
      const groupId = peer.channelType === 2 ? peer.channelId : undefined;
      const messages = (res?.messages || []).map((m) => mapGoAuditMessageToApiMessage(m, chat.id, fdbClient.currentUser?.uid, groupId));
      return { messages, topics: [], totalCount: messages.length };
    }

    case 'readAllMentions': {
      const peer = p?.chat?.id ? resolveGoPeer(p.chat.id) : undefined;
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/read-mentions', {
          method: 'POST',
          body: JSON.stringify({ channel_id: peer.channelId, channel_type: peer.channelType }),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'fetchUnreadReactions': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return { messages: [], topics: [], totalCount: 0 };
      const res = await fdbClient.apiFetch<{ messages?: GoAuditMessage[] }>(
        `/api/v1/channels/unread-reactions?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
      ).catch(() => ({ messages: [] }));
      const groupId = peer.channelType === 2 ? peer.channelId : undefined;
      const messages = (res?.messages || []).map((m) => mapGoAuditMessageToApiMessage(m, chat.id, fdbClient.currentUser?.uid, groupId));
      return { messages, topics: [], totalCount: messages.length };
    }

    case 'readAllReactions': {
      const peer = p?.chat?.id ? resolveGoPeer(p.chat.id) : undefined;
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/read-reactions', {
          method: 'POST',
          body: JSON.stringify({ channel_id: peer.channelId, channel_type: peer.channelType }),
        }).catch(() => undefined);
      }
      return true;
    }

    case 'fetchUnreadPollVotes': {
      return { messages: [], topics: [], totalCount: 0 };
    }

    case 'readAllPollVotes': {
      return true;
    }

    // 5. Common Groups, Phone Lookup, Top Peers & Contact Notes
    case 'fetchCommonChats': {
      const rawUserId = p?.user?.id || p?.id;
      const uid = rawUserId ? tgIdToGoUserId(rawUserId) : undefined;
      if (!uid) return { chats: [], chatIds: [], count: 0, isFullyLoaded: true };
      const res = await fdbClient.apiFetch<{ groups?: GoGroup[] }>(`/api/v1/users/${encodeURIComponent(uid)}/common-chats`).catch(() => ({ groups: [] }));
      const chats: ApiChat[] = [];
      const chatIds: string[] = [];
      for (const g of res?.groups || []) {
        fdbClient.groupsById.set(g.group_id, g);
        const mapped = mapGoGroupToApiChat(g, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
        chats.push(mapped.chat);
        chatIds.push(mapped.chat.id);
      }
      return { chats, chatIds, count: chatIds.length, isFullyLoaded: true };
    }

    case 'getChatByPhoneNumber': {
      const phone = String(p || '').trim();
      if (!phone) return undefined;
      const res = await fdbClient.apiFetch<{ user?: GoUser }>(`/api/v1/users/by-phone?phone=${encodeURIComponent(phone)}`).catch(() => undefined);
      if (!res?.user?.uid) return undefined;
      const prev = fdbClient.usersByUid.get(res.user.uid) as (GoUser & GoContact) | undefined;
      const merged: GoUser = {
        ...(prev || {}),
        ...res.user,
        fdb_id: res.user.fdb_id ?? prev?.fdb_id,
        is_contact: res.user.is_contact !== undefined ? res.user.is_contact : prev?.is_contact,
        is_mutual_contact: res.user.is_mutual_contact !== undefined
          ? res.user.is_mutual_contact
          : prev?.is_mutual_contact,
      };
      if (typeof res.user.is_contact === 'boolean') {
        markKnownContact(res.user.uid, res.user.is_contact);
      }
      fdbClient.usersByUid.set(res.user.uid, merged);
      const mapped = mapGoUserToApiUser(merged, fdbClient.currentUser?.uid);
      const chat = mapGoUserToPrivateChat(merged, fdbClient.currentUser?.uid);
      fdbClient.emit({
        '@type': 'updateUser',
        id: mapped.user.id,
        user: mapped.user,
        fullInfo: mapped.fullInfo,
      });
      fdbClient.emit({
        '@type': 'updateChat',
        id: chat.id,
        chat,
        noTopChatsRequest: true,
      });
      return { chat, user: mapped.user };
    }

    case 'updateContactNote': {
      const userArg: ApiUser | undefined = args[0]?.user ? args[0].user : args[0];
      const noteArg = args[0]?.note !== undefined ? args[0].note : args[1];
      const uid = userArg?.id ? tgIdToGoUserId(userArg.id) : undefined;
      const noteText = (typeof noteArg === 'string' ? noteArg : String(noteArg?.text || '')).slice(0, 256);
      if (!uid) return false;
      try {
        await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(uid)}/note`, {
          method: 'PATCH',
          body: JSON.stringify({ note: noteText }),
        });
      } catch {
        // Ensure contact row exists (e.g. admin noting a non-contact user) and retry
        await fdbClient.apiFetch('/api/v1/contacts/add', {
          method: 'POST',
          body: JSON.stringify({ peer_uid: uid, target_uid: uid }),
        }).catch(() => undefined);
        await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(uid)}/note`, {
          method: 'PATCH',
          body: JSON.stringify({ note: noteText }),
        });
      }
      const cached = fdbClient.usersByUid.get(uid) as (GoUser & GoContact) | undefined;
      if (cached) {
        cached.note = noteText;
        cached.contact_note = noteText;
      }
      if (userArg?.id) {
        fdbClient.emit({
          '@type': 'updateUserFullInfo',
          id: userArg.id,
          fullInfo: { note: noteText ? { text: noteText, entities: [] } : undefined },
        });
      }
      return true;
    }

    case 'fetchTopUsers': {
      const res = await fdbClient.apiFetch<{ peers?: { user: GoContact; score: number }[] }>('/api/v1/top-peers').catch(() => ({ peers: [] }));
      const users: ApiUser[] = [];
      const ids: string[] = [];
      for (const item of res?.peers || []) {
        fdbClient.usersByUid.set(item.user.uid, item.user);
        const mapped = mapGoUserToApiUser(item.user, fdbClient.currentUser?.uid);
        users.push(mapped.user);
        ids.push(mapped.user.id);
      }
      return { users, ids };
    }

    case 'fetchTopPeers': {
      const res = await fdbClient.apiFetch<{ peers?: { user: GoContact; score: number }[] }>('/api/v1/top-peers').catch(() => ({ peers: [] }));
      const topPeers: { peerId: string; rating: number }[] = [];
      for (const item of res?.peers || []) {
        fdbClient.usersByUid.set(item.user.uid, item.user);
        const mapped = mapGoUserToApiUser(item.user, fdbClient.currentUser?.uid);
        fdbClient.emit({ '@type': 'updateUser', id: mapped.user.id, user: mapped.user, fullInfo: mapped.fullInfo });
        topPeers.push({ peerId: mapped.user.id, rating: Number(item.score || 1) });
      }
      return { type: 'peers' as const, topPeers };
    }

    case 'resetTopPeerRating': {
      const uid = p?.peer?.id ? tgIdToGoUserId(p.peer.id) : undefined;
      if (uid) {
        await fdbClient.apiFetch(`/api/v1/top-peers/${encodeURIComponent(uid)}`, { method: 'DELETE' }).catch(() => undefined);
      }
      return true;
    }

    // 6. Message Link Export
    case 'exportMessageLink': {
      const chat: ApiChat = p?.chat;
      const msgId = Number(p?.id || 0);
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const baseOrigin = typeof window !== 'undefined' ? window.location.origin : '';
      return `${baseOrigin}/#msg/${peer?.channelId || chat?.id || 'chat'}/${msgId}`;
    }

    // 7. Moderation Reports -> Standalone Admin Console Review Queue
    case 'reportMessages':
    case 'reportPeer':
    case 'reportSpam':
    case 'reportChannelSpam': {
      if (!fdbFeatureFlags.isAllowed('allow_user_reports')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用举报功能', isSlowMode: false } });
        return fnName === 'reportMessages' ? undefined : false;
      }
      const chatId = String(p?.peer?.id || p?.chat?.id || p?.id || '').trim();
      const peer = chatId ? resolveGoPeer(chatId) : undefined;
      const firstMsgNum = Array.isArray(p?.messageIds) ? Number(p.messageIds[0] || 0) : 0;
      const goMsgId = chatId && firstMsgNum ? tgMsgNumToGoId(chatId, firstMsgNum) : '';
      const targetUid = peer?.channelType === 1 ? peer.channelId : '';
      await fdbClient.apiFetch('/api/v1/reports', {
        method: 'POST',
        body: JSON.stringify({
          target_uid: targetUid,
          channel_id: peer?.channelId || '',
          channel_type: peer?.channelType || 1,
          message_id: goMsgId || '',
          reason: String(p?.reason || 'spam'),
          comment: String(p?.description || p?.message || ''),
        }),
      }).catch(() => undefined);
      if (fnName === 'reportMessages') {
        return { result: { type: 'reported' as const }, error: undefined };
      }
      return true;
    }

    // 8. Message Translation (Zero-Key Built-in + Admin Custom Upstream, rich entity-preserving)
    case 'togglePeerTranslations': {
      const chat: ApiChat | undefined = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return false;
      const disabled = !Boolean(p?.isEnabled);
      await fdbClient.apiFetch('/api/v1/channels/translations', {
        method: 'PUT',
        body: JSON.stringify({
          channel_id: peer.channelId,
          channel_type: peer.channelType,
          disabled,
        }),
      }).catch(() => undefined);
      return true;
    }

    case 'toggleAutoTranslation': {
      const chat: ApiChat | undefined = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return false;
      const autoTranslate = Boolean(p?.isEnabled);
      await fdbClient.apiFetch('/api/v1/channels/translations', {
        method: 'PUT',
        body: JSON.stringify({
          channel_id: peer.channelId,
          channel_type: peer.channelType,
          auto_translate: autoTranslate,
        }),
      }).catch(() => undefined);
      return true;
    }

    case 'translateText': {
      const toLang = String(p?.toLanguageCode || 'zh-CN');
      const isMessageTranslation = Boolean(p?.chat && Array.isArray(p?.messageIds));
      if (!fdbFeatureFlags.isAllowed('allow_message_translate')) {
        if (isMessageTranslation) {
          fdbClient.emit({
            '@type': 'failedMessageTranslations',
            requestId: p.requestId,
            chatId: p.chat.id,
            messageIds: p.messageIds,
            toLanguageCode: toLang,
            tone: p.tone,
          });
          return undefined;
        }
        return undefined;
      }
      let items: { text: string; entities: any[] }[] = [];

      if (isMessageTranslation) {
        const chatMap = fdbClient.messagesByChatTgId.get(p.chat.id);
        items = (p.messageIds as number[]).map((mid) => {
          const msg = chatMap?.get(mid);
          const formatted = msg?.content?.text;
          return {
            text: String(formatted?.text || ''),
            entities: apiEntitiesToServerEntities(formatted?.entities),
          };
        });
      } else if (Array.isArray(p?.text)) {
        items = p.text.map((t: any) => ({
          text: typeof t === 'string' ? t : String(t?.text || ''),
          entities: typeof t === 'object' ? apiEntitiesToServerEntities(t?.entities) : [],
        }));
      } else if (Array.isArray(p?.texts)) {
        items = p.texts.map((t: any) => ({
          text: typeof t === 'string' ? t : String(t?.text || ''),
          entities: typeof t === 'object' ? apiEntitiesToServerEntities(t?.entities) : [],
        }));
      } else {
        items = [{
          text: typeof p?.text === 'string' ? p.text : String(p?.text?.text || ''),
          entities: typeof p?.text === 'object' ? apiEntitiesToServerEntities(p?.text?.entities) : [],
        }];
      }

      try {
        const res = await fdbClient.apiFetch<{
          results?: { text: string; entities?: any[] }[];
          translations?: string[];
        }>('/api/v1/messages/translate', {
          method: 'POST',
          body: JSON.stringify({
            items,
            texts: items.map((it) => it.text),
            to: toLang,
            target_lang: toLang,
          }),
        });

        const formattedTexts = Array.isArray(res?.results) && res.results.length > 0
          ? res.results.map((r, idx) => {
            const entities = serverEntitiesToApiEntities(r?.entities);
            return {
              text: String(r?.text ?? items[idx]?.text ?? ''),
              ...(entities ? { entities } : {}),
            };
          })
          : (res?.translations || items.map((it) => it.text)).map((t, idx) => {
            const fallbackEntities = serverEntitiesToApiEntities(items[idx]?.entities);
            return {
              text: String(t || ''),
              ...(fallbackEntities ? { entities: fallbackEntities } : {}),
            };
          });

        if (isMessageTranslation) {
          fdbClient.emit({
            '@type': 'updateMessageTranslations',
            requestId: p.requestId,
            chatId: p.chat.id,
            messageIds: p.messageIds,
            translations: formattedTexts.map((text) => ({ text })),
            toLanguageCode: toLang,
            tone: p.tone,
          });
        }

        return formattedTexts;
      } catch {
        if (isMessageTranslation) {
          fdbClient.emit({
            '@type': 'failedMessageTranslations',
            requestId: p.requestId,
            chatId: p.chat.id,
            messageIds: p.messageIds,
            toLanguageCode: toLang,
            tone: p.tone,
          });
          return undefined;
        }
        return items.map((it) => ({
          text: it.text,
          ...(it.entities.length ? { entities: serverEntitiesToApiEntities(it.entities) } : {}),
        }));
      }
    }

    // 9. Account TTL, Chat Theme & Per-Chat History TTL
    case 'fetchAccountTTL': {
      const res = await fdbClient.apiFetch<{ days?: number }>('/api/v1/account/ttl').catch(() => ({ days: 365 }));
      return { days: res?.days || 365 };
    }

    case 'setAccountTTL': {
      const days = Number(p?.days || 365);
      await fdbClient.apiFetch('/api/v1/account/ttl', {
        method: 'PATCH',
        body: JSON.stringify({ days }),
      }).catch(() => undefined);
      return true;
    }

    case 'setShareTheme':
    case 'setChatTheme': {
      if (!fdbFeatureFlags.isAllowed('allow_chat_themes')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用会话主题设置', isSlowMode: false } });
        return false;
      }
      const targetChatId = String(p?.peer?.id || p?.chat?.id || '').trim();
      const peer = targetChatId ? resolveGoPeer(targetChatId) : undefined;
      const emoticon = String(p?.theme?.emoticon ?? p?.emoticon ?? '').trim();
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/prefs', {
          method: 'PUT',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            theme_emoticon: emoticon,
          }),
        }).catch(() => fdbClient.apiFetch('/api/v1/channels/theme', {
          method: 'PUT',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            theme_emoticon: emoticon,
          }),
        }).catch(() => undefined));
        const peerTheme = emoticon ? { type: 'emoticon' as const, emoticon } : undefined;
        fdbClient.emit({
          '@type': 'updateChatFullInfo',
          id: targetChatId,
          fullInfo: { peerTheme },
        });
        fdbClient.emit({
          '@type': 'updatePeerTheme',
          id: targetChatId,
          peerTheme,
        });
      }
      return true;
    }

    case 'fetchCustomEmojiSets': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      return {
        hash: getCustomEmojiSetsHash(),
        sets: getCustomEmojiStickerSets(),
      };
    }
    case 'fetchCustomEmoji': {
      await loadRemoteStickerPacks({
        fetcher: () => fdbClient.apiFetch('/api/v1/stickers/packs'),
      });
      const docIds: string[] = Array.isArray(p?.documentId) ? p.documentId.map(String) : [];
      if (!docIds.length) return undefined;
      return docIds.map((id) => BUILTIN_STICKER_BY_ID.get(id)).filter(Boolean);
    }

    // --- Official Mini Apps (Attach Menu & Side Menu WebViews, synced with Admin Console) ---
    case 'loadAttachBots':
    case 'fetchAttachMenuBots': {
      if (!fdbClient.isAuthenticated()) return undefined;
      if (!fdbFeatureFlags.isAllowed('allow_mini_apps')) {
        return { hash: 'fdb_miniapps_disabled', bots: {} };
      }
      const res = await fdbClient.apiFetch<{ items?: GoMiniApp[]; mini_apps?: GoMiniApp[]; apps?: GoMiniApp[] }>(
        '/api/v1/mini-apps',
      ).catch(() => ({} as { items?: GoMiniApp[]; mini_apps?: GoMiniApp[]; apps?: GoMiniApp[] }));
      const rawItems = Array.isArray(res?.items)
        ? res.items
        : (Array.isArray(res?.mini_apps) ? res.mini_apps : (Array.isArray(res?.apps) ? res.apps : []));
      const { bots, users, hash } = syncMiniAppsCatalog(rawItems, fdbClient.currentUser?.role);
      for (const botUser of users) {
        fdbClient.emit({
          '@type': 'updateUser',
          id: botUser.id,
          user: botUser,
        });
      }
      return { hash, bots };
    }

    case 'loadAttachBot': {
      if (!fdbFeatureFlags.isAllowed('allow_mini_apps')) {
        return undefined;
      }
      const botId = String(p?.bot?.id || '');
      const res = await fdbClient.apiFetch<{ items?: GoMiniApp[]; mini_apps?: GoMiniApp[] }>('/api/v1/mini-apps')
        .catch(() => ({} as { items?: GoMiniApp[]; mini_apps?: GoMiniApp[] }));
      const rawItems = Array.isArray(res?.items) ? res.items : (Array.isArray(res?.mini_apps) ? res.mini_apps : []);
      const { bots, users } = syncMiniAppsCatalog(rawItems, fdbClient.currentUser?.role);
      for (const botUser of users) {
        fdbClient.emit({ '@type': 'updateUser', id: botUser.id, user: botUser });
      }
      const found = bots[botId];
      return found ? { bot: found } : undefined;
    }

    case 'fetchBotApp': {
      if (!fdbFeatureFlags.isAllowed('allow_mini_apps')) {
        return undefined;
      }
      const botId = String(p?.bot?.id || '');
      const app = getMiniAppByBotId(botId);
      if (!app) return undefined;
      const displayName = getMiniAppDisplayName(app);
      return {
        id: String(app.id),
        accessHash: botId,
        shortName: app.short_name || displayName,
        title: displayName,
        description: app.description || '',
        botId,
      };
    }

    case 'requestSimpleWebView':
    case 'requestWebView':
    case 'requestMainWebView':
    case 'requestAppWebView': {
      if (!fdbFeatureFlags.isAllowed('allow_mini_apps')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员已禁用小程序应用', isSlowMode: false } });
        return undefined;
      }
      const botId = String(p?.bot?.id || p?.app?.botId || '');
      const app = getMiniAppByBotId(botId);

      const apiBase = getServerBaseUrl();
      const launch = app?.id !== undefined
        ? await fetchMiniAppLaunchMetadata(
          app.id,
          (path, init) => fdbClient.apiFetch(path, init),
        ).catch(() => undefined)
        : undefined;

      if (app && launch) {
        if (launch.open_mode) app.open_mode = launch.open_mode;
        if (launch.url) app.url = launch.url;
        if (launch.route_mode) app.route_mode = launch.route_mode as GoMiniApp['route_mode'];
        if (launch.hosting_mode) app.hosting_mode = launch.hosting_mode as GoMiniApp['hosting_mode'];
        if (launch.fallback_url !== undefined) app.fallback_url = launch.fallback_url;
      }

      const targetUrl = String(p?.url || launch?.url || app?.url || '').trim();
      if (!targetUrl) return undefined;

      const effectiveOpenMode = String(launch?.open_mode || app?.open_mode || '').trim().toLowerCase();
      if (effectiveOpenMode === 'external_browser' && typeof window !== 'undefined') {
        const externalUrl = String(launch?.url || targetUrl).trim();
        try {
          const parsed = new URL(externalUrl);
          if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
            window.open(parsed.toString(), '_blank', 'noopener,noreferrer');
          }
        } catch {
          // Reject invalid or disallowed URL schemes (e.g. javascript:, data:)
        }
        return undefined;
      }

      let adminProxyTicket: string | undefined;
      if (app?.visibility === 'admin_only' && app?.id !== undefined) {
        const proxySession = await createMiniAppProxySession(
          app.id,
          (path, init) => fdbClient.apiFetch(path, init),
        );
        adminProxyTicket = proxySession.ticket;
      }

      const routeConfig = resolveMiniAppRoutes(app, targetUrl, apiBase, {
        adminProxyTicket,
        launch,
      });
      const resolvedUrl = routeConfig.initialRoute.url || targetUrl;
      const isSameOrigin = Boolean(routeConfig.initialRoute.isSameOrigin);

      const isFs = isMiniAppFullscreenMode(effectiveOpenMode);
      return {
        url: resolvedUrl,
        originalUrl: targetUrl,
        queryId: `fdb_wa_${Date.now()}`,
        isFullscreen: isFs,
        isFullScreen: isFs,
        isSameOrigin,
      };
    }

    case 'toggleAttachBot': {
      const botId = String(p?.bot?.id || '');
      if (botId) {
        setMiniAppHiddenLocally(botId, p?.isEnabled === false);
        fdbClient.emit({ '@type': 'updateAttachMenuBots' });
      }
      return true;
    }

    case 'fetchAnimatedEmojis': {
      return getBuiltinAnimatedEmojiSet();
    }

    case 'fetchAnimatedEmojiEffects': {
      return getBuiltinAnimatedEmojiEffectsSet();
    }

    case 'fetchDiceStickers': {
      if (!fdbFeatureFlags.isAllowed('allow_dice_games')) {
        return undefined;
      }
      return getBuiltinDiceStickerSet(String(p?.emoji || ''));
    }

    case 'invokeWebViewCustomMethod': {
      if (!fdbFeatureFlags.isAllowed('allow_mini_apps')) {
        return { error: 'MINI_APPS_DISABLED' };
      }
      const botId = String(p?.bot?.id || '').trim();
      const app = getMiniAppByBotId(botId);
      const appId = app?.id !== undefined
        ? String(app.id)
        : (botId.replace(/^mini_app_/, '') || '0');
      const customMethod = String(p?.customMethod || p?.method || '').trim();
      const rawParameters = typeof p?.parameters === 'string'
        ? p.parameters
        : JSON.stringify(p?.parameters ?? p?.params ?? {});
      let parsedParams: Record<string, any> = {};
      if (rawParameters) {
        try {
          const parsed = JSON.parse(rawParameters);
          if (parsed && typeof parsed === 'object') {
            parsedParams = parsed;
          }
        } catch {
          return { error: 'INVALID_PARAMETERS' };
        }
      }
      if (!customMethod) {
        return { error: 'METHOD_REQUIRED' };
      }
      try {
        const res = await fdbClient.apiFetch<{ result?: any; error?: string }>(
          `/api/v1/mini-apps/${encodeURIComponent(appId)}/custom-method`,
          {
            method: 'POST',
            body: JSON.stringify({
              method: customMethod,
              params: parsedParams,
              parameters: rawParameters,
            }),
          },
        );
        if (res && typeof res.error === 'string' && res.error) {
          return { error: res.error };
        }
        return { result: res && 'result' in res ? res.result : (res ?? true) };
      } catch (err: any) {
        return { error: err?.message || 'CUSTOM_METHOD_FAILED' };
      }
    }

    case 'sendWebViewData': {
      if (!fdbFeatureFlags.isAllowed('allow_mini_apps')) {
        return false;
      }
      const botId = String(p?.bot?.id || '').trim();
      const app = getMiniAppByBotId(botId);
      const appId = app?.id !== undefined
        ? String(app.id)
        : (botId.replace(/^mini_app_/, '') || '0');
      await fdbClient.apiFetch(
        `/api/v1/mini-apps/${encodeURIComponent(appId)}/web-view-data`,
        {
          method: 'POST',
          body: JSON.stringify({
            button_text: String(p?.buttonText || ''),
            data: String(p?.data || ''),
          }),
        },
      );
      return true;
    }

    case 'prolongWebView': {
      return fdbFeatureFlags.isAllowed('allow_mini_apps');
    }

    case 'fetchBotCanSendMessage': {
      if (!fdbFeatureFlags.isAllowed('allow_mini_apps')) {
        return false;
      }
      const botId = String(p?.bot?.id || '').trim();
      return Boolean(botId && miniAppWriteAccessByBotId.get(botId));
    }

    case 'allowBotSendMessages': {
      if (!fdbFeatureFlags.isAllowed('allow_mini_apps')) {
        return false;
      }
      const botId = String(p?.bot?.id || '').trim();
      if (!botId) return false;
      miniAppWriteAccessByBotId.set(botId, true);
      return true;
    }

    case 'checkBotDownloadFileParams': {
      if (
        !fdbFeatureFlags.isAllowed('allow_mini_apps')
        || !fdbFeatureFlags.isAllowed('allow_media_download')
        || fdbFeatureFlags.isAllowed('global_protect_content')
      ) {
        return false;
      }
      const rawUrl = String(p?.url || '').trim();
      const rawFileName = String(p?.fileName || '').trim();
      if (!rawUrl || !rawFileName || rawFileName.length > 255) {
        return false;
      }
      if (rawFileName.includes('..') || rawFileName.includes('/') || rawFileName.includes('\\') || /[\x00-\x1f]/.test(rawFileName)) {
        return false;
      }
      try {
        const parsed = new URL(rawUrl);
        return parsed.protocol === 'http:' || parsed.protocol === 'https:';
      } catch {
        return false;
      }
    }

    case 'importContactToken': {
      const token = String(p?.token || '').trim();
      if (!token) return { messageKey: 'ContactLinkInvalid' };
      let res: { user?: GoUser; contact?: GoContact } | undefined;
      try {
        res = await fdbClient.apiFetch<{ user?: GoUser; contact?: GoContact }>('/api/v1/contacts/token/import', {
          method: 'POST',
          body: JSON.stringify({ token }),
        });
      } catch (err) {
        if (err instanceof FdbApiError && err.status === 404) {
          res = await fdbClient.apiFetch<{ user?: GoUser; contact?: GoContact }>('/api/v1/contacts/import-token', {
            method: 'POST',
            body: JSON.stringify({ token }),
          }).catch(() => undefined);
        }
      }
      const resolvedUser = (res?.user || res?.contact) as (GoUser & GoContact) | undefined;
      if (!resolvedUser?.uid) {
        return { messageKey: 'ContactLinkInvalid' };
      }
      const prev = fdbClient.usersByUid.get(resolvedUser.uid) as (GoUser & GoContact) | undefined;
      const merged: GoUser & GoContact = {
        ...(prev || {}),
        ...resolvedUser,
        fdb_id: resolvedUser.fdb_id ?? prev?.fdb_id,
        role: resolvedUser.role || prev?.role || 'member',
        is_contact: resolvedUser.is_contact !== undefined ? resolvedUser.is_contact : prev?.is_contact,
        is_mutual_contact: resolvedUser.is_mutual_contact !== undefined
          ? resolvedUser.is_mutual_contact
          : prev?.is_mutual_contact,
      };
      if (typeof resolvedUser.is_contact === 'boolean') {
        markKnownContact(resolvedUser.uid, resolvedUser.is_contact);
      }
      fdbClient.usersByUid.set(resolvedUser.uid, merged);
      const mapped = mapGoUserToApiUser(merged, fdbClient.currentUser?.uid);
      const chat = mapGoUserToPrivateChat(merged, fdbClient.currentUser?.uid);
      fdbClient.emit({
        '@type': 'updateUser',
        id: mapped.user.id,
        user: mapped.user,
        fullInfo: mapped.fullInfo,
      });
      fdbClient.emit({
        '@type': 'updateChat',
        id: chat.id,
        chat,
        noTopChatsRequest: true,
      });
      return mapped.user;
    }

    case 'transcribeAudio': {
      if (!fdbFeatureFlags.isAllowed('allow_voice_transcription')) {
        fdbClient.emit({ '@type': 'error', error: { message: '管理员未开启语音转文字功能', isSlowMode: false } });
        return undefined;
      }
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const goMsgId = chat?.id && messageId ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!goMsgId) return undefined;
      try {
        const res = await fdbClient.apiFetch<{ ok?: boolean; text?: string; cached?: boolean }>(
          `/api/v1/messages/${encodeURIComponent(goMsgId)}/transcribe`,
          { method: 'POST' },
        );
        const transcribedText = String(res?.text || '').trim();
        const transcriptionId = `tr_${goMsgId}`;
        fdbClient.emit({
          '@type': 'updateTranscribedAudio',
          isPending: false,
          transcriptionId,
          text: transcribedText,
        });
        return transcriptionId;
      } catch (err: any) {
        fdbClient.showToast(err?.message || '语音转文字失败');
        return undefined;
      }
    }

    case 'fetchAvailableEffects': {
      if (!fdbFeatureFlags.isAllowed('allow_message_effects')) {
        return { effects: [], emojis: [], stickers: [] };
      }
      const serverEffects = fdbFeatureFlags.getAvailableEffectsConfig();
      const sourceList = (Array.isArray(serverEffects) && serverEffects.length > 0)
        ? serverEffects.map((item, idx) => {
          const fallback = BUILTIN_FREE_MESSAGE_EFFECTS[idx % BUILTIN_FREE_MESSAGE_EFFECTS.length];
          const docId = String(
            item.effect_animation_id
            ?? item.effect_sticker_id
            ?? item.doc_id
            ?? item.sticker_id
            ?? fallback.docId,
          ).trim() || fallback.docId;
          return {
            id: String(item.id || fallback.id),
            emoticon: String(item.emoticon || fallback.emoticon),
            docId: isBundledBuiltinStickerId(docId) ? docId : fallback.docId,
            isPremium: Boolean(item.is_premium),
          };
        })
        : BUILTIN_FREE_MESSAGE_EFFECTS.map((e) => ({ ...e, isPremium: false }));

      const effects: ApiAvailableEffect[] = [];
      const emojis: ApiSticker[] = [];
      const stickers: ApiSticker[] = [];
      for (const item of sourceList) {
        const effect: ApiAvailableEffect = {
          id: item.id,
          emoticon: item.emoticon,
          effectAnimationId: item.docId,
          effectStickerId: item.docId,
          ...(item.isPremium ? { isPremium: true } : {}),
        };
        effects.push(effect);
        const st = buildEffectSticker(item.docId, item.emoticon);
        emojis.push(st);
        stickers.push(st);
      }
      return { effects, emojis, stickers };
    }

    // --- Safe Empty Returns for Non-IM / Telegram-Only Subsystems (Zero Console Errors) ---
    case 'fetchTopInlineBots':
    case 'fetchTopBotApps':
    case 'fetchRecentEmojiStatuses':
    case 'fetchDefaultStatusEmojis':
    case 'fetchCollectibleEmojiStatuses':
    case 'fetchAllStories':
    case 'fetchPeerStories':
    case 'fetchPeerStoriesByIds':
    case 'fetchWebAuthorizations':
    case 'fetchQuickReplies':
    case 'fetchSavedReactionTags':
    case 'fetchRecentReactions':
    case 'fetchTopReactions':
    case 'fetchDefaultTagReactions':
    case 'fetchPeerProfileColors':
    case 'fetchTimezones':
    case 'fetchPasskeys':
    case 'fetchStarsStatus':
    case 'fetchStarGifts':
    case 'fetchSavedStarGifts':
    case 'fetchPremiumPromo':
    case 'fetchPromoData':
    case 'fetchWalletState':
    case 'fetchTonConnectSessions':
    case 'fetchRecommendedChatFolders':
    case 'fetchCommunities':
    case 'fetchFeaturedEmojiStickers':
    case 'fetchEmojiKeywords':
    case 'fetchUnreadPolls':
    case 'fetchSimilarChannels':
    case 'fetchSimilarBots':
    case 'fetchSendAs':
    case 'fetchSponsoredMessages':
    case 'fetchSavedMusic':
    case 'fetchSavedDialogs': {
      return undefined;
    }

    default: {
      return undefined;
    }
  }
}
