import { memo, useEffect, useMemo, useRef, useState } from '../../../lib/teact/teact';
import { getActions, withGlobal } from '../../../global';

import type { ApiAttachBot, ApiBotAppSettings, ApiUser } from '../../../api/types';
import type { TabState } from '../../../global/types';
import type { BotAppPermissions, ThemeKey } from '../../../types';
import type { BrowserModalStateType } from '../../../types/browser';
import type { RegularLangKey } from '../../../types/language';
import type {
  PopupOptions,
  WebApp,
  WebAppInboundEvent,
  WebAppOutboundEvent,
} from '../../../types/webapp';
import type { ThemePalette } from '../../../util/theme';

import { TME_LINK_PREFIX, VERIFY_AGE_MIN_DEFAULT } from '../../../config';
import { getLuminance, mixColors } from '../../../lib/color';
import { requestMeasure } from '../../../lib/fasterdom/fasterdom';
import { convertToApiChatType, getUserFullName } from '../../../global/helpers';
import { getWebAppKey } from '../../../global/helpers/bots';
import {
  selectBotAppPermissions,
  selectChatThemePalette,
  selectTabState,
  selectTheme,
  selectUser,
  selectUserFullInfo,
} from '../../../global/selectors';
import { WEB_APP_SANDBOX_ATTRIBUTES } from '../../../util/browser/iframe';
import { getGeolocationStatus, IS_GEOLOCATION_SUPPORTED } from '../../../util/browser/windowEnvironment';
import buildClassName from '../../../util/buildClassName';
import buildStyle from '../../../util/buildStyle.ts';
import { buildColorFromHex, buildHexFromColor } from '../../../util/colors';
import download from '../../../util/download';
import { isLiteralObject } from '../../../util/iteratees';
import { extractCurrentThemeParams, FALLBACK_THEME_PARAMS, validateHexColor } from '../../../util/themeStyle';
import { fdbClient } from '../../../api/fadianbao/client';
import { getServerBaseUrl } from '../../../api/fadianbao/endpointRouter';
import {
  clearCachedMiniAppProxySession,
  createMiniAppProxySession,
  type FdbNetworkBridgePayload,
  fetchMiniAppLaunchMetadata,
  fetchMiniAppWsTicket,
  getCachedMiniAppLaunch,
  getMiniAppByBotId,
  getValidatedMiniAppOrigin,
  type GoMiniAppLaunchMetadata,
  isSameOriginAsWindow,
  type MiniAppRouteId,
  peekFreshMiniAppProxySession,
  publishFdbNetworkBridgeState,
  resolveMiniAppRoutes,
} from '../../../api/fadianbao/miniApps';
import { callApi } from '../../../api/gramjs';
import { reportClientAnomaly } from '../../../utils/telemetry';
import { REM } from '../../common/helpers/mediaDimensions';
import renderText from '../../common/helpers/renderText';

import useAppLayout from '../../../hooks/useAppLayout';
import useCurrentOrPrev from '../../../hooks/useCurrentOrPrev';
import useEffectWithPrevDeps from '../../../hooks/useEffectWithPrevDeps';
import useFlag from '../../../hooks/useFlag';
import useLang from '../../../hooks/useLang';
import useLastCallback from '../../../hooks/useLastCallback';
import useSyncEffect from '../../../hooks/useSyncEffect';
import usePopupLimit from './hooks/usePopupLimit';
import useWebAppFrame from './hooks/useWebAppFrame';
import useWebAppMediaAccess from './hooks/useWebAppMediaAccess';

import CustomEmoji from '../../common/CustomEmoji';
import Icon from '../../common/icons/Icon';
import Button from '../../ui/Button';
import ConfirmDialog from '../../ui/ConfirmDialog';
import Modal from '../../ui/Modal';
import Spinner from '../../ui/Spinner';
import Transition from '../../ui/Transition';

import styles from './WebAppTab.module.scss';

export interface MiniAppRouteHeaderInfo {
  activeId: MiniAppRouteId;
  activeLabel: string;
  routeCount: number;
  routes: { id: MiniAppRouteId; label: string }[];
}

type WebAppButton = {
  isVisible: boolean;
  isActive: boolean;
  text: string;
  color: string;
  textColor: string;
  isProgressVisible: boolean;
  iconCustomEmojiId?: string;
  hasShineEffect?: boolean;
  position?: 'left' | 'right' | 'top' | 'bottom';
};

export type OwnProps = {
  modal?: TabState['browser'];
  webApp?: WebApp;
  isActive?: boolean;
  isTransforming?: boolean;
  isMultiTabSupported?: boolean;
  modalHeight: number;
  registerSendEventCallback: (callback: (event: WebAppOutboundEvent) => void) => void;
  registerReloadFrameCallback: (callback: (url: string) => void) => void;
  registerSwitchRouteCallback?: (callback: (targetRouteId?: MiniAppRouteId) => void) => void;
  onRouteInfoChange?: (info?: MiniAppRouteHeaderInfo) => void;
  onContextMenuButtonClick: (e: React.MouseEvent) => void;
};

type StateProps = {
  bot?: ApiUser;
  currentUser?: ApiUser;
  botAppSettings?: ApiBotAppSettings;
  attachBot?: ApiAttachBot;
  theme?: ThemeKey;
  themePalette: ThemePalette;
  isPaymentModalOpen?: boolean;
  paymentStatus?: TabState['payment']['status'];
  modalState?: BrowserModalStateType;
  botAppPermissions?: BotAppPermissions;
  isMediaAccessModalOpen?: boolean;
  verifyAgeMin?: number;
  verifyAgeBotUsername?: string;
};

const MAIN_BUTTON_ANIMATION_TIME = 250;
const ANIMATION_WAIT = 400;
const POPUP_SEQUENTIAL_LIMIT = 3;
const POPUP_RESET_DELAY = 2000; // 2s
const POPUP_TITLE_MAX_LENGTH = 64;
const POPUP_MESSAGE_MAX_LENGTH = 256;
const POPUP_BUTTON_TEXT_MAX_LENGTH = 64;
const POPUP_MAX_BUTTONS = 3;
const POPUP_BUTTON_TYPES = ['ok', 'close', 'cancel', 'default', 'destructive'];
const APP_NAME_DISPLAY_DURATION = 3800;
const PLACEHOLDER_LUMINANCE_THRESHOLD = 0.705;
const PLACEHOLDER_TINT_WEIGHT = 0.05;
const DEFAULT_BUTTON_TEXT: Record<string, RegularLangKey> = {
  ok: 'OK',
  cancel: 'Cancel',
  close: 'Close',
};

const NBSP = '\u00A0';
const ENTERPRISE_FAILOVER_TIMEOUT_MS = 3500;
const ENTERPRISE_PROBE_TIMEOUT_MS = 3200;

