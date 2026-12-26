import { getActions, getGlobal } from '../global';

import type {
  ApiChatType, ApiFormattedText, LinkContext,
} from '../api/types';
import type { DeepLinkMethod } from './deepLinkParser';
import { LeftColumnContent } from '../types';

import {
  goGroupIdToTgId,
  goUserIdToTgId,
} from '../api/fadianbao/idMap';
import {
  API_CHAT_TYPES, RE_FDB_LINK, RE_TG_LINK, TON_CURRENCY_CODE, WALLET_BOT_USERNAME,
} from '../config';
import { selectTabState } from '../global/selectors/tabs';
import { IS_BAD_URL_PARSER } from './browser/globalEnvironment';
import { isTrustedFdbHttpUrl, RE_TON_TRANSFER_LINK, tryParseDeepLink } from './deepLinkParser';
import { parseTonTransferLink } from './tonAddress';
import { buildTonConnectLinkFromStartApp, isTonConnectLink, parseTonConnectLink } from './tonConnectLink';

function openTonConnectLink(url: string) {
  const actions = getActions();

  void parseTonConnectLink(url).then((request) => {
    actions.openWalletTonConnect(request);
  }).catch(() => {
    actions.showNotification({ message: { key: 'WalletConnectInvalid' } });
  });
}

function safeDecodeURIComponent(value: string): string {
  try {
    return decodeURIComponent(value);
  } catch {
    return '';
  }
}

export function resolveDeeplinkPeerToChatId(rawPeer: string): string {
  const trimmed = String(rawPeer || '').trim();
  if (!trimmed) return '';
  if (/^-?\d+$/.test(trimmed)) return trimmed;
  if (trimmed.startsWith('g_')) return goGroupIdToTgId(trimmed);
  return goUserIdToTgId(trimmed);
}

function dispatchMessageDeeplink(rawPeer: string, rawMsgId: string): boolean {
  const actions = getActions();
  const trimmedMsgId = String(rawMsgId || '').trim();
  if (!/^[1-9]\d*$/.test(trimmedMsgId)) {
    return false;
  }
  const chatId = resolveDeeplinkPeerToChatId(rawPeer);
  const messageId = Number(trimmedMsgId);
  if (!chatId || !Number.isSafeInteger(messageId) || messageId <= 0) {
    return false;
  }
  actions.focusMessage({ chatId, messageId });
  return true;
}

