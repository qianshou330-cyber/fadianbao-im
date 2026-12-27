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
import {
  dispatchFdbMethod,
  registerMasterCommitBarrier,
  settleAllMasterCommitBarriers,
  settleMasterCommitBarrier,
} from './methods';

type EnsurePromise<T> = Promise<Awaited<T>>;

type RequestState = {
  messageId: string;
  resolve: AnyToVoidFunction;
  reject: AnyToVoidFunction;
  callback?: AnyToVoidFunction;
  onAborted?: () => void;
};

type TaggedProgressCallback = ApiOnProgress & {
  __masterMessageId?: string;
  __isTeardownCancel?: boolean;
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
let isApiClosed = false;
let updateCallback: OnApiUpdate | undefined;
let connectorCloseEpoch = 0;

const requestStates = new Map<string, RequestState>();
const requestStatesByCallback = new Map<AnyToVoidFunction, RequestState>();
const masterProgressCallbacks = new Map<string, ApiOnProgress>();
const activeLocalProgressCallbacks = new Set<ApiOnProgress>();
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
    const pendingStates = [...requestStates.values()];
    requestStates.clear();
    requestStatesByCallback.clear();
    pendingStates.forEach(({ onAborted, resolve }) => {
      try {
        onAborted?.();
      } catch {
        // ignore abort callback errors during promotion
      }
      resolve(undefined);
    });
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
  isApiClosed = false;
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
  isApiClosed = false;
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
  connectorCloseEpoch += 1;
  isApiClosed = true;
  isInited = false;
  if (!isMasterTab && channel) {
    const secondaryCallbacks = [...requestStatesByCallback.keys()];
    secondaryCallbacks.forEach((cb) => {
      const progressCb = cb as ApiOnProgress;
      progressCb.isCanceled = true;
      if (!progressCb.abortController && typeof AbortController !== 'undefined') {
        progressCb.abortController = new AbortController();
      }
    });
    secondaryCallbacks.forEach((cb) => {
      try {
        (cb as ApiOnProgress).abortController?.abort();
      } catch {
        // ignore abort listener errors during teardown
      }
    });
    const pendingMessageIds = Array.from(requestStates.keys());
    if (pendingMessageIds.length > 0) {
      try {
        channel.postMessage({
          type: 'cancelApiProgressBatch',
          token: getCurrentTabId(),
          messageIds: pendingMessageIds,
        });
      } catch {
        // ignore broadcast errors during teardown
      }
    }
  }
  const pendingStates = [...requestStates.values()];
  requestStates.clear();
  requestStatesByCallback.clear();
  pendingStates.forEach(({ onAborted, resolve }) => {
    try {
      onAborted?.();
    } catch {
      // ignore abort callback errors during teardown
    }
    resolve(undefined);
  });
  if (masterProgressCallbacks.size > 0) {
    cancelApiProgressBatchMaster(Array.from(masterProgressCallbacks.keys()));
  }
  const localCallbacks = Array.from(activeLocalProgressCallbacks);
  activeLocalProgressCallbacks.clear();
  localCallbacks.forEach((cb) => {
    cb.isCanceled = true;
    (cb as TaggedProgressCallback).__isTeardownCancel = true;
    if (!cb.abortController && typeof AbortController !== 'undefined') {
      cb.abortController = new AbortController();
    }
  });
  localCallbacks.forEach((cb) => {
    try {
      cb.abortController?.abort();
    } catch {
      // ignore abort listener errors during teardown
    }
  });
  settleAllMasterCommitBarriers();
  const queuedRequests = apiRequestsQueue;
  apiRequestsQueue = [];
  queuedRequests.forEach(({ fnName, args, deferred }) => {
    if (fnName === 'sendMessage' || fnName === 'sendApiMessage') {
      const sendParams = args[0] && typeof args[0] === 'object'
        ? (args[0] as { onSendSettled?: unknown; onSendAborted?: unknown; commitBarrierId?: unknown })
        : undefined;
      if (typeof sendParams?.commitBarrierId === 'string' && sendParams.commitBarrierId) {
        settleMasterCommitBarrier(sendParams.commitBarrierId);
      }
      if (typeof sendParams?.onSendAborted === 'function') {
        try {
          (sendParams.onSendAborted as () => void)();
        } catch {
          // ignore abort callback errors during teardown
        }
      }
      if (typeof sendParams?.onSendSettled === 'function') {
        (sendParams.onSendSettled as () => void)();
      }
      const maybeCb = args.length > 0 && typeof args[args.length - 1] === 'function'
        ? (args[args.length - 1] as ApiOnProgress)
        : undefined;
      if (maybeCb) {
        maybeCb.isCanceled = true;
        if (!maybeCb.abortController && typeof AbortController !== 'undefined') {
          maybeCb.abortController = new AbortController();
        }
        maybeCb.abortController?.abort();
      }
    }
    deferred.resolve(undefined);
  });
  return true;
}

