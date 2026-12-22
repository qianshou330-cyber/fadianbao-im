// Official FaDianBao Mini Apps registry & AttachBot mapper backed by /api/v1/mini-apps
import type { ApiAttachBot, ApiAttachMenuPeerType, ApiUser } from '../types';

import { resolveMediaUrl } from './endpointRouter';
import { goUserIdToTgId } from './idMap';
import { registerAvatarUrls, registerMediaUrl } from './mappers';

export type MiniAppHostingMode = 'external_url' | 'oss_static';
export type MiniAppRouteMode = 'enterprise_first' | 'cdn_first' | 'proxy_only';
export type MiniAppRouteId = 'primary' | 'fallback' | 'proxy';

export interface MiniAppRouteOption {
  id: MiniAppRouteId;
  label: string;
  url: string;
  isSameOrigin?: boolean;
}

export interface MiniAppRouteConfig {
  appId: string;
  routeMode: MiniAppRouteMode;
  primaryUrl: string;
  fallbackUrl?: string;
  proxyUrl?: string;
  routes: MiniAppRouteOption[];
  initialRoute: MiniAppRouteOption;
  wsRelayEnabled: boolean;
  wsRelayUrl?: string;
}

export interface FdbNetworkBridgePayload {
  type: 'fdb:network_bridge';
  activeRoute: MiniAppRouteId;
  activeRouteLabel: string;
  routeMode: MiniAppRouteMode;
  fallbackUrl: string;
  wsRelayUrl: string;
  wsRelayEnabled: boolean;
  appId: string;
}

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
  hosting_mode?: StringAutocomplete<MiniAppHostingMode>;
  route_mode?: StringAutocomplete<MiniAppRouteMode>;
  fallback_url?: string;
  current_pkg_version?: number;
  ws_relay_enabled?: boolean;
  ws_relay_url?: string;
  ws_upstream_url?: string;
}

export const DEFAULT_MINI_APP_ICON_SVG = '<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none"><path d="M4 5.5C4 4.67 4.67 4 5.5 4H9.5C10.33 4 11 4.67 11 5.5V9.5C11 10.33 10.33 11 9.5 11H5.5C4.67 11 4 10.33 4 9.5V5.5ZM13 5.5C13 4.67 13.67 4 14.5 4H18.5C19.33 4 20 4.67 20 5.5V9.5C20 10.33 19.33 11 18.5 11H14.5C13.67 11 13 10.33 13 9.5V5.5ZM4 14.5C4 13.67 4.67 13 5.5 13H9.5C10.33 13 11 13.67 11 14.5V18.5C11 19.33 10.33 20 9.5 20H5.5C4.67 20 4 19.33 4 18.5V14.5ZM13 14.5C13 13.67 13.67 13 14.5 13H18.5C19.33 13 20 13.67 20 14.5V18.5C20 19.33 19.33 20 18.5 20H14.5C13.67 20 13 19.33 13 18.5V14.5Z" fill="#fff"/></svg>';

const ALL_ATTACH_PEER_TYPES: ApiAttachMenuPeerType[] = ['self', 'users', 'chats', 'channels', 'bots'];

const miniAppsByBotId = new Map<string, GoMiniApp>();
const miniAppsByAppId = new Map<string, GoMiniApp>();
const inlineSvgByDocId = new Map<string, string>();
const hiddenBotIdsLocally = new Set<string>();
const activeBridgeByAppId = new Map<string, FdbNetworkBridgePayload>();
let latestActiveBridge: FdbNetworkBridgePayload | undefined;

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

export interface GoMiniAppLaunchMetadata {
  id?: number | string;
  slug?: string;
  title?: string;
  url?: string;
  fallback_url?: string;
  hosted_url?: string;
  proxy_url?: string;
  route_mode?: string;
  hosting_mode?: string;
  open_mode?: string;
  use_compat_proxy?: boolean;
  allow_insecure_ssl?: boolean;
  ws_relay_enabled?: boolean;
  ws_relay_url?: string;
  current_pkg_version?: number;
}

const miniAppLaunchMetaByAppId = new Map<string, GoMiniAppLaunchMetadata>();

export function isSameOriginAsWindow(rawUrl?: string): boolean {
  const trimmed = String(rawUrl || '').trim();
  if (!trimmed || typeof window === 'undefined') return false;
  try {
    const parsed = new URL(trimmed, window.location.href);
    return parsed.origin === window.location.origin;
  } catch {
    return true;
  }
}

export function getCachedMiniAppLaunch(appId?: string | number): GoMiniAppLaunchMetadata | undefined {
  const key = String(appId ?? '').trim();
  if (!key) return undefined;
  return miniAppLaunchMetaByAppId.get(key);
}

