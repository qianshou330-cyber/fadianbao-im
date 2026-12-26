import { readdirSync, readFileSync } from 'node:fs';
import path from 'node:path';
import {
  afterEach, beforeEach, describe, expect, it, vi,
} from 'vitest';

import type { ApiMessage } from '../types';
import { SettingsScreens } from '../../types';
import { updateGroupCall } from '../../global/reducers/calls';
import { updateChatMessage } from '../../global/reducers/messages';
import { updateUnreadCounters } from '../../global/reducers/unreadCounters';
import {
  selectDefaultReaction,
  selectHasProtectedMessage,
  selectIsChatProtected,
  selectIsMessageProtected,
} from '../../global/selectors/messages';
import {
  selectAvailableSettingsScreen,
  selectSettingsSearchFlags,
} from '../../global/selectors/settings';
import { isDeepLink, isTrustedFdbHttpUrl } from '../../util/deepLinkParser';
import { resolveBrandedInitialHashTarget } from '../../util/routing';
import { FDB_CLIENT_VERSION } from './appUpdater';
import { fdbClient } from './client';
import { DEFAULT_FDB_FEATURE_FLAGS, fdbFeatureFlags } from './featureFlags';
import { groupCallMesh } from './groupCallMesh';
import { goGroupIdToTgId, goMsgIdToTgNum, goUserIdToTgId } from './idMap';
import {
  directStreamUrlRegistry,
  goStoryIdToNum,
  mapGoAuditMessageToApiMessage,
  mapGoGroupCallToApiGroupCall,
  mapGoGroupToApiChat,
  parseGoReactionKey,
  serializeApiReactionToGoKey,
  setDefaultQuickReactionKey,
} from './mappers';
import { dispatchFdbMethod } from './methods';
import { dispatchFdbV34Method } from './methodsV34';
import { webrtcCallManager } from './webrtcCall';

const SRC_ROOT = path.resolve(__dirname, '../..');
const BUILTIN_STICKERS_DIR = path.resolve(__dirname, '../../../public/stickers/builtin');
const VERSION_MANIFEST_PATH = path.resolve(__dirname, '../../../public/fdb-version.json');

function resetFlagsToDefaults() {
  fdbFeatureFlags.applyServerSettings({
    admin_bypass_flags: false,
    is_admin: false,
    voice_call_policy: 'disabled',
    anti_recall_mode: 'allow_normal',
    features: { ...DEFAULT_FDB_FEATURE_FLAGS },
  });
}

function readSource(relPath: string): string {
  return readFileSync(path.join(SRC_ROOT, relPath), 'utf8');
}

