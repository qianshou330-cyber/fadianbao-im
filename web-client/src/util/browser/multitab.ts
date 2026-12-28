import { onFullyIdle } from '../../lib/teact/teact';
import { addCallback } from '../../lib/teact/teactn';
import { getActions, getGlobal, setGlobal } from '../../global';

import type { LocalDb } from '../../api/gramjs/localDb';
import type { MethodArgs, Methods } from '../../api/gramjs/methods/types';
import type { ApiInitialArgs, ApiOnProgress } from '../../api/types';
import type { GlobalState } from '../../global/types';

import { createMessageStore } from '../../global/reducers/messages';
import { selectTabState } from '../../global/selectors';
import {
  fdbFeatureFlags,
  type FdbFeatureSyncPayload,
} from '../../api/fadianbao/featureFlags';
import {
  registerMasterCommitBarrier,
  settleMasterCommitBarrier,
} from '../../api/fadianbao/methods';
import {
  callApiLocal,
  cancelApiProgressBatchMaster,
  cancelApiProgressMaster,
  getConnectorCloseEpoch,
  handleMethodCallback,
  handleMethodResponse,
  initApi,
  isConnectorApiClosed,
  updateFullLocalDb,
  updateLocalDb,
} from '../../api/gramjs';
import { deepDiff } from '../deepDiff';
import { deepMerge } from '../deepMerge';
import { getCurrentTabId, subscribeToTokenDied } from '../establishMultitabRole';
import { omit } from '../iteratees';
import {
  DATA_BROADCAST_CHANNEL_NAME,
  LOCAL_DB_BROADCAST_CHANNEL_NAME,
  MULTITAB_STORAGE_KEY,
} from '../multiaccount';

type BroadcastChannelRefreshLangpack = {
  type: 'langpackRefresh';
  langCode: string;
};

type BroadcastChannelFeatureFlagsSync = {
  type: 'fdbFeatureFlagsSync';
  payload: FdbFeatureSyncPayload;
};

type BroadcastChannelRequestGlobal = {
  type: 'requestGlobal';
  token?: number;
  appVersion: string;
};

type BroadcastChannelGlobalUpdate = {
  type: 'globalUpdate';
  global: GlobalState;
};

type BroadcastChannelCancelApiProgress = {
  type: 'cancelApiProgress';
  token: number;
  messageId: string;
};

type BroadcastChannelCancelApiProgressBatch = {
  type: 'cancelApiProgressBatch';
  token: number;
  messageIds: string[];
};

type BroadcastChannelCallApi = {
  type: 'callApi';
  token: number;
  messageId: string;
  name: keyof Methods;
  args: MethodArgs<keyof Methods>;
  withCallback?: boolean;
};

type BroadcastChannelMessageResponse = {
  type: 'messageResponse';
  token: number;
  messageId: string;
  response?: any;
  isAborted?: boolean;
  error?: { message: string; code?: number | string; hasErrorKey?: boolean };
};

type BroadcastChannelLocalDbUpdate = {
  type: 'localDbUpdate';
  batchedUpdates: {
    name: keyof LocalDb;
    prop: string;
    value: any;
  }[];
};

type BroadcastChannelLocalDbUpdateFull = {
  type: 'localDbUpdateFull';
  localDb: any;
};

type BroadcastChannelMessageCallback = {
  type: 'messageCallback';
  token: number;
  messageId: string;
  callbackArgs: any;
};

type BroadcastChannelGlobalDiff = {
  type: 'globalDiffUpdate';
  diff: any;
};

type BroadcastChannelInitApi = {
  type: 'initApi';
  token: number;
  initialArgs: ApiInitialArgs;
};

const MULTITAB_ESTABLISH_TIMEOUT = 800;
const BROADCAST_DIFF_FALLBACK_TIMEOUT = 500;

export type TypedBroadcastChannel = {
  postMessage: (message: BroadcastChannelMessage) => void;
  addEventListener: (type: 'message', listener: (event: { data: BroadcastChannelMessage }) => void) => void;
  removeEventListener: (type: 'message', listener: (event: { data: BroadcastChannelMessage }) => void) => void;
};

type BroadcastChannelMessage = (
  BroadcastChannelRequestGlobal | BroadcastChannelGlobalUpdate | BroadcastChannelCallApi |
  BroadcastChannelMessageResponse | BroadcastChannelRefreshLangpack |
  BroadcastChannelFeatureFlagsSync |
  BroadcastChannelMessageCallback | BroadcastChannelCancelApiProgress |
  BroadcastChannelCancelApiProgressBatch |
  BroadcastChannelGlobalDiff | BroadcastChannelInitApi
);

type LocalDbBroadcastChannelMessage = BroadcastChannelLocalDbUpdate | BroadcastChannelLocalDbUpdateFull;