export function getConnectorCloseEpoch(): number {
  return connectorCloseEpoch;
}

export function isConnectorApiClosed(): boolean {
  return isApiClosed;
}

export function markConnectorApiReopening(): void {
  isApiClosed = false;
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
  const closeEpoch = connectorCloseEpoch;
  if (!channel) {
    return callApiLocal(fnName, ...(rawArgs as MethodArgs<T>));
  }

  const isSendMessageCall = fnName === 'sendMessage' || fnName === 'sendApiMessage';
  const isSendMessageLocalCall = fnName === 'sendMessageLocal';
  const callArgs = [...rawArgs];
  let callback: AnyToVoidFunction | undefined;
  let withCallback = false;

  if (callArgs.length > 0 && typeof callArgs[callArgs.length - 1] === 'function') {
    withCallback = true;
    callback = callArgs.pop() as AnyToVoidFunction;
  }

  let rawWaitBeforeSend: Promise<void> | undefined;
  let onSendSettled: (() => void) | undefined;
  let onSendAborted: (() => void) | undefined;
  let hasCommitBarrierWaitId = false;

  if (
    (isSendMessageCall || isSendMessageLocalCall)
    && callArgs.length > 0
    && callArgs[0]
    && typeof callArgs[0] === 'object'
  ) {
    const sendParams = callArgs[0] as Record<string, any>;
    if (
      'waitBeforeSend' in sendParams
      || 'onSendSettled' in sendParams
      || 'onSendAborted' in sendParams
      || (isSendMessageLocalCall && ('commitBarrierId' in sendParams || 'commitBarrierWaitId' in sendParams))
    ) {
      const {
        waitBeforeSend: extractedWait,
        onSendSettled: extractedSettled,
        onSendAborted: extractedAborted,
        commitBarrierId,
        commitBarrierWaitId,
        ...restParams
      } = sendParams;
      if (extractedWait) {
        rawWaitBeforeSend = Promise.resolve(extractedWait).catch(() => undefined);
      }
      if (isSendMessageCall && typeof extractedSettled === 'function') {
        onSendSettled = extractedSettled;
      }
      if (isSendMessageCall && typeof extractedAborted === 'function') {
        onSendAborted = extractedAborted;
      }
      if (isSendMessageCall) {
        const cloneableParams: Record<string, any> = { ...restParams };
        if (commitBarrierId !== undefined) {
          cloneableParams.commitBarrierId = commitBarrierId;
        }
        if (commitBarrierWaitId !== undefined) {
          cloneableParams.commitBarrierWaitId = commitBarrierWaitId;
        }
        hasCommitBarrierWaitId = Boolean(commitBarrierWaitId);
        callArgs[0] = cloneableParams;
      } else {
        callArgs[0] = restParams;
      }
    }
  }

  let settled = false;
  const settleOnce = () => {
    if (!settled) {
      settled = true;
      onSendSettled?.();
    }
  };
  let abortedNotified = false;
  const notifyAbortedOnce = onSendAborted
    ? () => {
      if (!abortedNotified) {
        abortedNotified = true;
        onSendAborted?.();
      }
    }
    : undefined;

  const dispatchToMaster = (): Promise<any> => {
    const messageId = generateUniqueId();
    const requestState = {
      messageId,
      callback,
      onAborted: notifyAbortedOnce,
    } as RequestState;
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
        settleOnce();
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
      const fallbackArgs = [...callArgs];
      if (isSendMessageCall && fallbackArgs[0] && typeof fallbackArgs[0] === 'object') {
        fallbackArgs[0] = {
          ...(fallbackArgs[0] as Record<string, any>),
          ...(rawWaitBeforeSend ? { waitBeforeSend: rawWaitBeforeSend } : {}),
          ...(onSendSettled ? { onSendSettled: settleOnce } : {}),
          ...(notifyAbortedOnce ? { onSendAborted: notifyAbortedOnce } : {}),
        };
      }
      if (callback) {
        fallbackArgs.push(callback);
      }
      return callApiLocal(fnName, ...(fallbackArgs as MethodArgs<T>)).finally(settleOnce);
    }

    return promise;
  };

  if (isSendMessageCall && rawWaitBeforeSend && !hasCommitBarrierWaitId) {
    return rawWaitBeforeSend.then(() => {
      if (
        connectorCloseEpoch !== closeEpoch
        || (callback as ApiOnProgress | undefined)?.isCanceled
        || (callback as ApiOnProgress | undefined)?.abortController?.signal.aborted
      ) {
        notifyAbortedOnce?.();
        settleOnce();
        return undefined;
      }
      if (isMasterTab) {
        const localArgs = [...callArgs];
        if (localArgs[0] && typeof localArgs[0] === 'object') {
          localArgs[0] = {
            ...(localArgs[0] as Record<string, any>),
            ...(onSendSettled ? { onSendSettled: settleOnce } : {}),
            ...(notifyAbortedOnce ? { onSendAborted: notifyAbortedOnce } : {}),
          };
        }
        if (callback) {
          localArgs.push(callback);
        }
        return callApi(fnName, ...(localArgs as MethodArgs<T>)).finally(settleOnce);
      }
      return dispatchToMaster();
    });
  }

  return dispatchToMaster();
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
  if (onProgress) {
    activeLocalProgressCallbacks.add(onProgress);
  }

  const name = String(fnName);
  let commitBarrierId: string | undefined;
  if (
    (name === 'sendMessage' || name === 'sendApiMessage')
    && callArgs[0]
    && typeof callArgs[0] === 'object'
  ) {
    const sendParams = callArgs[0] as Record<string, any>;
    if (typeof sendParams.commitBarrierId === 'string' && sendParams.commitBarrierId) {
      commitBarrierId = sendParams.commitBarrierId;
      const commitBarrierWaitId = typeof sendParams.commitBarrierWaitId === 'string' && sendParams.commitBarrierWaitId
        ? sendParams.commitBarrierWaitId
        : undefined;
      registerMasterCommitBarrier(commitBarrierId, commitBarrierWaitId);
    }
  }

  const cleanup = () => {
    if (masterMessageId) {
      masterProgressCallbacks.delete(masterMessageId);
    }
    if (onProgress) {
      activeLocalProgressCallbacks.delete(onProgress);
    }
    if (commitBarrierId) {
      settleMasterCommitBarrier(commitBarrierId);
    }
  };

  let promise: Promise<any>;
  try {
    promise = dispatchFdbMethod(name, callArgs, onProgress);
  } catch (err) {
    cleanup();
    return Promise.reject(err);
  }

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

