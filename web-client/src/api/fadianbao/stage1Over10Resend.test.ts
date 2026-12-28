import { readFileSync } from 'node:fs';
import path from 'node:path';
import {
  afterEach, beforeEach, describe, expect, it, vi,
} from 'vitest';

// Prevent unrelated TLottie.async 1500ms background setTimeout from invoking `new Worker` in jsdom
vi.mock('../../lib/tlottie/TLottie.async', () => ({
  ensureTLottie: vi.fn(),
  getTLottie: vi.fn(),
}));

import type { ApiAttachment, ApiChat, ApiMessage, ApiUpdate } from '../types';
import type { IAlbum, IDocumentGroup, SendMessageParams } from '../../types';
import type { ActionReturnType, GlobalState } from '../../global/types';
import { MAIN_THREAD_ID } from '../types';
import { createElement, type VirtualElement } from '../../lib/teact/teact';
import TeactDOM from '../../lib/teact/teact-dom';

import {
  establishMultitabRole,
  getCurrentTabId,
  isCurrentTabMaster,
} from '../../util/establishMultitabRole';
import {
  DATA_BROADCAST_CHANNEL_NAME,
  ESTABLISH_BROADCAST_CHANNEL_NAME,
  MULTITAB_STORAGE_KEY,
} from '../../util/multiaccount';
import { handleMessage, requestGlobal } from '../../util/browser/multitab';
import { addActionHandler, getActions, getGlobal, setGlobal } from '../../global';
import { INITIAL_GLOBAL_STATE, INITIAL_TAB_STATE } from '../../global/initialState';
import { addChatMessagesById, updateChatMessage } from '../../global/reducers/messages';
import { replaceThreadLocalStateParam, updateThreadReadState } from '../../global/reducers/threads';
import { selectAlbumOutgoingStatus, selectChatMessage } from '../../global/selectors/messages';
import {
  clearFailedSendParams,
  createCommitBarrier,
  getFailedSendParams,
  getFailedSendParamsCacheSize,
  rememberFailedSendParams,
  resetFailedSendParamsCache,
} from '../../global/actions/api/messages';
import { setPendingWebLogin } from '../../util/routing';
import '../../global/init';
import '../../global/actions/api/initial';
import '../../global/actions/apiUpdaters/messages';
import '../../global/actions/ui/initial';

import MessageOutgoingStatus from '../../components/common/MessageOutgoingStatus';
import {
  getConnectorCloseEpoch as getGramjsConnectorCloseEpoch,
  isConnectorApiClosed as isGramjsConnectorApiClosed,
  markConnectorApiReopening as markGramjsConnectorApiReopening,
} from '../gramjs';
import { FDB_CLIENT_VERSION } from './appUpdater';
import { fdbClient } from './client';
import {
  callApi,
  callApiLocal,
  cancelApiProgress,
  closeApi,
  getConnectorCloseEpoch,
  handleMethodResponse,
  initApi,
  initReadOnlyApi,
  isConnectorApiClosed,
  markConnectorApiReopening,
} from './connector';
import { DEFAULT_FDB_FEATURE_FLAGS, fdbFeatureFlags } from './featureFlags';
import { goMsgIdToTgNum, goUserIdToTgId } from './idMap';
import {
  dispatchFdbMethod,
  getMasterCommitBarrierCount,
  registerMasterCommitBarrier,
  settleAllMasterCommitBarriers,
  settleMasterCommitBarrier,
} from './methods';

// Register harmless no-ops for unrelated UI side-effect actions invoked by apiUpdaters/messages.ts
// so real `apiUpdate` / `sendMessages` / `retrySendMessage` / `deleteMessages` / `showNotification`
// handlers run end-to-end without unhandled rejections in isolated unit tests.
addActionHandler('focusMessage', (): ActionReturnType => undefined);
addActionHandler('loadTopChats', (): ActionReturnType => undefined);
addActionHandler('requestChatUpdate', (): ActionReturnType => undefined);
addActionHandler('requestSavedDialogUpdate', (): ActionReturnType => undefined);
addActionHandler('markMessageListRead', (): ActionReturnType => undefined);
addActionHandler('loadFullChat', (): ActionReturnType => undefined);
addActionHandler('closeAudioPlayer', (): ActionReturnType => undefined);
addActionHandler('dismissNotification', (): ActionReturnType => undefined);
addActionHandler('showAllowedMessageTypesNotification', (): ActionReturnType => undefined);
addActionHandler('clearWebPagePreview', (): ActionReturnType => undefined);
addActionHandler('animateMessageSending', (): ActionReturnType => undefined);

const SRC_ROOT = path.resolve(__dirname, '../..');
const VERSION_MANIFEST_PATH = path.resolve(__dirname, '../../../public/fdb-version.json');
const VITE_CONFIG_PATH = path.resolve(__dirname, '../../../vite.config.ts');

