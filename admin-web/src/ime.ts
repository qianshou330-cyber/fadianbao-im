import type React from 'react';

type KeyboardLikeEvent =
  | KeyboardEvent
  | React.KeyboardEvent<HTMLElement>
  | {
      isComposing?: boolean;
      keyCode?: number;
      which?: number;
      nativeEvent?: { isComposing?: boolean; keyCode?: number; which?: number };
    };

/**
 * Returns true when a keyboard event originates from an active CJK / IME composition session.
 */
export function isImeEvent(e: KeyboardLikeEvent | undefined | null): boolean {
  if (!e) return false;
  const ev = e as {
    isComposing?: boolean;
    keyCode?: number;
    which?: number;
    nativeEvent?: { isComposing?: boolean; keyCode?: number; which?: number };
  };
  const native = ev.nativeEvent;
  return Boolean(
    ev.isComposing ||
      native?.isComposing ||
      ev.keyCode === 229 ||
      ev.which === 229 ||
      native?.keyCode === 229 ||
      native?.which === 229,
  );
}