export function cancelApiProgressBatchMaster(messageIds: string[]) {
  if (!messageIds.length) return;
  const callbacks: TaggedProgressCallback[] = [];
  // Pass 1 (synchronous across all messageIds): mark every pending handle canceled BEFORE any abort fires
  // so settling an upstream item's commit barrier in a microtask can never unblock a downstream item.
  messageIds.forEach((messageId) => {
    const cb = masterProgressCallbacks.get(messageId) as TaggedProgressCallback | undefined;
    if (cb) {
      cb.isCanceled = true;
      cb.__isTeardownCancel = true;
      callbacks.push(cb);
    }
  });
  // Pass 2 (synchronous across all messageIds): detach handles and abort AbortControllers.
  messageIds.forEach((messageId) => {
    masterProgressCallbacks.delete(messageId);
  });
  callbacks.forEach((cb) => {
    if (!cb.abortController && typeof AbortController !== 'undefined') {
      cb.abortController = new AbortController();
    }
    try {
      cb.abortController?.abort();
    } catch {
      // ignore abort listener errors during batch teardown
    }
  });
}

export function handleMethodResponse(data: {
  token?: number;
  messageId: string;
  response?: any;
  isAborted?: boolean;
  error?: Pick<ApiError, 'message' | 'code' | 'hasErrorKey'> | { message?: string; code?: number | string };
}) {
  if (data.token !== undefined && data.token !== getCurrentTabId()) return;
  const requestState = requestStates.get(data.messageId);
  if (requestState) {
    if (data.isAborted) {
      try {
        requestState.onAborted?.();
      } catch {
        // ignore abort callback errors
      }
    }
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
