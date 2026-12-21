import {
  memo, useEffect, useMemo, useRef, useState,
} from '../../../lib/teact/teact';
import { getActions, getGlobal, withGlobal } from '../../../global';

import type { ApiUser, ApiWebPageFull } from '../../../api/types';
import type { BrowserState } from '../../../types/browser';

import { selectTabBrowserState } from '../../../global/helpers/browser';
import { selectFullWebPage, selectTabState, selectUser } from '../../../global/selectors';
import buildClassName from '../../../util/buildClassName';
import { unique } from '../../../util/iteratees';

import useLang from '../../../hooks/useLang';
import useLastCallback from '../../../hooks/useLastCallback';

import AvatarList from '../../common/AvatarList';
import Icon from '../../common/icons/Icon';
import Portal from '../../ui/Portal';

import styles from './MinimizedBrowserModal.module.scss';

type StateProps = {
  activeTabBot?: ApiUser;
  activeWebAppName?: string;
  activeWebPage?: ApiWebPageFull;
  browser: BrowserState;
  isMinimizedState?: boolean;
  isScreenLocked?: boolean;
};

type BubblePos = {
  x: number;
  y: number;
};

const EDGE_MARGIN = 14;
const MOBILE_VIEWPORT_MAX_WIDTH = 600;
const MOBILE_BOTTOM_COMPOSER_CLEARANCE = 76;
const DRAG_THRESHOLD_PX = 6;
const DEFAULT_PILL_WIDTH = 164;
const DEFAULT_PILL_HEIGHT = 44;
const POS_STORAGE_KEY = 'fdb_miniapp_bubble_pos_v1';

function getSafeAreaInsets(el?: HTMLElement | null): { top: number; right: number; bottom: number; left: number } {
  if (typeof window === 'undefined') {
    return { top: 0, right: 0, bottom: 0, left: 0 };
  }
  const parsePx = (v?: string) => {
    const n = parseFloat(v || '0');
    return Number.isFinite(n) && n > 0 ? n : 0;
  };
  let top = 0;
  let right = 0;
  let bottom = 0;
  let left = 0;
  if (el) {
    const cs = window.getComputedStyle(el);
    top = parsePx(cs.scrollMarginTop);
    right = parsePx(cs.scrollMarginRight);
    bottom = parsePx(cs.scrollMarginBottom);
    left = parsePx(cs.scrollMarginLeft);
  }
  const vv = window.visualViewport;
  if (vv) {
    top = Math.max(top, Math.max(0, vv.offsetTop));
    left = Math.max(left, Math.max(0, vv.offsetLeft));
    bottom = Math.max(bottom, Math.max(0, window.innerHeight - (vv.offsetTop + vv.height)));
    right = Math.max(right, Math.max(0, window.innerWidth - (vv.offsetLeft + vv.width)));
  }
  return { top, right, bottom, left };
}

function clampPos(x: number, y: number, width: number, height: number, el?: HTMLElement | null): BubblePos {
  const vw = typeof window !== 'undefined' ? window.innerWidth : 1024;
  const vh = typeof window !== 'undefined' ? window.innerHeight : 768;
  const insets = getSafeAreaInsets(el);
  const mobileBottomClearance = vw <= MOBILE_VIEWPORT_MAX_WIDTH ? MOBILE_BOTTOM_COMPOSER_CLEARANCE : 0;
  const minX = EDGE_MARGIN + insets.left;
  const minY = EDGE_MARGIN + insets.top;
  const maxX = Math.max(minX, vw - width - EDGE_MARGIN - insets.right);
  const maxY = Math.max(minY, vh - height - EDGE_MARGIN - insets.bottom - mobileBottomClearance);
  return {
    x: Math.min(Math.max(minX, x), maxX),
    y: Math.min(Math.max(minY, y), maxY),
  };
}

function snapToHorizontalEdge(x: number, y: number, width: number, height: number, el?: HTMLElement | null): BubblePos {
  const vw = typeof window !== 'undefined' ? window.innerWidth : 1024;
  const insets = getSafeAreaInsets(el);
  const minX = EDGE_MARGIN + insets.left;
  const maxX = Math.max(minX, vw - width - EDGE_MARGIN - insets.right);
  const clamped = clampPos(x, y, width, height, el);
  const centerX = clamped.x + width / 2;
  const targetX = centerX < vw / 2 ? minX : maxX;
  return { x: targetX, y: clamped.y };
}

