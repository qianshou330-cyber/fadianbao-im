// Official FaDianBao Mini Apps registry & AttachBot mapper backed by /api/v1/mini-apps
import type { ApiAttachBot, ApiAttachMenuPeerType, ApiUser } from '../types';

import { resolveMediaUrl } from './endpointRouter';
import { goUserIdToTgId } from './idMap';
import { registerAvatarUrls, registerMediaUrl } from './mappers';

export interface GoMiniApp {
  id: number | string;
  slug?: string;
  title?: string;
  name?: string;
  short_name?: string;
  bot_username?: string;
  description?: string;
  url: string;
  icon_url?: string;
  icon_emoji?: string;
  icon_svg?: string;
  show_in_attach_menu?: boolean;
  show_in_side_menu?: boolean;
  visibility?: 'all' | 'admin_only' | string;
  open_mode?: 'inline_webview' | 'fullscreen_webview' | 'external_browser' | 'in_app' | 'fullscreen' | string;
  sort_order?: number;
  enabled?: boolean;
  use_compat_proxy?: boolean;
  allow_insecure_ssl?: boolean;
}

export const DEFAULT_MINI_APP_ICON_SVG = '<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none"><path d="M4 5.5C4 4.67 4.67 4 5.5 4H9.5C10.33 4 11 4.67 11 5.5V9.5C11 10.33 10.33 11 9.5 11H5.5C4.67 11 4 10.33 4 9.5V5.5ZM13 5.5C13 4.67 13.67 4 14.5 4H18.5C19.33 4 20 4.67 20 5.5V9.5C20 10.33 19.33 11 18.5 11H14.5C13.67 11 13 10.33 13 9.5V5.5ZM4 14.5C4 13.67 4.67 13 5.5 13H9.5C10.33 13 11 13.67 11 14.5V18.5C11 19.33 10.33 20 9.5 20H5.5C4.67 20 4 19.33 4 18.5V14.5ZM13 14.5C13 13.67 13.67 13 14.5 13H18.5C19.33 13 20 13.67 20 14.5V18.5C20 19.33 19.33 20 18.5 20H14.5C13.67 20 13 19.33 13 18.5V14.5Z" fill="#fff"/></svg>';

const ALL_ATTACH_PEER_TYPES: ApiAttachMenuPeerType[] = ['self', 'users', 'chats', 'channels', 'bots'];

const miniAppsByBotId = new Map<string, GoMiniApp>();
const miniAppsByAppId = new Map<string, GoMiniApp>();
const inlineSvgByDocId = new Map<string, string>();
const hiddenBotIdsLocally = new Set<string>();

export function getMiniAppDisplayName(app: GoMiniApp): string {
  return (app.title || app.short_name || app.name || app.slug || '应用中心').trim();
}

export function getMiniAppBotId(appId: number | string): string {
  return goUserIdToTgId(`miniapp_${String(appId)}`);
}

export function isOfficialMiniAppBotId(botId?: string): boolean {
  if (!botId) return false;
  return miniAppsByBotId.has(botId);
}

export function getMiniAppByBotId(botId?: string): GoMiniApp | undefined {
  if (!botId) return undefined;
  return miniAppsByBotId.get(botId);
}

export function getMiniAppOriginalUrl(botId?: string): string | undefined {
  if (!botId) return undefined;
  const raw = miniAppsByBotId.get(botId)?.url?.trim();
  return raw || undefined;
}

export function buildMiniAppProxyUrl(app: GoMiniApp, apiBaseUrl: string, token?: string): string {
  const cleanBase = (apiBaseUrl || '').trim().replace(/\/+$/, '');
  if (!cleanBase) {
    return app.url;
  }
  const basePath = `${cleanBase}/api/v1/mini-apps/${encodeURIComponent(String(app.id))}/proxy/`;
  const cleanToken = (token || '').trim();
  if (app.visibility === 'admin_only' && cleanToken) {
    return `${basePath}?fdb_proxy_token=${encodeURIComponent(cleanToken)}`;
  }
  return basePath;
}

export function getMiniAppByAppId(appId?: number | string): GoMiniApp | undefined {
  if (appId === undefined || appId === null || appId === '') return undefined;
  return miniAppsByAppId.get(String(appId));
}

export function getInlineMiniAppSvg(mediaHash: string): string | undefined {
  const baseKey = mediaHash.split('?')[0];
  return inlineSvgByDocId.get(baseKey);
}

export function setMiniAppHiddenLocally(botId: string, hidden: boolean) {
  if (hidden) {
    hiddenBotIdsLocally.add(botId);
  } else {
    hiddenBotIdsLocally.delete(botId);
  }
}

export function isMiniAppFullscreenMode(openMode?: string): boolean {
  return openMode === 'fullscreen_webview' || openMode === 'fullscreen';
}

