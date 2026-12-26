import type { ThreadId } from '../types';

import { getAllCandidateEndpoints } from '../api/fadianbao/endpointRouter';
import {
  RE_FDB_LINK, RE_TG_LINK, RE_TME_LINK, TME_WEB_DOMAINS, WALLET_SEND_LINK_DOMAIN,
} from '../config';
import { MAX_COINS } from '../lib/ton/cell';
import { IS_BAD_URL_PARSER } from './browser/globalEnvironment';
import { ensureProtocol } from './browser/url';
import { parseTimestampDuration } from './dates/timestamp';
import { isBase64Url } from './encoding/base64';
import { toChannelId } from './entities/ids';
import { isUsernameValid } from './entities/username';
import { parseTonToNanos } from './formatCurrency';
import { parseTransferComment } from './tonAddress';

export type DeepLinkMethod = 'resolve' | 'login' | 'passport' | 'settings' | 'join' | 'addstickers' | 'addemoji' |
  'setlanguage' | 'addtheme' | 'addstyle' | 'confirmphone' | 'socks' | 'proxy' | 'privatepost' | 'bg' | 'share' |
  'msg' | 'msg_url' | 'invoice' | 'addlist' | 'boost' | 'giftcode' | 'message' | 'premium_offer' |
  'premium_multigift' | 'stars_topup' | 'nft' | 'stars' | 'ton' | 'stargift_auction' | 'premium' | 'oauth' |
  'newbot' | 'botinvite' | 'contact' | typeof WALLET_SEND_LINK_DOMAIN;

interface PublicMessageLink {
  type: 'publicMessageLink';
  username: string;
  messageId: number;
  isSingle: boolean;
  threadId?: ThreadId;
  commentId?: number;
  timestamp?: number;
}

export interface PrivateMessageLink {
  type: 'privateMessageLink';
  channelId: string;
  messageId: number;
  isSingle: boolean;
  threadId?: ThreadId;
  commentId?: number;
  timestamp?: number;
}

interface ShareLink {
  type: 'shareLink';
  url: string;
  text?: string;
}

interface ChatFolderLink {
  type: 'chatFolderLink';
  slug: string;
}

interface LoginCodeLink {
  type: 'loginCodeLink';
  code: string;
}

interface LanguageLink {
  type: 'languageLink';
  langCode: string;
}

interface TelegramPassportLink {
  type: 'telegramPassportLink';
  botId: number;
  scope: string;
  publicKey: string;
  nonce: string;
  callbackUrl?: string;
  payload?: string;
}

interface PublicUsernameOrBotLink {
  type: 'publicUsernameOrBotLink';
  username: string;
  start?: string;
  startGroup?: string;
  ref?: string;
  startApp?: string;
  mode?: string;
  appName?: string;
  startAttach?: string;
  attach?: string;
  text?: string;
  choose?: string;
  isDirect?: boolean;
  noPaidMessagesToken?: string;
}

interface GroupCallLink {
  type: 'groupCallLink';
  username: string;
  inviteHash?: string;
}

interface PrivateChannelLink {
  type: 'privateChannelLink';
  channelId: string;
}

interface ChatBoostLink {
  type: 'chatBoostLink';
  username?: string;
  id?: string;
}

interface BusinessChatLink {
  type: 'businessChatLink';
  slug: string;
}

interface ContactLink {
  type: 'contactLink';
  token: string;
  noPaidMessagesToken?: string;
}

interface PremiumReferrerLink {
  type: 'premiumReferrerLink';
  ref?: string;
}

interface PremiumMultigiftLink {
  type: 'premiumMultigiftLink';
  referrer: string;
}

interface GiftUniqueLink {
  type: 'giftUniqueLink';
  slug: string;
}

interface GiftAuctionLink {
  type: 'giftAuctionLink';
  slug: string;
}

interface StarsModalLink {
  type: 'stars';
}

interface TonModalLink {
  type: 'ton';
}

interface SendGramsLink {
  type: 'sendGramsLink';
  // A wallet address or a `@username`
  to?: string;
  // Nanotons
  amount?: bigint;
  comment?: string;
  isCommentEncrypted?: boolean;
  startApp?: string;
}

interface SettingsScreenLink {
  type: 'settings';
  path?: string;
}

interface OAuthLink {
  type: 'oauth';
  url: string;
}

interface NewBotLink {
  type: 'newBotLink';
  managerUsername: string;
  username?: string;
  name?: string;
}

interface BotInviteLink {
  type: 'botInviteLink';
  username?: string;
}

type DeepLink =
  LanguageLink |
  TelegramPassportLink |
  LoginCodeLink |
  PublicMessageLink |
  PrivateMessageLink |
  ShareLink |
  ChatFolderLink |
  PublicUsernameOrBotLink |
  GroupCallLink |
  PrivateChannelLink |
  BusinessChatLink |
  ContactLink |
  PremiumReferrerLink |
  PremiumMultigiftLink |
  ChatBoostLink |
  GiftUniqueLink |
  GiftAuctionLink |
  StarsModalLink |
  TonModalLink |
  SendGramsLink |
  SettingsScreenLink |
  OAuthLink |
  NewBotLink |
  BotInviteLink;