function loadInitialPos(): BubblePos {
  const vw = typeof window !== 'undefined' ? window.innerWidth : 1024;
  const vh = typeof window !== 'undefined' ? window.innerHeight : 768;
  try {
    const raw = sessionStorage.getItem(POS_STORAGE_KEY);
    if (raw) {
      const parsed = JSON.parse(raw) as Partial<BubblePos>;
      if (typeof parsed.x === 'number' && typeof parsed.y === 'number') {
        return snapToHorizontalEdge(parsed.x, parsed.y, DEFAULT_PILL_WIDTH, DEFAULT_PILL_HEIGHT);
      }
    }
  } catch {
    // ignore storage errors
  }
  const defaultYRatio = vw <= MOBILE_VIEWPORT_MAX_WIDTH ? 0.58 : 0.68;
  return snapToHorizontalEdge(
    vw - DEFAULT_PILL_WIDTH - EDGE_MARGIN,
    Math.round(vh * defaultYRatio),
    DEFAULT_PILL_WIDTH,
    DEFAULT_PILL_HEIGHT,
  );
}

const MinimizedBrowserModal = ({
  activeTabBot, activeWebAppName, activeWebPage, browser, isMinimizedState, isScreenLocked,
}: StateProps) => {
  const {
    changeBrowserModalState,
    closeBrowserModal,
  } = getActions();

  const lang = useLang();
  const bubbleRef = useRef<HTMLDivElement>();
  const [pos, setPos] = useState<BubblePos>(loadInitialPos);
  const [isDragging, setIsDragging] = useState(false);

  const dragStateRef = useRef<{
    pointerId: number;
    startClientX: number;
    startClientY: number;
    originX: number;
    originY: number;
    hasMoved: boolean;
  } | undefined>(undefined);

  const openedTabsValues = useMemo(() => {
    return Object.values(browser.openedTabs);
  }, [browser.openedTabs]);

  const openedTabsCount = openedTabsValues.length;

  const peers = useMemo(() => {
    if (!openedTabsCount) return [];

    const global = getGlobal();
    const activeTabBotId = activeTabBot?.id;
    const openedApps = unique([
      activeTabBotId,
      ...openedTabsValues.map((tab) => (tab.type === 'webApp' ? tab.webApp.botId : undefined)),
    ]);
    return openedApps.map((id) => id && selectUser(global, id)).filter(Boolean).slice(0, 2);
  }, [openedTabsCount, activeTabBot, openedTabsValues]);

  // Snap to actual rendered width and safe-area insets on mount and viewport resize
  useEffect(() => {
    if (!isMinimizedState || isScreenLocked) return undefined;

    const reSnap = () => {
      const el = bubbleRef.current;
      const rect = el?.getBoundingClientRect();
      const width = rect?.width || DEFAULT_PILL_WIDTH;
      const height = rect?.height || DEFAULT_PILL_HEIGHT;
      setPos((prev) => snapToHorizontalEdge(prev.x, prev.y, width, height, el));
    };

    const raf = requestAnimationFrame(reSnap);
    window.addEventListener('resize', reSnap);
    window.visualViewport?.addEventListener('resize', reSnap);
    return () => {
      cancelAnimationFrame(raf);
      window.removeEventListener('resize', reSnap);
      window.visualViewport?.removeEventListener('resize', reSnap);
    };
  }, [isMinimizedState, isScreenLocked, openedTabsCount, activeWebAppName]);

  const handleCloseClick = useLastCallback((e: React.MouseEvent<HTMLButtonElement>) => {
    e.stopPropagation();
    e.preventDefault();
    closeBrowserModal();
  });

  const handleClosePointerDown = useLastCallback((e: React.PointerEvent<HTMLButtonElement>) => {
    e.stopPropagation();
  });

  const handlePointerDown = useLastCallback((e: React.PointerEvent<HTMLDivElement>) => {
    if (e.button !== 0 && e.pointerType === 'mouse') return;
    const target = e.target as HTMLElement | null;
    if (target?.closest('[data-bubble-close="true"]')) return;

    e.preventDefault();
    e.currentTarget.setPointerCapture(e.pointerId);
    dragStateRef.current = {
      pointerId: e.pointerId,
      startClientX: e.clientX,
      startClientY: e.clientY,
      originX: pos.x,
      originY: pos.y,
      hasMoved: false,
    };
    setIsDragging(false);
  });

  const handlePointerMove = useLastCallback((e: React.PointerEvent<HTMLDivElement>) => {
    const drag = dragStateRef.current;
    if (!drag || drag.pointerId !== e.pointerId) return;

    const dx = e.clientX - drag.startClientX;
    const dy = e.clientY - drag.startClientY;

    if (!drag.hasMoved && Math.hypot(dx, dy) >= DRAG_THRESHOLD_PX) {
      drag.hasMoved = true;
      setIsDragging(true);
    }

    if (drag.hasMoved) {
      const el = bubbleRef.current;
      const rect = el?.getBoundingClientRect();
      const width = rect?.width || DEFAULT_PILL_WIDTH;
      const height = rect?.height || DEFAULT_PILL_HEIGHT;
      setPos(clampPos(drag.originX + dx, drag.originY + dy, width, height, el));
    }
  });

  const finishPointerInteraction = useLastCallback((e: React.PointerEvent<HTMLDivElement>, cancelled: boolean) => {
    const drag = dragStateRef.current;
    if (!drag || drag.pointerId !== e.pointerId) return;

    dragStateRef.current = undefined;
    try {
      if (e.currentTarget.hasPointerCapture(e.pointerId)) {
        e.currentTarget.releasePointerCapture(e.pointerId);
      }
    } catch {
      // ignore
    }

    const wasDragged = drag.hasMoved;
    setIsDragging(false);

    if (wasDragged) {
      const el = bubbleRef.current;
      const rect = el?.getBoundingClientRect();
      const width = rect?.width || DEFAULT_PILL_WIDTH;
      const height = rect?.height || DEFAULT_PILL_HEIGHT;
      const dx = e.clientX - drag.startClientX;
      const dy = e.clientY - drag.startClientY;
      const snapped = snapToHorizontalEdge(drag.originX + dx, drag.originY + dy, width, height, el);
      setPos(snapped);
      try {
        sessionStorage.setItem(POS_STORAGE_KEY, JSON.stringify(snapped));
      } catch {
        // ignore
      }
      return;
    }

    if (!cancelled) {
      changeBrowserModalState({ state: browser.prevModalState || 'maximized' });
    }
  });

  const handlePointerUp = useLastCallback((e: React.PointerEvent<HTMLDivElement>) => {
    finishPointerInteraction(e, false);
  });

  const handlePointerCancel = useLastCallback((e: React.PointerEvent<HTMLDivElement>) => {
    finishPointerInteraction(e, true);
  });

  const handleKeyDown = useLastCallback((e: React.KeyboardEvent<HTMLDivElement>) => {
    const target = e.target as HTMLElement | null;
    if (target?.closest('[data-bubble-close="true"]')) return;
    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault();
      changeBrowserModalState({ state: browser.prevModalState || 'maximized' });
    }
  });

  if (!isMinimizedState || isScreenLocked) return undefined;

  const activeName = activeWebAppName || activeTabBot?.firstName || getWebPageTitle(activeWebPage) || '小程序';

  return (
    <Portal>
      <div
        ref={bubbleRef}
        className={buildClassName(
          styles.floatingBubble,
          isDragging && styles.dragging,
        )}
        style={`left: ${pos.x}px; top: ${pos.y}px;`}
        role="button"
        tabIndex={0}
        aria-label={`恢复小程序：${activeName}`}
        title={`点击恢复「${activeName}」，按住可拖动贴边`}
        onPointerDown={handlePointerDown}
        onPointerMove={handlePointerMove}
        onPointerUp={handlePointerUp}
        onPointerCancel={handlePointerCancel}
        onKeyDown={handleKeyDown}
      >
        <span className={styles.liveDot} aria-hidden="true" />
        {peers.length ? (
          <AvatarList className={styles.avatars} size="mini" peers={peers} />
        ) : (
          <div className={styles.browserIcon}>
            <Icon name="boost" />
          </div>
        )}
        <div className={styles.titleBlock}>
          <span className={styles.title}>{activeName}</span>
          {openedTabsCount > 1 && (
            <span className={styles.countBadge}>{`+${openedTabsCount - 1}`}</span>
          )}
        </div>
        <button
          type="button"
          data-bubble-close="true"
          className={styles.closeBtn}
          aria-label={lang('Close')}
          title="关闭小程序"
          onPointerDown={handleClosePointerDown}
          onClick={handleCloseClick}
        >
          <svg width="10" height="10" viewBox="0 0 12 12" fill="none" aria-hidden="true">
            <path
              d="M2.5 2.5L9.5 9.5M9.5 2.5L2.5 9.5"
              stroke="currentColor"
              stroke-width="1.8"
              stroke-linecap="round"
            />
          </svg>
        </button>
      </div>
    </Portal>
  );
};

export default memo(withGlobal(
  (global): Complete<StateProps> => {
    const tabState = selectTabState(global);
    const browser = selectTabBrowserState(tabState);
    const activeTab = browser.activeTabKey ? browser.openedTabs[browser.activeTabKey] : undefined;

    const botId = activeTab?.type === 'webApp' ? activeTab.webApp.botId : undefined;
    const activeWebAppName = activeTab?.type === 'webApp' ? activeTab.webApp.appName : undefined;
    const activeWebPage = activeTab?.type === 'instantView'
      ? selectFullWebPage(global, activeTab.webPageId) : undefined;
    const isMinimizedState = browser.modalState === 'minimized';
    const activeTabBot = botId ? selectUser(global, botId) : undefined;
    const isScreenLocked = Boolean(global.passcode?.isScreenLocked);

    return {
      activeTabBot,
      activeWebAppName,
      activeWebPage,
      browser,
      isMinimizedState,
      isScreenLocked,
    };
  },
)(MinimizedBrowserModal));

function getWebPageTitle(webPage?: ApiWebPageFull) {
  return webPage?.title || webPage?.siteName || webPage?.displayUrl;
}