export function syncMiniAppsCatalog(
  rawApps: GoMiniApp[],
  currentUserRole?: string,
): {
  bots: Record<string, ApiAttachBot>;
  users: ApiUser[];
  hash: string;
} {
  miniAppsByBotId.clear();
  miniAppsByAppId.clear();

  const isAdmin = currentUserRole === 'admin' || currentUserRole === 'super_admin';
  const sorted = [...rawApps]
    .filter((app) => {
      if (!app || app.id === undefined || app.id === null || !app.url) return false;
      if (app.enabled === false) return false;
      if (app.visibility === 'admin_only' && !isAdmin) return false;
      return true;
    })
    .sort((a, b) => Number(a.sort_order ?? 100) - Number(b.sort_order ?? 100));

  const bots: Record<string, ApiAttachBot> = {};
  const users: ApiUser[] = [];
  const sigParts: string[] = [];

  for (const app of sorted) {
    const appIdStr = String(app.id);
    const botId = getMiniAppBotId(appIdStr);
    const displayName = getMiniAppDisplayName(app);
    miniAppsByBotId.set(botId, app);
    miniAppsByAppId.set(appIdStr, app);

    const safeUsername = (app.bot_username || app.slug || `app_${appIdStr}`)
      .replace(/^@/, '')
      .replace(/[^a-zA-Z0-9_]/g, '_')
      .slice(0, 32);

    let avatarPhotoId: string | undefined;
    if (app.icon_url) {
      const resolvedIcon = resolveMediaUrl(app.icon_url);
      if (resolvedIcon) {
        avatarPhotoId = `ma_av_${appIdStr.replace(/[^a-zA-Z0-9_-]/g, '')}`;
        registerAvatarUrls(botId, avatarPhotoId, resolvedIcon);
      }
    }

    const botUser: ApiUser = {
      id: botId,
      isMin: false,
      isVerified: true,
      type: 'userTypeBot',
      firstName: displayName,
      lastName: '',
      usernames: [{ username: safeUsername, isActive: true }],
      hasUsername: true,
      phoneNumber: '',
      accessHash: botId,
      avatarPhotoId,
      color: { type: 'regular', color: 5 },
      isAttachBot: true,
      hasMainMiniApp: true,
    };
    users.push(botUser);

    if (hiddenBotIdsLocally.has(botId)) {
      continue;
    }

    const iconDocId = `fdbma_icon_${appIdStr.replace(/[^a-zA-Z0-9_-]/g, '')}`;
    const rawInlineSvg = (app.icon_svg || '').trim();
    const isCustomSvgUrl = Boolean(app.icon_url && app.icon_url.split('?')[0].toLowerCase().endsWith('.svg'));
    if (rawInlineSvg && rawInlineSvg.startsWith('<svg')) {
      inlineSvgByDocId.set(`document${iconDocId}`, rawInlineSvg);
    } else if (isCustomSvgUrl && app.icon_url) {
      registerMediaUrl(`document${iconDocId}`, resolveMediaUrl(app.icon_url), 'image/svg+xml');
    } else {
      inlineSvgByDocId.set(`document${iconDocId}`, DEFAULT_MINI_APP_ICON_SVG);
    }

    const showAttach = app.show_in_attach_menu !== false;
    const showSide = app.show_in_side_menu !== false;
    const svgContent = inlineSvgByDocId.get(`document${iconDocId}`) || DEFAULT_MINI_APP_ICON_SVG;

    const baseAttachBot = {
      id: botId,
      shortName: (app.short_name || displayName).trim(),
      shouldRequestWriteAccess: false,
      isDisclaimerNeeded: false,
      isInactive: false,
      isForSideMenu: showSide ? true as const : undefined,
      icons: [{
        name: 'default_static',
        document: {
          mediaType: 'document' as const,
          id: iconDocId,
          fileName: 'miniapp_icon.svg',
          size: svgContent.length,
          mimeType: 'image/svg+xml',
        },
      }],
    };
    const attachBot: ApiAttachBot = showAttach
      ? {
        ...baseAttachBot,
        isForAttachMenu: true,
        attachMenuPeerTypes: ALL_ATTACH_PEER_TYPES,
      }
      : {
        ...baseAttachBot,
        isForAttachMenu: undefined,
        attachMenuPeerTypes: undefined,
      };
    bots[botId] = attachBot;
    const proxyFlag = app.use_compat_proxy === false ? 0 : 1;
    sigParts.push([
      appIdStr,
      displayName,
      app.url,
      showAttach ? 1 : 0,
      showSide ? 1 : 0,
      app.open_mode || 'inline_webview',
      proxyFlag,
    ].join(':'));
  }

  return {
    bots,
    users,
    hash: `fdb_ma_${sigParts.join('|')}`,
  };
}