type BuilderParams<T extends DeepLink> = Record<keyof Omit<T, 'type'>, string | undefined>;
type BuilderReturnType<T extends DeepLink> = T | undefined;
type DeepLinkType = DeepLink['type'] | 'unknown';

type PrivateMessageLinkBuilderParams = Omit<BuilderParams<PrivateMessageLink>, 'isSingle'> & {
  single?: string;
};

type PublicMessageLinkBuilderParams = Omit<BuilderParams<PublicMessageLink>, 'isSingle'> & {
  single?: string;
};

type PublicUsernameOrBotLinkBuilderParams = Omit<BuilderParams<PublicUsernameOrBotLink>, 'isDirect'> & {
  direct?: string;
};

type SendGramsLinkBuilderParams = Omit<BuilderParams<SendGramsLink>, 'isCommentEncrypted'> & {
  text?: string;
  encrypted?: string;
};

type OAuthLinkBuilderParams = Omit<BuilderParams<OAuthLink>, 'url'> & {
  url: string;
};

const TME_HOSTNAMES = new Set([...TME_WEB_DOMAINS]);
const FDB_BRANDED_HOSTS = new Set([
  'aiwl2027.com',
  'www.aiwl2027.com',
  'fdb.im',
  'www.fdb.im',
  'fadianbao.im',
  'www.fadianbao.im',
]);
const RE_HTTP_PROTOCOL = /^https?:/i;
const RE_TG_SLASHES_PROTOCOL = /^tg:\/\//i;
const RE_FDB_HASH_LINK = /^https?:\/\/[^#]+#\/?(?:(?:join|joinchat|contact|u|addlist|call)\/[^/\s?#]+|u\/[^/\s?#]+\/s\/[1-9]\d*|msg\/[^/\s?#]+\/[1-9]\d*)\/?(?:[?#].*)?$/i;
const RE_FDB_BRANDED_HTTP_LINK = new RegExp(
  '^https?:\\/\\/(?:www\\.)?(?:aiwl2027\\.com|fdb\\.im|fadianbao\\.im)\\/'
  + '(?:(?:join|joinchat|contact|u|addlist|call)\\/[^/\\s?#]+\\/?(?:[?#].*)?$'
  + '|msg\\/[^/\\s?#]+\\/[1-9]\\d*\\/?(?:[?#].*)?$'
  + '|u\\/[^/\\s?#]+\\/s\\/[1-9]\\d*\\/?(?:[?#].*)?$'
  + '|\\+[^/\\s?#]+\\/?(?:[?#].*)?$'
  + '|(?!(?:api|assets|dl|downloads|get|admin|privacy|terms|join|joinchat|contact|addlist|addstickers|addemoji|addtheme|login|auth|media|msg|call)(?:[/?#]|$))[a-zA-Z][a-zA-Z0-9_]{3,31}\\/?(?:[?#].*)?$)',
  'i',
);
const RE_FDB_TRUSTED_ORIGIN_PATH_LINK = /^https?:\/\/[^/\s?#]+\/(?:(?:join|joinchat|contact|u|addlist|call)\/[^/\s?#]+|u\/[^/\s?#]+\/s\/[1-9]\d*|msg\/[^/\s?#]+\/[1-9]\d*)\/?(?:[?#].*)?$/i;
const RE_FDB_INVALID_MSG_LINK = /^(?:https?:\/\/(?:[^#]+#\/?msg\/|[^/\s?#]+\/msg\/)|fdb:\/\/msg(?:\/|$|[?#]))(?![^/\s?#]+\/[1-9]\d*\/?(?:[?#].*)?$)/i;
const RE_FDB_INVALID_STORY_LINK = /^(?:fdb:\/\/u\/[^/\s?#]+\/s|https?:\/\/(?:[^#]+#\/?u\/[^/\s?#]+\/s|[^/\s?#]+\/u\/[^/\s?#]+\/s))(?:\/(?![1-9]\d*\/?(?:[?#].*)?$)|$|[?#])/i;
const RE_FDB_EMPTY_RESERVED_LINK = /^fdb:\/\/(?:(?:join|joinchat|addlist|call|contact|u|resolve|setlanguage)\/?)?(?:#.*)?$/i;
const RE_INVALID_PERCENT_ENCODING = /%(?![0-9a-fA-F]{2})/;
const MAX_BOT_START_PARAMETER_LENGTH = 64;
// Up to nine decimals: a finer amount would round into one the link does not name
const RE_GRAMS_AMOUNT = /^\d+(\.\d{1,9})?$/;
export const RE_TON_TRANSFER_LINK = /^ton:\/\/transfer(?:[/?#]|$)/i;

function getConfiguredPublicLinkHost(): string {
  try {
    const raw = String(
      (import.meta as any)?.env?.VITE_PUBLIC_LINK_DOMAIN
      || (globalThis as any)?.PUBLIC_LINK_DOMAIN
      || '',
    ).trim();
    if (!raw) return '';
    if (/^https?:\/\//i.test(raw)) {
      return new URL(raw).hostname.toLowerCase();
    }
    return raw.replace(/^\/+|\/+$/g, '').split('/')[0].split(':')[0].toLowerCase();
  } catch {
    return '';
  }
}

export function isTrustedFdbHttpUrl(rawUrl: string): boolean {
  let parsed: URL;
  try {
    parsed = new URL(rawUrl);
  } catch {
    return false;
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    return false;
  }
  const host = parsed.hostname.toLowerCase();
  if (FDB_BRANDED_HOSTS.has(host) || TME_HOSTNAMES.has(host)) {
    return true;
  }
  const publicLinkHost = getConfiguredPublicLinkHost();
  if (publicLinkHost && (host === publicLinkHost || host === `www.${publicLinkHost}`)) {
    return true;
  }
  if (typeof window !== 'undefined' && /^https?:\/\//i.test(window.location?.origin || '')) {
    try {
      if (parsed.origin === new URL(window.location.origin).origin) {
        return true;
      }
    } catch {
      // ignore
    }
  }
  try {
    for (const ep of getAllCandidateEndpoints()) {
      if (!ep) continue;
      try {
        if (parsed.origin === new URL(ep).origin) {
          return true;
        }
      } catch {
        // ignore invalid endpoint
      }
    }
  } catch {
    // ignore in test environments
  }
  return false;
}

function hasMalformedPercentEncoding(link: string): boolean {
  if (RE_INVALID_PERCENT_ENCODING.test(link)) {
    return true;
  }
  if (!link.includes('%')) {
    return false;
  }
  try {
    decodeURIComponent(link);
    return false;
  } catch {
    return true;
  }
}

// A `tc:` link is only followed as a platform deep link, never from message content
export function isDeepLink(link: string): boolean {
  if (
    RE_FDB_INVALID_MSG_LINK.test(link)
    || RE_FDB_INVALID_STORY_LINK.test(link)
    || RE_FDB_EMPTY_RESERVED_LINK.test(link)
  ) {
    return false;
  }
  const isTrustedHttp = RE_HTTP_PROTOCOL.test(link) && isTrustedFdbHttpUrl(link);
  const isFdbOrTmeLink = Boolean(
    link.match(RE_TME_LINK)
    || link.match(RE_FDB_LINK)
    || link.match(RE_FDB_BRANDED_HTTP_LINK)
    || (isTrustedHttp && (
      link.match(RE_FDB_HASH_LINK)
      || link.match(RE_FDB_TRUSTED_ORIGIN_PATH_LINK)
    )),
  );
  if (isFdbOrTmeLink) {
    return !hasMalformedPercentEncoding(link);
  }
  return Boolean(
    link.match(RE_TG_LINK)
    || link.match(RE_TON_TRANSFER_LINK),
  );
}

export function isWalletTransferLink(link: string) {
  return RE_TON_TRANSFER_LINK.test(link) || tryParseDeepLink(link)?.type === 'sendGramsLink';
}

export function tryParseDeepLink(link: string): DeepLink | undefined {
  if (!isDeepLink(link)) {
    return undefined;
  }
  try {
    return parseDeepLink(link);
  } catch (err) {
    return undefined;
  }
}

export function getUsernameFromDeepLink(url: string) {
  const deepLink = tryParseDeepLink(url);
  if (deepLink?.type === 'publicUsernameOrBotLink') {
    return deepLink.username;
  }
  return undefined;
}

function parseFdbLink(rawUrl: string): DeepLink | undefined {
  const normalized = rawUrl.replace(RE_FDB_LINK, 'https://fdb.local/');
  const urlParsed = new URL(normalized);
  const queryParams = getQueryParams(urlParsed);
  const segments = urlParsed.pathname.split('/').filter(Boolean).map((part) => {
    try {
      return decodeURIComponent(part);
    } catch {
      return part;
    }
  });
  if (!segments.length) return undefined;

  const [first, second, third, fourth] = segments;
  const lowerFirst = first.toLowerCase();

  if (lowerFirst === 'u' && second) {
    if (third && /^\d+$/.test(third)) {
      const hasTopic = Boolean(fourth && /^\d+$/.test(fourth));
      return buildPublicMessageLink({
        username: second,
        threadId: hasTopic ? third : queryParams.thread,
        messageId: hasTopic ? fourth : third,
        single: queryParams.single,
        commentId: queryParams.comment,
        timestamp: queryParams.t,
      });
    }
    return buildPublicUsernameOrBotLink({
      username: second,
      start: queryParams.start,
      startGroup: queryParams.admin !== undefined ? undefined : queryParams.startgroup,
      text: queryParams.text,
      appName: third,
      startApp: queryParams.startapp,
      mode: queryParams.mode,
      startAttach: queryParams.startattach,
      attach: queryParams.attach,
      choose: queryParams.choose,
      ref: queryParams.ref,
      direct: queryParams.direct,
      noPaidMessagesToken: queryParams.free,
    });
  }

  if (lowerFirst === 'resolve' && queryParams.domain) {
    if (queryParams.post) {
      return buildPublicMessageLink({
        username: queryParams.domain,
        messageId: queryParams.post,
        single: queryParams.single,
        threadId: queryParams.thread,
        commentId: queryParams.comment,
        timestamp: queryParams.t,
      });
    }
    return buildPublicUsernameOrBotLink({
      username: queryParams.domain,
      start: queryParams.start,
      startGroup: queryParams.admin !== undefined ? undefined : queryParams.startgroup,
      text: queryParams.text,
      appName: queryParams.app,
      startApp: queryParams.startapp,
      mode: queryParams.mode,
      startAttach: queryParams.startattach,
      attach: queryParams.attach,
      choose: queryParams.choose,
      ref: queryParams.ref,
      direct: queryParams.direct,
      noPaidMessagesToken: queryParams.free,
    });
  }

  if (lowerFirst === 'contact') {
    const token = second || queryParams.token;
    if (token) {
      return buildContactLink({ token, noPaidMessagesToken: queryParams.free });
    }
  }

  if (lowerFirst === 'setlanguage' && second) {
    return buildLanguageLink({ langCode: second });
  }

  const reservedFdbVerbs = new Set([
    'join', 'joinchat', 'msg', 'addlist', 'call', 'contact', 'u', 'resolve', 'setlanguage',
  ]);
  if (reservedFdbVerbs.has(lowerFirst) || first.startsWith('+')) {
    // Handled directly by processDeepLink (or invalid if target/slug is missing) — never fall through to username
    return undefined;
  }

  if (isUsernameValid(first)) {
    return buildPublicUsernameOrBotLink({
      username: first,
      start: queryParams.start,
      startGroup: queryParams.startgroup,
      text: queryParams.text,
      appName: second,
      startApp: queryParams.startapp,
      mode: queryParams.mode,
      startAttach: queryParams.startattach,
      attach: queryParams.attach,
      choose: queryParams.choose,
      ref: queryParams.ref,
      direct: queryParams.direct,
      noPaidMessagesToken: queryParams.free,
    });
  }

  return undefined;
}

function parseDeepLink(url: string) {
  const correctUrl = ensureProtocol(url);
  if (!correctUrl) {
    return undefined;
  }
  if (RE_FDB_LINK.test(correctUrl)) {
    return parseFdbLink(correctUrl);
  }
  if (RE_FDB_HASH_LINK.test(correctUrl) && isTrustedFdbHttpUrl(correctUrl)) {
    const hashMatch = correctUrl.match(/#\/?u\/([^/\s?#]+)\/?(?:[?#].*)?$/i);
    if (hashMatch?.[1]) {
      let decodedUsername = '';
      try {
        decodedUsername = decodeURIComponent(hashMatch[1]);
      } catch {
        return undefined;
      }
      if (!decodedUsername) return undefined;
      return buildPublicUsernameOrBotLink({
        username: decodedUsername,
        start: undefined,
        startGroup: undefined,
        text: undefined,
        appName: undefined,
        startApp: undefined,
        mode: undefined,
        startAttach: undefined,
        attach: undefined,
        choose: undefined,
        ref: undefined,
        direct: undefined,
        noPaidMessagesToken: undefined,
      });
    }
    return undefined;
  }
  if (RE_HTTP_PROTOCOL.test(correctUrl)) {
    const urlParsed = new URL(correctUrl);
    return parseHttpLink(urlParsed);
  }
  if (RE_TG_LINK.test(correctUrl)) {
    const urlToParse = IS_BAD_URL_PARSER ? correctUrl.replace(RE_TG_SLASHES_PROTOCOL, 'https://') : correctUrl;
    const urlParsed = new URL(urlToParse);
    return parseTgLink(urlParsed);
  }
  return undefined;
}

function parseTgLink(url: URL) {
  const { hostname } = url;
  const queryParams = getQueryParams(url);
  const pathParams = getPathParams(url);
  const method = hostname as DeepLinkMethod;

  const deepLinkType = getTgDeepLinkType(queryParams, pathParams, method);
  switch (deepLinkType) {
    case 'languageLink':
      return buildLanguageLink({ langCode: queryParams.lang });
    case 'publicMessageLink': {
      const {
        domain, post, single, thread, comment, t,
      } = queryParams;
      return buildPublicMessageLink({
        username: domain,
        messageId: post,
        single,
        threadId: thread,
        commentId: comment,
        timestamp: t,
      });
    }
    case 'privateMessageLink': {
      const {
        channel, post, single, thread, comment, t,
      } = queryParams;
      return buildPrivateMessageLink({
        channelId: channel,
        messageId: post,
        single,
        threadId: thread,
        commentId: comment,
        timestamp: t,
      });
    }
    case 'shareLink':
      return buildShareLink({ text: queryParams.text, url: queryParams.url });
    case 'chatFolderLink':
      return buildChatFolderLink({ slug: queryParams.slug });
    case 'loginCodeLink':
      return buildLoginCodeLink({ code: queryParams.code });
    case 'telegramPassportLink':
      return buildTelegramPassportLink({
        botId: queryParams.bot_id,
        scope: queryParams.scope,
        publicKey: queryParams.public_key,
        nonce: queryParams.nonce,
        callbackUrl: queryParams.callback_url,
        payload: queryParams.payload,
      });
    case 'publicUsernameOrBotLink':
      return buildPublicUsernameOrBotLink({
        username: queryParams.domain,
        start: queryParams.start,
        startGroup: queryParams.admin !== undefined ? undefined : queryParams.startgroup,
        text: queryParams.text,
        appName: queryParams.appname,
        startApp: queryParams.startapp,
        mode: queryParams.mode,
        startAttach: queryParams.startattach,
        attach: queryParams.attach,
        choose: queryParams.choose,
        ref: queryParams.ref,
        direct: queryParams.direct,
        noPaidMessagesToken: queryParams.free,
      });
    case 'groupCallLink':
      return buildGroupCallLink({
        username: queryParams.domain,
        inviteHash: getGroupCallInviteHash(queryParams),
      });
    case 'privateChannelLink': {
      return buildPrivateChannelLink({ channelId: queryParams.channel });
    }
    case 'businessChatLink':
      return buildBusinessChatLink({ slug: queryParams.slug });
    case 'contactLink':
      return buildContactLink({ token: queryParams.token, noPaidMessagesToken: queryParams.free });
    case 'premiumReferrerLink':
      return buildPremiumReferrerLink({ ref: queryParams.ref });
    case 'premiumMultigiftLink':
      return buildPremiumMultigiftLink({ referrer: queryParams.ref });
    case 'chatBoostLink':
      return buildChatBoostLink({ username: queryParams.domain, id: queryParams.channel });
    case 'giftUniqueLink':
      return buildGiftUniqueLink({ slug: queryParams.slug });
    case 'giftAuctionLink':
      return buildGiftAuctionLink({ slug: queryParams.slug });
    case 'stars':
      return { type: 'stars' } satisfies StarsModalLink;
    case 'ton':
      return { type: 'ton' } satisfies TonModalLink;
    case 'sendGramsLink':
      return buildSendGramsLink({
        to: queryParams.to,
        amount: queryParams.amount,
        text: queryParams.text,
        comment: queryParams.comment,
        encrypted: queryParams.encrypted,
        startApp: queryParams.startapp,
      });
    case 'settings':
      return { type: 'settings', path: pathParams.join('/').toLowerCase() || undefined } satisfies SettingsScreenLink;
    case 'oauth':
      return buildOAuthLink({ url: url.toString() });
    case 'newBotLink':
      return buildNewBotLink({
        managerUsername: queryParams.manager,
        username: queryParams.username,
        name: queryParams.name,
      });
    case 'botInviteLink':
      return buildBotInviteLink({ username: queryParams.username });
    default:
      break;
  }
  return undefined;
}

function parseHttpLink(url: URL): DeepLink | undefined {
  if (!TME_HOSTNAMES.has(url.hostname)) {
    return undefined;
  }
  const queryParams = getQueryParams(url);
  const rawPathParams = getPathParams(url);
  const pathParams = rawPathParams[0]?.toLowerCase() === 'u' && rawPathParams.length >= 2
    ? rawPathParams.slice(1)
    : rawPathParams;

  const deepLinkType = getHttpDeepLinkType(queryParams, pathParams);
  switch (deepLinkType) {
    case 'languageLink':
      return buildLanguageLink({ langCode: pathParams[1] });
    case 'publicMessageLink': {
      const {
        single, comment, t,
      } = queryParams;
      const {
        username,
        thread,
        messageId,
      } = pathParams.length === 2 ? {
        username: pathParams[0],
        thread: queryParams.thread,
        messageId: pathParams[1],
      } : {
        username: pathParams[0],
        thread: pathParams[1],
        messageId: pathParams[2],
      };
      return buildPublicMessageLink({
        username,
        messageId,
        single,
        threadId: thread,
        commentId: comment,
        timestamp: t,
      });
    }
    case 'privateMessageLink': {
      const {
        single, comment, t,
      } = queryParams;
      const {
        channelId,
        thread,
        messageId,
      } = pathParams.length === 3 ? {
        channelId: pathParams[1],
        thread: queryParams.thread,
        messageId: pathParams[2],
      } : {
        channelId: pathParams[1],
        thread: pathParams[2],
        messageId: pathParams[3],
      };
      return buildPrivateMessageLink({
        channelId,
        messageId,
        single,
        threadId: thread,
        commentId: comment,
        timestamp: t,
      });
    }
    case 'shareLink': {
      return buildShareLink({ text: queryParams.text, url: queryParams.url });
    }
    case 'chatFolderLink':
      return buildChatFolderLink({ slug: pathParams[1] });
    case 'loginCodeLink':
      return buildLoginCodeLink({ code: pathParams[1] });
    case 'publicUsernameOrBotLink':
      return buildPublicUsernameOrBotLink({
        username: pathParams[0],
        start: queryParams.start,
        startGroup: queryParams.admin !== undefined ? undefined : queryParams.startgroup,
        text: queryParams.text,
        startApp: queryParams.startapp,
        mode: queryParams.mode,
        appName: undefined,
        startAttach: queryParams.startattach,
        attach: queryParams.attach,
        choose: queryParams.choose,
        ref: queryParams.ref,
        direct: queryParams.direct,
        noPaidMessagesToken: queryParams.free,
      });
    case 'groupCallLink':
      return buildGroupCallLink({
        username: pathParams[0],
        inviteHash: getGroupCallInviteHash(queryParams),
      });
    case 'privateChannelLink': {
      return buildPrivateChannelLink({ channelId: pathParams[1] });
    }
    case 'businessChatLink':
      return buildBusinessChatLink({ slug: pathParams[1] });
    case 'contactLink':
      return buildContactLink({ token: pathParams[1], noPaidMessagesToken: queryParams.free });
    case 'chatBoostLink': {
      if (pathParams[0] === 'boost') {
        return buildChatBoostLink({ username: pathParams[1], id: queryParams.c });
      }
      const isPrivateChannel = pathParams[0] === 'c';
      return buildChatBoostLink({
        username: !isPrivateChannel ? pathParams[0] : undefined,
        id: isPrivateChannel ? pathParams[1] : undefined,
      });
    }
    case 'giftUniqueLink': {
      const slug = pathParams.slice(1).join('/');
      return buildGiftUniqueLink({
        slug,
      });
    }
    case 'giftAuctionLink': {
      return buildGiftAuctionLink({
        slug: pathParams[1],
      });
    }
    case 'sendGramsLink':
      return buildSendGramsLink({
        to: queryParams.to,
        amount: queryParams.amount,
        text: queryParams.text,
        comment: queryParams.comment,
        encrypted: queryParams.encrypted,
        startApp: queryParams.startapp,
      });
    case 'newBotLink':
      return buildNewBotLink({
        managerUsername: pathParams[1],
        username: pathParams[2],
        name: queryParams.name,
      });
    case 'botInviteLink':
      return buildBotInviteLink({ username: pathParams[1] });
    default:
      break;
  }
  return undefined;
}

function getHttpDeepLinkType(
  queryParams: Record<string, string>,
  pathParams: string[],
): DeepLinkType {
  const len = pathParams.length;
  const method = pathParams[0];
  const hasGroupCall = getGroupCallInviteHash(queryParams) !== undefined;
  if (method === 'setlanguage') return len === 2 ? 'languageLink' : 'unknown';
  if (len === 1) {
    if (method === 'share') return 'shareLink';

    if (method === WALLET_SEND_LINK_DOMAIN) return 'sendGramsLink';

    if (method === 'boost' || queryParams.boost !== undefined) return 'chatBoostLink';

    if (isUsernameValid(method)) {
      return hasGroupCall ? 'groupCallLink' : 'publicUsernameOrBotLink';
    }
  } else if (len === 2) {
    if (method === 'addlist') return 'chatFolderLink';
    if (method === 'login') return 'loginCodeLink';
    if (method === 'm') return 'businessChatLink';
    if (method === 'contact') return 'contactLink';
    if (method === 'boost') return 'chatBoostLink';
    if (method === 'nft') return 'giftUniqueLink';
    if (method === 'auction') return 'giftAuctionLink';
    if (method === 'botinvite' && isUsernameValid(pathParams[1])) return 'botInviteLink';
    if (method === 'c') {
      if (queryParams.boost !== undefined) return 'chatBoostLink';
      return 'privateChannelLink';
    }

    if (isUsernameValid(pathParams[0]) && isNumber(pathParams[1])) {
      return hasGroupCall ? 'groupCallLink' : 'publicMessageLink';
    }
    if (method === 'newbot') return 'newBotLink';
  } else if (len === 3) {
    if (method === 'c' && pathParams.slice(1).every(isNumber)) {
      return 'privateMessageLink';
    }
    if (isUsernameValid(pathParams[0]) && pathParams.slice(1).every(isNumber)) {
      return hasGroupCall ? 'groupCallLink' : 'publicMessageLink';
    }
    if (method === 'nft') return 'giftUniqueLink';
    if (method === 'newbot') return 'newBotLink';
  } else if (len === 4) {
    if (method === 'c' && pathParams.slice(1).every(isNumber)) {
      return 'privateMessageLink';
    }
  }
  return 'unknown';
}

function getTgDeepLinkType(
  queryParams: Record<string, string>,
  pathParams: string[],
  method: DeepLinkMethod,
): DeepLinkType {
  switch (method) {
    case 'setlanguage':
      return 'languageLink';
    case 'resolve': {
      const {
        domain, post, bot_id, scope, public_key, nonce, startapp,
      } = queryParams;
      if (domain === 'telegrampassport' && bot_id && scope && public_key && nonce) {
        return 'telegramPassportLink';
      }
      if (domain === 'oauth' && startapp) {
        return 'oauth';
      }

      // `aiwl2027.com/sendgrams` reaches the web app as `tg://resolve?domain=sendgrams` in `tgaddr`
      if (domain === WALLET_SEND_LINK_DOMAIN) {
        return 'sendGramsLink';
      }

      if (domain && isUsernameValid(domain)) {
        if (getGroupCallInviteHash(queryParams) !== undefined) return 'groupCallLink';
        return post ? 'publicMessageLink' : 'publicUsernameOrBotLink';
      }
      break;
    }
    case 'privatepost': {
      const { channel, post } = queryParams;
      if (channel) {
        if (post) return 'privateMessageLink';
        return 'privateChannelLink';
      }
      break;
    }
    case 'msg_url':
      return 'shareLink';
    case 'addlist':
      return 'chatFolderLink';
    case 'login':
      return 'loginCodeLink';
    case 'passport':
      return 'telegramPassportLink';
    case 'message':
      return 'businessChatLink';
    case 'contact':
      return 'contactLink';
    case 'premium_offer':
    case 'premium':
      return 'premiumReferrerLink';
    case 'premium_multigift':
      return 'premiumMultigiftLink';
    case 'boost':
      return 'chatBoostLink';
    case 'nft':
      return 'giftUniqueLink';
    case 'stargift_auction':
      return 'giftAuctionLink';
    case 'stars':
      return 'stars';
    case 'ton':
      return 'ton';
    case WALLET_SEND_LINK_DOMAIN:
      return 'sendGramsLink';
    case 'settings': {
      return 'settings';
    }
    case 'oauth':
      return 'oauth';
    case 'newbot':
      return 'newBotLink';
    case 'botinvite':
      return 'botInviteLink';
    default:
      break;
  }
  return 'unknown';
}

function buildShareLink(params: BuilderParams<ShareLink>): BuilderReturnType<ShareLink> {
  const { url, text } = params;
  if (!url) {
    return undefined;
  }
  return {
    type: 'shareLink',
    url,
    text,
  };
}

function buildPublicMessageLink(params: PublicMessageLinkBuilderParams): BuilderReturnType<PublicMessageLink> {
  const {
    messageId, threadId, commentId, username, single, timestamp,
  } = params;
  if (!username || !isUsernameValid(username)) {
    return undefined;
  }
  if (!messageId || !isNumber(messageId)) {
    return undefined;
  }
  if (threadId && !isNumber(threadId)) {
    return undefined;
  }
  if (commentId && !isNumber(commentId)) {
    return undefined;
  }
  return {
    type: 'publicMessageLink',
    username,
    messageId: Number(messageId),
    isSingle: single === '',
    threadId: threadId ? Number(threadId) : undefined,
    commentId: commentId ? Number(commentId) : undefined,
    timestamp: timestamp ? parseTimestampDuration(timestamp) : undefined,
  };
}

function buildPrivateMessageLink(params: PrivateMessageLinkBuilderParams): BuilderReturnType<PrivateMessageLink> {
  const {
    messageId, threadId, commentId, channelId, single, timestamp,
  } = params;
  if (!channelId || !isNumber(channelId)) {
    return undefined;
  }
  if (!messageId || !isNumber(messageId)) {
    return undefined;
  }
  if (threadId && !isNumber(threadId)) {
    return undefined;
  }
  if (commentId && !isNumber(commentId)) {
    return undefined;
  }
  return {
    type: 'privateMessageLink',
    channelId: toChannelId(channelId),
    messageId: Number(messageId),
    isSingle: single === '',
    threadId: threadId ? Number(threadId) : undefined,
    commentId: commentId ? Number(commentId) : undefined,
    timestamp: timestamp ? parseTimestampDuration(timestamp) : undefined,
  };
}

function buildChatFolderLink(params: BuilderParams<ChatFolderLink>): BuilderReturnType<ChatFolderLink> {
  const {
    slug,
  } = params;
  if (!slug) {
    return undefined;
  }
  return {
    type: 'chatFolderLink',
    slug,
  };
}

function buildLoginCodeLink(params: BuilderParams<LoginCodeLink>): BuilderReturnType<LoginCodeLink> {
  const {
    code,
  } = params;
  if (!code) {
    return undefined;
  }
  return {
    type: 'loginCodeLink',
    code,
  };
}

function buildLanguageLink(params: BuilderParams<LanguageLink>): BuilderReturnType<LanguageLink> {
  const { langCode } = params;
  if (!langCode?.trim()) return undefined;

  return { type: 'languageLink', langCode };
}

function buildTelegramPassportLink(
  params: BuilderParams<TelegramPassportLink>,
): BuilderReturnType<TelegramPassportLink> {
  const {
    botId,
    scope,
    publicKey,
    nonce,
    callbackUrl,
    payload,
  } = params;
  if (!botId || !isNumber(botId) || !scope || !publicKey || !nonce) {
    return undefined;
  }
  return {
    type: 'telegramPassportLink',
    botId: Number(botId),
    scope,
    publicKey,
    nonce,
    callbackUrl,
    payload,
  };
}

function buildPublicUsernameOrBotLink(
  params: PublicUsernameOrBotLinkBuilderParams,
): BuilderReturnType<PublicUsernameOrBotLink> {
  const {
    username,
    start,
    startGroup,
    text,
    startApp,
    mode,
    startAttach,
    attach,
    appName,
    choose,
    ref,
    direct,
    noPaidMessagesToken,
  } = params;
  if (!username) {
    return undefined;
  }
  if (!isUsernameValid(username)) {
    return undefined;
  }
  const normalizedStartGroup = normalizeBotStartGroup(startGroup);
  return {
    type: 'publicUsernameOrBotLink',
    username,
    start,
    startGroup: normalizedStartGroup,
    startApp,
    mode,
    appName,
    startAttach,
    attach,
    text,
    choose,
    ref,
    isDirect: direct === '',
    noPaidMessagesToken: noPaidMessagesToken || undefined,
  };
}

function normalizeBotStartGroup(startGroup?: string) {
  if (!startGroup || (startGroup.length <= MAX_BOT_START_PARAMETER_LENGTH && isBase64Url(startGroup))) {
    return startGroup;
  }

  return '';
}

function buildGroupCallLink(params: BuilderParams<GroupCallLink>): BuilderReturnType<GroupCallLink> {
  const { username, inviteHash } = params;
  if (!username || !isUsernameValid(username)) {
    return undefined;
  }

  return {
    type: 'groupCallLink',
    username,
    inviteHash: inviteHash || undefined,
  };
}

function buildPrivateChannelLink(params: BuilderParams<PrivateChannelLink>): BuilderReturnType<PrivateChannelLink> {
  const {
    channelId,
  } = params;
  if (!channelId) {
    return undefined;
  }

  return {
    type: 'privateChannelLink',
    channelId: toChannelId(channelId),
  };
}

function buildChatBoostLink(params: BuilderParams<ChatBoostLink>): BuilderReturnType<ChatBoostLink> {
  const {
    username,
    id,
  } = params;

  if (!username && !id) {
    return undefined;
  }

  return {
    type: 'chatBoostLink',
    username,
    id: id ? toChannelId(id) : undefined,
  };
}

function buildContactLink(params: BuilderParams<ContactLink>): BuilderReturnType<ContactLink> {
  const { token, noPaidMessagesToken } = params;

  if (!token) {
    return undefined;
  }

  return {
    type: 'contactLink',
    token,
    noPaidMessagesToken: noPaidMessagesToken || undefined,
  };
}

function buildBusinessChatLink(params: BuilderParams<BusinessChatLink>): BuilderReturnType<BusinessChatLink> {
  const {
    slug,
  } = params;

  if (!slug) {
    return undefined;
  }

  return {
    type: 'businessChatLink',
    slug,
  };
}

function buildGiftUniqueLink(params: BuilderParams<GiftUniqueLink>): BuilderReturnType<GiftUniqueLink> {
  const {
    slug,
  } = params;

  if (!slug) {
    return undefined;
  }

  return {
    type: 'giftUniqueLink',
    slug,
  };
}

function buildGiftAuctionLink(params: BuilderParams<GiftAuctionLink>): BuilderReturnType<GiftAuctionLink> {
  const {
    slug,
  } = params;

  if (!slug) {
    return undefined;
  }

  return {
    type: 'giftAuctionLink',
    slug,
  };
}

function buildSendGramsLink(params: SendGramsLinkBuilderParams): BuilderReturnType<SendGramsLink> {
  const {
    to, amount, text, comment, encrypted, startApp,
  } = params;

  if (amount !== undefined && (!to || !RE_GRAMS_AMOUNT.test(amount))) {
    return undefined;
  }

  const nanos = amount === undefined ? undefined : parseTonToNanos(amount);

  if (nanos !== undefined && nanos >= MAX_COINS) {
    return undefined;
  }

  return {
    type: 'sendGramsLink',
    to: to || undefined,
    amount: nanos || undefined,
    ...parseTransferComment(text, comment, encrypted),
    startApp: startApp || undefined,
  };
}

function buildOAuthLink(params: OAuthLinkBuilderParams): BuilderReturnType<OAuthLink> {
  const {
    url,
  } = params;
  return {
    type: 'oauth',
    url,
  };
}

function buildNewBotLink(params: BuilderParams<NewBotLink>): BuilderReturnType<NewBotLink> {
  const {
    managerUsername,
    username,
    name,
  } = params;

  if (!managerUsername || !isUsernameValid(managerUsername)) {
    return undefined;
  }

  return {
    type: 'newBotLink',
    managerUsername,
    username,
    name,
  };
}

function buildBotInviteLink(params: BuilderParams<BotInviteLink>): BuilderReturnType<BotInviteLink> {
  const { username } = params;

  return {
    type: 'botInviteLink',
    username: username && isUsernameValid(username) ? username : undefined,
  };
}

function buildPremiumReferrerLink(params: BuilderParams<PremiumReferrerLink>): BuilderReturnType<PremiumReferrerLink> {
  const {
    ref,
  } = params;

  return {
    type: 'premiumReferrerLink',
    ref,
  };
}

function buildPremiumMultigiftLink(
  params: BuilderParams<PremiumMultigiftLink>,
): BuilderReturnType<PremiumMultigiftLink> {
  const {
    referrer,
  } = params;

  if (!referrer) {
    return undefined;
  }

  return {
    type: 'premiumMultigiftLink',
    referrer,
  };
}

function isNumber(s: string) {
  return /^-?\d+$/.test(s);
}

function getGroupCallInviteHash(queryParams: Record<string, string>) {
  return queryParams.livestream ?? queryParams.videochat ?? queryParams.voicechat;
}

function getPathParams(url: URL) {
  const parts = url.pathname.split('/').filter(Boolean);
  if (parts[0] === 's') {
    parts.shift();
  }
  return parts.map(decodeURI);
}

function getQueryParams(url: URL) {
  return Object.fromEntries(url.searchParams);
}