const WebAppTab = ({
  modal,
  webApp,
  bot,
  theme,
  themePalette,
  isPaymentModalOpen,
  paymentStatus,
  isActive,
  isTransforming,
  modalState,
  isMultiTabSupported,
  botAppPermissions,
  isMediaAccessModalOpen,
  botAppSettings,
  modalHeight,
  verifyAgeMin = VERIFY_AGE_MIN_DEFAULT,
  verifyAgeBotUsername,
  registerSendEventCallback,
  registerReloadFrameCallback,
  registerSwitchRouteCallback,
  onRouteInfoChange,
  onContextMenuButtonClick,
}: OwnProps & StateProps) => {
  const {
    closeBrowserTab,
    sendWebViewData,
    toggleAttachBot,
    openTelegramLink,
    setWebAppPaymentSlug,
    switchBotInline,
    sharePhoneWithBot,
    updateWebApp,
    resetPaymentStatus,
    openChatWithInfo,
    showNotification,
    openEmojiStatusAccessModal,
    openLocationAccessModal,
    changeBrowserModalState,
    shareStoryFromWebApp,
    closeBrowserModal,
    openPreparedInlineMessageModal,
    updateContentSettings,
  } = getActions();
  const [mainButton, setMainButton] = useState<WebAppButton>();
  const [secondaryButton, setSecondaryButton] = useState<WebAppButton>();

  const [isLoaded, markLoaded, markUnloaded] = useFlag(false);

  const [popupParameters, setPopupParameters] = useState<PopupOptions>();

  const renderingPopupParameters = useCurrentOrPrev(popupParameters);

  const [isRequestingPhone, setIsRequestingPhone] = useState(false);
  const [isRequestingWriteAccess, setIsRequestingWriteAccess] = useState(false);
  const [clipboardRequestId, setClipboardRequestId] = useState<string>();
  const [requestedFileDownload, setRequestedFileDownload] = useState<{ url: string; fileName: string }>();
  const [bottomBarColorFromEvent, setBottomBarColorFromEvent] = useState<string>();
  const {
    unlockPopupsAt, handlePopupOpened, handlePopupClosed,
  } = usePopupLimit(POPUP_SEQUENTIAL_LIMIT, POPUP_RESET_DELAY);

  const containerRef = useRef<HTMLDivElement>();

  const headerButtonRef = useRef<HTMLDivElement>();

  const headerButtonCaptionRef = useRef<HTMLDivElement>();

  const { isMobile } = useAppLayout();
  const isFullscreen = modalState === 'fullScreen';
  const isMinimizedState = modalState === 'minimized';
  const isInForeground = isActive && !isMinimizedState;

  const { appName, backgroundColor } = webApp || {};
  const {
    url, buttonText, isBackButtonVisible,
  } = webApp || {};

  const isOpen = modal?.isModalOpen || false;

  // Stage 4: Multi-route failover & FdbNetworkBridge (strictly isolated via short-lived ws-ticket)
  const miniApp = webApp?.botId ? getMiniAppByBotId(webApp.botId) : undefined;
  const [wsTicket, setWsTicket] = useState<string | undefined>();
  const [launchMeta, setLaunchMeta] = useState<GoMiniAppLaunchMetadata | undefined>(
    () => (miniApp ? getCachedMiniAppLaunch(miniApp.id) : undefined),
  );

  useEffect(() => {
    if (!isOpen || !miniApp) {
      setLaunchMeta(undefined);
      return undefined;
    }
    const cached = getCachedMiniAppLaunch(miniApp.id);
    if (cached) {
      setLaunchMeta(cached);
    }
    let cancelled = false;
    void fetchMiniAppLaunchMetadata(
      miniApp.id,
      (path, init) => fdbClient.apiFetch(path, init),
    ).then((meta) => {
      if (!cancelled && meta) {
        setLaunchMeta(meta);
      }
    });
    return () => {
      cancelled = true;
    };
  }, [isOpen, miniApp?.id]);

  useEffect(() => {
    if (!isOpen || !miniApp?.ws_relay_enabled) {
      setWsTicket(undefined);
      return undefined;
    }
    let cancelled = false;
    const refreshTicket = async () => {
      const nextTicket = await fetchMiniAppWsTicket(
        miniApp.id,
        (path, init) => fdbClient.apiFetch(path, init),
      );
      if (!cancelled) {
        setWsTicket(nextTicket);
      }
    };
    void refreshTicket();
    // Refresh short-lived 5-minute ticket every 4 minutes while open
    const refreshTimer = window.setInterval(() => {
      void refreshTicket();
    }, 4 * 60 * 1000);
    return () => {
      cancelled = true;
      window.clearInterval(refreshTimer);
    };
  }, [isOpen, miniApp?.id, miniApp?.ws_relay_enabled]);

  const [proxySessionNonce, setProxySessionNonce] = useState(0);
  const [proxySessionState, setProxySessionState] = useState<{
    appId: string;
    nonce: number;
    ready: boolean;
    ticket?: string;
  } | undefined>();

  useEffect(() => {
    if (!isOpen || !miniApp || miniApp.visibility !== 'admin_only') {
      setProxySessionState(undefined);
      return undefined;
    }
    const appIdStr = String(miniApp.id);
    if (proxySessionNonce === 0) {
      const fresh = peekFreshMiniAppProxySession(appIdStr);
      if (fresh?.ok) {
        setProxySessionState({
          appId: appIdStr,
          nonce: 0,
          ready: true,
          ticket: fresh.ticket,
        });
        return undefined;
      }
    }
    let cancelled = false;
    setProxySessionState({
      appId: appIdStr,
      nonce: proxySessionNonce,
      ready: false,
    });
    void createMiniAppProxySession(
      appIdStr,
      (path, init) => fdbClient.apiFetch(path, init),
    ).then((res) => {
      if (cancelled) return;
      setProxySessionState({
        appId: appIdStr,
        nonce: proxySessionNonce,
        ready: true,
        ticket: res.ticket,
      });
    });
    return () => {
      cancelled = true;
    };
  }, [isOpen, miniApp?.id, miniApp?.visibility, proxySessionNonce]);

  const isAdminProxySessionReady = !miniApp
    || miniApp.visibility !== 'admin_only'
    || (proxySessionState?.appId === String(miniApp.id)
      && proxySessionState?.nonce === proxySessionNonce
      && proxySessionState.ready);

  const adminProxyTicket = miniApp?.visibility === 'admin_only'
    && proxySessionState?.appId === String(miniApp.id)
    && proxySessionState?.nonce === proxySessionNonce
    ? proxySessionState.ticket
    : undefined;

  const routeConfig = useMemo(() => {
    if (!miniApp) return undefined;
    const baseUrl = getServerBaseUrl();
    return resolveMiniAppRoutes(
      miniApp,
      webApp?.requestUrl || miniApp.url || url || '',
      baseUrl,
      {
        wsTicket,
        adminProxyTicket,
        launch: launchMeta,
      },
    );
  }, [miniApp, webApp?.requestUrl, url, wsTicket, adminProxyTicket, launchMeta]);

  const [activeRouteId, setActiveRouteId] = useState<MiniAppRouteId | undefined>(
    () => routeConfig?.initialRoute.id,
  );
  const failoverTriggeredRef = useRef(false);
  const frameConfirmedLoadedRef = useRef(false);
  const primaryProbeSucceededRef = useRef(false);
  const frameRespondedRef = useRef(false);

  useEffect(() => {
    setActiveRouteId(routeConfig?.initialRoute.id);
    failoverTriggeredRef.current = false;
    frameConfirmedLoadedRef.current = false;
    primaryProbeSucceededRef.current = false;
    frameRespondedRef.current = false;
  }, [webApp?.botId, routeConfig?.initialRoute.id, routeConfig?.primaryUrl]);

  const activeRouteOption = useMemo(() => {
    if (!routeConfig) return undefined;
    return routeConfig.routes.find((r) => r.id === activeRouteId) || routeConfig.initialRoute;
  }, [routeConfig, activeRouteId]);

  const shouldWaitForAdminProxySession = Boolean(
    miniApp?.visibility === 'admin_only'
    && activeRouteOption?.id === 'proxy'
    && !isAdminProxySessionReady,
  );
  const effectiveUrl = shouldWaitForAdminProxySession ? undefined : (activeRouteOption?.url || url);

  const isSameOriginFrame = useMemo(() => (
    effectiveUrl ? isSameOriginAsWindow(effectiveUrl) : false
  ), [effectiveUrl]);

  // R18-D3 (P0-SEC-3): Strip `allow-same-origin` whenever the Mini App iframe shares window.location.origin
  // so untrusted Mini App JS can NEVER read localStorage (`fdb_token`, `fdb_admin_session_v3`) or window.parent.document.
  const sandboxAttribute = useMemo(() => {
    if (!isSameOriginFrame) return WEB_APP_SANDBOX_ATTRIBUTES;
    return WEB_APP_SANDBOX_ATTRIBUTES
      .split(/\s+/)
      .filter((token) => token && token !== 'allow-same-origin')
      .join(' ');
  }, [isSameOriginFrame]);

  const effectiveWebApp = useMemo<WebApp | undefined>(() => {
    if (!webApp) return undefined;
    if (!activeRouteOption) return webApp;
    return {
      ...webApp,
      url: activeRouteOption.url,
      isSameOrigin: activeRouteOption.isSameOrigin ? true : undefined,
    };
  }, [webApp, activeRouteOption]);

  const stripWsTicketFromUrl = (rawWsUrl?: string): string => {
    const trimmed = String(rawWsUrl || '').trim();
    if (!trimmed) return '';
    try {
      const parsed = new URL(trimmed);
      parsed.searchParams.delete('ticket');
      parsed.searchParams.delete('token');
      return parsed.toString();
    } catch {
      return trimmed
        .replace(/([?&])(ticket|token)=[^&]*(&?)/gi, (_m, sep, _k, trail) => (trail ? sep : ''))
        .replace(/[?&]$/, '');
    }
  };

  const buildNetworkBridgePayload = useLastCallback((includeWsTicket = false): FdbNetworkBridgePayload => ({
    type: 'fdb:network_bridge',
    activeRoute: activeRouteOption?.id || 'primary',
    activeRouteLabel: activeRouteOption?.label || '主线路',
    routeMode: routeConfig?.routeMode || 'enterprise_first',
    fallbackUrl: routeConfig?.fallbackUrl || '',
    wsRelayUrl: includeWsTicket
      ? (routeConfig?.wsRelayUrl || '')
      : stripWsTicketFromUrl(routeConfig?.wsRelayUrl),
    wsRelayEnabled: Boolean(routeConfig?.wsRelayEnabled),
    appId: routeConfig?.appId || '',
  }));

  useEffect(() => {
    if (!isOpen || !isActive || !routeConfig) return;
    publishFdbNetworkBridgeState(buildNetworkBridgePayload(false));
  }, [isOpen, isActive, routeConfig, activeRouteOption, buildNetworkBridgePayload]);

  useEffect(() => {
    if (!effectiveUrl || !isOpen) return undefined;
    // Reveal proxied/standard web pages even if they never post Telegram's `web_app_ready`
    const timer = window.setTimeout(() => {
      markLoaded();
    }, 900);
    return () => window.clearTimeout(timer);
  }, [effectiveUrl, isOpen, markLoaded]);

  const {
    placeholderPath,
  } = botAppSettings || {};

  const isCloseModalOpen = Boolean(webApp?.isCloseModalOpen);
  const isRemoveModalOpen = Boolean(webApp?.isRemoveModalOpen);

  const webAppKey = webApp && getWebAppKey(webApp);

  const isAvailable = IS_GEOLOCATION_SUPPORTED;
  const isAccessRequested = botAppPermissions?.geolocation !== undefined;
  const isAccessGranted = Boolean(botAppPermissions?.geolocation);

  const updateCurrentWebApp = useLastCallback((updatedPartialWebApp: Partial<WebApp>) => {
    if (!webAppKey) return;
    updateWebApp({ key: webAppKey, update: updatedPartialWebApp });
  });

  const closeCurrentWebApp = useLastCallback(() => {
    if (!webAppKey) return;
    closeBrowserTab({ key: webAppKey });
  });

  const [themeParams, setThemeParams] = useState(FALLBACK_THEME_PARAMS);

  useEffect(() => {
    requestMeasure(() => {
      setThemeParams(extractCurrentThemeParams());
    });
  }, []);

  const themeBackgroundColor = themeParams.bg_color;
  const [backgroundColorFromEvent, setBackgroundColorFromEvent] = useState<string>();
  const backgroundColorFromSettings = theme === 'light' ? botAppSettings?.backgroundColor
    : botAppSettings?.backgroundDarkColor;

  useEffect(() => {
    const color = backgroundColorFromEvent || backgroundColorFromSettings || themeBackgroundColor;

    updateCurrentWebApp({ backgroundColor: color });
  }, [themeBackgroundColor, backgroundColorFromEvent, backgroundColorFromSettings]);

  const themeHeaderColor = themeParams.bg_color;
  const [headerColorFromEvent, setHeaderColorFromEvent] = useState<string>();
  const headerColorFromSettings = theme === 'light' ? botAppSettings?.headerColor
    : botAppSettings?.headerDarkColor;

  useEffect(() => {
    const color = headerColorFromEvent || headerColorFromSettings || themeHeaderColor;

    updateCurrentWebApp({ headerColor: color });
  }, [themeHeaderColor, headerColorFromEvent, headerColorFromSettings]);

  const frameRef = useRef<HTMLIFrameElement>();
  const bridgePortRef = useRef<MessagePort | undefined>();

  useEffect(() => {
    bridgePortRef.current?.close();
    bridgePortRef.current = undefined;
    return () => {
      bridgePortRef.current?.close();
      bridgePortRef.current = undefined;
    };
  }, [isOpen, effectiveUrl]);

  const postNetworkBridgeToFrame = useLastCallback((options?: {
    replyPort?: MessagePort;
    handshakeNonce?: string;
    allowTicketDelivery?: boolean;
  }) => {
    const win = frameRef.current?.contentWindow;
    if (!win || !routeConfig) return;

    const strictOrigin = !isSameOriginFrame ? getValidatedMiniAppOrigin(effectiveUrl) : undefined;
    const replyPort = options?.replyPort || bridgePortRef.current;
    const handshakeNonce = options?.handshakeNonce?.trim();

    // P1-WEB-1: NEVER push wsTicket via postMessage(..., '*') on iframe load or timer.
    // Deliver wsTicket ONLY to a strict validated origin, a transferred MessagePort, or an explicit verified handshake nonce.
    if (replyPort) {
      const payload = buildNetworkBridgePayload(true);
      publishFdbNetworkBridgeState(buildNetworkBridgePayload(false));
      try {
        replyPort.postMessage(handshakeNonce ? { ...payload, nonce: handshakeNonce } : payload);
      } catch {
        // Port may have been closed during frame navigation
      }
      return;
    }

    if (strictOrigin) {
      const payload = buildNetworkBridgePayload(Boolean(options?.allowTicketDelivery ?? true));
      publishFdbNetworkBridgeState(buildNetworkBridgePayload(false));
      try {
        win.postMessage(handshakeNonce ? { ...payload, nonce: handshakeNonce } : payload, strictOrigin);
      } catch {
        // Cross-origin frame may reject during transition
      }
      return;
    }

    if (isSameOriginFrame && handshakeNonce && options?.allowTicketDelivery) {
      const payload = buildNetworkBridgePayload(true);
      publishFdbNetworkBridgeState(buildNetworkBridgePayload(false));
      try {
        win.postMessage({ ...payload, nonce: handshakeNonce }, '*');
      } catch {
        // Sandboxed frame may reject during transition
      }
    }
  });

  const handleFrameLoaded = useLastCallback(() => {
    frameConfirmedLoadedRef.current = true;
    markLoaded();
    // Only proactively push bridge (with wsTicket) when frame has a strict non-wildcard origin
    if (!isSameOriginFrame && getValidatedMiniAppOrigin(effectiveUrl)) {
      postNetworkBridgeToFrame({ allowTicketDelivery: true });
    }
  });

  const triggerEnterpriseFailover = useLastCallback((reason: string) => {
    if (!routeConfig || failoverTriggeredRef.current) return;
    const backupRoute = routeConfig.routes.find((r) => r.id === 'fallback')
      || routeConfig.routes.find((r) => r.id === 'proxy');
    if (!backupRoute) {
      reportClientAnomaly(
        'miniapp_failover',
        `Mini-app primary route failed with no backup (${reason})`,
        `miniapp/${routeConfig.appId || 'unknown'}`,
        'P1',
      );
      return;
    }
    failoverTriggeredRef.current = true;
    frameConfirmedLoadedRef.current = false;
    markUnloaded();
    setActiveRouteId(backupRoute.id);
    showNotification({
      message: backupRoute.id === 'fallback'
        ? '主线路连接较慢，已自动切换高速加速线路'
        : '主线路连接较慢，已自动切换兼容线路',
    });
    reportClientAnomaly(
      'miniapp_failover',
      `Mini-app auto-switched from primary to ${backupRoute.id} (${reason})`,
      `miniapp/${routeConfig.appId || 'unknown'}`,
      'P2',
    );
  });

  const routeConfigRef = useRef(routeConfig);
  routeConfigRef.current = routeConfig;

  // 3.5s Enterprise-First smart health timer + non-blocking reachability check
  useEffect(() => {
    const currentRouteConfig = routeConfigRef.current;
    if (!isOpen || !currentRouteConfig || currentRouteConfig.routeMode !== 'enterprise_first') return undefined;
    if (activeRouteOption?.id !== 'primary' || failoverTriggeredRef.current) return undefined;
    const hasBackup = currentRouteConfig.routes.some((r) => r.id === 'fallback' || r.id === 'proxy');
    if (!hasBackup) return undefined;

    frameConfirmedLoadedRef.current = false;
    primaryProbeSucceededRef.current = false;
    frameRespondedRef.current = false;
    let cancelled = false;
    const primaryUrl = currentRouteConfig.primaryUrl;
    const hasProbe = typeof fetch === 'function' && Boolean(primaryUrl);

    const failoverTimer = window.setTimeout(() => {
      // P1-SRV-2: Never kill a slow-loading H5 game once the primary reachability probe has
      // succeeded OR the iframe has already started communicating over postMessage.
      const primaryHealthy = hasProbe
        ? (primaryProbeSucceededRef.current || frameRespondedRef.current)
        : (frameConfirmedLoadedRef.current || frameRespondedRef.current);
      if (!cancelled && !primaryHealthy && !failoverTriggeredRef.current) {
        triggerEnterpriseFailover('timeout_3500ms');
      }
    }, ENTERPRISE_FAILOVER_TIMEOUT_MS);

    const controller = typeof AbortController !== 'undefined' ? new AbortController() : undefined;
    const probeTimer = window.setTimeout(() => {
      controller?.abort();
    }, ENTERPRISE_PROBE_TIMEOUT_MS);

    if (hasProbe) {
      void fetch(primaryUrl, {
        mode: 'no-cors',
        cache: 'no-store',
        signal: controller?.signal,
      }).then(() => {
        primaryProbeSucceededRef.current = true;
        window.clearTimeout(failoverTimer);
        window.clearTimeout(probeTimer);
      }).catch(() => {
        // no-cors fetch rejects ONLY on genuine DNS/TCP/TLS/abort network failure;
        // always fail over even if Chromium already fired iframe.onload for chrome-error://.
        if (!cancelled && !frameRespondedRef.current && !failoverTriggeredRef.current) {
          triggerEnterpriseFailover('primary_unreachable');
        }
      });
    }

    return () => {
      cancelled = true;
      window.clearTimeout(failoverTimer);
      window.clearTimeout(probeTimer);
      controller?.abort();
    };
  }, [isOpen, routeConfig?.routeMode, routeConfig?.primaryUrl, activeRouteOption?.id, triggerEnterpriseFailover]);

  // Listen for iframe error events & FdbNetworkBridge postMessage requests
  useEffect(() => {
    const frame = frameRef.current;
    if (!frame || !isOpen) return undefined;

    const handleFrameError = () => {
      if (
        routeConfig?.routeMode === 'enterprise_first'
        && activeRouteOption?.id === 'primary'
        && !failoverTriggeredRef.current
      ) {
        triggerEnterpriseFailover('iframe_error');
        return;
      }
      if (routeConfig && activeRouteOption?.id === 'fallback') {
        const proxyBackup = routeConfig.routes.find((r) => r.id === 'proxy');
        if (proxyBackup) {
          frameConfirmedLoadedRef.current = false;
          markUnloaded();
          setActiveRouteId(proxyBackup.id);
          showNotification({ message: '当前线路连接较慢，已自动切换兼容线路' });
          return;
        }
      }
      reportClientAnomaly(
        'miniapp_failover',
        `Mini-app route failed to load (route=${activeRouteOption?.id || 'default'})`,
        `miniapp/${routeConfig?.appId || 'unknown'}`,
        'P1',
      );
    };

    frame.addEventListener('error', handleFrameError);
    return () => {
      frame.removeEventListener('error', handleFrameError);
    };
  }, [isOpen, routeConfig, activeRouteOption?.id, triggerEnterpriseFailover, markUnloaded, showNotification]);

  useEffect(() => {
    if (!isOpen || !isActive || !wsTicket || !frameConfirmedLoadedRef.current) return;
    // Never push refreshed wsTicket via wildcard '*' on timer; deliver only to strict validated origin or active MessagePort
    if ((!isSameOriginFrame && getValidatedMiniAppOrigin(effectiveUrl)) || bridgePortRef.current) {
      postNetworkBridgeToFrame({ allowTicketDelivery: true });
    }
  }, [isOpen, isActive, wsTicket, isSameOriginFrame, effectiveUrl, postNetworkBridgeToFrame]);

  useEffect(() => {
    if (!isOpen) return undefined;

    const handleBridgeMessage = (event: MessageEvent) => {
      const frame = frameRef.current;
      if (!frame?.contentWindow || event.source !== frame.contentWindow) return;
      const expectedOrigin = isSameOriginFrame ? 'null' : getValidatedMiniAppOrigin(effectiveUrl);
      if (!expectedOrigin || event.origin !== expectedOrigin) return;

      frameRespondedRef.current = true;
      let parsed: Record<string, unknown> | undefined;
      if (typeof event.data === 'string') {
        try {
          const obj = JSON.parse(event.data);
          if (obj && typeof obj === 'object') {
            parsed = obj as Record<string, unknown>;
          }
        } catch {
          return;
        }
      } else if (event.data && typeof event.data === 'object') {
        parsed = event.data as Record<string, unknown>;
      }

      if (!parsed) return;
      const msgType = typeof parsed.type === 'string'
        ? parsed.type
        : (typeof parsed.eventType === 'string' ? parsed.eventType : '');
      if (msgType === 'fdb:get_network_bridge') {
        frameConfirmedLoadedRef.current = true;
        markLoaded();
        const transferredPort = event.ports?.[0];
        if (transferredPort) {
          bridgePortRef.current?.close();
          bridgePortRef.current = transferredPort;
        }
        const handshakeNonce = typeof parsed.nonce === 'string' ? parsed.nonce.trim() : '';
        postNetworkBridgeToFrame({
          replyPort: transferredPort,
          handshakeNonce: handshakeNonce || undefined,
          allowTicketDelivery: Boolean(transferredPort || !isSameOriginFrame || handshakeNonce.length >= 8),
        });
      } else if (msgType === 'fdb:ready') {
        frameConfirmedLoadedRef.current = true;
        markLoaded();
      }
    };

    window.addEventListener('message', handleBridgeMessage);
    return () => window.removeEventListener('message', handleBridgeMessage);
  }, [isOpen, isSameOriginFrame, effectiveUrl, markLoaded, postNetworkBridgeToFrame]);

  const lang = useLang();
  const isSimple = Boolean(buttonText);

  const {
    reloadFrame, forceReloadFrame, sendEvent, sendFullScreenChanged, sendViewport, sendSafeArea, sendTheme,
  } = useWebAppFrame(
    frameRef,
    isOpen,
    isFullscreen,
    isSimple,
    handleEvent,
    effectiveWebApp,
    handleFrameLoaded,
    isInForeground,
  );

  const {
    allowAttribute, isReloadRequired: isMediaReloadRequired, handleMediaAccessEvent, markPermissionsApplied,
  } = useWebAppMediaAccess(
    sendEvent,
    forceReloadFrame,
    effectiveWebApp,
    bot,
    botAppPermissions,
    isMediaAccessModalOpen,
  );

  const handleReloadFrame = useLastCallback((frameUrl: string) => {
    markPermissionsApplied();
    if (miniApp?.visibility === 'admin_only' && activeRouteOption?.id === 'proxy') {
      clearCachedMiniAppProxySession(miniApp.id);
      markUnloaded();
      setProxySessionNonce((n) => n + 1);
      return;
    }
    reloadFrame(effectiveUrl || frameUrl);
  });

  const handleSwitchRoute = useLastCallback((targetRouteId?: MiniAppRouteId) => {
    if (!routeConfig || routeConfig.routes.length <= 1) return;
    let nextOption = targetRouteId
      ? routeConfig.routes.find((r) => r.id === targetRouteId)
      : undefined;
    if (!nextOption) {
      const currentIdx = routeConfig.routes.findIndex((r) => r.id === activeRouteOption?.id);
      const nextIdx = (currentIdx + 1) % routeConfig.routes.length;
      nextOption = routeConfig.routes[nextIdx];
    }
    if (!nextOption || nextOption.id === activeRouteOption?.id) return;
    failoverTriggeredRef.current = true;
    frameConfirmedLoadedRef.current = false;
    markUnloaded();
    if (miniApp?.visibility === 'admin_only' && nextOption.id === 'proxy') {
      clearCachedMiniAppProxySession(miniApp.id);
      setProxySessionNonce((n) => n + 1);
    }
    setActiveRouteId(nextOption.id);
    showNotification({
      message: `已切换至${nextOption.label}`,
    });
  });

  const handleMediaReloadClick = useLastCallback(() => {
    handleReloadFrame(effectiveUrl || url!);
  });

  // Any permission change replaces the object, so the panel shows again
  const [mediaReloadDismissedFor, setMediaReloadDismissedFor] = useState<BotAppPermissions>();
  const isMediaReloadPanelVisible = isMediaReloadRequired && mediaReloadDismissedFor !== botAppPermissions;

  const handleMediaReloadDismiss = useLastCallback(() => {
    setMediaReloadDismissedFor(botAppPermissions);
  });

  useEffect(() => {
    if (isActive) registerSendEventCallback(sendEvent);
  }, [sendEvent, registerSendEventCallback, isActive]);

  useEffect(() => {
    if (isActive) registerReloadFrameCallback(handleReloadFrame);
  }, [handleReloadFrame, registerReloadFrameCallback, isActive]);

  useEffect(() => {
    if (isActive && registerSwitchRouteCallback) {
      registerSwitchRouteCallback(handleSwitchRoute);
    }
  }, [handleSwitchRoute, registerSwitchRouteCallback, isActive]);

  useEffect(() => {
    if (!isActive || !onRouteInfoChange) return;
    if (!routeConfig || !activeRouteOption) {
      onRouteInfoChange(undefined);
      return;
    }
    onRouteInfoChange({
      activeId: activeRouteOption.id,
      activeLabel: activeRouteOption.label,
      routeCount: routeConfig.routes.length,
      routes: routeConfig.routes.map((r) => ({ id: r.id, label: r.label })),
    });
  }, [isActive, onRouteInfoChange, routeConfig, activeRouteOption]);

  function hasBottomButtonContent(text: string | undefined, iconCustomEmojiId?: string) {
    return Boolean(text?.trim().length || iconCustomEmojiId);
  }

  function getValidHexColor(color: string | undefined) {
    return color && validateHexColor(color) ? color : undefined;
  }

  const isMainButtonVisible = isLoaded && mainButton?.isVisible && hasBottomButtonContent(
    mainButton.text,
    mainButton.iconCustomEmojiId,
  );
  const isSecondaryButtonVisible = isLoaded && secondaryButton?.isVisible && hasBottomButtonContent(
    secondaryButton.text,
    secondaryButton.iconCustomEmojiId,
  );

  const closeWebAppTimeoutRef = useRef<number>();
  useEffect(() => () => {
    if (closeWebAppTimeoutRef.current) {
      window.clearTimeout(closeWebAppTimeoutRef.current);
      closeWebAppTimeoutRef.current = undefined;
    }
  }, []);

  const handleHideCloseModal = useLastCallback(() => {
    updateCurrentWebApp({ isCloseModalOpen: false });
  });
  const handleConfirmCloseModal = useLastCallback(() => {
    updateCurrentWebApp({ shouldConfirmClosing: false, isCloseModalOpen: false });
    if (closeWebAppTimeoutRef.current) {
      window.clearTimeout(closeWebAppTimeoutRef.current);
    }
    closeWebAppTimeoutRef.current = window.setTimeout(() => {
      closeWebAppTimeoutRef.current = undefined;
      closeCurrentWebApp();
    }, ANIMATION_WAIT);
  });

  const handleHideRemoveModal = useLastCallback(() => {
    updateCurrentWebApp({ isRemoveModalOpen: false });
  });

  const handleMainButtonClick = useLastCallback(() => {
    sendEvent({
      eventType: 'main_button_pressed',
    });
  });

  const handleSecondaryButtonClick = useLastCallback(() => {
    sendEvent({
      eventType: 'secondary_button_pressed',
    });
  });

  const handleAppPopupClose = useLastCallback((buttonId?: string) => {
    setPopupParameters(undefined);
    handlePopupClosed();
    sendEvent({
      eventType: 'popup_closed',
      eventData: {
        button_id: buttonId,
      },
    });
  });

  const sendLocationUnavailable = useLastCallback(() => {
    sendEvent({
      eventType: 'location_requested',
      eventData: {
        available: false,
      },
    });
  });

  const sendLocation = useLastCallback((geolocation: GeolocationCoordinates) => {
    sendEvent({
      eventType: 'location_requested',
      eventData: {
        available: true,
        latitude: geolocation.latitude,
        longitude: geolocation.longitude,
        altitude: geolocation.altitude,
        course: geolocation.heading,
        speed: geolocation.speed,
        horizontal_accuracy: geolocation.accuracy,
        vertical_accuracy: geolocation.altitudeAccuracy,
        // eslint-disable-next-line no-null/no-null
        course_accuracy: null,
        // eslint-disable-next-line no-null/no-null
        speed_accuracy: null,
      },
    });
  });

  const handleAppPopupModalClose = useLastCallback(() => {
    handleAppPopupClose();
  });

  const sendThemeCallback = useLastCallback(() => {
    setThemeParams(extractCurrentThemeParams());
    sendTheme();
  });

  // Read the final colors after the theme transition
  useEffect(() => {
    const timeout = setTimeout(() => {
      requestMeasure(sendThemeCallback);
    }, ANIMATION_WAIT);
    return () => clearTimeout(timeout);
  }, [themePalette, sendThemeCallback]);

  const sendFullScreenChangedCallback = useLastCallback(
    (value: boolean) => {
      if (isActive) sendFullScreenChanged(value);
    },
  );

  useEffect(() => {
    sendFullScreenChangedCallback(Boolean(isFullscreen));
  }, [isFullscreen, sendFullScreenChangedCallback]);

  const visibilityChangedCallBack = useLastCallback((visibility: boolean) => {
    sendEvent({
      eventType: 'visibility_changed',
      eventData: {
        is_visible: visibility,
      },
    });
  });

  useEffect(() => {
    if (isLoaded) {
      visibilityChangedCallBack(Boolean(isActive));
    }
  }, [isActive, isLoaded]);

  useEffectWithPrevDeps(([prevModalState]) => {
    if (modalState === 'minimized') {
      visibilityChangedCallBack(false);
    }
    if (modalState && prevModalState === 'minimized') {
      visibilityChangedCallBack(true);
    }
  }, [modalState]);

  useSyncEffect(([prevIsPaymentModalOpen]) => {
    if (isPaymentModalOpen === prevIsPaymentModalOpen) return;
    if (webApp?.slug && webAppKey && !isPaymentModalOpen && paymentStatus) {
      sendEvent({
        eventType: 'invoice_closed',
        eventData: {
          slug: webApp.slug,
          status: paymentStatus,
        },
      });
      setWebAppPaymentSlug({
        key: webAppKey,
        slug: undefined,
      });
      resetPaymentStatus();
    }
  }, [isPaymentModalOpen, paymentStatus, sendEvent, webApp?.slug, webAppKey]);

  const handleRemoveAttachBot = useLastCallback(() => {
    toggleAttachBot({
      botId: bot!.id,
      isEnabled: false,
    });
    closeCurrentWebApp();
  });

  const handleRejectPhone = useLastCallback(() => {
    setIsRequestingPhone(false);
    handlePopupClosed();
    sendEvent({
      eventType: 'phone_requested',
      eventData: {
        status: 'cancelled',
      },
    });
  });

  const handleAcceptPhone = useLastCallback(() => {
    sharePhoneWithBot({ botId: bot!.id });
    setIsRequestingPhone(false);
    handlePopupClosed();
    sendEvent({
      eventType: 'phone_requested',
      eventData: {
        status: 'sent',
      },
    });
  });

  const handleRejectFileDownload = useLastCallback((shouldCloseActive?: boolean) => {
    if (shouldCloseActive) {
      setRequestedFileDownload(undefined);
      handlePopupClosed();
    }

    sendEvent({
      eventType: 'file_download_requested',
      eventData: {
        status: 'cancelled',
      },
    });
  });

  const handleRejectWriteAccess = useLastCallback(() => {
    sendEvent({
      eventType: 'write_access_requested',
      eventData: {
        status: 'cancelled',
      },
    });
    setIsRequestingWriteAccess(false);
    handlePopupClosed();
  });

  const handleAcceptWriteAccess = useLastCallback(async () => {
    if (!bot) return;
    const result = await callApi('allowBotSendMessages', { bot });
    if (!result) {
      handleRejectWriteAccess();
      return;
    }

    sendEvent({
      eventType: 'write_access_requested',
      eventData: {
        status: 'allowed',
      },
    });
    setIsRequestingWriteAccess(false);
    handlePopupClosed();
  });

  async function handleRequestWriteAccess() {
    if (!bot) return;
    const canWrite = await callApi('fetchBotCanSendMessage', {
      bot,
    });

    if (canWrite) {
      sendEvent({
        eventType: 'write_access_requested',
        eventData: {
          status: 'allowed',
        },
      });
    }
    setIsRequestingWriteAccess(!canWrite);
  }

  const handleRejectClipboardText = useLastCallback(() => {
    if (!clipboardRequestId) return;
    setClipboardRequestId(undefined);
    sendEvent({
      eventType: 'clipboard_text_received',
      eventData: {
        req_id: clipboardRequestId,
        // eslint-disable-next-line no-null/no-null
        data: null,
      },
    });
  });

  const handleConfirmClipboardText = useLastCallback(() => {
    const reqId = clipboardRequestId;
    if (!reqId) return;

    setClipboardRequestId(undefined);
    window.navigator.clipboard.readText().then((clipboardText) => {
      sendEvent({
        eventType: 'clipboard_text_received',
        eventData: {
          req_id: reqId,
          data: clipboardText,
        },
      });
    }).catch(() => {
      sendEvent({
        eventType: 'clipboard_text_received',
        eventData: {
          req_id: reqId,
          // eslint-disable-next-line no-null/no-null
          data: null,
        },
      });
    });
  });

  async function handleCheckDownloadFile(fileUrl: string, fileName: string) {
    const canDownload = await callApi('checkBotDownloadFileParams', {
      bot: bot!,
      url: fileUrl,
      fileName,
    });

    if (!canDownload) {
      sendEvent({
        eventType: 'file_download_requested',
        eventData: {
          status: 'cancelled',
        },
      });
      return;
    }

    setRequestedFileDownload({ url: fileUrl, fileName });
    handlePopupOpened();
  }

  const handleDownloadFile = useLastCallback(() => {
    if (!requestedFileDownload) return;
    setRequestedFileDownload(undefined);
    handlePopupClosed();

    download(requestedFileDownload.url, requestedFileDownload.fileName);
    sendEvent({
      eventType: 'file_download_requested',
      eventData: {
        status: 'downloading',
      },
    });
  });

  async function handleInvokeCustomMethod(requestId: string, method: string, parameters: string) {
    const result = await callApi('invokeWebViewCustomMethod', {
      bot: bot!,
      customMethod: method,
      parameters,
    });

    sendEvent({
      eventType: 'custom_method_invoked',
      eventData: {
        req_id: requestId,
        ...result,
      },
    });
  }

  useEffect(() => {
    if (!isOpen) {
      setPopupParameters(undefined);
      setIsRequestingPhone(false);
      setIsRequestingWriteAccess(false);
      setMainButton(undefined);
      setSecondaryButton(undefined);
      setRequestedFileDownload(undefined);
      setClipboardRequestId(undefined);
      updateCurrentWebApp({
        isSettingsButtonVisible: false,
        shouldConfirmClosing: false,
        isBackButtonVisible: false,
        isCloseModalOpen: false,
        isRemoveModalOpen: false,
      });
      markUnloaded();
    }
  }, [isOpen]);

  const handleOpenChat = useLastCallback(() => {
    openChatWithInfo({ id: bot!.id });
  });

  function handleEvent(event: WebAppInboundEvent) {
    const { eventType, eventData } = event;

    handleMediaAccessEvent(event);

    if (eventType === 'web_app_request_fullscreen') {
      if (!isInForeground) return;
      changeBrowserModalState({ state: 'fullScreen' });
    }

    if (eventType === 'web_app_exit_fullscreen') {
      changeBrowserModalState({ state: 'maximized' });
    }

    if (eventType === 'web_app_open_tg_link') {
      // A background tab must not navigate the client
      if (!isInForeground) return;
      const rawPath = String(eventData.path_full || '').trim().replace(/^\/+/, '');
      const pathOnly = rawPath.split(/[?#]/, 1)[0];
      const segments = pathOnly.split('/').filter(Boolean);
      let isSafePath = Boolean(rawPath) && segments.length > 0;
      if (isSafePath) {
        for (const seg of segments) {
          if (seg === '..' || seg.includes('\\')) {
            isSafePath = false;
            break;
          }
          try {
            const decoded = decodeURIComponent(seg);
            if (decoded === '..' || decoded.includes('/') || decoded.includes('\\')) {
              isSafePath = false;
              break;
            }
          } catch {
            isSafePath = false;
            break;
          }
        }
      }
      if (!isSafePath) return;

      changeBrowserModalState({ state: 'minimized' });

      const prefix = TME_LINK_PREFIX.endsWith('/') ? TME_LINK_PREFIX : `${TME_LINK_PREFIX}/`;
      const linkUrl = `${prefix}${rawPath}`;
      openTelegramLink({ url: linkUrl, shouldIgnoreCache: eventData.force_request });
    }

    if (eventType === 'web_app_share_to_story') {
      if (!isActive) return;

      changeBrowserModalState({ state: 'minimized' });
      shareStoryFromWebApp({
        mediaUrl: eventData.media_url, text: eventData.text, widgetLink: eventData.widget_link,
      });
    }

    if (eventType === 'web_app_setup_back_button') {
      updateCurrentWebApp({ isBackButtonVisible: eventData.is_visible });
    }

    if (eventType === 'web_app_setup_settings_button') {
      updateCurrentWebApp({ isSettingsButtonVisible: eventData.is_visible });
    }

    if (eventType === 'web_app_set_background_color') {
      const validColor = getValidHexColor(eventData.color);
      if (validColor) setBackgroundColorFromEvent(validColor);
    }

    if (eventType === 'web_app_set_header_color') {
      const validColor = getValidHexColor(eventData.color);
      const key = eventData.color_key;
      const fallback = key === 'bg_color' || key === 'secondary_bg_color' ? themeParams[key] : undefined;
      const color = validColor || fallback;
      if (color) setHeaderColorFromEvent(color);
    }

    if (eventType === 'web_app_set_bottom_bar_color') {
      const color = getValidHexColor(eventData.color);
      if (color) setBottomBarColorFromEvent(color);
    }

    if (eventType === 'web_app_data_send') {
      closeCurrentWebApp();
      sendWebViewData({
        bot: bot!,
        buttonText: buttonText!,
        data: eventData.data,
      });
    }

    if (eventType === 'web_app_setup_main_button') {
      if (!eventData || (eventData.text !== undefined && typeof eventData.text !== 'string')) return;

      setMainButton((prevButton) => {
        const color = getValidHexColor(eventData.color) || prevButton?.color
          || themeParams.button_color;
        const textColor = getValidHexColor(eventData.text_color) || prevButton?.textColor
          || themeParams.button_text_color;

        return {
          isVisible: eventData.is_visible && hasBottomButtonContent(eventData.text, eventData.icon_custom_emoji_id),
          isActive: eventData.is_active,
          text: eventData.text,
          color,
          textColor,
          isProgressVisible: eventData.is_progress_visible,
          iconCustomEmojiId: eventData.icon_custom_emoji_id,
          hasShineEffect: eventData.has_shine_effect,
        };
      });
    }

    if (eventType === 'web_app_setup_secondary_button') {
      if (!eventData || (eventData.text !== undefined && typeof eventData.text !== 'string')) return;

      setSecondaryButton((prevButton) => {
        const color = getValidHexColor(eventData.color) || prevButton?.color
          || themeParams.button_color;
        const textColor = getValidHexColor(eventData.text_color) || prevButton?.textColor
          || themeParams.button_text_color;

        return {
          isVisible: eventData.is_visible && hasBottomButtonContent(eventData.text, eventData.icon_custom_emoji_id),
          isActive: eventData.is_active,
          text: eventData.text,
          color,
          textColor,
          isProgressVisible: eventData.is_progress_visible,
          iconCustomEmojiId: eventData.icon_custom_emoji_id,
          hasShineEffect: eventData.has_shine_effect,
          position: eventData.position,
        };
      });
    }

    if (eventType === 'web_app_setup_closing_behavior') {
      updateCurrentWebApp({ shouldConfirmClosing: eventData.need_confirmation });
    }

    if (eventType === 'web_app_open_popup') {
      if (!validatePopupParameters(eventData)) return;

      if (popupParameters || isRequestingPhone || isRequestingWriteAccess
        || unlockPopupsAt > Date.now()) {
        handleAppPopupClose(undefined);
        return;
      }

      setPopupParameters(eventData);
      handlePopupOpened();
    }

    if (eventType === 'web_app_switch_inline_query') {
      if (!isInForeground) return;
      const filter = eventData.chat_types?.map(convertToApiChatType).filter(Boolean);
      const isSamePeer = !filter?.length;

      switchBotInline({
        botId: bot!.id,
        query: eventData.query,
        filter,
        isSamePeer,
      });

      closeCurrentWebApp();
    }

    if (eventType === 'web_app_request_phone') {
      if (popupParameters || isRequestingWriteAccess || unlockPopupsAt > Date.now()) {
        handleRejectPhone();
        return;
      }

      setIsRequestingPhone(true);
      handlePopupOpened();
    }

    if (eventType === 'web_app_request_write_access') {
      if (popupParameters || isRequestingPhone || unlockPopupsAt > Date.now()) {
        handleRejectWriteAccess();
        return;
      }

      handleRequestWriteAccess();
      handlePopupOpened();
    }

    if (eventType === 'web_app_invoke_custom_method') {
      const { method, params, req_id: requestId } = eventData;
      handleInvokeCustomMethod(requestId, method, JSON.stringify(params));
    }

    if (eventType === 'web_app_request_file_download') {
      if (requestedFileDownload || unlockPopupsAt > Date.now()) {
        handleRejectFileDownload();
        return;
      }
      handleCheckDownloadFile(eventData.url, eventData.file_name);
    }

    if (eventType === 'web_app_send_prepared_message') {
      if (!bot || !webAppKey) return;
      const { id } = eventData;
      openPreparedInlineMessageModal({ botId: bot.id, messageId: id, webAppKey });
    }

    if (eventType === 'web_app_request_emoji_status_access') {
      if (!bot) return;
      openEmojiStatusAccessModal({ bot, webAppKey });
    }

    if (eventType === 'web_app_check_location') {
      const handleGeolocationCheck = () => {
        if (!isAvailable) {
          sendEvent({
            eventType: 'location_checked',
            eventData: {
              available: false,
            },
          });
          return;
        }

        sendEvent({
          eventType: 'location_checked',
          eventData: {
            available: true,
            access_requested: isAccessRequested,
            access_granted: isAccessGranted,
          },
        });
      };

      handleGeolocationCheck();
    }

    if (eventType === 'web_app_request_location') {
      const handleRequestLocation = async () => {
        if (!isAvailable) {
          sendLocationUnavailable();
          showNotification(
            { message: {
              key: 'PermissionNoLocationPosition',
              options: { withNodes: true, withMarkdown: true, renderTextFilters: ['br', 'links'] },
            } },
          );
          handleAppPopupClose(undefined);
          return;
        }

        if (!isAccessRequested) {
          if (bot && webAppKey) {
            openLocationAccessModal({ bot, webAppKey });
          } else {
            sendLocationUnavailable();
          }
          return;
        }

        if (!isAccessGranted) {
          sendLocationUnavailable();
          return;
        }

        const geolocationData = await getGeolocationStatus();
        const { accessRequested, accessGranted, geolocation } = geolocationData;

        if (!accessGranted || !accessRequested || !geolocation) {
          sendLocationUnavailable();
          showNotification(
            { message: {
              key: accessGranted ? 'ShareYouLocationUnable' : 'PermissionNoLocationPosition',
              options: { withNodes: true, withMarkdown: true, renderTextFilters: ['br', 'links'] },
            } },
          );
          handleAppPopupClose(undefined);
          return;
        }

        sendLocation(geolocation);
      };

      handleRequestLocation();
    }

    if (eventType === 'web_app_open_location_settings' || eventType === 'web_app_open_media_access_settings') {
      handleOpenChat();
    }

    if (eventType === 'web_app_read_text_from_clipboard') {
      setClipboardRequestId(eventData.req_id);
    }

    if (eventType === 'web_app_verify_age') {
      if (!bot?.usernames?.some((username) => username.username === verifyAgeBotUsername)) return;

      const { passed } = eventData;
      const minAge = verifyAgeMin;
      const ageFromParam = eventData.age || 0;

      if (passed && ageFromParam >= minAge) {
        showNotification({
          message: {
            key: 'TitleAgeCheckSuccess',
          },
        });
        updateContentSettings({ isSensitiveEnabled: true });
      } else {
        showNotification({
          message: {
            key: 'TitleAgeCheckFailed',
          },
        });
      }
    }
  }

  const renderingMainButton = useCurrentOrPrev(isMainButtonVisible ? mainButton : undefined, true);
  const renderingSecondaryButton = useCurrentOrPrev(isSecondaryButtonVisible ? secondaryButton : undefined, true);

  const [shouldDecreaseWebFrameSize, setShouldDecreaseWebFrameSize] = useState(false);
  const [shouldHideMainButton, setShouldHideMainButton] = useState(true);
  const [shouldHideSecondaryButton, setShouldHideSecondaryButton] = useState(true);
  const [shouldShowMainButton, setShouldShowMainButton] = useState(false);
  const [shouldShowSecondaryButton, setShouldShowSecondaryButton] = useState(false);

  const [shouldShowAppNameInFullscreen, setShouldShowAppNameInFullscreen] = useState(false);

  const [backButtonTextWidth, setBackButtonTextWidth] = useState(0);

  // Notify view that height changed
  useEffect(() => {
    const timer = window.setTimeout(() => {
      sendViewport();
      sendSafeArea();
    }, isTransforming ? 0 : ANIMATION_WAIT);
    return () => {
      window.clearTimeout(timer);
    };
  }, [shouldShowSecondaryButton, shouldHideSecondaryButton,
    shouldShowMainButton,
    renderingSecondaryButton?.position, sendViewport, isTransforming, modalHeight,
    sendSafeArea]);

  const isVerticalLayout = renderingSecondaryButton?.position === 'top'
    || renderingSecondaryButton?.position === 'bottom';
  const isHorizontalLayout = !isVerticalLayout;

  const rowsCount = (isVerticalLayout && shouldShowMainButton && shouldShowSecondaryButton) ? 2
    : shouldShowMainButton || shouldShowSecondaryButton ? 1 : 0;

  const hideDirection = (isHorizontalLayout
    && (!shouldHideMainButton && !shouldHideSecondaryButton)) ? 'horizontal' : 'vertical';

  const mainButtonChangeTimeoutRef = useRef<number>();
  const mainButtonFastTimeoutRef = useRef<number>();
  const secondaryButtonChangeTimeoutRef = useRef<number>();
  const secondaryButtonFastTimeoutRef = useRef<number>();
  const appNameDisplayTimeoutRef = useRef<number>();

  useEffect(() => {
    if (isFullscreen && isOpen && Boolean(appName)) {
      setShouldShowAppNameInFullscreen(true);

      if (appNameDisplayTimeoutRef.current) {
        clearTimeout(appNameDisplayTimeoutRef.current);
      }

      appNameDisplayTimeoutRef.current = window.setTimeout(() => {
        setShouldShowAppNameInFullscreen(false);
        appNameDisplayTimeoutRef.current = undefined;
      }, APP_NAME_DISPLAY_DURATION);
    } else {
      setShouldShowAppNameInFullscreen(false);

      if (appNameDisplayTimeoutRef.current) {
        clearTimeout(appNameDisplayTimeoutRef.current);
        appNameDisplayTimeoutRef.current = undefined;
      }
    }

    return () => {
      if (appNameDisplayTimeoutRef.current) {
        clearTimeout(appNameDisplayTimeoutRef.current);
      }
    };
  }, [isFullscreen, isOpen, appName]);

  useEffect(() => {
    if (mainButtonChangeTimeoutRef.current) clearTimeout(mainButtonChangeTimeoutRef.current);
    if (mainButtonFastTimeoutRef.current) clearTimeout(mainButtonFastTimeoutRef.current);

    if (isMainButtonVisible) {
      mainButtonFastTimeoutRef.current = window.setTimeout(() => {
        setShouldShowMainButton(true);
      }, 35);
      setShouldHideMainButton(false);
      mainButtonChangeTimeoutRef.current = window.setTimeout(() => {
        setShouldDecreaseWebFrameSize(true);
      }, MAIN_BUTTON_ANIMATION_TIME);
    }

    if (!isMainButtonVisible) {
      setShouldShowMainButton(false);
      mainButtonChangeTimeoutRef.current = window.setTimeout(() => {
        setShouldHideMainButton(true);
      }, MAIN_BUTTON_ANIMATION_TIME);
    }

    return () => {
      if (mainButtonChangeTimeoutRef.current) {
        clearTimeout(mainButtonChangeTimeoutRef.current);
        mainButtonChangeTimeoutRef.current = undefined;
      }
      if (mainButtonFastTimeoutRef.current) {
        clearTimeout(mainButtonFastTimeoutRef.current);
        mainButtonFastTimeoutRef.current = undefined;
      }
    };
  }, [isMainButtonVisible]);

  useEffect(() => {
    if (secondaryButtonChangeTimeoutRef.current) clearTimeout(secondaryButtonChangeTimeoutRef.current);
    if (secondaryButtonFastTimeoutRef.current) clearTimeout(secondaryButtonFastTimeoutRef.current);

    if (isSecondaryButtonVisible) {
      secondaryButtonFastTimeoutRef.current = window.setTimeout(() => {
        setShouldShowSecondaryButton(true);
      }, 35);
      setShouldHideSecondaryButton(false);
      secondaryButtonChangeTimeoutRef.current = window.setTimeout(() => {
        setShouldDecreaseWebFrameSize(true);
      }, MAIN_BUTTON_ANIMATION_TIME);
    }

    if (!isSecondaryButtonVisible) {
      setShouldShowSecondaryButton(false);
      secondaryButtonChangeTimeoutRef.current = window.setTimeout(() => {
        setShouldHideSecondaryButton(true);
      }, MAIN_BUTTON_ANIMATION_TIME);
    }

    return () => {
      if (secondaryButtonChangeTimeoutRef.current) {
        clearTimeout(secondaryButtonChangeTimeoutRef.current);
        secondaryButtonChangeTimeoutRef.current = undefined;
      }
      if (secondaryButtonFastTimeoutRef.current) {
        clearTimeout(secondaryButtonFastTimeoutRef.current);
        secondaryButtonFastTimeoutRef.current = undefined;
      }
    };
  }, [isSecondaryButtonVisible]);

  useEffect(() => {
    if (!shouldShowSecondaryButton && !shouldShowMainButton) {
      setShouldDecreaseWebFrameSize(false);
    }
  }, [setShouldDecreaseWebFrameSize, shouldShowSecondaryButton, shouldShowMainButton]);

  const frameStyle = buildStyle(
    `background-color: ${backgroundColor || 'var(--color-background)'}`,
    isTransforming && 'pointer-events: none;',
  );

  const handleBackClick = useLastCallback(() => {
    if (isBackButtonVisible) {
      sendEvent({
        eventType: 'back_button_pressed',
      });
    } else {
      sendFullScreenChanged(false);
      closeBrowserModal();
    }
  });

  const handleMinimizeClick = useLastCallback(() => {
    changeBrowserModalState({ state: 'minimized' });
  });

  const handleExitFullscreenClick = useLastCallback(() => {
    changeBrowserModalState({ state: 'maximized' });
  });

  const handleCloseFullscreenClick = useLastCallback(() => {
    sendFullScreenChanged(false);
    if (modal && Object.keys(modal.openedTabs).length > 1 && webAppKey) {
      closeBrowserTab({ key: webAppKey });
    } else {
      closeBrowserModal();
    }
  });

  const handleShowContextMenu = useLastCallback((e: React.MouseEvent) => {
    onContextMenuButtonClick(e);
  });

  const backIconClass = buildClassName(
    styles.closeIcon,
    isBackButtonVisible && styles.stateBack,
  );
  const backButtonCaption = shouldShowAppNameInFullscreen ? appName
    : lang(isBackButtonVisible ? 'Back' : 'Close');

  const hasHeaderElement = headerButtonCaptionRef?.current;

  useEffect(() => {
    const width = headerButtonCaptionRef?.current?.clientWidth || 0;
    setBackButtonTextWidth(width);
  }, [backButtonCaption, hasHeaderElement]);

  function getBackButtonActiveKey() {
    if (shouldShowAppNameInFullscreen) return 0;
    return isBackButtonVisible ? 1 : 2;
  }

  function renderFullscreenBackButtonCaption() {
    return (
      <span
        className={styles.buttonCaptionContainer}
        style={
          `width: ${backButtonTextWidth}px;`
        }
      >
        <Transition
          activeKey={getBackButtonActiveKey()}
          name="slideFade"
        >
          <div
            ref={headerButtonCaptionRef}
            className={styles.backButtonCaption}
          >
            {backButtonCaption}
          </div>
        </Transition>
      </span>
    );
  }

  function renderFullscreenHeaderPanel() {
    const displayAppName = appName || bot?.firstName || '小程序';
    return (
      <div className={styles.headerPanel}>
        {isBackButtonVisible ? (
          <div
            ref={headerButtonRef}
            className={buildClassName(styles.titlePill, styles.titlePillInteractive)}
            role="button"
            tabIndex={0}
            aria-label={lang('Back')}
            onClick={handleBackClick}
          >
            <div className={styles.backIconContainer}>
              <div className={backIconClass} />
            </div>
            {renderFullscreenBackButtonCaption()}
          </div>
        ) : (
          <div className={styles.titlePill} aria-label={displayAppName}>
            <span className={styles.titlePillDot} aria-hidden="true" />
            <span className={styles.titlePillText}>{displayAppName}</span>
          </div>
        )}
        <div className={styles.capsule} role="toolbar" aria-label="小程序控制栏">
          <button
            type="button"
            className={styles.capsuleBtn}
            aria-haspopup="menu"
            aria-label={lang('AriaMoreButton')}
            title="更多 / 切换线路"
            onClick={handleShowContextMenu}
          >
            <svg width="16" height="16" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true">
              <circle cx="3" cy="8" r="1.4" />
              <circle cx="8" cy="8" r="1.4" />
              <circle cx="13" cy="8" r="1.4" />
            </svg>
          </button>
          {!isMobile && isFullscreen && (
            <>
              <span className={styles.capsuleDivider} aria-hidden="true" />
              <button
                type="button"
                className={styles.capsuleBtn}
                aria-label="退出全屏"
                title="退出全屏（恢复小窗）"
                onClick={handleExitFullscreenClick}
              >
                <svg width="14" height="14" viewBox="0 0 14 14" fill="none" aria-hidden="true">
                  <path
                    d="M5.5 2V5.5H2M8.5 2V5.5H12M5.5 12V8.5H2M8.5 12V8.5H12"
                    stroke="currentColor"
                    stroke-width="1.6"
                    stroke-linecap="round"
                    stroke-linejoin="round"
                  />
                </svg>
              </button>
            </>
          )}
          <span className={styles.capsuleDivider} aria-hidden="true" />
          <button
            type="button"
            className={styles.capsuleBtn}
            aria-label="最小化"
            title="最小化浮窗（后台运行）"
            onClick={handleMinimizeClick}
          >
            <svg width="14" height="14" viewBox="0 0 14 14" fill="none" aria-hidden="true">
              <path d="M2.5 7H11.5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
            </svg>
          </button>
          <span className={styles.capsuleDivider} aria-hidden="true" />
          <button
            type="button"
            className={buildClassName(styles.capsuleBtn, styles.capsuleCloseBtn)}
            aria-label={lang('Close')}
            title="关闭小程序"
            onClick={handleCloseFullscreenClick}
          >
            <svg width="14" height="14" viewBox="0 0 14 14" fill="none" aria-hidden="true">
              <path
                d="M3.5 3.5L10.5 10.5M10.5 3.5L3.5 10.5"
                stroke="currentColor"
                stroke-width="1.8"
                stroke-linecap="round"
              />
            </svg>
          </button>
        </div>
      </div>
    );
  }

  function renderPlaceholder() {
    const placeholderBackgroundColor = backgroundColorFromEvent || backgroundColorFromSettings;
    let color = 'var(--color-web-app-placeholder)';
    if (placeholderBackgroundColor) {
      const background = buildColorFromHex(placeholderBackgroundColor);
      const isLight = getLuminance(background) > PLACEHOLDER_LUMINANCE_THRESHOLD;
      color = buildHexFromColor(mixColors(
        background,
        buildColorFromHex(isLight ? '#000000' : '#ffffff'),
        PLACEHOLDER_TINT_WEIGHT,
        { space: 'srgb' },
      ));
    }

    if (!placeholderPath) {
      return renderDefaultPlaceholder(color);
    }
    return (
      <svg
        className={buildClassName(styles.loadingPlaceholder, isLoaded && styles.hide)}
        viewBox="0 0 512 512"
        style={`color: ${color}`}
      >
        <path className={styles.placeholderPath} d={placeholderPath} />
      </svg>
    );
  }

  function renderDefaultPlaceholder(color: string) {
    const className = buildClassName(styles.loadingPlaceholder, styles.defaultPlaceholderGrid, isLoaded && styles.hide);
    return (
      <div className={className} style={`color: ${color}`}>
        <div className={styles.placeholderSquare} />
        <div className={styles.placeholderSquare} />
        <div className={styles.placeholderSquare} />
        <div className={styles.placeholderSquare} />
      </div>
    );
  }

  function renderBottomButtonContent(text: string | undefined, iconCustomEmojiId?: string) {
    const hasText = Boolean(text?.trim().length);
    if (!hasText && !iconCustomEmojiId) return undefined;

    const textContent = hasText ? renderText(text, ['emoji']) : undefined;
    if (!iconCustomEmojiId) {
      return textContent;
    }

    return (
      <>
        <CustomEmoji
          className={buildClassName(styles.buttonEmoji, hasText && styles.buttonEmojiWithLabel)}
          documentId={iconCustomEmojiId}
          size={1.25 * REM}
          forceAlways
        />
        {hasText && (
          <span className={styles.buttonLabel}>
            {textContent}
          </span>
        )}
      </>
    );
  }

  return (
    <div
      ref={containerRef}
      className={buildClassName(
        styles.root,
        !isActive && styles.hidden,
        isMultiTabSupported && styles.multiTab,
      )}
    >
      {isFullscreen && renderFullscreenHeaderPanel()}
      {!isMinimizedState && renderPlaceholder()}
      {isMediaReloadPanelVisible && !isMinimizedState && (
        <div className={buildClassName(styles.mediaReloadPanel, isFullscreen && styles.mediaReloadPanelFullscreen)}>
          <Button
            round
            size="tiny"
            color="translucent"
            ariaLabel={lang('Close')}
            onClick={handleMediaReloadDismiss}
          >
            <Icon name="close" />
          </Button>
          <span className={styles.mediaReloadText}>{lang('WebAppMediaReloadText')}</span>
          <Button size="tiny" fluid onClick={handleMediaReloadClick}>
            {lang('WebAppMediaReloadButton')}
          </Button>
        </div>
      )}
      <iframe
        className={buildClassName(
          styles.frame,
          shouldDecreaseWebFrameSize && styles.withButton,
          !isLoaded && styles.hide,
        )}
        style={frameStyle}
        src={effectiveUrl}
        title={lang('AriaMiniApp', { bot: bot?.firstName })}
        sandbox={sandboxAttribute}
        allow={allowAttribute}
        allowFullScreen
        ref={frameRef}
      />
      {!isMinimizedState && (
        <div
          style={`background-color: ${bottomBarColorFromEvent || themeParams.secondary_bg_color};`}
          className={buildClassName(
            styles.buttonsContainer,
            renderingSecondaryButton?.position === 'left' && styles.leftToRight,
            renderingSecondaryButton?.position === 'right' && styles.rightToLeft,
            renderingSecondaryButton?.position === 'top' && styles.topToBottom,
            renderingSecondaryButton?.position === 'bottom' && styles.bottomToTop,
            hideDirection === 'horizontal' && styles.hideHorizontal,
            rowsCount === 1 && styles.oneRow,
            rowsCount === 2 && styles.twoRows,
          )}
        >
          <Button
            className={buildClassName(
              styles.secondaryButton,
              shouldShowSecondaryButton && !shouldHideSecondaryButton && styles.visible,
              shouldHideSecondaryButton && styles.hidden,
            )}
            fluid
            style={buildStyle(
              `background-color: ${renderingSecondaryButton?.color}`,
              `color: ${renderingSecondaryButton?.textColor}`,
            )}
            disabled={!renderingSecondaryButton?.isActive && !renderingSecondaryButton?.isProgressVisible}
            nonInteractive={renderingSecondaryButton?.isProgressVisible}
            isShiny={renderingSecondaryButton?.hasShineEffect && !renderingSecondaryButton?.isProgressVisible}
            onClick={handleSecondaryButtonClick}
          >
            {!renderingSecondaryButton?.isProgressVisible && renderBottomButtonContent(
              renderingSecondaryButton?.text,
              renderingSecondaryButton?.iconCustomEmojiId,
            )}
            {renderingSecondaryButton?.isProgressVisible
              && <Spinner className={styles.mainButtonSpinner} color="blue" />}
          </Button>
          <Button
            className={buildClassName(
              styles.mainButton,
              shouldShowMainButton && !shouldHideMainButton && styles.visible,
              shouldHideMainButton && styles.hidden,
            )}
            fluid
            style={`background-color: ${renderingMainButton?.color}; color: ${renderingMainButton?.textColor}`}
            disabled={!renderingMainButton?.isActive && !renderingMainButton?.isProgressVisible}
            nonInteractive={renderingMainButton?.isProgressVisible}
            isShiny={renderingMainButton?.hasShineEffect && !renderingMainButton?.isProgressVisible}
            onClick={handleMainButtonClick}
          >
            {!renderingMainButton?.isProgressVisible && renderBottomButtonContent(
              renderingMainButton?.text,
              renderingMainButton?.iconCustomEmojiId,
            )}
            {renderingMainButton?.isProgressVisible && <Spinner className={styles.mainButtonSpinner} color="white" />}
          </Button>
        </div>
      )}
      <Modal
        isOpen={Boolean(popupParameters)}
        title={renderingPopupParameters?.title || NBSP}
        className={
          buildClassName(styles.webAppPopup, !renderingPopupParameters?.title?.trim().length && styles.withoutTitle)
        }
        hasCloseButton
        onClose={handleAppPopupModalClose}
      >
        {renderingPopupParameters?.message}
        <div className="dialog-buttons mt-2">
          {renderingPopupParameters?.buttons.map((button) => (
            <Button
              key={button.id || button.type}
              className="confirm-dialog-button"
              color={button.type === 'destructive' ? 'danger' : 'primary'}
              isText
              onClick={() => handleAppPopupClose(button.id)}
            >
              {button.text || lang(DEFAULT_BUTTON_TEXT[button.type])}
            </Button>
          ))}
        </div>
      </Modal>

      <ConfirmDialog
        isOpen={isRequestingPhone}
        onClose={handleRejectPhone}
        title={lang('ShareYouPhoneNumberTitle')}
        textParts={lang(
          'AreYouSureShareMyContactInfoBot',
          undefined,
          { withNodes: true, withMarkdown: true, renderTextFilters: ['br'],
          })}
        confirmHandler={handleAcceptPhone}
        confirmLabel={lang('ContactShare')}
      />
      <ConfirmDialog
        isOpen={isRequestingWriteAccess}
        onClose={handleRejectWriteAccess}
        title={lang('BotAllowWriteTitle')}
        text={lang('BotAllowWrite')}
        confirmHandler={handleAcceptWriteAccess}
        confirmLabel={lang('BotAllowWriteConfirm')}
      />
      <ConfirmDialog
        isOpen={Boolean(requestedFileDownload)}
        title={lang('BotDownloadFileTitle')}
        textParts={lang('BotDownloadFileDescription', {
          bot: bot?.firstName,
          filename: requestedFileDownload?.fileName,
        }, {
          withNodes: true,
          withMarkdown: true,
        })}
        confirmLabel={lang('BotDownloadFileButton')}
        onClose={handleRejectFileDownload}
        confirmHandler={handleDownloadFile}
      />

      <ConfirmDialog
        isOpen={isCloseModalOpen}
        onClose={handleHideCloseModal}
        title={lang('BotCloseWarningTitle')}
        text={lang('BotCloseWarning')}
        confirmHandler={handleConfirmCloseModal}
        confirmIsDestructive
        confirmLabel={lang('BotCloseWarningSure')}
      />
      <ConfirmDialog
        isOpen={isRemoveModalOpen}
        onClose={handleHideRemoveModal}
        title={lang('BotRemoveFromMenuTitle')}
        textParts={renderText(lang('BotRemoveFromMenu', { user: bot?.firstName }), ['simple_markdown'])}
        confirmHandler={handleRemoveAttachBot}
        confirmIsDestructive
      />
      <ConfirmDialog
        isOpen={Boolean(clipboardRequestId)}
        title={lang('BotReadTextFromClipboardTitle')}
        text={lang('BotReadTextFromClipboardDescription', { bot: getUserFullName(lang, bot) })}
        confirmLabel={lang('BotReadTextFromClipboardConfirm')}
        onClose={handleRejectClipboardText}
        confirmHandler={handleConfirmClipboardText}
      />
    </div>
  );
};

function validatePopupParameters(value: unknown): value is PopupOptions {
  if (!isLiteralObject(value)) return false;

  const { title, message, buttons } = value;
  if (title !== undefined && (typeof title !== 'string' || title.length > POPUP_TITLE_MAX_LENGTH)) return false;
  if (typeof message !== 'string' || !message.trim().length || message.length > POPUP_MESSAGE_MAX_LENGTH) return false;
  if (!Array.isArray(buttons) || !buttons.length || buttons.length > POPUP_MAX_BUTTONS) return false;

  const buttonIds = new Set<string>();
  return buttons.every((button) => {
    if (!isLiteralObject(button)) return false;

    const { id, type, text } = button;
    if (typeof id !== 'string' || buttonIds.has(id)) return false;
    if (typeof type !== 'string' || !POPUP_BUTTON_TYPES.includes(type)) return false;
    if (text !== undefined && (typeof text !== 'string' || text.length > POPUP_BUTTON_TEXT_MAX_LENGTH)) return false;
    if ((type === 'default' || type === 'destructive')
      && (typeof text !== 'string' || !text.trim().length)) return false;

    buttonIds.add(id);
    return true;
  });
}

export default memo(withGlobal<OwnProps>(
  (global, { modal, webApp }): Complete<StateProps> => {
    const { botId } = webApp || {};
    const modalState = modal?.modalState;
    const { verifyAgeMin, verifyAgeBotUsername } = global.appConfig;

    const attachBot = botId ? global.attachMenu.bots[botId] : undefined;
    const bot = botId ? selectUser(global, botId) : undefined;
    const userFullInfo = botId ? selectUserFullInfo(global, botId) : undefined;
    const botAppSettings = userFullInfo?.botInfo?.appSettings;
    const currentUser = global.currentUserId ? selectUser(global, global.currentUserId) : undefined;
    const theme = selectTheme(global);
    const tabState = selectTabState(global);
    const { isPaymentModalOpen, status: regularPaymentStatus } = tabState.payment;
    const { status: starsPaymentStatus, inputInvoice: starsInputInvoice } = tabState.starsPayment;
    const botAppPermissions = botId ? selectBotAppPermissions(global, botId) : undefined;
    const isMediaAccessModalOpen = Boolean(webApp) && tabState.mediaAccessModal?.webAppKey === getWebAppKey(webApp);

    const paymentStatus = starsPaymentStatus || regularPaymentStatus;

    return {
      attachBot,
      bot,
      currentUser,
      theme,
      themePalette: selectChatThemePalette(global),
      isPaymentModalOpen: isPaymentModalOpen || Boolean(starsInputInvoice),
      paymentStatus,
      modalState,
      botAppPermissions,
      isMediaAccessModalOpen,
      botAppSettings,
      verifyAgeMin,
      verifyAgeBotUsername,
    };
  },
)(WebAppTab));
