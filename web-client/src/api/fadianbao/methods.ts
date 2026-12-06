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
  GoFolder,
  GoForumTopic,
  GoGroup,
  GoLinkPreview,
  GoPinnedMessage,
  GoUser,
  GoUserSession,
} from './types';

import { fdbClient } from './client';
import { getServerBaseUrl } from './endpointRouter';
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
      return { wallpapers: [] };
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

    // --- Chats, Contacts & Presence ---
    case 'fetchChats': {
      if (!fdbClient.isAuthenticated()) return undefined;
      if (p?.archived) {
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

      const [contactsRes, groupsRes] = await Promise.all([
        fdbClient.apiFetch<{ contacts?: GoContact[] }>('/api/v1/contacts').catch(() => ({ contacts: [] })),
        fdbClient.apiFetch<{ groups?: GoGroup[] }>('/api/v1/groups').catch(() => ({ groups: [] })),
      ]);

      const contacts = contactsRes?.contacts || [];
      const groups = groupsRes?.groups || [];
      const me = fdbClient.currentUser!;

      // Query live online presence for all contacts
      const uidList = contacts.map((c) => c.uid).filter(Boolean);
      let presenceMap: Record<string, { online: boolean; last_seen_at?: string }> = {};
      if (uidList.length > 0) {
        const presRes = await fdbClient.apiFetch<{ presence?: Record<string, { online: boolean; last_seen_at?: string }> }>(
          `/api/v1/presence?uids=${encodeURIComponent(uidList.join(','))}`,
        ).catch(() => ({ presence: {} }));
        presenceMap = presRes?.presence || {};
      }

      const users: ApiUser[] = [];
      const userStatusesById: Record<string, ApiUserStatus> = {};
      const chats: ApiChat[] = [];
      const chatIds: string[] = [];
      const messages: ApiMessage[] = [];
      const lastMessageByChatId: Record<string, number> = {};
      const threadReadStatesById: Record<string, any> = {};

      // Self user (Saved Messages)
      const selfMapped = mapGoUserToApiUser(me, me.uid);
      users.push(selfMapped.user);
      userStatusesById[selfMapped.user.id] = selfMapped.status;

      // Contacts -> Private Chats
      for (const c of contacts) {
        const pres = presenceMap[c.uid];
        if (pres) {
          c.online = pres.online;
          if (pres.last_seen_at) c.last_seen_at = pres.last_seen_at;
        }
        fdbClient.usersByUid.set(c.uid, c);
        const mapped = mapGoUserToApiUser(c, me.uid);
        users.push(mapped.user);
        userStatusesById[mapped.user.id] = mapped.status;

        const chat = mapGoUserToPrivateChat(c, me.uid);
        chats.push(chat);
        chatIds.push(chat.id);
        threadReadStatesById[chat.id] = {
          unreadCount: 0,
          unreadMentionsCount: 0,
          unreadReactionsCount: 0,
        };
      }

      // Groups / Forum Supergroups / Broadcast Channels
      for (const g of groups) {
        fdbClient.groupsById.set(g.group_id, g);
        const { chat } = mapGoGroupToApiChat(g, me.uid, me.role);
        chats.push(chat);
        chatIds.push(chat.id);
        threadReadStatesById[chat.id] = {
          unreadCount: 0,
          unreadMentionsCount: 0,
          unreadReactionsCount: 0,
        };
      }

      // Also include Saved Messages (self chat) at end of chat list
      const savedChat = mapGoUserToPrivateChat(me, me.uid);
      if (!chatIds.includes(savedChat.id)) {
        chats.push(savedChat);
        chatIds.push(savedChat.id);
        threadReadStatesById[savedChat.id] = {
          unreadCount: 0,
          unreadMentionsCount: 0,
          unreadReactionsCount: 0,
        };
      }

      // Fetch latest message for top chats in parallel so chat list previews & ordering are populated immediately
      await Promise.allSettled(
        chatIds.slice(0, 25).map(async (tgChatId) => {
          const peer = resolveGoPeer(tgChatId);
          if (!peer) return;
          const hist = await fdbClient.apiFetch<{ messages?: GoAuditMessage[] }>(
            `/api/v1/messages/history?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}&limit=1`,
          );
          const lastRaw = hist?.messages?.[hist.messages.length - 1];
          if (lastRaw) {
            const apiMsg = mapGoAuditMessageToApiMessage(
              lastRaw,
              tgChatId,
              me.uid,
              peer.channelType === 2 ? peer.channelId : undefined,
            );
            fdbClient.rememberMessage(tgChatId, apiMsg, lastRaw);
            messages.push(apiMsg);
            lastMessageByChatId[tgChatId] = apiMsg.id;
          }
        }),
      );

      // Sort chatIds by most recent message date desc
      const msgById = new Map<number, ApiMessage>(messages.map((m) => [m.id, m]));
      chatIds.sort((a, b) => {
        const ma = lastMessageByChatId[a] ? msgById.get(lastMessageByChatId[a])?.date || 0 : 0;
        const mb = lastMessageByChatId[b] ? msgById.get(lastMessageByChatId[b])?.date || 0 : 0;
        return mb - ma;
      });

      return {
        chatIds,
        chats,
        users,
        userStatusesById,
        draftsById: {},
        aiStylesById: {},
        threadReadStatesById,
        threadInfos: [],
        orderedPinnedIds: [],
        totalChatCount: chatIds.length,
        messages,
        notifyExceptionById: {},
        lastMessageByChatId,
        isFullyLoaded: true,
      };
    }

    case 'fetchContactList': {
      const res = await fdbClient.apiFetch<{ contacts?: GoContact[] }>('/api/v1/contacts').catch(() => ({ contacts: [] }));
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
        const g = fdbClient.groupsById.get(peer.channelId);
        if (g) {
          const { fullInfo } = mapGoGroupToApiChat(g, fdbClient.currentUser?.uid, fdbClient.currentUser?.role);
          if (pinnedMessageId) {
            (fullInfo as any).pinnedMessageId = pinnedMessageId;
          }
          return {
            fullInfo,
            chats: [chat],
            userStatusesById: {},
            membersCount: g.member_uids?.length || 1,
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

    // --- Groups, Channels & Forum Topics ---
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
    case 'leaveChannel': {
      const groupId = tgIdToGoGroupId(p?.chat?.id || p?.channelId);
      const targetUid = p?.user ? tgIdToGoUserId(p.user.id) : fdbClient.currentUser?.uid;
      if (groupId && targetUid) {
        await fdbClient.apiFetch(
          `/api/v1/groups/${encodeURIComponent(groupId)}/members/${encodeURIComponent(targetUid)}`,
          { method: 'DELETE' },
        );
      }
      return true;
    }

    case 'editChatTitle':
    case 'editChatAbout': {
      const groupId = tgIdToGoGroupId(p?.chat?.id);
      if (groupId) {
        await fdbClient.apiFetch(`/api/v1/groups/${encodeURIComponent(groupId)}/settings`, {
          method: 'PATCH',
          body: JSON.stringify({
            ...(p?.title !== undefined ? { name: p.title } : {}),
            ...(p?.about !== undefined ? { description: p.about } : {}),
          }),
        });
      }
      return true;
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

    // --- Messages, History, Media Upload, Drag & Drop Photos/Albums/Files, Anti-Recall ---
    case 'fetchMessages': {
      const chat: ApiChat = p?.chat;
      if (!chat?.id) return undefined;
      const peer = resolveGoPeer(chat.id);
      if (!peer) {
        return { messages: [], users: [], chats: [], count: 0, topics: [] };
      }

      const limit = Math.min(Number(p?.limit || 60), 200);
      const res = await fdbClient.apiFetch<{ messages?: GoAuditMessage[]; anti_recall_policy?: string }>(
        `/api/v1/messages/history?channel_id=${encodeURIComponent(peer.channelId)}&channel_type=${peer.channelType}&limit=${limit}`,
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

      // Apply offsetId paging if caller is scrolling older history (we already loaded full slice, avoid infinite loop)
      let filtered = mapped;
      if (p?.offsetId && p?.addOffset === 0) {
        filtered = mapped.filter((m) => m.id < Number(p.offsetId));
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

          if (onProgress) onProgress(0.25);
          const uploaded = await fdbClient.uploadFile(blob, fname, kind, durationMs);
          if (onProgress) onProgress(0.95);

          payload.file_id = uploaded.file_id;
          payload.url = uploaded.url;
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
            payload.width = dims.width || 1280;
            payload.height = dims.height || 960;
          } else if (isVideo) {
            payload.type = 9;
            payload.width = attachment.quick?.width || 640;
            payload.height = attachment.quick?.height || 360;
            payload.duration_ms = (attachment.quick?.duration || 5) * 1000;
          } else {
            // Uncompressed original image OR arbitrary file (1:1 "Send as File" parity!)
            payload.type = 3;
          }
        }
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

    case 'markMessageListRead': {
      const chat: ApiChat = p?.chat;
      const maxId = Number(p?.maxId || 0);
      if (!chat?.id) return undefined;
      const peer = resolveGoPeer(chat.id);
      const goMsgId = maxId ? tgMsgNumToGoId(chat.id, maxId) : '';
      if (peer && goMsgId) {
        void fdbClient.apiFetch('/api/v1/messages/read', {
          method: 'POST',
          body: JSON.stringify({
            channel_id: peer.channelId,
            channel_type: peer.channelType,
            last_read_message_id: goMsgId,
          }),
        }).catch(() => undefined);
      }
      return undefined;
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
      if (peer) {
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

    case 'forwardMessages': {
      const toChat: ApiChat = p?.toChat;
      const msgs: ApiMessage[] = p?.messages || [];
      const toPeer = toChat?.id ? resolveGoPeer(toChat.id) : undefined;
      if (!toPeer || !msgs.length) return undefined;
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

    case 'setChatTtl':
    case 'setDefaultHistoryTtl': {
      const period = Number(p?.period || 0);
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

    // --- Media Download (Server Media + Local 30 Animated .tgs Stickers) ---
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

      const res = await fetch(targetUrl, { headers });
      if (!res.ok) return undefined;

      const buf = await res.arrayBuffer();
      const detectedMime = mimeType || res.headers.get('Content-Type') || 'application/octet-stream';

      if (mediaFormat === ApiMediaFormat.Text) {
        return {
          dataBlob: new TextDecoder().decode(buf),
          mimeType: detectedMime,
          fullSize: buf.byteLength,
        };
      }
      if (mediaFormat === ApiMediaFormat.Progressive) {
        return {
          dataBlob: '',
          arrayBuffer: buf,
          mimeType: detectedMime,
          fullSize: buf.byteLength,
        };
      }

      return {
        dataBlob: new Blob([buf], { type: detectedMime }),
        mimeType: detectedMime,
        fullSize: buf.byteLength,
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
      return {
        hash: 'fdb_fav',
        stickers: BUILTIN_STICKER_SETS[0].stickers?.slice(0, 4) || [],
      };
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
    case 'sendReaction': {
      const chat: ApiChat = p?.chat;
      const messageId = Number(p?.messageId || 0);
      const reaction = p?.reactions?.[0];
      const emoji = reaction?.type === 'emoji' ? reaction.emoticon : '👍';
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

    // --- Folders ---
    case 'fetchChatFolders': {
      const res = await fdbClient.apiFetch<{ folders?: GoFolder[] }>('/api/v1/folders').catch(() => ({ folders: [] }));
      const byId: Record<number, ApiChatFolder> = {};
      const orderedIds: number[] = [];
      (res?.folders || []).forEach((f, idx) => {
        const id = idx + 2;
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
      await fdbClient.apiFetch('/api/v1/folders', {
        method: 'POST',
        body: JSON.stringify({ name: title, items }),
      }).catch(() => undefined);
      return true;
    }

    // --- Profile & Active Sessions ---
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
          registerMediaUrl(`avatar${tgId}`, uploaded.url, 'image/jpeg');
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

    // --- Channel Views ---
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

    case 'fetchPeerColors': {
      return buildOfficialPeerColors();
    }

    // --- Safe Empty Returns for Telegram-only Optional Subsystems (Zero Console Errors!) ---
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
    case 'fetchBlockedUsers':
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
    case 'fetchScheduledHistory':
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