let resolveGlobalPromise: VoidFunction | undefined;
let isFirstGlobalResolved = false;
let currentGlobal: GlobalState | undefined;
let isDisabled = false;

const channel = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME) as TypedBroadcastChannel;
const localDbChannel = new BroadcastChannel(LOCAL_DB_BROADCAST_CHANNEL_NAME);

let isBroadcastDiffScheduled = false;
let lastBroadcastDiffGlobal: GlobalState | undefined;
let broadcastDiffFallbackTimeout: number | undefined;

function flushBroadcastDiff() {
  if (!isBroadcastDiffScheduled) return;

  if (broadcastDiffFallbackTimeout) {
    clearTimeout(broadcastDiffFallbackTimeout);
    broadcastDiffFallbackTimeout = undefined;
  }

  const diff = deepDiff(lastBroadcastDiffGlobal, currentGlobal);

  if (typeof diff !== 'symbol') {
    channel.postMessage({
      type: 'globalDiffUpdate',
      diff,
    });
  }

  isBroadcastDiffScheduled = false;
  lastBroadcastDiffGlobal = undefined;
}

function broadcastDiffOnIdle() {
  if (isBroadcastDiffScheduled) return;

  isBroadcastDiffScheduled = true;
  lastBroadcastDiffGlobal = currentGlobal;

  onFullyIdle(flushBroadcastDiff);
  broadcastDiffFallbackTimeout = window.setTimeout(flushBroadcastDiff, BROADCAST_DIFF_FALLBACK_TIMEOUT);
}

export function broadcastFeatureFlagsSync(payload: FdbFeatureSyncPayload) {
  if (isDisabled) return;
  try {
    channel.postMessage({
      type: 'fdbFeatureFlagsSync',
      payload,
    });
  } catch {
    // ignore clone/channel errors
  }
}

export function unsubcribeFromMultitabBroadcastChannel() {
  channel.removeEventListener('message', handleMessage);
  localDbChannel.removeEventListener('message', handleLocalDbMessage);
  fdbFeatureFlags.setBroadcastHandler(undefined);
  isDisabled = true;
}

export function subscribeToMultitabBroadcastChannel() {
  fdbFeatureFlags.setBroadcastHandler(broadcastFeatureFlagsSync);
  subscribeToTokenDied((token) => {
    if (token === getCurrentTabId()) {
      unsubcribeFromMultitabBroadcastChannel();
      // A targeted deletion preserves tabs that this tab has not received yet
      channel.postMessage({
        type: 'globalDiffUpdate',
        diff: { byTabId: { [token]: { __delete: true } } },
      });
      return;
    }
    let global = getGlobal();
    global = {
      ...global,
      byTabId: omit(global.byTabId, [token]),
    };

    setGlobal(global);
  });

  addCallback((global: GlobalState) => {
    if (!isFirstGlobalResolved || isDisabled) {
      currentGlobal = global;
      return;
    }

    if (currentGlobal === global) {
      return;
    }

    if (!currentGlobal) {
      currentGlobal = global;
      channel.postMessage({
        type: 'globalUpdate',
        global,
      });
      return;
    }

    broadcastDiffOnIdle();

    currentGlobal = global;
  });

  channel.addEventListener('message', handleMessage);
  localDbChannel.addEventListener('message', handleLocalDbMessage);
}

export function mergeGlobalDiff(oldGlobal: GlobalState, diff: any): GlobalState {
  const merged = deepMerge(oldGlobal, diff);
  const diffByChatId = diff?.messages?.byChatId;
  if (!diffByChatId || typeof diffByChatId !== 'object' || !merged?.messages?.byChatId) {
    return merged;
  }

  let nextByChatId = merged.messages.byChatId;
  let didMutateByChatId = false;

  for (const chatId of Object.keys(diffByChatId)) {
    const chatDiff = diffByChatId[chatId];
    if (!chatDiff || chatDiff.__delete || chatDiff.__deleteAllChildren) continue;

    const store = nextByChatId[chatId];
    if (!store || typeof store !== 'object') continue;

    const base = createMessageStore();
    let nextStore = store;
    let storeChanged = false;

    if (
      !store.byId || !store.ephemeralById || !store.anchoredById
      || !store.threadsById || !store.summaryById
    ) {
      nextStore = {
        ...base,
        ...store,
        byId: store.byId || base.byId,
        ephemeralById: store.ephemeralById || base.ephemeralById,
        anchoredById: store.anchoredById || base.anchoredById,
        threadsById: store.threadsById || base.threadsById,
        summaryById: store.summaryById || base.summaryById,
      };
      storeChanged = true;
    }

    for (const mapKey of ['byId', 'ephemeralById', 'anchoredById'] as const) {
      const diffMap = chatDiff[mapKey];
      const currentMap = nextStore[mapKey];
      if (!diffMap || typeof diffMap !== 'object' || !currentMap) continue;

      let sanitizedMap: Record<number, any> | undefined;
      for (const msgIdKey of Object.keys(diffMap)) {
        const msg = (currentMap as Record<string, any>)[msgIdKey];
        if (msg && (msg.id === undefined || !msg.content)) {
          if (!sanitizedMap) {
            sanitizedMap = { ...currentMap };
          }
          delete (sanitizedMap as Record<string, any>)[msgIdKey];
        }
      }
      if (sanitizedMap) {
        nextStore = { ...nextStore, [mapKey]: sanitizedMap };
        storeChanged = true;
      }
    }

    if (storeChanged) {
      if (!didMutateByChatId) {
        nextByChatId = { ...nextByChatId };
        didMutateByChatId = true;
      }
      nextByChatId[chatId] = nextStore;
    }
  }

  if (!didMutateByChatId) {
    return merged;
  }

  return {
    ...merged,
    messages: {
      ...merged.messages,
      byChatId: nextByChatId,
    },
  };
}

