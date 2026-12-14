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

/**
 * Returns true when a keyboard event is part of an active CJK / IME composition session.
 * Guards Enter-to-send / Enter-to-submit handlers across Chrome, Safari, Firefox, and WebKit/WKWebView
 * where `keyCode === 229` or `key === 'Process'` can fire even when `isComposing` has already flipped to false.
 */
export function isImeEvent(e: KeyboardLikeEvent | undefined | null): boolean {
  if (!e) return false;
  const ev = e as {
    isComposing?: boolean;
    key?: string;
    keyCode?: number;
    which?: number;
    nativeEvent?: { isComposing?: boolean; key?: string; keyCode?: number; which?: number };
  };
  const native = ev.nativeEvent;
  return Boolean(
    ev.isComposing
    || native?.isComposing
    || ev.key === 'Process'
    || native?.key === 'Process'
    || ev.keyCode === 229
    || ev.which === 229
    || native?.keyCode === 229
    || native?.which === 229,
  );
}
