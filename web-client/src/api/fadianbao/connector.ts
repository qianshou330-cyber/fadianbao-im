// Drop-in replacement for `src/api/gramjs/worker/connector.ts`
// Routes ALL official Telegram Web A `initApi` / `callApi` calls directly to FaDianBao Go v3.0 backend
// with zero MTProto worker and zero external connection to telegram.org.
// Restores BroadcastChannel RPC forwarding for Secondary Tabs so Master Tab owns `idMap` / `mediaUrlRegistry` / WS.
import type { TypedBroadcastChannel } from '../../util/browser/multitab';
import type { LocalDb } from '../gramjs/localDb';
import type { MethodArgs, MethodResponse, Methods } from '../gramjs/methods/types';
import type { ApiError, ApiInitialArgs, ApiOnProgress, OnApiUpdate } from '../types';

import { IS_SCREEN_LOCKED_CACHE_KEY } from '../../config';
import { getGlobal } from '../../global';
import Deferred from '../../util/Deferred';
import { getCurrentTabId, subscribeToMasterChange } from '../../util/establishMultitabRole';
import generateUniqueId from '../../util/generateUniqueId';
import { DATA_BROADCAST_CHANNEL_NAME } from '../../util/multiaccount';
import { FdbApiError, fdbClient } from './client';
import { fdbFeatureFlags } from './featureFlags';
import { dispatchFdbMethod } from './methods';

type EnsurePromise<T> = Promise<Awaited<T>>;

type RequestState = {
  messageId: string;
  resolve: AnyToVoidFunction;
  reject: AnyToVoidFunction;
  callback?: AnyToVoidFunction;
};

type TaggedProgressCallback = ApiOnProgress & {
  __masterMessageId?: string;
};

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

const NO_QUEUE_BEFORE_INIT = new Set([
  'destroy',
  'disconnect',
  'broadcastLocalDbUpdateFull',
  ...AUTH_METHOD_NAMES,
]);

let isInited = false;
let isMasterTab = true;
let updateCallback: OnApiUpdate | undefined;

const requestStates = new Map<string, RequestState>();
const requestStatesByCallback = new Map<AnyToVoidFunction, RequestState>();
const masterProgressCallbacks = new Map<string, ApiOnProgress>();
let apiRequestsQueue: { fnName: keyof Methods; args: any[]; deferred: Deferred<any> }[] = [];

const channel = typeof BroadcastChannel !== 'undefined'
  ? (new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME) as TypedBroadcastChannel)
  : undefined;

function flushApiRequestsQueue(toMaster: boolean) {
  if (apiRequestsQueue.length === 0) return;
  const queued = apiRequestsQueue;
  apiRequestsQueue = [];
  queued.forEach((request) => {
    const promise = toMaster
      ? makeRequestToMaster(request.fnName, request.args)
      : callApiLocal(request.fnName, ...(request.args as MethodArgs<typeof request.fnName>));
    promise
      .then(request.deferred.resolve)
      .catch(request.deferred.reject);
  });
}

subscribeToMasterChange((isMasterTabNew) => {
  const wasMasterTab = isMasterTab;
  isMasterTab = isMasterTabNew;
  if (!isMasterTabNew) {
    isInited = false;
    flushApiRequestsQueue(true);
  } else if (!wasMasterTab) {
    // Promoted from Secondary Tab to Master Tab: settle pending RPCs targeting the previous master
    requestStates.forEach(({ resolve }) => resolve(undefined));
    requestStates.clear();
    requestStatesByCallback.clear();
  }
});

export function initApiOnMasterTab(initialArgs: ApiInitialArgs) {
  channel?.postMessage({
    type: 'initApi',
    token: getCurrentTabId(),
    initialArgs,
  });
}

export function callApiOnMasterTab(payload: {
  messageId: string;
  name: keyof Methods;
  args: MethodArgs<keyof Methods>;
  withCallback?: boolean;
}) {
  channel?.postMessage({
    type: 'callApi',
    token: getCurrentTabId(),
    ...payload,
  });
}

export function initApi(onUpdate: OnApiUpdate, initialArgs: ApiInitialArgs) {
  updateCallback = onUpdate;
  if (!isMasterTab && channel) {
    initApiOnMasterTab(initialArgs);
    return Promise.resolve();
  }

  fdbClient.setUpdateHandler(onUpdate);
  isInited = true;
  flushApiRequestsQueue(false);
  return fdbClient.bootstrapSession().finally(() => {
    try {
      channel?.postMessage({
        type: 'fdbFeatureFlagsSync',
        payload: fdbFeatureFlags.getSyncPayload(),
      });
    } catch {
      // ignore broadcast errors
    }
  });
}

export function initReadOnlyApi(onUpdate: OnApiUpdate) {
  updateCallback = onUpdate;
  return fdbClient.hydrateReadOnlySession(onUpdate);
}

export async function closeApi(shouldClearLocalDb: boolean) {
  fdbClient.disconnectWS();
  let isPasscodeLock = Boolean(getGlobal().passcode?.isScreenLocked);
  if (!isPasscodeLock) {
    try {
      isPasscodeLock = localStorage.getItem(IS_SCREEN_LOCKED_CACHE_KEY) === 'true';
    } catch {
      // ignore storage access errors
    }
  }
  if (isPasscodeLock) {
    fdbClient.clearInMemoryAuthState();
  } else if (shouldClearLocalDb) {
    fdbClient.clearAuthStorage();
  }
  isInited = false;
  requestStates.forEach(({ resolve }) => resolve(undefined));
  requestStates.clear();
  requestStatesByCallback.clear();
  masterProgressCallbacks.forEach((cb) => cancelApiProgress(cb));
  masterProgressCallbacks.clear();
  apiRequestsQueue.forEach(({ deferred }) => deferred.resolve(undefined));
  apiRequestsQueue = [];
  return true;
}