function makeDeferred<T = void>() {
  let resolve!: (val: T | PromiseLike<T>) => void;
  let reject!: (err?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function resetFlagsToDefaults() {
  fdbFeatureFlags.applyServerSettings({
    admin_bypass_flags: false,
    is_admin: false,
    voice_call_policy: 'disabled',
    anti_recall_mode: 'allow_normal',
    features: { ...DEFAULT_FDB_FEATURE_FLAGS },
  });
}

function makeSavedChat(chatId: string): ApiChat {
  return {
    id: chatId,
    title: 'Saved Messages',
    type: 'chatTypePrivate',
    isMin: false,
    isVerified: false,
    isRestricted: false,
    isNotJoined: false,
    isListed: true,
    isCreator: false,
    hasUnreadMark: false,
    unreadCount: 0,
    unreadMentionsCount: 0,
    unreadReactionsCount: 0,
    unreadPollVotesCount: 0,
    lastReadOutboxMessageId: 0,
    lastReadInboxMessageId: 0,
  } as unknown as ApiChat;
}

function makeAttachment(index: number, isVideo: boolean): ApiAttachment {
  return {
    uniqueId: `stage1_att_${index}`,
    blobUrl: `blob:https://test.local/stage1-item-${index}`,
    filename: isVideo ? `clip_${index}.mp4` : `photo_${index}.jpg`,
    mimeType: isVideo ? 'video/mp4' : 'image/jpeg',
    size: isVideo ? 5_000_000 : 120_000,
    quick: { width: isVideo ? 1280 : 800, height: isVideo ? 720 : 600, ...(isVideo ? { duration: 12 } : {}) },
  };
}

function seedGlobalForChat(
  chat: ApiChat,
  messages: ApiMessage[] = [],
  lastReadOutboxMessageId = 0,
): { tabId: number; global: GlobalState } {
  const tabId = getCurrentTabId();
  let global: GlobalState = {
    ...INITIAL_GLOBAL_STATE,
    currentUserId: chat.id,
    chats: {
      ...INITIAL_GLOBAL_STATE.chats,
      byId: {
        ...INITIAL_GLOBAL_STATE.chats.byId,
        [chat.id]: chat,
      },
      listIds: {
        ...INITIAL_GLOBAL_STATE.chats.listIds,
        active: [chat.id],
      },
    },
    users: {
      ...INITIAL_GLOBAL_STATE.users,
      byId: {
        ...INITIAL_GLOBAL_STATE.users.byId,
        [chat.id]: {
          id: chat.id,
          isSelf: true,
          firstName: 'Self',
          type: 'userTypeRegular',
          fullInfo: {},
        } as any,
      },
    },
    byTabId: {
      [tabId]: {
        ...INITIAL_TAB_STATE,
        id: tabId,
        messageLists: [{ chatId: chat.id, threadId: MAIN_THREAD_ID, type: 'thread' as const }],
      },
    },
  };
  if (messages.length > 0) {
    const byId: Record<number, ApiMessage> = {};
    messages.forEach((m) => {
      byId[m.id] = m;
    });
    global = addChatMessagesById(global, chat.id, byId);
  }
  if (lastReadOutboxMessageId > 0) {
    global = updateThreadReadState(global, chat.id, MAIN_THREAD_ID, {
      lastReadOutboxMessageId,
    });
  }
  setGlobal(global);
  return { tabId, global };
}

async function flushMicrotasks(turns = 12) {
  for (let i = 0; i < turns; i += 1) {
    // eslint-disable-next-line no-await-in-loop
    await Promise.resolve();
  }
}

async function waitForCondition(predicate: () => boolean, timeoutMs = 2000) {
  const deadline = Date.now() + timeoutMs;
  while (!predicate() && Date.now() < deadline) {
    // eslint-disable-next-line no-await-in-loop
    await new Promise<void>((resolve) => {
      setTimeout(resolve, 5);
    });
  }
}

async function demoteToSecondaryTab(peerEstablish: BroadcastChannel, masterTabId: number) {
  const currentTabId = getCurrentTabId();
  establishMultitabRole();
  if (isCurrentTabMaster()) {
    peerEstablish.postMessage({
      collectedTokens: new Set([currentTabId, masterTabId]),
      masterToken: masterTabId,
      shouldGiveUpMaster: true,
    });
  } else {
    peerEstablish.postMessage({
      collectedTokens: new Set([currentTabId, masterTabId]),
      masterToken: masterTabId,
    });
  }
  await waitForCondition(() => !isCurrentTabMaster());
  await new Promise<void>((resolve) => {
    setTimeout(resolve, 20);
  });
  expect(isCurrentTabMaster()).toBe(false);
}

async function restoreToMasterTab(peerEstablish: BroadcastChannel, masterTabId: number) {
  peerEstablish.postMessage({ tokenDied: masterTabId });
  await waitForCondition(() => isCurrentTabMaster());
  await new Promise<void>((resolve) => {
    setTimeout(resolve, 20);
  });
  expect(isCurrentTabMaster()).toBe(true);
}

describe('Stage 1 Web A v4.6.20 — Over-10 Mixed Media Commit Barrier & Click-to-Resend (WP-5)', () => {
  const myUid = 'u_stage1_self';
  const selfChatId = goUserIdToTgId(myUid);
  const selfChat = makeSavedChat(selfChatId);
  const emittedUpdates: ApiUpdate[] = [];
  let origFetch: typeof globalThis.fetch;

  beforeEach(async () => {
    resetFlagsToDefaults();
    resetFailedSendParamsCache();
    emittedUpdates.length = 0;
    goUserIdToTgId(myUid);
    fdbClient.currentUser = { uid: myUid, username: 'self', nickname: 'Self', role: 'member' };
    fdbClient.sessionId = 'sess_stage1';
    fdbClient.messagesByChatTgId.clear();
    fdbClient.groupsById.clear();
    fdbClient.usersByUid.clear();
    ((fdbClient as any).recentLocalDraftWrites as Map<string, any>)?.clear();
    ((fdbClient as any).pendingClientMsgs as Map<string, any>)?.clear();

    origFetch = globalThis.fetch;
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      const isVideo = url.includes('video') || url.endsWith('-0') || url.endsWith('-4') || url.endsWith('-10');
      const blob = new Blob([`payload:${url}`], { type: isVideo ? 'video/mp4' : 'image/jpeg' });
      return {
        ok: true,
        status: 200,
        blob: async () => blob,
      } as unknown as Response;
    }) as typeof globalThis.fetch;

    vi.spyOn(fdbClient, 'bootstrapSession').mockResolvedValue(undefined);
    await initApi((update: ApiUpdate) => {
      emittedUpdates.push(update);
      getActions().apiUpdate(update);
    }, {} as any);
  });

  afterEach(() => {
    globalThis.fetch = origFetch;
    vi.restoreAllMocks();
    resetFailedSendParamsCache();
    settleAllMasterCommitBarriers();
    resetFlagsToDefaults();
  });

  describe('Version 4.6.21 manifest & config alignment', () => {
    it('aligns appUpdater, public/fdb-version.json, and vite.config.ts to 4.6.21', () => {
      expect(FDB_CLIENT_VERSION).toBe('4.6.21');
      const manifest = JSON.parse(readFileSync(VERSION_MANIFEST_PATH, 'utf8'));
      expect(manifest.version).toBe('4.6.21');
      expect(String(manifest.changelog)).toContain('v4.6.21');
      const viteSrc = readFileSync(VITE_CONFIG_PATH, 'utf8');
      expect(viteSrc).toMatch(/FDB_APP_VERSION \|\| '4\.6\.21'/);
      expect(viteSrc).toContain('v4.6.21：');
    });
  });

  describe('WEB-1a: >10 (15-item 10+5) concurrent file uploads + strict sequential POST /api/v1/messages/send commit barrier', () => {
    it('runs 15 mixed photo/video uploads concurrently while committing POST /api/v1/messages/send in strict 0..14 order (intra-group span <= 9)', async () => {
      seedGlobalForChat(selfChat);

      // Indices 0, 4 (Group 1) and 10 (Group 2) are slow videos; all others are fast small photos
      const slowIndices = new Set([0, 4, 10]);
      const uploadGates = new Map<number, ReturnType<typeof makeDeferred<void>>>();
      slowIndices.forEach((idx) => uploadGates.set(idx, makeDeferred<void>()));

      let activeUploads = 0;
      let maxUploadConcurrency = 0;
      const uploadStartedOrder: number[] = [];
      const uploadFinishedOrder: number[] = [];
      const commitOrder: Array<{ index: number; groupedId: string; tgMsgId: number }> = [];
      let nextTgMsgId = 1001;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
        const match = fileName.match(/_(\d+)\./);
        const idx = match ? Number(match[1]) : -1;
        activeUploads += 1;
        maxUploadConcurrency = Math.max(maxUploadConcurrency, activeUploads);
        uploadStartedOrder.push(idx);

        try {
          const gate = uploadGates.get(idx);
          if (gate) {
            await gate.promise;
          } else {
            // Fast photo finishes immediately
            await Promise.resolve();
          }
          uploadFinishedOrder.push(idx);
          return {
            file_id: `f_s1_${idx}`,
            url: `/api/v1/media/f_s1_${idx}`,
            file_name: fileName,
            mime_type: fileName.endsWith('.mp4') ? 'video/mp4' : 'image/jpeg',
            size_bytes: fileName.endsWith('.mp4') ? 5_000_000 : 120_000,
            width: 1280,
            height: 720,
          };
        } finally {
          activeUploads -= 1;
        }
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        expect(endpoint).toBe('/api/v1/messages/send');
        const body = JSON.parse(String(init?.body || '{}'));
        const payload = body.payload || {};
        const match = String(payload.file_id || '').match(/f_s1_(\d+)/);
        const idx = match ? Number(match[1]) : -1;
        const tgMsgId = nextTgMsgId++;
        commitOrder.push({ index: idx, groupedId: String(payload.grouped_id || ''), tgMsgId });
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: payload.type || 2,
            payload_json: JSON.stringify(payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const sendParams: SendMessageParams[] = Array.from({ length: 15 }, (_, idx) => ({
        chat: selfChat,
        attachment: makeAttachment(idx, slowIndices.has(idx)),
        groupedId: idx < 10 ? 'alb_group_1' : 'alb_group_2',
        lastMessageId: 1000,
      }));

      // Dispatch through the real `sendMessages` action handler
      getActions().sendMessages({ sendParams });

      // Wait until all 15 uploads have started and all 12 fast photos have finished uploading
      await waitForCondition(() => uploadStartedOrder.length === 15 && uploadFinishedOrder.length === 12);

      // 1. All 15 local placeholders were pre-created sequentially without duplicates
      const newLocalMsgs = emittedUpdates.filter((u) => u['@type'] === 'newMessage');
      expect(newLocalMsgs).toHaveLength(15);

      // 2. Uploads ran concurrently (max concurrency > 1; all 15 started while slow videos were still in-flight!)
      expect(maxUploadConcurrency).toBeGreaterThan(1);
      expect(uploadStartedOrder).toHaveLength(15);
      expect(uploadFinishedOrder).toHaveLength(12);
      // Fast photos finished upload BEFORE slow video 0, yet ZERO commits bypassed video 0!
      expect(commitOrder).toHaveLength(0);

      // Release slow video 10 (Group 2) FIRST, then video 4 (Group 1), then video 0 (Group 1)
      uploadGates.get(10)!.resolve();
      await waitForCondition(() => uploadFinishedOrder.includes(10));
      await flushMicrotasks(15);
      // Even with Group 2 item 10 and photos 1..3,5..9,11..14 all uploaded, still 0 commits because item 0 is pending!
      expect(commitOrder).toHaveLength(0);

      uploadGates.get(4)!.resolve();
      await waitForCondition(() => uploadFinishedOrder.includes(4));
      await flushMicrotasks(15);
      expect(commitOrder).toHaveLength(0);

      // Now release slow video 0 -> entire 15-item pipeline commits in exact 0..14 sequence!
      uploadGates.get(0)!.resolve();
      await waitForCondition(() => commitOrder.length === 15);
      await flushMicrotasks(15);

      expect(commitOrder).toHaveLength(15);
      expect(commitOrder.map((c) => c.index)).toEqual([
        0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14,
      ]);

      const group1Ids = commitOrder.filter((c) => c.groupedId === 'alb_group_1').map((c) => c.tgMsgId);
      const group2Ids = commitOrder.filter((c) => c.groupedId === 'alb_group_2').map((c) => c.tgMsgId);
      expect(group1Ids).toHaveLength(10);
      expect(group2Ids).toHaveLength(5);
      // Intra-group tg_msg_id span <= MAX_ALBUM_ID_DISTANCE (9)
      expect(Math.max(...group1Ids) - Math.min(...group1Ids)).toBe(9);
      expect(Math.max(...group2Ids) - Math.min(...group2Ids)).toBe(4);
      // Group 1 strictly precedes Group 2
      expect(Math.max(...group1Ids)).toBeLessThan(Math.min(...group2Ids));
      // No duplicate local messages were emitted during sendMessage
      expect(emittedUpdates.filter((u) => u['@type'] === 'newMessage')).toHaveLength(15);
    });

    it('routes 15-attachment sendMessage action through real 10+5 album chunking & sendWithVideoProcessing with concurrent uploads and ordered commits', async () => {
      const { tabId } = seedGlobalForChat(selfChat);

      const slowVideoGate = makeDeferred<void>();
      let activeUploads = 0;
      let maxUploadConcurrency = 0;
      const committed: Array<{ idx: number; groupedId: string; tgMsgId: number }> = [];
      let nextTgMsgId = 1501;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
        const idx = Number(fileName.match(/_(\d+)\./)?.[1] ?? -1);
        activeUploads += 1;
        maxUploadConcurrency = Math.max(maxUploadConcurrency, activeUploads);
        try {
          if (idx === 0) {
            await slowVideoGate.promise;
          } else {
            await Promise.resolve();
          }
          return {
            file_id: `f_chunk_${idx}`,
            url: `/api/v1/media/f_chunk_${idx}`,
            file_name: fileName,
            mime_type: fileName.endsWith('.mp4') ? 'video/mp4' : 'image/jpeg',
            size_bytes: fileName.endsWith('.mp4') ? 4_000_000 : 80_000,
            width: 1280,
            height: 720,
          };
        } finally {
          activeUploads -= 1;
        }
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') {
          return {} as any;
        }
        const body = JSON.parse(String(init?.body || '{}'));
        const payload = body.payload || {};
        const idx = Number(String(payload.file_id || '').match(/f_chunk_(\d+)/)?.[1] ?? -1);
        const tgMsgId = nextTgMsgId++;
        committed.push({ idx, groupedId: String(payload.grouped_id || ''), tgMsgId });
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: payload.type || 2,
            payload_json: JSON.stringify(payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const attachments = Array.from({ length: 15 }, (_, idx) => makeAttachment(idx, idx === 0 || idx === 10));
      getActions().sendMessage({
        messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
        attachments,
        shouldGroupMessages: true,
        tabId,
      });

      await waitForCondition(() => maxUploadConcurrency > 1 && emittedUpdates.filter((u) => u['@type'] === 'newMessage').length === 15);
      await flushMicrotasks(15);
      expect(committed).toHaveLength(0);

      slowVideoGate.resolve();
      await waitForCondition(() => committed.length === 15);

      expect(committed.map((c) => c.idx)).toEqual([0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14]);
      const g1Id = committed[0].groupedId;
      const g2Id = committed[10].groupedId;
      expect(g1Id).not.toBe('');
      expect(g2Id).not.toBe('');
      expect(g1Id).not.toBe(g2Id);
      expect(committed.slice(0, 10).every((c) => c.groupedId === g1Id)).toBe(true);
      expect(committed.slice(10).every((c) => c.groupedId === g2Id)).toBe(true);
      expect(committed[9].tgMsgId - committed[0].tgMsgId).toBe(9);
      expect(committed[14].tgMsgId - committed[10].tgMsgId).toBe(4);
    });

    it('settles commit barrier in finally on BOTH uploadFile error and /api/v1/messages/send error without deadlocking or reordering subsequent items', async () => {
      seedGlobalForChat(selfChat);

      const slowItem0Gate = makeDeferred<void>();
      const committedIndices: number[] = [];
      let nextTgMsgId = 2001;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
        const idx = Number(fileName.match(/_(\d+)\./)?.[1] ?? -1);
        if (idx === 0) {
          await slowItem0Gate.promise;
        }
        if (idx === 2) {
          // Item 2 fails during upload BEFORE item 0 finishes!
          throw new Error('simulated_upload_failure_item_2');
        }
        return {
          file_id: `f_err_${idx}`,
          url: `/api/v1/media/f_err_${idx}`,
          file_name: fileName,
          mime_type: 'image/jpeg',
          size_bytes: 64_000,
          width: 640,
          height: 480,
        };
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (_endpoint: string, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body || '{}'));
        const payload = body.payload || {};
        const idx = Number(String(payload.file_id || '').match(/f_err_(\d+)/)?.[1] ?? -1);
        if (idx === 3) {
          // Item 3 fails at POST /api/v1/messages/send
          throw new Error('simulated_send_failure_item_3');
        }
        const tgMsgId = nextTgMsgId++;
        committedIndices.push(idx);
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 2,
            payload_json: JSON.stringify(payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const sendParams: SendMessageParams[] = [0, 1, 2, 3, 4].map((idx) => ({
        chat: selfChat,
        attachment: makeAttachment(idx, idx === 0),
        groupedId: 'alb_err_test',
        lastMessageId: 2000,
      }));

      getActions().sendMessages({ sendParams });
      await waitForCondition(
        () => emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed').length >= 1,
      );
      await flushMicrotasks(10);

      // Even though item 2 already threw in uploadFile and settled its own barrier,
      // items 3 and 4 MUST NOT jump ahead of still-uploading item 0!
      expect(committedIndices).toEqual([]);
      const earlyFails = emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed');
      expect(earlyFails).toHaveLength(1);

      // Release item 0: 0 commits -> 1 commits -> 2 already failed (no deadlock!) -> 3 fails at send (no deadlock!) -> 4 commits!
      slowItem0Gate.resolve();
      await waitForCondition(() => committedIndices.length === 3);
      await flushMicrotasks(15);

      expect(committedIndices).toEqual([0, 1, 4]);
      const allFails = emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed');
      expect(allFails).toHaveLength(2);
    });

    it('invokes onSendSettled in dispatchFdbMethod finally on early return (missing chat / feature-flag block)', async () => {
      const barrier1 = createCommitBarrier();
      const settledSpy1 = vi.fn(barrier1.settle);
      await dispatchFdbMethod('sendMessage', [{
        chat: undefined,
        text: 'missing chat',
        onSendSettled: settledSpy1,
      }]);
      expect(settledSpy1).toHaveBeenCalledTimes(1);

      fdbFeatureFlags.applyServerSettings({ features: { allow_location_share: false } });
      const barrier2 = createCommitBarrier();
      const settledSpy2 = vi.fn(barrier2.settle);
      await dispatchFdbMethod('sendMessage', [{
        chat: selfChat,
        location: { mediaType: 'geo', geo: { lat: 31.2, long: 121.4, accessHash: '0' } },
        onSendSettled: settledSpy2,
      }]);
      expect(settledSpy2).toHaveBeenCalledTimes(1);
    });

    it('preserves strict monotonic commit order in sendWithVideoProcessing when first unit has length 1 (shouldGroupMessages: false singletons AND mixed GIF singleton + media album)', async () => {
      // Subcase A: shouldGroupMessages: false (5 singletons, item 0 slow videoProcessing)
      const { tabId } = seedGlobalForChat(selfChat);
      const item0Gate = makeDeferred<void>();
      const committedA: number[] = [];
      let nextTgMsgId = 7001;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
        const idx = Number(fileName.match(/_(\d+)\./)?.[1] ?? -1);
        if (idx === 0) {
          await item0Gate.promise;
        } else {
          await new Promise<void>((resolve) => {
            setTimeout(resolve, Math.max(1, 10 - idx * 2));
          });
        }
        return {
          file_id: `f_vp_a_${idx}`,
          url: `/api/v1/media/f_vp_a_${idx}`,
          file_name: fileName,
          mime_type: fileName.endsWith('.mp4') ? 'video/mp4' : 'image/jpeg',
          size_bytes: 100_000,
          width: 800,
          height: 600,
        };
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return {} as any;
        const body = JSON.parse(String(init?.body || '{}'));
        const fileId = String(body.payload?.file_id || '');
        const idx = Number(fileId.match(/_(\d+)$/)?.[1] ?? -1);
        const tgMsgId = nextTgMsgId++;
        committedA.push(idx);
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 2,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const attachmentsA: ApiAttachment[] = Array.from({ length: 5 }, (_, idx) => ({
        ...makeAttachment(idx, idx === 0),
        ...(idx === 0 ? { videoProcessing: { outputSize: { width: 1280, height: 720 } } as any } : {}),
      }));

      getActions().sendMessage({
        messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
        attachments: attachmentsA,
        shouldGroupMessages: false,
        tabId,
      });

      // Wait long enough for items 1..4 fast uploads to complete while item 0 is still gated
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 40);
      });
      await flushMicrotasks(15);
      expect(committedA).toEqual([]);

      item0Gate.resolve();
      await waitForCondition(() => committedA.length === 5);
      expect(committedA).toEqual([0, 1, 2, 3, 4]);

      // Subcase B: shouldGroupMessages: true, mixed [1 slow GIF singleton, 3-item media album with videoProcessing]
      const gif0Gate = makeDeferred<void>();
      const committedB: number[] = [];

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
        const idx = Number(fileName.match(/_(\d+)\./)?.[1] ?? -1);
        if (idx === 0) {
          await gif0Gate.promise;
        } else {
          await Promise.resolve();
        }
        return {
          file_id: `f_vp_b_${idx}`,
          url: `/api/v1/media/f_vp_b_${idx}`,
          file_name: fileName,
          mime_type: idx === 0 ? 'image/gif' : (fileName.endsWith('.mp4') ? 'video/mp4' : 'image/jpeg'),
          size_bytes: 100_000,
          width: 640,
          height: 480,
        };
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return {} as any;
        const body = JSON.parse(String(init?.body || '{}'));
        const fileId = String(body.payload?.file_id || '');
        const idx = Number(fileId.match(/_(\d+)$/)?.[1] ?? -1);
        const tgMsgId = nextTgMsgId++;
        committedB.push(idx);
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 2,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const gifAttachment: ApiAttachment = {
        uniqueId: 'stage1_gif_0',
        blobUrl: 'blob:https://test.local/stage1-gif-0',
        filename: 'anim_0.gif',
        mimeType: 'image/gif',
        size: 300_000,
        quick: { width: 480, height: 360 },
      };
      const attachmentsB: ApiAttachment[] = [
        gifAttachment,
        {
          ...makeAttachment(1, true),
          videoProcessing: { outputSize: { width: 1280, height: 720 } } as any,
        },
        makeAttachment(2, false),
        makeAttachment(3, false),
      ];

      getActions().sendMessage({
        messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
        attachments: attachmentsB,
        shouldGroupMessages: true,
        tabId,
      });

      await new Promise<void>((resolve) => {
        setTimeout(resolve, 30);
      });
      await flushMicrotasks(15);
      // Fast 3-item media album MUST NOT jump ahead of slow singleton GIF 0
      expect(committedB).toEqual([]);

      gif0Gate.resolve();
      await waitForCondition(() => committedB.length === 4);
      expect(committedB).toEqual([0, 1, 2, 3]);
    });

    it('emits zero unhandledRejection events when waitBeforeSend rejects during uploadFile or on early feature-flag return', async () => {
      seedGlobalForChat(selfChat);

      const unhandledReasons: unknown[] = [];
      const onUnhandledRejection = (reason: unknown) => {
        unhandledReasons.push(reason);
      };
      process.on('unhandledRejection', onUnhandledRejection);

      try {
        // Case 1: waitBeforeSend rejects at 5ms while uploadFile resolves at 40ms
        vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
          await new Promise<void>((resolve) => {
            setTimeout(resolve, 40);
          });
          return {
            file_id: 'f_rej_1',
            url: '/api/v1/media/f_rej_1',
            file_name: fileName,
            mime_type: 'image/jpeg',
            size_bytes: 10_000,
            width: 300,
            height: 200,
          };
        });
        vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({
          tg_msg_id: 7501,
          message: {
            message_id: 'm_rej_1',
            tg_msg_id: 7501,
            channel_id: myUid,
            channel_type: 1,
            from_uid: myUid,
            msg_type: 2,
            payload_json: JSON.stringify({ type: 2, file_id: 'f_rej_1' }),
            created_at: new Date().toISOString(),
          },
        } as any);

        const waitRejectDuringUpload = new Promise<void>((_resolve, reject) => {
          setTimeout(() => reject(new Error('upstream_barrier_rejected_during_upload')), 5);
        });
        const settled1 = vi.fn();
        await dispatchFdbMethod('sendMessage', [{
          chat: selfChat,
          attachment: makeAttachment(1, false),
          waitBeforeSend: waitRejectDuringUpload,
          onSendSettled: settled1,
        }]);
        expect(settled1).toHaveBeenCalledTimes(1);

        // Case 2: waitBeforeSend already rejected when feature flag returns early
        fdbFeatureFlags.applyServerSettings({ features: { allow_location_share: false } });
        const settled2 = vi.fn();
        await dispatchFdbMethod('sendMessage', [{
          chat: selfChat,
          location: { mediaType: 'geo', geo: { lat: 31.2, long: 121.4, accessHash: '0' } },
          waitBeforeSend: Promise.reject(new Error('rejected_wait_on_early_return')),
          onSendSettled: settled2,
        }]);
        expect(settled2).toHaveBeenCalledTimes(1);

        // Allow Node unhandledRejection queue to flush completely
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 25);
        });
        expect(unhandledReasons).toEqual([]);
      } finally {
        process.off('unhandledRejection', onUnhandledRejection);
      }
    });

    it('forwards multi-item sendMessage from Secondary Tab over BroadcastChannel with zero DataCloneError, concurrent Master uploads, strict sequential commits, single onSendSettled, and zero Master barrier leaks', async () => {
      seedGlobalForChat(selfChat);

      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99999;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const receivedCallApiMessages: any[] = [];
      const item0UploadGate = makeDeferred<void>();
      let activeUploads = 0;
      let maxUploadConcurrency = 0;
      const uploadStarted: number[] = [];
      const uploadFinished: number[] = [];
      const committed: number[] = [];
      let nextTgMsgId = 7801;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
        const idx = Number(fileName.match(/_(\d+)\./)?.[1] ?? -1);
        activeUploads += 1;
        maxUploadConcurrency = Math.max(maxUploadConcurrency, activeUploads);
        uploadStarted.push(idx);
        try {
          if (idx === 0) {
            await item0UploadGate.promise;
          } else {
            await Promise.resolve();
          }
          uploadFinished.push(idx);
          return {
            file_id: `f_mt_${idx}`,
            url: `/api/v1/media/f_mt_${idx}`,
            file_name: fileName,
            mime_type: fileName.endsWith('.mp4') ? 'video/mp4' : 'image/jpeg',
            size_bytes: 120_000,
            width: 800,
            height: 600,
          };
        } finally {
          activeUploads -= 1;
        }
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (_endpoint: string, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body || '{}'));
        const idx = Number(String(body.payload?.file_id || '').match(/f_mt_(\d+)/)?.[1] ?? -1);
        const tgMsgId = nextTgMsgId++;
        committed.push(idx);
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 2,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      // Simulated Master Tab BroadcastChannel handler mirroring multitab.ts `case 'callApi'`
      const onMasterMessage = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        // Verify payload is 100% structured-cloneable (zero DataCloneError)
        expect(() => structuredClone(data)).not.toThrow();
        receivedCallApiMessages.push(data);

        const {
          name, messageId, token, args,
        } = data;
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

        (async () => {
          try {
            const result = await callApiLocal(name, ...(args as any));
            handleMethodResponse({ token, messageId, response: result });
          } catch (err: any) {
            handleMethodResponse({
              token,
              messageId,
              error: { message: err instanceof Error ? err.message : String(err || 'API error') },
            });
          } finally {
            if (commitBarrierId) {
              settleMasterCommitBarrier(commitBarrierId);
            }
          }
        })();
      };
      peerData.addEventListener('message', onMasterMessage);

      try {
        // Demote current tab to Secondary Tab (`isMasterTab = false`) via real establishMultitabRole BroadcastChannel
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const settledSpies = [vi.fn(), vi.fn(), vi.fn()];
        const sendParams: SendMessageParams[] = [0, 1, 2].map((idx) => ({
          chat: selfChat,
          attachment: makeAttachment(idx, idx === 0),
          groupedId: 'alb_multitab',
          lastMessageId: 7800,
          onSendSettled: settledSpies[idx],
        }));

        getActions().sendMessages({ sendParams });

        // Wait for all 3 sendMessageLocal + 3 sendMessage RPCs to traverse BroadcastChannel & start uploads concurrently
        await waitForCondition(() => uploadStarted.length === 3 && uploadFinished.length === 2);
        await flushMicrotasks(15);

        const forwardedSendMessages = receivedCallApiMessages.filter((m) => m.name === 'sendMessage');
        expect(forwardedSendMessages).toHaveLength(3);
        // Non-cloneable hooks stripped on wire; cloneable barrier IDs preserved and chained!
        forwardedSendMessages.forEach((msg, idx) => {
          const wireParams = msg.args[0];
          expect(wireParams.waitBeforeSend).toBeUndefined();
          expect(wireParams.onSendSettled).toBeUndefined();
          expect(typeof wireParams.commitBarrierId).toBe('string');
          if (idx === 0) {
            expect(wireParams.commitBarrierWaitId).toBeUndefined();
          } else {
            expect(wireParams.commitBarrierWaitId).toBe(forwardedSendMessages[idx - 1].args[0].commitBarrierId);
          }
        });

        // Concurrent uploads on Master Tab; items 1 & 2 finished upload yet 0 commits bypassed slow item 0!
        expect(maxUploadConcurrency).toBeGreaterThan(1);
        expect(committed).toEqual([]);
        expect(getMasterCommitBarrierCount()).toBe(3);

        // Release item 0 -> strict [0, 1, 2] commit order, settled once each, Master barrier map drains to 0!
        item0UploadGate.resolve();
        await waitForCondition(() => committed.length === 3 && settledSpies.every((s) => s.mock.calls.length >= 1));
        await flushMicrotasks(20);

        expect(committed).toEqual([0, 1, 2]);
        settledSpies.forEach((spy) => expect(spy).toHaveBeenCalledTimes(1));
        expect(getMasterCommitBarrierCount()).toBe(0);
      } finally {
        peerData.removeEventListener('message', onMasterMessage);
        // Restore current tab back to Master Tab cleanly
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('cancels in-flight local upload waiting at waitBeforeSend when deleteMessages is dispatched so deleted item aborts before POST and never blocks subsequent items', async () => {
      const { tabId } = seedGlobalForChat(selfChat);
      const item0Gate = makeDeferred<void>();
      const uploadedIndices: number[] = [];
      const committedIndices: number[] = [];
      let nextTgMsgId = 7901;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
        const idx = Number(fileName.match(/_(\d+)\./)?.[1] ?? -1);
        if (idx === 0) {
          await item0Gate.promise;
        } else {
          await Promise.resolve();
        }
        uploadedIndices.push(idx);
        return {
          file_id: `f_del_${idx}`,
          url: `/api/v1/media/f_del_${idx}`,
          file_name: fileName,
          mime_type: 'image/jpeg',
          size_bytes: 50_000,
          width: 640,
          height: 480,
        };
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (_endpoint: string, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body || '{}'));
        const idx = Number(String(body.payload?.file_id || '').match(/f_del_(\d+)/)?.[1] ?? -1);
        const tgMsgId = nextTgMsgId++;
        committedIndices.push(idx);
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 2,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const sendParams: SendMessageParams[] = [0, 1, 2].map((idx) => ({
        chat: selfChat,
        attachment: makeAttachment(idx, idx === 0),
        groupedId: 'alb_del_pending',
        lastMessageId: 7900,
      }));

      getActions().sendMessages({ sendParams });
      await waitForCondition(() => uploadedIndices.includes(1) && uploadedIndices.includes(2));
      await flushMicrotasks(15);

      // Identify local message ID for item 1 (sorted ascending local IDs -> index 1)
      const localIds = Object.values(getGlobal().messages.byChatId[selfChatId]?.byId || {})
        .map((m) => m.id)
        .sort((a, b) => a - b);
      expect(localIds).toHaveLength(3);
      const localId1 = localIds[1];

      // Delete pending local item 1 while it is parked at waitBeforeSend
      getActions().deleteMessages({
        messageIds: [localId1],
        messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
        tabId,
      });

      // Release item 0 -> item 0 commits, item 1 aborts before POST, item 2 commits cleanly!
      item0Gate.resolve();
      await waitForCondition(() => committedIndices.length === 2);
      await flushMicrotasks(20);

      expect(committedIndices).toEqual([0, 2]);
      expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed')).toHaveLength(0);
    });

    it('invokes custom onSendSettled strictly once on single-item sendMessages', async () => {
      seedGlobalForChat(selfChat);
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({
        tg_msg_id: 7951,
        message: {
          message_id: 'm_single_settled',
          tg_msg_id: 7951,
          channel_id: myUid,
          channel_type: 1,
          from_uid: myUid,
          msg_type: 1,
          payload_json: JSON.stringify({ type: 1, text: 'single settle once' }),
          created_at: new Date().toISOString(),
        },
      } as any);

      const onSendSettled = vi.fn();
      getActions().sendMessages({
        sendParams: [{
          chat: selfChat,
          text: 'single settle once',
          onSendSettled,
        }],
      });

      await waitForCondition(() => onSendSettled.mock.calls.length >= 1);
      await flushMicrotasks(15);
      expect(onSendSettled).toHaveBeenCalledTimes(1);
    });

    it('preserves FIFO BroadcastChannel commitBarrierId arrival & commit order on Secondary Tab for mixed-replyInfo sendMessage (shouldGroupMessages: false) AND retrySendMessage (P1-1)', async () => {
      const { tabId } = seedGlobalForChat(selfChat);
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99998;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const wireSendMessages: any[] = [];
      const onMasterMessage = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        expect(() => structuredClone(data)).not.toThrow();

        const {
          name, messageId, token, args,
        } = data;
        if (name === 'sendMessage' || name === 'sendApiMessage') {
          wireSendMessages.push(args[0]);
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

        (async () => {
          try {
            const result = await callApiLocal(name, ...(args as any));
            handleMethodResponse({ token, messageId, response: result });
          } catch (err: any) {
            handleMethodResponse({
              token,
              messageId,
              error: { message: err instanceof Error ? err.message : String(err || 'API error') },
            });
          } finally {
            if (commitBarrierId) {
              settleMasterCommitBarrier(commitBarrierId);
            }
          }
        })();
      };
      peerData.addEventListener('message', onMasterMessage);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        // Flow A: Real sendMessage with draft replyInfo + text + 2 photos (shouldGroupMessages: false)
        const globalWithDraft = replaceThreadLocalStateParam(
          getGlobal(),
          selfChatId,
          MAIN_THREAD_ID,
          'draft',
          { replyInfo: { type: 'message', replyToMsgId: 42 } },
        );
        setGlobal(globalWithDraft);

        const committedFlowA: string[] = [];
        let nextTgMsgId = 8101;
        vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
          await Promise.resolve();
          return {
            file_id: `f_mix_${fileName}`,
            url: `/api/v1/media/f_mix_${fileName}`,
            file_name: fileName,
            mime_type: 'image/jpeg',
            size_bytes: 60_000,
            width: 800,
            height: 600,
          };
        });
        vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
          if (endpoint !== '/api/v1/messages/send') return {} as any;
          const body = JSON.parse(String(init?.body || '{}'));
          const payload = body.payload || {};
          if (payload.file_name) {
            committedFlowA.push(`file:${payload.file_name}`);
          } else {
            // Delay text commit slightly to prove photo_1 / photo_2 wait on its Master barrier
            await new Promise<void>((resolve) => {
              setTimeout(resolve, 15);
            });
            committedFlowA.push(`text:${payload.text}`);
          }
          const tgMsgId = nextTgMsgId++;
          return {
            tg_msg_id: tgMsgId,
            message: {
              message_id: body.message_id,
              tg_msg_id: tgMsgId,
              channel_id: body.channel_id,
              channel_type: body.channel_type,
              from_uid: myUid,
              msg_type: payload.type || 1,
              payload_json: JSON.stringify(payload),
              created_at: new Date().toISOString(),
            },
          } as any;
        });

        getActions().sendMessage({
          messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
          text: 'reply_caption_msg',
          attachments: [makeAttachment(1, false), makeAttachment(2, false)],
          shouldGroupMessages: false,
          tabId,
        });

        await waitForCondition(() => committedFlowA.length === 3);
        await flushMicrotasks(15);

        expect(wireSendMessages).toHaveLength(3);
        expect(wireSendMessages[0].text).toBe('reply_caption_msg');
        expect(wireSendMessages[0].commitBarrierWaitId).toBeUndefined();
        expect(wireSendMessages[1].commitBarrierWaitId).toBe(wireSendMessages[0].commitBarrierId);
        expect(wireSendMessages[2].commitBarrierWaitId).toBe(wireSendMessages[1].commitBarrierId);
        expect(committedFlowA).toEqual([
          'text:reply_caption_msg',
          'file:photo_1.jpg',
          'file:photo_2.jpg',
        ]);
        expect(getMasterCommitBarrierCount()).toBe(0);

        // Flow B: retrySendMessage on Secondary Tab with mixed replyInfo (item 0 has replyInfo, item 1 does not)
        wireSendMessages.length = 0;
        const retryItem0Gate = makeDeferred<void>();
        const retryCommitted: number[] = [];
        let retryActiveUploads = 0;
        let retryMaxConcurrency = 0;

        vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
          const idx = Number(fileName.match(/_(\d+)\./)?.[1] ?? -1);
          retryActiveUploads += 1;
          retryMaxConcurrency = Math.max(retryMaxConcurrency, retryActiveUploads);
          try {
            if (idx === 0) {
              await retryItem0Gate.promise;
            } else {
              await Promise.resolve();
            }
            return {
              file_id: `f_rmix_${idx}`,
              url: `/api/v1/media/f_rmix_${idx}`,
              file_name: fileName,
              mime_type: 'image/jpeg',
              size_bytes: 50_000,
              width: 640,
              height: 480,
            };
          } finally {
            retryActiveUploads -= 1;
          }
        });
        vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
          if (endpoint !== '/api/v1/messages/send') return {} as any;
          const body = JSON.parse(String(init?.body || '{}'));
          const idx = Number(String(body.payload?.file_id || '').match(/f_rmix_(\d+)/)?.[1] ?? -1);
          retryCommitted.push(idx);
          const tgMsgId = nextTgMsgId++;
          return {
            tg_msg_id: tgMsgId,
            message: {
              message_id: body.message_id,
              tg_msg_id: tgMsgId,
              channel_id: body.channel_id,
              channel_type: body.channel_type,
              from_uid: myUid,
              msg_type: 2,
              payload_json: JSON.stringify(body.payload),
              created_at: new Date().toISOString(),
            },
          } as any;
        });

        const failedMsg0: ApiMessage = {
          id: 8200.000101,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          groupedId: 'alb_retry_mix_reply',
          isInAlbum: true,
          sendingState: 'messageSendingStateFailed',
          replyInfo: { type: 'message', replyToMsgId: 42 },
          content: { photo: { id: 'p_rmix_0', mediaType: 'photo', sizes: [] } as any },
        };
        const failedMsg1: ApiMessage = {
          id: 8200.000102,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          groupedId: 'alb_retry_mix_reply',
          isInAlbum: true,
          sendingState: 'messageSendingStateFailed',
          content: { photo: { id: 'p_rmix_1', mediaType: 'photo', sizes: [] } as any },
        };
        seedGlobalForChat(selfChat, [failedMsg0, failedMsg1]);
        rememberFailedSendParams({
          chat: selfChat,
          attachment: makeAttachment(0, false),
          groupedId: 'alb_retry_mix_reply',
          replyInfo: { type: 'message', replyToMsgId: 42 },
          localMessage: failedMsg0,
        });
        rememberFailedSendParams({
          chat: selfChat,
          attachment: makeAttachment(1, false),
          groupedId: 'alb_retry_mix_reply',
          localMessage: failedMsg1,
        });

        // Dispatch retry twice synchronously to also verify double-click spam remains 100% blocked before hoisted RAF!
        getActions().retrySendMessage({
          chatId: selfChatId,
          messageId: failedMsg0.id,
          groupedId: 'alb_retry_mix_reply',
          tabId,
        });
        getActions().retrySendMessage({
          chatId: selfChatId,
          messageId: failedMsg0.id,
          groupedId: 'alb_retry_mix_reply',
          tabId,
        });

        await waitForCondition(() => wireSendMessages.length === 2 && retryMaxConcurrency >= 2);
        await flushMicrotasks(15);

        // Item 0 arrived first on Master Tab; item 1 is chained to item 0 and has NOT bypassed slow item 0!
        expect(wireSendMessages).toHaveLength(2);
        expect(wireSendMessages[0].attachment.filename).toBe('photo_0.jpg');
        expect(wireSendMessages[0].commitBarrierWaitId).toBeUndefined();
        expect(wireSendMessages[1].attachment.filename).toBe('photo_1.jpg');
        expect(wireSendMessages[1].commitBarrierWaitId).toBe(wireSendMessages[0].commitBarrierId);
        expect(retryCommitted).toEqual([]);

        retryItem0Gate.resolve();
        await waitForCondition(() => retryCommitted.length === 2);
        await flushMicrotasks(15);

        expect(retryCommitted).toEqual([0, 1]);
        expect(getMasterCommitBarrierCount()).toBe(0);
      } finally {
        peerData.removeEventListener('message', onMasterMessage);
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('cancels parked non-attachment text items behind a slow attachment on Master Tab closeApi(false) with zero ghost POSTs, zero hangs, and zero barrier leaks (P1-2)', async () => {
      seedGlobalForChat(selfChat);

      const uploadStartedGate = makeDeferred<void>();
      const committedPosts: any[] = [];
      let nextTgMsgId = 8301;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (
        _blob, _fileName, _kind, _durationMs, _poster, _onProgress, signal,
      ) => {
        uploadStartedGate.resolve();
        return new Promise((_resolve, reject) => {
          if (signal?.aborted) {
            reject(new Error('上传已取消'));
            return;
          }
          signal?.addEventListener('abort', () => reject(new Error('上传已取消')), { once: true });
        });
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send') {
          const body = JSON.parse(String(init?.body || '{}'));
          committedPosts.push(body.payload?.text || body.payload?.file_name || 'unknown');
          const tgMsgId = nextTgMsgId++;
          return {
            tg_msg_id: tgMsgId,
            message: {
              message_id: body.message_id,
              tg_msg_id: tgMsgId,
              channel_id: body.channel_id,
              channel_type: body.channel_type,
              from_uid: myUid,
              msg_type: 1,
              payload_json: JSON.stringify(body.payload),
              created_at: new Date().toISOString(),
            },
          } as any;
        }
        return {} as any;
      });

      const taggedProgressCb = Object.assign(
        (() => undefined) as any,
        { __masterMessageId: 'close_api_mid_0' },
      );

      const p0 = callApiLocal('sendMessage', {
        chat: selfChat,
        attachment: makeAttachment(0, true),
        commitBarrierId: 'close_api_b0',
      } as any, taggedProgressCb);

      // Non-attachment text item has NO onProgress (mirroring sendWithUploadProgress for !hasAttachment)
      const p1 = callApiLocal('sendMessage', {
        chat: selfChat,
        text: 'ghost_text_after_close_api',
        commitBarrierId: 'close_api_b1',
        commitBarrierWaitId: 'close_api_b0',
      } as any);

      await uploadStartedGate.promise;
      await flushMicrotasks(10);
      expect(getMasterCommitBarrierCount()).toBe(2);

      // Tear down Master Tab API mid-batch
      await closeApi(false);

      // Both in-flight calls settle cleanly with zero hangs and ZERO ghost POSTs
      await Promise.all([p0, p1]);
      await flushMicrotasks(10);

      expect(committedPosts).toEqual([]);
      expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed')).toHaveLength(0);
      expect(getMasterCommitBarrierCount()).toBe(0);

      // Re-init API and verify subsequent sends after closeApi work normally under the new epoch
      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      await callApiLocal('sendMessage', {
        chat: selfChat,
        text: 'fresh_after_reinit',
      } as any);
      expect(committedPosts).toEqual(['fresh_after_reinit']);
    });

    it('preserves strict [regular0, forward1, regular2, regular3] ordering on Secondary Tab sendMessages without letting regular2/regular3 jump ahead of forward1 (P2-1)', async () => {
      seedGlobalForChat(selfChat);
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99997;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const events: string[] = [];
      let nextTgMsgId = 8401;
      const fwdSourceMsgId = goMsgIdToTgNum(selfChatId, 'go_fwd_src_1');

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send') {
          const body = JSON.parse(String(init?.body || '{}'));
          const text = String(body.payload?.text || '');
          if (text === 'reg_0') {
            await new Promise<void>((resolve) => {
              setTimeout(resolve, 20);
            });
          }
          events.push(`send:${text}`);
          const tgMsgId = nextTgMsgId++;
          return {
            tg_msg_id: tgMsgId,
            message: {
              message_id: body.message_id,
              tg_msg_id: tgMsgId,
              channel_id: body.channel_id,
              channel_type: body.channel_type,
              from_uid: myUid,
              msg_type: 1,
              payload_json: JSON.stringify(body.payload),
              created_at: new Date().toISOString(),
            },
          } as any;
        }
        if (endpoint === '/api/v1/messages/forward') {
          await new Promise<void>((resolve) => {
            setTimeout(resolve, 45);
          });
          events.push('forward:1');
          return { ok: true } as any;
        }
        return {} as any;
      });

      const wireRpcNames: string[] = [];
      const onMasterMessage = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        expect(() => structuredClone(data)).not.toThrow();

        const {
          name, messageId, token, args,
        } = data;
        wireRpcNames.push(String(name));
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

        (async () => {
          try {
            const result = await callApiLocal(name, ...(args as any));
            handleMethodResponse({ token, messageId, response: result });
          } catch (err: any) {
            handleMethodResponse({
              token,
              messageId,
              error: { message: err instanceof Error ? err.message : String(err || 'API error') },
            });
          } finally {
            if (commitBarrierId) {
              settleMasterCommitBarrier(commitBarrierId);
            }
          }
        })();
      };
      peerData.addEventListener('message', onMasterMessage);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const fwdSourceMsg: ApiMessage = {
          id: fwdSourceMsgId,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          content: { text: { text: 'forwarded_payload' } },
        };

        getActions().sendMessages({
          sendParams: [
            { chat: selfChat, text: 'reg_0', lastMessageId: 8400 },
            {
              chat: selfChat,
              forwardedLocalMessagesSlice: { localMessages: {} } as any,
              forwardParams: {
                fromChat: selfChat,
                toChat: selfChat,
                messages: [fwdSourceMsg],
              } as any,
            },
            { chat: selfChat, text: 'reg_2', lastMessageId: 8400 },
            { chat: selfChat, text: 'reg_3', lastMessageId: 8400 },
          ],
        });

        await waitForCondition(() => events.length === 4);
        await flushMicrotasks(15);

        expect(wireRpcNames.filter((n) => n === 'sendMessage')).toHaveLength(3);
        expect(wireRpcNames.filter((n) => n === 'forwardApiMessages')).toHaveLength(1);
        expect(events).toEqual(['send:reg_0', 'forward:1', 'send:reg_2', 'send:reg_3']);
        expect(getMasterCommitBarrierCount()).toBe(0);
      } finally {
        peerData.removeEventListener('message', onMasterMessage);
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('honors custom caller waitBeforeSend on item 1 (and holds subsequent item 2 behind it) on Secondary Tab sendMessages (P2-2)', async () => {
      seedGlobalForChat(selfChat);
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99996;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const customGate = makeDeferred<void>();
      const committed: string[] = [];
      let nextTgMsgId = 8451;

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return {} as any;
        const body = JSON.parse(String(init?.body || '{}'));
        const text = String(body.payload?.text || '');
        committed.push(text);
        const tgMsgId = nextTgMsgId++;
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 1,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const wireSends: any[] = [];
      const onMasterMessage = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        expect(() => structuredClone(data)).not.toThrow();

        const {
          name, messageId, token, args,
        } = data;
        if (name === 'sendMessage' || name === 'sendApiMessage') {
          wireSends.push(args[0]);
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

        (async () => {
          try {
            const result = await callApiLocal(name, ...(args as any));
            handleMethodResponse({ token, messageId, response: result });
          } catch (err: any) {
            handleMethodResponse({
              token,
              messageId,
              error: { message: err instanceof Error ? err.message : String(err || 'API error') },
            });
          } finally {
            if (commitBarrierId) {
              settleMasterCommitBarrier(commitBarrierId);
            }
          }
        })();
      };
      peerData.addEventListener('message', onMasterMessage);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        getActions().sendMessages({
          sendParams: [
            { chat: selfChat, text: 'item_0', lastMessageId: 8450 },
            {
              chat: selfChat,
              text: 'item_1_gated',
              lastMessageId: 8450,
              waitBeforeSend: customGate.promise,
            },
            { chat: selfChat, text: 'item_2_after_gate', lastMessageId: 8450 },
          ],
        });

        await waitForCondition(() => committed.length === 1);
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 35);
        });
        await flushMicrotasks(15);

        // Neither item_1_gated nor item_2_after_gate may commit (or even post!) while customGate is pending!
        expect(wireSends).toHaveLength(1);
        expect(committed).toEqual(['item_0']);

        customGate.resolve();
        await waitForCondition(() => committed.length === 3);
        await flushMicrotasks(15);

        expect(wireSends).toHaveLength(3);
        expect(wireSends[1].commitBarrierWaitId).toBeUndefined();
        expect(wireSends[2].commitBarrierWaitId).toBeUndefined();
        expect(committed).toEqual(['item_0', 'item_1_gated', 'item_2_after_gate']);
        expect(getMasterCommitBarrierCount()).toBe(0);
      } finally {
        peerData.removeEventListener('message', onMasterMessage);
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('aborts same-tick closeApi(false) race before dispatchFdbV34Method yields on BOTH callApiLocal AND real multitab.ts handleMessage with 0 ghost POSTs and 0 leaked barriers (I4 P1-1)', async () => {
      const { tabId } = seedGlobalForChat(selfChat);
      const committed: string[] = [];
      let nextTgMsgId = 8601;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => ({
        file_id: `f_st_${fileName}`,
        url: `/api/v1/media/f_st_${fileName}`,
        file_name: fileName,
        mime_type: 'video/mp4',
        size_bytes: 500_000,
        width: 1280,
        height: 720,
      }));
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return {} as any;
        const body = JSON.parse(String(init?.body || '{}'));
        const payload = body.payload || {};
        committed.push(String(payload.file_name || payload.text || 'unknown'));
        const tgMsgId = nextTgMsgId++;
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: payload.type || 1,
            payload_json: JSON.stringify(payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);
      let mtResponseReceived = false;
      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (data?.type === 'messageResponse' && data.messageId === 'msg_mt_same_tick_0') {
          mtResponseReceived = true;
        }
      };
      peerData.addEventListener('message', onPeerData);

      try {
        // Subcase A: callApiLocal same-tick closeApi(false) race
        const onSettled0 = vi.fn();
        const onSettled1 = vi.fn();
        const p0 = callApiLocal('sendMessage', {
          chat: selfChat,
          attachment: makeAttachment(0, true),
          commitBarrierId: 'same_tick_0',
          onSendSettled: onSettled0,
        } as any);
        const p1 = callApiLocal('sendMessage', {
          chat: selfChat,
          text: 'same_tick_ghost_after_close_api',
          commitBarrierId: 'same_tick_1',
          commitBarrierWaitId: 'same_tick_0',
          onSendSettled: onSettled1,
        } as any);
        expect(getMasterCommitBarrierCount()).toBe(2);

        await closeApi(false);
        await Promise.all([p0, p1]);
        await flushMicrotasks(20);

        expect(committed).toEqual([]);
        expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed')).toHaveLength(0);
        expect(getMasterCommitBarrierCount()).toBe(0);
        expect(onSettled0).toHaveBeenCalledTimes(1);
        expect(onSettled1).toHaveBeenCalledTimes(1);

        // Subcase B: real multitab.ts handleMessage({ type: 'callApi', name: 'sendMessage' }) same-tick closeApi(false) race
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
        localStorage.removeItem(MULTITAB_STORAGE_KEY);
        await requestGlobal('test');
        const currentGlobal = getGlobal();
        setGlobal({
          ...currentGlobal,
          byTabId: {
            ...currentGlobal.byTabId,
            [tabId]: {
              ...currentGlobal.byTabId[tabId],
              isMasterTab: true,
            },
          },
        });

        handleMessage({
          data: {
            type: 'callApi',
            token: getCurrentTabId() + 50001,
            messageId: 'msg_mt_same_tick_0',
            name: 'sendMessage',
            args: [{
              chat: selfChat,
              text: 'multitab_same_tick_ghost',
              commitBarrierId: 'mt_same_tick_0',
            } as any],
          },
        });
        expect(getMasterCommitBarrierCount()).toBe(1);

        await closeApi(false);
        await waitForCondition(() => mtResponseReceived);
        await flushMicrotasks(20);

        expect(committed).toEqual([]);
        expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed')).toHaveLength(0);
        expect(getMasterCommitBarrierCount()).toBe(0);
      } finally {
        peerData.removeEventListener('message', onPeerData);
        peerData.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('commits parked Secondary Tab item via Master Tab after promotion (tokenDied + initApi) without hanging, and cleanly discards apiRequestsQueue on closeApi (I4 P1-2)', async () => {
      seedGlobalForChat(selfChat);
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99995;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const committed: string[] = [];
      let nextTgMsgId = 8701;

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return {} as any;
        const body = JSON.parse(String(init?.body || '{}'));
        const payload = body.payload || {};
        committed.push(String(payload.text || payload.file_name || 'unknown'));
        const tgMsgId = nextTgMsgId++;
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 1,
            payload_json: JSON.stringify(payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const onMasterMessage = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        const {
          name, messageId, token, args,
        } = data;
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

        (async () => {
          try {
            const result = await callApiLocal(name, ...(args as any));
            handleMethodResponse({ token, messageId, response: result });
          } catch (err: any) {
            handleMethodResponse({
              token,
              messageId,
              error: { message: err instanceof Error ? err.message : String(err || 'API error') },
            });
          } finally {
            if (commitBarrierId) {
              settleMasterCommitBarrier(commitBarrierId);
            }
          }
        })();
      };
      peerData.addEventListener('message', onMasterMessage);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const customGate = makeDeferred<void>();
        const settled1 = vi.fn();
        getActions().sendMessages({
          sendParams: [
            { chat: selfChat, text: 'before_promotion_0' },
            {
              chat: selfChat,
              text: 'parked_during_promotion_1',
              waitBeforeSend: customGate.promise,
              onSendSettled: settled1,
            },
          ],
        });

        await waitForCondition(() => committed.includes('before_promotion_0'));
        await flushMicrotasks(15);
        expect(committed).toEqual(['before_promotion_0']);
        expect(settled1).not.toHaveBeenCalled();

        // Old Master Tab dies while item 1 is still parked at connector.ts rawWaitBeforeSend.then(...)
        peerData.removeEventListener('message', onMasterMessage);
        await restoreToMasterTab(peerEstablish, masterTabId);
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);

        // Resolving customGate must now delegate to Master Tab local execution instead of hanging on BroadcastChannel
        customGate.resolve();
        await waitForCondition(() => committed.length === 2 && settled1.mock.calls.length === 1);
        await flushMicrotasks(15);

        expect(isCurrentTabMaster()).toBe(true);
        expect(settled1).toHaveBeenCalledTimes(1);
        expect(committed).toEqual(['before_promotion_0', 'parked_during_promotion_1']);
        expect(getMasterCommitBarrierCount()).toBe(0);

        // Also verify apiRequestsQueue items queued on Master Tab before initApi settle & discard cleanly on closeApi()
        await closeApi(false);
        const queuedSettled = vi.fn();
        const queuedPromise = callApi('sendMessage', {
          chat: selfChat,
          text: 'queued_before_init_aborted',
          onSendSettled: queuedSettled,
        } as any);

        await closeApi(false);
        await queuedPromise;
        await flushMicrotasks(15);
        expect(queuedSettled).toHaveBeenCalledTimes(1);

        // Subsequent initApi must NOT flush the discarded pre-closeApi item as a ghost POST
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
        await flushMicrotasks(15);
        expect(committed).toEqual(['before_promotion_0', 'parked_during_promotion_1']);
      } finally {
        peerData.removeEventListener('message', onMasterMessage);
        if (!isCurrentTabMaster()) {
          await restoreToMasterTab(peerEstablish, masterTabId);
        }
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('emits 0 ghost BroadcastChannel callApi(sendMessage) frames when Secondary Tab calls closeApi(false) while item 1 is parked at rawWaitBeforeSend (I4 P1-3)', async () => {
      seedGlobalForChat(selfChat);
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99994;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      let closed = false;
      const wireBeforeClose: string[] = [];
      const wireAfterClose: string[] = [];

      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        const {
          name, messageId, token, args,
        } = data;
        if (name === 'sendMessageLocal') {
          // Respond to local placeholder pre-creation synchronously so sendMessages reaches launchWithCommitBarrier
          const localMsg = {
            id: 8800 + Math.random(),
            chatId: selfChatId,
            date: 1700000000,
            isOutgoing: true,
            sendingState: 'messageSendingStatePending',
            content: { text: { text: String(args[0]?.text || '') } },
          };
          handleMethodResponse({ token, messageId, response: localMsg });
          return;
        }
        if (name === 'sendMessage' || name === 'sendApiMessage') {
          const text = String(args[0]?.text || '');
          if (closed) {
            wireAfterClose.push(text);
          } else {
            wireBeforeClose.push(text);
          }
          // Hold sec_item_0 in flight (no messageResponse) so item 1 stays parked at connector.ts rawWaitBeforeSend
        }
      };
      peerData.addEventListener('message', onPeerData);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const settled1 = vi.fn();
        const delayedGate = makeDeferred<void>();
        const settled2 = vi.fn();
        getActions().sendMessages({
          sendParams: [
            { chat: selfChat, text: 'sec_item_0' },
            {
              chat: selfChat,
              text: 'sec_ghost_after_close_api',
              waitBeforeSend: Promise.resolve(),
              onSendSettled: settled1,
            },
            {
              chat: selfChat,
              text: 'sec_ghost_after_delayed_gate',
              waitBeforeSend: delayedGate.promise,
              onSendSettled: settled2,
            },
          ],
        });

        await waitForCondition(() => wireBeforeClose.includes('sec_item_0'));
        await flushMicrotasks(10);

        closed = true;
        await closeApi(false);
        delayedGate.resolve();
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 40);
        });
        await flushMicrotasks(20);

        expect(wireAfterClose).toEqual([]);
        expect(settled1).toHaveBeenCalledTimes(1);
        expect(settled2).toHaveBeenCalledTimes(1);
        expect(getMasterCommitBarrierCount()).toBe(0);
      } finally {
        peerData.removeEventListener('message', onPeerData);
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('immediately aborts Master Tab local uploadFile AbortSignal on closeApi(false) and suppresses spurious updateMessageSendFailed on post-closeApi rejection (I4 P2-1)', async () => {
      seedGlobalForChat(selfChat);

      const uploadStartedGate = makeDeferred<void>();
      const uploadOutcomeGate = makeDeferred<any>();
      const committed: string[] = [];
      let capturedSignal: AbortSignal | undefined;
      let abortEvents = 0;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (
        _blob, _fileName, _kind, _durationMs, _poster, _onProgress, signal,
      ) => {
        capturedSignal = signal;
        signal?.addEventListener('abort', () => {
          abortEvents += 1;
        }, { once: true });
        uploadStartedGate.resolve();
        // Deliberately wait on uploadOutcomeGate so we test BOTH immediate signal abort AND delayed error rejection
        return uploadOutcomeGate.promise;
      });
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send') {
          const body = JSON.parse(String(init?.body || '{}'));
          committed.push(String(body.payload?.file_name || body.payload?.text || 'unknown'));
        }
        return {} as any;
      });

      try {
        getActions().sendMessages({
          sendParams: [
            { chat: selfChat, attachment: makeAttachment(0, true) },
          ],
        });

        await uploadStartedGate.promise;
        expect(capturedSignal).toBeDefined();
        expect(capturedSignal?.aborted).toBe(false);

        // Master Tab local upload (no __masterMessageId) must be aborted immediately on closeApi(false)
        await closeApi(false);
        expect(capturedSignal?.aborted).toBe(true);
        expect(abortEvents).toBe(1);

        // Rejecting uploadFile after closeApi(false) must emit 0 updateMessageSendFailed updates and 0 ghost POSTs
        uploadOutcomeGate.reject(new Error('Failed to fetch after closeApi'));
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 40);
        });
        await flushMicrotasks(20);

        expect(committed).toEqual([]);
        expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed')).toHaveLength(0);
        expect(getMasterCommitBarrierCount()).toBe(0);
      } finally {
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('emits 0 ghost forwardApiMessages frames/POSTs on Secondary & Master closeApi mid-batch (I5 P1-1)', async () => {
      seedGlobalForChat(selfChat);
      expect(getGramjsConnectorCloseEpoch).toBe(getConnectorCloseEpoch);
      const epochBefore = getConnectorCloseEpoch();

      const fwdSourceMsgId = goMsgIdToTgNum(selfChatId, 'go_i5_fwd_src_1');
      const fwdSourceMsg: ApiMessage = {
        id: fwdSourceMsgId,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        content: { text: { text: 'i5_fwd_payload' } },
      };

      // --- Subcase A: Secondary Tab closeApi(false) while reg0 is in flight on Master Tab ---
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99993;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      let closed = false;
      const wireAfterClose: string[] = [];
      const postCalls: string[] = [];
      const reg0Dispatched = makeDeferred<void>();

      const sendOrForwardRpcs = new Set([
        'sendMessage', 'sendApiMessage', 'sendMessageLocal', 'forwardApiMessages', 'forwardMessages',
      ]);
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation((endpoint: string) => {
        if (endpoint === '/api/v1/messages/send' || endpoint === '/api/v1/messages/forward') {
          postCalls.push(`POST:${endpoint}`);
        }
        return Promise.resolve({ ok: true });
      });

      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        const {
          name, messageId, token, args,
        } = data;
        if (!sendOrForwardRpcs.has(String(name))) return;
        if (name === 'sendMessageLocal' && !closed) {
          const localMsg = {
            id: 8900 + Math.random(),
            chatId: selfChatId,
            date: 1700000000,
            isOutgoing: true,
            sendingState: 'messageSendingStatePending',
            content: { text: { text: String(args[0]?.text || '') } },
          };
          handleMethodResponse({ token, messageId, response: localMsg });
          return;
        }
        if (closed) {
          wireAfterClose.push(String(name));
          // Execute via real callApiLocal to confirm Master would execute if any ghost frame leaked
          void callApiLocal(name, ...(args as [])).then((res) => {
            handleMethodResponse({ token, messageId, response: res });
          });
          return;
        }
        if (name === 'sendMessage' && String(args[0]?.text || '') === 'i5_reg0') {
          reg0Dispatched.resolve();
          // Hold reg0 in flight without responding so fwd1 & reg2 remain parked behind reg0
        }
      };
      peerData.addEventListener('message', onPeerData);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const settled0 = vi.fn();
        const settled1 = vi.fn();
        const settled2 = vi.fn();

        getActions().sendMessages({
          sendParams: [
            { chat: selfChat, text: 'i5_reg0', onSendSettled: settled0 },
            {
              chat: selfChat,
              forwardedLocalMessagesSlice: { localMessages: {} } as any,
              forwardParams: {
                fromChat: selfChat,
                toChat: selfChat,
                messages: [fwdSourceMsg],
              },
              onSendSettled: settled1,
            },
            { chat: selfChat, text: 'i5_reg2', onSendSettled: settled2 },
          ],
        });

        await reg0Dispatched.promise;
        await flushMicrotasks(10);

        closed = true;
        await closeApi(false);
        expect(getConnectorCloseEpoch()).toBe(epochBefore + 1);

        await new Promise<void>((resolve) => {
          setTimeout(resolve, 60);
        });
        await flushMicrotasks(20);

        expect(wireAfterClose).toEqual([]);
        expect(postCalls).toEqual([]);
        expect(settled0).toHaveBeenCalledTimes(1);
        expect(settled1).toHaveBeenCalledTimes(1);
        expect(settled2).toHaveBeenCalledTimes(1);
        expect(getMasterCommitBarrierCount()).toBe(0);
      } finally {
        peerData.removeEventListener('message', onPeerData);
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }

      // --- Subcase B: Master Tab closeApi(false) while slowAtt0 is uploading + later initApi() ---
      postCalls.length = 0;
      const uploadStartedGate = makeDeferred<void>();
      const uploadOutcomeGate = makeDeferred<any>();
      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async () => {
        uploadStartedGate.resolve();
        return uploadOutcomeGate.promise;
      });

      const masterSettled0 = vi.fn();
      const masterSettled1 = vi.fn();
      const masterSettled2 = vi.fn();

      getActions().sendMessages({
        sendParams: [
          { chat: selfChat, attachment: makeAttachment(0, true), onSendSettled: masterSettled0 },
          {
            chat: selfChat,
            forwardedLocalMessagesSlice: { localMessages: {} } as any,
            forwardParams: {
              fromChat: selfChat,
              toChat: selfChat,
              messages: [fwdSourceMsg],
            },
            onSendSettled: masterSettled1,
          },
          { chat: selfChat, text: 'i5_master_reg2', onSendSettled: masterSettled2 },
        ],
      });

      await uploadStartedGate.promise;
      await closeApi(false);
      uploadOutcomeGate.reject(new Error('aborted_on_close_api'));
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 60);
      });
      await flushMicrotasks(20);

      // Re-init Master Tab API: abandoned forward1 / reg2 must NEVER have been pushed into apiRequestsQueue
      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 40);
      });
      await flushMicrotasks(20);

      expect(postCalls).toEqual([]);
      expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendFailed')).toHaveLength(0);
      expect(masterSettled0).toHaveBeenCalledTimes(1);
      expect(masterSettled1).toHaveBeenCalledTimes(1);
      expect(masterSettled2).toHaveBeenCalledTimes(1);
      expect(getMasterCommitBarrierCount()).toBe(0);
    });

    it('aborts precreateLocalMessagesSequentially on Secondary & Master closeApi with 0 ghost POSTs (I5 P1-2)', async () => {
      const { tabId } = seedGlobalForChat(selfChat);
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99992;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const postSendTexts: string[] = [];
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation((endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send') {
          const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}');
          postSendTexts.push(String(body.payload?.text || body.payload?.file_name || 'unknown'));
        }
        return Promise.resolve({});
      });
      const uploadSpy = vi.spyOn(fdbClient, 'uploadFile').mockResolvedValue({
        file_id: 'f_i5_ghost',
        url: '/api/v1/media/f_i5_ghost',
        file_name: 'photo.jpg',
        mime_type: 'image/jpeg',
        size_bytes: 1024,
        width: 100,
        height: 100,
      });

      // --- Subcase A: Secondary Tab closeApi(false) while precreateLocalMessagesSequentially awaits item 0 ---
      let closed = false;
      const wireAfterClose: string[] = [];
      const local0Dispatched = makeDeferred<void>();

      const sendOrForwardRpcs = new Set([
        'sendMessage', 'sendApiMessage', 'sendMessageLocal', 'forwardApiMessages', 'forwardMessages',
      ]);
      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        const {
          name, messageId, token, args,
        } = data;
        if (!sendOrForwardRpcs.has(String(name))) return;
        const label = `${String(name)}:${String(args[0]?.text || '')}`;
        if (closed) {
          wireAfterClose.push(label);
          void callApiLocal(name, ...(args as [])).then((res) => {
            handleMethodResponse({ token, messageId, response: res });
          });
          return;
        }
        if (name === 'sendMessageLocal' && String(args[0]?.text || '') === 'precreate_0') {
          local0Dispatched.resolve();
          // Hold item 0 sendMessageLocal in flight without responding
        }
      };
      peerData.addEventListener('message', onPeerData);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const secSettled = [vi.fn(), vi.fn(), vi.fn()];
        getActions().sendMessages({
          sendParams: [
            { chat: selfChat, text: 'precreate_0', onSendSettled: secSettled[0] },
            { chat: selfChat, text: 'precreate_1', onSendSettled: secSettled[1] },
            { chat: selfChat, text: 'precreate_2', onSendSettled: secSettled[2] },
          ],
        });

        await local0Dispatched.promise;
        await flushMicrotasks(10);

        closed = true;
        await closeApi(false);
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 60);
        });
        await flushMicrotasks(20);

        expect(wireAfterClose).toEqual([]);
        expect(postSendTexts).toEqual([]);
        expect(secSettled[0]).toHaveBeenCalledTimes(1);
        expect(secSettled[1]).toHaveBeenCalledTimes(1);
        expect(secSettled[2]).toHaveBeenCalledTimes(1);
      } finally {
        peerData.removeEventListener('message', onPeerData);
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }

      // --- Subcase B1: Master Tab true same-tick closeApi(false) right after getActions().sendMessages + later initApi() ---
      emittedUpdates.length = 0;
      const masterSettled = [vi.fn(), vi.fn()];
      getActions().sendMessages({
        sendParams: [
          { chat: selfChat, text: 'master_precreate_0', onSendSettled: masterSettled[0] },
          { chat: selfChat, text: 'master_precreate_1', onSendSettled: masterSettled[1] },
        ],
      });
      await closeApi(false);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 50);
      });
      await flushMicrotasks(20);

      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 40);
      });
      await flushMicrotasks(20);

      expect(postSendTexts).toEqual([]);
      expect(emittedUpdates.filter((u) => u['@type'] === 'newMessage')).toHaveLength(0);
      expect(masterSettled[0]).toHaveBeenCalledTimes(1);
      expect(masterSettled[1]).toHaveBeenCalledTimes(1);

      // --- Subcase B2: Master Tab closeApi(false) mid-precreateLocalMessagesSequentially (after teactn drain enters sendMessageLocal) + later initApi() ---
      emittedUpdates.length = 0;
      const midSettled = [vi.fn(), vi.fn()];
      getActions().sendMessages({
        sendParams: [
          { chat: selfChat, text: 'master_mid_precreate_0', onSendSettled: midSettled[0] },
          { chat: selfChat, text: 'master_mid_precreate_1', onSendSettled: midSettled[1] },
        ],
      });
      // Drain teactn queueMicrotask so sendMessages enters precreateLocalMessagesSequentially -> callApi('sendMessageLocal')
      await Promise.resolve();
      await closeApi(false);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 50);
      });
      await flushMicrotasks(20);

      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 40);
      });
      await flushMicrotasks(20);

      expect(postSendTexts).toEqual([]);
      expect(emittedUpdates.filter((u) => u['@type'] === 'newMessage')).toHaveLength(0);
      expect(midSettled[0]).toHaveBeenCalledTimes(1);
      expect(midSettled[1]).toHaveBeenCalledTimes(1);

      // --- Subcase C: Master Tab closeApi(false) on sendMessage action (attachments -> sendWithVideoProcessing) + later initApi() ---
      emittedUpdates.length = 0;
      uploadSpy.mockClear();
      getActions().sendMessage({
        messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
        attachments: [makeAttachment(0, false), makeAttachment(1, false)],
        shouldGroupMessages: true,
        tabId,
      });
      await Promise.resolve();
      await closeApi(false);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 50);
      });
      await flushMicrotasks(20);

      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 40);
      });
      await flushMicrotasks(20);

      expect(uploadSpy).not.toHaveBeenCalled();
      expect(postSendTexts).toEqual([]);
      expect(emittedUpdates.filter((u) => u['@type'] === 'newMessage')).toHaveLength(0);
    });

    it('aborts hoisted awaitBatchRafAndFilterAlive in sendMessages & retrySendMessage on closeApi (I5 P1-2)', async () => {
      const postSendTexts: string[] = [];
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation((endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send') {
          const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}');
          postSendTexts.push(String(body.payload?.text || 'unknown'));
        }
        return Promise.resolve({});
      });

      // --- Subcase A: Master Tab closeApi(false) during sendMessages hoisted RAF window + later initApi() ---
      const local0: ApiMessage = {
        id: 8950.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: { text: { text: 'raf_ghost_0' } },
      };
      const local1: ApiMessage = {
        id: 8950.000102,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: { text: { text: 'raf_ghost_1' } },
      };
      seedGlobalForChat(selfChat, [local0, local1]);

      const rafSettled0 = vi.fn();
      const rafSettled1 = vi.fn();
      getActions().sendMessages({
        sendParams: [
          {
            chat: selfChat,
            text: 'raf_ghost_0',
            replyInfo: { type: 'message', replyToMsgId: 55 },
            localMessage: local0,
            onSendSettled: rafSettled0,
          },
          {
            chat: selfChat,
            text: 'raf_ghost_1',
            localMessage: local1,
            onSendSettled: rafSettled1,
          },
        ],
      });
      // Advance microtasks so precreateLocalMessagesSequentially resolves and enters awaitBatchRafAndFilterAlive (rafPromise)
      await flushMicrotasks(10);
      await closeApi(false);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 60);
      });
      await flushMicrotasks(20);

      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 40);
      });
      await flushMicrotasks(20);

      expect(postSendTexts).toEqual([]);
      expect(rafSettled0).toHaveBeenCalledTimes(1);
      expect(rafSettled1).toHaveBeenCalledTimes(1);

      // --- Subcase B: Secondary Tab closeApi(false) during retrySendMessage hoisted RAF window ---
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 99991;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const failedRetry0: ApiMessage = {
        id: 8960.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_retry_raf_close',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        replyInfo: { type: 'message', replyToMsgId: 77 },
        content: { text: { text: 'retry_raf_0' } },
      };
      const failedRetry1: ApiMessage = {
        id: 8960.000102,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_retry_raf_close',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        content: { text: { text: 'retry_raf_1' } },
      };
      const { tabId } = seedGlobalForChat(selfChat, [failedRetry0, failedRetry1]);
      rememberFailedSendParams({
        chat: selfChat,
        text: 'retry_raf_0',
        groupedId: 'alb_retry_raf_close',
        replyInfo: { type: 'message', replyToMsgId: 77 },
        localMessage: failedRetry0,
      });
      rememberFailedSendParams({
        chat: selfChat,
        text: 'retry_raf_1',
        groupedId: 'alb_retry_raf_close',
        localMessage: failedRetry1,
      });

      const sendOrForwardRpcs = new Set([
        'sendMessage', 'sendApiMessage', 'sendMessageLocal', 'forwardApiMessages', 'forwardMessages',
      ]);
      const wireAfterClose: string[] = [];
      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        const {
          name, messageId, token, args,
        } = data;
        if (!sendOrForwardRpcs.has(String(name))) return;
        wireAfterClose.push(`${String(name)}:${String(args[0]?.text || '')}`);
        void callApiLocal(name, ...(args as [])).then((res) => {
          handleMethodResponse({ token, messageId, response: res });
        });
      };
      peerData.addEventListener('message', onPeerData);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        getActions().retrySendMessage({
          chatId: selfChatId,
          messageId: failedRetry0.id,
          groupedId: 'alb_retry_raf_close',
          tabId,
        });
        // Drain teactn microtask so retrySendMessage marks pending and parks in hoisted RAF window
        await Promise.resolve();
        expect(
          selectChatMessage(getGlobal(), selfChatId, failedRetry0.id)?.sendingState,
        ).toBe('messageSendingStatePending');
        await closeApi(false);
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 60);
        });
        await flushMicrotasks(20);

        expect(wireAfterClose).toEqual([]);
        expect(postSendTexts).toEqual([]);
        expect(getFailedSendParams(selfChatId, failedRetry0.id)).toBeDefined();
        expect(getFailedSendParams(selfChatId, failedRetry1.id)).toBeDefined();
      } finally {
        peerData.removeEventListener('message', onPeerData);
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }

      // --- Subcase C: Master Tab closeApi(false) during retrySendMessage hoisted RAF window + later initApi() ---
      const masterRetry0: ApiMessage = {
        ...failedRetry0,
        id: 8970.000101,
        groupedId: 'alb_master_retry_raf_close',
        sendingState: 'messageSendingStateFailed',
      };
      const masterRetry1: ApiMessage = {
        ...failedRetry1,
        id: 8970.000102,
        groupedId: 'alb_master_retry_raf_close',
        sendingState: 'messageSendingStateFailed',
      };
      seedGlobalForChat(selfChat, [masterRetry0, masterRetry1]);
      rememberFailedSendParams({
        chat: selfChat,
        text: 'retry_raf_0',
        groupedId: 'alb_master_retry_raf_close',
        replyInfo: { type: 'message', replyToMsgId: 77 },
        localMessage: masterRetry0,
      });
      rememberFailedSendParams({
        chat: selfChat,
        text: 'retry_raf_1',
        groupedId: 'alb_master_retry_raf_close',
        localMessage: masterRetry1,
      });

      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: masterRetry0.id,
        groupedId: 'alb_master_retry_raf_close',
        tabId,
      });
      await Promise.resolve();
      expect(
        selectChatMessage(getGlobal(), selfChatId, masterRetry0.id)?.sendingState,
      ).toBe('messageSendingStatePending');
      await closeApi(false);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 60);
      });
      await flushMicrotasks(20);

      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 40);
      });
      await flushMicrotasks(20);

      expect(postSendTexts).toEqual([]);
      expect(getFailedSendParams(selfChatId, masterRetry0.id)).toBeDefined();
      expect(getFailedSendParams(selfChatId, masterRetry1.id)).toBeDefined();
    });

    it('returns undefined with 0 ghost placeholders/forwards on same-tick closeApi for local RPCs (I5 P2-1)', async () => {
      seedGlobalForChat(selfChat);
      emittedUpdates.length = 0;

      const forwardPostCalls: string[] = [];
      const toastSpy = vi.spyOn(fdbClient, 'showToast').mockImplementation(() => undefined);
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation((endpoint: string) => {
        if (endpoint === '/api/v1/messages/forward' || endpoint === '/api/v1/messages/send') {
          forwardPostCalls.push(endpoint);
        }
        return Promise.resolve({ ok: true });
      });

      const fwdSourceMsgId = goMsgIdToTgNum(selfChatId, 'go_i5_same_tick_fwd_1');
      const fwdSourceMsg: ApiMessage = {
        id: fwdSourceMsgId,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        content: { text: { text: 'same_tick_fwd_payload' } },
      };

      const localP = callApiLocal('sendMessageLocal', {
        chat: selfChat,
        text: 'ghost_local_placeholder',
      } as any);
      const fwdApiP = callApiLocal('forwardApiMessages', {
        fromChat: selfChat,
        toChat: selfChat,
        messages: [fwdSourceMsg],
      } as any);
      const fwdMsgP = callApiLocal('forwardMessages', {
        fromChat: selfChat,
        toChat: selfChat,
        messages: [fwdSourceMsg],
      } as any);

      // Same-tick teardown before dispatchFdbV34Method yields
      await closeApi(false);

      const [localRes, fwdApiRes, fwdMsgRes] = await Promise.all([localP, fwdApiP, fwdMsgP]);
      await flushMicrotasks(15);

      expect(localRes).toBeUndefined();
      expect(fwdApiRes).toBeUndefined();
      expect(fwdMsgRes).toBeUndefined();
      expect(emittedUpdates.filter((u) => u['@type'] === 'newMessage')).toHaveLength(0);
      expect(forwardPostCalls).toEqual([]);
      expect(toastSpy).not.toHaveBeenCalled();

      // Re-init API and verify both sendMessageLocal & forwardApiMessages work normally under the new epoch
      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);

      const freshLocal = await callApiLocal('sendMessageLocal', {
        chat: selfChat,
        text: 'fresh_local_after_reinit',
      } as any);
      const freshFwd = await callApiLocal('forwardApiMessages', {
        fromChat: selfChat,
        toChat: selfChat,
        messages: [fwdSourceMsg],
      } as any);

      expect(freshLocal).toBeDefined();
      expect(emittedUpdates.filter((u) => u['@type'] === 'newMessage')).toHaveLength(1);
      expect(freshFwd).toBe(true);
      expect(forwardPostCalls).toEqual(['/api/v1/messages/forward']);
    });
  });

  describe('WEB-1b: Album failed surfacing, click-to-resend idempotency, bounded cache, UI component & reload fallback', () => {
    it('selectAlbumOutgoingStatus handles stale album props on heal & server promotion, returns pending during retry (zero status inversion), and surfaces IDocumentGroup partial failures', async () => {
      const mainMessage: ApiMessage = {
        id: 500,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'grp_partial',
        isInAlbum: true,
        sendingState: undefined,
        content: { photo: { id: 'p_500', mediaType: 'photo', sizes: [] } as any },
      };
      const failedSibling: ApiMessage = {
        id: 500.000102,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'grp_partial',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        content: { photo: { id: 'p_501', mediaType: 'photo', sizes: [] } as any },
      };

      const { global } = seedGlobalForChat(selfChat, [mainMessage, failedSibling], 600);
      const album: IAlbum = {
        albumId: 'grp_partial',
        messages: [mainMessage, failedSibling],
        mainMessage,
        hasMultipleCaptions: false,
      };

      // 1. Partial failure surfaces 'failed' even though mainMessage is already 'read'
      expect(selectAlbumOutgoingStatus(global, selfChatId, MAIN_THREAD_ID, mainMessage, 'thread', album)).toBe('failed');

      // 2. During retry (sibling transitioned to pending), album returns 'pending' (NEVER flashes 'read'!)
      const retryingGlobal = updateChatMessage(global, selfChatId, failedSibling.id, {
        sendingState: 'messageSendingStatePending',
      });
      expect(
        selectAlbumOutgoingStatus(retryingGlobal, selfChatId, MAIN_THREAD_ID, mainMessage, 'thread', album),
      ).toBe('pending');

      // 3. In-place heal (sendingState -> undefined) returns 'read' even when passing the ORIGINAL stale album prop!
      const healedGlobal = updateChatMessage(global, selfChatId, failedSibling.id, { sendingState: undefined });
      expect(
        selectAlbumOutgoingStatus(healedGlobal, selfChatId, MAIN_THREAD_ID, mainMessage, 'thread', album),
      ).toBe('read');

      // 4. Server promotion (updateMessageSendSucceeded deleting localId 500.000102 -> serverId 501) returns 'read' with ORIGINAL stale album prop!
      getActions().apiUpdate({
        '@type': 'updateMessageSendSucceeded',
        chatId: selfChatId,
        localId: failedSibling.id,
        message: { ...failedSibling, id: 501, sendingState: undefined },
      });
      await waitForCondition(() => selectChatMessage(getGlobal(), selfChatId, failedSibling.id) === undefined);
      expect(
        selectAlbumOutgoingStatus(getGlobal(), selfChatId, MAIN_THREAD_ID, mainMessage, 'thread', album),
      ).toBe('read');

      // 5. IDocumentGroup partial failure (doc1 failed, doc2 succeeded/read & renders MessageMeta)
      const failedDoc1: ApiMessage = {
        id: 550.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'doc_grp_partial',
        isInAlbum: false,
        sendingState: 'messageSendingStateFailed',
        content: {
          document: {
            id: 'd_550_1',
            mediaType: 'document',
            fileName: 'report1.pdf',
            size: 1024,
            mimeType: 'application/pdf',
          } as any,
        },
      };
      const succeededDoc2: ApiMessage = {
        id: 551,
        chatId: selfChatId,
        date: 1700000001,
        isOutgoing: true,
        groupedId: 'doc_grp_partial',
        isInAlbum: false,
        sendingState: undefined,
        content: {
          document: {
            id: 'd_550_2',
            mediaType: 'document',
            fileName: 'report2.pdf',
            size: 2048,
            mimeType: 'application/pdf',
          } as any,
        },
      };
      const { global: docGlobal } = seedGlobalForChat(selfChat, [failedDoc1, succeededDoc2], 600);
      const documentGroup: IDocumentGroup = {
        documentGroupId: 'doc_grp_partial',
        firstMessageId: failedDoc1.id,
        messages: [failedDoc1, succeededDoc2],
      };

      expect(
        selectAlbumOutgoingStatus(docGlobal, selfChatId, MAIN_THREAD_ID, succeededDoc2, 'thread', undefined, documentGroup),
      ).toBe('failed');

      const retryingDocGlobal = updateChatMessage(docGlobal, selfChatId, failedDoc1.id, {
        sendingState: 'messageSendingStatePending',
      });
      expect(
        selectAlbumOutgoingStatus(
          retryingDocGlobal, selfChatId, MAIN_THREAD_ID, succeededDoc2, 'thread', undefined, documentGroup,
        ),
      ).toBe('pending');

      const healedDocGlobal = updateChatMessage(docGlobal, selfChatId, failedDoc1.id, {
        sendingState: undefined,
      });
      expect(
        selectAlbumOutgoingStatus(
          healedDocGlobal, selfChatId, MAIN_THREAD_ID, succeededDoc2, 'thread', undefined, documentGroup,
        ),
      ).toBe('read');

      // Verify Message.tsx wires documentGroup into selectAlbumOutgoingStatus
      const messageTsxSrc = readFileSync(path.join(SRC_ROOT, 'components/middle/message/Message.tsx'), 'utf8');
      expect(messageTsxSrc).toContain(
        'selectAlbumOutgoingStatus(\n        global, chatId, threadId, message, messageListType, album, documentGroup,',
      );
    });

    it('retrySendMessage collects failed album items sorted ascending by id, prevents double-click re-entry, reuses clientMessageId idempotently, and commits sequentially', async () => {
      seedGlobalForChat(selfChat);

      // First send a 3-item album where item 0 succeeds, and items 1 & 2 fail at POST /api/v1/messages/send
      let attempt = 1;
      const attempt1ClientIdsByFileId = new Map<string, string>();
      const attempt2ClientIdsByFileId = new Map<string, string>();
      const attempt2CommitOrder: string[] = [];
      const retrySlowGate = makeDeferred<void>();
      let nextTgMsgId = 3001;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation(async (_blob, fileName) => {
        const idx = Number(fileName.match(/_(\d+)\./)?.[1] ?? -1);
        // On retry (attempt 2), make item 1 slower than item 2 to prove commit barrier still orders 1 -> 2!
        if (attempt === 2 && idx === 1) {
          await retrySlowGate.promise;
        }
        return {
          file_id: `f_retry_${idx}`,
          url: `/api/v1/media/f_retry_${idx}`,
          file_name: fileName,
          mime_type: 'image/jpeg',
          size_bytes: 50_000,
          width: 600,
          height: 400,
        };
      });

      const attempt2TtlSecs: number[] = [];
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (_endpoint: string, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body || '{}'));
        const fileId = String(body.payload?.file_id || '');
        const clientMsgId = String(body.message_id || '');

        if (attempt === 1) {
          attempt1ClientIdsByFileId.set(fileId, clientMsgId);
          if (fileId === 'f_retry_1' || fileId === 'f_retry_2') {
            throw new Error('network_timeout');
          }
        } else {
          attempt2ClientIdsByFileId.set(fileId, clientMsgId);
          attempt2CommitOrder.push(fileId);
          attempt2TtlSecs.push(Number(body.ttl_sec || 0));
        }

        const tgMsgId = nextTgMsgId++;
        return {
          tg_msg_id: tgMsgId,
          message: {
            message_id: clientMsgId,
            tg_msg_id: tgMsgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 2,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      const groupedId = 'alb_retry_idempotent';
      const sendParams: SendMessageParams[] = [0, 1, 2].map((idx) => ({
        chat: selfChat,
        attachment: makeAttachment(idx, false),
        groupedId,
        lastMessageId: 3000,
      }));

      getActions().sendMessages({ sendParams });
      await waitForCondition(() => {
        const msgs = Object.values(getGlobal().messages.byChatId[selfChatId]?.byId || {});
        return msgs.filter((m) => m.sendingState === 'messageSendingStateFailed').length === 2
          && msgs.some((m) => m.id === 3001);
      });

      // Item 0 succeeded (cache cleared), items 1 & 2 failed (cache retained!)
      const msgsById = getGlobal().messages.byChatId[selfChatId]?.byId || {};
      const allMsgs = Object.values(msgsById);
      const succeededMsg = allMsgs.find((m) => m.id === 3001);
      const failedMsgs = allMsgs
        .filter((m) => m.sendingState === 'messageSendingStateFailed')
        .sort((a, b) => a.id - b.id);

      expect(succeededMsg).toBeDefined();
      expect(failedMsgs).toHaveLength(2);
      expect(getFailedSendParams(selfChatId, failedMsgs[0].id)).toBeDefined();
      expect(getFailedSendParams(selfChatId, failedMsgs[1].id)).toBeDefined();
      // Transient barrier properties (both direct and multi-tab cloneable IDs) were stripped from cached params
      expect(getFailedSendParams(selfChatId, failedMsgs[0].id)?.waitBeforeSend).toBeUndefined();
      expect(getFailedSendParams(selfChatId, failedMsgs[0].id)?.onSendSettled).toBeUndefined();
      expect(getFailedSendParams(selfChatId, failedMsgs[0].id)?.commitBarrierId).toBeUndefined();
      expect(getFailedSendParams(selfChatId, failedMsgs[0].id)?.commitBarrierWaitId).toBeUndefined();

      // Update live chat metadata (ttlPeriod) in global state to verify retrySendMessage prefers fresh chat over cached
      const curGlobal = getGlobal();
      setGlobal({
        ...curGlobal,
        chats: {
          ...curGlobal.chats,
          byId: {
            ...curGlobal.chats.byId,
            [selfChatId]: {
              ...curGlobal.chats.byId[selfChatId],
              ttlPeriod: 86400,
            },
          },
        },
      });

      // Switch to attempt 2 and trigger retry using the SUCCEEDED mainMessage id + groupedId
      attempt = 2;
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: succeededMsg!.id,
        groupedId,
      });

      await waitForCondition(
        () => selectChatMessage(getGlobal(), selfChatId, failedMsgs[0].id)?.sendingState === 'messageSendingStatePending'
          && selectChatMessage(getGlobal(), selfChatId, failedMsgs[1].id)?.sendingState === 'messageSendingStatePending',
      );

      // Rapid double-click while pending must NOT trigger duplicate sends
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: succeededMsg!.id,
        groupedId,
      });

      await flushMicrotasks(25);
      // Item 2 uploaded fast, but waits behind item 1's commit barrier
      expect(attempt2CommitOrder).toEqual([]);

      retrySlowGate.resolve();
      await waitForCondition(() => attempt2CommitOrder.length === 2);
      await waitForCondition(
        () => getFailedSendParams(selfChatId, failedMsgs[0].id) === undefined
          && getFailedSendParams(selfChatId, failedMsgs[1].id) === undefined,
      );

      // Strict ascending order: item 1 committed before item 2; succeeded item 0 was NOT re-sent!
      expect(attempt2CommitOrder).toEqual(['f_retry_1', 'f_retry_2']);
      // Fresh chat ttlPeriod (86400) was used on retry rather than older cached chat (0)
      expect(attempt2TtlSecs).toEqual([86400, 86400]);
      // Exact same clientMessageId reused idempotently via retryClientMsgIdMap!
      expect(attempt2ClientIdsByFileId.get('f_retry_1')).toBe(attempt1ClientIdsByFileId.get('f_retry_1'));
      expect(attempt2ClientIdsByFileId.get('f_retry_2')).toBe(attempt1ClientIdsByFileId.get('f_retry_2'));
      // Cache cleared upon updateMessageSendSucceeded!
      expect(getFailedSendParams(selfChatId, failedMsgs[0].id)).toBeUndefined();
      expect(getFailedSendParams(selfChatId, failedMsgs[1].id)).toBeUndefined();
    });

    it('enforces bounded failedSendParamsByKey cache (cap 200 FIFO eviction), retains on fail, clears on succeed and delete', async () => {
      const dummyBarrier = createCommitBarrier();
      for (let i = 1; i <= 205; i += 1) {
        rememberFailedSendParams({
          chat: selfChat,
          text: `msg_${i}`,
          waitBeforeSend: dummyBarrier.promise,
          onSendSettled: dummyBarrier.settle,
          localMessage: {
            id: 4000 + i / 1000,
            chatId: selfChatId,
            date: 1700000000,
            isOutgoing: true,
            sendingState: 'messageSendingStatePending',
            content: { text: { text: `msg_${i}` } },
          },
        });
      }

      // Bounded at 200; oldest 5 entries (1..5) evicted FIFO, 6..205 retained
      expect(getFailedSendParamsCacheSize()).toBe(200);
      expect(getFailedSendParams(selfChatId, 4000 + 1 / 1000)).toBeUndefined();
      expect(getFailedSendParams(selfChatId, 4000 + 5 / 1000)).toBeUndefined();
      expect(getFailedSendParams(selfChatId, 4000 + 6 / 1000)?.text).toBe('msg_6');
      expect(getFailedSendParams(selfChatId, 4000 + 205 / 1000)?.text).toBe('msg_205');
      expect(getFailedSendParams(selfChatId, 4000 + 205 / 1000)?.waitBeforeSend).toBeUndefined();
      expect(getFailedSendParams(selfChatId, 4000 + 205 / 1000)?.onSendSettled).toBeUndefined();

      // Seed messages into global state to test real apiUpdaters lifecycle
      const failId = 4000 + 204 / 1000;
      const okId = 4000 + 205 / 1000;
      const delId = 4000 + 203 / 1000;
      const makeLocal = (id: number): ApiMessage => ({
        id,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: { text: { text: `m_${id}` } },
      });
      seedGlobalForChat(selfChat, [makeLocal(delId), makeLocal(failId), makeLocal(okId)]);

      // updateMessageSendFailed retains cached params
      getActions().apiUpdate({
        '@type': 'updateMessageSendFailed',
        chatId: selfChatId,
        localId: failId,
        error: 'net_err',
      });
      await waitForCondition(
        () => selectChatMessage(getGlobal(), selfChatId, failId)?.sendingState === 'messageSendingStateFailed',
      );
      expect(getFailedSendParams(selfChatId, failId)).toBeDefined();

      // updateMessageSendSucceeded deletes cached params
      getActions().apiUpdate({
        '@type': 'updateMessageSendSucceeded',
        chatId: selfChatId,
        localId: okId,
        message: { ...makeLocal(okId), id: 4999, sendingState: undefined },
      });
      await waitForCondition(() => getFailedSendParams(selfChatId, okId) === undefined);
      expect(getFailedSendParams(selfChatId, okId)).toBeUndefined();

      // deleteMessages deletes cached params
      getActions().apiUpdate({
        '@type': 'deleteMessages',
        chatId: selfChatId,
        ids: [delId],
      });
      await waitForCondition(() => getFailedSendParams(selfChatId, delId) === undefined);
      expect(getFailedSendParams(selfChatId, delId)).toBeUndefined();

      clearFailedSendParams(selfChatId, failId);
      expect(getFailedSendParams(selfChatId, failId)).toBeUndefined();
    });

    it('handles reload-expired retry fallback: resends plain text (with reply metadata) and shows Chinese toast for expired media without sticking in pending', async () => {
      const failedTextMsg: ApiMessage = {
        id: 6000.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStateFailed',
        replyInfo: { type: 'message', replyToMsgId: 5999 },
        content: { text: { text: 'reload fallback hello' } },
      };
      const failedMediaMsg: ApiMessage = {
        id: 6000.000102,
        chatId: selfChatId,
        date: 1700000001,
        isOutgoing: true,
        sendingState: 'messageSendingStateFailed',
        content: {
          photo: { id: 'expired_photo_1', mediaType: 'photo', sizes: [] } as any,
          text: { text: 'caption with expired blob' },
        },
      };

      const { tabId } = seedGlobalForChat(selfChat, [failedTextMsg, failedMediaMsg]);
      // Ensure cache is empty (simulating full page reload)
      resetFailedSendParamsCache();

      const sentPayloads: any[] = [];
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        expect(endpoint).toBe('/api/v1/messages/send');
        const body = JSON.parse(String(init?.body || '{}'));
        sentPayloads.push(body);
        return {
          tg_msg_id: 6001,
          message: {
            message_id: body.message_id,
            tg_msg_id: 6001,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 1,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      // 1. Plain-text message without cache -> resets to pending and resends successfully (including reply metadata)
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: failedTextMsg.id,
        tabId,
      });
      await waitForCondition(
        () => sentPayloads.length === 1 && selectChatMessage(getGlobal(), selfChatId, 6001) !== undefined,
      );
      expect(sentPayloads).toHaveLength(1);
      expect(sentPayloads[0].payload.text).toBe('reload fallback hello');
      expect(selectChatMessage(getGlobal(), selfChatId, 6001)?.sendingState).toBeUndefined();

      // 2. Media message without cache -> emits Chinese toast and stays 'messageSendingStateFailed' (NOT stuck in pending!)
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: failedMediaMsg.id,
        tabId,
      });
      await waitForCondition(() => (
        (getGlobal().byTabId[tabId]?.notifications || []).some(
          (n) => n.message === '原附件缓存已失效，请重新选择发送',
        )
      ));

      expect(sentPayloads).toHaveLength(1); // No network send attempted for expired media
      expect(selectChatMessage(getGlobal(), selfChatId, failedMediaMsg.id)?.sendingState).toBe('messageSendingStateFailed');
      const notifications = getGlobal().byTabId[tabId]?.notifications || [];
      expect(notifications.some((n) => n.message === '原附件缓存已失效，请重新选择发送')).toBe(true);
    });

    it('renders MessageOutgoingStatus with button semantics, stopPropagation on click & Enter/Space, cleans up stale failed slide on transition, and keeps LastMessageMeta non-interactive', async () => {
      const container = document.createElement('div');
      document.body.appendChild(container);

      try {
        const parentClickSpy = vi.fn();
        const failedClickSpy = vi.fn();

        TeactDOM.render(
          createElement(
            'div',
            { onClick: parentClickSpy },
            createElement(MessageOutgoingStatus, {
              status: 'failed',
              onFailedClick: failedClickSpy,
            }),
          ) as VirtualElement,
          container,
        );

        const failedEl = container.querySelector('.MessageOutgoingStatus--failed') as HTMLDivElement | null;
        expect(failedEl).not.toBeNull();
        expect(failedEl?.getAttribute('role')).toBe('button');
        expect(failedEl?.getAttribute('tabindex')).toBe('0');
        expect(failedEl?.getAttribute('title')).toBe('点击重发');
        expect(failedEl?.getAttribute('aria-label')).toBe('点击重发');
        expect(failedEl?.classList.contains('MessageOutgoingStatus--clickable')).toBe(true);

        // Mouse click invokes onFailedClick and stops propagation to parent
        failedEl!.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }));
        expect(failedClickSpy).toHaveBeenCalledTimes(1);
        expect(parentClickSpy).not.toHaveBeenCalled();

        // Enter key triggers onFailedClick with preventDefault & stopPropagation
        const enterEvt = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true });
        failedEl!.dispatchEvent(enterEvt);
        expect(failedClickSpy).toHaveBeenCalledTimes(2);
        expect(enterEvt.defaultPrevented).toBe(true);

        // Space key triggers onFailedClick with preventDefault & stopPropagation
        const spaceEvt = new KeyboardEvent('keydown', { key: ' ', bubbles: true, cancelable: true });
        failedEl!.dispatchEvent(spaceEvt);
        expect(failedClickSpy).toHaveBeenCalledTimes(3);
        expect(spaceEvt.defaultPrevented).toBe(true);

        // Unrelated key does NOT trigger onFailedClick
        const otherEvt = new KeyboardEvent('keydown', { key: 'a', bubbles: true, cancelable: true });
        failedEl!.dispatchEvent(otherEvt);
        expect(failedClickSpy).toHaveBeenCalledTimes(3);

        // Non-interactive mode (no onFailedClick): no button role, no tabIndex, no title
        TeactDOM.render(
          createElement(MessageOutgoingStatus, { status: 'failed' }) as VirtualElement,
          container,
        );
        const nonInteractiveEl = container.querySelector('.MessageOutgoingStatus--failed') as HTMLDivElement | null;
        expect(nonInteractiveEl?.getAttribute('role')).toBeNull();
        expect(nonInteractiveEl?.getAttribute('tabindex')).toBeNull();
        expect(nonInteractiveEl?.getAttribute('title')).toBeNull();
        expect(nonInteractiveEl?.classList.contains('MessageOutgoingStatus--clickable')).toBe(false);

        // Source-level contract checks: LastMessageMeta remains strictly non-interactive; MessageMeta wires retrySendMessage
        const lastMetaSrc = readFileSync(path.join(SRC_ROOT, 'components/common/LastMessageMeta.tsx'), 'utf8');
        expect(lastMetaSrc).toContain('<MessageOutgoingStatus status={outgoingStatus} />');
        expect(lastMetaSrc).not.toContain('onFailedClick');

        const messageMetaSrc = readFileSync(path.join(SRC_ROOT, 'components/middle/message/MessageMeta.tsx'), 'utf8');
        expect(messageMetaSrc).toContain('retrySendMessage');
        expect(messageMetaSrc).toContain("outgoingStatus === 'failed' && !message.isScheduled ? handleFailedClick : undefined");

        // Verify Transition shouldCleanup unmounts stale clickable failed slide on failed -> succeeded transition
        const cleanupContainer = document.createElement('div');
        document.body.appendChild(cleanupContainer);
        try {
          const cleanupClickSpy = vi.fn();
          TeactDOM.render(
            createElement(MessageOutgoingStatus, {
              status: 'failed',
              onFailedClick: cleanupClickSpy,
            }) as VirtualElement,
            cleanupContainer,
          );
          expect(cleanupContainer.querySelector('.MessageOutgoingStatus--failed[role="button"]')).not.toBeNull();

          TeactDOM.render(
            createElement(MessageOutgoingStatus, {
              status: 'succeeded',
              onFailedClick: cleanupClickSpy,
            }) as VirtualElement,
            cleanupContainer,
          );

          const toSlide = cleanupContainer.querySelector('.Transition_slide-to');
          if (toSlide) {
            toSlide.dispatchEvent(new Event('animationend', { bubbles: false }));
          }
          await waitForCondition(() => cleanupContainer.querySelector('.MessageOutgoingStatus--failed') === null);

          // With shouldCleanup enabled, stale failed slide & button are removed cleanly from DOM
          expect(cleanupContainer.querySelector('.MessageOutgoingStatus--failed')).toBeNull();
          expect(cleanupContainer.querySelector('[role="button"]')).toBeNull();
          expect(cleanupContainer.querySelector('.icon-check')).not.toBeNull();
        } finally {
          TeactDOM.render(undefined, cleanupContainer);
          cleanupContainer.remove();
        }

        // Verify SCSS scopes pointer-events: auto strictly to active Transition slide
        const statusScssSrc = readFileSync(path.join(SRC_ROOT, 'components/common/MessageOutgoingStatus.scss'), 'utf8');
        expect(statusScssSrc).toContain('.Transition_slide-active .MessageOutgoingStatus--clickable');
        expect(statusScssSrc).not.toMatch(/\.MessageOutgoingStatus--clickable\s*\{\s*cursor:\s*pointer;\s*pointer-events:\s*auto;/);
      } finally {
        TeactDOM.render(undefined, container);
        container.remove();
      }
    });

    it('selectAlbumOutgoingStatus handles messageListType === scheduled directly without misreading colliding regular byId (P2-3)', () => {
      const collidingRegularFailed: ApiMessage = {
        id: 9001,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStateFailed',
        content: { text: { text: 'regular failed colliding id' } },
      };
      const schedAlbum1: ApiMessage = {
        id: 9001,
        chatId: selfChatId,
        date: 1700003600,
        isOutgoing: true,
        isScheduled: true,
        groupedId: 'sched_alb_healed',
        isInAlbum: true,
        sendingState: undefined,
        content: { photo: { id: 'sp_1', mediaType: 'photo', sizes: [] } as any },
      };
      const schedAlbum2: ApiMessage = {
        id: 9002,
        chatId: selfChatId,
        date: 1700003600,
        isOutgoing: true,
        isScheduled: true,
        groupedId: 'sched_alb_healed',
        isInAlbum: true,
        sendingState: undefined,
        content: { photo: { id: 'sp_2', mediaType: 'photo', sizes: [] } as any },
      };
      const schedSingleFail: ApiMessage = {
        id: 9099,
        chatId: selfChatId,
        date: 1700003601,
        isOutgoing: true,
        isScheduled: true,
        sendingState: 'messageSendingStateFailed',
        content: { text: { text: 'single scheduled fail' } },
      };
      const schedSinglePending: ApiMessage = {
        id: 9098,
        chatId: selfChatId,
        date: 1700003601,
        isOutgoing: true,
        isScheduled: true,
        sendingState: 'messageSendingStatePending',
        content: { text: { text: 'single scheduled pending' } },
      };

      const { global: baseGlobal } = seedGlobalForChat(selfChat, [collidingRegularFailed], 9500);
      const scheduledGlobal: GlobalState = {
        ...baseGlobal,
        scheduledMessages: {
          ...baseGlobal.scheduledMessages,
          byChatId: {
            ...baseGlobal.scheduledMessages.byChatId,
            [selfChatId]: {
              byId: {
                [schedAlbum1.id]: schedAlbum1,
                [schedAlbum2.id]: schedAlbum2,
                [schedSingleFail.id]: schedSingleFail,
                [schedSinglePending.id]: schedSinglePending,
              },
            },
          },
        },
      };

      const schedAlbum: IAlbum = {
        albumId: 'sched_alb_healed',
        messages: [schedAlbum1, schedAlbum2],
        mainMessage: schedAlbum1,
        hasMultipleCaptions: false,
      };

      // 1. Healed scheduled album whose mainMessage.id collides with a FAILED regular message returns 'succeeded'
      expect(
        selectAlbumOutgoingStatus(scheduledGlobal, selfChatId, MAIN_THREAD_ID, schedAlbum1, 'scheduled', schedAlbum),
      ).toBe('succeeded');

      // 2. Single failed scheduled message (absent from regular byId) returns 'failed' (NOT 'read')
      expect(
        selectAlbumOutgoingStatus(scheduledGlobal, selfChatId, MAIN_THREAD_ID, schedSingleFail, 'scheduled'),
      ).toBe('failed');

      // 3. Single pending scheduled message returns 'pending'
      expect(
        selectAlbumOutgoingStatus(scheduledGlobal, selfChatId, MAIN_THREAD_ID, schedSinglePending, 'scheduled'),
      ).toBe('pending');
    });

    it('aborts retrySendMessage cleanly with zero /api/v1/messages/send calls when local reply message is deleted synchronously during rafPromise() (P2-4)', async () => {
      const apiFetchSpy = vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return {} as any;
        const body = JSON.parse(String(init?.body || '{}'));
        return {
          tg_msg_id: 8551,
          message: {
            message_id: body.message_id,
            tg_msg_id: 8551,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 1,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      // Subcase A: Single failed reply message deleted synchronously during sendMessage rafPromise()
      const failedReplySingle: ApiMessage = {
        id: 8500.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStateFailed',
        replyInfo: { type: 'message', replyToMsgId: 42 },
        content: { text: { text: 'deleted during single raf' } },
      };
      const { tabId } = seedGlobalForChat(selfChat, [failedReplySingle]);
      rememberFailedSendParams({
        chat: selfChat,
        text: 'deleted during single raf',
        replyInfo: { type: 'message', replyToMsgId: 42 },
        localMessage: failedReplySingle,
      });

      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: failedReplySingle.id,
        tabId,
      });
      getActions().deleteMessages({
        messageIds: [failedReplySingle.id],
        messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
        tabId,
      });

      await new Promise<void>((resolve) => {
        setTimeout(resolve, 60);
      });
      await flushMicrotasks(15);

      const singleSendCalls = apiFetchSpy.mock.calls.filter(([ep]) => ep === '/api/v1/messages/send');
      expect(singleSendCalls).toHaveLength(0);
      expect(getFailedSendParams(selfChatId, failedReplySingle.id)).toBeUndefined();

      // Subcase B: Multi-item failed reply batch where item 0 is deleted during hoisted batch rafPromise()
      apiFetchSpy.mockClear();
      const failedBatch0: ApiMessage = {
        id: 8500.000201,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_del_batch_raf',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        replyInfo: { type: 'message', replyToMsgId: 42 },
        content: { text: { text: 'batch_item_0_deleted' } },
      };
      const failedBatch1: ApiMessage = {
        id: 8500.000202,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_del_batch_raf',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        content: { text: { text: 'batch_item_1_alive' } },
      };
      seedGlobalForChat(selfChat, [failedBatch0, failedBatch1]);
      rememberFailedSendParams({
        chat: selfChat,
        text: 'batch_item_0_deleted',
        groupedId: 'alb_del_batch_raf',
        replyInfo: { type: 'message', replyToMsgId: 42 },
        localMessage: failedBatch0,
      });
      rememberFailedSendParams({
        chat: selfChat,
        text: 'batch_item_1_alive',
        groupedId: 'alb_del_batch_raf',
        localMessage: failedBatch1,
      });

      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: failedBatch0.id,
        groupedId: 'alb_del_batch_raf',
        tabId,
      });
      getActions().deleteMessages({
        messageIds: [failedBatch0.id],
        messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
        tabId,
      });

      await waitForCondition(() => apiFetchSpy.mock.calls.filter(([ep]) => ep === '/api/v1/messages/send').length === 1);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 40);
      });
      await flushMicrotasks(15);

      const batchSendCalls = apiFetchSpy.mock.calls.filter(([ep]) => ep === '/api/v1/messages/send');
      expect(batchSendCalls).toHaveLength(1);
      const sentBody = JSON.parse(String(batchSendCalls[0][1]?.body || '{}'));
      expect(sentBody.payload?.text).toBe('batch_item_1_alive');
    });
  });

  describe('Iteration 6: isApiClosed lifecycle recovery, multitab post-close guard, retry state restore, idempotency & Secondary cancelApiProgress', () => {
    const setTabStatePatch = (tabId: number, patch: Partial<GlobalState['byTabId'][number]>) => {
      const current = getGlobal();
      setGlobal({
        ...current,
        byTabId: {
          ...current.byTabId,
          [tabId]: {
            ...current.byTabId[tabId],
            ...patch,
          },
        },
      });
    };

    const setPasscodeLocked = (isScreenLocked: boolean) => {
      const current = getGlobal();
      setGlobal({
        ...current,
        passcode: {
          ...current.passcode,
          hasPasscode: true,
          isScreenLocked,
        },
      });
    };

    it('FIX-1 (ATK-I5-1D): recovers Secondary Tab via initReadOnlyApi after passcode closeApi(true), recovers demoted Master via destroyConnection, and queues Master post-unlock sends via markConnectorApiReopening', async () => {
      expect(isGramjsConnectorApiClosed).toBe(isConnectorApiClosed);
      expect(markGramjsConnectorApiReopening).toBe(markConnectorApiReopening);
      vi.spyOn(fdbFeatureFlags, 'fetchPublicConfig').mockResolvedValue(undefined);

      const committed: string[] = [];
      let nextTgId = 9100;
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send') {
          const body = JSON.parse(String(init?.body || '{}'));
          const text = String(body?.payload?.text || '');
          committed.push(`send:${text}`);
          nextTgId += 1;
          return {
            tg_msg_id: nextTgId,
            message: {
              message_id: body.message_id || `m_i6_${nextTgId}`,
              tg_msg_id: nextTgId,
              channel_id: body.channel_id,
              channel_type: body.channel_type,
              from_uid: myUid,
              msg_type: 1,
              payload_json: JSON.stringify(body.payload),
              created_at: new Date().toISOString(),
            },
          } as any;
        }
        if (endpoint === '/api/v1/messages/forward') {
          committed.push('forward');
          return { ok: true } as any;
        }
        return {} as any;
      });

      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 91101;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        const {
          name, messageId, token, args,
        } = data;
        void callApiLocal(name, ...(args as [])).then((res) => {
          handleMethodResponse({ token, messageId, response: res });
        });
      };
      peerData.addEventListener('message', onPeerData);

      try {
        // --- Subcase A: Secondary Tab Passcode Lock (closeApi(true)) -> Unlock (actions.init -> initReadOnlyApi, WITHOUT calling connector.initApi()) ---
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const fwdSourceMsgId = goMsgIdToTgNum(selfChatId, 'go_i6_sec_unlock_fwd');
        const fwdSourceMsg: ApiMessage = {
          id: fwdSourceMsgId,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          isForwardingAllowed: true,
          content: { text: { text: 'fwd_source_unlock' } },
        };
        const failedBeforeUnlock: ApiMessage = {
          id: 9101.000101,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          sendingState: 'messageSendingStateFailed',
          content: { text: { text: 'retry_after_unlock' } },
        };
        const preCloseLocal: ApiMessage = {
          id: 9101.000099,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          sendingState: 'messageSendingStatePending',
          replyInfo: { type: 'message', replyToMsgId: fwdSourceMsgId },
          content: { text: { text: 'pre_close_must_abort' } },
        };
        const { tabId } = seedGlobalForChat(selfChat, [fwdSourceMsg, failedBeforeUnlock, preCloseLocal]);
        setTabStatePatch(tabId, { isMasterTab: false });
        rememberFailedSendParams({
          chat: selfChat,
          text: 'retry_after_unlock',
          localMessage: failedBeforeUnlock,
        });

        // Launch a pre-close send parked in RAF BEFORE closeApi(true) to confirm monotonic connectorCloseEpoch still aborts it after initReadOnlyApi
        const preCloseSettled = vi.fn();
        getActions().sendMessages({
          sendParams: [{
            chat: selfChat,
            text: 'pre_close_must_abort',
            replyInfo: { type: 'message', replyToMsgId: fwdSourceMsgId },
            localMessage: preCloseLocal,
            onSendSettled: preCloseSettled,
          }],
        });
        await Promise.resolve();

        const epochBeforeClose = getConnectorCloseEpoch();
        // Mirror real lockCurrentTab(): set isScreenLocked: true before closeApi(true)
        setPasscodeLocked(true);
        await closeApi(true);
        expect(isConnectorApiClosed()).toBe(true);
        expect(getConnectorCloseEpoch()).toBe(epochBeforeClose + 1);

        // Mirror real applyUnlockedState(): clear isScreenLocked, then run Secondary Tab actions.init({ isMasterTab: false }) -> initReadOnlyApi (NEVER connector.initApi)
        setPasscodeLocked(false);
        // Restore shared-process simulated Master Tab's authenticated user (closeApi(true) cleared the shared singleton)
        fdbClient.currentUser = { uid: myUid, username: 'self', nickname: 'Self', role: 'member' };
        fdbClient.sessionId = 'sess_stage1';

        getActions().init({ tabId, isMasterTab: false });
        getActions().initApi();
        await flushMicrotasks(20);
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 40);
        });
        await flushMicrotasks(20);

        expect(isConnectorApiClosed()).toBe(false);
        expect(getConnectorCloseEpoch()).toBe(epochBeforeClose + 1);
        expect(preCloseSettled).toHaveBeenCalledTimes(1);
        expect(committed).toEqual([]);

        // In single-process tests, restore simulated Master Tab's user & idMap after closeApi(true) cleared the shared singleton
        goUserIdToTgId(myUid);
        const unlockedFwdSourceMsgId = goMsgIdToTgNum(selfChatId, 'go_i6_sec_unlock_fwd');
        fdbClient.currentUser = { uid: myUid, username: 'self', nickname: 'Self', role: 'member' };
        fdbClient.sessionId = 'sess_stage1';

        // Re-attach forward state & message list on unlocked Secondary Tab, then run ALL 4 messaging paths
        setGlobal(addChatMessagesById(getGlobal(), selfChatId, {
          [unlockedFwdSourceMsgId]: {
            ...fwdSourceMsg,
            id: unlockedFwdSourceMsgId,
          },
        }));
        setTabStatePatch(tabId, {
          isMasterTab: false,
          messageLists: [{ chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' as const }],
          forwardMessages: {
            fromChatId: selfChatId,
            toChatId: selfChatId,
            toThreadId: MAIN_THREAD_ID,
            messageIds: [unlockedFwdSourceMsgId],
          },
        });

        getActions().sendMessage({
          messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
          text: 'single_after_unlock',
          tabId,
        });
        getActions().sendMessages({
          sendParams: [{
            chat: selfChat,
            text: 'batch_after_unlock',
          }],
        });
        getActions().retrySendMessage({
          chatId: selfChatId,
          messageId: failedBeforeUnlock.id,
          tabId,
        });
        getActions().forwardMessages({ tabId });

        await waitForCondition(() => committed.length === 4, 3000);
        await flushMicrotasks(20);

        expect(committed).toContain('send:single_after_unlock');
        expect(committed).toContain('send:batch_after_unlock');
        expect(committed).toContain('send:retry_after_unlock');
        expect(committed).toContain('forward');
        expect(committed).not.toContain('send:pre_close_must_abort');

        // --- Subcase B: Master -> Secondary demotion via destroyConnection with pending web login ---
        committed.length = 0;
        await restoreToMasterTab(peerEstablish, masterTabId);
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
        seedGlobalForChat(selfChat);
        setTabStatePatch(tabId, { isMasterTab: true });

        setPendingWebLogin({
          token: 'tok_i6_demote',
          userId: myUid,
          dcId: 1,
          isTest: false,
        });
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        // Queue a pre-demotion sendMessages right before synchronous switchMultitabRole({ isMasterTab: false }) -> destroyConnection()
        getActions().sendMessages({
          sendParams: [{ chat: selfChat, text: 'pre_demotion_same_tick_must_abort' }],
        });
        getActions().switchMultitabRole({ isMasterTab: false, tabId }, { forceSyncOnIOs: true });
        expect(isConnectorApiClosed()).toBe(true);

        // Wait for closeApi(false) .then + yielded microtask so pre-demotion microtask aborts and initReadOnlyApi reopens Secondary Tab
        await waitForCondition(() => !isConnectorApiClosed(), 1000);
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 40);
        });
        await flushMicrotasks(20);

        expect(isConnectorApiClosed()).toBe(false);
        expect(committed).toEqual([]);

        // Restore simulated Master Tab's user in single-process test after Secondary initReadOnlyApi ran with empty storage
        fdbClient.currentUser = { uid: myUid, username: 'self', nickname: 'Self', role: 'member' };
        fdbClient.sessionId = 'sess_stage1';

        // Post-demotion Secondary Tab send succeeds cleanly
        getActions().sendMessages({
          sendParams: [{ chat: selfChat, text: 'post_demotion_secondary_ok' }],
        });
        await waitForCondition(() => committed.includes('send:post_demotion_secondary_ok'), 2000);
        expect(committed).toEqual(['send:post_demotion_secondary_ok']);

        // Negative guard: if screen is locked, destroyConnection must NEVER reopen isApiClosed
        setPendingWebLogin({
          token: 'tok_i6_demote_locked',
          userId: myUid,
          dcId: 1,
          isTest: false,
        });
        setPasscodeLocked(true);
        getActions().destroyConnection();
        await flushMicrotasks(20);
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 30);
        });
        expect(isConnectorApiClosed()).toBe(true);

        // --- Subcase C: Master Tab post-unlock pre-initApi async window queues sends via markConnectorApiReopening ---
        committed.length = 0;
        setPendingWebLogin(undefined);
        await restoreToMasterTab(peerEstablish, masterTabId);
        seedGlobalForChat(selfChat);
        setPasscodeLocked(true);
        setTabStatePatch(tabId, { isMasterTab: true });
        await closeApi(true);
        expect(isConnectorApiClosed()).toBe(true);

        // Locked Master Tab actions.initApi() must keep isApiClosed === true
        getActions().initApi();
        await flushMicrotasks(15);
        expect(isConnectorApiClosed()).toBe(true);

        // Unlock screen & invoke markConnectorApiReopening() BEFORE connector.initApi() runs
        goUserIdToTgId(myUid);
        fdbClient.currentUser = { uid: myUid, username: 'self', nickname: 'Self', role: 'member' };
        fdbClient.sessionId = 'sess_stage1';
        setPasscodeLocked(false);
        markConnectorApiReopening();
        expect(isConnectorApiClosed()).toBe(false);

        const queuedSettled0 = vi.fn();
        const queuedSettled1 = vi.fn();
        getActions().sendMessages({
          sendParams: [
            { chat: selfChat, text: 'master_reopen_queued_0', onSendSettled: queuedSettled0 },
            { chat: selfChat, text: 'master_reopen_queued_1', onSendSettled: queuedSettled1 },
          ],
        });
        await flushMicrotasks(15);
        // Queued in apiRequestsQueue — 0 POSTs before initApi() runs
        expect(committed).toEqual([]);

        // Now initApi() runs and flushes queued sends in strict order
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
        await waitForCondition(() => committed.length === 2, 2000);
        await flushMicrotasks(15);

        expect(committed).toEqual(['send:master_reopen_queued_0', 'send:master_reopen_queued_1']);
        expect(queuedSettled0).toHaveBeenCalledTimes(1);
        expect(queuedSettled1).toHaveBeenCalledTimes(1);
        expect(getMasterCommitBarrierCount()).toBe(0);

        // Also verify real actions.initApi() handler transitions isConnectorApiClosed() true -> false on unlocked Master Tab
        await closeApi(true);
        expect(isConnectorApiClosed()).toBe(true);
        getActions().initApi();
        await waitForCondition(() => !isConnectorApiClosed(), 1500);
        await flushMicrotasks(20);
        expect(isConnectorApiClosed()).toBe(false);
      } finally {
        setPendingWebLogin(undefined);
        peerData.removeEventListener('message', onPeerData);
        if (!isCurrentTabMaster()) {
          await restoreToMasterTab(peerEstablish, masterTabId);
        }
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('FIX-2 (ATK-I5-1E / WEB1B-I5-1G): rejects late-arriving BroadcastChannel callApi frames in multitab.ts after Master closeApi(false) with 0 ghost POSTs, 0 barriers, and undefined messageResponse', async () => {
      const { tabId } = seedGlobalForChat(selfChat);
      localStorage.removeItem(MULTITAB_STORAGE_KEY);
      await requestGlobal('test');
      setTabStatePatch(tabId, { isMasterTab: true });

      const postCalls: string[] = [];
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send' || endpoint === '/api/v1/messages/forward') {
          const body = JSON.parse(String(init?.body || '{}'));
          postCalls.push(`${endpoint}:${String(body?.payload?.text || 'fwd')}`);
        }
        return { ok: true } as any;
      });

      const observerChannel = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);
      const responses: Array<{ token?: number; messageId?: string; response?: unknown }> = [];
      const onObserverMessage = (event: MessageEvent) => {
        const data = event.data;
        if (data?.type === 'messageResponse') {
          responses.push({
            token: data.token,
            messageId: data.messageId,
            response: data.response,
          });
        }
      };
      observerChannel.addEventListener('message', onObserverMessage);

      try {
        const fwdSourceMsgId = goMsgIdToTgNum(selfChatId, 'go_i6_late_bc_fwd');
        const fwdSourceMsg: ApiMessage = {
          id: fwdSourceMsgId,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          content: { text: { text: 'late_bc_fwd' } },
        };

        // Close Master Tab API before late-arriving BroadcastChannel callApi frames are delivered
        await closeApi(false);
        expect(isConnectorApiClosed()).toBe(true);

        const secondaryToken = getCurrentTabId() + 61001;
        handleMessage({
          data: {
            type: 'callApi',
            token: secondaryToken,
            messageId: 'late_bc_send_1',
            name: 'sendMessage',
            args: [{
              chat: selfChat,
              text: 'ghost_from_secondary_after_master_close',
              commitBarrierId: 'late_bc_barrier_1',
            } as any],
          },
        });
        handleMessage({
          data: {
            type: 'callApi',
            token: secondaryToken,
            messageId: 'late_bc_fwd_2',
            name: 'forwardApiMessages',
            args: [{
              fromChat: selfChat,
              toChat: selfChat,
              messages: [fwdSourceMsg],
            } as any],
          },
        });

        await waitForCondition(() => responses.length >= 2, 1500);
        await flushMicrotasks(20);

        expect(postCalls).toEqual([]);
        expect(getMasterCommitBarrierCount()).toBe(0);
        expect(responses).toEqual(expect.arrayContaining([
          { token: secondaryToken, messageId: 'late_bc_send_1', response: undefined },
          { token: secondaryToken, messageId: 'late_bc_fwd_2', response: undefined },
        ]));
      } finally {
        observerChannel.removeEventListener('message', onObserverMessage);
        observerChannel.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('FIX-3 & FIX-4A (WEB1B-I5-1A/1B/1D/1E): restores pending -> failed on retrySendMessage closeApi(false) abort (Master/Secondary RAF, single reply RAF, mid-upload) without resurrecting deleted items and preserves retryClientMsgIdMap across teardown', async () => {
      vi.spyOn(fdbFeatureFlags, 'fetchPublicConfig').mockResolvedValue(undefined);
      const toastSpy = vi.spyOn(fdbClient, 'showToast').mockImplementation(() => undefined);

      const postRecords: Array<{ text: string; fileId?: string; clientId: string }> = [];
      let shouldFailNextSends = false;
      let nextTgId = 9300;
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return {} as any;
        const body = JSON.parse(String(init?.body || '{}'));
        const rec = {
          text: String(body?.payload?.text || ''),
          fileId: body?.payload?.file_id ? String(body.payload.file_id) : undefined,
          clientId: String(body.message_id || ''),
        };
        postRecords.push(rec);
        if (shouldFailNextSends) {
          throw new Error('simulated_network_timeout');
        }
        nextTgId += 1;
        return {
          tg_msg_id: nextTgId,
          message: {
            message_id: rec.clientId,
            tg_msg_id: nextTgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: rec.fileId ? 2 : 1,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any;
      });

      // --- Subcase A (WEB1B-I5-1A): Master Tab hoisted RAF abort + deleted sibling never resurrected ---
      const masterAlb0: ApiMessage = {
        id: 9301.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_i6_master_raf',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        replyInfo: { type: 'message', replyToMsgId: 77 },
        content: { text: { text: 'm_raf_0' } },
      };
      const masterAlb1: ApiMessage = {
        id: 9301.000102,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_i6_master_raf',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        content: { text: { text: 'm_raf_1_deleted' } },
      };
      const masterAlb2: ApiMessage = {
        id: 9301.000103,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_i6_master_raf',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        content: { text: { text: 'm_raf_2' } },
      };
      const { tabId } = seedGlobalForChat(selfChat, [masterAlb0, masterAlb1, masterAlb2]);
      [masterAlb0, masterAlb1, masterAlb2].forEach((msg, idx) => {
        rememberFailedSendParams({
          chat: selfChat,
          text: msg.content.text!.text,
          groupedId: msg.groupedId,
          ...(idx === 0 ? { replyInfo: { type: 'message', replyToMsgId: 77 } } : {}),
          localMessage: msg,
        });
      });

      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: masterAlb0.id,
        groupedId: 'alb_i6_master_raf',
        tabId,
      });
      await Promise.resolve();
      // Delete sibling #1 during RAF before closeApi(false) (marks isDeleting: true synchronously)
      getActions().deleteMessages({
        messageIds: [masterAlb1.id],
        messageList: { chatId: selfChatId, threadId: MAIN_THREAD_ID, type: 'thread' },
        tabId,
      });
      await Promise.resolve();
      await closeApi(false);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 50);
      });
      await flushMicrotasks(20);

      expect(postRecords).toEqual([]);
      expect(selectChatMessage(getGlobal(), selfChatId, masterAlb0.id)?.sendingState).toBe('messageSendingStateFailed');
      // Deleting sibling was NOT flipped back to failed (never resurrected as retryable)
      const deletingSibling = selectChatMessage(getGlobal(), selfChatId, masterAlb1.id);
      expect(!deletingSibling || (deletingSibling.isDeleting && deletingSibling.sendingState !== 'messageSendingStateFailed')).toBe(true);
      expect(selectChatMessage(getGlobal(), selfChatId, masterAlb2.id)?.sendingState).toBe('messageSendingStateFailed');
      const albForUi: IAlbum = {
        albumId: 'alb_i6_master_raf',
        messages: [masterAlb0, masterAlb2],
        mainMessage: masterAlb0,
        hasMultipleCaptions: false,
      };
      expect(selectAlbumOutgoingStatus(getGlobal(), selfChatId, MAIN_THREAD_ID, masterAlb0, 'thread', albForUi)).toBe('failed');

      // Re-init and click retry again -> surviving 2 items commit cleanly
      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: masterAlb0.id,
        groupedId: 'alb_i6_master_raf',
        tabId,
      });
      await waitForCondition(() => postRecords.length === 2, 2000);
      expect(postRecords.map((r) => r.text)).toEqual(['m_raf_0', 'm_raf_2']);

      // --- Subcase B (WEB1B-I5-1B): Secondary Tab hoisted RAF abort via real multitab -> initReadOnlyApi -> retry ---
      postRecords.length = 0;
      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 93201;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);
      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        const {
          name, messageId, token, args,
        } = data;
        void callApiLocal(name, ...(args as [])).then((res) => {
          handleMethodResponse({ token, messageId, response: res });
        });
      };
      peerData.addEventListener('message', onPeerData);

      try {
        await demoteToSecondaryTab(peerEstablish, masterTabId);
        const secAlb0: ApiMessage = {
          id: 9302.000101,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          groupedId: 'alb_i6_sec_raf',
          isInAlbum: true,
          sendingState: 'messageSendingStateFailed',
          replyInfo: { type: 'message', replyToMsgId: 88 },
          content: { text: { text: 'sec_raf_0' } },
        };
        const secAlb1: ApiMessage = {
          id: 9302.000102,
          chatId: selfChatId,
          date: 1700000000,
          isOutgoing: true,
          groupedId: 'alb_i6_sec_raf',
          isInAlbum: true,
          sendingState: 'messageSendingStateFailed',
          content: { text: { text: 'sec_raf_1' } },
        };
        seedGlobalForChat(selfChat, [secAlb0, secAlb1]);
        [secAlb0, secAlb1].forEach((msg, idx) => {
          rememberFailedSendParams({
            chat: selfChat,
            text: msg.content.text!.text,
            groupedId: msg.groupedId,
            ...(idx === 0 ? { replyInfo: { type: 'message', replyToMsgId: 88 } } : {}),
            localMessage: msg,
          });
        });

        getActions().retrySendMessage({
          chatId: selfChatId,
          messageId: secAlb0.id,
          groupedId: 'alb_i6_sec_raf',
          tabId,
        });
        await Promise.resolve();
        await closeApi(false);
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 50);
        });
        await flushMicrotasks(20);

        expect(postRecords).toEqual([]);
        expect(selectChatMessage(getGlobal(), selfChatId, secAlb0.id)?.sendingState).toBe('messageSendingStateFailed');
        expect(selectChatMessage(getGlobal(), selfChatId, secAlb1.id)?.sendingState).toBe('messageSendingStateFailed');

        // Reopen Secondary Tab via initReadOnlyApi (real Secondary recovery) and retry
        await initReadOnlyApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        });
        fdbClient.currentUser = { uid: myUid, username: 'self', nickname: 'Self', role: 'member' };
        fdbClient.sessionId = 'sess_stage1';
        getActions().retrySendMessage({
          chatId: selfChatId,
          messageId: secAlb0.id,
          groupedId: 'alb_i6_sec_raf',
          tabId,
        });
        await waitForCondition(() => postRecords.length === 2, 2000);
        expect(postRecords.map((r) => r.text)).toEqual(['sec_raf_0', 'sec_raf_1']);
      } finally {
        peerData.removeEventListener('message', onPeerData);
        await restoreToMasterTab(peerEstablish, masterTabId);
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }

      // --- Subcase C (WEB1B-I5-1D): Single failed reply message aborted during sendMessage rafPromise() ---
      postRecords.length = 0;
      const singleReply: ApiMessage = {
        id: 9303.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStateFailed',
        replyInfo: { type: 'message', replyToMsgId: 99 },
        content: { text: { text: 'single_reply_raf_i6' } },
      };
      seedGlobalForChat(selfChat, [singleReply]);
      rememberFailedSendParams({
        chat: selfChat,
        text: 'single_reply_raf_i6',
        replyInfo: { type: 'message', replyToMsgId: 99 },
        localMessage: singleReply,
      });

      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: singleReply.id,
        tabId,
      });
      await Promise.resolve();
      await closeApi(false);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 50);
      });
      await flushMicrotasks(20);

      expect(postRecords).toEqual([]);
      expect(selectChatMessage(getGlobal(), selfChatId, singleReply.id)?.sendingState).toBe('messageSendingStateFailed');

      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: singleReply.id,
        tabId,
      });
      await waitForCondition(() => postRecords.length === 1, 2000);
      expect(postRecords[0].text).toBe('single_reply_raf_i6');

      // --- Subcase D (WEB1B-I5-1E): 3-item attachment album aborted mid-uploadFile -> reverts to failed & preserves exact Attempt 1 clientMessageIds ---
      postRecords.length = 0;
      toastSpy.mockClear();
      let parkUploads = false;
      let abortedUploadCount = 0;
      const uploadStarted = new Set<string>();
      vi.spyOn(fdbClient, 'uploadFile').mockImplementation((
        _file: Blob,
        fileName: string,
        _kind?: string,
        _durationMs?: number,
        _poster?: any,
        _onProgress?: (p: number) => void,
        signal?: AbortSignal,
      ) => {
        const match = /photo_(\d+)/.exec(fileName || '');
        const idx = match ? match[1] : '0';
        const fileId = `f_1e_${idx}`;
        uploadStarted.add(fileId);
        if (!parkUploads) {
          return Promise.resolve({
            file_id: fileId,
            url: `/api/v1/media/${fileId}`,
            mime_type: 'image/jpeg',
            size: 120_000,
          } as any);
        }
        return new Promise((_resolve, reject) => {
          const onAbort = () => {
            abortedUploadCount += 1;
            reject(new Error('上传已取消'));
          };
          if (signal?.aborted) {
            onAbort();
            return;
          }
          signal?.addEventListener('abort', onAbort, { once: true });
        });
      });

      const attLocals: ApiMessage[] = [0, 1, 2].map((i) => ({
        id: 9304 + (i + 1) * 0.0001,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_i6_mid_upload',
        isInAlbum: true,
        sendingState: 'messageSendingStatePending',
        content: { photo: { id: `p_1e_${i}`, mediaType: 'photo', sizes: [] } as any },
      }));
      seedGlobalForChat(selfChat, attLocals);

      // Attempt 1: upload succeeds, POST /api/v1/messages/send fails -> saves retryClientMsgIdMap + marks Failed
      shouldFailNextSends = true;
      getActions().sendMessages({
        sendParams: attLocals.map((localMessage, i) => ({
          chat: selfChat,
          attachment: makeAttachment(i, false),
          groupedId: 'alb_i6_mid_upload',
          localMessage,
        })),
      });
      await waitForCondition(() => attLocals.every(
        (m) => selectChatMessage(getGlobal(), selfChatId, m.id)?.sendingState === 'messageSendingStateFailed',
      ), 2500);
      await flushMicrotasks(15);

      expect(postRecords).toHaveLength(3);
      const attempt1ClientIds = new Map(postRecords.map((r) => [r.fileId!, r.clientId]));
      expect(attempt1ClientIds.size).toBe(3);

      // Attempt 2: retrySendMessage enters uploadFile -> aborted mid-upload by closeApi(false)
      postRecords.length = 0;
      toastSpy.mockClear();
      uploadStarted.clear();
      shouldFailNextSends = false;
      parkUploads = true;
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: attLocals[0].id,
        groupedId: 'alb_i6_mid_upload',
        tabId,
      });
      await waitForCondition(() => uploadStarted.size === 3, 2000);
      await closeApi(false);
      await flushMicrotasks(25);
      await new Promise<void>((resolve) => {
        setTimeout(resolve, 30);
      });
      await flushMicrotasks(20);

      expect(postRecords).toEqual([]);
      expect(abortedUploadCount).toBe(3);
      expect(toastSpy).not.toHaveBeenCalled();
      expect(getMasterCommitBarrierCount()).toBe(0);
      expect(attLocals.map((m) => selectChatMessage(getGlobal(), selfChatId, m.id)?.sendingState)).toEqual([
        'messageSendingStateFailed',
        'messageSendingStateFailed',
        'messageSendingStateFailed',
      ]);

      // Attempt 3: after initApi(), retry succeeds in strict 0,1,2 order with EXACT Attempt 1 clientMessageIds!
      parkUploads = false;
      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: attLocals[0].id,
        groupedId: 'alb_i6_mid_upload',
        tabId,
      });
      await waitForCondition(() => postRecords.length === 3, 2500);
      await flushMicrotasks(15);

      expect(postRecords.map((r) => r.fileId)).toEqual(['f_1e_0', 'f_1e_1', 'f_1e_2']);
      expect(postRecords.map((r) => r.clientId === attempt1ClientIds.get(r.fileId!))).toEqual([true, true, true]);
      expect(getMasterCommitBarrierCount()).toBe(0);

      // Verify explicit user cancellation (cancelApiProgress WITHOUT closeApi) STILL cleans up retryClientMsgIdMap
      postRecords.length = 0;
      const explicitCancelLocal: ApiMessage = {
        id: 9305.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: { photo: { id: 'p_explicit_cancel', mediaType: 'photo', sizes: [] } as any },
      };
      seedGlobalForChat(selfChat, [explicitCancelLocal]);
      shouldFailNextSends = true;
      await callApiLocal('sendMessage', {
        chat: selfChat,
        attachment: makeAttachment(9, false),
        localMessage: explicitCancelLocal,
      } as any);
      expect(postRecords).toHaveLength(1);
      const firstClientId = postRecords[0].clientId;

      parkUploads = true;
      uploadStarted.clear();
      const progressCb = Object.assign(() => undefined, { isCanceled: false }) as any;
      const canceledSendP = callApiLocal('sendMessage', {
        chat: selfChat,
        attachment: makeAttachment(9, false),
        localMessage: explicitCancelLocal,
      } as any, progressCb);
      await waitForCondition(() => uploadStarted.has('f_1e_9'), 1500);
      cancelApiProgress(progressCb);
      await canceledSendP;

      parkUploads = false;
      shouldFailNextSends = false;
      postRecords.length = 0;
      await callApiLocal('sendMessage', {
        chat: selfChat,
        attachment: makeAttachment(9, false),
        localMessage: explicitCancelLocal,
      } as any);
      expect(postRecords).toHaveLength(1);
      expect(postRecords[0].clientId).not.toBe(firstClientId);
    });

    it('FIX-5 (WEB1B-I5-1H): Secondary Tab closeApi(false) posts atomic cancelApiProgressBatch over BroadcastChannel and Master handleMessage aborts the upload', async () => {
      const { tabId } = seedGlobalForChat(selfChat);
      localStorage.removeItem(MULTITAB_STORAGE_KEY);
      await requestGlobal('test');

      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 94101;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const receivedFrames: Array<{
        type: string;
        token?: number;
        messageId?: string;
        messageIds?: string[];
        raw?: any;
      }> = [];
      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (!data?.type) return;
        if (data.type === 'callApi' || data.type === 'cancelApiProgressBatch' || data.type === 'cancelApiProgress') {
          receivedFrames.push({
            type: data.type,
            token: data.token,
            messageId: data.messageId,
            messageIds: data.messageIds,
            raw: data,
          });
        }
      };
      peerData.addEventListener('message', onPeerData);

      try {
        // Phase 1: Pure Secondary Tab isolation — closeApi(false) posts ONE atomic cancelApiProgressBatch frame
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const progressCb = Object.assign(() => undefined, { isCanceled: false }) as any;
        const secondarySendP = callApi('sendMessage', {
          chat: selfChat,
          attachment: makeAttachment(3, true),
        } as any, progressCb);

        await waitForCondition(() => receivedFrames.some((f) => f.type === 'callApi'), 1500);
        const callApiFrame = receivedFrames.find((f) => f.type === 'callApi')!;
        expect(callApiFrame.messageId).toBeTruthy();

        await closeApi(false);
        await secondarySendP;
        await waitForCondition(() => receivedFrames.some((f) => f.type === 'cancelApiProgressBatch'), 1500);

        const cancelBatchFrames = receivedFrames.filter((f) => f.type === 'cancelApiProgressBatch');
        expect(cancelBatchFrames).toHaveLength(1);
        expect(receivedFrames.filter((f) => f.type === 'cancelApiProgress')).toHaveLength(0);
        expect({
          type: cancelBatchFrames[0].type,
          token: cancelBatchFrames[0].token,
          messageIds: cancelBatchFrames[0].messageIds,
        }).toEqual({
          type: 'cancelApiProgressBatch',
          token: currentTabId,
          messageIds: [callApiFrame.messageId!],
        });
        expect(progressCb.isCanceled).toBe(true);

        // Phase 2: Master Tab receiving those exact captured BroadcastChannel frames via real multitab.ts:handleMessage aborts uploadFile
        await restoreToMasterTab(peerEstablish, masterTabId);
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
        setTabStatePatch(tabId, { isMasterTab: true });

        let masterUploadSignal: AbortSignal | undefined;
        let masterUploadAborted = false;
        vi.spyOn(fdbClient, 'uploadFile').mockImplementation((
          _file: Blob,
          _fileName: string,
          _kind?: string,
          _durationMs?: number,
          _poster?: any,
          _onProgress?: (p: number) => void,
          signal?: AbortSignal,
        ) => {
          masterUploadSignal = signal;
          return new Promise((_resolve, reject) => {
            const onAbort = () => {
              masterUploadAborted = true;
              reject(new Error('上传已取消'));
            };
            if (signal?.aborted) {
              onAbort();
              return;
            }
            signal?.addEventListener('abort', onAbort, { once: true });
          });
        });

        handleMessage({ data: callApiFrame.raw });
        await waitForCondition(() => Boolean(masterUploadSignal), 2000);
        expect(masterUploadAborted).toBe(false);

        handleMessage({ data: cancelBatchFrames[0].raw });
        await waitForCondition(() => masterUploadAborted, 1500);
        expect(masterUploadAborted).toBe(true);
        expect(masterUploadSignal?.aborted).toBe(true);
      } finally {
        peerData.removeEventListener('message', onPeerData);
        if (!isCurrentTabMaster()) {
          await restoreToMasterTab(peerEstablish, masterTabId);
        }
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('FIX-4B (methods.ts:4028, 4113): suppresses stale updates when in-flight POST /api/v1/messages/send or /api/v1/scheduled resolves 200 OK after closeApi(true)', async () => {
      seedGlobalForChat(selfChat);
      emittedUpdates.length = 0;

      const sendDeferred = makeDeferred<any>();
      const schedDeferred = makeDeferred<any>();
      let capturedSendClientId = '';

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation((endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send') {
          const body = JSON.parse(String(init?.body || '{}'));
          capturedSendClientId = String(body.message_id || '');
          return sendDeferred.promise;
        }
        if (endpoint === '/api/v1/scheduled') {
          return schedDeferred.promise;
        }
        return Promise.resolve({} as any);
      });

      const localMsg: ApiMessage = {
        id: 9501.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: { text: { text: 'inflight_send_before_lock' } },
      };

      const sendP = callApiLocal('sendMessage', {
        chat: selfChat,
        text: 'inflight_send_before_lock',
        localMessage: localMsg,
      } as any);

      const schedP = callApiLocal('sendMessage', {
        chat: selfChat,
        text: 'inflight_sched_before_lock',
        scheduledAt: Math.floor(Date.now() / 1000) + 3600,
      } as any);

      await waitForCondition(() => Boolean(capturedSendClientId), 1500);
      expect(fdbClient.getPendingClientMsg(capturedSendClientId)).toBeDefined();

      // Passcode lock tears down API while both HTTP POSTs are already on the wire
      await closeApi(true);
      emittedUpdates.length = 0;

      // Both POSTs resolve 200 OK after closeApi(true)
      sendDeferred.resolve({
        tg_msg_id: 9502,
        message: {
          message_id: capturedSendClientId,
          tg_msg_id: 9502,
          channel_id: myUid,
          channel_type: 1,
          from_uid: myUid,
          msg_type: 1,
          payload_json: JSON.stringify({ type: 1, text: 'inflight_send_before_lock' }),
          created_at: new Date().toISOString(),
        },
      });
      schedDeferred.resolve({
        scheduled: {
          id: 'sched_i6_post_close',
          send_at: new Date(Date.now() + 3600_000).toISOString(),
        },
      });

      await Promise.all([sendP, schedP]);
      await flushMicrotasks(20);

      expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendSucceeded')).toHaveLength(0);
      expect(emittedUpdates.filter((u) => u['@type'] === 'newMessage')).toHaveLength(0);
      expect(emittedUpdates.filter((u) => u['@type'] === 'updateChatLastMessage')).toHaveLength(0);
      expect(emittedUpdates.filter((u) => u['@type'] === 'newScheduledMessage')).toHaveLength(0);
      expect(fdbClient.getPendingClientMsg(capturedSendClientId)).toBeUndefined();
      expect(getMasterCommitBarrierCount()).toBe(0);

      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
    });

    it('FIX-A (ATK-I6-5 & ATK-I6-6): Secondary closeApi(false) sends ONE atomic cancelApiProgressBatch frame aborting parked fast-photo AND text-only downstream items with 0 ghost POSTs', async () => {
      const { tabId } = seedGlobalForChat(selfChat);
      localStorage.removeItem(MULTITAB_STORAGE_KEY);
      await requestGlobal('test');

      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 95101;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const capturedFrames: any[] = [];
      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (data?.type === 'callApi' || data?.type === 'cancelApiProgressBatch' || data?.type === 'cancelApiProgress') {
          capturedFrames.push(data);
        }
      };
      peerData.addEventListener('message', onPeerData);

      const ghostPosts: string[] = [];
      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (endpoint: string, init?: RequestInit) => {
        if (endpoint === '/api/v1/messages/send') {
          const body = JSON.parse(String(init?.body || '{}'));
          ghostPosts.push(String(body?.payload?.text || body?.payload?.file_name || 'unknown'));
        }
        return {} as any;
      });

      const runTwoPhaseSecondaryTeardown = async (
        label: string,
        secondIsTextOnly: boolean,
      ) => {
        capturedFrames.length = 0;
        ghostPosts.length = 0;

        // Phase 1: Secondary Tab sends 2 barrier-chained items, then calls closeApi(false)
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        const cb0 = Object.assign(() => undefined, { isCanceled: false }) as any;
        const p0 = callApi('sendMessage', {
          chat: selfChat,
          attachment: makeAttachment(0, true),
          text: `${label}_slow_video_0`,
          commitBarrierId: `${label}_b0`,
        } as any, cb0);

        let p1: Promise<any>;
        if (secondIsTextOnly) {
          // Matches sendWithUploadProgress(!hasAttachment) -> 2nd arg undefined (no callback)
          p1 = callApi('sendMessage', {
            chat: selfChat,
            text: `${label}_text_only_1`,
            commitBarrierId: `${label}_b1`,
            commitBarrierWaitId: `${label}_b0`,
          } as any, undefined as any);
        } else {
          const cb1 = Object.assign(() => undefined, { isCanceled: false }) as any;
          p1 = callApi('sendMessage', {
            chat: selfChat,
            attachment: makeAttachment(1, false),
            text: `${label}_fast_photo_1`,
            commitBarrierId: `${label}_b1`,
            commitBarrierWaitId: `${label}_b0`,
          } as any, cb1);
        }

        await waitForCondition(() => capturedFrames.filter((f) => f.type === 'callApi').length === 2, 1500);
        const callFrames = capturedFrames.filter((f) => f.type === 'callApi');
        expect(callFrames).toHaveLength(2);
        if (secondIsTextOnly) {
          expect(callFrames[1].withCallback).toBeUndefined();
        }

        await closeApi(false);
        await Promise.all([p0, p1]);
        await waitForCondition(() => capturedFrames.some((f) => f.type === 'cancelApiProgressBatch'), 1500);

        const batchFrames = capturedFrames.filter((f) => f.type === 'cancelApiProgressBatch');
        expect(batchFrames).toHaveLength(1);
        expect(capturedFrames.filter((f) => f.type === 'cancelApiProgress')).toHaveLength(0);
        expect(batchFrames[0].messageIds).toEqual([callFrames[0].messageId, callFrames[1].messageId]);

        // Phase 2: Master Tab processes captured callApi frames -> item1 parks on item0's barrier -> single batch cancel aborts both atomically
        await restoreToMasterTab(peerEstablish, masterTabId);
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
        setTabStatePatch(tabId, { isMasterTab: true });

        let video0Started = false;
        let photo1Uploaded = false;
        let video0Aborted = false;
        vi.spyOn(fdbClient, 'uploadFile').mockImplementation((
          _blob: Blob,
          fileName: string,
          _kind?: string,
          _dur?: number,
          _poster?: any,
          _onProg?: (p: number) => void,
          signal?: AbortSignal,
        ) => {
          if (fileName.includes('clip_0')) {
            video0Started = true;
            return new Promise((_resolve, reject) => {
              const onAbort = () => {
                video0Aborted = true;
                reject(new Error('上传已取消'));
              };
              if (signal?.aborted) {
                onAbort();
                return;
              }
              signal?.addEventListener('abort', onAbort, { once: true });
            });
          }
          photo1Uploaded = true;
          return Promise.resolve({
            file_id: `f_${label}_1`,
            url: `/api/v1/media/f_${label}_1`,
            file_name: fileName,
            mime_type: 'image/jpeg',
            size_bytes: 50_000,
            width: 800,
            height: 600,
          } as any);
        });

        handleMessage({ data: callFrames[0] });
        handleMessage({ data: callFrames[1] });
        await waitForCondition(() => video0Started && (secondIsTextOnly || photo1Uploaded), 2000);
        await flushMicrotasks(20);
        expect(getMasterCommitBarrierCount()).toBe(2);
        expect(ghostPosts).toEqual([]);

        // Deliver the single atomic cancelApiProgressBatch frame
        handleMessage({ data: batchFrames[0] });
        await waitForCondition(() => video0Aborted && getMasterCommitBarrierCount() === 0, 2000);
        await new Promise<void>((resolve) => {
          setTimeout(resolve, 30);
        });
        await flushMicrotasks(20);

        expect(ghostPosts).toEqual([]);
        expect(getMasterCommitBarrierCount()).toBe(0);
      };

      try {
        // ATK-I6-5: mixed slow-video + parked fast-photo album
        await runTwoPhaseSecondaryTeardown('i7_album', false);
        // ATK-I6-6: mixed attachment + parked text-only item (no progress callback)
        await runTwoPhaseSecondaryTeardown('i7_text', true);
      } finally {
        peerData.removeEventListener('message', onPeerData);
        if (!isCurrentTabMaster()) {
          await restoreToMasterTab(peerEstablish, masterTabId);
        }
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('FIX-B (ATK-I6-4A/4B & WEB1B-I6-NEW-2/3): cross-tab Secondary retrySendMessage reverts pending -> failed on Master closeApi(false) isAborted AND Master tokenDied promotion without bumping closeEpoch', async () => {
      const { tabId } = seedGlobalForChat(selfChat);
      localStorage.removeItem(MULTITAB_STORAGE_KEY);
      await requestGlobal('test');

      const currentTabId = getCurrentTabId();
      const masterTabId = currentTabId + 95201;
      const peerEstablish = new BroadcastChannel(ESTABLISH_BROADCAST_CHANNEL_NAME);
      const peerData = new BroadcastChannel(DATA_BROADCAST_CHANNEL_NAME);

      const makeFailedPair = (baseId: number, groupId: string, prefix: string): ApiMessage[] => [0, 1].map((i) => ({
        id: baseId + (i + 1) * 0.0001,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: groupId,
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed' as const,
        content: { text: { text: `${prefix}_${i}` } },
      }));

      let mode: 'replyAborted' | 'holdForPromotion' = 'replyAborted';
      let seenCallApis = 0;
      const onPeerData = (event: MessageEvent) => {
        const data = event.data;
        if (!data || data.type !== 'callApi') return;
        if (data.name !== 'sendMessage' && data.name !== 'sendApiMessage') return;
        // Verify onSendAborted was stripped before BroadcastChannel (0 DataCloneError)
        expect(() => structuredClone(data)).not.toThrow();
        expect(data.args?.[0]?.onSendAborted).toBeUndefined();
        seenCallApis += 1;
        if (mode === 'replyAborted') {
          // Simulate separate-realm Master Tab replying with isAborted: true (from multitab.ts:355 / 412)
          handleMethodResponse({
            token: data.token,
            messageId: data.messageId,
            response: undefined,
            isAborted: true,
          });
        }
      };
      peerData.addEventListener('message', onPeerData);

      try {
        // First confirm real Master multitab.ts emits isAborted: true when closed AND when closeApi(false) fires mid-call
        setTabStatePatch(tabId, { isMasterTab: true });
        const observedResponses: any[] = [];
        const obsListener = (event: MessageEvent) => {
          if (event.data?.type === 'messageResponse') {
            observedResponses.push(event.data);
          }
        };
        peerData.addEventListener('message', obsListener);
        try {
          // Case 1: Master closed before callApi arrives
          await closeApi(false);
          handleMessage({
            data: {
              type: 'callApi',
              token: currentTabId + 77001,
              messageId: 'i7_master_closed_1',
              name: 'sendMessage',
              args: [{ chat: selfChat, text: 'closed_before_call' } as any],
            },
          });
          await waitForCondition(() => observedResponses.some((r) => r.messageId === 'i7_master_closed_1'), 1500);
          expect(observedResponses.find((r) => r.messageId === 'i7_master_closed_1')?.isAborted).toBe(true);

          // Case 2: Master calls closeApi(false) while callApiLocal uploadFile is in-flight
          await initApi((update: ApiUpdate) => {
            emittedUpdates.push(update);
            getActions().apiUpdate(update);
          }, {} as any);
          let uploadEntered = false;
          vi.spyOn(fdbClient, 'uploadFile').mockImplementation((
            _b, _fn, _k, _d, _p, _cb, signal,
          ) => {
            uploadEntered = true;
            return new Promise((_res, rej) => {
              if (signal?.aborted) {
                rej(new Error('上传已取消'));
                return;
              }
              signal?.addEventListener('abort', () => rej(new Error('上传已取消')), { once: true });
            });
          });
          handleMessage({
            data: {
              type: 'callApi',
              token: currentTabId + 77001,
              messageId: 'i7_master_mid_close_2',
              name: 'sendMessage',
              args: [{ chat: selfChat, attachment: makeAttachment(0, true) } as any],
            },
          });
          await waitForCondition(() => uploadEntered, 1500);
          await closeApi(false);
          await waitForCondition(() => observedResponses.some((r) => r.messageId === 'i7_master_mid_close_2'), 1500);
          expect(observedResponses.find((r) => r.messageId === 'i7_master_mid_close_2')?.isAborted).toBe(true);
        } finally {
          peerData.removeEventListener('message', obsListener);
        }

        // Re-init then demote to Secondary Tab for Subcases 4A & 4B
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
        await demoteToSecondaryTab(peerEstablish, masterTabId);

        // Subcase 4A (ATK-I6-4A / WEB1B-I6-NEW-3): Master replies isAborted: true while Secondary closeEpoch stays unchanged
        mode = 'replyAborted';
        seenCallApis = 0;
        const pair4A = makeFailedPair(9520, 'alb_i7_4a', 'sec_4a');
        seedGlobalForChat(selfChat, pair4A);
        pair4A.forEach((msg) => {
          rememberFailedSendParams({
            chat: selfChat,
            text: msg.content.text!.text,
            groupedId: msg.groupedId,
            localMessage: msg,
          });
        });

        const epochBefore4A = getConnectorCloseEpoch();
        getActions().retrySendMessage({
          chatId: selfChatId,
          messageId: pair4A[0].id,
          groupedId: 'alb_i7_4a',
          tabId,
        });
        await waitForCondition(() => seenCallApis === 2, 1500);
        await flushMicrotasks(25);

        expect(getConnectorCloseEpoch()).toBe(epochBefore4A);
        expect(pair4A.map((m) => selectChatMessage(getGlobal(), selfChatId, m.id)?.sendingState)).toEqual([
          'messageSendingStateFailed',
          'messageSendingStateFailed',
        ]);

        // Subcase 4B (ATK-I6-4B / WEB1B-I6-NEW-2): Master dies (tokenDied) -> Secondary promoted to Master via connector.ts:94
        mode = 'holdForPromotion';
        seenCallApis = 0;
        const pair4B = makeFailedPair(9521, 'alb_i7_4b', 'sec_4b');
        seedGlobalForChat(selfChat, pair4B);
        pair4B.forEach((msg) => {
          rememberFailedSendParams({
            chat: selfChat,
            text: msg.content.text!.text,
            groupedId: msg.groupedId,
            localMessage: msg,
          });
        });

        const epochBefore4B = getConnectorCloseEpoch();
        getActions().retrySendMessage({
          chatId: selfChatId,
          messageId: pair4B[0].id,
          groupedId: 'alb_i7_4b',
          tabId,
        });
        await waitForCondition(() => seenCallApis === 2, 1500);
        await flushMicrotasks(15);
        expect(pair4B.map((m) => selectChatMessage(getGlobal(), selfChatId, m.id)?.sendingState)).toEqual([
          'messageSendingStatePending',
          'messageSendingStatePending',
        ]);

        // Master tab dies -> Secondary promoted to Master WITHOUT bumping connectorCloseEpoch
        await restoreToMasterTab(peerEstablish, masterTabId);
        await flushMicrotasks(25);

        expect(getConnectorCloseEpoch()).toBe(epochBefore4B);
        expect(pair4B.map((m) => selectChatMessage(getGlobal(), selfChatId, m.id)?.sendingState)).toEqual([
          'messageSendingStateFailed',
          'messageSendingStateFailed',
        ]);
      } finally {
        peerData.removeEventListener('message', onPeerData);
        if (!isCurrentTabMaster()) {
          await restoreToMasterTab(peerEstablish, masterTabId);
        }
        peerData.close();
        peerEstablish.close();
        await initApi((update: ApiUpdate) => {
          emittedUpdates.push(update);
          getActions().apiUpdate(update);
        }, {} as any);
      }
    });

    it('FIX-C (WEB1B-I6-NEW-4): stale Attempt 2 retrySendMessage finally does NOT clobber LIVE Attempt 3 pending state on m0 while reverting non-overridden m1 to failed', async () => {
      const m0: ApiMessage = {
        id: 9530.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_i7_gen_guard',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        content: { photo: { id: 'p_gen_0', mediaType: 'photo', sizes: [] } as any },
      };
      const m1: ApiMessage = {
        id: 9530.000102,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        groupedId: 'alb_i7_gen_guard',
        isInAlbum: true,
        sendingState: 'messageSendingStateFailed',
        content: { photo: { id: 'p_gen_1', mediaType: 'photo', sizes: [] } as any },
      };
      const { tabId } = seedGlobalForChat(selfChat, [m0, m1]);
      rememberFailedSendParams({
        chat: selfChat,
        attachment: makeAttachment(0, false),
        groupedId: 'alb_i7_gen_guard',
        localMessage: m0,
      });
      rememberFailedSendParams({
        chat: selfChat,
        attachment: makeAttachment(1, false),
        groupedId: 'alb_i7_gen_guard',
        localMessage: m1,
      });

      let m0UploadCalls = 0;
      const m0Attempt3UploadGate = makeDeferred<any>();
      const m1Attempt2PostGate = makeDeferred<any>();
      let m1PostStarted = false;
      let nextTgId = 9535;

      vi.spyOn(fdbClient, 'uploadFile').mockImplementation((_blob, fileName) => {
        if (fileName.includes('photo_0')) {
          m0UploadCalls += 1;
          if (m0UploadCalls === 1) {
            // Attempt 2: m0 fails fast in uploadFile -> flips back to Failed
            return Promise.reject(new Error('attempt2_m0_upload_failed'));
          }
          // Attempt 3: m0 actively uploading (parked so Attempt 2's finally runs mid-upload)
          return m0Attempt3UploadGate.promise;
        }
        return Promise.resolve({
          file_id: 'f_gen_1',
          url: '/api/v1/media/f_gen_1',
          file_name: fileName,
          mime_type: 'image/jpeg',
          size_bytes: 60_000,
          width: 800,
          height: 600,
        } as any);
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation((endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return Promise.resolve({} as any);
        const body = JSON.parse(String(init?.body || '{}'));
        if (body?.payload?.file_id === 'f_gen_1') {
          m1PostStarted = true;
          return m1Attempt2PostGate.promise;
        }
        nextTgId += 1;
        return Promise.resolve({
          tg_msg_id: nextTgId,
          message: {
            message_id: body.message_id,
            tg_msg_id: nextTgId,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 2,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any);
      });

      // Attempt 2 starts on [m0, m1]: m0 fails fast -> Failed, m1 enters slow HTTP POST
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: m0.id,
        groupedId: 'alb_i7_gen_guard',
        tabId,
      });
      await waitForCondition(
        () => m1PostStarted && selectChatMessage(getGlobal(), selfChatId, m0.id)?.sendingState === 'messageSendingStateFailed',
        2000,
      );

      // Teardown & reconnect while m1's Attempt 2 HTTP POST is still in-flight
      await closeApi(false);
      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);

      // User clicks Retry (Attempt 3) on failed m0 -> flips to Pending and enters active uploadFile
      getActions().retrySendMessage({
        chatId: selfChatId,
        messageId: m0.id,
        groupedId: 'alb_i7_gen_guard',
        tabId,
      });
      await waitForCondition(() => m0UploadCalls === 2, 2000);
      expect(selectChatMessage(getGlobal(), selfChatId, m0.id)?.sendingState).toBe('messageSendingStatePending');

      // Now m1's stale Attempt 2 HTTP POST finally resolves -> Attempt 2's finally runs
      m1Attempt2PostGate.resolve({
        tg_msg_id: 9539,
        message: {
          message_id: 'stale_m1_post',
          tg_msg_id: 9539,
          channel_id: myUid,
          channel_type: 1,
          from_uid: myUid,
          msg_type: 2,
          payload_json: JSON.stringify({ type: 2, file_id: 'f_gen_1' }),
          created_at: new Date().toISOString(),
        },
      });
      await waitForCondition(
        () => selectChatMessage(getGlobal(), selfChatId, m1.id)?.sendingState === 'messageSendingStateFailed',
        2000,
      );
      await flushMicrotasks(20);

      // LIVE Attempt 3's m0 MUST stay Pending (NOT clobbered), while non-overridden m1 reverted to Failed!
      expect(selectChatMessage(getGlobal(), selfChatId, m0.id)?.sendingState).toBe('messageSendingStatePending');
      expect(selectChatMessage(getGlobal(), selfChatId, m1.id)?.sendingState).toBe('messageSendingStateFailed');

      // Complete LIVE Attempt 3 upload -> m0 commits cleanly
      m0Attempt3UploadGate.resolve({
        file_id: 'f_gen_0_ok',
        url: '/api/v1/media/f_gen_0_ok',
        file_name: 'photo_0.jpg',
        mime_type: 'image/jpeg',
        size_bytes: 60_000,
        width: 800,
        height: 600,
      });
      await waitForCondition(() => !selectChatMessage(getGlobal(), selfChatId, m0.id), 2000);
      expect(getMasterCommitBarrierCount()).toBe(0);
    });

    it('FIX-D (WEB1B-I6-NEW-1 / ATK-I6-7A): preserves retryClientMsgIdMap when post-closeApi 200 OK is suppressed so Attempt 3 reuses the exact same clientMessageId', async () => {
      const localMsg: ApiMessage = {
        id: 9540.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: { text: { text: 'idempotent_post_close_ok' } },
      };
      const { tabId } = seedGlobalForChat(selfChat, [localMsg]);

      const sentClientIds: string[] = [];
      const attempt2PostGate = makeDeferred<any>();
      let attemptNum = 0;

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation((endpoint: string, init?: RequestInit) => {
        if (endpoint !== '/api/v1/messages/send') return Promise.resolve({} as any);
        const body = JSON.parse(String(init?.body || '{}'));
        const cid = String(body.message_id || '');
        sentClientIds.push(cid);
        attemptNum += 1;
        if (attemptNum === 1) {
          return Promise.reject(new Error('attempt1_network_error'));
        }
        if (attemptNum === 2) {
          return attempt2PostGate.promise;
        }
        return Promise.resolve({
          tg_msg_id: 9542,
          message: {
            message_id: cid,
            tg_msg_id: 9542,
            channel_id: body.channel_id,
            channel_type: body.channel_type,
            from_uid: myUid,
            msg_type: 1,
            payload_json: JSON.stringify(body.payload),
            created_at: new Date().toISOString(),
          },
        } as any);
      });

      // Attempt 1 fails -> saves clientMessageId in retryClientMsgIdMap & marks Failed
      getActions().sendMessages({
        sendParams: [{
          chat: selfChat,
          text: 'idempotent_post_close_ok',
          localMessage: localMsg,
        }],
      });
      await waitForCondition(
        () => selectChatMessage(getGlobal(), selfChatId, localMsg.id)?.sendingState === 'messageSendingStateFailed',
        2000,
      );
      expect(sentClientIds).toHaveLength(1);

      // Attempt 2 starts POST /api/v1/messages/send -> closeApi(false) fires -> POST resolves 200 OK
      getActions().retrySendMessage({ chatId: selfChatId, messageId: localMsg.id, tabId });
      await waitForCondition(() => sentClientIds.length === 2, 2000);
      expect(sentClientIds[1]).toBe(sentClientIds[0]);

      await closeApi(false);
      emittedUpdates.length = 0;
      attempt2PostGate.resolve({
        tg_msg_id: 9541,
        message: {
          message_id: sentClientIds[1],
          tg_msg_id: 9541,
          channel_id: myUid,
          channel_type: 1,
          from_uid: myUid,
          msg_type: 1,
          payload_json: JSON.stringify({ type: 1, text: 'idempotent_post_close_ok' }),
          created_at: new Date().toISOString(),
        },
      });
      await waitForCondition(
        () => selectChatMessage(getGlobal(), selfChatId, localMsg.id)?.sendingState === 'messageSendingStateFailed',
        2000,
      );
      await flushMicrotasks(20);
      expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendSucceeded')).toHaveLength(0);

      // Attempt 3 after initApi() MUST reuse the EXACT same clientMessageId for server deduplication!
      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
      getActions().retrySendMessage({ chatId: selfChatId, messageId: localMsg.id, tabId });
      await waitForCondition(() => sentClientIds.length === 3, 2000);
      await flushMicrotasks(20);

      expect(sentClientIds[2]).toBe(sentClientIds[0]);
      expect(emittedUpdates.filter((u) => u['@type'] === 'updateMessageSendSucceeded')).toHaveLength(1);
      expect(getMasterCommitBarrierCount()).toBe(0);
    });

    it('FIX-E (ATK-I6-7B): in-flight /api/v1/todos and /api/v1/polls resolving 200 OK or rejecting after closeApi(false) emit 0 stale updates', async () => {
      seedGlobalForChat(selfChat);
      fdbFeatureFlags.applyServerSettings({
        features: {
          ...DEFAULT_FDB_FEATURE_FLAGS,
          allow_todo_lists: true,
          allow_create_poll: true,
        },
      });
      emittedUpdates.length = 0;

      const todoDeferred = makeDeferred<any>();
      const pollDeferred = makeDeferred<any>();
      const todoErrDeferred = makeDeferred<any>();
      let todoCount = 0;

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation((endpoint: string) => {
        if (endpoint === '/api/v1/todos') {
          todoCount += 1;
          return todoCount === 1 ? todoDeferred.promise : todoErrDeferred.promise;
        }
        if (endpoint === '/api/v1/polls') {
          return pollDeferred.promise;
        }
        return Promise.resolve({} as any);
      });

      const todoLocal: ApiMessage = {
        id: 9550.000101,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: {},
      };
      const pollLocal: ApiMessage = {
        id: 9550.000102,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: {},
      };
      const todoErrLocal: ApiMessage = {
        id: 9550.000103,
        chatId: selfChatId,
        date: 1700000000,
        isOutgoing: true,
        sendingState: 'messageSendingStatePending',
        content: {},
      };

      const pTodo = callApiLocal('sendMessage', {
        chat: selfChat,
        localMessage: todoLocal,
        todo: {
          todo: {
            title: { text: 'post_close_todo' },
            items: [{ id: 1, title: { text: 'step 1' } }],
          },
        },
      } as any);
      const pPoll = callApiLocal('sendMessage', {
        chat: selfChat,
        localMessage: pollLocal,
        poll: {
          summary: {
            question: { text: 'post_close_poll' },
            answers: [{ option: '0', text: { text: 'Yes' } }, { option: '1', text: { text: 'No' } }],
          },
        },
      } as any);
      const pTodoErr = callApiLocal('sendMessage', {
        chat: selfChat,
        localMessage: todoErrLocal,
        todo: {
          todo: {
            title: { text: 'post_close_todo_err' },
            items: [{ id: 1, title: { text: 'step err' } }],
          },
        },
      } as any);

      await waitForCondition(() => todoCount === 2, 1500);
      await closeApi(false);
      emittedUpdates.length = 0;

      todoDeferred.resolve({
        message_id: 'todo_msg_post_close',
        tg_msg_id: 9551,
        todo: {
          id: 'todo_1',
          title: 'post_close_todo',
          items: [{ id: 1, title: 'step 1', completed: false }],
          created_at: new Date().toISOString(),
        },
      });
      pollDeferred.resolve({
        message_id: 'poll_msg_post_close',
        tg_msg_id: 9552,
        poll: {
          poll_id: 'poll_1',
          question: 'post_close_poll',
          options: ['Yes', 'No'],
          created_at: new Date().toISOString(),
        },
      });
      todoErrDeferred.reject(new Error('network_failed_after_close'));

      await Promise.all([pTodo, pPoll, pTodoErr]);
      await flushMicrotasks(20);

      expect(emittedUpdates).toEqual([]);
      expect(getMasterCommitBarrierCount()).toBe(0);

      await initApi((update: ApiUpdate) => {
        emittedUpdates.push(update);
        getActions().apiUpdate(update);
      }, {} as any);
    });
  });
});