export function handleMessage({ data }: { data: BroadcastChannelMessage }) {
  if (!data) return;

  switch (data.type) {
    case 'initApi': {
      if (!isFirstGlobalResolved) return;

      const global = getGlobal();
      if (!selectTabState(global).isMasterTab) return;

      const { initialArgs } = data;
      initApi(getActions().apiUpdate, initialArgs);
      break;
    }

    case 'globalDiffUpdate': {
      if (!isFirstGlobalResolved) return;
      const { diff } = data;
      const oldGlobal = getGlobal();
      const global = mergeGlobalDiff(oldGlobal, diff);

      // @ts-ignore
      global.DEBUG_randomId = oldGlobal.DEBUG_randomId;

      currentGlobal = global;
      setGlobal(global);
      break;
    }

    case 'globalUpdate': {
      if (isFirstGlobalResolved) return;
      const oldGlobal = getGlobal();
      // @ts-ignore
      data.global.DEBUG_randomId = oldGlobal.DEBUG_randomId;
      currentGlobal = data.global;
      // eslint-disable-next-line tt-multitab/set-global-only-variable
      setGlobal(data.global);
      if (resolveGlobalPromise) {
        resolveGlobalPromise();
        resolveGlobalPromise = undefined;
        isFirstGlobalResolved = true;
      }
      break;
    }

    case 'requestGlobal': {
      const { appVersion } = data;
      if (appVersion !== APP_VERSION) {
        // If app version on the other tab was updated, reload the current page immediately and don't respond
        // to the other tab's request because our current global might be incompatible with the new version
        window.location.reload();
        return;
      }

      if (!isFirstGlobalResolved) return;
      const global = getGlobal();

      if (!selectTabState(global).isMasterTab) return;

      channel.postMessage({
        type: 'globalUpdate',
        global,
      });
      channel.postMessage({
        type: 'fdbFeatureFlagsSync',
        payload: fdbFeatureFlags.getSyncPayload(),
      });
      break;
    }

    case 'messageCallback': {
      if (!isFirstGlobalResolved) return;
      const global = getGlobal();
      if (selectTabState(global).isMasterTab) return;

      handleMethodCallback(data);
      break;
    }

    case 'messageResponse': {
      if (!isFirstGlobalResolved) return;
      const global = getGlobal();

      if (selectTabState(global).isMasterTab) return;

      handleMethodResponse(data);
      break;
    }

    case 'cancelApiProgress': {
      if (!isFirstGlobalResolved) return;
      const global = getGlobal();
      if (!selectTabState(global).isMasterTab) return;

      const { messageId } = data;

      cancelApiProgressMaster(messageId);
      break;
    }

    case 'cancelApiProgressBatch': {
      if (!isFirstGlobalResolved) return;
      const global = getGlobal();
      if (!selectTabState(global).isMasterTab) return;

      const { messageIds } = data;
      if (Array.isArray(messageIds) && messageIds.length > 0) {
        cancelApiProgressBatchMaster(messageIds);
      }
      break;
    }

    case 'callApi': {
      if (!isFirstGlobalResolved) return;
      const global = getGlobal();
      if (!selectTabState(global).isMasterTab) return;

      const {
        name, messageId, token, args, withCallback,
      } = data;

      if (isConnectorApiClosed()) {
        channel.postMessage({
          type: 'messageResponse',
          token,
          messageId,
          response: undefined,
          isAborted: true,
        });
        break;
      }

      const sendParams = (name === 'sendMessage' || name === 'sendApiMessage')
        && Array.isArray(args) && args[0] && typeof args[0] === 'object'
        ? (args[0] as { commitBarrierId?: unknown; commitBarrierWaitId?: unknown })
        : undefined;
      const commitBarrierId = typeof sendParams?.commitBarrierId === 'string' && sendParams.commitBarrierId
        ? sendParams.commitBarrierId
        : undefined;
      const commitBarrierWaitId = typeof sendParams?.commitBarrierWaitId === 'string' && sendParams.commitBarrierWaitId
        ? sendParams.commitBarrierWaitId
        : undefined;
      if (commitBarrierId) {
        registerMasterCommitBarrier(commitBarrierId, commitBarrierWaitId);
      }

      const forwardCallback = withCallback ? Object.assign((...callbackArgs: any[]) => {
        channel.postMessage({
          type: 'messageCallback',
          token,
          messageId,
          callbackArgs,
        });
      }, { __masterMessageId: messageId }) : undefined;

      let argsWithCallback: MethodArgs<keyof Methods>;
      if (forwardCallback) {
        argsWithCallback = [...args, forwardCallback] as MethodArgs<keyof Methods>;
      } else if (name === 'sendMessage' || name === 'sendApiMessage') {
        const cancelOnlyCallback: ApiOnProgress & { __masterMessageId?: string } = Object.assign(
          () => undefined,
          {
            abortController: typeof AbortController !== 'undefined' ? new AbortController() : undefined,
            isCanceled: false,
            __masterMessageId: messageId,
          },
        );
        const nextArgs: any[] = Array.isArray(args) ? [...args] : [];
        if (nextArgs.length <= 1) {
          nextArgs[1] = cancelOnlyCallback;
        } else if (nextArgs[nextArgs.length - 1] === undefined) {
          nextArgs[nextArgs.length - 1] = cancelOnlyCallback;
        } else {
          nextArgs.push(cancelOnlyCallback);
        }
        argsWithCallback = nextArgs as MethodArgs<keyof Methods>;
      } else {
        argsWithCallback = args;
      }

      const epochBefore = getConnectorCloseEpoch();

      (async () => {
        try {
          const result = await (callApiLocal(name, ...argsWithCallback));
          const isAborted = getConnectorCloseEpoch() !== epochBefore || isConnectorApiClosed();

          try {
            channel.postMessage({
              type: 'messageResponse',
              token,
              messageId,
              response: result,
              ...(isAborted ? { isAborted: true } : undefined),
            });
          } catch (cloneErr: any) {
            channel.postMessage({
              type: 'messageResponse',
              token,
              messageId,
              ...(isAborted ? { isAborted: true } : undefined),
              error: {
                message: cloneErr instanceof Error ? cloneErr.message : 'Uncloneable RPC response',
              },
            });
          }
        } catch (err: any) {
          const isAborted = getConnectorCloseEpoch() !== epochBefore || isConnectorApiClosed();
          channel.postMessage({
            type: 'messageResponse',
            token,
            messageId,
            ...(isAborted ? { isAborted: true } : undefined),
            error: {
              message: err instanceof Error ? err.message : String(err || 'API error'),
              code: err?.status ?? err?.code,
            },
          });
        } finally {
          if (commitBarrierId) {
            settleMasterCommitBarrier(commitBarrierId);
          }
        }
      })();

      break;
    }

    case 'langpackRefresh': {
      getActions().refreshLangPackFromCache({ langCode: data.langCode });
      break;
    }

    case 'fdbFeatureFlagsSync': {
      fdbFeatureFlags.applySnapshot(data.payload, { fromBroadcast: true });
      break;
    }
  }
}

