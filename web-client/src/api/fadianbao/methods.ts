// Complete Telegram Web A `callApi(...)` method dispatcher backed by FaDianBao Go v3.0 REST + WebSocket API
import type {
  ApiAvailableReaction,
  ApiChat,
  ApiChatFolder,
  ApiMessage,
  ApiOnProgress,
  ApiUser,
  ApiUserStatus,
  ApiWebPageFull,
} from '../types';
import { ApiMediaFormat, MAIN_THREAD_ID } from '../types';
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

import { fdbClient } from './client';
import { getServerBaseUrl, resolveMediaUrl } from './endpointRouter';
import { fdbFeatureFlags } from './featureFlags';
import {
  goGroupIdToTgId,
  goMsgIdToTgNum,
  goTopicIdToTgId,
  goUserIdToTgId,
  resolveGoPeer,
  tgIdToGoGroupId,
  tgIdToGoUserId,
  tgMsgNumToGoId,
  tgTopicIdToGoId,
} from './idMap';
import {
  isoToUnixSec,
  mapGoAuditMessageToApiMessage,
  mapGoGroupToApiChat,
  mapGoPollToApiPoll,
  mapGoSessionToApiSession,
  mapGoTopicToApiTopicWithState,
  mapGoUserToApiUser,
  mapGoUserToPrivateChat,
  mediaUrlRegistry,
  registerMediaUrl,
} from './mappers';
import {
  BUILTIN_STICKER_SETS,
  BUILTIN_STICKER_URL_BY_ID,
  findBuiltinStickerSet,
} from './stickers';
import { webrtcCallManager } from './webrtcCall';
import { EN_LANGUAGE, ZH_HANS_LANGUAGE, ZH_HANS_STRINGS } from './zhHansPack';

const AVAILABLE_REACTION_EMOJIS = ['👍', '❤️', '🔥', '🎉', '😂', '😮', '😢', '🙏', '👏', '🤝'];
const folderTgToGoId = new Map<number, string>();
const dialogsCursorByFolder = new Map<string, string>();
const faveStickerIds = new Set<string>(['900101', '900102', '900103', '900104']);
const uploadedWallpapers: any[] = [];
let defaultQuickReaction = '👍';
let defaultHistoryTtlSec = 0;

