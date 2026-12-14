import type React from '../lib/teact/teact';

type KeyboardLikeEvent =
  | KeyboardEvent
  | React.KeyboardEvent<HTMLElement>
  | {
    isComposing?: boolean;
    key?: string;
    keyCode?: number;
    which?: number;
    nativeEvent?: { isComposing?: boolean; key?: string; keyCode?: number; which?: number };
  };

const POST_COMPOSITION_ENTER_GUARD_MS = 80;

let isGlobalComposing = false;
let lastCompositionEndAt = 0;
let isGlobalCompositionListenerAttached = false;

function handleGlobalCompositionStart() {
  isGlobalComposing = true;
}

function handleGlobalCompositionEnd() {
  isGlobalComposing = false;
  lastCompositionEndAt = Date.now();
}

function handleGlobalBlur() {
  isGlobalComposing = false;
}

function ensureGlobalCompositionListeners() {
  if (isGlobalCompositionListenerAttached || typeof document === 'undefined') {
    return;
  }
  isGlobalCompositionListenerAttached = true;
  document.addEventListener('compositionstart', handleGlobalCompositionStart, true);
  document.addEventListener('compositionend', handleGlobalCompositionEnd, true);
  document.addEventListener('blur', handleGlobalBlur, true);
}

ensureGlobalCompositionListeners();

/**
 * Records a `compositionend` event timestamp explicitly (also tracked globally via capture listeners).
 */
export function markCompositionEnd() {
  isGlobalComposing = false;
  lastCompositionEndAt = Date.now();
}

/**
 * Detects Safari / WKWebView post-`compositionend` stray Enter keydown events that fire
 * with `isComposing === false` within 80ms after CJK IME commit.
 */
export function isRecentCompositionEndEnter(e: KeyboardLikeEvent | undefined | null): boolean {
  if (!e) return false;
  ensureGlobalCompositionListeners();
  const ev = e as {
    isComposing?: boolean;
    key?: string;
    keyCode?: number;
    which?: number;
    nativeEvent?: { isComposing?: boolean; key?: string; keyCode?: number; which?: number };
  };
  const native = ev.nativeEvent;
  if (ev.isComposing || native?.isComposing) {
    return false;
  }
  const key = ev.key ?? native?.key;
  const keyCode = ev.keyCode ?? native?.keyCode ?? ev.which ?? native?.which;
  const isEnter = key === 'Enter' || keyCode === 13;
  if (!isEnter) return false;
  return lastCompositionEndAt > 0 && (Date.now() - lastCompositionEndAt) <= POST_COMPOSITION_ENTER_GUARD_MS;
}

/**
 * Returns true when a keyboard event is part of an active CJK / IME composition session
 * or an Enter keydown immediately following `compositionend` (<= 80ms) on Safari/WKWebView.
 * Guards Enter-to-send / Enter-to-submit handlers across Chrome, Safari, Firefox, and WebKit/WKWebView
 * where `keyCode === 229` or `key === 'Process'` can fire even when `isComposing` has already flipped to false.
 */
export function isImeEvent(e: KeyboardLikeEvent | undefined | null): boolean {
  if (!e) return false;
  ensureGlobalCompositionListeners();
  const ev = e as {
    isComposing?: boolean;
    key?: string;
    keyCode?: number;
    which?: number;
    nativeEvent?: { isComposing?: boolean; key?: string; keyCode?: number; which?: number };
  };
  const native = ev.nativeEvent;
  return Boolean(
    isGlobalComposing
    || ev.isComposing
    || native?.isComposing
    || ev.key === 'Process'
    || native?.key === 'Process'
    || ev.keyCode === 229
    || ev.which === 229
    || native?.keyCode === 229
    || native?.which === 229
    || isRecentCompositionEndEnter(e),
  );
}