function makeDeferred<T>() {
  let resolve!: (val: T) => void;
  let reject!: (err?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe('Round 28 Web A v4.6.19 Deep Audit & Parity Suite (WEB-01..WEB-17)', () => {
  beforeEach(() => {
    resetFlagsToDefaults();
    fdbClient.currentUser = { uid: 'u_me', username: 'me', nickname: 'Me', role: 'member' };
    fdbClient.sessionId = 'sess_tab_local';
    fdbClient.messagesByChatTgId.clear();
    fdbClient.groupsById.clear();
    fdbClient.usersByUid.clear();
    ((fdbClient as any).recentLocalDraftWrites as Map<string, any>)?.clear();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.useRealTimers();
    groupCallMesh.leave();
    webrtcCallManager.hangUp();
    setDefaultQuickReactionKey('👍');
    localStorage.removeItem('fdb_server_url');
    resetFlagsToDefaults();
  });

  describe('Version 4.6.19 & 282 Builtin .tgs Asset Integrity', () => {
    it('reports version 4.6.19 and keeps all 282 builtin .tgs files intact', () => {
      expect(FDB_CLIENT_VERSION).toBe('4.6.19');
      const manifest = JSON.parse(readFileSync(VERSION_MANIFEST_PATH, 'utf8'));
      expect(manifest.version).toBe('4.6.19');
      expect(String(manifest.changelog)).toContain('v4.6.19');
      const tgsFiles = readdirSync(BUILTIN_STICKERS_DIR).filter((f) => f.endsWith('.tgs'));
      expect(tgsFiles).toHaveLength(282);
    });
  });

  describe('WEB-01 & WEB-02: Reactions List Crash Fix & Custom Emoji Serialization', () => {
    it('parses Go array response, legacy map response, custom emoji filter, and allow_reactions=false without throwing', async () => {
      const chatId = goGroupIdToTgId('g_r28_react');
      const msgNum = goMsgIdToTgNum(chatId, 'm_r28_react_1', undefined, 501);

      expect(serializeApiReactionToGoKey({ type: 'emoji', emoticon: '🔥' })).toBe('🔥');
      expect(serializeApiReactionToGoKey({ type: 'custom', documentId: '909003' })).toBe('ce:909003');
      expect(parseGoReactionKey('ce:909003')).toEqual({ type: 'custom', documentId: '909003' });

      // 1. Go array payload (real server shape with uid + reacted_at + ce:<docId>)
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        reactions: [
          {
            uid: 'u_alice',
            username: 'alice',
            nickname: 'Alice',
            emoji: 'ce:909003',
            reacted_at: '2026-12-25T10:00:00Z',
          },
        ],
        count: 1,
      });

      const v34ArrRes = await dispatchFdbV34Method('fetchMessageReactionsList', [{
        chat: { id: chatId },
        messageId: msgNum,
        reaction: { type: 'custom', documentId: '909003' },
      }]);
      expect(v34ArrRes.handled).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith(
        '/api/v1/messages/m_r28_react_1/reactions?emoji=ce%3A909003',
      );
      expect(v34ArrRes.value.count).toBe(1);
      expect(v34ArrRes.value.reactions).toHaveLength(1);
      expect(v34ArrRes.value.reactions[0]).toMatchObject({
        peerId: goUserIdToTgId('u_alice'),
        reaction: { type: 'custom', documentId: '909003' },
      });
      expect(v34ArrRes.value.reactions[0].addedDate).toBeGreaterThan(0);
      expect(v34ArrRes.value.users).toHaveLength(1);

      // 2. Legacy Record<string, string[]> map payload
      apiSpy.mockResolvedValueOnce({
        reactions: {
          '👍': ['u_bob'],
          'ce:909005': ['u_me'],
        },
      });
      const mapRes = await dispatchFdbMethod('fetchMessageReactionsList', [{
        chat: { id: chatId },
        messageId: msgNum,
      }]);
      expect(mapRes.count).toBe(2);
      expect(mapRes.reactions).toEqual(expect.arrayContaining([
        expect.objectContaining({
          peerId: goUserIdToTgId('u_bob'),
          reaction: { type: 'emoji', emoticon: '👍' },
        }),
        expect.objectContaining({
          peerId: goUserIdToTgId('u_me'),
          reaction: { type: 'custom', documentId: '909005' },
          isOwn: true,
        }),
      ]));

      // 3. allow_reactions = false short-circuits with zero API calls
      fdbFeatureFlags.applyServerSettings({ features: { allow_reactions: false } });
      apiSpy.mockClear();
      const blockedRes = await dispatchFdbMethod('fetchMessageReactionsList', [{
        chat: { id: chatId },
        messageId: msgNum,
      }]);
      expect(blockedRes).toEqual({ reactions: [], count: 0, users: [], chats: [] });
      expect(apiSpy).not.toHaveBeenCalled();
    });

    it('sends custom emoji reactions alongside standard emojis without wiping existing reactions and handles r.uid fallback + WS 105', async () => {
      const chatId = goGroupIdToTgId('g_r28_ce');
      const msgNum = goMsgIdToTgNum(chatId, 'm_r28_ce_1', undefined, 502);

      // Seed cached message where current user already reacted with 👍
      const cachedMsg: ApiMessage = {
        id: msgNum,
        chatId,
        date: 1700000000,
        isOutgoing: false,
        content: { text: { text: 'react me' } },
        reactions: {
          canSeeList: true,
          results: [
            { reaction: { type: 'emoji', emoticon: '👍' }, count: 1, chosenOrder: 0 },
          ],
        },
      };
      fdbClient.messagesByChatTgId.set(chatId, new Map([[msgNum, cachedMsg]]));

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({
        reactions: { '👍': ['u_me'], 'ce:909003': ['u_me'] },
      });

      // Adding custom emoji alongside 👍 must ONLY toggle ce:909003 (NOT toggle off 👍!)
      await dispatchFdbMethod('sendReaction', [{
        chat: { id: chatId },
        messageId: msgNum,
        reactions: [
          { type: 'emoji', emoticon: '👍' },
          { type: 'custom', documentId: '909003' },
        ],
      }]);
      expect(apiSpy).toHaveBeenCalledTimes(1);
      const addBody = JSON.parse(String((apiSpy.mock.calls[0]?.[1] as any)?.body || '{}'));
      expect(addBody.emoji).toBe('ce:909003');

      // Removing ce:909003 while keeping 👍 must ONLY toggle ce:909003
      apiSpy.mockClear();
      apiSpy.mockResolvedValue({ reactions: { '👍': ['u_me'] } });
      await dispatchFdbMethod('sendReaction', [{
        chat: { id: chatId },
        messageId: msgNum,
        reactions: [{ type: 'emoji', emoticon: '👍' }],
      }]);
      expect(apiSpy).toHaveBeenCalledTimes(1);
      const remBody = JSON.parse(String((apiSpy.mock.calls[0]?.[1] as any)?.body || '{}'));
      expect(remBody.emoji).toBe('ce:909003');

      // Empty un-react fallback when cache has no reactions matches Go `r.uid === myUid`
      fdbClient.messagesByChatTgId.set(chatId, new Map());
      apiSpy.mockReset();
      apiSpy
        .mockResolvedValueOnce({
          reactions: [{ uid: 'u_me', emoji: 'ce:909003' }],
        })
        .mockResolvedValueOnce({ reactions: {} });
      await dispatchFdbMethod('sendReaction', [{
        chat: { id: chatId },
        messageId: msgNum,
        reactions: [],
      }]);
      expect(apiSpy).toHaveBeenCalledTimes(2);
      const fallbackBody = JSON.parse(String((apiSpy.mock.calls[1]?.[1] as any)?.body || '{}'));
      expect(fallbackBody.emoji).toBe('ce:909003');

      // Saved reaction tags round-trip custom emoji
      apiSpy.mockReset();
      apiSpy.mockResolvedValueOnce({ tags: [{ emoji: 'ce:909011', title: 'VIP', count: 3 }] });
      const savedTags = await dispatchFdbV34Method('fetchSavedReactionTags', [{}]);
      expect(savedTags.value.tags[0].reaction).toEqual({ type: 'custom', documentId: '909011' });

      apiSpy.mockResolvedValueOnce({ ok: true });
      await dispatchFdbV34Method('updateSavedReactionTag', [{
        reaction: { type: 'custom', documentId: '909011' },
        title: 'Pinned',
      }]);
      expect(JSON.parse(String((apiSpy.mock.calls[1]?.[1] as any)?.body || '{}'))).toEqual({
        emoji: 'ce:909011',
        title: 'Pinned',
      });

      // WS msgType 105 single-emoji delta parses ce:909003 as custom reaction
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);
      (fdbClient as any).handleWSEvent({
        type: 'message.event',
        channel_id: 'g_r28_ce',
        channel_type: 2,
        from_uid: 'u_me',
        payload: {
          type: 105,
          target_message_id: 'm_r28_ce_1',
          target_tg_msg_id: 502,
          emoji: 'ce:909003',
          count: 1,
        },
      });
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateMessageReactions',
        chatId,
        id: msgNum,
        reactions: expect.objectContaining({
          results: [expect.objectContaining({
            reaction: { type: 'custom', documentId: '909003' },
            count: 1,
            chosenOrder: 0,
          })],
        }),
      }));

      // Fix 5 (WEB-02): WS msgType 105 delta with payload.uid (NO top-level evt.from_uid) sets chosenOrder & recentReactions
      emitSpy.mockClear();
      fdbClient.messagesByChatTgId.set(chatId, new Map());
      (fdbClient as any).handleWSEvent({
        type: 'message.event',
        channel_id: 'g_r28_ce',
        channel_type: 2,
        payload: {
          type: 105,
          target_message_id: 'm_r28_ce_2',
          target_tg_msg_id: 503,
          emoji: 'ce:777',
          uid: 'u_me',
          count: 1,
        },
      });
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateMessageReactions',
        chatId,
        id: 503,
        reactions: expect.objectContaining({
          results: [expect.objectContaining({
            reaction: { type: 'custom', documentId: '777' },
            count: 1,
            chosenOrder: 0,
          })],
          recentReactions: [expect.objectContaining({
            peerId: goUserIdToTgId('u_me'),
            reaction: { type: 'custom', documentId: '777' },
            isOwn: true,
          })],
        }),
      }));
    });

    it('supports custom emoji in setDefaultReaction/fetchAppConfig and sendStoryReaction and blocks both when allow_reactions=false (Fix 4)', async () => {
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      // 1. setDefaultReaction custom emoji via dispatchFdbMethod -> PUT {"emoji":"ce:888"} & reflected in fetchAppConfig()
      const setOk = await dispatchFdbMethod('setDefaultReaction', [{
        reaction: { type: 'custom', documentId: '888' },
      }]);
      expect(setOk).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/account/default-reaction', {
        method: 'PUT',
        body: JSON.stringify({ emoji: 'ce:888' }),
      });
      const appCfg = await dispatchFdbMethod('fetchAppConfig', []);
      expect(appCfg.defaultReaction).toEqual({ type: 'custom', documentId: '888' });

      // 2. sendStoryReaction supports custom emoji AND empty clear
      const storyNumId = goStoryIdToNum('st_r28_react_1', 4201);
      apiSpy.mockClear();
      const storyReactOk = await dispatchFdbMethod('sendStoryReaction', [{
        storyId: storyNumId,
        reaction: { type: 'custom', documentId: '888' },
      }]);
      expect(storyReactOk).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/stories/st_r28_react_1/react', {
        method: 'POST',
        body: JSON.stringify({ reaction: 'ce:888' }),
      });

      apiSpy.mockClear();
      await dispatchFdbMethod('sendStoryReaction', [{ storyId: storyNumId }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/stories/st_r28_react_1/react', {
        method: 'POST',
        body: JSON.stringify({ reaction: '' }),
      });

      // 3. allow_reactions = false blocks BOTH setDefaultReaction and sendStoryReaction with 0 API calls
      fdbFeatureFlags.applyServerSettings({ features: { allow_reactions: false } });
      apiSpy.mockClear();
      expect(await dispatchFdbMethod('setDefaultReaction', [{
        reaction: { type: 'emoji', emoticon: '🔥' },
      }])).toBe(false);
      expect(await dispatchFdbMethod('sendStoryReaction', [{
        storyId: storyNumId,
        reaction: { type: 'emoji', emoticon: '🔥' },
      }])).toBe(false);
      expect(apiSpy).not.toHaveBeenCalled();
      // Default reaction remained ce:888 (not overwritten while disabled)
      const cfgAfterBlocked = await dispatchFdbMethod('fetchAppConfig', []);
      expect(cfgAfterBlocked.defaultReaction).toEqual({ type: 'custom', documentId: '888' });
    });
  });

  describe('WEB-03: allow_reactions=false Complete Seal', () => {
    it('clears areReactionsPossible, selectDefaultReaction, sendReaction, and enforces UI/action guards', async () => {
      const chatId = goGroupIdToTgId('g_r28_noreact');
      const mockGlobal = {
        config: { defaultReaction: { type: 'emoji', emoticon: '👍' } },
        chats: { byId: {}, fullInfoById: {} },
      } as any;

      // Enabled
      const allowedMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_r28_ok',
        tg_msg_id: 601,
        channel_id: 'g_r28_noreact',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({ type: 1, text: 'hi' }),
      }, chatId, 'u_me', 'g_r28_noreact');
      expect(allowedMsg.areReactionsPossible).toBe(true);
      expect(selectDefaultReaction(mockGlobal, '12345')).toEqual({ type: 'emoji', emoticon: '👍' });

      // Disabled
      fdbFeatureFlags.applyServerSettings({ features: { allow_reactions: false } });
      const blockedMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_r28_off',
        tg_msg_id: 602,
        channel_id: 'g_r28_noreact',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({ type: 1, text: 'hi' }),
      }, chatId, 'u_me', 'g_r28_noreact');
      expect(blockedMsg.areReactionsPossible).toBeUndefined();
      expect(selectDefaultReaction(mockGlobal, '12345')).toBeUndefined();

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch');
      const res = await dispatchFdbMethod('sendReaction', [{
        chat: { id: chatId },
        messageId: 602,
        reactions: [{ type: 'emoji', emoticon: '👍' }],
      }]);
      expect(res).toBe(false);
      expect(apiSpy).not.toHaveBeenCalled();

      // Verify action & UI guards are wired
      const reactionsActionSrc = readSource('global/actions/api/reactions.ts');
      expect(reactionsActionSrc).toMatch(/addActionHandler\('toggleReaction'[\s\S]{0,160}allow_reactions/);
      expect(reactionsActionSrc).toMatch(/addActionHandler\('sendDefaultReaction'[\s\S]{0,160}allow_reactions/);
      expect(reactionsActionSrc).toMatch(/addActionHandler\('loadReactors'[\s\S]{0,180}allow_reactions/);
      const contextMenuSrc = readSource('components/middle/message/MessageContextMenu.tsx');
      expect(contextMenuSrc).toContain("isAllowed('allow_reactions')");
      // Fix 2 (WEB-03): "N reactions" context menu row gated via effectiveCanShowReactionsCount
      expect(contextMenuSrc).toContain('const effectiveCanShowReactionsCount = Boolean(allowReactions && canShowReactionsCount);');
      expect(contextMenuSrc).toContain('{(canShowSeenBy || effectiveCanShowReactionsCount) && (');
      expect(contextMenuSrc).toContain("icon={effectiveCanShowReactionsCount ? 'heart-outline' : 'group'}");
      expect(contextMenuSrc).toContain('onClick={effectiveCanShowReactionsCount ? onShowReactors : onShowSeenBy}');
      expect(contextMenuSrc).toContain('{effectiveCanShowReactionsCount && message.reactors?.count ? (');
      expect(readSource('components/middle/message/ActionMessage.tsx')).toContain("isAllowed('allow_reactions')");
      expect(readSource('components/middle/message/hooks/useOuterHandlers.ts')).toContain("isAllowed('allow_reactions')");
    });
  });

  describe('WEB-04 & WEB-05: Unlock Saved Messages Tags & Quick Replies', () => {
    it('unlocks Saved Messages reaction tags for all non-premium users (WEB-04)', () => {
      const selectorSrc = readSource('components/middle/message/reactions/ReactionSelector.tsx');
      expect(selectorSrc).toContain('const areReactionsLocked = false;');
      expect(selectorSrc).not.toContain('SubscribeTagAbout');
      expect(selectorSrc).not.toContain('openPremiumModal');

      const reactionsSrc = readSource('components/middle/message/reactions/Reactions.tsx');
      expect(reactionsSrc).not.toContain('openPremiumModal');
      expect(reactionsSrc).toMatch(/withContextMenu\s*\n\s*onClick=\{handleClick\}/);
    });

    it('gates / quick replies on allow_quick_replies instead of isCurrentUserPremium and enforces sendQuickReply flag (WEB-05)', async () => {
      const chatId = goGroupIdToTgId('g_r28_qr');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          replies: [{ id: 'qr_1', shortcut: 'hello', text: 'Welcome to FaDianBao!' }],
        })
        .mockResolvedValueOnce({
          message: {
            message_id: 'm_qr_1',
            tg_msg_id: 701,
            channel_id: 'g_r28_qr',
            channel_type: 2,
            from_uid: 'u_me',
            msg_type: 1,
            payload_json: JSON.stringify({ type: 1, text: 'Welcome to FaDianBao!' }),
          },
        });

      // Enabled
      fdbFeatureFlags.applyServerSettings({ features: { allow_quick_replies: true } });
      const fetched = await dispatchFdbV34Method('fetchQuickReplies', [{}]);
      expect(fetched.value.quickReplies[1]).toMatchObject({ shortcut: 'hello' });
      const sent = await dispatchFdbV34Method('sendQuickReply', [{ chat: { id: chatId }, shortcutId: 1 }]);
      expect(sent.value).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/messages/send', expect.objectContaining({ method: 'POST' }));

      // Disabled -> blocked with error toast, zero network call
      fdbFeatureFlags.applyServerSettings({ features: { allow_quick_replies: false } });
      apiSpy.mockClear();
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);
      const blocked = await dispatchFdbV34Method('sendQuickReply', [{ chat: { id: chatId }, shortcutId: 1 }]);
      expect(blocked.value).toBe(false);
      expect(apiSpy).not.toHaveBeenCalled();
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'error',
        error: expect.objectContaining({ message: expect.stringContaining('快捷回复') }),
      }));

      // Verify Composer & Tiptap command tooltip use allowQuickReplies
      expect(readSource('components/common/tooltips/extensions/richEditorTooltips/command.ts'))
        .toContain('context.allowQuickReplies');
      expect(readSource('components/common/Composer.tsx'))
        .toContain("const allowQuickReplies = fdbFlags.isAllowed('allow_quick_replies');");
    });
  });

  describe('WEB-06: global_protect_content Full Protection', () => {
    it('enforces global_protect_content across selectIsChatProtected, selectIsMessageProtected, and selectHasProtectedMessage', () => {
      const chatId = '-1001001';
      const msg: ApiMessage = {
        id: 10,
        chatId,
        date: 1700000000,
        isOutgoing: false,
        content: { text: { text: 'secret' } },
      };
      const mockGlobal = {
        chats: {
          byId: { [chatId]: { id: chatId, type: 'chatTypeSuperGroup', isProtected: false } },
          fullInfoById: {},
        },
        messages: {
          byChatId: { [chatId]: { byId: { 10: msg } } },
        },
      } as any;

      fdbFeatureFlags.applyServerSettings({ features: { global_protect_content: false } });
      expect(selectIsChatProtected(mockGlobal, chatId)).toBe(false);
      expect(selectIsMessageProtected(mockGlobal, msg)).toBe(false);
      expect(selectHasProtectedMessage(mockGlobal, chatId, [10])).toBe(false);

      fdbFeatureFlags.applyServerSettings({ features: { global_protect_content: true } });
      expect(selectIsChatProtected(mockGlobal, chatId)).toBe(true);
      expect(selectIsMessageProtected(mockGlobal, msg)).toBe(true);
      expect(selectHasProtectedMessage(mockGlobal, chatId, [10])).toBe(true);

      // Verify UI surfaces use reactive effectiveIsProtected & block multi-select copy
      expect(readSource('components/middle/message/Message.tsx')).toContain('const effectiveIsProtected = Boolean(isProtected || isGlobalProtected);');
      expect(readSource('components/middle/MessageSelectToolbar.tsx'))
        .toContain('useCopySelectedMessages(Boolean(isActive && !reportContext && !effectiveHasProtectedMessage))');
      expect(readSource('components/middle/MessageList.tsx'))
        .toContain("(isChatProtected || fdbFlags.isAllowed('global_protect_content')) && 'hide-on-print'");
    });
  });

  describe('WEB-07 & WEB-08: Trusted Deep Links & Broadcast Forward Metadata', () => {
    it('restricts HTTP(S) deep links to trusted origins, supports story links, and rejects zero IDs (WEB-07)', () => {
      const sameOrigin = window.location.origin;
      expect(isTrustedFdbHttpUrl('https://zoom.us/join/123456')).toBe(false);
      expect(isDeepLink('https://zoom.us/join/123456')).toBe(false);
      expect(isDeepLink('https://meet.example.org/call/abc')).toBe(false);
      expect(isDeepLink('https://external.example.com/msg/g_1/42')).toBe(false);
      expect(isDeepLink('https://external.example.com/#join/abc')).toBe(false);
      expect(isDeepLink('https://aiwl2027.com/u/alice/s/0')).toBe(false);
      expect(isDeepLink('fdb://u/alice/s/0')).toBe(false);
      // Fix 6 (WEB-07): leading-zero msg ID, double-slash story, and bare story links rejected
      expect(isDeepLink('fdb://msg/g_1/007')).toBe(false);
      expect(isDeepLink('fdb://u/alice/s//42')).toBe(false);
      expect(isDeepLink('fdb://u/alice/s')).toBe(false);
      expect(isDeepLink('https://aiwl2027.com/u/alice/s//42')).toBe(false);
      expect(isDeepLink('https://aiwl2027.com/u/alice/s')).toBe(false);

      expect(isDeepLink(`${sameOrigin}/u/alice/s/42`)).toBe(true);
      expect(isDeepLink(`${sameOrigin}/#/u/alice/s/42`)).toBe(true);
      expect(isDeepLink('https://aiwl2027.com/u/alice/s/42')).toBe(true);
      expect(isDeepLink('fdb://u/alice/s/42')).toBe(true);
      expect(isDeepLink('fdb://u/alice/s/42/')).toBe(true);
      expect(isDeepLink('fdb://u/alice/s/42?foo=1')).toBe(true);
      expect(resolveBrandedInitialHashTarget('msg/g_1/0', 'https://app.local')).toBeUndefined();
      expect(resolveBrandedInitialHashTarget('u/alice/s/0', 'https://app.local')).toBeUndefined();
      expect(resolveBrandedInitialHashTarget('u/alice/s/42', 'https://app.local'))
        .toBe('https://aiwl2027.com/u/alice/s/42');
    });

    it('separates signed broadcast, unsigned broadcast, and normal group forwards (WEB-08 / Contract W1-5)', () => {
      const tgChatId = goGroupIdToTgId('g_r28_fwd');
      const signed = mapGoAuditMessageToApiMessage({
        message_id: 'm_f1',
        tg_msg_id: 801,
        channel_id: 'g_r28_fwd',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'signed',
          fwd_from_is_broadcast: true,
          fwd_from_channel_id: 'g_ch',
          fwd_from_name: 'News Channel',
          fwd_post_author: 'Chief Editor',
        }),
      }, tgChatId, 'u_me', 'g_r28_fwd');
      expect(signed.forwardInfo?.isChannelPost).toBe(true);
      expect(signed.forwardInfo?.fromId).toBe(goGroupIdToTgId('g_ch'));
      expect(signed.forwardInfo?.postAuthorTitle).toBe('Chief Editor');

      const unsigned = mapGoAuditMessageToApiMessage({
        message_id: 'm_f2',
        tg_msg_id: 802,
        channel_id: 'g_r28_fwd',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'unsigned',
          fwd_from_is_broadcast: true,
          fwd_from_channel_id: 'g_ch',
          fwd_from_name: 'News Channel',
        }),
      }, tgChatId, 'u_me', 'g_r28_fwd');
      expect(unsigned.forwardInfo?.isChannelPost).toBe(true);
      expect(unsigned.forwardInfo?.postAuthorTitle).toBeUndefined();

      const groupForward = mapGoAuditMessageToApiMessage({
        message_id: 'm_f3',
        tg_msg_id: 803,
        channel_id: 'g_r28_fwd',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'group',
          fwd_from_channel_id: 'g_team',
          fwd_from_uid: 'u_alice',
          fwd_from_name: 'Alice',
        }),
      }, tgChatId, 'u_me', 'g_r28_fwd');
      expect(groupForward.forwardInfo?.isChannelPost).toBe(false);
      expect(groupForward.forwardInfo?.fromId).toBe(goUserIdToTgId('u_alice'));
      expect(groupForward.forwardInfo?.postAuthorTitle).toBeUndefined();
    });
  });

  describe('WEB-09: Cloud Draft Self-Echo Suppression', () => {
    it('suppresses own saveDraft, clearDraft, and origin_session_id echoes while delivering remote drafts and post-TTL clears', async () => {
      vi.useFakeTimers();
      vi.setSystemTime(new Date('2026-12-25T12:00:00Z'));
      const chatId = goGroupIdToTgId('g_r28_draft');
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });
      const enqueueSpy = vi.spyOn(fdbClient as any, 'enqueueEmit').mockImplementation(() => undefined);

      // Rapid burst: saveDraft("a") then saveDraft("ab")
      await dispatchFdbMethod('saveDraft', [{ chat: { id: chatId }, draft: { text: { text: 'a' } } }]);
      await dispatchFdbMethod('saveDraft', [{ chat: { id: chatId }, draft: { text: { text: 'ab' } } }]);

      // Self echoes for "a" and "ab" must BOTH be suppressed
      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_r28_draft',
        channel_type: 2,
        payload: { text: 'a', reply_to_msg_id: '' },
      });
      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_r28_draft',
        channel_type: 2,
        payload: { text: 'ab', reply_to_msg_id: '' },
      });
      expect(enqueueSpy).not.toHaveBeenCalled();

      // Remote device draft MUST be emitted
      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_r28_draft',
        channel_type: 2,
        payload: { text: 'from mobile', reply_to_msg_id: '' },
      });
      expect(enqueueSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'draftMessage',
        chatId,
        draft: expect.objectContaining({ text: { text: 'from mobile' } }),
      }));

      // Same origin_session_id MUST be suppressed
      enqueueSpy.mockClear();
      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_r28_draft',
        channel_type: 2,
        payload: { text: 'origin match', origin_session_id: 'sess_tab_local' },
      });
      expect(enqueueSpy).not.toHaveBeenCalled();

      // clearDraft self-echo MUST be suppressed
      await dispatchFdbMethod('clearDraft', [{ chat: { id: chatId } }]);
      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_r28_draft',
        channel_type: 2,
        payload: { text: '', reply_to_msg_id: '' },
      });
      expect(enqueueSpy).not.toHaveBeenCalled();

      // After TTL (6s), a remote clear IS emitted
      await dispatchFdbMethod('clearDraft', [{ chat: { id: chatId } }]);
      vi.advanceTimersByTime(6000);
      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_r28_draft',
        channel_type: 2,
        payload: { text: '', reply_to_msg_id: '' },
      });
      expect(enqueueSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'draftMessage',
        chatId,
        draft: undefined,
      }));
    });

    it('suppresses out-of-order rapid burst draft echoes (a, ab, abc -> ab, a, abc) without clobbering (Fix 3)', async () => {
      vi.useFakeTimers();
      vi.setSystemTime(new Date('2026-12-25T12:05:00Z'));
      const chatId = goGroupIdToTgId('g_r28_draft_ooo');
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });
      const enqueueSpy = vi.spyOn(fdbClient as any, 'enqueueEmit').mockImplementation(() => undefined);

      await dispatchFdbMethod('saveDraft', [{ chat: { id: chatId }, draft: { text: { text: 'a' } } }]);
      await dispatchFdbMethod('saveDraft', [{ chat: { id: chatId }, draft: { text: { text: 'ab' } } }]);
      await dispatchFdbMethod('saveDraft', [{ chat: { id: chatId }, draft: { text: { text: 'abc' } } }]);

      // Out-of-order WS echoes: 'ab' arrives before 'a', followed by 'abc'
      for (const echoed of ['ab', 'a', 'abc']) {
        (fdbClient as any).handleWSEvent({
          type: 'draft.updated',
          channel_id: 'g_r28_draft_ooo',
          channel_type: 2,
          payload: { text: echoed, reply_to_msg_id: '' },
        });
      }
      expect(enqueueSpy).not.toHaveBeenCalled();

      // Genuine remote draft still arrives cleanly afterwards
      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_r28_draft_ooo',
        channel_type: 2,
        payload: { text: 'remote synced', reply_to_msg_id: '' },
      });
      expect(enqueueSpy).toHaveBeenCalledTimes(1);
    });
  });

  describe('WEB-10: Live GroupCall / Video / Screen Share Revocation on config.updated', () => {
    it('tears down active groupCallMesh on allow_group_call=false, stops video on allow_video_call=false, and stops screen share on allow_screen_share=false', async () => {
      const renegotiateSpy = vi.fn().mockResolvedValue({ sfu_enabled: true, sdp_answer: 'v=0\r\n' });
      const closeSfuSpy = vi.fn();
      const camTrack = { id: 'cam_1', kind: 'video', readyState: 'live', stop: vi.fn() };
      const scrTrack = { id: 'scr_1', kind: 'video', readyState: 'live', stop: vi.fn(), onended: null as any };
      const audTrack = { id: 'aud_1', kind: 'audio', readyState: 'live', stop: vi.fn() };

      const fakeSfuPc = {
        iceGatheringState: 'complete',
        signalingState: 'have-local-offer',
        localDescription: { sdp: 'v=0\r\n' },
        getSenders: vi.fn(() => []),
        removeTrack: vi.fn(),
        addTrack: vi.fn(),
        createOffer: vi.fn().mockResolvedValue({ type: 'offer', sdp: 'v=0\r\n' }),
        setLocalDescription: vi.fn().mockResolvedValue(undefined),
        setRemoteDescription: vi.fn().mockResolvedValue(undefined),
        close: closeSfuSpy,
      } as unknown as RTCPeerConnection;

      const localTracks: any[] = [audTrack, camTrack];
      const fakeLocalStream = {
        getTracks: () => [...localTracks],
        getAudioTracks: () => localTracks.filter((t) => t.kind === 'audio'),
        getVideoTracks: () => localTracks.filter((t) => t.kind === 'video'),
        removeTrack: (t: any) => {
          const i = localTracks.indexOf(t);
          if (i >= 0) localTracks.splice(i, 1);
        },
      } as unknown as MediaStream;

      groupCallMesh.configure({
        sendSignal: async () => undefined,
        fetchIceServers: async () => [],
        tgToUid: (tg) => tg,
        uidToTg: (u) => u,
        renegotiateSfu: renegotiateSpy,
      });
      groupCallMesh.setActiveCallContext('call_live_1', 'u_me', 'tg_me', 'g_live_1');
      (groupCallMesh as any).isSfuMode = true;
      (groupCallMesh as any).sfuPc = fakeSfuPc;
      (groupCallMesh as any).localStream = fakeLocalStream;
      (groupCallMesh as any).screenStream = { getTracks: () => [scrTrack] };
      (groupCallMesh as any).isVideoEnabled = true;
      (groupCallMesh as any).isPresentationEnabled = true;

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });
      const enqueueSpy = vi.spyOn(fdbClient as any, 'enqueueEmit').mockImplementation(() => undefined);
      const stop1v1ScreenSpy = vi.spyOn(webrtcCallManager, 'stopScreenShare').mockResolvedValue(undefined);
      vi.spyOn(webrtcCallManager, 'getState').mockReturnValue({ isScreenSharing: true } as any);

      // 1. Revoke allow_video_call -> stops camera without leaving call
      (fdbClient as any).handleWSEvent({
        type: 'config.updated',
        payload: {
          features: { allow_group_call: true, allow_video_call: false, allow_screen_share: true },
        },
      });
      await new Promise((r) => setTimeout(r, 15));
      expect(camTrack.stop).toHaveBeenCalled();
      expect(groupCallMesh.isStreamEnabled('video')).toBe(false);
      expect(groupCallMesh.getActiveCallId()).toBe('call_live_1');
      expect(renegotiateSpy).toHaveBeenCalledWith('g_live_1', expect.any(String), 'call_live_1', {
        hasVideo: false,
        hasPresentation: true,
      });

      // 2. Revoke allow_screen_share -> stops screen share & 1v1 screen share & emits updateGroupCallLeavePresentation
      renegotiateSpy.mockClear();
      (fdbClient as any).handleWSEvent({
        type: 'config.updated',
        payload: {
          features: { allow_group_call: true, allow_video_call: false, allow_screen_share: false },
        },
      });
      await new Promise((r) => setTimeout(r, 15));
      expect(scrTrack.stop).toHaveBeenCalled();
      expect(groupCallMesh.isStreamEnabled('presentation')).toBe(false);
      expect(enqueueSpy).toHaveBeenCalledWith({ '@type': 'updateGroupCallLeavePresentation' });
      expect(stop1v1ScreenSpy).toHaveBeenCalled();

      // 3. Revoke allow_group_call -> full teardown + /leave API call
      apiSpy.mockClear();
      (fdbClient as any).handleWSEvent({
        type: 'config.updated',
        payload: {
          features: { allow_group_call: false },
        },
      });
      expect(groupCallMesh.getActiveCallId()).toBe('');
      expect(closeSfuSpy).toHaveBeenCalled();
      expect(audTrack.stop).toHaveBeenCalled();
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/calls/group/call_live_1/leave', { method: 'POST' });
    });

    it('aborts 1v1 toggleScreenShare on mid-flight allow_screen_share=false and enforces live allow_video_call on 1v1 camera (Fix 9)', async () => {
      const origMediaDevices = navigator.mediaDevices;
      const scrDeferred = makeDeferred<MediaStream>();
      const scrTrack = { id: 'scr_1v1_mid', kind: 'video', readyState: 'live', stop: vi.fn(), onended: null as any };
      const camTrack = { id: 'cam_1v1_1', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
      const addTrackSpy = vi.fn();
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      Object.defineProperty(navigator, 'mediaDevices', {
        configurable: true,
        value: {
          getDisplayMedia: vi.fn(() => scrDeferred.promise),
        },
      });

      try {
        fdbFeatureFlags.applyServerSettings({
          features: { allow_screen_share: true, allow_video_call: true },
        });
        (webrtcCallManager as any).pc = {
          getSenders: vi.fn(() => []),
          addTrack: addTrackSpy,
          removeTrack: vi.fn(),
          close: vi.fn(),
        };
        (webrtcCallManager as any).state = {
          callId: 'call_1v1_rev',
          peerUid: 'u_bob',
          peerTgId: goUserIdToTgId('u_bob'),
          peerName: 'Bob',
          isVideo: true,
          isScreenSharing: false,
          isMuted: false,
          isCameraOff: false,
          phase: 'connected',
          localStream: {
            getTracks: () => [camTrack],
            getAudioTracks: () => [],
            getVideoTracks: () => [camTrack],
          },
        };

        // 1. Start 1v1 toggleScreenShare -> revoke allow_screen_share mid-flight via WS config.updated -> resolve getDisplayMedia
        const togglePromise = webrtcCallManager.toggleScreenShare();
        (fdbClient as any).handleWSEvent({
          type: 'config.updated',
          payload: { features: { allow_screen_share: false, allow_video_call: true } },
        });
        scrDeferred.resolve({
          getTracks: () => [scrTrack],
          getVideoTracks: () => [scrTrack],
        } as unknown as MediaStream);
        await togglePromise;

        expect(scrTrack.stop).toHaveBeenCalled();
        expect(addTrackSpy).not.toHaveBeenCalled();
        expect(webrtcCallManager.getState()?.isScreenSharing).toBe(false);

        // 2. Live allow_video_call=false disables active 1v1 camera and blocks re-enabling via toggleCamera()
        (fdbClient as any).handleWSEvent({
          type: 'config.updated',
          payload: { features: { allow_screen_share: false, allow_video_call: false } },
        });
        expect(camTrack.enabled).toBe(false);
        expect(webrtcCallManager.getState()?.isCameraOff).toBe(true);

        await webrtcCallManager.toggleCamera();
        expect(camTrack.enabled).toBe(false);
        expect(webrtcCallManager.getState()?.isCameraOff).toBe(true);
      } finally {
        webrtcCallManager.hangUp();
        Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: origMediaDevices });
      }
    });

    it('disables video track when allow_video_call flips false during pending startCall/acceptCall getUserMedia and guards post-createPeerConnection hangUp (Iter-3 Fix B)', async () => {
      const origMediaDevices = navigator.mediaDevices;
      const origRTCPC = (globalThis as any).RTCPeerConnection;
      const origMediaStream = (globalThis as any).MediaStream;

      class FakeMediaStream {
        private tracks: any[];
        constructor(tracks: any[] = []) {
          this.tracks = [...tracks];
        }
        getTracks() { return [...this.tracks]; }
        getAudioTracks() { return this.tracks.filter((t) => t.kind === 'audio'); }
        getVideoTracks() { return this.tracks.filter((t) => t.kind === 'video'); }
        addTrack(t: any) { this.tracks.push(t); }
      }

      const startGumDef = makeDeferred<MediaStream>();
      const acceptGumDef = makeDeferred<MediaStream>();
      const iceHangupGumDef = makeDeferred<MediaStream>();
      const iceDef = makeDeferred<RTCIceServer[]>();
      const sendSignalSpy = vi.fn().mockResolvedValue(undefined);
      const createdPcs: any[] = [];

      let gumCall = 0;
      Object.defineProperty(navigator, 'mediaDevices', {
        configurable: true,
        value: {
          getUserMedia: vi.fn(() => {
            gumCall += 1;
            if (gumCall === 1) return startGumDef.promise;
            if (gumCall === 2) return acceptGumDef.promise;
            return iceHangupGumDef.promise;
          }),
        },
      });
      (globalThis as any).MediaStream = FakeMediaStream;
      (globalThis as any).RTCPeerConnection = class FakeRTCPC {
        signalingState = 'stable';
        iceConnectionState = 'new';
        connectionState = 'new';
        remoteDescription: any = null;
        ontrack: any = null;
        onicecandidate: any = null;
        oniceconnectionstatechange: any = null;
        onconnectionstatechange: any = null;
        addTrack = vi.fn();
        getSenders = vi.fn(() => []);
        createOffer = vi.fn().mockResolvedValue({ type: 'offer', sdp: 'v=0\r\n' });
        createAnswer = vi.fn().mockResolvedValue({ type: 'answer', sdp: 'v=0\r\n' });
        setLocalDescription = vi.fn().mockResolvedValue(undefined);
        setRemoteDescription = vi.fn().mockResolvedValue(undefined);
        addIceCandidate = vi.fn().mockResolvedValue(undefined);
        close = vi.fn();
        constructor() {
          createdPcs.push(this);
        }
      };

      try {
        vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });
        webrtcCallManager.configure(sendSignalSpy, async () => []);

        // 1. startCall(isVideo=true) pending getUserMedia + WS config.updated allow_video_call=false
        fdbFeatureFlags.applyServerSettings({ features: { allow_video_call: true, allow_voice_call: true } });
        const startAud = { id: 's_aud', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
        const startVid = { id: 's_vid', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };

        const startPromise = webrtcCallManager.startCall('u_bob', goUserIdToTgId('u_bob'), 'Bob', true);
        (fdbClient as any).handleWSEvent({
          type: 'config.updated',
          payload: { features: { allow_video_call: false, allow_voice_call: true } },
        });
        startGumDef.resolve(new FakeMediaStream([startAud, startVid]) as unknown as MediaStream);
        await startPromise;

        expect(startVid.enabled).toBe(false);
        expect(webrtcCallManager.getState()?.isCameraOff).toBe(true);
        webrtcCallManager.hangUp();

        // 2. acceptCall(isVideo=true) pending getUserMedia + WS config.updated allow_video_call=false
        fdbFeatureFlags.applyServerSettings({ features: { allow_video_call: true, allow_voice_call: true } });
        webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
          call_id: 'call_inc_vid_1',
          signal_type: 'offer',
          is_video: true,
          sdp: 'v=0\r\n',
        });
        const accAud = { id: 'a_aud', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
        const accVid = { id: 'a_vid', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };

        const acceptPromise = webrtcCallManager.acceptCall();
        (fdbClient as any).handleWSEvent({
          type: 'config.updated',
          payload: { features: { allow_video_call: false, allow_voice_call: true } },
        });
        acceptGumDef.resolve(new FakeMediaStream([accAud, accVid]) as unknown as MediaStream);
        await acceptPromise;

        expect(accVid.enabled).toBe(false);
        expect(webrtcCallManager.getState()?.isCameraOff).toBe(true);
        webrtcCallManager.hangUp();

        // 3. startCall hangUp() during createPeerConnection(fetchIce) closes orphaned pc and sends no offer
        sendSignalSpy.mockClear();
        createdPcs.length = 0;
        fdbFeatureFlags.applyServerSettings({
          voice_call_policy: 'all_users',
          features: { allow_video_call: true, allow_voice_call: true },
        });
        webrtcCallManager.configure(sendSignalSpy, () => iceDef.promise);
        const hangAud = { id: 'h_aud', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
        const startHangPromise = webrtcCallManager.startCall('u_bob', goUserIdToTgId('u_bob'), 'Bob', false);
        iceHangupGumDef.resolve(new FakeMediaStream([hangAud]) as unknown as MediaStream);
        await new Promise((r) => setTimeout(r, 5));
        webrtcCallManager.hangUp();
        sendSignalSpy.mockClear();
        iceDef.resolve([]);
        await startHangPromise;

        expect(webrtcCallManager.getState()).toBeUndefined();
        expect(createdPcs).toHaveLength(1);
        expect(createdPcs[0].close).toHaveBeenCalled();
        expect(sendSignalSpy).not.toHaveBeenCalled();
      } finally {
        webrtcCallManager.hangUp();
        Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: origMediaDevices });
        (globalThis as any).RTCPeerConnection = origRTCPC;
        (globalThis as any).MediaStream = origMediaStream;
      }
    });

    it('prevents zombie state revival and mid-replaceTrack allow_screen_share bypass in 1v1 toggleScreenShare & stopScreenShare (Iter-3 Fix C)', async () => {
      const origMediaDevices = navigator.mediaDevices;
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      try {
        // 1. toggleScreenShare() pending replaceTrack() + hangUp() -> NO zombie ActiveCallState revival
        const replaceDef1 = makeDeferred<void>();
        const scrTrack1 = { id: 'scr_rt_1', kind: 'video', readyState: 'live', stop: vi.fn(), onended: null as any };
        const camTrack1 = { id: 'cam_rt_1', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
        const sender1 = { track: camTrack1, replaceTrack: vi.fn(() => replaceDef1.promise) };

        Object.defineProperty(navigator, 'mediaDevices', {
          configurable: true,
          value: {
            getDisplayMedia: vi.fn().mockResolvedValue({
              getTracks: () => [scrTrack1],
              getVideoTracks: () => [scrTrack1],
            }),
          },
        });
        fdbFeatureFlags.applyServerSettings({ features: { allow_screen_share: true, allow_video_call: true } });
        (webrtcCallManager as any).pc = {
          getSenders: vi.fn(() => [sender1]),
          addTrack: vi.fn(),
          removeTrack: vi.fn(),
          close: vi.fn(),
        };
        (webrtcCallManager as any).state = {
          callId: 'call_rt_hangup',
          peerUid: 'u_bob',
          peerTgId: goUserIdToTgId('u_bob'),
          peerName: 'Bob',
          isVideo: true,
          isScreenSharing: false,
          isMuted: false,
          isCameraOff: false,
          phase: 'connected',
          localStream: {
            getTracks: () => [camTrack1],
            getAudioTracks: () => [],
            getVideoTracks: () => [camTrack1],
          },
        };

        const togglePromise1 = webrtcCallManager.toggleScreenShare();
        await new Promise((r) => setTimeout(r, 5));
        webrtcCallManager.hangUp();
        replaceDef1.resolve(undefined);
        await togglePromise1;

        expect(webrtcCallManager.getState()).toBeUndefined();
        expect(scrTrack1.stop).toHaveBeenCalled();

        // 2. toggleScreenShare() pending replaceTrack() + WS config.updated allow_screen_share=false -> stops screen track & restores camera
        const replaceDef2 = makeDeferred<void>();
        const scrTrack2 = { id: 'scr_rt_2', kind: 'video', readyState: 'live', stop: vi.fn(), onended: null as any };
        const camTrack2 = { id: 'cam_rt_2', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
        const replaceTrackSpy2 = vi.fn((track: any) => (
          track === scrTrack2 ? replaceDef2.promise : Promise.resolve(undefined)
        ));
        const sender2 = { track: camTrack2, replaceTrack: replaceTrackSpy2 };

        Object.defineProperty(navigator, 'mediaDevices', {
          configurable: true,
          value: {
            getDisplayMedia: vi.fn().mockResolvedValue({
              getTracks: () => [scrTrack2],
              getVideoTracks: () => [scrTrack2],
            }),
          },
        });
        fdbFeatureFlags.applyServerSettings({ features: { allow_screen_share: true, allow_video_call: true } });
        (webrtcCallManager as any).pc = {
          getSenders: vi.fn(() => [sender2]),
          addTrack: vi.fn(),
          removeTrack: vi.fn(),
          close: vi.fn(),
        };
        (webrtcCallManager as any).state = {
          callId: 'call_rt_revoke',
          peerUid: 'u_bob',
          peerTgId: goUserIdToTgId('u_bob'),
          peerName: 'Bob',
          isVideo: true,
          isScreenSharing: false,
          isMuted: false,
          isCameraOff: false,
          phase: 'connected',
          localStream: {
            getTracks: () => [camTrack2],
            getAudioTracks: () => [],
            getVideoTracks: () => [camTrack2],
          },
        };

        const togglePromise2 = webrtcCallManager.toggleScreenShare();
        await new Promise((r) => setTimeout(r, 5));
        (fdbClient as any).handleWSEvent({
          type: 'config.updated',
          payload: { features: { allow_screen_share: false, allow_video_call: true } },
        });
        replaceDef2.resolve(undefined);
        await togglePromise2;

        expect(scrTrack2.stop).toHaveBeenCalled();
        expect(replaceTrackSpy2).toHaveBeenCalledWith(camTrack2);
        expect(webrtcCallManager.getState()?.isScreenSharing).toBe(false);
        webrtcCallManager.hangUp();

        // 3. stopScreenShare() pending replaceTrack() + hangUp() -> NO zombie ActiveCallState revival
        const replaceDef3 = makeDeferred<void>();
        const scrTrack3 = { id: 'scr_rt_3', kind: 'video', readyState: 'live', stop: vi.fn(), onended: null as any };
        const camTrack3 = { id: 'cam_rt_3', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
        const sender3 = { track: scrTrack3, replaceTrack: vi.fn(() => replaceDef3.promise) };

        (webrtcCallManager as any).screenStream = {
          getTracks: () => [scrTrack3],
          getVideoTracks: () => [scrTrack3],
        };
        (webrtcCallManager as any).pc = {
          getSenders: vi.fn(() => [sender3]),
          addTrack: vi.fn(),
          removeTrack: vi.fn(),
          close: vi.fn(),
        };
        (webrtcCallManager as any).state = {
          callId: 'call_rt_stop_hangup',
          peerUid: 'u_bob',
          peerTgId: goUserIdToTgId('u_bob'),
          peerName: 'Bob',
          isVideo: true,
          isScreenSharing: true,
          isMuted: false,
          isCameraOff: false,
          phase: 'connected',
          localStream: {
            getTracks: () => [camTrack3],
            getAudioTracks: () => [],
            getVideoTracks: () => [camTrack3],
          },
        };

        const stopPromise = webrtcCallManager.stopScreenShare();
        await new Promise((r) => setTimeout(r, 5));
        webrtcCallManager.hangUp();
        replaceDef3.resolve(undefined);
        await stopPromise;

        expect(webrtcCallManager.getState()).toBeUndefined();
      } finally {
        webrtcCallManager.hangUp();
        Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: origMediaDevices });
      }
    });

    it('guards all 7 ended-phase & cross-call async races in startCall, acceptCall, answer, and mid-call offer renegotiation (Iter-4)', async () => {
      vi.useFakeTimers();
      const origMediaDevices = navigator.mediaDevices;
      const origRTCPC = (globalThis as any).RTCPeerConnection;
      const origMediaStream = (globalThis as any).MediaStream;

      class FakeMediaStream {
        private tracks: any[];
        constructor(tracks: any[] = []) {
          this.tracks = [...tracks];
        }
        getTracks() { return [...this.tracks]; }
        getAudioTracks() { return this.tracks.filter((t) => t.kind === 'audio'); }
        getVideoTracks() { return this.tracks.filter((t) => t.kind === 'video'); }
        addTrack(t: any) { this.tracks.push(t); }
      }

      const flushMicrotasks = async (rounds = 8) => {
        for (let i = 0; i < rounds; i += 1) {
          await Promise.resolve();
        }
      };

      const sendSignalSpy = vi.fn().mockResolvedValue(undefined);
      const createdPcs: any[] = [];
      let nextRemoteDescDeferred: ReturnType<typeof makeDeferred<void>> | undefined;

      (globalThis as any).MediaStream = FakeMediaStream;
      (globalThis as any).RTCPeerConnection = class FakeRTCPC {
        closed = false;
        signalingState = 'stable';
        iceConnectionState = 'new';
        connectionState = 'new';
        remoteDescription: any = null;
        ontrack: any = null;
        onicecandidate: any = null;
        oniceconnectionstatechange: any = null;
        onconnectionstatechange: any = null;
        addTrack = vi.fn();
        getSenders = vi.fn(() => []);
        createOffer = vi.fn().mockResolvedValue({ type: 'offer', sdp: 'v=0\r\noffer' });
        createAnswer = vi.fn().mockResolvedValue({ type: 'answer', sdp: 'v=0\r\nanswer' });
        setLocalDescription = vi.fn().mockResolvedValue(undefined);
        setRemoteDescription = vi.fn((desc: any) => {
          if (nextRemoteDescDeferred) {
            const def = nextRemoteDescDeferred;
            nextRemoteDescDeferred = undefined;
            return def.promise.then(() => {
              this.remoteDescription = desc;
            });
          }
          this.remoteDescription = desc;
          return Promise.resolve();
        });
        addIceCandidate = vi.fn().mockResolvedValue(undefined);
        close = vi.fn(() => {
          this.closed = true;
        });
        constructor() {
          createdPcs.push(this);
        }
      };

      const makeTrack = (id: string, kind: 'audio' | 'video') => {
        const track: any = {
          id,
          kind,
          enabled: true,
          readyState: 'live',
          stop: vi.fn(() => {
            track.readyState = 'ended';
          }),
        };
        return track;
      };

      try {
        fdbFeatureFlags.applyServerSettings({
          voice_call_policy: 'all_users',
          features: { allow_video_call: true, allow_voice_call: true, allow_screen_share: true },
        });
        webrtcCallManager.configure(sendSignalSpy, async () => []);

        // Probe 1: acceptCall pending getUserMedia + remote hangup (phase: 'ended')
        {
          const gumDef = makeDeferred<MediaStream>();
          Object.defineProperty(navigator, 'mediaDevices', {
            configurable: true,
            value: { getUserMedia: vi.fn(() => gumDef.promise) },
          });
          sendSignalSpy.mockClear();
          createdPcs.length = 0;

          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: 'call_iter4_acc_gum',
            signal_type: 'offer',
            is_video: true,
            sdp: 'v=0\r\n',
          });
          const acceptPromise = webrtcCallManager.acceptCall();
          await flushMicrotasks();

          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: 'call_iter4_acc_gum',
            signal_type: 'hangup',
          });
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          const aud = makeTrack('p1_aud', 'audio');
          const vid = makeTrack('p1_vid', 'video');
          gumDef.resolve(new FakeMediaStream([aud, vid]) as unknown as MediaStream);
          await acceptPromise;

          expect(aud.stop).toHaveBeenCalled();
          expect(vid.stop).toHaveBeenCalled();
          expect(sendSignalSpy.mock.calls.filter((c) => c[1]?.signal_type === 'answer')).toHaveLength(0);
          expect(createdPcs.filter((p) => !p.closed)).toHaveLength(0);
          expect((webrtcCallManager as any).pc).toBeUndefined();
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          await vi.advanceTimersByTimeAsync(2200);
          expect(webrtcCallManager.getState()).toBeUndefined();
        }

        // Probe 2: acceptCall pending fetchIce + remote hangup (phase: 'ended')
        {
          const aud = makeTrack('p2_aud', 'audio');
          const vid = makeTrack('p2_vid', 'video');
          const iceDef = makeDeferred<RTCIceServer[]>();
          Object.defineProperty(navigator, 'mediaDevices', {
            configurable: true,
            value: { getUserMedia: vi.fn().mockResolvedValue(new FakeMediaStream([aud, vid])) },
          });
          webrtcCallManager.configure(sendSignalSpy, () => iceDef.promise);
          sendSignalSpy.mockClear();
          createdPcs.length = 0;

          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: 'call_iter4_acc_ice',
            signal_type: 'offer',
            is_video: true,
            sdp: 'v=0\r\n',
          });
          const acceptPromise = webrtcCallManager.acceptCall();
          await flushMicrotasks();

          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: 'call_iter4_acc_ice',
            signal_type: 'hangup',
          });
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          iceDef.resolve([]);
          await acceptPromise;

          expect(aud.stop).toHaveBeenCalled();
          expect(vid.stop).toHaveBeenCalled();
          expect(sendSignalSpy.mock.calls.filter((c) => c[1]?.signal_type === 'answer')).toHaveLength(0);
          expect(createdPcs.filter((p) => !p.closed)).toHaveLength(0);
          expect(createdPcs[0]?.close).toHaveBeenCalled();
          expect((webrtcCallManager as any).pc).toBeUndefined();
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          await vi.advanceTimersByTimeAsync(2200);
          expect(webrtcCallManager.getState()).toBeUndefined();
        }

        // Probe 3: startCall pending getUserMedia + hangUp(reason) (phase: 'ended')
        {
          const gumDef = makeDeferred<MediaStream>();
          Object.defineProperty(navigator, 'mediaDevices', {
            configurable: true,
            value: { getUserMedia: vi.fn(() => gumDef.promise) },
          });
          webrtcCallManager.configure(sendSignalSpy, async () => []);
          sendSignalSpy.mockClear();
          createdPcs.length = 0;

          const startPromise = webrtcCallManager.startCall('u_bob', goUserIdToTgId('u_bob'), 'Bob', true);
          await flushMicrotasks();

          webrtcCallManager.hangUp('已取消呼叫');
          sendSignalSpy.mockClear();
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          // Mutators during 'ended' must be no-ops and preserve the 2200ms auto-dismiss timer
          webrtcCallManager.disableCamera();
          await webrtcCallManager.toggleMute();
          await webrtcCallManager.toggleCamera();

          const aud = makeTrack('p3_aud', 'audio');
          const vid = makeTrack('p3_vid', 'video');
          gumDef.resolve(new FakeMediaStream([aud, vid]) as unknown as MediaStream);
          await startPromise;

          expect(aud.stop).toHaveBeenCalled();
          expect(vid.stop).toHaveBeenCalled();
          expect(sendSignalSpy.mock.calls.filter((c) => c[1]?.signal_type === 'offer')).toHaveLength(0);
          expect(createdPcs.filter((p) => !p.closed)).toHaveLength(0);
          expect((webrtcCallManager as any).pc).toBeUndefined();
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          await vi.advanceTimersByTimeAsync(2200);
          expect(webrtcCallManager.getState()).toBeUndefined();
        }

        // Probe 4: startCall pending fetchIce + hangUp(reason) (phase: 'ended')
        {
          const aud = makeTrack('p4_aud', 'audio');
          const vid = makeTrack('p4_vid', 'video');
          const iceDef = makeDeferred<RTCIceServer[]>();
          Object.defineProperty(navigator, 'mediaDevices', {
            configurable: true,
            value: { getUserMedia: vi.fn().mockResolvedValue(new FakeMediaStream([aud, vid])) },
          });
          webrtcCallManager.configure(sendSignalSpy, () => iceDef.promise);
          sendSignalSpy.mockClear();
          createdPcs.length = 0;

          const startPromise = webrtcCallManager.startCall('u_bob', goUserIdToTgId('u_bob'), 'Bob', true);
          await flushMicrotasks();

          webrtcCallManager.hangUp('已取消呼叫');
          sendSignalSpy.mockClear();
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          iceDef.resolve([]);
          await startPromise;

          expect(aud.stop).toHaveBeenCalled();
          expect(vid.stop).toHaveBeenCalled();
          expect(sendSignalSpy.mock.calls.filter((c) => c[1]?.signal_type === 'offer')).toHaveLength(0);
          expect(createdPcs.filter((p) => !p.closed)).toHaveLength(0);
          expect(createdPcs[0]?.close).toHaveBeenCalled();
          expect((webrtcCallManager as any).pc).toBeUndefined();
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          await vi.advanceTimersByTimeAsync(2200);
          expect(webrtcCallManager.getState()).toBeUndefined();
        }

        // Probe 5: answer setRemoteDescription pending + remote hangup -> phase stays 'ended' & auto-dismisses
        {
          Object.defineProperty(navigator, 'mediaDevices', {
            configurable: true,
            value: {
              getUserMedia: vi.fn().mockResolvedValue(
                new FakeMediaStream([makeTrack('p5_aud', 'audio')]),
              ),
            },
          });
          webrtcCallManager.configure(sendSignalSpy, async () => []);
          sendSignalSpy.mockClear();
          createdPcs.length = 0;

          await webrtcCallManager.startCall('u_bob', goUserIdToTgId('u_bob'), 'Bob', false);
          const callId = webrtcCallManager.getState()!.callId;
          expect(webrtcCallManager.getState()?.phase).toBe('outgoing');

          const answerSrdDef = makeDeferred<void>();
          nextRemoteDescDeferred = answerSrdDef;
          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: callId,
            signal_type: 'answer',
            sdp: 'v=0\r\nanswer',
          });

          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: callId,
            signal_type: 'hangup',
          });
          expect(webrtcCallManager.getState()?.phase).toBe('ended');

          // Late ICE candidate on ended call must be ignored
          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: callId,
            signal_type: 'ice',
            candidate: { candidate: 'candidate:late_ended' },
          });
          expect((webrtcCallManager as any).pendingCandidates).toHaveLength(0);

          answerSrdDef.resolve(undefined);
          await flushMicrotasks();

          expect(webrtcCallManager.getState()?.phase).toBe('ended');
          await vi.advanceTimersByTimeAsync(2200);
          expect(webrtcCallManager.getState()).toBeUndefined();
        }

        // Probe 6: Call 1 answer setRemoteDescription resolves after hangUp() + Call 2 start
        {
          Object.defineProperty(navigator, 'mediaDevices', {
            configurable: true,
            value: {
              getUserMedia: vi.fn(() => Promise.resolve(
                new FakeMediaStream([makeTrack(`p6_aud_${Math.random()}`, 'audio')]),
              )),
            },
          });
          webrtcCallManager.configure(sendSignalSpy, async () => []);
          createdPcs.length = 0;

          await webrtcCallManager.startCall('u_bob', goUserIdToTgId('u_bob'), 'Bob', false);
          const call1Id = webrtcCallManager.getState()!.callId;
          const answerSrdDef = makeDeferred<void>();
          nextRemoteDescDeferred = answerSrdDef;

          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: call1Id,
            signal_type: 'answer',
            sdp: 'v=0\r\nanswer1',
          });

          webrtcCallManager.hangUp();
          await webrtcCallManager.startCall('u_carol', goUserIdToTgId('u_carol'), 'Carol', false);
          const call2Id = webrtcCallManager.getState()!.callId;
          const pc2 = createdPcs[1];
          expect(webrtcCallManager.getState()?.phase).toBe('outgoing');

          webrtcCallManager.handleIncomingSignal('u_carol', goUserIdToTgId('u_carol'), 'Carol', {
            call_id: call2Id,
            signal_type: 'ice',
            candidate: { candidate: 'candidate:call2_1' },
          });
          expect((webrtcCallManager as any).pendingCandidates).toHaveLength(1);

          answerSrdDef.resolve(undefined);
          await flushMicrotasks();

          expect(webrtcCallManager.getState()?.callId).toBe(call2Id);
          expect(webrtcCallManager.getState()?.phase).toBe('outgoing');
          expect((webrtcCallManager as any).pendingCandidates).toHaveLength(1);
          expect(pc2.addIceCandidate).not.toHaveBeenCalled();
          webrtcCallManager.hangUp();
        }

        // Probe 7: Call 1 mid-call offer setRemoteDescription resolves after hangUp() + Call 2 start
        {
          Object.defineProperty(navigator, 'mediaDevices', {
            configurable: true,
            value: {
              getUserMedia: vi.fn(() => Promise.resolve(
                new FakeMediaStream([makeTrack(`p7_aud_${Math.random()}`, 'audio')]),
              )),
            },
          });
          webrtcCallManager.configure(sendSignalSpy, async () => []);
          createdPcs.length = 0;

          await webrtcCallManager.startCall('u_bob', goUserIdToTgId('u_bob'), 'Bob', false);
          const call1Id = webrtcCallManager.getState()!.callId;
          const pc1 = createdPcs[0];
          (webrtcCallManager as any).state = { ...webrtcCallManager.getState()!, phase: 'connected' };

          const renegSrdDef = makeDeferred<void>();
          nextRemoteDescDeferred = renegSrdDef;
          webrtcCallManager.handleIncomingSignal('u_bob', goUserIdToTgId('u_bob'), 'Bob', {
            call_id: call1Id,
            signal_type: 'offer',
            renegotiate: true,
            sdp: 'v=0\r\nreneg_offer1',
          });

          webrtcCallManager.hangUp();
          await webrtcCallManager.startCall('u_carol', goUserIdToTgId('u_carol'), 'Carol', false);
          const call2Id = webrtcCallManager.getState()!.callId;
          const pc2 = createdPcs[1];
          pc2.createAnswer.mockClear();
          pc2.setLocalDescription.mockClear();
          sendSignalSpy.mockClear();

          webrtcCallManager.handleIncomingSignal('u_carol', goUserIdToTgId('u_carol'), 'Carol', {
            call_id: call2Id,
            signal_type: 'ice',
            candidate: { candidate: 'candidate:call2_reneg_check' },
          });

          renegSrdDef.resolve(undefined);
          await flushMicrotasks();

          expect(pc2.createAnswer).not.toHaveBeenCalled();
          expect(pc2.setLocalDescription).not.toHaveBeenCalled();
          expect(pc1.createAnswer).not.toHaveBeenCalled();
          expect(sendSignalSpy).not.toHaveBeenCalled();
          expect((webrtcCallManager as any).pendingCandidates).toHaveLength(1);
          expect(webrtcCallManager.getState()?.callId).toBe(call2Id);
          expect(webrtcCallManager.getState()?.phase).toBe('outgoing');
          webrtcCallManager.hangUp();
        }
      } finally {
        webrtcCallManager.hangUp();
        Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: origMediaDevices });
        (globalThis as any).RTCPeerConnection = origRTCPC;
        (globalThis as any).MediaStream = origMediaStream;
        vi.useRealTimers();
      }
    });
  });

  describe('WEB-11 & WEB-12: groupCallMesh sessionGen Cancellation, Media Fixes & sfu_renegotiate (Contract W1-1)', () => {
    it('cancels stale in-flight join(), tryJoinSfu(), toggleStream(video), and startSharingScreen() on leave() (WEB-11)', async () => {
      const origMediaDevices = navigator.mediaDevices;
      const origRTCPC = (globalThis as any).RTCPeerConnection;

      const joinDeferred = makeDeferred<MediaStream>();
      const camDeferred = makeDeferred<MediaStream>();
      const scrDeferred = makeDeferred<MediaStream>();
      const sfuDeferred = makeDeferred<any>();

      const micTrack = { id: 'm1', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
      const camTrack = { id: 'c1', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
      const scrTrack = { id: 's1', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn(), onended: null as any };
      const sfuCloseSpy = vi.fn();

      Object.defineProperty(navigator, 'mediaDevices', {
        configurable: true,
        value: {
          getUserMedia: vi.fn((constraints: any) => (
            constraints?.video ? camDeferred.promise : joinDeferred.promise
          )),
          getDisplayMedia: vi.fn(() => scrDeferred.promise),
        },
      });
      (globalThis as any).RTCPeerConnection = class FakeRTCPC {
        iceGatheringState = 'complete';
        signalingState = 'have-local-offer';
        localDescription = { sdp: 'v=0\r\n' };
        ontrack: any = null;
        addTrack = vi.fn();
        addTransceiver = vi.fn();
        createOffer = vi.fn().mockResolvedValue({ type: 'offer', sdp: 'v=0\r\n' });
        setLocalDescription = vi.fn().mockResolvedValue(undefined);
        setRemoteDescription = vi.fn().mockResolvedValue(undefined);
        close = sfuCloseSpy;
      };

      try {
        groupCallMesh.configure({
          sendSignal: async () => undefined,
          fetchIceServers: async () => [],
          tgToUid: (tg) => tg,
          uidToTg: (u) => u,
          joinSfu: () => sfuDeferred.promise,
        });

        // 1. join() aborted by leave() while getUserMedia is in flight
        const joinPromise = groupCallMesh.join('tg_me', {} as any, {} as any, () => undefined);
        await new Promise((r) => setTimeout(r, 5));
        groupCallMesh.leave();
        joinDeferred.resolve({
          getTracks: () => [micTrack],
          getAudioTracks: () => [micTrack],
        } as unknown as MediaStream);
        const joinRes = await joinPromise;
        expect(joinRes).toBeUndefined();
        expect(micTrack.stop).toHaveBeenCalled();
        expect((groupCallMesh as any).localStream).toBeUndefined();

        // 2. tryJoinSfu() aborted by leave() before joinSfu resolves
        groupCallMesh.setActiveCallContext('call_gen_sfu', 'u_me', 'tg_me', 'g_gen_sfu');
        const sfuPromise = groupCallMesh.tryJoinSfu('g_gen_sfu');
        await new Promise((r) => setTimeout(r, 10));
        groupCallMesh.leave();
        sfuDeferred.resolve({ sfu_enabled: true, sdp_answer: 'v=0\r\n' });
        const sfuOk = await sfuPromise;
        expect(sfuOk).toBe(false);
        expect(sfuCloseSpy).toHaveBeenCalled();
        expect(groupCallMesh.isUsingSfu()).toBe(false);

        // 3. toggleStream('video', true) & startSharingScreen() aborted by leave()
        fdbFeatureFlags.applyServerSettings({
          features: { allow_video_call: true, allow_screen_share: true },
        });
        groupCallMesh.setActiveCallContext('call_gen_media', 'u_me', 'tg_me', 'g_gen_media');
        const camPromise = groupCallMesh.toggleStream('video', true);
        const scrPromise = groupCallMesh.startSharingScreen();
        groupCallMesh.leave();
        camDeferred.resolve({
          getTracks: () => [camTrack],
          getVideoTracks: () => [camTrack],
        } as unknown as MediaStream);
        scrDeferred.resolve({
          getTracks: () => [scrTrack],
          getVideoTracks: () => [scrTrack],
        } as unknown as MediaStream);
        expect(await camPromise).toBe(false);
        expect(await scrPromise).toBeUndefined();
        expect(camTrack.stop).toHaveBeenCalled();
        expect(scrTrack.stop).toHaveBeenCalled();
      } finally {
        Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: origMediaDevices });
        (globalThis as any).RTCPeerConnection = origRTCPC;
      }
    });

    it('fixes camera-first mic acquisition, mute speaking-halo clear, double screen-share cleanup, P2P onended, and sfu_renegotiate (WEB-12 / Contract W1-1)', async () => {
      const origMediaDevices = navigator.mediaDevices;
      const origMediaStream = (globalThis as any).MediaStream;
      const origRTCPC = (globalThis as any).RTCPeerConnection;

      const apiUpdates: any[] = [];
      const renegotiateSpy = vi.fn().mockResolvedValue({ sfu_enabled: true, sdp_answer: 'v=0\r\n' });

      class FakeMediaStream {
        public id = `ms_${Math.random().toString(36).slice(2, 8)}`;
        private tracks: any[];
        constructor(tracks: any[] = []) {
          this.tracks = [...tracks];
        }
        getTracks() { return [...this.tracks]; }
        getAudioTracks() { return this.tracks.filter((t) => t.kind === 'audio'); }
        getVideoTracks() { return this.tracks.filter((t) => t.kind === 'video'); }
        addTrack(t: any) { this.tracks.push(t); }
        removeTrack(t: any) { this.tracks = this.tracks.filter((x) => x !== t); }
        getTrackById(id: string) { return this.tracks.find((x) => x.id === id); }
      }

      const camTrack = { id: 'cam_first', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
      const micTrack = { id: 'mic_after_cam', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
      const scrTrack1 = { id: 'scr_first', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn(), onended: null as any };
      const scrTrack2 = { id: 'scr_second', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn(), onended: null as any };
      let displayCalls = 0;

      Object.defineProperty(navigator, 'mediaDevices', {
        configurable: true,
        value: {
          getUserMedia: vi.fn(async (c: any) => (
            c?.video ? new FakeMediaStream([camTrack]) : new FakeMediaStream([micTrack])
          )),
          getDisplayMedia: vi.fn(async () => {
            displayCalls += 1;
            return new FakeMediaStream([displayCalls === 1 ? scrTrack1 : scrTrack2]);
          }),
        },
      });
      (globalThis as any).MediaStream = FakeMediaStream;

      const p2pInstances: any[] = [];
      (globalThis as any).RTCPeerConnection = class FakeP2P {
        iceGatheringState = 'complete';
        signalingState = 'stable';
        ontrack: any = null;
        onicecandidate: any = null;
        addTrack = vi.fn();
        getSenders = vi.fn(() => []);
        createOffer = vi.fn().mockResolvedValue({ type: 'offer', sdp: 'v=0\r\n' });
        createAnswer = vi.fn().mockResolvedValue({ type: 'answer', sdp: 'v=0\r\n' });
        setLocalDescription = vi.fn().mockResolvedValue(undefined);
        setRemoteDescription = vi.fn().mockResolvedValue(undefined);
        close = vi.fn();
        constructor() {
          p2pInstances.push(this);
        }
      };

      try {
        fdbFeatureFlags.applyServerSettings({
          features: { allow_group_call: true, allow_video_call: true, allow_screen_share: true },
        });
        groupCallMesh.configure({
          sendSignal: async () => undefined,
          fetchIceServers: async () => [],
          tgToUid: (tg) => tg.replace(/^tg_/, ''),
          uidToTg: (u) => `tg_${u}`,
          renegotiateSfu: renegotiateSpy,
        });
        (groupCallMesh as any).onApiUpdate = (u: any) => apiUpdates.push(u);
        groupCallMesh.setActiveCallContext('call_w12', 'u_me', 'tg_u_me', 'g_w12');

        // 1. Camera-first on listen-only (localStream=undefined), then unmute audio -> MUST acquire mic!
        expect(await groupCallMesh.toggleStream('video', true)).toBe(true);
        expect((groupCallMesh as any).localStream.getVideoTracks()).toHaveLength(1);
        expect((groupCallMesh as any).localStream.getAudioTracks()).toHaveLength(0);

        expect(await groupCallMesh.toggleStream('audio', true)).toBe(true);
        expect((groupCallMesh as any).localStream.getAudioTracks()).toHaveLength(1);
        expect(micTrack.enabled).toBe(true);

        // 2. Mute while localWasSpeaking=true immediately clears halo (amplitude: 0, isMuted: true)
        (groupCallMesh as any).localWasSpeaking = true;
        apiUpdates.length = 0;
        expect(await groupCallMesh.toggleStream('audio', false)).toBe(false);
        expect((groupCallMesh as any).localWasSpeaking).toBe(false);
        expect(apiUpdates).toEqual(expect.arrayContaining([
          expect.objectContaining({
            '@type': 'updateGroupCallParticipants',
            groupCallId: 'call_w12',
            participants: [expect.objectContaining({ id: 'tg_u_me', isSelf: true, isMuted: true, amplitude: 0 })],
          }),
        ]));

        // 3. Double startSharingScreen() stops first track & clears its onended
        await groupCallMesh.startSharingScreen();
        expect(scrTrack1.onended).toBeTypeOf('function');
        await groupCallMesh.startSharingScreen();
        expect(scrTrack1.stop).toHaveBeenCalled();
        expect(scrTrack1.onended).toBeNull();
        expect(scrTrack2.onended).toBeTypeOf('function');

        // 4. P2P remote track onended cleans up bucket & emits updateGroupCallStreams
        await groupCallMesh.syncParticipants([
          { id: 'tg_u_me' } as any,
          { id: 'tg_u_bob' } as any,
        ]);
        const bobPc = p2pInstances[p2pInstances.length - 1];
        const bobRemoteTrack = { id: 'bob_vid', kind: 'video', readyState: 'live', onended: null as any };
        const bobRemoteStream = new FakeMediaStream([bobRemoteTrack]);
        apiUpdates.length = 0;
        bobPc.ontrack({ track: bobRemoteTrack, streams: [bobRemoteStream] });
        expect(groupCallMesh.getUserStreams('tg_u_bob').video).toBe(bobRemoteStream);
        expect(apiUpdates).toEqual(expect.arrayContaining([
          expect.objectContaining({ '@type': 'updateGroupCallStreams', userId: 'tg_u_bob', hasVideoStream: true }),
        ]));
        apiUpdates.length = 0;
        bobRemoteTrack.onended?.();
        expect(groupCallMesh.getUserStreams('tg_u_bob').video).toBeUndefined();
        expect(apiUpdates).toEqual(expect.arrayContaining([
          expect.objectContaining({ '@type': 'updateGroupCallStreams', userId: 'tg_u_bob', hasVideoStream: false }),
        ]));

        // 5. Incoming WS group_call.signal with signal_type === 'sfu_renegotiate' (NO from_uid!) triggers renegotiateSfu
        (groupCallMesh as any).isSfuMode = true;
        (groupCallMesh as any).sfuPc = {
          iceGatheringState: 'complete',
          signalingState: 'have-local-offer',
          localDescription: { sdp: 'v=0\r\n' },
          getSenders: vi.fn(() => []),
          addTrack: vi.fn(),
          removeTrack: vi.fn(),
          createOffer: vi.fn().mockResolvedValue({ type: 'offer', sdp: 'v=0\r\n' }),
          setLocalDescription: vi.fn().mockResolvedValue(undefined),
          setRemoteDescription: vi.fn().mockResolvedValue(undefined),
          close: vi.fn(),
        };
        renegotiateSpy.mockClear();

        // Mismatched call_id ignored
        await groupCallMesh.handleSignal({
          signal_type: 'sfu_renegotiate',
          call_id: 'call_other',
          group_id: 'g_w12',
        });
        expect(renegotiateSpy).not.toHaveBeenCalled();

        // Matching WS event (no from_uid) triggers renegotiateSfu
        (fdbClient as any).handleWSEvent({
          type: 'group_call.signal',
          payload: {
            signal_type: 'sfu_renegotiate',
            call_id: 'call_w12',
            group_id: 'g_w12',
            peer_id: 'u_me',
            reason: 'new_track_published',
          },
        });
        await new Promise((r) => setTimeout(r, 15));
        expect(renegotiateSpy).toHaveBeenCalledTimes(1);
      } finally {
        Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: origMediaDevices });
        (globalThis as any).MediaStream = origMediaStream;
        (globalThis as any).RTCPeerConnection = origRTCPC;
      }
    });

    it('prevents cross-session stale renegotiateSfu() finally from clearing Call 2 mutex and prevents duplicate live mic tracks on concurrent toggleStream(audio) (Fix 8)', async () => {
      const origMediaDevices = navigator.mediaDevices;
      const origMediaStream = (globalThis as any).MediaStream;

      class FakeMediaStream {
        public id = `ms_${Math.random().toString(36).slice(2, 8)}`;
        private tracks: any[];
        constructor(tracks: any[] = []) {
          this.tracks = [...tracks];
        }
        getTracks() { return [...this.tracks]; }
        getAudioTracks() { return this.tracks.filter((t) => t.kind === 'audio'); }
        getVideoTracks() { return this.tracks.filter((t) => t.kind === 'video'); }
        addTrack(t: any) { this.tracks.push(t); }
        removeTrack(t: any) { this.tracks = this.tracks.filter((x) => x !== t); }
      }

      const defCall1 = makeDeferred<any>();
      const defCall2A = makeDeferred<any>();
      const defCall2B = makeDeferred<any>();
      let inFlightCall2 = 0;
      let observedMaxInFlightCall2 = 0;
      let call2Invocations = 0;

      const makeFakeSfuPc = () => ({
        iceGatheringState: 'complete',
        signalingState: 'have-local-offer',
        localDescription: { sdp: 'v=0\r\n' },
        getSenders: vi.fn(() => []),
        addTrack: vi.fn(),
        removeTrack: vi.fn(),
        createOffer: vi.fn().mockResolvedValue({ type: 'offer', sdp: 'v=0\r\n' }),
        setLocalDescription: vi.fn().mockResolvedValue(undefined),
        setRemoteDescription: vi.fn().mockResolvedValue(undefined),
        close: vi.fn(),
      } as unknown as RTCPeerConnection);

      const mic1Deferred = makeDeferred<MediaStream>();
      const mic2Deferred = makeDeferred<MediaStream>();
      const mic1Track = { id: 'r5b_mic1', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
      const mic2Track = { id: 'r5b_mic2', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
      const camTrack = { id: 'r5b_cam', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
      let audioGumCount = 0;

      Object.defineProperty(navigator, 'mediaDevices', {
        configurable: true,
        value: {
          getUserMedia: vi.fn((c: any) => {
            if (c?.video) return Promise.resolve(new FakeMediaStream([camTrack]));
            audioGumCount += 1;
            return audioGumCount === 1 ? mic1Deferred.promise : mic2Deferred.promise;
          }),
        },
      });
      (globalThis as any).MediaStream = FakeMediaStream;

      try {
        groupCallMesh.configure({
          sendSignal: async () => undefined,
          fetchIceServers: async () => [],
          tgToUid: (tg) => tg,
          uidToTg: (u) => u,
          renegotiateSfu: async (_gid, _sdp, callId) => {
            if (callId === 'call_session_1') {
              return defCall1.promise;
            }
            call2Invocations += 1;
            inFlightCall2 += 1;
            observedMaxInFlightCall2 = Math.max(observedMaxInFlightCall2, inFlightCall2);
            try {
              return call2Invocations === 1 ? await defCall2A.promise : await defCall2B.promise;
            } finally {
              inFlightCall2 -= 1;
            }
          },
        });

        // 1. Cross-session stale renegotiateSfu() must NOT clobber Call 2's mutex/pending flag
        groupCallMesh.setActiveCallContext('call_session_1', 'u_me', 'tg_me', 'g_s1');
        (groupCallMesh as any).isSfuMode = true;
        (groupCallMesh as any).sfuPc = makeFakeSfuPc();
        const pCall1 = groupCallMesh.renegotiateSfu();
        await new Promise((r) => setTimeout(r, 10));

        groupCallMesh.leave();
        groupCallMesh.setActiveCallContext('call_session_2', 'u_me', 'tg_me', 'g_s2');
        (groupCallMesh as any).isSfuMode = true;
        (groupCallMesh as any).sfuPc = makeFakeSfuPc();

        const pCall2 = groupCallMesh.renegotiateSfu();
        await new Promise((r) => setTimeout(r, 10));
        // Second trigger coalesces into pendingSfuRenegotiate
        void groupCallMesh.renegotiateSfu();
        expect((groupCallMesh as any).isRenegotiatingSfu).toBe(true);
        expect((groupCallMesh as any).pendingSfuRenegotiate).toBe(true);

        // Stale Call 1 finishes now — MUST NOT touch Call 2's mutex or pending flag!
        defCall1.resolve({ sfu_enabled: true, sdp_answer: 'v=0\r\n' });
        await pCall1;

        expect((groupCallMesh as any).isRenegotiatingSfu).toBe(true);
        expect((groupCallMesh as any).pendingSfuRenegotiate).toBe(true);

        // Third trigger during active Call 2 still serializes (no concurrent offer!)
        void groupCallMesh.renegotiateSfu();
        await new Promise((r) => setTimeout(r, 10));
        expect(observedMaxInFlightCall2).toBe(1);

        // Finish Call 2A -> queued Call 2B runs sequentially -> finish Call 2B
        defCall2A.resolve({ sfu_enabled: true, sdp_answer: 'v=0\r\n' });
        await pCall2;
        await new Promise((r) => setTimeout(r, 15));
        expect(observedMaxInFlightCall2).toBe(1);
        expect(call2Invocations).toBe(2);

        defCall2B.resolve({ sfu_enabled: true, sdp_answer: 'v=0\r\n' });
        await new Promise((r) => setTimeout(r, 15));
        expect((groupCallMesh as any).isRenegotiatingSfu).toBe(false);
        expect((groupCallMesh as any).pendingSfuRenegotiate).toBe(false);

        // 2. Concurrent double toggleStream('audio', true) leaves exactly 1 live audio track (prior track stopped)
        groupCallMesh.leave();
        fdbFeatureFlags.applyServerSettings({ features: { allow_video_call: true } });
        groupCallMesh.setActiveCallContext('call_mic_dedup', 'u_me', 'tg_me', 'g_mic_dedup');
        expect(await groupCallMesh.toggleStream('video', true)).toBe(true);

        const pMic1 = groupCallMesh.toggleStream('audio', true);
        void groupCallMesh.toggleStream('audio', false);
        const pMic2 = groupCallMesh.toggleStream('audio', true);

        mic1Deferred.resolve(new FakeMediaStream([mic1Track]) as unknown as MediaStream);
        await pMic1;
        mic2Deferred.resolve(new FakeMediaStream([mic2Track]) as unknown as MediaStream);
        await pMic2;

        const audioTracks = (groupCallMesh as any).localStream.getAudioTracks();
        expect(audioTracks).toHaveLength(1);
        expect(audioTracks[0].id).toBe('r5b_mic2');
        expect(mic1Track.stop).toHaveBeenCalled();
        expect((groupCallMesh as any).localStream.getVideoTracks()).toHaveLength(1);
      } finally {
        groupCallMesh.leave();
        Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: origMediaDevices });
        (globalThis as any).MediaStream = origMediaStream;
      }
    });

    it('guards concurrent toggleStream(audio|video) with per-stream audioReqGen/videoReqGen against stale rejection hot-mic/hot-camera desync (Iter-3 Fix D)', async () => {
      const origMediaDevices = navigator.mediaDevices;
      const origMediaStream = (globalThis as any).MediaStream;

      class FakeMediaStream {
        public id = `ms_${Math.random().toString(36).slice(2, 8)}`;
        private tracks: any[];
        constructor(tracks: any[] = []) {
          this.tracks = [...tracks];
        }
        getTracks() { return [...this.tracks]; }
        getAudioTracks() { return this.tracks.filter((t) => t.kind === 'audio'); }
        getVideoTracks() { return this.tracks.filter((t) => t.kind === 'video'); }
        addTrack(t: any) { this.tracks.push(t); }
        removeTrack(t: any) { this.tracks = this.tracks.filter((x) => x !== t); }
      }

      const audDef1 = makeDeferred<MediaStream>();
      const audDef2 = makeDeferred<MediaStream>();
      const audDef3 = makeDeferred<MediaStream>();
      const audDef4 = makeDeferred<MediaStream>();
      const vidDef1 = makeDeferred<MediaStream>();
      const vidDef2 = makeDeferred<MediaStream>();
      const vidDef3 = makeDeferred<MediaStream>();
      const vidDef4 = makeDeferred<MediaStream>();
      let audIdx = 0;
      let vidIdx = 0;

      Object.defineProperty(navigator, 'mediaDevices', {
        configurable: true,
        value: {
          getUserMedia: vi.fn((c: any) => {
            if (c?.video) {
              vidIdx += 1;
              return [vidDef1, vidDef2, vidDef3, vidDef4][vidIdx - 1].promise;
            }
            audIdx += 1;
            return [audDef1, audDef2, audDef3, audDef4][audIdx - 1].promise;
          }),
        },
      });
      (globalThis as any).MediaStream = FakeMediaStream;

      try {
        fdbFeatureFlags.applyServerSettings({ features: { allow_group_call: true, allow_video_call: true } });
        groupCallMesh.configure({
          sendSignal: async () => undefined,
          fetchIceServers: async () => [],
          tgToUid: (tg) => tg,
          uidToTg: (u) => u,
        });

        // 1. Audio stale rejection: def1 -> off -> def2 resolves (mic2 live), then stale def1 rejects -> MUST keep isAudioEnabled=true & mic2 live!
        groupCallMesh.setActiveCallContext('call_reqgen_aud_rej', 'u_me', 'tg_me', 'g_rg_1');
        const mic2 = { id: 'rg_mic2', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
        const pAud1 = groupCallMesh.toggleStream('audio', true);
        void groupCallMesh.toggleStream('audio', false);
        const pAud2 = groupCallMesh.toggleStream('audio', true);

        audDef2.resolve(new FakeMediaStream([mic2]) as unknown as MediaStream);
        expect(await pAud2).toBe(true);
        audDef1.reject(new DOMException('Aborted', 'AbortError'));
        await pAud1;

        expect(groupCallMesh.isStreamEnabled('audio')).toBe(true);
        const audTracksRej = (groupCallMesh as any).localStream.getAudioTracks();
        expect(audTracksRej).toHaveLength(1);
        expect(audTracksRej[0].id).toBe('rg_mic2');
        expect(audTracksRej[0].enabled).toBe(true);

        // 2. Audio stale late resolution after newer resolution: stale mic3 is stopped without displacing live mic4
        groupCallMesh.leave();
        groupCallMesh.setActiveCallContext('call_reqgen_aud_res', 'u_me', 'tg_me', 'g_rg_2');
        const mic3 = { id: 'rg_mic3', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
        const mic4 = { id: 'rg_mic4', kind: 'audio', enabled: true, readyState: 'live', stop: vi.fn() };
        const pAud3 = groupCallMesh.toggleStream('audio', true);
        void groupCallMesh.toggleStream('audio', false);
        const pAud4 = groupCallMesh.toggleStream('audio', true);

        audDef4.resolve(new FakeMediaStream([mic4]) as unknown as MediaStream);
        expect(await pAud4).toBe(true);
        audDef3.resolve(new FakeMediaStream([mic3]) as unknown as MediaStream);
        await pAud3;

        expect(mic3.stop).toHaveBeenCalled();
        expect(mic4.stop).not.toHaveBeenCalled();
        expect(groupCallMesh.isStreamEnabled('audio')).toBe(true);
        expect((groupCallMesh as any).localStream.getAudioTracks().map((t: any) => t.id)).toEqual(['rg_mic4']);

        // 3. Video stale rejection: cam1 -> off -> cam2 resolves (cam2 live), then stale cam1 rejects -> MUST keep isVideoEnabled=true & cam2 live!
        groupCallMesh.leave();
        groupCallMesh.setActiveCallContext('call_reqgen_vid_rej', 'u_me', 'tg_me', 'g_rg_3');
        const cam2 = { id: 'rg_cam2', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
        const pVid1 = groupCallMesh.toggleStream('video', true);
        void groupCallMesh.toggleStream('video', false);
        const pVid2 = groupCallMesh.toggleStream('video', true);

        vidDef2.resolve(new FakeMediaStream([cam2]) as unknown as MediaStream);
        expect(await pVid2).toBe(true);
        vidDef1.reject(new DOMException('NotReadable', 'NotReadableError'));
        await pVid1;

        expect(groupCallMesh.isStreamEnabled('video')).toBe(true);
        const vidTracksRej = (groupCallMesh as any).localStream.getVideoTracks();
        expect(vidTracksRej).toHaveLength(1);
        expect(vidTracksRej[0].id).toBe('rg_cam2');

        // 4. Video stale late resolution after newer resolution: stale cam3 stopped without flipping isVideoEnabled=false or displacing cam4
        groupCallMesh.leave();
        groupCallMesh.setActiveCallContext('call_reqgen_vid_res', 'u_me', 'tg_me', 'g_rg_4');
        const cam3 = { id: 'rg_cam3', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
        const cam4 = { id: 'rg_cam4', kind: 'video', enabled: true, readyState: 'live', stop: vi.fn() };
        const pVid3 = groupCallMesh.toggleStream('video', true);
        void groupCallMesh.toggleStream('video', false);
        const pVid4 = groupCallMesh.toggleStream('video', true);

        vidDef4.resolve(new FakeMediaStream([cam4]) as unknown as MediaStream);
        expect(await pVid4).toBe(true);
        vidDef3.resolve(new FakeMediaStream([cam3]) as unknown as MediaStream);
        await pVid3;

        expect(cam3.stop).toHaveBeenCalled();
        expect(cam4.stop).not.toHaveBeenCalled();
        expect(groupCallMesh.isStreamEnabled('video')).toBe(true);
        expect((groupCallMesh as any).localStream.getVideoTracks().map((t: any) => t.id)).toEqual(['rg_cam4']);
      } finally {
        groupCallMesh.leave();
        Object.defineProperty(navigator, 'mediaDevices', { configurable: true, value: origMediaDevices });
        (globalThis as any).MediaStream = origMediaStream;
      }
    });
  });

  describe('WEB-13: allow_chat_themes Complete Gate', () => {
    it('hides background settings screens & search availability and blocks uploadWallpaper/fetchWallpapers when disabled', async () => {
      const mockGlobal = {
        auth: { rememberMe: false },
        passcode: { hasPasscode: false },
        settings: { byKey: {}, privacy: {}, passkeys: [] },
        activeSessions: { orderedHashes: [] },
        activeWebSessions: { orderedHashes: [] },
        appConfig: {},
        chatFolders: { byId: {} },
        stickers: { added: {} },
        customEmojis: { added: {} },
        config: {},
      } as any;

      fdbFeatureFlags.applyServerSettings({ features: { allow_chat_themes: false } });
      expect(selectAvailableSettingsScreen(mockGlobal, SettingsScreens.GeneralChatBackground)).toBeUndefined();
      expect(selectAvailableSettingsScreen(mockGlobal, SettingsScreens.GeneralChatBackgroundColor)).toBeUndefined();
      expect(selectSettingsSearchFlags(mockGlobal).isChatBackgroundAvailable).toBe(false);

      const uploadSpy = vi.spyOn(fdbClient, 'uploadFile');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch');
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);

      const upRes = await dispatchFdbMethod('uploadWallpaper', [new Blob(['img'], { type: 'image/jpeg' })]);
      expect(upRes).toBeUndefined();
      expect(uploadSpy).not.toHaveBeenCalled();
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({ '@type': 'error' }));

      const wpRes = await dispatchFdbMethod('fetchWallpapers', [{}]);
      expect(wpRes).toEqual({ wallpapers: [] });
      expect(apiSpy).not.toHaveBeenCalled();

      // Re-enabled
      fdbFeatureFlags.applyServerSettings({ features: { allow_chat_themes: true } });
      expect(selectAvailableSettingsScreen(mockGlobal, SettingsScreens.GeneralChatBackground))
        .toBe(SettingsScreens.GeneralChatBackground);
      expect(selectSettingsSearchFlags(mockGlobal).isChatBackgroundAvailable).toBe(true);

      // Fix 7 + Iter-3 Fix A (WEB-13): SettingsGeneralBackgroundColor gates all 3 DOM/canvas effects on isActive,
      // re-measures & force-updates handle positions on re-entry, guards drawColor/drawHue against 0x0 IndexSizeError
      // BEFORE mutating canvas or calling createImageData, and keeps save effect deps strictly [color, setThemeSettings]
      const bgColorSrc = readSource('components/left/settings/SettingsGeneralBackgroundColor.tsx');
      expect(bgColorSrc).toContain("import useForceUpdate from '../../../hooks/useForceUpdate';");
      expect(bgColorSrc).toContain('const allowChatThemesRef = useRef(allowChatThemes);');
      expect(bgColorSrc).toContain('const forceUpdate = useForceUpdate();');
      expect(bgColorSrc.indexOf('const forceUpdate = useForceUpdate();'))
        .toBeLessThan(bgColorSrc.indexOf('if (!allowChatThemes) {'));

      // Effect 1: drag capture + updateRects gated on isActive
      expect(bgColorSrc).toContain('if (!allowChatThemes || !isActive || !colorPickerRef.current || !huePickerRef.current) {');
      expect(bgColorSrc).toContain('const unbindColor = captureEvents(colorPickerRef.current!,');
      expect(bgColorSrc).toContain('const unbindHue = captureEvents(huePickerRef.current!,');
      expect(bgColorSrc).toContain('unbindColor?.();');
      expect(bgColorSrc).toContain('unbindHue?.();');
      expect(bgColorSrc).toContain('}, [allowChatThemes, isActive, markIsDragging, unmarkIsDragging]);');

      // Effect 2: save effect MUST stay strictly [color, setThemeSettings] reading allowChatThemesRef.current
      expect(bgColorSrc).toContain('if (!isFirstRunRef.current && allowChatThemesRef.current) {');
      expect(bgColorSrc).toContain('}, [color, setThemeSettings]);');

      // Effect 3 (drawColor) & Effect 4 (drawHue): gated on isActive with isActive in deps
      expect(bgColorSrc).toContain('if (!allowChatThemes || !isActive || !colorPickerRef.current) return;');
      expect(bgColorSrc).toContain('}, [allowChatThemes, isActive, hue]);');
      expect(bgColorSrc).toContain('if (!allowChatThemes || !isActive || !huePickerRef.current) return;');
      expect(bgColorSrc).toContain('}, [allowChatThemes, isActive]);');

      // drawColor zero-dimension guard MUST precede canvas.width / colorCtxRef mutation & createImageData
      const drawColorIdx = bgColorSrc.indexOf('function drawColor(');
      const drawHueIdx = bgColorSrc.indexOf('function drawHue(');
      expect(drawColorIdx).toBeGreaterThan(-1);
      expect(drawHueIdx).toBeGreaterThan(drawColorIdx);
      const drawColorBody = bgColorSrc.slice(drawColorIdx, drawHueIdx);
      expect(drawColorBody).toContain('!rectsRef.current.colorRect.width');
      expect(drawColorBody).toContain('!rectsRef.current.colorRect.height');
      const dcGuardIdx = drawColorBody.indexOf('if (width <= 0 || height <= 0)');
      const dcMutateIdx = drawColorBody.indexOf('canvas.width = width;');
      const dcCreateIdx = drawColorBody.indexOf('createImageData(width, height)');
      expect(dcGuardIdx).toBeGreaterThan(-1);
      expect(dcGuardIdx).toBeLessThan(dcMutateIdx);
      expect(dcMutateIdx).toBeLessThan(dcCreateIdx);

      // drawHue zero-dimension guard MUST precede canvas.width mutation & createImageData
      const drawHueBody = bgColorSrc.slice(drawHueIdx);
      const dhGuardIdx = drawHueBody.indexOf('if (width <= 0) return;');
      const dhMutateIdx = drawHueBody.indexOf('canvas.width = width;');
      const dhCreateIdx = drawHueBody.indexOf('createImageData(width, height)');
      expect(dhGuardIdx).toBeGreaterThan(-1);
      expect(dhGuardIdx).toBeLessThan(dhMutateIdx);
      expect(dhMutateIdx).toBeLessThan(dhCreateIdx);
    });
  });

  describe('WEB-14: editMessage shouldSendAsFile & allow_view_group_members', () => {
    it('blocks shouldSendAsFile image/original-image/video bypasses in editMessage and enforces allow_view_group_members in mapper + live WS', async () => {
      const chatId = goGroupIdToTgId('g_r28_edit');
      const msgNum = goMsgIdToTgNum(chatId, 'm_r28_edit_1', undefined, 901);
      const uploadSpy = vi.spyOn(fdbClient, 'uploadFile');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch');
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);

      const origFetch = globalThis.fetch;
      globalThis.fetch = vi.fn().mockImplementation(
        () => Promise.resolve(new Response('raw-media-bytes', { headers: { 'content-type': 'application/octet-stream' } })),
      ) as any;

      try {
        // 1. shouldSendAsFile + image/jpeg blocked when allow_send_original_image=false
        fdbFeatureFlags.applyServerSettings({
          features: { allow_send_image: true, allow_send_original_image: false, allow_send_file: true },
        });
        await dispatchFdbMethod('editMessage', [{
          chat: { id: chatId },
          message: { id: msgNum, chatId, content: { text: { text: 'old' } } },
          text: 'orig img bypass',
          attachment: {
            blobUrl: 'blob:http://localhost/orig-img',
            filename: 'raw.jpg',
            mimeType: 'image/jpeg',
            shouldSendAsFile: true,
          },
        }]);
        expect(uploadSpy).not.toHaveBeenCalled();
        expect(apiSpy).not.toHaveBeenCalled();
        expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
          '@type': 'error',
          error: expect.objectContaining({ message: expect.stringContaining('原图') }),
        }));

        // 2. shouldSendAsFile + image/jpeg blocked when allow_send_image=false
        emitSpy.mockClear();
        fdbFeatureFlags.applyServerSettings({
          features: { allow_send_image: false, allow_send_original_image: true, allow_send_file: true },
        });
        await dispatchFdbMethod('editMessage', [{
          chat: { id: chatId },
          message: { id: msgNum, chatId, content: { text: { text: 'old' } } },
          text: 'img bypass',
          attachment: {
            blobUrl: 'blob:http://localhost/img',
            filename: 'pic.png',
            mimeType: 'image/png',
            shouldSendAsFile: true,
          },
        }]);
        expect(uploadSpy).not.toHaveBeenCalled();
        expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
          '@type': 'error',
          error: expect.objectContaining({ message: expect.stringContaining('图片') }),
        }));

        // 3. shouldSendAsFile + video/mp4 blocked when allow_send_video=false
        emitSpy.mockClear();
        fdbFeatureFlags.applyServerSettings({
          features: { allow_send_video: false, allow_send_file: true },
        });
        await dispatchFdbMethod('editMessage', [{
          chat: { id: chatId },
          message: { id: msgNum, chatId, content: { text: { text: 'old' } } },
          text: 'vid bypass',
          attachment: {
            blobUrl: 'blob:http://localhost/vid',
            filename: 'clip.mp4',
            mimeType: 'video/mp4',
            shouldSendAsFile: true,
          },
        }]);
        expect(uploadSpy).not.toHaveBeenCalled();
        expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
          '@type': 'error',
          error: expect.objectContaining({ message: expect.stringContaining('视频') }),
        }));
      } finally {
        globalThis.fetch = origFetch;
      }

      // 4. mapGoGroupToApiChat & WS config.updated enforce allow_view_group_members=false
      fdbFeatureFlags.applyServerSettings({ features: { allow_view_group_members: false } });
      const goGroup = {
        group_id: 'g_r28_mem',
        name: 'Team',
        owner_uid: 'u_owner',
        member_uids: ['u_owner', 'u_me', 'u_bob'],
      };
      const mapped = mapGoGroupToApiChat(goGroup, 'u_me');
      expect(mapped.fullInfo.members).toBeUndefined();
      expect(mapped.fullInfo.canViewMembers).toBe(false);
      expect(mapped.fullInfo.areParticipantsHidden).toBe(true);

      fdbClient.groupsById.set('g_r28_mem', goGroup);
      const enqueueSpy = vi.spyOn(fdbClient as any, 'enqueueEmit').mockImplementation(() => undefined);
      (fdbClient as any).handleWSEvent({
        type: 'config.updated',
        payload: { features: { allow_view_group_members: false } },
      });
      expect(enqueueSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateChatFullInfo',
        id: goGroupIdToTgId('g_r28_mem'),
        fullInfo: {
          members: undefined,
          adminMembersById: undefined,
          canViewMembers: false,
          areParticipantsHidden: true,
        },
      }));
    });
  });

  describe('WEB-15: allow_video_notes Decoupling & AttachMenu / Composer Permissions (Contract W1-4)', () => {
    it('decouples round video notes from allow_send_video and uploads with kind=video_note', async () => {
      const chatId = goGroupIdToTgId('g_r28_vn');
      const uploadSpy = vi.spyOn(fdbClient, 'uploadFile').mockResolvedValue({
        file_id: 'f_vn_1',
        url: '/api/v1/media/f_vn_1/orig',
        file_name: 'video_note.mp4',
        mime_type: 'video/mp4',
        size_bytes: 12345,
        width: 400,
        height: 400,
      });
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({
        message: {
          message_id: 'm_vn_1',
          tg_msg_id: 951,
          channel_id: 'g_r28_vn',
          channel_type: 2,
          from_uid: 'u_me',
          msg_type: 9,
          payload_json: JSON.stringify({
            type: 9,
            is_round: true,
            msg_type: 'video_note',
            kind: 'video_note',
            file_id: 'f_vn_1',
            url: '/api/v1/media/f_vn_1/orig',
          }),
        },
      });
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);

      const origFetch = globalThis.fetch;
      globalThis.fetch = vi.fn().mockImplementation(
        () => Promise.resolve(new Response('fake-mp4-bytes', { headers: { 'content-type': 'video/mp4' } })),
      ) as any;

      try {
        // 1. allow_video_notes=true, allow_send_video=false, allow_send_file=false -> round video SUCCEEDS with kind='video_note'
        fdbFeatureFlags.applyServerSettings({
          features: { allow_video_notes: true, allow_send_video: false, allow_send_file: false },
        });
        await dispatchFdbMethod('sendMessage', [{
          chat: { id: chatId },
          attachment: {
            blobUrl: 'blob:http://localhost/round-1',
            filename: 'video_note.mp4',
            mimeType: 'video/mp4',
            isRoundVideo: true,
            quick: { width: 400, height: 400, duration: 3 },
          },
        }]);
        expect(uploadSpy).toHaveBeenCalledWith(
          expect.anything(),
          'video_note.mp4',
          'video_note',
          expect.any(Number),
          expect.anything(),
          expect.any(Function),
          undefined,
        );
        const sentBody = JSON.parse(String((apiSpy.mock.calls[0]?.[1] as any)?.body || '{}'));
        expect(sentBody.payload).toMatchObject({
          type: 9,
          is_round: true,
          msg_type: 'video_note',
          kind: 'video_note',
        });

        // 2. allow_video_notes=false, allow_send_video=true -> round video BLOCKED
        const diagSpy = vi.spyOn(fdbClient, 'recordDiagnosticError');
        uploadSpy.mockClear();
        apiSpy.mockClear();
        emitSpy.mockClear();
        fdbFeatureFlags.applyServerSettings({
          features: { allow_video_notes: false, allow_send_video: true },
        });
        await dispatchFdbMethod('sendMessage', [{
          chat: { id: chatId },
          attachment: {
            blobUrl: 'blob:http://localhost/round-2',
            filename: 'video_note.mp4',
            mimeType: 'video/mp4',
            isRoundVideo: true,
          },
        }]);
        expect(uploadSpy).not.toHaveBeenCalled();
        expect(apiSpy).not.toHaveBeenCalled();
        expect(diagSpy).toHaveBeenCalledWith('sendMessage', '管理员已禁止发送圆形视频消息');
        expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
          '@type': 'updateMessageSendFailed',
        }));

        // 3. Regular video when allow_video_notes=true, allow_send_video=false -> BLOCKED
        uploadSpy.mockClear();
        apiSpy.mockClear();
        emitSpy.mockClear();
        diagSpy.mockClear();
        fdbFeatureFlags.applyServerSettings({
          features: { allow_video_notes: true, allow_send_video: false },
        });
        await dispatchFdbMethod('sendMessage', [{
          chat: { id: chatId },
          attachment: {
            blobUrl: 'blob:http://localhost/reg-vid',
            filename: 'movie.mp4',
            mimeType: 'video/mp4',
            isRoundVideo: false,
          },
        }]);
        expect(uploadSpy).not.toHaveBeenCalled();
        expect(apiSpy).not.toHaveBeenCalled();
        expect(diagSpy).toHaveBeenCalledWith('sendMessage', '管理员已禁止发送视频');
        expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
          '@type': 'updateMessageSendFailed',
        }));
      } finally {
        globalThis.fetch = origFetch;
      }

      // Verify Composer & AttachMenu wiring
      const composerSrc = readSource('components/common/Composer.tsx');
      expect(composerSrc).toContain('canSendAudios: base.canSendAudios && allowFiles');
      expect(composerSrc).toContain('canSendRoundVideos: base.canSendRoundVideos && allowVideoNotes');
      expect(composerSrc).toContain('allowLocationShare || allowContactShare');

      const attachSrc = readSource('components/middle/composer/AttachMenu.tsx');
      expect(attachSrc).toContain("const effectiveAudios = canSendAudios && isAllowed('allow_send_file');");
    });
  });

  describe('WEB-16: Live Mini-Apps Revocation & View-Once read-contents Burn (Contract W1-2)', () => {
    it('emits updateAttachMenuBots when allow_mini_apps flips and enforces live BrowserModal auto-close', () => {
      fdbFeatureFlags.applyServerSettings({ features: { allow_mini_apps: true } });
      const enqueueSpy = vi.spyOn(fdbClient as any, 'enqueueEmit').mockImplementation(() => undefined);
      (fdbClient as any).handleWSEvent({
        type: 'config.updated',
        payload: { features: { allow_mini_apps: false } },
      });
      expect(enqueueSpy).toHaveBeenCalledWith({ '@type': 'updateAttachMenuBots' });

      const browserModalSrc = readSource('components/modals/browser/BrowserModal.tsx');
      expect(browserModalSrc).toContain("fdbFlags.isAllowed('allow_mini_apps')");
      expect(browserModalSrc).toContain('skipClosingConfirmation: true');
      expect(readSource('global/actions/ui/bots.ts')).toContain("allow_mini_apps");
      expect(readSource('global/actions/api/bots.ts')).toContain("allow_mini_apps");
    });

    it('maps unread/burned view-once media, calls POST /read-contents on markMessagesRead, handles WS message.contents_read, and expires photo/video in reducer without mutating batch payload', async () => {
      const dmChatId = goUserIdToTgId('u_bob');
      directStreamUrlRegistry.clear();

      // 1. Incoming unread view-once photo -> isMediaUnread: true, ttlSeconds: 10, NO directStreamUrl
      const ttlPhoto = mapGoAuditMessageToApiMessage({
        message_id: 'm_ttl_photo_1',
        tg_msg_id: 1001,
        channel_id: 'u_me',
        channel_type: 1,
        from_uid: 'u_bob',
        msg_type: 2,
        payload_json: JSON.stringify({
          type: 2,
          file_id: 'f_ttl_p1',
          url: '/api/v1/media/f_ttl_p1/orig',
          media_ttl: 10,
        }),
      }, dmChatId, 'u_me');
      expect(ttlPhoto.content.photo).toBeDefined();
      expect(ttlPhoto.content.ttlSeconds).toBe(10);
      expect(ttlPhoto.isMediaUnread).toBe(true);
      expect(directStreamUrlRegistry.has(`photo${ttlPhoto.content.photo!.id}`)).toBe(false);

      // 2. Already burned view-once photo (ttl_read: true) -> ActionExpiredPhoto
      const burnedPhoto = mapGoAuditMessageToApiMessage({
        message_id: 'm_ttl_photo_2',
        tg_msg_id: 1002,
        channel_id: 'u_me',
        channel_type: 1,
        from_uid: 'u_bob',
        msg_type: 2,
        payload_json: JSON.stringify({
          type: 2,
          ttl_seconds: 10,
          ttl_read: true,
        }),
      }, dmChatId, 'u_me');
      expect(burnedPhoto.content.photo).toBeUndefined();
      expect(burnedPhoto.content.action).toEqual({
        mediaType: 'action',
        type: 'expired',
        isPhoto: true,
      });

      // 3. markMessagesRead calls POST /api/v1/messages/{id}/read-contents for incoming TTL, skips outgoing TTL
      const outgoingTtlPhoto = mapGoAuditMessageToApiMessage({
        message_id: 'm_ttl_own_1',
        tg_msg_id: 1003,
        channel_id: 'u_bob',
        channel_type: 1,
        from_uid: 'u_me',
        msg_type: 2,
        payload_json: JSON.stringify({
          type: 2,
          file_id: 'f_ttl_own',
          url: '/api/v1/media/f_ttl_own/orig',
          ttl_seconds: 5,
        }),
      }, dmChatId, 'u_me');
      expect(outgoingTtlPhoto.isMediaUnread).toBeUndefined();

      fdbClient.messagesByChatTgId.set(dmChatId, new Map([
        [ttlPhoto.id, ttlPhoto],
        [outgoingTtlPhoto.id, outgoingTtlPhoto],
      ]));

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true, burned: true });
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);

      await dispatchFdbMethod('markMessagesRead', [{
        chat: { id: dmChatId },
        messageIds: [ttlPhoto.id, outgoingTtlPhoto.id],
      }]);
      expect(apiSpy).toHaveBeenCalledTimes(1);
      expect(apiSpy).toHaveBeenCalledWith(
        '/api/v1/messages/m_ttl_photo_1/read-contents',
        { method: 'POST' },
      );
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateChannelMessages',
        channelId: dmChatId,
        ids: [ttlPhoto.id],
        messageUpdate: { hasUnreadMention: false, isMediaUnread: false },
      }));
      expect(fdbClient.messagesByChatTgId.get(dmChatId)?.get(ttlPhoto.id)?.content.action).toEqual({
        mediaType: 'action',
        type: 'expired',
        isPhoto: true,
      });
      // Outgoing TTL untouched
      expect(fdbClient.messagesByChatTgId.get(dmChatId)?.get(outgoingTtlPhoto.id)?.content.photo).toBeDefined();

      // 4. WS message.contents_read updates DM via cache fallback & expires regular TTL video
      const ttlVideo = mapGoAuditMessageToApiMessage({
        message_id: 'm_ttl_vid_1',
        tg_msg_id: 1004,
        channel_id: 'u_bob',
        channel_type: 1,
        from_uid: 'u_me',
        msg_type: 9,
        payload_json: JSON.stringify({
          type: 9,
          file_id: 'f_ttl_v1',
          url: '/api/v1/media/f_ttl_v1/orig',
          ttl_seconds: 15,
        }),
      }, dmChatId, 'u_me');
      fdbClient.messagesByChatTgId.get(dmChatId)?.set(ttlVideo.id, ttlVideo);

      emitSpy.mockClear();
      (fdbClient as any).handleWSEvent({
        type: 'message.contents_read',
        channel_id: 'u_bob',
        channel_type: 1,
        payload: {
          message_id: 'm_ttl_vid_1',
          tg_msg_id: 1004,
          reader_uid: 'u_bob',
          burned: true,
        },
      });
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateChannelMessages',
        channelId: dmChatId,
        ids: [1004],
        messageUpdate: { hasUnreadMention: false, isMediaUnread: false },
      }));
      expect(fdbClient.messagesByChatTgId.get(dmChatId)?.get(1004)?.content.action).toEqual({
        mediaType: 'action',
        type: 'expired',
        isVideo: true,
      });

      // 5. Reducer updateChatMessage expires photo & video WITHOUT mutating shared messageUpdate across batch IDs
      const normalMsg: ApiMessage = {
        id: 2002,
        chatId: dmChatId,
        date: 1700000001,
        isOutgoing: false,
        content: { text: { text: 'normal text stays intact' } },
      };
      const baseGlobal = {
        messages: {
          byChatId: {
            [dmChatId]: {
              byId: {
                [ttlPhoto.id]: ttlPhoto,
                [ttlVideo.id]: ttlVideo,
                [normalMsg.id]: normalMsg,
              },
            },
          },
        },
      } as any;

      const sharedUpdate: Partial<ApiMessage> = { isMediaUnread: false, hasUnreadMention: false };
      let nextGlobal = updateChatMessage(baseGlobal, dmChatId, ttlPhoto.id, sharedUpdate);
      expect(sharedUpdate.content).toBeUndefined(); // MUST NOT be mutated!
      nextGlobal = updateChatMessage(nextGlobal, dmChatId, ttlVideo.id, sharedUpdate);
      nextGlobal = updateChatMessage(nextGlobal, dmChatId, normalMsg.id, sharedUpdate);

      expect(nextGlobal.messages.byChatId[dmChatId].byId[ttlPhoto.id].content.action).toEqual({
        mediaType: 'action',
        type: 'expired',
        isPhoto: true,
      });
      expect(nextGlobal.messages.byChatId[dmChatId].byId[ttlVideo.id].content.action).toEqual({
        mediaType: 'action',
        type: 'expired',
        isVideo: true,
      });
      // Normal message was NOT corrupted by the shared messageUpdate object!
      expect(nextGlobal.messages.byChatId[dmChatId].byId[normalMsg.id].content.text?.text)
        .toBe('normal text stays intact');

      // Fix 1 (WEB-16): MediaViewer waits for hasFullMedia (full in-memory blob, not poster/thumb bestImageData) before auto-burn
      const useMediaPropsSrc = readSource('components/mediaViewer/hooks/useMediaProps.ts');
      expect(useMediaPropsSrc).toContain('const hasFullMedia = Boolean(localBlobUrl || fullMediaBlobUrl);');
      expect(useMediaPropsSrc).toContain('forceBlobUrl ? ApiMediaFormat.BlobUrl : getMediaFormat(media, \'full\')');
      expect(useMediaPropsSrc).toMatch(/return\s*\{[\s\S]*hasFullMedia,/);

      const mediaViewerSrc = readSource('components/mediaViewer/MediaViewer.tsx');
      expect(mediaViewerSrc).toContain('forceBlobUrl: isOneTimeMedia');
      expect(mediaViewerSrc).toContain('|| !hasFullMedia');
      expect(mediaViewerSrc).not.toContain('!(bestData || bestImageData)');
      expect(mediaViewerSrc).toContain('if (activeTtlSnapshot?.message)');

      const mediaViewerContentSrc = readSource('components/mediaViewer/MediaViewerContent.tsx');
      expect(mediaViewerContentSrc).toContain('forceBlobUrl: isOneTimeMedia');
    });
  });

  describe('WEB-17: AttachMenu Location Blank Input Guard', () => {
    it('rejects empty/whitespace lat or long before Number() coercion while still accepting numeric 0', () => {
      const attachSrc = readSource('components/middle/composer/AttachMenu.tsx');
      expect(attachSrc).toContain('const latStr = locLat.trim();');
      expect(attachSrc).toContain('const longStr = locLong.trim();');
      expect(attachSrc).toContain('if (!latStr || !longStr)');

      // Mirror the exact validation predicate to assert edge cases
      const isValidCoordPair = (rawLat: string, rawLong: string) => {
        const latStr = rawLat.trim();
        const longStr = rawLong.trim();
        if (!latStr || !longStr) return false;
        const lat = Number(latStr);
        const long = Number(longStr);
        return Number.isFinite(lat) && Number.isFinite(long) && lat >= -90 && lat <= 90 && long >= -180 && long <= 180;
      };
      expect(isValidCoordPair('', '')).toBe(false);
      expect(isValidCoordPair('   ', '121.4')).toBe(false);
      expect(isValidCoordPair('31.2', '   ')).toBe(false);
      expect(isValidCoordPair('0', '0')).toBe(true);
      expect(isValidCoordPair('31.2304', '121.4737')).toBe(true);
      expect(isValidCoordPair('91', '0')).toBe(false);
      expect(isValidCoordPair('0', '-181')).toBe(false);
    });
  });

  describe('W1-E Integration Fix: fetchUnreadReactions & fetchUnreadMentions Contract', () => {
    it('always returns topics[] and totalCount matching messages.length so updateUnreadCounters never throws', async () => {
      const grpChatId = goGroupIdToTgId('g_fdb_test_room');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({ messages: [] })
        .mockResolvedValueOnce({ messages: [] })
        .mockResolvedValueOnce({
          messages: [
            {
              message_id: 'm_unread_react_1',
              tg_msg_id: 9001,
              channel_id: 'g_fdb_test_room',
              channel_type: 2,
              from_uid: 'u_test01',
              msg_type: 1,
              payload_json: JSON.stringify({ type: 1, text: 'hello reaction' }),
              reactions: { '🔥': ['u_test01'] },
              created_at: '2026-12-26T00:00:00Z',
            },
          ],
        })
        .mockResolvedValueOnce({
          messages: [
            {
              message_id: 'm_unread_mention_1',
              tg_msg_id: 9002,
              channel_id: 'g_fdb_test_room',
              channel_type: 2,
              from_uid: 'u_test02',
              msg_type: 1,
              payload_json: JSON.stringify({ type: 1, text: '@test01 ping' }),
              created_at: '2026-12-26T00:00:01Z',
            },
          ],
        });

      // 1. Unresolvable peer early-return branch
      const badPeerReact = await dispatchFdbMethod('fetchUnreadReactions', [{ chat: { id: '' } }]) as any;
      expect(Array.isArray(badPeerReact.topics)).toBe(true);
      expect(badPeerReact.topics).toEqual([]);
      expect(badPeerReact.messages).toEqual([]);
      expect(badPeerReact.totalCount).toBe(0);

      const badPeerMention = await dispatchFdbMethod('fetchUnreadMentions', [{ chat: { id: '' } }]) as any;
      expect(Array.isArray(badPeerMention.topics)).toBe(true);
      expect(badPeerMention.topics).toEqual([]);
      expect(badPeerMention.messages).toEqual([]);
      expect(badPeerMention.totalCount).toBe(0);

      // 2. Empty server response branch
      const emptyReact = await dispatchFdbMethod('fetchUnreadReactions', [{ chat: { id: grpChatId } }]) as any;
      expect(Array.isArray(emptyReact.topics)).toBe(true);
      expect(emptyReact.topics).toEqual([]);
      expect(emptyReact.totalCount).toBe(0);

      const emptyMention = await dispatchFdbMethod('fetchUnreadMentions', [{ chat: { id: grpChatId } }]) as any;
      expect(Array.isArray(emptyMention.topics)).toBe(true);
      expect(emptyMention.topics).toEqual([]);
      expect(emptyMention.totalCount).toBe(0);

      // 3. Non-empty server response branch + real updateUnreadCounters reducer integration
      const nonEmptyReact = await dispatchFdbMethod('fetchUnreadReactions', [{ chat: { id: grpChatId } }]) as any;
      expect(nonEmptyReact.messages).toHaveLength(1);
      expect(Array.isArray(nonEmptyReact.topics)).toBe(true);
      expect(nonEmptyReact.totalCount).toBe(nonEmptyReact.messages.length);

      const nonEmptyMention = await dispatchFdbMethod('fetchUnreadMentions', [{ chat: { id: grpChatId } }]) as any;
      expect(nonEmptyMention.messages).toHaveLength(1);
      expect(Array.isArray(nonEmptyMention.topics)).toBe(true);
      expect(nonEmptyMention.totalCount).toBe(nonEmptyMention.messages.length);

      const mockGlobal: any = {
        messages: { byChatId: {} },
        chats: { byId: { [grpChatId]: { id: grpChatId } } },
      };
      expect(() => updateUnreadCounters({
        global: mockGlobal,
        chatId: grpChatId,
        threadId: -1,
        messages: nonEmptyReact.messages,
        topics: nonEmptyReact.topics,
        totalCount: nonEmptyReact.totalCount,
        unreadCountKey: 'unreadReactionsCount',
      })).not.toThrow();
      expect(() => updateUnreadCounters({
        global: mockGlobal,
        chatId: grpChatId,
        threadId: -1,
        messages: nonEmptyMention.messages,
        topics: nonEmptyMention.topics,
        totalCount: nonEmptyMention.totalCount,
        unreadCountKey: 'unreadMentionsCount',
      })).not.toThrow();
      expect(apiSpy).toHaveBeenCalledTimes(4);
    });

    it('parses canonical Go REST quick_replies array ({ id, title, content, created_at }) in fetchQuickReplies', async () => {
      fdbFeatureFlags.applyServerSettings({ features: { allow_quick_replies: true } });
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        quick_replies: [
          {
            id: 'qr_r28_live_1',
            owner_uid: 'u_test01',
            category: '常用',
            title: 'r28hello',
            content: 'r28 quick reply body',
            created_at: '2026-12-26T01:00:00Z',
          },
        ],
      });

      const fetched = await dispatchFdbV34Method('fetchQuickReplies', [{}]);
      expect(fetched.handled).toBe(true);
      expect(fetched.value.quickReplies[1]).toEqual({
        id: 1,
        shortcut: 'r28hello',
        topMessageId: 900001,
      });
      expect(fetched.value.messages).toHaveLength(1);
      expect(fetched.value.messages[0]).toMatchObject({
        id: 900001,
        content: { text: { text: 'r28 quick reply body' } },
        quickReplyShortcutId: 1,
      });
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/quick-replies');
    });

    it('maps canonical Go GroupCallParticipant DTO (uid, is_muted, can_self_unmute, source, volume) and never collapses keys (T1-22)', () => {
      const selfTgId = goUserIdToTgId('u_test01');
      const peerTgId = goUserIdToTgId('u_test02');
      const legacyTgId = goUserIdToTgId('u_legacy03');
      expect(selfTgId).toBeTruthy();
      expect(selfTgId).not.toBe('100000001');
      expect(peerTgId).not.toBe(selfTgId);

      const apiCall = mapGoGroupCallToApiGroupCall({
        call_id: 'gc_r28_live_1',
        group_id: 'g_r28_call',
        title: 'R28 Live Call',
        is_active: true,
        join_muted: true,
        version: 3,
        participant_count: 3,
        participants: [
          {
            call_id: 'gc_r28_live_1',
            uid: 'u_test01',
            username: 'test01',
            nickname: '测试一号',
            is_muted: true,
            can_self_unmute: false,
            is_video_on: true,
            is_hand_raised: true,
            raise_hand_rating: 987654,
            source: 4242,
            volume: 12000,
            joined_at: '2026-12-26T10:00:00Z',
          },
          {
            call_id: 'gc_r28_live_1',
            uid: 'u_test02',
            username: 'test02',
            nickname: '测试二号',
            is_muted: false,
            can_self_unmute: true,
            is_video_on: false,
            joined_at: '2026-12-26T10:01:00Z',
          },
          {
            user_uid: 'u_legacy03',
            is_muted: true,
          },
          {
            // Invalid entry without uid or user_uid must be skipped rather than keyed under 100000001
            is_muted: true,
          },
        ],
      }, 'u_test01');

      expect(apiCall.id).toBe('gc_r28_live_1');
      expect(apiCall.joinMuted).toBe(true);
      expect(apiCall.version).toBe(3);
      expect(apiCall.participantsCount).toBe(3);
      expect(Object.keys(apiCall.participants).sort()).toEqual([selfTgId, peerTgId, legacyTgId].sort());
      expect(apiCall.participants['100000001']).toBeUndefined();
      expect(apiCall.participants['']).toBeUndefined();

      const meP = apiCall.participants[selfTgId];
      expect(meP).toMatchObject({
        id: selfTgId,
        isSelf: true,
        isUser: true,
        isMuted: true,
        canSelfUnmute: false,
        isVideoJoined: true,
        raiseHandRating: '987654',
        source: 4242,
        volume: 12000,
      });

      const peerP = apiCall.participants[peerTgId];
      expect(peerP).toMatchObject({
        id: peerTgId,
        isSelf: false,
        isMuted: false,
        canSelfUnmute: true,
        isVideoJoined: false,
      });

      const legacyP = apiCall.participants[legacyTgId];
      expect(legacyP).toMatchObject({
        id: legacyTgId,
        isSelf: false,
        isMuted: true,
        canSelfUnmute: true,
      });
    });

    it('hydrates GroupCall participants via canonical uid in joinGroupCall, fetchGroupCallParticipants, and WS group_call.updated while preserving local stream flags', async () => {
      fdbFeatureFlags.applyServerSettings({ features: { allow_group_call: true, allow_video_call: true } });
      fdbClient.currentUser = { uid: 'u_test01', username: 'test01', nickname: '测试一号', role: 'member' };
      const selfTgId = goUserIdToTgId('u_test01');
      const peerTgId = goUserIdToTgId('u_gc_peer_r28');
      const wsPeerTgId = goUserIdToTgId('u_gc_ws_peer_r28');

      const emitted: any[] = [];
      vi.spyOn(fdbClient, 'emit').mockImplementation((upd: any) => {
        emitted.push(upd);
      });
      vi.spyOn(groupCallMesh, 'tryJoinSfu').mockResolvedValue(false);
      vi.spyOn(groupCallMesh, 'syncParticipants').mockResolvedValue(undefined);

      const joinPayload = {
        call: {
          call_id: 'gc_r28_hydrate',
          group_id: 'g_r28_hydrate',
          title: 'Hydration Room',
          is_active: true,
          participants: [
            {
              uid: 'u_test01',
              username: 'test01',
              nickname: '测试一号',
              is_muted: true,
              can_self_unmute: true,
            },
            {
              uid: 'u_gc_peer_r28',
              username: 'gc_peer_r28',
              nickname: '通话成员',
              is_muted: true,
              can_self_unmute: false,
            },
          ],
        },
        sfu_enabled: false,
      };
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue(joinPayload);

      const joinRes = await dispatchFdbV34Method('joinGroupCall', [{ call: { id: 'gc_r28_hydrate' } }]);
      expect(joinRes.handled).toBe(true);
      expect(joinRes.value.participants[selfTgId]).toMatchObject({
        id: selfTgId,
        isSelf: true,
        isMuted: true,
        canSelfUnmute: true,
      });
      expect(joinRes.value.participants[peerTgId]).toMatchObject({
        id: peerTgId,
        isSelf: false,
        isMuted: true,
        canSelfUnmute: false,
      });
      expect(fdbClient.usersByUid.has('u_gc_peer_r28')).toBe(true);
      expect(emitted).toEqual(expect.arrayContaining([
        expect.objectContaining({ '@type': 'updateUser', id: peerTgId }),
      ]));

      // fetchGroupCallParticipants hydrates new participants via canonical `uid`
      const fetchPeerTgId = goUserIdToTgId('u_gc_fetch_peer_r28');
      emitted.length = 0;
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        call: {
          call_id: 'gc_r28_hydrate',
          group_id: 'g_r28_hydrate',
          is_active: true,
          participants: [
            {
              uid: 'u_test01',
              is_muted: true,
              can_self_unmute: true,
            },
            {
              uid: 'u_gc_fetch_peer_r28',
              username: 'fetch_peer',
              nickname: '拉取成员',
              is_muted: true,
              can_self_unmute: false,
            },
          ],
        },
      });
      const fetchRes = await dispatchFdbV34Method('fetchGroupCallParticipants', [{ call: { id: 'gc_r28_hydrate' } }]);
      expect(fetchRes.handled).toBe(true);
      expect(fdbClient.usersByUid.has('u_gc_fetch_peer_r28')).toBe(true);
      expect(emitted).toEqual(expect.arrayContaining([
        expect.objectContaining({ '@type': 'updateUser', id: fetchPeerTgId }),
        expect.objectContaining({
          '@type': 'updateGroupCallParticipants',
          groupCallId: 'gc_r28_hydrate',
          participants: expect.arrayContaining([
            expect.objectContaining({ id: selfTgId, isSelf: true, isMuted: true, canSelfUnmute: true }),
            expect.objectContaining({ id: fetchPeerTgId, isSelf: false, isMuted: true, canSelfUnmute: false }),
          ]),
        }),
      ]));

      // WS group_call.updated hydrates new participant via `uid` and emits canonical participant IDs
      emitted.length = 0;
      (fdbClient as any).handleWSEvent({
        type: 'group_call.updated',
        payload: {
          call: {
            call_id: 'gc_r28_hydrate',
            group_id: 'g_r28_hydrate',
            is_active: true,
            participants: [
              {
                uid: 'u_test01',
                is_muted: false,
                can_self_unmute: true,
                is_video_on: true,
              },
              {
                uid: 'u_gc_ws_peer_r28',
                username: 'ws_peer',
                nickname: 'WS成员',
                is_muted: true,
                can_self_unmute: false,
              },
            ],
          },
        },
      });
      expect(fdbClient.usersByUid.has('u_gc_ws_peer_r28')).toBe(true);
      expect(emitted).toEqual(expect.arrayContaining([
        expect.objectContaining({ '@type': 'updateUser', id: wsPeerTgId }),
        expect.objectContaining({
          '@type': 'updateGroupCallParticipants',
          groupCallId: 'gc_r28_hydrate',
          participants: expect.arrayContaining([
            expect.objectContaining({ id: selfTgId, isSelf: true, isMuted: false, canSelfUnmute: true }),
            expect.objectContaining({ id: wsPeerTgId, isSelf: false, isMuted: true, canSelfUnmute: false }),
          ]),
        }),
      ]));

      // Reducer integration: updateGroupCall must preserve local WebRTC stream flags (hasAudioStream/hasVideoStream)
      const initialCall = joinRes.value;
      let mockGlobal: any = {
        groupCalls: {
          activeGroupCallId: 'gc_r28_hydrate',
          byId: {
            gc_r28_hydrate: {
              ...initialCall,
              participants: {
                ...initialCall.participants,
                [selfTgId]: {
                  ...initialCall.participants[selfTgId],
                  hasAudioStream: true,
                  hasVideoStream: true,
                  hasPresentationStream: false,
                },
              },
            },
          },
        },
      };
      const wsUpdateCall = emitted.find((u) => u['@type'] === 'updateGroupCall').call;
      mockGlobal = updateGroupCall(mockGlobal, 'gc_r28_hydrate', wsUpdateCall);
      expect(mockGlobal.groupCalls.byId.gc_r28_hydrate.participants[selfTgId]).toMatchObject({
        id: selfTgId,
        isSelf: true,
        isMuted: false,
        canSelfUnmute: true,
        isVideoJoined: true,
        hasAudioStream: true,
        hasVideoStream: true,
        hasPresentationStream: false,
      });
    });
  });
});