function buildDefaultAppConfig() {
  return {
    hash: 1,
    emojiSounds: {},
    defaultEmojiStatusesStickerSetId: '9001',
    defaultReaction: { type: 'emoji', emoticon: '👍' },
    seenByMaxChatMembers: 100,
    seenByExpiresAt: 604800,
    readDateExpiresAt: 604800,
    autologinDomains: [],
    urlAuthDomains: [],
    whitelistedDomains: [],
    webAppAllowedProtocols: ['http', 'https'],
    premiumInvoiceSlug: '',
    isPremiumPurchaseBlocked: true,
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
    topicsPinnedLimit: 5,
    maxUserReactionsDefault: 3,
    maxUserReactionsPremium: 3,
    hiddenMembersMinCount: 100,
    canDisplayAutoarchiveSetting: false,
    richMessageLengthLimit: 4096,
    richMessageMaxBlocks: 100,
    richMessageMaxDepth: 5,
    richMessageMaxMedia: 10,
    richMessageMaxTableColumns: 10,
    storyViewersExpirePeriod: 86400,
    storyChangelogUserId: '777000',
    storiesPosting: 'disabled',
    storiesEntities: 'disabled',
    storyLinksLimit: 0,
    weatherSearchUsername: '',
    maxPinnedStoriesCount: 3,
    groupTranscribeLevelMin: 1,
    canLimitNewMessagesWithoutPremium: true,
    starsUsdWithdrawRateX1000: 1300,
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
    pollMaxAnswers: 10,
    pollClosePeriodMax: 2628000,
    pollCountriesMax: 10,
    todoItemsMax: 30,
    todoTitleLengthMax: 128,
    todoItemLengthMax: 256,
    quoteLengthMax: 1024,
    typingDraftTtl: 60,
    isMessagePrimaryEditedDateEnabled: true,
    arePasskeysAvailable: false,
    passkeysMaxCount: 0,
    diceEmojies: ['🎲', '🎯', '🏀', '⚽', '🎳', '🎰'],
    diceEmojiesSuccess: {},
    limits: {
      uploadMaxFileparts: [4000, 8000],
      stickersFaved: [10, 10],
      savedGifs: [200, 400],
      dialogFiltersChats: [100, 200],
      dialogFilters: [10, 20],
      dialogFolderPinned: [5, 10],
      captionLength: [2048, 4096],
      channels: [500, 1000],
      channelsPublic: [10, 20],
      aboutLength: [140, 280],
      chatlistInvites: [3, 20],
      chatlistJoined: [2, 20],
      recommendedChannels: [10, 100],
      savedDialogsPinned: [5, 100],
      moreAccounts: [3, 6],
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
    const timer = window.setTimeout(() => finish({}), 2500);
    try {
      url = URL.createObjectURL(blob);
      const video = document.createElement('video');
      video.muted = true;
      video.playsInline = true;
      video.preload = 'metadata';
      video.src = url;
      video.onerror = () => {
        window.clearTimeout(timer);
        finish({});
      };
      video.onloadeddata = () => {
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
    } catch {
      window.clearTimeout(timer);
      finish({});
    }
  });
}

async function fetchBlobFromUrl(url: string): Promise<Blob> {
  const res = await fetch(url);
  return res.blob();
}

export async function dispatchFdbMethod(
  fnName: string,
  args: any[],
  onProgress?: ApiOnProgress,
): Promise<any> {
  const p = args[0] ?? {};

  switch (fnName) {
    // --- Lifecycle & Connection ---
    case 'destroy': {
      fdbClient.disconnectWS();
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
    case 'provideAuthPassword':
    case 'provideAuthRegistration':
    case 'restartAuth':
    case 'restartAuthWithQr':
    case 'restartAuthWithPasskey': {
      return undefined;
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
        version: 1,
        strings: langCode === 'en' ? {} : ZH_HANS_STRINGS,
        keysToRemove: [],
      };
    }
    case 'fetchLangDifference': {
      const langCode = p?.langCode || 'zh-hans';
      return {
        langCode,
        fromVersion: p?.fromVersion || 1,
        version: 1,
        strings: {},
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
    case 'fetchAppConfig':
    case 'fetchConfig': {
      return buildDefaultAppConfig();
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
      return { wallpapers: uploadedWallpapers };
    }
    case 'fetchChatThemes': {
      return { chatThemes: [] };
    }
    case 'fetchContentSettings': {
      return { isSensitiveEnabled: false, canChangeSensitive: false };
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
      const dialogRes = await fdbClient.apiFetch<{
        dialogs?: GoDialogSummary[];
        next_cursor?: string;
        has_more?: boolean;
      }>(
        `/api/v1/dialogs?archived=${archived ? 'true' : 'false'}&limit=${limit}${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}`,
      ).catch(() => ({ dialogs: [], next_cursor: '', has_more: false }));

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
          fdbClient.usersByUid.set(d.peer_user.uid, d.peer_user);
          visiblePresenceUids.push(d.peer_user.uid);
          const mapped = mapGoUserToApiUser(d.peer_user, me.uid);
          users.push(mapped.user);
          userStatusesById[mapped.user.id] = mapped.status;
          chat = mapGoUserToPrivateChat(d.peer_user, me.uid);
        }
        if (!chat) continue;

        if (d.is_archived) chat.folderId = 1;
        if (d.is_muted) {
          notifyExceptionById[chat.id] = { chatId: chat.id, isMuted: true };
        }
        if (d.ttl_sec) chat.ttlPeriod = d.ttl_sec;
        if (globalProtect || d.group?.protect_content) chat.isProtected = true;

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
          ? goMsgIdToTgNum(chat.id, d.last_read_outbox_msg_id, d.last_read_outbox_msg_at)
          : undefined;
        const lastReadInboxMessageId = d.last_read_inbox_msg_id
          ? goMsgIdToTgNum(chat.id, d.last_read_inbox_msg_id, d.last_read_inbox_msg_at)
          : undefined;
        threadReadStatesById[chat.id] = {
          unreadCount: d.unread_count || 0,
          hasUnreadMark: Boolean(d.marked_unread),
          unreadMentionsCount: 0,
          unreadReactionsCount: 0,
          ...(lastReadOutboxMessageId ? { lastReadOutboxMessageId } : {}),
          ...(lastReadInboxMessageId ? { lastReadInboxMessageId } : {}),
        };
        threadInfos.push({
          isCommentsInfo: false,
          chatId: chat.id,
          threadId: MAIN_THREAD_ID,
          lastMessageId: lastMessageByChatId[chat.id],
        });
        if (d.draft?.text) {
          draftsById[chat.id] = {
            text: { text: d.draft.text },
            date: isoToUnixSec(d.draft.updated_at),
          };
        }
      }

      // Include Saved Messages on first page of active chat list if not already present
      if (!isNextPage && !archived) {
        const savedChat = mapGoUserToPrivateChat(me, me.uid);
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

      const lastMsg = messages[messages.length - 1];
      return {
        chatIds,
        chats,
        users,
        userStatusesById,
        draftsById,
        aiStylesById: {},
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
      const res = await fdbClient.apiFetch<{ dialogs?: GoDialogSummary[] }>('/api/v1/dialogs?archived=false&limit=50').catch(() => ({ dialogs: [] }));
      const pinnedIds: string[] = [];
      for (const d of res?.dialogs || []) {
        if (!d.is_pinned) continue;
        if (d.channel_type === 2 && d.group) pinnedIds.push(goGroupIdToTgId(d.group.group_id));
        else if (d.peer_user) pinnedIds.push(goUserIdToTgId(d.peer_user.uid));
      }
      return { orderedPinnedIds: pinnedIds };
    }

    case 'fetchContactList': {
      const res = await fdbClient.apiFetch<{ contacts?: GoContact[] }>('/api/v1/contacts?limit=100').catch(() => ({ contacts: [] }));
      const users: ApiUser[] = [];
      const userStatusesById: Record<string, ApiUserStatus> = {};
      for (const c of res?.contacts || []) {
        fdbClient.usersByUid.set(c.uid, c);
        const mapped = mapGoUserToApiUser(c, fdbClient.currentUser?.uid);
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

      const pinsRes = await fdbClient.apiFetch<{ pins?: GoPinnedMessage[] }>(
        `/api/v1/channels/pins?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
      ).catch(() => ({ pins: [] }));

      const topPin = pinsRes?.pins?.[0];
      const pinnedMessageId = topPin ? goMsgIdToTgNum(chat.id, topPin.message_id) : undefined;

      if (peer.channelType === 2) {
        const [gMembersRes] = await Promise.all([
          fdbClient.apiFetch<{ members?: GoGroupMemberInfo[]; total?: number }>(
            `/api/v1/groups/${encodeURIComponent(peer.channelId)}/members?limit=50`,
          ).catch(() => ({ members: [], total: 0 })),
        ]);
        const g = fdbClient.groupsById.get(peer.channelId);
        if (g) {
          const { fullInfo } = mapGoGroupToApiChat(g, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          if (pinnedMessageId) {
            (fullInfo as any).pinnedMessageId = pinnedMessageId;
          }
          const pageMembers = (gMembersRes?.members || []).map((m) => {
            fdbClient.usersByUid.set(m.uid, {
              uid: m.uid,
              username: m.username,
              nickname: m.nickname,
              avatar_url: m.avatar_url,
              role: m.role,
              online: m.online,
            });
            return {
              userId: goUserIdToTgId(m.uid),
              isOwner: m.role === 'owner' || m.uid === g.owner_uid ? true : undefined,
              isAdmin: m.role === 'owner' || m.role === 'admin' ? true : undefined,
              rank: m.title || g.member_titles?.[m.uid],
            };
          });
          if (pageMembers.length > 0) {
            fullInfo.members = pageMembers;
          }
          const totalCount = gMembersRes?.total || g.member_count || g.member_uids?.length || pageMembers.length || 1;
          return {
            fullInfo,
            chats: [{ ...chat, membersCount: totalCount }],
            userStatusesById: {},
            membersCount: totalCount,
          };
        }
      }

      return {
        fullInfo: {
          about: fdbClient.usersByUid.get(peer.channelId)?.bio || '',
          enabledReactions: { type: 'all' },
        },
        chats: [chat],
        userStatusesById: {},
      };
    }

    case 'fetchMembers': {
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
        const goU: GoUser = {
          uid: m.uid,
          username: m.username,
          nickname: m.nickname,
          avatar_url: m.avatar_url,
          role: m.role,
          online: m.online,
        };
        fdbClient.usersByUid.set(m.uid, goU);
        const mapped = mapGoUserToApiUser(goU, fdbClient.currentUser?.uid);
        users.push(mapped.user);
        userStatusesById[mapped.user.id] = mapped.status;
        return {
          userId: mapped.user.id,
          isOwner: m.role === 'owner' ? true : undefined,
          isAdmin: m.role === 'owner' || m.role === 'admin' ? true : undefined,
          rank: m.title,
        };
      });
      return { members, users, userStatusesById };
    }

    case 'fetchChat': {
      const user: ApiUser | undefined = p?.user;
      if (user?.id) {
        const uid = tgIdToGoUserId(user.id);
        const goUser = uid ? fdbClient.usersByUid.get(uid) : undefined;
        if (goUser) {
          return { chat: mapGoUserToPrivateChat(goUser, fdbClient.currentUser?.uid) };
        }
      }
      return undefined;
    }

    case 'fetchFullUser': {
      const id = String(p?.id || '');
      const uid = tgIdToGoUserId(id);
      if (!uid) return undefined;
      const goUser = fdbClient.usersByUid.get(uid);
      if (!goUser) return undefined;
      const mapped = mapGoUserToApiUser(goUser, fdbClient.currentUser?.uid);
      fdbClient.emit({
        '@type': 'updateUser',
        id: mapped.user.id,
        user: mapped.user,
        fullInfo: mapped.fullInfo,
      });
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
      const query = String(p?.query || '').trim().replace(/^@/, '');
      if (!query) {
        return { accountResultIds: [], globalResultIds: [], chats: [], users: [] };
      }
      const res = await fdbClient.apiFetch<{ users?: GoUser[] }>(
        `/api/v1/users/search?q=${encodeURIComponent(query)}`,
      ).catch(() => ({ users: [] }));

      const users: ApiUser[] = [];
      const chats: ApiChat[] = [];
      const globalResultIds: string[] = [];
      const accountResultIds: string[] = [];

      for (const u of res?.users || []) {
        fdbClient.usersByUid.set(u.uid, u);
        const mapped = mapGoUserToApiUser(u, fdbClient.currentUser?.uid);
        const chat = mapGoUserToPrivateChat(u, fdbClient.currentUser?.uid);
        users.push(mapped.user);
        chats.push(chat);
        globalResultIds.push(chat.id);
      }

      // Also match local groups by title
      const qLower = query.toLowerCase();
      fdbClient.groupsById.forEach((g) => {
        if (g.name.toLowerCase().includes(qLower) || (g.invite_slug || '').toLowerCase().includes(qLower)) {
          const { chat } = mapGoGroupToApiChat(g, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          chats.push(chat);
          accountResultIds.push(chat.id);
        }
      });

      return { accountResultIds, globalResultIds, chats, users };
    }

    case 'getChatByUsername': {
      const username = String(p || '').replace(/^@/, '').trim();
      if (!username) return undefined;
      const res = await fdbClient.apiFetch<{ users?: GoUser[] }>(
        `/api/v1/users/search?q=${encodeURIComponent(username)}`,
      ).catch(() => ({ users: [] }));
      const exact = (res?.users || []).find((u) => u.username.toLowerCase() === username.toLowerCase()) || res?.users?.[0];
      if (!exact) return undefined;
      fdbClient.usersByUid.set(exact.uid, exact);
      const mapped = mapGoUserToApiUser(exact, fdbClient.currentUser?.uid);
      const chat = mapGoUserToPrivateChat(exact, fdbClient.currentUser?.uid);
      return { chat, user: mapped.user };
    }

    case 'importContact':
    case 'addContact': {
      const targetUsername = p?.phone || p?.firstName || '';
      const targetUserId = p?.id ? tgIdToGoUserId(p.id) : undefined;
      if (targetUserId) {
        await fdbClient.apiFetch('/api/v1/contacts/add', {
          method: 'POST',
          body: JSON.stringify({ target_uid: targetUserId }),
        });
        return p.id;
      }
      if (targetUsername) {
        const res = await fdbClient.apiFetch<{ contact?: GoContact }>('/api/v1/contacts/add', {
          method: 'POST',
          body: JSON.stringify({ username: targetUsername.replace(/^@/, '') }),
        });
        if (res?.contact) {
          fdbClient.usersByUid.set(res.contact.uid, res.contact);
          const mapped = mapGoUserToApiUser(res.contact, fdbClient.currentUser?.uid);
          const chat = mapGoUserToPrivateChat(res.contact, fdbClient.currentUser?.uid);
          fdbClient.emit({ '@type': 'updateUser', id: mapped.user.id, user: mapped.user, fullInfo: mapped.fullInfo });
          fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
          return mapped.user.id;
        }
      }
      return undefined;
    }

    case 'updateContact': {
      const targetUid = p?.id ? tgIdToGoUserId(p.id) : undefined;
      const remark = [p?.firstName, p?.lastName].filter(Boolean).join(' ').trim();
      if (targetUid) {
        await fdbClient.apiFetch(`/api/v1/contacts/${encodeURIComponent(targetUid)}`, {
          method: 'PATCH',
          body: JSON.stringify({ remark }),
        }).catch(() => undefined);
        const cached = fdbClient.usersByUid.get(targetUid) as GoContact | undefined;
        if (cached) {
          cached.remark = remark;
          fdbClient.emit({
            '@type': 'updateChat',
            id: p.id,
            chat: { title: remark || cached.nickname || cached.username },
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
        }).catch(() => undefined);
      }
      return true;
    }

    case 'blockUser': {
      const targetUid = p?.id ? tgIdToGoUserId(p.id) : undefined;
      if (targetUid) {
        await fdbClient.apiFetch(`/api/v1/blocks/${encodeURIComponent(targetUid)}`, {
          method: 'POST',
        }).catch(() => undefined);
      }
      return true;
    }

    case 'unblockUser': {
      const targetUid = p?.id ? tgIdToGoUserId(p.id) : undefined;
      if (targetUid) {
        await fdbClient.apiFetch(`/api/v1/blocks/${encodeURIComponent(targetUid)}`, {
          method: 'DELETE',
        }).catch(() => undefined);
      }
      return true;
    }

    case 'fetchBlockedUsers': {
      const res = await fdbClient.apiFetch<{ blocked_users?: GoUser[] }>('/api/v1/blocks').catch(() => ({ blocked_users: [] }));
      const blockedIds: string[] = [];
      const users: ApiUser[] = [];
      for (const u of res?.blocked_users || []) {
        fdbClient.usersByUid.set(u.uid, u);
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
      const kind = fnName === 'createChannel' ? (p?.isSuperGroup ? 'forum' : 'channel') : 'group';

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
      return { chat, missingUsers: [] };
    }

    case 'addChatMembers': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const usersList: ApiUser[] = p?.users || [];
      const memberUids = usersList.map((u) => tgIdToGoUserId(u.id)).filter(Boolean) as string[];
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
      const groupId = tgIdToGoGroupId(p?.chat?.id || p?.channelId);
      const targetUid = p?.user ? tgIdToGoUserId(p.user.id) : (p?.userId ? tgIdToGoUserId(p.userId) : fdbClient.currentUser?.uid);
      if (groupId && targetUid) {
        await fdbClient.apiFetch(
          `/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}`,
          { method: 'DELETE' },
        );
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
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({
            ...(p?.title !== undefined ? { name: p.title } : {}),
            ...(p?.about !== undefined ? { description: p.about } : {}),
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
      const file: File | Blob | undefined = p?.photo?.file || p?.photo;
      if (groupId && file instanceof Blob) {
        const uploaded = await fdbClient.uploadFile(file, 'group-avatar.jpg', 'avatar');
        const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({ avatar_url: uploaded.url }),
        });
        if (res?.group) {
          fdbClient.groupsById.set(groupId, res.group);
          const { chat, fullInfo } = mapGoGroupToApiChat(res.group, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          registerMediaUrl(`avatar${chat.id}`, resolveMediaUrl(uploaded.url), 'image/jpeg');
          fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
          fdbClient.emit({ '@type': 'updateChatFullInfo', id: chat.id, fullInfo });
        }
      }
      return true;
    }

    case 'updateChatDefaultBannedRights': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const isMutedAll = Boolean(p?.bannedRights?.sendMessages);
        const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({ is_muted_all: isMutedAll }),
        });
        if (res?.group) {
          fdbClient.groupsById.set(groupId, res.group);
          const { chat } = mapGoGroupToApiChat(res.group, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          fdbClient.emit({ '@type': 'updateChat', id: chat.id, chat });
        }
      }
      return true;
    }

    case 'updateChatMemberBannedRights': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const targetUid = p?.user ? tgIdToGoUserId(p.user.id) : undefined;
      if (groupId && targetUid) {
        const isMuted = Boolean(p?.bannedRights?.sendMessages);
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}`, {
          method: 'PATCH',
          body: JSON.stringify({ is_muted: isMuted }),
        });
      }
      return true;
    }

    case 'editChatParticipantRank': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      const targetUid = p?.participant?.id ? tgIdToGoUserId(p.participant.id) : (p?.user ? tgIdToGoUserId(p.user.id) : undefined);
      if (groupId && targetUid) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}`, {
          method: 'PATCH',
          body: JSON.stringify({ custom_title: String(p?.rank || '') }),
        });
      }
      return true;
    }

    case 'toggleIsProtected': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const protect = Boolean(p?.isProtected);
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({ protect_content: protect }),
        });
        const g = fdbClient.groupsById.get(groupId);
        if (g) g.protect_content = protect;
        fdbClient.emit({ '@type': 'updateChat', id: p.chat.id, chat: { isProtected: protect } });
      }
      return true;
    }

    case 'toggleForum': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        const isEnabled = Boolean(p?.isEnabled);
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
      const groupId = tgIdToGoGroupId(p?.peer?.id || p?.chat?.id);
      if (!groupId) return undefined;
      const res = await fdbClient.apiFetch<{ invite_slug?: string }>(`/api/v1/groups/${encodeURIComponent(groupId)}/invite/reset`, {
        method: 'POST',
      });
      const slug = res?.invite_slug || '';
      const link = `${typeof window !== 'undefined' ? window.location.origin : ''}/#join/${slug}`;
      return { link, isPermanent: true, date: Math.floor(Date.now() / 1000), adminId: fdbClient.currentUser?.uid || '' };
    }

    case 'checkChatInvite': {
      const slug = String(p?.hash || p || '').replace(/^.*join\//, '').trim();
      if (!slug) return undefined;
      const res = await fdbClient.apiFetch<{ group?: GoGroup }>(`/api/v1/groups/invite/${encodeURIComponent(slug)}`).catch(() => undefined);
      if (!res?.group) return undefined;
      return {
        title: res.group.name,
        about: res.group.description,
        participantsCount: res.group.member_count || 1,
        isChannel: res.group.kind === 'channel',
        isSupergroup: res.group.kind !== 'channel',
      };
    }

    case 'importChatInvite':
    case 'joinChannel': {
      const slug = String(p?.hash || p?.channelId || '').replace(/^.*join\//, '').trim();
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
      return found ? { topic: mapGoTopicToApiTopicWithState(groupId, found).topic, messages: [], users: [], chats: [] } : undefined;
    }

    case 'createTopic': {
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

    // --- Messages, Keyset History, Media Upload, Drag & Drop Photos/Albums/Files, Anti-Recall ---
    case 'fetchMessages': {
      const chat: ApiChat = p?.chat;
      if (!chat?.id) return undefined;
      const peer = resolveGoPeer(chat.id);
      if (!peer) {
        return { messages: [], users: [], chats: [], count: 0, topics: [] };
      }

      const limit = Math.min(Number(p?.limit || 40), 200);
      let cursorQuery = '';
      if (p?.offsetId) {
        const anchorMsg = fdbClient.messagesByChatTgId.get(chat.id)?.get(Number(p.offsetId));
        if (anchorMsg?.date) {
          if (p?.addOffset && Number(p.addOffset) < 0) {
            cursorQuery = `&after_ts=${anchorMsg.date}`;
          } else {
            cursorQuery = `&before_ts=${anchorMsg.date}`;
          }
        }
      }

      const res = await fdbClient.apiFetch<{ messages?: GoAuditMessage[]; anti_recall_policy?: string }>(
        `/api/v1/messages/history?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}&limit=${limit}${cursorQuery}`,
      ).catch(() => ({ messages: [] }));

      if (res?.anti_recall_policy) {
        fdbClient.antiRecallPolicy = res.anti_recall_policy;
      }

      const rawMsgs = res?.messages || [];
      const groupId = peer.channelType === 2 ? peer.channelId : undefined;
      const filterTopicId = (groupId && p?.threadId && p.threadId !== MAIN_THREAD_ID)
        ? tgTopicIdToGoId(groupId, Number(p.threadId))
        : undefined;

      const mapped: ApiMessage[] = [];
      for (const m of rawMsgs) {
        if (filterTopicId && m.topic_id && m.topic_id !== filterTopicId) continue;
        const apiMsg = mapGoAuditMessageToApiMessage(m, chat.id, fdbClient.currentUser?.uid, groupId);
        fdbClient.rememberMessage(chat.id, apiMsg, m);
        mapped.push(apiMsg);
      }

      let filtered = mapped;
      if (p?.offsetId && (!p?.addOffset || p.addOffset === 0)) {
        filtered = mapped.filter((m) => m.id < Number(p.offsetId));
      }

      if (!p?.threadId || p.threadId === MAIN_THREAD_ID) {
        fdbClient.emit({
          '@type': 'updateThreadInfo',
          threadInfo: {
            isCommentsInfo: false,
            chatId: chat.id,
            threadId: MAIN_THREAD_ID,
            lastMessageId: filtered[filtered.length - 1]?.id,
          },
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
      const ids: number[] = p?.messageIds || [];
      const chatMap = chatId ? fdbClient.messagesByChatTgId.get(chatId) : undefined;
      if (!chatMap) return [];
      return ids.map((id) => chatMap.get(id)).filter(Boolean);
    }

    case 'fetchMessage': {
      const chatId = p?.chat?.id;
      const msg = chatId ? fdbClient.messagesByChatTgId.get(chatId)?.get(Number(p?.messageId)) : undefined;
      return msg ? { message: msg, users: [] } : undefined;
    }

    case 'sendMessageLocal': {
      const chat: ApiChat = p?.chat;
      if (!chat?.id) return undefined;
      const baseId = Math.max(Number(p?.lastMessageId || 0), 100);
      const localId = Number((baseId + 0.001 + (Date.now() % 899) / 1_000_000).toFixed(6));
      const localMsg: ApiMessage = {
        id: localId,
        chatId: chat.id,
        content: {
          ...(p?.text ? { text: { text: String(p.text) } } : {}),
          ...(p?.sticker ? { sticker: p.sticker } : {}),
        },
        date: Math.floor(Date.now() / 1000),
        isOutgoing: true,
        senderId: fdbClient.currentUser ? goUserIdToTgId(fdbClient.currentUser.uid) : undefined,
        sendingState: 'messageSendingStatePending',
        groupedId: p?.groupedId ? String(p.groupedId) : undefined,
      };
      fdbClient.emit({
        '@type': 'newMessage',
        id: localMsg.id,
        chatId: chat.id,
        message: localMsg,
      });
      return localMsg;
    }

    case 'sendMessage':
    case 'sendApiMessage': {
      const chat: ApiChat = p?.chat;
      if (!chat?.id) return undefined;
      const localMessageArg: ApiMessage | undefined = p?.localMessage || (args[1]?.id ? args[1] : undefined);
      const peer = resolveGoPeer(chat.id);
      if (!peer) return undefined;

      const text = String(p?.text || '');
      const attachment = p?.attachment;
      const sticker = p?.sticker;
      const poll = p?.poll;
      const groupedId = p?.groupedId ? String(p.groupedId) : undefined;
      const groupId = peer.channelType === 2 ? peer.channelId : undefined;
      const topicId = (groupId && p?.replyInfo?.replyToTopId)
        ? tgTopicIdToGoId(groupId, Number(p.replyInfo.replyToTopId))
        : undefined;

      const replyToGoMsgId = p?.replyInfo?.replyToMsgId
        ? tgMsgNumToGoId(chat.id, Number(p.replyInfo.replyToMsgId))
        : undefined;

      // 1. Poll creation
      if (poll) {
        const pollRes = await fdbClient.apiFetch<{ poll: any }>('/api/v1/polls', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            question: poll.summary?.question?.text || '投票',
            options: (poll.summary?.answers || []).map((a: any) => a.text?.text || String(a.text || '')),
            multi_select: Boolean(poll.summary?.isMultipleChoice),
            anonymous: !poll.summary?.isPublic,
          }),
        });
        if (pollRes?.poll) {
          const apiPoll = mapGoPollToApiPoll(pollRes.poll, fdbClient.currentUser?.uid);
          const msgNum = goMsgIdToTgNum(chat.id, `poll_${pollRes.poll.poll_id}`);
          const apiMsg: ApiMessage = {
            id: msgNum,
            chatId: chat.id,
            content: { pollId: pollRes.poll.poll_id },
            date: Math.floor(Date.now() / 1000),
            isOutgoing: true,
            senderId: goUserIdToTgId(fdbClient.currentUser!.uid),
          };
          fdbClient.emit({ '@type': 'updateMessagePoll', pollId: pollRes.poll.poll_id, pollUpdate: apiPoll });
          fdbClient.emit({ '@type': 'newMessage', chatId: chat.id, id: apiMsg.id, message: apiMsg });
        }
        return undefined;
      }

      // 2. Build payload (Text / Compressed Photo / Original Uncompressed File / Voice / Video / Sticker)
      const payload: Record<string, any> = {
        type: 1,
        text,
        ...(groupedId ? { grouped_id: groupedId } : {}),
        ...(replyToGoMsgId ? { reply_to_msg_id: replyToGoMsgId } : {}),
      };

      if (sticker) {
        payload.type = 7;
        payload.sticker_id = sticker.id;
        payload.emoji = sticker.emoji || '✨';
        payload.mime_type = sticker.isLottie ? 'application/x-tgsticker' : 'image/webp';
      } else if (attachment) {
        const blobUrl: string = attachment.blobUrl || attachment.compressedBlobUrl;
        let blob: Blob | undefined;
        if (blobUrl) {
          blob = await fetchBlobFromUrl(blobUrl);
        }
        if (blob) {
          const isVoice = Boolean(attachment.voice);
          const isImage = !attachment.shouldSendAsFile && (attachment.mimeType || blob.type || '').startsWith('image/');
          const isVideo = !attachment.shouldSendAsFile && (attachment.mimeType || blob.type || '').startsWith('video/');
          const kind = isVoice ? 'voice' : isImage ? 'image' : isVideo ? 'video' : 'file';
          const fname = attachment.filename || (isVoice ? 'voice.ogg' : isImage ? 'photo.jpg' : isVideo ? 'video.mp4' : 'file.bin');
          const durationMs = attachment.voice?.duration ? attachment.voice.duration * 1000 : 0;

          let videoMeta: { poster?: Blob; width?: number; height?: number; duration?: number } = {};
          if (isVideo) {
            videoMeta = await captureVideoPoster(blob);
          }

          if (onProgress) onProgress(0.25);
          const uploaded = await fdbClient.uploadFile(blob, fname, kind, durationMs, videoMeta.poster);
          if (onProgress) onProgress(0.95);

          payload.file_id = uploaded.file_id;
          payload.url = uploaded.url;
          if (uploaded.preview_url) payload.preview_url = uploaded.preview_url;
          if (uploaded.display_url) payload.display_url = uploaded.display_url;
          if (uploaded.poster_url) payload.poster_url = uploaded.poster_url;
          if (uploaded.thumb_data_uri) payload.thumb_data_uri = uploaded.thumb_data_uri;
          payload.file_name = uploaded.file_name || fname;
          payload.mime_type = uploaded.mime_type || attachment.mimeType || blob.type;
          payload.size_bytes = uploaded.size_bytes || blob.size;

          if (isVoice) {
            payload.type = 4;
            payload.duration_ms = durationMs || 3000;
            if (attachment.voice?.waveform) payload.waveform = attachment.voice.waveform;
          } else if (isImage) {
            payload.type = 2;
            const dims = attachment.quick || await getImageDimensions(blob);
            payload.width = uploaded.width || dims.width || 1280;
            payload.height = uploaded.height || dims.height || 960;
          } else if (isVideo) {
            payload.type = 9;
            payload.width = uploaded.width || videoMeta.width || attachment.quick?.width || 640;
            payload.height = uploaded.height || videoMeta.height || attachment.quick?.height || 360;
            payload.duration_ms = ((videoMeta.duration || attachment.quick?.duration || 5) * 1000);
          } else {
            // Uncompressed original image OR arbitrary file (1:1 "Send as File" parity!)
            payload.type = 3;
          }
        }
      }

      // Support Scheduled Messages when `scheduledAt` is specified
      if (p?.scheduledAt) {
        const sendAtIso = new Date(Number(p.scheduledAt) * 1000).toISOString();
        const schedRes = await fdbClient.apiFetch<{ scheduled?: { id: string; send_at: string } }>('/api/v1/scheduled', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            payload,
            send_at: sendAtIso,
          }),
        });
        if (schedRes?.scheduled) {
          const msgNum = goMsgIdToTgNum(chat.id, `sched_${schedRes.scheduled.id}`);
          const apiMsg: ApiMessage = {
            id: msgNum,
            chatId: chat.id,
            content: { text: { text } },
            date: Number(p.scheduledAt),
            isOutgoing: true,
            senderId: goUserIdToTgId(fdbClient.currentUser!.uid),
          };
          fdbClient.emit({
            '@type': 'newScheduledMessage',
            chatId: chat.id,
            id: apiMsg.id,
            message: apiMsg,
          });
        }
        return undefined;
      }

      const sendRes = await fdbClient.apiFetch<{ message: GoAuditMessage }>('/api/v1/messages/send', {
        method: 'POST',
        body: JSON.stringify({
          channel_id: peer.channelId,
          channel_type: peer.channelType,
          topic_id: topicId || '',
          ttl_sec: p?.chat?.ttlPeriod || 0,
          payload,
        }),
      });

      if (sendRes?.message) {
        const apiMsg = mapGoAuditMessageToApiMessage(sendRes.message, chat.id, fdbClient.currentUser?.uid, groupId);
        fdbClient.rememberMessage(chat.id, apiMsg, sendRes.message);
        if (onProgress) onProgress(1);

        if (localMessageArg?.id) {
          fdbClient.emit({
            '@type': 'updateMessageSendSucceeded',
            chatId: chat.id,
            localId: localMessageArg.id,
            message: apiMsg,
          });
        } else {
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
      }
      return undefined;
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
        const num = goMsgIdToTgNum(chat.id, `sched_${sm.id}`);
        return {
          id: num,
          chatId: chat.id,
          content: { text: { text: String(pay.text || '') } },
          date: isoToUnixSec(sm.send_at),
          isOutgoing: true,
          senderId: fdbClient.currentUser ? goUserIdToTgId(fdbClient.currentUser.uid) : undefined,
        };
      });
      return { messages };
    }

    case 'rescheduleMessage': {
      const chat: ApiChat = p?.chat;
      const msg: ApiMessage = p?.message;
      const scheduleDate = Number(p?.scheduleDate || 0);
      const rawId = chat?.id && msg?.id ? tgMsgNumToGoId(chat.id, msg.id) : undefined;
      const schedId = rawId?.replace(/^sched_/, '');
      if (schedId && scheduleDate > 0) {
        await fdbClient.apiFetch(`/api/v1/scheduled/${encodeURIComponent(schedId)}`, {
          method: 'PATCH',
          body: JSON.stringify({ send_at: new Date(scheduleDate * 1000).toISOString() }),
        }).catch(() => undefined);
      }
      return true;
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
      return true;
    }

    case 'sendScheduledMessages': {
      const chat: ApiChat = p?.chat;
      const ids: number[] = p?.ids || [];
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (peer && ids.length) {
        const res = await fdbClient.apiFetch<{ scheduled?: any[] }>(
          `/api/v1/scheduled?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}`,
        ).catch(() => ({ scheduled: [] }));
        for (const id of ids) {
          const rawId = tgMsgNumToGoId(chat.id, id);
          const schedId = rawId?.replace(/^sched_/, '');
          const found = (res?.scheduled || []).find((s) => s.id === schedId);
          if (found) {
            let pay: any = { type: 1, text: '' };
            try { pay = JSON.parse(found.payload_json || '{}'); } catch { /* ignore */ }
            await fdbClient.apiFetch('/api/v1/messages/send', {
              method: 'POST',
              body: JSON.stringify({ channel_id: peer.channelId, channel_type: peer.channelType, payload: pay }),
            }).catch(() => undefined);
            await fdbClient.apiFetch(`/api/v1/scheduled/${encodeURIComponent(schedId!)}`, { method: 'DELETE' }).catch(() => undefined);
          }
        }
      }
      return true;
    }

    // --- Cloud Drafts & Chat Preferences (Pin / Archive / Mute / Unread) ---
    case 'saveDraft': {
      const chat: ApiChat = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (!peer) return undefined;
      const text = String(p?.draft?.text?.text || '');
      const replyGoId = p?.draft?.replyInfo?.replyToMsgId
        ? tgMsgNumToGoId(chat.id, Number(p.draft.replyInfo.replyToMsgId))
        : '';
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
      const isMuted = Boolean(p?.isSilent || (p?.muteUntil && Number(p.muteUntil) > 0));
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/prefs', {
          method: 'PUT',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            is_muted: isMuted,
          }),
        }).catch(() => undefined);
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
      const chat: ApiChat = p?.chat;
      const msg: ApiMessage = p?.message;
      const newText = String(p?.text || '');
      if (!chat?.id || !msg?.id) return undefined;
      const peer = resolveGoPeer(chat.id);
      const goMsgId = tgMsgNumToGoId(chat.id, msg.id);
      if (peer && goMsgId) {
        await fdbClient.apiFetch('/api/v1/messages/edit', {
          method: 'POST',
          body: JSON.stringify({
            message_id: goMsgId,
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            new_text: newText,
          }),
        });
        fdbClient.emit({
          '@type': 'updateMessage',
          chatId: chat.id,
          id: msg.id,
          message: { content: { text: { text: newText } }, isEdited: true },
        });
      }
      return undefined;
    }

    case 'deleteMessages': {
      const chat: ApiChat = p?.chat;
      const messageIds: number[] = p?.messageIds || [];
      if (!chat?.id || !messageIds.length) return undefined;
      const peer = resolveGoPeer(chat.id);
      if (!peer) return undefined;

      for (const mid of messageIds) {
        const goMsgId = tgMsgNumToGoId(chat.id, mid);
        if (!goMsgId) continue;
        await fdbClient.apiFetch('/api/v1/messages/recall', {
          method: 'POST',
          body: JSON.stringify({
            message_id: goMsgId,
            channel_id: peer.channelId,
            channel_type: peer.channelType,
          }),
        }).catch(() => undefined);
      }
      return undefined;
    }

    case 'markMessageListRead':
    case 'markMessagesRead': {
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
      const messages = (res?.pins || [])
        .map((pin) => {
          const num = goMsgIdToTgNum(chat.id, pin.message_id);
          return chatMap?.get(num);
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
      const fromChat: ApiChat | undefined = p?.fromChat;
      const toChat: ApiChat = p?.toChat;
      const msgs: ApiMessage[] = p?.messages || [];
      const toPeer = toChat?.id ? resolveGoPeer(toChat.id) : undefined;
      if (!toPeer || !msgs.length) return undefined;
      const goMsgIds = msgs
        .map((m) => tgMsgNumToGoId(fromChat?.id || m.chatId, m.id))
        .filter(Boolean) as string[];
      if (goMsgIds.length > 0) {
        await fdbClient.apiFetch('/api/v1/messages/forward', {
          method: 'POST',
          body: JSON.stringify({
            message_ids: goMsgIds,
            target_channel_id: toPeer.channelId,
            target_channel_type: toPeer.channelType,
            hide_sender: Boolean(p?.withoutAuthor),
          }),
        });
      } else {
        for (const m of msgs) {
          const text = m.content?.text?.text || '[转发媒体消息]';
          await fdbClient.apiFetch('/api/v1/messages/send', {
            method: 'POST',
            body: JSON.stringify({
              channel_id: toPeer.channelId,
              channel_type: toPeer.channelType,
              payload: { type: 1, text: `↪️ 转发：${text}` },
            }),
          });
        }
      }
      return true;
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
      const wp: ApiWebPageFull = {
        mediaType: 'webpage',
        webpageType: 'full',
        id: String(Date.now()),
        url: res.preview.url || url,
        hash: 0,
        displayUrl: res.preview.url || url,
        siteName: res.preview.site_name,
        title: res.preview.title,
        description: res.preview.description,
      };
      return wp;
    }

    case 'fetchDefaultHistoryTtl': {
      return { period: defaultHistoryTtlSec };
    }

    case 'setChatTtl':
    case 'setDefaultHistoryTtl': {
      const period = Number(p?.period || 0);
      if (fnName === 'setDefaultHistoryTtl') {
        defaultHistoryTtlSec = period;
      }
      const chat: ApiChat | undefined = p?.chat;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      if (peer) {
        await fdbClient.apiFetch('/api/v1/channels/auto-delete', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            ttl_sec: period,
          }),
        }).catch(() => undefined);
        fdbClient.emit({
          '@type': 'updateChat',
          id: chat!.id,
          chat: { ttlPeriod: period },
        });
      }
      return true;
    }

    // --- Media Download & Custom Wallpapers ---
    case 'uploadWallpaper': {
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
      const url = String(p?.url || '');
      const mediaFormat: ApiMediaFormat = p?.mediaFormat ?? ApiMediaFormat.BlobUrl;
      if (!url) return undefined;

      const baseKey = url.split('?')[0];
      let targetUrl = mediaUrlRegistry.get(url)?.url || mediaUrlRegistry.get(baseKey)?.url;
      let mimeType = mediaUrlRegistry.get(url)?.mimeType || mediaUrlRegistry.get(baseKey)?.mimeType;

      if (!targetUrl) {
        const stickerMatch = baseKey.match(/^(?:document|sticker|stickerSet)(\d+)$/);
        if (stickerMatch) {
          const sid = stickerMatch[1];
          const builtinUrl = BUILTIN_STICKER_URL_BY_ID.get(sid);
          if (builtinUrl) {
            targetUrl = builtinUrl;
            mimeType = 'application/x-tgsticker';
          }
        }
      }

      if (!targetUrl) return undefined;

      const headers = new Headers();
      if (targetUrl.startsWith(getServerBaseUrl()) && fdbClient.token) {
        headers.set('Authorization', `Bearer ${fdbClient.token}`);
      }
      const rangeStart = typeof p?.start === 'number' && p.start >= 0 ? Math.floor(p.start) : undefined;
      const rangeEnd = typeof p?.end === 'number' && p.end > 0 ? Math.floor(p.end) : undefined;
      if (rangeStart !== undefined) {
        // Telegram's end is exclusive in progressive callers; HTTP Range end is inclusive
        const inclusiveEnd = rangeEnd !== undefined && rangeEnd > rangeStart ? rangeEnd - 1 : '';
        headers.set('Range', `bytes=${rangeStart}-${inclusiveEnd}`);
      }

      const res = await fetch(targetUrl, { headers });
      if (!res.ok && res.status !== 206) return undefined;

      const buf = await res.arrayBuffer();
      const detectedMime = mimeType || res.headers.get('Content-Type') || 'application/octet-stream';
      let fullSize = buf.byteLength;
      const contentRange = res.headers.get('Content-Range');
      if (contentRange) {
        const match = contentRange.match(/\/(\d+)$/);
        if (match) fullSize = Number(match[1]);
      } else {
        const cl = Number(res.headers.get('Content-Length') || 0);
        if (cl > fullSize) fullSize = cl;
      }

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
      return {
        hash: 'fdb_v3',
        sets: BUILTIN_STICKER_SETS,
      };
    }
    case 'fetchStickers': {
      const info = p?.stickerSet;
      const found = findBuiltinStickerSet(info?.shortName, info?.id) || BUILTIN_STICKER_SETS[0];
      return {
        set: found,
        stickers: found.stickers || [],
        packs: {},
      };
    }
    case 'fetchRecentStickers': {
      return {
        hash: 'fdb_recent',
        stickers: BUILTIN_STICKER_SETS[0].stickers?.slice(0, 8) || [],
      };
    }
    case 'fetchFavoriteStickers': {
      const all = BUILTIN_STICKER_SETS.flatMap((s) => s.stickers || []);
      return {
        hash: `fdb_fav_${faveStickerIds.size}`,
        stickers: all.filter((st) => faveStickerIds.has(st.id)),
      };
    }
    case 'faveSticker': {
      const stickerId = String(p?.sticker?.id || '');
      if (stickerId) {
        if (p?.isUnfave) faveStickerIds.delete(stickerId);
        else faveStickerIds.add(stickerId);
      }
      return true;
    }
    case 'searchStickers': {
      const q = String(p?.query || '').trim().toLowerCase();
      const all = BUILTIN_STICKER_SETS.flatMap((s) => s.stickers || []);
      const matched = q
        ? all.filter((st) => (st.emoji || '').includes(q) || st.id.includes(q))
        : all;
      return { hash: 'fdb_search', stickers: matched };
    }
    case 'fetchFeaturedStickers': {
      return {
        hash: 'fdb_feat',
        isPremium: false,
        sets: BUILTIN_STICKER_SETS,
      };
    }
    case 'fetchStickersForEmoji': {
      const emoji = String(p?.emoji || '');
      const matched = BUILTIN_STICKER_SETS.flatMap((s) => s.stickers || []).filter((st) => !emoji || st.emoji === emoji);
      return { hash: 'fdb_emoji', stickers: matched };
    }

    // --- Reactions & Polls ---
    case 'fetchAvailableReactions': {
      const list: ApiAvailableReaction[] = AVAILABLE_REACTION_EMOJIS.map((emoticon) => ({
        reaction: { type: 'emoji', emoticon },
        title: emoticon,
      }));
      return list;
    }
    case 'setDefaultReaction': {
      if (p?.reaction?.emoticon) {
        defaultQuickReaction = String(p.reaction.emoticon);
      }
      return true;
    }
    case 'sendReaction': {
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const reaction = p?.reactions?.[0];
      const emoji = reaction?.type === 'emoji' ? reaction.emoticon : defaultQuickReaction;
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const goMsgId = chat?.id ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (peer && goMsgId) {
        await fdbClient.apiFetch('/api/v1/messages/react', {
          method: 'POST',
          body: JSON.stringify({
            message_id: goMsgId,
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            emoji,
          }),
        }).catch(() => undefined);
      }
      return true;
    }
    case 'fetchMessageReactionsList': {
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const goMsgId = chat?.id && messageId ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!goMsgId) return { reactions: [], count: 0, users: [], chats: [] };
      const res = await fdbClient.apiFetch<{ reactions?: Record<string, string[]> }>(
        `/api/v1/messages/${encodeURIComponent(goMsgId)}/reactions`,
      ).catch(() => ({ reactions: {} }));
      const reactions: any[] = [];
      Object.entries(res?.reactions || {}).forEach(([emoji, uids]) => {
        (uids || []).forEach((uid) => {
          reactions.push({
            peerId: goUserIdToTgId(uid),
            reaction: { type: 'emoji', emoticon: emoji },
            addedDate: Math.floor(Date.now() / 1000),
          });
        });
      });
      return { reactions, count: reactions.length, users: [], chats: [] };
    }
    case 'sendPollVote': {
      const pollId = String(p?.pollId || '');
      const options: string[] = p?.options || [];
      if (pollId) {
        const res = await fdbClient.apiFetch<{ poll?: any }>(`/api/v1/polls/${encodeURIComponent(pollId)}/vote`, {
          method: 'POST',
          body: JSON.stringify({ option_indexes: options.map((o) => Number(o)) }),
        }).catch(() => undefined);
        if (res?.poll) {
          const mapped = mapGoPollToApiPoll(res.poll, fdbClient.currentUser?.uid);
          fdbClient.emit({ '@type': 'updateMessagePoll', pollId, pollUpdate: mapped });
        }
      }
      return true;
    }
    case 'closePoll': {
      const pollId = String(p?.poll?.summary?.id || p?.pollId || '');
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
    case 'loadPollOptionResults': {
      const pollId = String(p?.poll?.summary?.id || p?.pollId || '');
      if (!pollId) return { votes: [], users: [] };
      const res = await fdbClient.apiFetch<{ poll?: any }>(`/api/v1/polls/${encodeURIComponent(pollId)}`).catch(() => undefined);
      const optIdx = Number(p?.option ?? -1);
      const opt = (res?.poll?.options || []).find((o: any) => Number(o.index) === optIdx);
      const votes = (opt?.voter_uids || []).map((uid: string) => ({
        peerId: goUserIdToTgId(uid),
        date: Math.floor(Date.now() / 1000),
      }));
      return { votes, users: [] };
    }

    // --- Folders ---
    case 'fetchChatFolders': {
      const res = await fdbClient.apiFetch<{ folders?: GoFolder[] }>('/api/v1/folders').catch(() => ({ folders: [] }));
      const byId: Record<number, ApiChatFolder> = {};
      const orderedIds: number[] = [];
      folderTgToGoId.clear();
      (res?.folders || []).forEach((f, idx) => {
        const id = idx + 2;
        folderTgToGoId.set(id, f.id);
        const includedChatIds = (f.items || []).map((item) => (
          item.channel_type === 2 ? goGroupIdToTgId(item.channel_id) : goUserIdToTgId(item.channel_id)
        ));
        byId[id] = {
          id,
          title: { text: f.name },
          includedChatIds,
          excludedChatIds: [],
          pinnedChatIds: [],
        };
        orderedIds.push(id);
      });
      return { byId, orderedIds };
    }
    case 'editChatFolder': {
      const folder: ApiChatFolder = p?.folder || p;
      const title = folder?.title?.text || '自定义分组';
      const items = (folder?.includedChatIds || [])
        .map((cid) => resolveGoPeer(cid))
        .filter(Boolean)
        .map((peer) => ({ channel_id: peer!.channelId, channel_type: peer!.channelType }));
      const existingGoId = folder?.id ? folderTgToGoId.get(folder.id) : undefined;
      if (existingGoId) {
        await fdbClient.apiFetch(`/api/v1/folders/${encodeURIComponent(existingGoId)}`, {
          method: 'PATCH',
          body: JSON.stringify({ name: title }),
        }).catch(() => undefined);
        await fdbClient.apiFetch(`/api/v1/folders/${encodeURIComponent(existingGoId)}/items`, {
          method: 'PUT',
          body: JSON.stringify({ items }),
        }).catch(() => undefined);
      } else {
        await fdbClient.apiFetch('/api/v1/folders', {
          method: 'POST',
          body: JSON.stringify({ name: title, items }),
        }).catch(() => undefined);
      }
      return true;
    }
    case 'deleteChatFolder': {
      const goId = folderTgToGoId.get(Number(p?.id || p));
      if (goId) {
        await fdbClient.apiFetch(`/api/v1/folders/${encodeURIComponent(goId)}`, { method: 'DELETE' }).catch(() => undefined);
      }
      return true;
    }
    case 'sortChatFolders': {
      const ids: number[] = Array.isArray(p) ? p : (p?.ids || []);
      await Promise.allSettled(
        ids.map((tgId, idx) => {
          const goId = folderTgToGoId.get(tgId);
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
      const res = await fdbClient.apiFetch<{ available?: boolean }>(
        `/api/v1/account/username/check?username=${encodeURIComponent(username)}`,
      ).catch(() => ({ available: false }));
      return Boolean(res?.available);
    }

    case 'updateUsername': {
      const username = String(p?.username || p || '').replace(/^@/, '').trim();
      const res = await fdbClient.apiFetch<{ user?: GoUser }>('/api/v1/account/username', {
        method: 'PATCH',
        body: JSON.stringify({ username }),
      });
      if (res?.user) {
        fdbClient.currentUser = res.user;
        const mapped = mapGoUserToApiUser(res.user, res.user.uid);
        fdbClient.emit({
          '@type': 'updateCurrentUser',
          currentUser: mapped.user,
          currentUserFullInfo: mapped.fullInfo,
        });
      }
      return true;
    }

    case 'updateIsOnline': {
      if (fdbClient.isAuthenticated()) {
        fdbClient.sendWSJson({ type: 'ping', online: Boolean(p) });
      }
      return true;
    }

    case 'updateProfile': {
      const res = await fdbClient.apiFetch<{ user?: GoUser }>('/api/v1/account/profile', {
        method: 'PATCH',
        body: JSON.stringify({
          ...(p?.firstName !== undefined ? { nickname: [p.firstName, p.lastName].filter(Boolean).join(' ').trim() } : {}),
          ...(p?.about !== undefined ? { bio: p.about } : {}),
        }),
      });
      if (res?.user) {
        fdbClient.currentUser = res.user;
        const mapped = mapGoUserToApiUser(res.user, res.user.uid);
        fdbClient.emit({
          '@type': 'updateCurrentUser',
          currentUser: mapped.user,
          currentUserFullInfo: mapped.fullInfo,
        });
      }
      return true;
    }

    case 'uploadProfilePhoto': {
      const file: File | Blob | undefined = p?.photo?.file || p?.photo;
      if (file instanceof Blob) {
        const uploaded = await fdbClient.uploadFile(file, 'avatar.jpg', 'avatar');
        const res = await fdbClient.apiFetch<{ user?: GoUser }>('/api/v1/account/profile', {
          method: 'PATCH',
          body: JSON.stringify({ avatar_url: uploaded.url }),
        });
        if (res?.user) {
          fdbClient.currentUser = res.user;
          const mapped = mapGoUserToApiUser(res.user, res.user.uid);
          const tgId = mapped.user.id;
          registerMediaUrl(`avatar${tgId}`, resolveMediaUrl(uploaded.url), 'image/jpeg');
          fdbClient.emit({
            '@type': 'updateCurrentUser',
            currentUser: mapped.user,
            currentUserFullInfo: mapped.fullInfo,
          });
        }
      }
      return { photo: undefined };
    }

    case 'fetchAuthorizations': {
      const res = await fdbClient.apiFetch<{ sessions?: GoUserSession[] }>('/api/v1/account/sessions').catch(() => ({ sessions: [] }));
      const authorizations: Record<string, any> = {};
      (res?.sessions || []).forEach((s) => {
        const mapped = mapGoSessionToApiSession(s, fdbClient.sessionId);
        authorizations[mapped.hash] = mapped;
      });
      return { authorizations, ttlDays: 180 };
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

    // --- 1v1 WebRTC Audio/Video Calls ---
    case 'requestCall': {
      const user: ApiUser | undefined = p?.user;
      const isVideo = Boolean(p?.isVideo);
      if (user?.id) {
        const targetUid = tgIdToGoUserId(user.id);
        if (targetUid) {
          void webrtcCallManager.startCall(
            targetUid,
            user.id,
            user.firstName || user.usernames?.[0]?.username || targetUid,
            isVideo,
          );
        }
      }
      return undefined;
    }
    case 'discardCall': {
      webrtcCallManager.hangUp();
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
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const peer = chat?.id ? resolveGoPeer(chat.id) : undefined;
      const goMsgId = chat?.id && messageId ? tgMsgNumToGoId(chat.id, messageId) : undefined;
      if (!peer || !goMsgId) return undefined;
      const res = await fdbClient.apiFetch<{ comments?: any[] }>(
        `/api/v1/channels/${encodeURIComponent(peer.channelId)}/posts/${encodeURIComponent(goMsgId)}/comments`,
      ).catch(() => ({ comments: [] }));
      const messages: ApiMessage[] = (res?.comments || []).map((c) => ({
        id: goMsgIdToTgNum(chat.id, `cmt_${c.comment_id}`),
        chatId: chat.id,
        content: { text: { text: String(c.text || '') } },
        date: isoToUnixSec(c.created_at),
        isOutgoing: c.from_uid === fdbClient.currentUser?.uid,
        senderId: c.from_uid ? goUserIdToTgId(c.from_uid) : undefined,
      }));
      return { chatId: chat.id, threadId: messageId, messages, topMessageId: messageId };
    }

    case 'fetchPeerColors': {
      return buildOfficialPeerColors();
    }

    // --- Safe Empty Returns for Optional Subsystems (Zero Console Errors) ---
    case 'fetchTopUsers':
    case 'fetchTopInlineBots':
    case 'fetchTopBotApps':
    case 'fetchRecentEmojiStatuses':
    case 'fetchDefaultStatusEmojis':
    case 'fetchCollectibleEmojiStatuses':
    case 'fetchAvailableEffects':
    case 'fetchSavedGifs':
    case 'fetchAttachMenuBots':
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
    case 'fetchCustomEmojiSets':
    case 'fetchCustomEmoji':
    case 'fetchFeaturedEmojiStickers':
    case 'fetchEmojiKeywords':
    case 'fetchUnreadMentions':
    case 'fetchUnreadReactions':
    case 'fetchUnreadPolls':
    case 'fetchChatlistInvites':
    case 'fetchExportedChatInvites':
    case 'fetchChatInviteImporters':
    case 'fetchCommonChats':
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