export async function reconnectApi() {
  if (!isMasterTab) return;
  if (fdbClient.isAuthenticated()) {
    fdbClient.connectWS();
  } else {
    updateCallback?.({ '@type': 'requestReconnectApi' });
  }
}

function makeRequestToMaster<T extends keyof Methods>(
  fnName: T,
  rawArgs: any[],
): Promise<any> {
  if (!channel) {
    return callApiLocal(fnName, ...(rawArgs as MethodArgs<T>));
  }

  const messageId = generateUniqueId();
  const callArgs = [...rawArgs];
  let callback: AnyToVoidFunction | undefined;
  let withCallback = false;

  if (callArgs.length > 0 && typeof callArgs[callArgs.length - 1] === 'function') {
    withCallback = true;
    callback = callArgs.pop() as AnyToVoidFunction;
  }

  const requestState = { messageId, callback } as RequestState;
  const promise = new Promise<any>((resolve, reject) => {
    requestState.resolve = resolve;
    requestState.reject = reject;
  });

  if (callback) {
    requestStatesByCallback.set(callback, requestState);
  }
  requestStates.set(messageId, requestState);

  promise
    .catch(() => undefined)
    .finally(() => {
      requestStates.delete(messageId);
      if (callback) {
        requestStatesByCallback.delete(callback);
      }
    });

  try {
    callApiOnMasterTab({
      messageId,
      name: fnName,
      args: callArgs as MethodArgs<keyof Methods>,
      ...(withCallback ? { withCallback: true } : {}),
    });
  } catch {
    // Non-cloneable payload fallback: clean up pending state and execute locally
    requestStates.delete(messageId);
    if (callback) {
      requestStatesByCallback.delete(callback);
    }
    return callApiLocal(fnName, ...(rawArgs as MethodArgs<T>));
  }

  return promise;
}

export function callApiLocal<T extends keyof Methods>(
  fnName: T,
  ...args: MethodArgs<T>
): EnsurePromise<MethodResponse<T>> {
  fdbClient.syncFromStorageIfNeeded();
  let onProgress: TaggedProgressCallback | undefined;
  const callArgs: any[] = [...args];
  if (callArgs.length > 0 && typeof callArgs[callArgs.length - 1] === 'function') {
    onProgress = callArgs.pop() as TaggedProgressCallback;
    if (!onProgress.abortController && typeof AbortController !== 'undefined') {
      onProgress.abortController = new AbortController();
    }
    if (onProgress.isCanceled) {
      onProgress.abortController?.abort();
    }
  }

  const masterMessageId = onProgress?.__masterMessageId;
  if (masterMessageId && onProgress) {
    masterProgressCallbacks.set(masterMessageId, onProgress);
  }

  const name = String(fnName);
  const promise = dispatchFdbMethod(name, callArgs, onProgress);
  const cleanup = () => {
    if (masterMessageId) {
      masterProgressCallbacks.delete(masterMessageId);
    }
  };

  if (AUTH_METHOD_NAMES.has(name)) {
    return promise.finally(cleanup) as EnsurePromise<MethodResponse<T>>;
  }
  return promise
    .catch((err: unknown) => {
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
    })
    .finally(cleanup) as EnsurePromise<MethodResponse<T>>;
}

export function callApi<T extends keyof Methods>(
  fnName: T,
  ...args: MethodArgs<T>
): EnsurePromise<MethodResponse<T>> {
  if (!isMasterTab && channel) {
    return makeRequestToMaster(fnName, args) as EnsurePromise<MethodResponse<T>>;
  }

  if (!isInited && isMasterTab && !NO_QUEUE_BEFORE_INIT.has(String(fnName))) {
    const deferred = new Deferred<any>();
    apiRequestsQueue.push({ fnName, args, deferred });
    return deferred.promise as EnsurePromise<MethodResponse<T>>;
  }

  return callApiLocal(fnName, ...args);
}

export function cancelApiProgress(progressCallback: ApiOnProgress) {
  progressCallback.isCanceled = true;
  if (!progressCallback.abortController && typeof AbortController !== 'undefined') {
    progressCallback.abortController = new AbortController();
  }
  progressCallback.abortController?.abort();

  const { messageId } = requestStatesByCallback.get(progressCallback) || {};
  if (!messageId) {
    return;
  }

  if (isMasterTab) {
    cancelApiProgressMaster(messageId);
  } else {
    channel?.postMessage({
      type: 'cancelApiProgress',
      token: getCurrentTabId(),
      messageId,
    });
  }
}

export function cancelApiProgressMaster(messageId: string) {
  const cb = masterProgressCallbacks.get(messageId);
  if (!cb) return;
  cb.isCanceled = true;
  if (!cb.abortController && typeof AbortController !== 'undefined') {
    cb.abortController = new AbortController();
  }
  cb.abortController?.abort();
  masterProgressCallbacks.delete(messageId);
}

export function handleMethodResponse(data: {
  token?: number;
  messageId: string;
  response?: any;
  error?: Pick<ApiError, 'message' | 'code' | 'hasErrorKey'> | { message?: string; code?: number | string };
}) {
  if (data.token !== undefined && data.token !== getCurrentTabId()) return;
  const requestState = requestStates.get(data.messageId);
  if (requestState) {
    if (data.error) {
      requestState.reject(data.error);
    } else {
      requestState.resolve(data.response);
    }
  }
}

export function handleMethodCallback(data: {
  token?: number;
  messageId: string;
  callbackArgs: any[];
}) {
  if (data.token !== undefined && data.token !== getCurrentTabId()) return;
  requestStates.get(data.messageId)?.callback?.(...data.callbackArgs);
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