function handleLocalDbMessage(e: MessageEvent<LocalDbBroadcastChannelMessage>) {
  // Returns before reading `data`, whose deserialization is wasted in the master tab that sends these updates
  if (!isFirstGlobalResolved || selectTabState(getGlobal()).isMasterTab) return;

  const { data } = e;
  switch (data.type) {
    case 'localDbUpdate':
      data.batchedUpdates.forEach(({ name, prop, value }) => {
        updateLocalDb(name, prop, value);
      });
      break;

    case 'localDbUpdateFull':
      updateFullLocalDb(data.localDb);
      break;
  }
}

export function requestGlobal(appVersion: string): Promise<void> {
  channel.postMessage({
    type: 'requestGlobal',
    appVersion,
  });

  const resolveWithoutGlobal = () => {
    if (resolveGlobalPromise) {
      resolveGlobalPromise();
      resolveGlobalPromise = undefined;
    }
    isFirstGlobalResolved = true;
  };

  if (localStorage.getItem(MULTITAB_STORAGE_KEY)) {
    setTimeout(resolveWithoutGlobal, MULTITAB_ESTABLISH_TIMEOUT);
  } else {
    resolveWithoutGlobal();
    return Promise.resolve();
  }

  return new Promise((resolve) => {
    resolveGlobalPromise = resolve;
  });
}

export function notifyLangpackUpdate(langCode: string) {
  channel.postMessage({
    type: 'langpackRefresh',
    langCode,
  });
}