export const processDeepLink = (url: string, linkContext?: LinkContext): boolean => {
  const actions = getActions();

  // Branded FaDianBao invite, contact, message, chatlist, call & hash links:
  // fdb://join/<slug>, fdb://msg/<peer>/<msgId>, fdb://addlist/<slug>, fdb://call/<callId>,
  // https://.../#msg/<peer>/<msgId>, https://.../#addlist/<slug>, https://.../#call/<callId>,
  // https://<any-origin>/join/<slug>, /joinchat/<slug>, /msg/<peer>/<msgId>, /addlist/<slug>, /call/<callId>
  if (RE_FDB_LINK.test(url)) {
    if (/%(?![0-9a-fA-F]{2})/.test(url)) {
      return false;
    }
    try {
      const parsed = new URL(url.replace(RE_FDB_LINK, 'https://fdb.local/'));
      const trimmedPath = parsed.pathname.replace(/^\/+|\/+$/g, '');
      if (trimmedPath && trimmedPath.split('/').some((seg) => seg === '')) {
        return false;
      }
      const rawSegments = trimmedPath ? trimmedPath.split('/') : [];
      const segments = rawSegments.map((part) => safeDecodeURIComponent(part));
      const first = segments[0] || '';
      const lowerFirst = first.toLowerCase();
      if (lowerFirst === 'join' || lowerFirst === 'joinchat') {
        const hash = segments[1] || parsed.searchParams.get('invite') || '';
        if (hash) {
          actions.checkChatInvite({ hash });
          return true;
        }
        return false;
      } else if (lowerFirst === 'msg') {
        if (rawSegments.length === 3 && segments[1] && segments[2] && dispatchMessageDeeplink(segments[1], segments[2])) {
          return true;
        }
        return false;
      } else if (lowerFirst === 'addlist') {
        const slug = segments[1] || parsed.searchParams.get('slug') || '';
        if (slug) {
          actions.checkChatlistInvite({ slug });
          return true;
        }
        return false;
      } else if (lowerFirst === 'call') {
        const callId = segments[1] || parsed.searchParams.get('id') || '';
        if (callId) {
          actions.requestMasterAndJoinGroupCall({ id: callId, accessHash: '0' });
          return true;
        }
        return false;
      } else if (lowerFirst === 'contact') {
        const token = segments[1] || parsed.searchParams.get('token') || '';
        if (token) {
          actions.openChatByContactToken({ token });
          return true;
        }
        return false;
      } else if (lowerFirst === 'u') {
        if (!segments[1]) return false;
        if (segments[2]?.toLowerCase() === 's') {
          const rawStory = segments[3] || '';
          const numStoryId = Number(rawStory);
          if (
            rawSegments.length === 4
            && /^[1-9]\d*$/.test(rawStory)
            && Number.isSafeInteger(numStoryId)
            && numStoryId > 0
          ) {
            actions.openStoryViewerByUsername({
              username: segments[1].replace(/^@+/, ''),
              storyId: numStoryId,
            });
            return true;
          }
          return false;
        }
        if (rawSegments.length > 2) return false;
        actions.openChatByUsername({ username: segments[1].replace(/^@+/, '') });
        return true;
      } else if (lowerFirst === 'resolve') {
        const domain = parsed.searchParams.get('domain');
        const phone = parsed.searchParams.get('phone');
        if (domain) {
          actions.openChatByUsername({ username: domain.replace(/^@+/, '') });
          return true;
        }
        if (phone) {
          actions.openChatByPhoneNumber({ phoneNumber: phone.replace(/[^\d]/g, '') });
          return true;
        }
        return false;
      } else if (first.startsWith('+') && first.length > 1) {
        const rawRest = first.slice(1);
        if (/^[0-9]{6,16}$/.test(rawRest)) {
          actions.openChatByPhoneNumber({ phoneNumber: rawRest });
        } else {
          actions.checkChatInvite({ hash: rawRest });
        }
        return true;
      }
    } catch {
      // Fall through to generic deep-link parser
    }
  }

  const isTrustedHttp = isTrustedFdbHttpUrl(url);

  // Check origin hash links FIRST (strictly restricted to trusted FDB origins)
  if (isTrustedHttp) {
    const originMsgHashMatch = url.match(/^https?:\/\/[^#]+#\/?msg\/([^/\s?#]+)\/([1-9]\d*)\/?(?:[?#].*)?$/i);
    if (originMsgHashMatch?.[1] && originMsgHashMatch?.[2]) {
      const peer = safeDecodeURIComponent(originMsgHashMatch[1]);
      return Boolean(peer && dispatchMessageDeeplink(peer, originMsgHashMatch[2]));
    }

    if (/^https?:\/\/[^#]+#\/?u\/[^/\s?#]+\/s(?:\/|$|[?#])/i.test(url)) {
      const originStoryHashMatch = url.match(/^https?:\/\/[^#]+#\/?u\/([^/\s?#]+)\/s\/([1-9]\d*)\/?(?:[?#].*)?$/i);
      if (originStoryHashMatch?.[1] && originStoryHashMatch?.[2]) {
        const username = safeDecodeURIComponent(originStoryHashMatch[1]).replace(/^@+/, '');
        const storyId = Number(originStoryHashMatch[2]);
        if (username && Number.isSafeInteger(storyId) && storyId > 0) {
          actions.openStoryViewerByUsername({ username, storyId });
          return true;
        }
      }
      return false;
    }

    const originHashMatch = url.match(/^https?:\/\/[^#]+#\/?(join|joinchat|contact|u|addlist|call)\/([^/\s?#]+)\/?(?:[?#].*)?$/i);
    if (originHashMatch?.[1] && originHashMatch?.[2]) {
      const kind = originHashMatch[1].toLowerCase();
      const val = safeDecodeURIComponent(originHashMatch[2]);
      if (!val) return false;
      if (kind === 'join' || kind === 'joinchat') {
        actions.checkChatInvite({ hash: val });
      } else if (kind === 'addlist') {
        actions.checkChatlistInvite({ slug: val });
      } else if (kind === 'call') {
        actions.requestMasterAndJoinGroupCall({ id: val, accessHash: '0' });
      } else if (kind === 'contact') {
        actions.openChatByContactToken({ token: val });
      } else {
        actions.openChatByUsername({ username: val.replace(/^@+/, '') });
      }
      return true;
    }

    // Reject malformed #msg/ or /msg/ links cleanly instead of falling through
    if (/^https?:\/\/(?:[^#]+#\/?msg\/|[^/\s?#]+\/msg\/)/i.test(url)) {
      const httpMsgMatch = url.match(/^https?:\/\/[^/\s?#]+\/msg\/([^/\s?#]+)\/([1-9]\d*)\/?(?:[?#].*)?$/i);
      if (httpMsgMatch?.[1] && httpMsgMatch?.[2]) {
        const peer = safeDecodeURIComponent(httpMsgMatch[1]);
        return Boolean(peer && dispatchMessageDeeplink(peer, httpMsgMatch[2]));
      }
      return false;
    }

    // Trusted-origin /join/, /joinchat/, /addlist/, /call/ path links
    const trustedOriginPathMatch = url.match(/^https?:\/\/[^/\s?#]+\/(join|joinchat|addlist|call)\/([^/\s?#]+)\/?(?:[?#].*)?$/i);
    if (trustedOriginPathMatch?.[1] && trustedOriginPathMatch?.[2]) {
      const kind = trustedOriginPathMatch[1].toLowerCase();
      const val = safeDecodeURIComponent(trustedOriginPathMatch[2]);
      if (!val) return false;
      if (kind === 'join' || kind === 'joinchat') {
        actions.checkChatInvite({ hash: val });
      } else if (kind === 'addlist') {
        actions.checkChatlistInvite({ slug: val });
      } else {
        actions.requestMasterAndJoinGroupCall({ id: val, accessHash: '0' });
      }
      return true;
    }

    // Trusted-origin /u/<user>/s/<storyId> (strict [1-9]\d*, never fall through to openChatByUsername)
    if (/^https?:\/\/[^/\s?#]+\/u\/[^/\s?#]+\/s(?:\/|$|[?#])/i.test(url)) {
      const storyMatch = url.match(/^https?:\/\/[^/\s?#]+\/u\/([^/\s?#]+)\/s\/([1-9]\d*)\/?(?:[?#].*)?$/i);
      if (storyMatch?.[1] && storyMatch?.[2]) {
        const username = safeDecodeURIComponent(storyMatch[1]).replace(/^@+/, '');
        const storyId = Number(storyMatch[2]);
        if (username && Number.isSafeInteger(storyId) && storyId > 0) {
          actions.openStoryViewerByUsername({
            username,
            storyId,
          });
          return true;
        }
      }
      return false;
    }

    const brandedHttpMatch = url.match(new RegExp(
      '^https?:\\/\\/(?:www\\.)?(?:aiwl2027\\.com|fdb\\.im|fadianbao\\.im)\\/'
      + '(?:contact\\/([^/\\s?#]+)|u\\/([^/\\s?#]+)|\\+([^/\\s?#]+))\\/?(?:[?#].*)?$',
      'i',
    ));
    if (brandedHttpMatch) {
      if (brandedHttpMatch[1]) {
        const token = safeDecodeURIComponent(brandedHttpMatch[1]);
        if (!token) return false;
        actions.openChatByContactToken({ token });
        return true;
      }
      if (brandedHttpMatch[2]) {
        const username = safeDecodeURIComponent(brandedHttpMatch[2]).replace(/^@+/, '');
        if (!username) return false;
        actions.openChatByUsername({ username });
        return true;
      }
      if (brandedHttpMatch[3]) {
        const slugOrPhone = safeDecodeURIComponent(brandedHttpMatch[3]);
        if (!slugOrPhone) return false;
        if (/^[0-9]{6,16}$/.test(slugOrPhone)) {
          actions.openChatByPhoneNumber({ phoneNumber: slugOrPhone });
        } else {
          actions.checkChatInvite({ hash: slugOrPhone });
        }
        return true;
      }
    }

    // Trusted custom-origin /u/<username> and /contact/<token> links
    const trustedUserContactMatch = url.match(/^https?:\/\/[^/\s?#]+\/(u|contact)\/([^/\s?#]+)\/?(?:[?#].*)?$/i);
    if (trustedUserContactMatch?.[1] && trustedUserContactMatch?.[2]) {
      const val = safeDecodeURIComponent(trustedUserContactMatch[2]);
      if (!val) return false;
      if (trustedUserContactMatch[1].toLowerCase() === 'contact') {
        actions.openChatByContactToken({ token: val });
      } else {
        actions.openChatByUsername({ username: val.replace(/^@+/, '') });
      }
      return true;
    }
  }

  const brandedRootUsernameMatch = url.match(
    /^https?:\/\/(?:www\.)?(?:aiwl2027\.com|fdb\.im|fadianbao\.im)\/([a-zA-Z][a-zA-Z0-9_]{3,31})\/?(?:[?#].*)?$/i,
  );
  if (brandedRootUsernameMatch?.[1]) {
    const candidate = brandedRootUsernameMatch[1];
    const lower = candidate.toLowerCase();
    const reserved = new Set([
      'api', 'assets', 'dl', 'downloads', 'get', 'admin', 'privacy', 'terms',
      'join', 'joinchat', 'contact', 'addlist', 'addstickers', 'addemoji', 'addtheme', 'login', 'auth', 'media',
      'msg', 'call',
    ]);
    if (!reserved.has(lower)) {
      actions.openChatByUsername({ username: candidate });
      return true;
    }
  }

  // Claimed even without the wallet, or `ton://…` would go through the `https` parsing
  const isWalletAvailable = getGlobal().appConfig.isWalletAvailable;

  if (isTonConnectLink(url)) {
    if (isWalletAvailable) openTonConnectLink(url);

    return true;
  }

  const transferLink = parseTonTransferLink(url);

  if (transferLink) {
    if (!isWalletAvailable || selectTabState(getGlobal()).walletModal) return true;

    actions.openWalletModal({
      initialRecipient: transferLink.address ?? '',
      initialAmount: transferLink.amount,
      initialComment: transferLink.comment,
      isInitialCommentEncrypted: transferLink.isCommentEncrypted,
    });

    return true;
  }

  // Must not fall through to the `t.me` parsing, which would read the path as the `transfer` username
  if (RE_TON_TRANSFER_LINK.test(url)) {
    if (isWalletAvailable) actions.showNotification({ message: { key: 'WalletSendInvalidAddress' } });

    return true;
  }

  const parsedLink = tryParseDeepLink(url);
  if (parsedLink) {
    switch (parsedLink.type) {
      case 'languageLink':
        actions.openLanguageModal({ langCode: parsedLink.langCode });
        return true;
      case 'privateMessageLink':
        actions.openPrivateChannel({
          id: parsedLink.channelId,
          threadId: parsedLink.threadId,
          messageId: parsedLink.messageId,
          commentId: parsedLink.commentId,
          timestamp: parsedLink.timestamp,
          linkContext,
        });
        return true;
      case 'publicMessageLink': {
        actions.openChatByUsername({
          username: parsedLink.username,
          threadId: parsedLink.threadId,
          messageId: parsedLink.messageId,
          commentId: parsedLink.commentId,
          timestamp: parsedLink.timestamp,
          linkContext,
        });
        return true;
      }
      case 'publicUsernameOrBotLink': {
        // A dApp addresses the wallet through the wallet bot's link; without the wallet it opens the bot
        const tonConnectUrl = isWalletAvailable && parsedLink.username.toLowerCase() === WALLET_BOT_USERNAME
          && parsedLink.startApp ? buildTonConnectLinkFromStartApp(parsedLink.startApp) : undefined;

        if (tonConnectUrl) {
          openTonConnectLink(tonConnectUrl);

          return true;
        }

        const choose = parseChooseParameter(parsedLink.choose);

        actions.openChatByUsername({
          username: parsedLink.username,
          startParam: parsedLink.start,
          startGroup: parsedLink.startGroup,
          ref: parsedLink.ref,
          text: parsedLink.text,
          startApp: parsedLink.startApp,
          mode: parsedLink.mode,
          startAttach: parsedLink.startAttach,
          attach: parsedLink.attach,
          choose,
          originalParts: [parsedLink.username, parsedLink.appName],
          isDirect: parsedLink.isDirect,
          noPaidMessagesToken: parsedLink.noPaidMessagesToken,
        });
        return true;
      }
      case 'groupCallLink':
        actions.joinVoiceChatByLink({
          username: parsedLink.username,
          inviteHash: parsedLink.inviteHash,
        });
        return true;
      case 'contactLink':
        actions.openChatByContactToken({
          token: parsedLink.token,
          noPaidMessagesToken: parsedLink.noPaidMessagesToken,
        });
        return true;
      case 'privateChannelLink': {
        actions.openPrivateChannel({
          id: parsedLink.channelId,
        });
        return true;
      }
      case 'businessChatLink':
        actions.resolveBusinessChatLink({
          slug: parsedLink.slug,
        });
        return true;
      case 'premiumReferrerLink':
        actions.openPremiumModal();
        return true;
      case 'premiumMultigiftLink':
        actions.openGiftRecipientPicker();
        return true;
      case 'chatBoostLink':
        actions.processBoostParameters({
          usernameOrId: (parsedLink.username || parsedLink.id)!,
          isPrivate: Boolean(parsedLink.id),
        });
        return true;
      case 'giftUniqueLink':
        actions.openUniqueGiftBySlug({ slug: parsedLink.slug });
        return true;
      case 'giftAuctionLink':
        actions.openGiftAuctionBySlug({ slug: parsedLink.slug });
        return true;
      case 'settings': {
        switch (parsedLink.path?.split('/')[0]) {
          case 'premium':
            actions.openPremiumModal();
            return true;
          case 'stars':
            actions.openStarsBalanceModal({});
            return true;
          case 'ton':
            actions.openStarsBalanceModal({ currency: TON_CURRENCY_CODE });
            return true;
          case 'send-gift':
            actions.openGiftRecipientPicker();
            return true;
        }

        if (parsedLink.path) {
          actions.openSettingsLink({ path: parsedLink.path });
        } else {
          actions.openLeftColumnContent({ contentKey: LeftColumnContent.Settings });
        }
        return true;
      }
      case 'stars':
        actions.openStarsBalanceModal({});
        return true;
      case 'ton':
        actions.openStarsBalanceModal({ currency: TON_CURRENCY_CODE });
        return true;
      case 'sendGramsLink': {
        if (!isWalletAvailable) break;

        const tonConnectUrl = parsedLink.startApp ? buildTonConnectLinkFromStartApp(parsedLink.startApp) : undefined;

        if (tonConnectUrl) {
          openTonConnectLink(tonConnectUrl);

          return true;
        }

        actions.openWalletTransferLink({
          to: parsedLink.to,
          amount: parsedLink.amount,
          comment: parsedLink.comment,
          isCommentEncrypted: parsedLink.isCommentEncrypted,
        });

        return true;
      }
      case 'oauth':
        if (linkContext?.type !== 'inner') return false;
        actions.requestLinkUrlAuth({ url: parsedLink.url });
        return true;
      case 'newBotLink':
        actions.openBotCreationModal({
          managerUsername: parsedLink.managerUsername,
          suggestedName: parsedLink.name,
          suggestedUsername: parsedLink.username,
        });
        return true;
      case 'botInviteLink':
        if (parsedLink.username) actions.openBotInviteModal({ username: parsedLink.username });
        return true;
      default:
        break;
    }
  }

  if (!url.match(RE_TG_LINK)) {
    return false;
  }

  const urlToParse = IS_BAD_URL_PARSER ? url.replace(/^tg:\/\//, 'https://') : url;

  const {
    protocol, searchParams, hostname,
  } = new URL(urlToParse);

  if (protocol !== 'tg:') return false;

  const method = hostname as DeepLinkMethod;
  const params = Object.fromEntries(searchParams);

  const {
    checkChatInvite,
    openChatByUsername,
    openChatByPhoneNumber,
    openStickerSet,
    openInvoice,
    openChatWithDraft,
    checkChatlistInvite,
    openStoryViewerByUsername,
    checkGiftCode,
    openStarsBalanceModal,
  } = actions;

  switch (method) {
    case 'resolve': {
      const {
        domain, phone, post, comment, start, startattach, attach, thread, topic,
        appname, startapp, mode, story, text, free,
      } = params;

      const threadId = Number(thread) || Number(topic) || undefined;

      if (domain !== 'telegrampassport') {
        if (appname) {
          openChatByUsername({
            username: domain,
            startApp: startapp,
            mode,
            originalParts: [domain, appname],
            text,
          });
        } else if (phone) {
          const phoneNumber = phone.match(/^[+ ]?(\d+)$/)?.[1];
          if (!phoneNumber) return false;

          openChatByPhoneNumber({
            phoneNumber,
            startAttach: startattach,
            attach,
            text,
            noPaidMessagesToken: free || undefined,
          });
        } else if (story) {
          openStoryViewerByUsername({ username: domain, storyId: Number(story) });
        } else {
          openChatByUsername({
            username: domain,
            messageId: post ? Number(post) : undefined,
            commentId: comment ? Number(comment) : undefined,
            startParam: start,
            mode,
            startAttach: startattach,
            attach,
            threadId,
          });
        }
      }
      break;
    }
    case 'bg': {
      // const {
      //   slug, color, rotation, mode, intensity, bg_color: bgColor, gradient,
      // } = params;
      break;
    }
    case 'join': {
      const { invite } = params;

      checkChatInvite({ hash: invite });
      break;
    }
    case 'addemoji':
    case 'addstickers': {
      const { set } = params;

      openStickerSet({
        stickerSetInfo: {
          shortName: set,
        },
      });
      break;
    }
    case 'addstyle': {
      const { set } = params;
      if (!set) return false;
      actions.openAiTonePreview({ slug: set });
      break;
    }
    case 'share':
    case 'msg':
    case 'msg_url': {
      const { url: urlParam, text } = params;
      openChatWithDraft({ text: formatShareText(urlParam, text) });
      break;
    }
    case 'addlist': {
      checkChatlistInvite({ slug: params.slug });
      break;
    }

    case 'login': {
      // const { code, token } = params;
      break;
    }

    case 'invoice': {
      const { slug } = params;
      openInvoice({ type: 'slug', slug });
      break;
    }

    case 'stars_topup': {
      const { balance, purpose } = params;
      const balanceNeeded = Number(balance);
      if (!balanceNeeded || balanceNeeded < 0) return true;

      openStarsBalanceModal({ topup: { balanceNeeded, purpose } });
      break;
    }

    case 'giftcode': {
      const { slug } = params;
      checkGiftCode({ slug });
      break;
    }
    default:
      // Unsupported deeplink
      return false;
  }
  return true;
};

export function formatShareText(url?: string, text?: string, title?: string): ApiFormattedText {
  return buildLinkDraft({
    text: [url, title, text].filter(Boolean).join('\n'),
  });
}

export function buildLinkDraft(draft: ApiFormattedText): ApiFormattedText {
  if (!draft.text.startsWith('@')) return draft;

  return {
    ...draft,
    text: ` ${draft.text}`,
    entities: draft.entities?.map((entity) => ({ ...entity, offset: entity.offset + 1 })),
  };
}

function parseChooseParameter(choose?: string) {
  if (!choose) return undefined;
  const types = choose.toLowerCase().split(' ').flatMap((type) => {
    if (type === 'groups') {
      return ['chats', 'groups'];
    }
    return [type];
  });
  return types.filter((type): type is ApiChatType => API_CHAT_TYPES.includes(type as ApiChatType));
}
