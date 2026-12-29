import { getActions } from '../global';

import type { CallbackAction } from '../global/types';

const callbacks = new Map<string, number>();

// TODO Pass callbacks to the master tab. Sync them on master change
export default function requestActionTimeout(action: CallbackAction, timeout: number) {
  const name = action.action;
  clearTimeout(callbacks.get(name));
  callbacks.delete(name);
  if (!Number.isFinite(timeout) || timeout <= 0) {
    return;
  }
  const safeTimeout = Math.min(timeout, 2147483647);
  const timerId = window.setTimeout(() => {
    // @ts-expect-error -- No idea how to properly type this
    getActions()[name](action.payload);
  }, safeTimeout);
  callbacks.set(name, timerId);
}