export async function fetchMiniAppLaunchMetadata(
  appId: string | number,
  apiFetch: <T>(path: string, init?: RequestInit) => Promise<T>,
): Promise<GoMiniAppLaunchMetadata | undefined> {
  const idStr = String(appId || '').trim();
  if (!idStr) return undefined;
  try {
    const res = await apiFetch<GoMiniAppLaunchMetadata>(
      `/api/v1/mini-apps/${encodeURIComponent(idStr)}/launch`,
    );
    if (res && typeof res === 'object') {
      miniAppLaunchMetaByAppId.set(idStr, res);
      return res;
    }
    return undefined;
  } catch {
    return miniAppLaunchMetaByAppId.get(idStr);
  }
}

function resolveMiniAppEndpointUrl(rawUrl: string | undefined, apiBaseUrl: string): string {
  const trimmed = String(rawUrl || '').trim();
  if (!trimmed) return '';
  if (/^https?:\/\//i.test(trimmed)) return trimmed;
  const cleanBase = (apiBaseUrl || '').trim().replace(/\/+$/, '');
  if (trimmed.startsWith('/') && cleanBase) {
    return `${cleanBase}${trimmed}`;
  }
  return trimmed;
}

export function getMiniAppOriginalUrl(botId?: string): string | undefined {
  if (!botId) return undefined;
  const raw = miniAppsByBotId.get(botId)?.url?.trim();
  return raw || undefined;
}

export function getValidatedMiniAppOrigin(rawUrl?: string): string | undefined {
  const trimmed = (rawUrl || '').trim();
  if (!trimmed || !/^https?:\/\//i.test(trimmed)) return undefined;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return undefined;
    if (!parsed.origin || parsed.origin === 'null') return undefined;
    return parsed.origin;
  } catch {
    return undefined;
  }
}

export async function fetchMiniAppWsTicket(
  appId: string | number,
  apiFetch: <T>(path: string, init?: RequestInit) => Promise<T>,
): Promise<string | undefined> {
  const idStr = String(appId || '').trim();
  if (!idStr) return undefined;
  try {
    const res = await apiFetch<{ ticket?: string }>(
      `/api/v1/mini-apps/${encodeURIComponent(idStr)}/ws-ticket`,
      { method: 'POST', body: '{}' },
    );
    const ticket = typeof res?.ticket === 'string' ? res.ticket.trim() : '';
    return ticket || undefined;
  } catch {
    // Graceful fallback if backend does not support ws-ticket; NEVER leak main user Bearer JWT!
    return undefined;
  }
}

export interface MiniAppProxySessionResult {
  ok: boolean;
  ticket?: string;
}

const MINI_APP_PROXY_SESSION_CACHE_TTL_MS = 10_000;
const recentProxySessionsByAppId = new Map<string, { ok: boolean; ticket?: string; createdAt: number }>();

export function peekFreshMiniAppProxySession(
  appId?: string | number,
): MiniAppProxySessionResult | undefined {
  const idStr = String(appId ?? '').trim();
  if (!idStr) return undefined;
  const cached = recentProxySessionsByAppId.get(idStr);
  if (!cached) return undefined;
  if (Date.now() - cached.createdAt > MINI_APP_PROXY_SESSION_CACHE_TTL_MS) {
    recentProxySessionsByAppId.delete(idStr);
    return undefined;
  }
  return { ok: cached.ok, ticket: cached.ticket };
}

export function clearCachedMiniAppProxySession(appId?: string | number): void {
  const idStr = String(appId ?? '').trim();
  if (idStr) {
    recentProxySessionsByAppId.delete(idStr);
  } else {
    recentProxySessionsByAppId.clear();
  }
}

export async function createMiniAppProxySession(
  appId: string | number,
  apiFetch: <T>(path: string, init?: RequestInit) => Promise<T>,
): Promise<MiniAppProxySessionResult> {
  const idStr = String(appId || '').trim();
  if (!idStr) return { ok: false };
  try {
    const res = await apiFetch<{ ok?: boolean; ticket?: string }>(
      `/api/v1/mini-apps/${encodeURIComponent(idStr)}/proxy-session`,
      {
        method: 'POST',
        body: '{}',
        credentials: 'include',
      },
    );
    const ticket = typeof res?.ticket === 'string' ? res.ticket.trim() : '';
    const result: MiniAppProxySessionResult = {
      ok: res?.ok !== false,
      ticket: ticket || undefined,
    };
    if (result.ok) {
      recentProxySessionsByAppId.set(idStr, { ...result, createdAt: Date.now() });
    }
    return result;
  } catch {
    return { ok: false };
  }
}

export function buildMiniAppProxyUrl(
  app: GoMiniApp,
  apiBaseUrl: string,
  adminProxyTicket?: string,
  serverProxyUrl?: string,
): string {
  const cleanBase = (apiBaseUrl || '').trim().replace(/\/+$/, '');
  const preferredProxy = resolveMiniAppEndpointUrl(
    serverProxyUrl || (app as GoMiniApp & { proxy_url?: string }).proxy_url,
    cleanBase,
  );
  const basePath = preferredProxy
    || (cleanBase ? `${cleanBase}/api/v1/mini-apps/${encodeURIComponent(String(app.id))}/proxy/` : app.url);
  const cleanTicket = (adminProxyTicket || '').trim();
  // Same-origin admin_only proxy authenticates via HttpOnly `_fdb_ma_auth` cookie set by POST /proxy-session
  // (zero query token/ticket). Cross-origin fallback uses ONLY the 30s single-use app-scoped `fdb_proxy_ticket`
  // — NEVER the main admin Bearer JWT.
  if (
    app.visibility === 'admin_only'
    && cleanTicket
    && basePath
    && !isSameOriginAsWindow(basePath)
    && !basePath.includes('fdb_proxy_ticket=')
  ) {
    const sep = basePath.includes('?') ? '&' : '?';
    return `${basePath}${sep}fdb_proxy_ticket=${encodeURIComponent(cleanTicket)}`;
  }
  return basePath;
}

export function normalizeMiniAppRouteMode(app?: GoMiniApp): MiniAppRouteMode {
  const raw = String(app?.route_mode || '').trim().toLowerCase();
  if (raw === 'enterprise_first' || raw === 'cdn_first' || raw === 'proxy_only') {
    return raw;
  }
  if ((app?.fallback_url || '').trim()) {
    return 'enterprise_first';
  }
  if (app?.use_compat_proxy === false) {
    return 'enterprise_first';
  }
  return 'proxy_only';
}

export function buildMiniAppWsRelayUrl(
  app: GoMiniApp | undefined,
  apiBaseUrl: string,
  wsTicket?: string,
  serverWsRelayUrl?: string,
): string | undefined {
  if (!app || !app.ws_relay_enabled) return undefined;
  const cleanBase = (apiBaseUrl || '').trim().replace(/\/+$/, '');
  const wsBase = cleanBase
    .replace(/^https:\/\//i, 'wss://')
    .replace(/^http:\/\//i, 'ws://');
  const cleanTicket = (wsTicket || '').trim();

  const rawRelay = (serverWsRelayUrl || app.ws_relay_url || '').trim();
  let resolved = '';
  if (rawRelay) {
    if (/^wss?:\/\//i.test(rawRelay)) {
      resolved = rawRelay;
    } else if (rawRelay.startsWith('/') && wsBase) {
      resolved = `${wsBase}${rawRelay}`;
    } else if (/^https?:\/\//i.test(rawRelay)) {
      resolved = rawRelay.replace(/^https:\/\//i, 'wss://').replace(/^http:\/\//i, 'ws://');
    }
  } else if (wsBase) {
    resolved = `${wsBase}/api/v1/mini-apps/${encodeURIComponent(String(app.id))}/ws`;
  }

  if (!resolved) return undefined;
  // Security isolation: ONLY attach a short-lived single-app ws-ticket (NEVER the main user Bearer JWT).
  if (cleanTicket && !resolved.includes('ticket=') && !resolved.includes('token=')) {
    const sep = resolved.includes('?') ? '&' : '?';
    return `${resolved}${sep}ticket=${encodeURIComponent(cleanTicket)}`;
  }
  return resolved;
}

export function resolveMiniAppRoutes(
  app: GoMiniApp | undefined,
  fallbackTargetUrl: string,
  apiBaseUrl: string,
  options?: {
    wsTicket?: string;
    adminProxyTicket?: string;
    launch?: GoMiniAppLaunchMetadata;
  },
): MiniAppRouteConfig {
  const launch = options?.launch || (app ? getCachedMiniAppLaunch(app.id) : undefined);
  const effectiveApp = app && launch ? {
    ...app,
    route_mode: (launch.route_mode as GoMiniApp['route_mode']) || app.route_mode,
    hosting_mode: (launch.hosting_mode as GoMiniApp['hosting_mode']) || app.hosting_mode,
    use_compat_proxy: launch.use_compat_proxy ?? app.use_compat_proxy,
    ws_relay_enabled: launch.ws_relay_enabled ?? app.ws_relay_enabled,
    ws_relay_url: launch.ws_relay_url || app.ws_relay_url,
  } : app;
  const routeMode = normalizeMiniAppRouteMode(effectiveApp);
  const hostedUrl = resolveMiniAppEndpointUrl(
    launch?.hosted_url || (app as (GoMiniApp & { hosted_url?: string }) | undefined)?.hosted_url,
    apiBaseUrl,
  ) || undefined;
  const rawPrimaryUrl = resolveMiniAppEndpointUrl(
    launch?.url || app?.url || fallbackTargetUrl,
    apiBaseUrl,
  );
  const primaryUrl = (effectiveApp?.hosting_mode === 'oss_static' && hostedUrl)
    ? hostedUrl
    : (rawPrimaryUrl || hostedUrl || '');
  const resolvedFallback = resolveMiniAppEndpointUrl(
    launch?.fallback_url || app?.fallback_url,
    apiBaseUrl,
  ) || undefined;
  const fallbackUrl = resolvedFallback
    || (hostedUrl && hostedUrl !== primaryUrl ? hostedUrl : undefined);
  const shouldBuildProxy = Boolean(
    effectiveApp
    && (launch?.proxy_url || apiBaseUrl)
    && (effectiveApp.use_compat_proxy !== false || routeMode === 'proxy_only'),
  );
  const proxyUrl = shouldBuildProxy
    ? buildMiniAppProxyUrl(effectiveApp!, apiBaseUrl, options?.adminProxyTicket, launch?.proxy_url)
    : undefined;

  const routes: MiniAppRouteOption[] = [];
  const seenUrls = new Set<string>();
  const pushRoute = (opt: MiniAppRouteOption) => {
    if (!opt.url || seenUrls.has(opt.url)) return;
    seenUrls.add(opt.url);
    routes.push(opt);
  };

  if (primaryUrl) {
    pushRoute({
      id: 'primary',
      label: '主线路',
      url: primaryUrl,
      isSameOrigin: isSameOriginAsWindow(primaryUrl),
    });
  }
  if (fallbackUrl) {
    pushRoute({
      id: 'fallback',
      label: '高速分发',
      url: fallbackUrl,
      isSameOrigin: isSameOriginAsWindow(fallbackUrl),
    });
  }
  if (proxyUrl) {
    pushRoute({
      id: 'proxy',
      label: '兼容线路',
      url: proxyUrl,
      isSameOrigin: isSameOriginAsWindow(proxyUrl),
    });
  }

  const findById = (id: MiniAppRouteId) => routes.find((r) => r.id === id);
  let initialRoute: MiniAppRouteOption | undefined;
  if (routeMode === 'enterprise_first') {
    initialRoute = findById('primary') || findById('fallback') || findById('proxy');
  } else if (routeMode === 'cdn_first') {
    initialRoute = findById('fallback') || findById('primary') || findById('proxy');
  } else {
    initialRoute = findById('proxy') || findById('fallback') || findById('primary');
  }

  if (!initialRoute) {
    const fallbackInitUrl = primaryUrl || fallbackTargetUrl;
    initialRoute = {
      id: 'primary',
      label: '主线路',
      url: fallbackInitUrl,
      isSameOrigin: isSameOriginAsWindow(fallbackInitUrl),
    };
    routes.push(initialRoute);
  }

  const wsRelayEnabled = Boolean(effectiveApp?.ws_relay_enabled);
  const wsRelayUrl = buildMiniAppWsRelayUrl(effectiveApp, apiBaseUrl, options?.wsTicket, launch?.ws_relay_url);

  return {
    appId: effectiveApp ? String(effectiveApp.id) : '',
    routeMode,
    primaryUrl: primaryUrl || initialRoute.url,
    fallbackUrl,
    proxyUrl,
    routes,
    initialRoute,
    wsRelayEnabled,
    wsRelayUrl,
  };
}

export function publishFdbNetworkBridgeState(payload: FdbNetworkBridgePayload): void {
  latestActiveBridge = payload;
  if (payload.appId) {
    activeBridgeByAppId.set(payload.appId, payload);
  }
  if (typeof window !== 'undefined') {
    (window as unknown as Record<string, unknown>).FdbNetworkBridge = {
      getCurrent: () => latestActiveBridge,
      getByAppId: (appId: string | number) => activeBridgeByAppId.get(String(appId)),
    };
  }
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

export function invalidateMiniAppLaunchCache(appId?: string | number): void {
  if (appId !== undefined && appId !== null && String(appId).trim() !== '') {
    miniAppLaunchMetaByAppId.delete(String(appId).trim());
  } else {
    miniAppLaunchMetaByAppId.clear();
  }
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
  miniAppLaunchMetaByAppId.clear();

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
      app.route_mode || '',
      app.fallback_url || '',
      String(app.current_pkg_version || 0),
      app.ws_relay_enabled ? 1 : 0,
    ].join(':'));
  }

  return {
    bots,
    users,
    hash: `fdb_ma_${sigParts.join('|')}`,
  };
}
