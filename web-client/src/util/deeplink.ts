import { getActions, getGlobal } from '../global';

import type {
  ApiChatType, ApiFormattedText, LinkContext,
} from '../api/types';
import type { DeepLinkMethod } from './deepLinkParser';
import { LeftColumnContent } from '../types';

import {
  API_CHAT_TYPES, RE_FDB_LINK, RE_TG_LINK, TON_CURRENCY_CODE, WALLET_BOT_USERNAME,
} from '../config';
import { selectTabState } from '../global/selectors/tabs';
import { IS_BAD_URL_PARSER } from './browser/globalEnvironment';
import { RE_TON_TRANSFER_LINK, tryParseDeepLink } from './deepLinkParser';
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

export const processDeepLink = (url: string, linkContext?: LinkContext): boolean => {
  const actions = getActions();

  // Branded FaDianBao invite, contact & hash links:
  // fdb://join/<slug>, fdb://+<slug>, fdb://contact/<token>, https://aiwl2027.com/join/<slug>, https://aiwl2027.com/+<slug>
  if (RE_FDB_LINK.test(url)) {
    try {
      const parsed = new URL(url.replace(RE_FDB_LINK, 'https://fdb.local/'));
      const segments = parsed.pathname.split('/').filter(Boolean).map((part) => {
        try {
          return decodeURIComponent(part);
        } catch {
          return part;
        }
      });
      const first = segments[0] || '';
      const lowerFirst = first.toLowerCase();
      if (lowerFirst === 'join') {
        const hash = segments[1] || parsed.searchParams.get('invite') || '';
        if (hash) {
          actions.checkChatInvite({ hash });
          return true;
        }
      } else if (lowerFirst === 'contact') {
        const token = segments[1] || parsed.searchParams.get('token') || '';
        if (token) {
          actions.openChatByContactToken({ token });
          return true;
        }
      } else if (lowerFirst === 'u' && segments[1]) {
        if (segments[2]?.toLowerCase() === 's' && segments[3]) {
          const numStoryId = Number(segments[3]);
          if (Number.isSafeInteger(numStoryId) && numStoryId > 0) {
            actions.openStoryViewerByUsername({
              username: segments[1].replace(/^@+/, ''),
              storyId: numStoryId,
            });
            return true;
          }
        }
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

  const brandedStoryMatch = url.match(
    /^https?:\/\/(?:www\.)?(?:aiwl2027\.com|fdb\.im|fadianbao\.im)\/u\/([^/\s?#]+)\/s\/(\d+)/i,
  );
  if (brandedStoryMatch?.[1] && brandedStoryMatch?.[2]) {
    const storyId = Number(brandedStoryMatch[2]);
    if (Number.isSafeInteger(storyId) && storyId > 0) {
      actions.openStoryViewerByUsername({
        username: decodeURIComponent(brandedStoryMatch[1]).replace(/^@+/, ''),
        storyId,
      });
      return true;
    }
  }

  const brandedHttpMatch = url.match(new RegExp(
    '^https?:\\/\\/(?:www\\.)?(?:aiwl2027\\.com|fdb\\.im|fadianbao\\.im)\\/'
    + '(?:join\\/([^/\\s?#]+)|contact\\/([^/\\s?#]+)|u\\/([^/\\s?#]+)|\\+([^/\\s?#]+))',
    'i',
  ));
  if (brandedHttpMatch) {
    if (brandedHttpMatch[1]) {
      actions.checkChatInvite({ hash: decodeURIComponent(brandedHttpMatch[1]) });
      return true;
    }
    if (brandedHttpMatch[2]) {
      actions.openChatByContactToken({ token: decodeURIComponent(brandedHttpMatch[2]) });
      return true;
    }
    if (brandedHttpMatch[3]) {
      actions.openChatByUsername({ username: decodeURIComponent(brandedHttpMatch[3]).replace(/^@+/, '') });
      return true;
    }
    if (brandedHttpMatch[4]) {
      const slugOrPhone = decodeURIComponent(brandedHttpMatch[4]);
      if (/^[0-9]{6,16}$/.test(slugOrPhone)) {
        actions.openChatByPhoneNumber({ phoneNumber: slugOrPhone });
      } else {
        actions.checkChatInvite({ hash: slugOrPhone });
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
    ]);
    if (!reserved.has(lower)) {
      actions.openChatByUsername({ username: candidate });
      return true;
    }
  }

  const originHashMatch = url.match(/^https?:\/\/[^#]+#\/?(join|contact|u)\/([^/\s?#]+)/i);
  if (originHashMatch?.[1] && originHashMatch?.[2]) {
    const kind = originHashMatch[1].toLowerCase();
    const val = decodeURIComponent(originHashMatch[2]);
    if (kind === 'join') {
      actions.checkChatInvite({ hash: val });
    } else if (kind === 'contact') {
      actions.openChatByContactToken({ token: val });
    } else {
      actions.openChatByUsername({ username: val.replace(/^@+/, '') });
    }
    return true;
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
