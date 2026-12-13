// Drop-in replacement for `src/api/gramjs/worker/connector.ts`
// Routes ALL official Telegram Web A `initApi` / `callApi` calls directly to FaDianBao Go v3.0 backend
// with zero MTProto worker and zero external connection to telegram.org.
import type { ApiInitialArgs, ApiOnProgress, OnApiUpdate } from '../types';
import type { LocalDb } from '../gramjs/localDb';
import type { MethodArgs, MethodResponse, Methods } from '../gramjs/methods/types';

import { FdbApiError, fdbClient } from './client';
import { dispatchFdbMethod } from './methods';

type EnsurePromise<T> = Promise<Awaited<T>>;

const AUTH_METHOD_NAMES = new Set([
  'provideAuthPhoneNumber',
  'provideAuthCode',
  'provideAuthPassword',
  'provideAuthRegistration',
  'provideAuthQrCode',
  'resendAuthCode',
  'restartAuth',
  'restartAuthWithQr',
]);

let isInited = false;
let updateCallback: OnApiUpdate | undefined;

export function initApi(onUpdate: OnApiUpdate, _initialArgs: ApiInitialArgs) {
  updateCallback = onUpdate;
  fdbClient.setUpdateHandler(onUpdate);
  isInited = true;
  return fdbClient.bootstrapSession();
}

export function initReadOnlyApi(onUpdate: OnApiUpdate) {
  updateCallback = onUpdate;
  return fdbClient.hydrateReadOnlySession(onUpdate);
}

export async function closeApi(shouldClearLocalDb: boolean) {
  fdbClient.disconnectWS();
  if (shouldClearLocalDb) {
    fdbClient.clearAuthStorage();
  }
  isInited = false;
  return true;
}

export async function reconnectApi() {
  if (fdbClient.isAuthenticated()) {
    fdbClient.connectWS();
  } else {
    updateCallback?.({ '@type': 'requestReconnectApi' });
  }
}

export function callApi<T extends keyof Methods>(
  fnName: T,
  ...args: MethodArgs<T>
): EnsurePromise<MethodResponse<T>> {
  fdbClient.syncFromStorageIfNeeded();
  let onProgress: ApiOnProgress | undefined;
  const callArgs: any[] = [...args];
  if (typeof callArgs[callArgs.length - 1] === 'function') {
    onProgress = callArgs.pop() as ApiOnProgress;
    if (!onProgress.abortController && typeof AbortController !== 'undefined') {
      onProgress.abortController = new AbortController();
    }
    if (onProgress.isCanceled) {
      onProgress.abortController?.abort();
    }
  }

  const name = String(fnName);
  const promise = dispatchFdbMethod(name, callArgs, onProgress);
  if (AUTH_METHOD_NAMES.has(name)) {
    return promise as EnsurePromise<MethodResponse<T>>;
  }
  return promise.catch((err: unknown) => {
    if (
      err instanceof FdbApiError
      && (err.status === 401 || err.code === 'ACCOUNT_FROZEN' || err.code === 'ACCOUNT_BANNED')
    ) {
      // Session expiry / ban has already invoked forceLocalSignOut and displayed auth notice.
      // Return undefined gracefully to avoid uncaught Promise rejections / pageerror storms.
      return undefined;
    }
    const msg = err instanceof Error ? err.message : String(err || '');
    if (msg.includes('登录已过期') || msg.includes('登录状态已失效')) {
      return undefined;
    }
    throw err;
  }) as EnsurePromise<MethodResponse<T>>;
}

export function callApiLocal<T extends keyof Methods>(
  fnName: T,
  ...args: MethodArgs<T>
): EnsurePromise<MethodResponse<T>> {
  return callApi(fnName, ...args);
}

export function cancelApiProgress(progressCallback: ApiOnProgress) {
  progressCallback.isCanceled = true;
  if (!progressCallback.abortController && typeof AbortController !== 'undefined') {
    progressCallback.abortController = new AbortController();
  }
  progressCallback.abortController?.abort();
}

export function cancelApiProgressMaster(_messageId: string) {
  // no-op in direct connector
}

export function handleMethodResponse(_data: any) {
  // no-op in direct connector
}

export function handleMethodCallback(_data: any) {
  // no-op in direct connector
}

export function updateLocalDb(_name: keyof LocalDb, _prop: string, _value: any) {
  // no-op in direct connector
}

export function updateFullLocalDb(_initial: LocalDb) {
  // no-op in direct connector
}

export function setShouldEnableDebugLog(_value: boolean) {
  return Promise.resolve(isInited);
}
