import { readdirSync, readFileSync } from 'node:fs';
import path from 'node:path';
import {
  afterEach, beforeEach, describe, expect, it, vi,
} from 'vitest';

import type { ApiMessage, ApiMessageEntity } from '../types';
import { ApiMessageEntityTypes } from '../types';
import { createMessageStore } from '../../global/reducers/messages';
import {
  selectCanEditOwnRank,
  selectCanEditRank,
  selectCanSetVideoCover,
} from '../../global/selectors/chats';
import { LONG_TAP_DURATION_MS } from '../../hooks/useContextMenuHandlers';
import { mergeGlobalDiff } from '../../util/browser/multitab';
import { FDB_CLIENT_VERSION } from './appUpdater';
import { FdbApiError, fdbClient } from './client';
import {
  DEFAULT_FDB_FEATURE_FLAGS,
  fdbFeatureFlags,
  NO_ADMIN_BYPASS_FLAGS,
} from './featureFlags';
import { goGroupIdToTgId, goMsgIdToTgNum, goUserIdToTgId } from './idMap';
import {
  apiEntitiesToServerEntities,
  mapGoAuditMessageToApiMessage,
  mapGoGroupToApiChat,
  mapGoPollToApiPoll,
  parseServerAdminRights,
  parseServerUnixTimestamp,
  serverEntitiesToApiEntities,
} from './mappers';
import { dispatchFdbMethod } from './methods';
import { dispatchFdbV34Method } from './methodsV34';

const SRC_ROOT = path.resolve(__dirname, '../..');
const BUILTIN_STICKERS_DIR = path.resolve(__dirname, '../../../public/stickers/builtin');
const VERSION_MANIFEST_PATH = path.resolve(__dirname, '../../../public/fdb-version.json');
const VITE_CONFIG_PATH = path.resolve(__dirname, '../../../vite.config.ts');

function readSource(relPath: string): string {
  return readFileSync(path.join(SRC_ROOT, relPath), 'utf8');
}

function resetFlagsToDefaults() {
  fdbFeatureFlags.applyServerSettings({
    admin_bypass_flags: false,
    is_admin: false,
    voice_call_policy: 'disabled',
    anti_recall_mode: 'allow_normal',
    ai_api_configured: false,
    ai_compose_enabled: false,
    features: { ...DEFAULT_FDB_FEATURE_FLAGS },
  });
}

describe('Round 29 Web A v4.6.21 Parity, AI Gating & telegram-tt 13.0.7 Suite', () => {
  beforeEach(() => {
    resetFlagsToDefaults();
    fdbClient.currentUser = { uid: 'u_r29_me', username: 'r29me', nickname: 'R29 Me', role: 'member' };
    fdbClient.sessionId = 'sess_r29_local';
    fdbClient.groupsById.clear();
    fdbClient.usersByUid.clear();
    fdbClient.messagesByChatTgId.clear();
    fdbClient.clearGroupCallComments();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    fdbClient.clearGroupCallComments();
    resetFlagsToDefaults();
  });

  describe('1. Version 4.6.23, 282 Builtin .tgs & 70 Feature Flags + Live AI Revocation', () => {
    it('aligns version 4.6.23 across appUpdater, public/fdb-version.json, vite.config.ts, and preserves 282 .tgs files', () => {
      expect(FDB_CLIENT_VERSION).toBe('4.6.23');
      const manifest = JSON.parse(readFileSync(VERSION_MANIFEST_PATH, 'utf8'));
      expect(manifest.version).toBe('4.6.23');
      expect(String(manifest.changelog)).toContain('v4.6.23');
      const viteSrc = readFileSync(VITE_CONFIG_PATH, 'utf8');
      expect(viteSrc).toMatch(/FDB_APP_VERSION \|\| '4\.6\.23'/);
      expect(viteSrc).toContain('v4.6.23：');
      const tgsFiles = readdirSync(BUILTIN_STICKERS_DIR).filter((f) => f.endsWith('.tgs'));
      expect(tgsFiles).toHaveLength(282);
    });

    it('defines 70 boolean flags with exact Round 29 defaults and non-bypassable allow_ai_tools', () => {
      const keys = Object.keys(DEFAULT_FDB_FEATURE_FLAGS);
      expect(keys).toHaveLength(70);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_welcome_messages).toBe(true);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_member_tags).toBe(true);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_poll_extensions).toBe(true);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_repeat_scheduled).toBe(true);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_group_call_comments).toBe(true);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_ai_tools).toBe(false);
      expect(NO_ADMIN_BYPASS_FLAGS.has('allow_ai_tools')).toBe(true);

      // Even admin with admin_bypass_flags=true cannot bypass allow_ai_tools=false
      fdbFeatureFlags.applyServerSettings({
        is_admin: true,
        admin_bypass_flags: true,
        ai_api_configured: true,
        ai_compose_enabled: true,
        features: { allow_ai_tools: false },
      });
      expect(fdbFeatureFlags.isAllowed('allow_ai_tools')).toBe(false);
      expect(fdbFeatureFlags.isAiComposeEnabled()).toBe(false);

      // Enabling allow_ai_tools + ai_api_configured enables AI compose
      fdbFeatureFlags.applyServerSettings({
        ai_api_configured: true,
        ai_compose_enabled: true,
        features: { allow_ai_tools: true },
      });
      expect(fdbFeatureFlags.isAllowed('allow_ai_tools')).toBe(true);
      expect(fdbFeatureFlags.isAiComposeEnabled()).toBe(true);

      // Live WS config.updated flipping allow_ai_tools=false immediately revokes AI compose
      const updates: boolean[] = [];
      const unsub = fdbFeatureFlags.subscribe((snap) => updates.push(snap.aiComposeEnabled));
      (fdbClient as any).handleWSEvent({
        type: 'config.updated',
        payload: { features: { allow_ai_tools: false } },
      });
      unsub();
      expect(fdbFeatureFlags.isAiComposeEnabled()).toBe(false);
      expect(updates[updates.length - 1]).toBe(false);
    });
  });

  describe('2. GAP-01: Welcome Messages REST, Admin Right & Ephemeral WS Delivery', () => {
    it('fetches, saves (max 5), deletes welcome messages and enforces allow_welcome_messages', async () => {
      const chatId = goGroupIdToTgId('g_r29_welcome');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({ messages: [{ msg_seq: 1, text: '欢迎入群' }] })
        .mockResolvedValueOnce({
          ok: true,
          messages: [
            { msg_seq: 1, text: 'msg 1' },
            { msg_seq: 2, text: 'msg 2' },
            { msg_seq: 3, text: 'msg 3' },
          ],
        })
        .mockResolvedValueOnce({
          ok: true,
          messages: [
            { msg_seq: 2, text: 'msg 2' },
            { msg_seq: 3, text: 'msg 3' },
          ],
        })
        .mockResolvedValueOnce({ ok: true });

      const fetched = await dispatchFdbMethod('fetchWelcomeMessages', [{ chatId }]);
      expect(fetched.messages).toHaveLength(1);
      expect(apiSpy).toHaveBeenNthCalledWith(1, '/api/v1/groups/g_r29_welcome/welcome-messages');

      const saved = await dispatchFdbMethod('saveWelcomeMessages', [{
        chatId,
        messages: [1, 2, 3, 4, 5, 6].map((seq) => ({ msg_seq: seq, text: `msg ${seq}` })),
      }]);
      const putBody = JSON.parse(String(apiSpy.mock.calls[1][1]?.body || '{}'));
      expect(putBody.messages).toHaveLength(5);
      expect(apiSpy.mock.calls[1][0]).toBe('/api/v1/groups/g_r29_welcome/welcome-messages');
      expect(apiSpy.mock.calls[1][1]?.method).toBe('PUT');
      expect(saved).toEqual({
        ok: true,
        messages: [
          { msg_seq: 1, text: 'msg 1' },
          { msg_seq: 2, text: 'msg 2' },
          { msg_seq: 3, text: 'msg 3' },
        ],
      });

      // Deleting msg_seq=1 returns authoritative non-contiguous [2, 3] without local renumbering
      const deleted = await dispatchFdbMethod('deleteWelcomeMessage', [{ chatId, seq: 1 }]);
      expect(apiSpy.mock.calls[2][0]).toBe('/api/v1/groups/g_r29_welcome/welcome-messages/1');
      expect(apiSpy.mock.calls[2][1]?.method).toBe('DELETE');
      expect(deleted).toEqual({
        ok: true,
        messages: [
          { msg_seq: 2, text: 'msg 2' },
          { msg_seq: 3, text: 'msg 3' },
        ],
      });

      const welcomeModalSrc = readSource('components/right/management/WelcomeMessagesModal.tsx');
      const deleteHandlerStart = welcomeModalSrc.indexOf('const handleDeleteOne =');
      const deleteHandlerEnd = welcomeModalSrc.indexOf('const handleClearAll =');
      const deleteHandlerBody = welcomeModalSrc.slice(deleteHandlerStart, deleteHandlerEnd);
      expect(deleteHandlerBody).not.toContain('msg_seq: idx + 1');
      expect(welcomeModalSrc).toContain('<strong>#{idx + 1}</strong>');
      expect(welcomeModalSrc).toContain('onClick={() => handleDeleteOne(item.msg_seq)}');

      await dispatchFdbMethod('deleteAllWelcomeMessages', [{ chatId }]);
      expect(apiSpy.mock.calls[3][0]).toBe('/api/v1/groups/g_r29_welcome/welcome-messages');
      expect(apiSpy.mock.calls[3][1]?.method).toBe('DELETE');

      // Disabled via flag -> no network call
      fdbFeatureFlags.applyServerSettings({ features: { allow_welcome_messages: false } });
      const blocked = await dispatchFdbMethod('saveWelcomeMessages', [{ chatId, messages: [{ msg_seq: 1, text: 'x' }] }]);
      expect(blocked).toBe(false);
      expect(apiSpy).toHaveBeenCalledTimes(4);
    });

    it('maps manage_welcome_messages admin right and delivers WS ephemeral.message as newEphemeralMessage', () => {
      const rights = parseServerAdminRights({ manage_welcome_messages: true, manage_ranks: true });
      expect(rights?.manageWelcomeMessages).toBe(true);
      expect(rights?.manageRanks).toBe(true);

      const emitted: any[] = [];
      vi.spyOn(fdbClient, 'emit').mockImplementation((u) => { emitted.push(u); });

      (fdbClient as any).handleWSEvent({
        type: 'ephemeral.message',
        payload: {
          group_id: 'g_r29_ephem',
          msg_seq: 3,
          text: '欢迎加入发电报交流群',
        },
      });
      expect(emitted).toHaveLength(1);
      expect(emitted[0]['@type']).toBe('newEphemeralMessage');
      expect(emitted[0].message.isEphemeral).toBe(true);
      expect(emitted[0].message.content.text.text).toBe('欢迎加入发电报交流群');

      // When disabled, ephemeral.message is suppressed
      emitted.length = 0;
      fdbFeatureFlags.applyServerSettings({ features: { allow_welcome_messages: false } });
      (fdbClient as any).handleWSEvent({
        type: 'ephemeral.message',
        payload: { group_id: 'g_r29_ephem', msg_seq: 4, text: '不应展示' },
      });
      expect(emitted).toHaveLength(0);
    });
  });

  describe('3. GAP-02: Group Member Tags, Self-Edit Permission & Live Sync', () => {
    it('edits participant rank via peer.id with 16-rune clamp and syncs allow_member_edit_rank inversion', async () => {
      const chatId = goGroupIdToTgId('g_r29_tags');
      const peerId = goUserIdToTgId('u_r29_me');
      fdbClient.groupsById.set('g_r29_tags', {
        group_id: 'g_r29_tags',
        name: 'Tags Group',
        owner_uid: 'u_owner',
        member_uids: ['u_owner', 'u_r29_me'],
        allow_member_edit_rank: true,
      });

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({ ok: true });
      const ok = await dispatchFdbMethod('editChatParticipantRank', [{
        chat: { id: chatId },
        peer: { id: peerId },
        rank: '超级产品经理工程师负责人架构师测试员超长截断',
      }]);
      expect(ok).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith(
        '/api/v1/groups/g_r29_tags/members/u_r29_me',
        expect.objectContaining({ method: 'PATCH' }),
      );
      const patchBody = JSON.parse(String(apiSpy.mock.calls[0][1]?.body || '{}'));
      expect(Array.from(patchBody.custom_rank)).toHaveLength(16);
      expect(patchBody.custom_title).toBe(patchBody.custom_rank);

      // Inverted ChatBannedRights.editRank <-> allow_member_edit_rank
      const { chat: restrictedChat } = mapGoGroupToApiChat({
        group_id: 'g_r29_tags',
        name: 'Tags Group',
        owner_uid: 'u_owner',
        allow_member_edit_rank: false,
      }, 'u_r29_me');
      expect(restrictedChat.defaultBannedRights?.editRank).toBe(true);

      const { chat: openChat } = mapGoGroupToApiChat({
        group_id: 'g_r29_tags',
        name: 'Tags Group',
        owner_uid: 'u_owner',
        allow_member_edit_rank: true,
      }, 'u_r29_me');
      expect(openChat.defaultBannedRights?.editRank).toBeUndefined();

      // selectCanEditRank / selectCanEditOwnRank respect both editRank and allow_member_tags
      const mockGlobalOpen = {
        currentUserId: peerId,
        chats: { byId: { [chatId]: openChat } },
      } as any;
      expect(selectCanEditOwnRank(mockGlobalOpen, chatId)).toBe(true);
      expect(selectCanEditRank(mockGlobalOpen, { chatId, userId: peerId })).toBe(true);

      fdbFeatureFlags.applyServerSettings({ features: { allow_member_tags: false } });
      expect(selectCanEditOwnRank(mockGlobalOpen, chatId)).toBe(false);
      expect(selectCanEditRank(mockGlobalOpen, { chatId, userId: peerId })).toBe(false);

      // Message from_rank mapping
      fdbFeatureFlags.applyServerSettings({ features: { allow_member_tags: true } });
      const msg = mapGoAuditMessageToApiMessage({
        message_id: 'm_rank_1',
        channel_id: 'g_r29_tags',
        channel_type: 2,
        from_uid: 'u_r29_me',
        msg_type: 1,
        payload_json: JSON.stringify({ type: 1, text: 'hello', from_rank: '首席体验官' }),
      }, chatId, 'u_owner', 'g_r29_tags');
      expect(msg.fromRank).toBe('首席体验官');
    });

    it('updates cached member rank and allow_member_edit_rank on WS group.member_updated', () => {
      const groupId = 'g_r29_ws_rank';
      fdbClient.groupsById.set(groupId, {
        group_id: groupId,
        name: 'WS Rank',
        owner_uid: 'u_owner',
        member_uids: ['u_owner', 'u_alice'],
        member_titles: {},
        allow_member_edit_rank: true,
      });

      (fdbClient as any).handleWSEvent({
        type: 'group.member_updated',
        payload: {
          group_id: groupId,
          uid: 'u_alice',
          custom_rank: '技术专家',
          allow_member_edit_rank: false,
        },
      });
      const cached = fdbClient.groupsById.get(groupId)!;
      expect(cached.member_titles?.u_alice).toBe('技术专家');
      expect(cached.allow_member_edit_rank).toBe(false);
    });
  });

  describe('4. GAP-03: Transfer Group/Channel Ownership + 2FA Enforcement', () => {
    it('checks /api/v1/account/2fa on verifyTransferOwnership and passes password on editChatCreator', async () => {
      const chatId = goGroupIdToTgId('g_r29_owner');
      const newOwnerId = goUserIdToTgId('u_new_owner');

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({ enabled: false })
        .mockResolvedValueOnce({ enabled: true })
        .mockRejectedValueOnce(new FdbApiError('PASSWORD_HASH_INVALID', 400, 'PASSWORD_HASH_INVALID'))
        .mockResolvedValueOnce({ ok: true });

      const missing = await dispatchFdbMethod('verifyTransferOwnership', [{
        chat: { id: chatId },
        user: { id: newOwnerId },
      }]);
      expect(missing).toEqual({ errorMessage: 'PASSWORD_MISSING' });

      const ready = await dispatchFdbMethod('verifyTransferOwnership', [{
        chat: { id: chatId },
        user: { id: newOwnerId },
      }]);
      expect(ready).toEqual({ canTransfer: true });

      const badPwd = await dispatchFdbMethod('editChatCreator', [{
        chat: { id: chatId },
        user: { id: newOwnerId },
        password: 'wrong',
      }]);
      expect(badPwd).toEqual({ error: 'PASSWORD_HASH_INVALID' });

      const ok = await dispatchFdbMethod('editChatCreator', [{
        chat: { id: chatId },
        user: { id: newOwnerId },
        password: 'correct_2fa_password',
      }]);
      expect(ok).toBe(true);
      expect(apiSpy).toHaveBeenLastCalledWith(
        '/api/v1/groups/g_r29_owner/transfer-owner',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ new_owner_uid: 'u_new_owner', password: 'correct_2fa_password' }),
        }),
      );
    });

    it('maps change_creator and new_creator_pending service actions in mappers.ts', () => {
      const chatId = goGroupIdToTgId('g_r29_owner_act');
      const targetTgId = goUserIdToTgId('u_successor');
      const msgChanged = mapGoAuditMessageToApiMessage({
        message_id: 'm_chg_owner',
        channel_id: 'g_r29_owner_act',
        channel_type: 2,
        from_uid: 'u_owner',
        msg_type: 13,
        payload_json: JSON.stringify({ service_action: 'change_creator', new_creator_uid: 'u_successor' }),
      }, chatId, 'u_owner');
      expect(msgChanged.content.action).toEqual({
        mediaType: 'action',
        type: 'changeCreator',
        newCreatorId: targetTgId,
      });

      const msgPending = mapGoAuditMessageToApiMessage({
        message_id: 'm_pend_owner',
        channel_id: 'g_r29_owner_act',
        channel_type: 2,
        from_uid: 'u_owner',
        msg_type: 13,
        payload_json: JSON.stringify({ service_action: 'new_creator_pending', pending_creator_uid: 'u_successor' }),
      }, chatId, 'u_owner');
      expect(msgPending.content.action).toEqual({
        mediaType: 'action',
        type: 'newCreatorPending',
        newCreatorId: targetTgId,
      });
    });
  });

  describe('5. GAP-04: Super Polls (12 Options, Extensions, Add/Delete Answers, Real voted_at)', () => {
    it('exposes pollMaxAnswers=12, maps super-poll fields, and respects allow_poll_extensions', async () => {
      const appConfig = await dispatchFdbMethod('fetchAppConfig', []);
      expect(appConfig.pollMaxAnswers).toBe(12);

      const mapped = mapGoPollToApiPoll({
        poll_id: 'p_r29_super',
        channel_id: 'g_r29_poll',
        channel_type: 2,
        creator_uid: 'u_r29_me',
        question: '周末去哪团建？',
        description: '最多可选 3 项',
        options: Array.from({ length: 12 }, (_, idx) => ({
          index: idx,
          text: `选项 ${idx + 1}`,
          vote_count: idx === 0 ? 2 : 0,
          voter_uids: idx === 0 ? ['u_r29_me', 'u_bob'] : [],
          added_by: idx === 11 ? 'u_bob' : undefined,
          added_at: idx === 11 ? '2026-12-27T09:15:00Z' : undefined,
        })),
        open_answers: true,
        shuffle_answers: true,
        revoting_disabled: true,
        hide_results_until_close: true,
        close_date: '2026-12-28T12:00:00Z',
      }, 'u_r29_me');

      expect(parseServerUnixTimestamp('2026-12-28T12:00:00Z')).toBe(1798459200);
      expect(parseServerUnixTimestamp('2026-12-27T09:15:00Z')).toBe(1798362900);
      expect(parseServerUnixTimestamp(1798459200000)).toBe(1798459200);
      expect(parseServerUnixTimestamp('1798459200')).toBe(1798459200);
      expect(mapped.summary.answers).toHaveLength(12);
      expect(mapped.summary.canAddAnswers).toBe(true);
      expect(mapped.summary.shouldShuffleAnswers).toBe(true);
      expect(mapped.summary.isRevoteDisabled).toBe(true);
      expect(mapped.summary.shouldHideResultsUntilClose).toBe(true);
      expect(mapped.summary.closeDate).toBe(1798459200);
      expect(mapped.summary.answers[11].addedByPeerId).toBe(goUserIdToTgId('u_bob'));
      expect(mapped.summary.answers[11].date).toBe(1798362900);

      // Redacted anonymous / hide_results_until_close poll: voter_uids is empty, my_votes & total_voters still work
      const redacted = mapGoPollToApiPoll({
        poll_id: 'p_r29_redacted',
        channel_id: 'g_r29_poll',
        channel_type: 2,
        creator_uid: 'u_owner',
        question: '匿名投票',
        anonymous: true,
        hide_results_until_close: true,
        close_date: '2026-12-28T12:00:00Z',
        my_votes: [1],
        total_voters: 5,
        options: [
          { index: 0, text: 'A', vote_count: 0, voter_uids: [] },
          { index: 1, text: 'B', vote_count: 0, voter_uids: [] },
        ],
      }, 'u_r29_me');
      expect(redacted.results.resultByOption?.['1']?.isChosen).toBe(true);
      expect(redacted.results.resultByOption?.['0']?.isChosen).toBeUndefined();
      expect(redacted.results.totalVoters).toBe(5);
      expect(redacted.summary.closeDate).toBe(1798459200);

      // mapGoAuditMessageToApiMessage must NOT leak synthetic "[投票] <Question>" as poll description
      const pollChatId = goGroupIdToTgId('g_r29_poll');
      const noDescMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_poll_nodesc',
        channel_id: 'g_r29_poll',
        channel_type: 2,
        from_uid: 'u_r29_me',
        msg_type: 5,
        payload_json: JSON.stringify({
          type: 5,
          text: '[投票] 周末去哪？',
          poll: { poll_id: 'p_no_desc', question: '周末去哪？', options: [{ index: 0, text: 'A', vote_count: 0 }] },
        }),
      }, pollChatId, 'u_r29_me');
      expect(noDescMsg.content.pollId).toBe('p_no_desc');
      expect(noDescMsg.content.text).toBeUndefined();

      const withDescMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_poll_desc',
        channel_id: 'g_r29_poll',
        channel_type: 2,
        from_uid: 'u_r29_me',
        msg_type: 5,
        payload_json: JSON.stringify({
          type: 5,
          text: '[投票] 周末去哪？',
          poll: {
            poll_id: 'p_with_desc',
            question: '周末去哪？',
            description: '最多可选 2 项',
            options: [{ index: 0, text: 'A', vote_count: 0 }],
          },
        }),
      }, pollChatId, 'u_r29_me');
      expect(withDescMsg.content.pollId).toBe('p_with_desc');
      expect(withDescMsg.content.text?.text).toBe('最多可选 2 项');

      // When allow_poll_extensions=false, extension flags are hidden and PollModal clamps to 10
      fdbFeatureFlags.applyServerSettings({ features: { allow_poll_extensions: false } });
      const stripped = mapGoPollToApiPoll({
        poll_id: 'p_r29_super',
        channel_id: 'g_r29_poll',
        channel_type: 2,
        creator_uid: 'u_r29_me',
        question: 'Q',
        options: [{ index: 0, text: 'A', vote_count: 0 }],
        open_answers: true,
        revoting_disabled: true,
        shuffle_answers: true,
        hide_results_until_close: true,
      }, 'u_r29_me');
      expect(stripped.summary.canAddAnswers).toBeUndefined();
      expect(stripped.summary.isRevoteDisabled).toBeUndefined();
      expect(stripped.summary.shouldShuffleAnswers).toBeUndefined();
      expect(stripped.summary.shouldHideResultsUntilClose).toBeUndefined();

      const pollModalSrc = readSource('components/modals/poll/PollModal.tsx');
      expect(pollModalSrc).toContain('const maxAllowedAnswers = allowPollExtensions ? 12 : 10;');
      expect(pollModalSrc).toContain('Math.min(maxAllowedAnswers, Math.max(2, pollMaxAnswers || maxAllowedAnswers))');
      expect(pollModalSrc).toContain('{allowPollExtensions && (');
      expect(pollModalSrc).toContain('setDescription(\'\');');
      expect(pollModalSrc).toContain('normalizeOptions(current, 10)');
    });

    it('calls POST/DELETE poll answers with link_url/media_json and returns real per-voter voted_at from GET /api/v1/polls/{id}/votes', async () => {
      const chatId = goGroupIdToTgId('g_r29_poll2');
      const msgNum = goMsgIdToTgNum(chatId, 'm_poll_r29', undefined, 888);
      fdbClient.rememberMessage(chatId, {
        id: msgNum,
        chatId,
        content: { pollId: 'p_r29_votes' },
        date: 1735000000,
        isOutgoing: true,
      });

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({ poll: { poll_id: 'p_r29_votes', question: 'Q', options: [{ index: 0, text: 'A', vote_count: 0 }, { index: 1, text: '新增选项', vote_count: 0 }] } })
        .mockResolvedValueOnce({ poll: { poll_id: 'p_r29_votes', question: 'Q', options: [{ index: 0, text: 'A', vote_count: 0 }] } })
        .mockResolvedValueOnce({
          count: 1,
          votes: [
            { uid: 'u_alice', option_index: 0, voted_at: '2026-12-20T08:30:00Z', username: 'alice', nickname: 'Alice' },
          ],
        });

      const added = await dispatchFdbMethod('appendPollAnswer', [{
        chat: { id: chatId },
        messageId: msgNum,
        text: '新增选项',
        entities: [{ type: ApiMessageEntityTypes.TextUrl, offset: 0, length: 4, url: 'https://aiwl2027.com/docs' }],
        media: { file_id: 'f_123' },
      }]);
      expect(added).toBe(true);
      expect(apiSpy.mock.calls[0][0]).toBe('/api/v1/polls/p_r29_votes/answers');
      expect(apiSpy.mock.calls[0][1]?.method).toBe('POST');
      const addBody = JSON.parse(String(apiSpy.mock.calls[0][1]?.body || '{}'));
      expect(addBody).toEqual({
        text: '新增选项',
        link_url: 'https://aiwl2027.com/docs',
        media_json: JSON.stringify({ file_id: 'f_123' }),
      });

      const removed = await dispatchFdbMethod('deletePollAnswer', [{ chat: { id: chatId }, messageId: msgNum, optionIndex: 1 }]);
      expect(removed).toBe(true);
      expect(apiSpy.mock.calls[1][0]).toBe('/api/v1/polls/p_r29_votes/answers/1');
      expect(apiSpy.mock.calls[1][1]?.method).toBe('DELETE');

      const results = await dispatchFdbMethod('loadPollOptionResults', [{
        chat: { id: chatId },
        messageId: msgNum,
        option: '0',
      }]);
      expect(apiSpy.mock.calls[2][0]).toBe('/api/v1/polls/p_r29_votes/votes?option_index=0');
      expect(results.votes).toHaveLength(1);
      expect(results.votes[0].peerId).toBe(goUserIdToTgId('u_alice'));
      expect(results.votes[0].date).toBe(Math.floor(Date.parse('2026-12-20T08:30:00Z') / 1000));
    });

    it('clamps poll creation options to 12 vs 10 and preserves or strips description based on allow_poll_extensions', async () => {
      const chatId = goGroupIdToTgId('g_r29_poll_create');
      const twelveAnswers = Array.from({ length: 12 }, (_, idx) => ({
        option: String(idx),
        text: { text: `选项 ${idx + 1}` },
      }));

      const emitted: any[] = [];
      vi.spyOn(fdbClient, 'emit').mockImplementation((u) => { emitted.push(u); });
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          poll: {
            poll_id: 'p_create_ext',
            channel_id: 'g_r29_poll_create',
            channel_type: 2,
            creator_uid: 'u_r29_me',
            question: '团建投票',
            description: '附带详细说明',
            options: twelveAnswers.map((a, idx) => ({ index: idx, text: a.text.text, vote_count: 0 })),
          },
          message_id: 'm_poll_ext_1',
        })
        .mockResolvedValueOnce({
          poll: {
            poll_id: 'p_create_base',
            channel_id: 'g_r29_poll_create',
            channel_type: 2,
            creator_uid: 'u_r29_me',
            question: '基础投票',
            options: twelveAnswers.slice(0, 10).map((a, idx) => ({ index: idx, text: a.text.text, vote_count: 0 })),
          },
          message_id: 'm_poll_base_1',
        });

      // Enabled: 12 options + description sent and emitted immediately on apiMsg.content.text
      await dispatchFdbMethod('sendMessage', [{
        chat: { id: chatId },
        text: '附带详细说明',
        poll: {
          summary: {
            id: 'tmp1',
            hash: '0',
            question: { text: '团建投票' },
            answers: twelveAnswers,
            canAddAnswers: true,
          },
        },
      }]);
      const extReqBody = JSON.parse(String(apiSpy.mock.calls[0][1]?.body || '{}'));
      expect(extReqBody.options).toHaveLength(12);
      expect(extReqBody.description).toBe('附带详细说明');
      expect(extReqBody.open_answers).toBe(true);
      const extMsgEvt = emitted.find((e) => e['@type'] === 'updateMessageSendSucceeded');
      expect(extMsgEvt?.message?.content?.text?.text).toBe('附带详细说明');

      // Disabled: clamped to 10 options, description & open_answers stripped
      emitted.length = 0;
      fdbFeatureFlags.applyServerSettings({ features: { allow_poll_extensions: false } });
      await dispatchFdbMethod('sendMessage', [{
        chat: { id: chatId },
        text: '被禁用的说明',
        poll: {
          summary: {
            id: 'tmp2',
            hash: '0',
            question: { text: '基础投票' },
            answers: twelveAnswers,
            canAddAnswers: true,
          },
        },
      }]);
      const baseReqBody = JSON.parse(String(apiSpy.mock.calls[1][1]?.body || '{}'));
      expect(baseReqBody.options).toHaveLength(10);
      expect(baseReqBody.description).toBeUndefined();
      expect(baseReqBody.open_answers).toBeUndefined();
      const baseLocalEvt = emitted.find((e) => e['@type'] === 'newMessage');
      expect(baseLocalEvt?.message?.content?.text).toBeUndefined();
      const baseMsgEvt = emitted.find((e) => e['@type'] === 'updateMessageSendSucceeded');
      expect(baseMsgEvt?.message?.content?.text).toBeUndefined();
    });
  });

  describe('6. GAP-05: Repeat & Silent Scheduled Messages (Zero Premium Paywall)', () => {
    it('sends repeat_period_sec & silent to POST /api/v1/scheduled, enforces >=86400s & allow_repeat_scheduled, and restores history', async () => {
      const chatId = goGroupIdToTgId('g_r29_sched');
      const futureTs = Math.floor(Date.now() / 1000) + 3600;

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          scheduled: {
            id: 'sc_1',
            send_at: new Date(futureTs * 1000).toISOString(),
            repeat_period_sec: 86400,
            silent: true,
          },
        })
        .mockResolvedValueOnce({ ok: true })
        .mockResolvedValueOnce({ ok: true })
        .mockRejectedValueOnce(new FdbApiError('已达重复定时消息上限', 400, 'REPEAT_LIMIT'))
        .mockResolvedValueOnce({
          scheduled: [{
            id: 'sc_1',
            send_at: new Date(futureTs * 1000).toISOString(),
            repeat_period_sec: 604800,
            silent: true,
            payload_json: JSON.stringify({ type: 1, text: '每周例会提醒', repeat_period_sec: 604800, silent: true }),
          }],
        });

      const emitted: any[] = [];
      vi.spyOn(fdbClient, 'emit').mockImplementation((u) => { emitted.push(u); });

      await dispatchFdbMethod('sendMessage', [{
        chat: { id: chatId },
        text: '每日晨会提醒',
        scheduledAt: futureTs,
        scheduleRepeatPeriod: 86400,
        isSilent: true,
      }]);
      const postBody = JSON.parse(String(apiSpy.mock.calls[0][1]?.body || '{}'));
      expect(apiSpy.mock.calls[0][0]).toBe('/api/v1/scheduled');
      expect(postBody.repeat_period_sec).toBe(86400);
      expect(postBody.silent).toBe(true);
      const emittedSched = emitted.find((e) => e['@type'] === 'newScheduledMessage');
      expect(emittedSched?.message?.scheduleRepeatPeriod).toBe(86400);
      expect(emittedSched?.message?.isSilent).toBe(true);

      // Reschedule with scheduledAt + scheduleRepeatPeriod + isSilent
      const schedMsgNum = emittedSched.message.id;
      const reschedOk = await dispatchFdbMethod('rescheduleMessage', [{
        chat: { id: chatId },
        message: { id: schedMsgNum },
        scheduledAt: futureTs + 7200,
        scheduleRepeatPeriod: 604800,
        isSilent: true,
      }]);
      expect(reschedOk).toBe(true);
      expect(apiSpy.mock.calls[1][0]).toBe('/api/v1/scheduled/sc_1');
      const patchBody = JSON.parse(String(apiSpy.mock.calls[1][1]?.body || '{}'));
      expect(patchBody.send_when_online).toBe(false);
      expect(patchBody.repeat_period_sec).toBe(604800);
      expect(patchBody.silent).toBe(true);

      // Reschedule clearing repeat sends explicit repeat_period_sec: 0
      const clearRepeatOk = await dispatchFdbMethod('rescheduleMessage', [{
        chat: { id: chatId },
        message: { id: schedMsgNum },
        scheduledAt: futureTs + 10800,
        scheduleRepeatPeriod: undefined,
      }]);
      expect(clearRepeatOk).toBe(true);
      const clearBody = JSON.parse(String(apiSpy.mock.calls[2][1]?.body || '{}'));
      expect(clearBody.repeat_period_sec).toBe(0);
      expect(clearBody.silent).toBeUndefined();

      // Server HTTP rejection surfaces error and returns false (never silently swallowed)
      emitted.length = 0;
      const errRes = await dispatchFdbMethod('rescheduleMessage', [{
        chat: { id: chatId },
        message: { id: schedMsgNum },
        scheduledAt: futureTs + 14400,
        scheduleRepeatPeriod: 86400,
      }]);
      expect(errRes).toBe(false);
      expect(emitted.some((e) => e['@type'] === 'error' && String(e.error?.message).includes('已达重复定时消息上限'))).toBe(true);

      // fetchScheduledHistory preserves repeat_period_sec & silent
      const hist = await dispatchFdbMethod('fetchScheduledHistory', [{ chat: { id: chatId } }]);
      expect(hist.messages[0].scheduleRepeatPeriod).toBe(604800);
      expect(hist.messages[0].isSilent).toBe(true);

      // Reject < 86400s and non-standard intervals
      const shortRes = await dispatchFdbMethod('rescheduleMessage', [{
        chat: { id: chatId },
        message: { id: schedMsgNum },
        scheduledAt: futureTs + 7200,
        scheduleRepeatPeriod: 300,
      }]);
      expect(shortRes).toBe(false);

      const nonStandardRes = await dispatchFdbMethod('rescheduleMessage', [{
        chat: { id: chatId },
        message: { id: schedMsgNum },
        scheduledAt: futureTs + 7200,
        scheduleRepeatPeriod: 100000,
      }]);
      expect(nonStandardRes).toBe(false);

      // CalendarModal has ZERO Premium paywall
      const calendarSrc = readSource('components/common/CalendarModal.tsx');
      expect(calendarSrc).not.toContain('openPremiumModal');
      expect(calendarSrc).not.toContain('lock-filled');
      expect(calendarSrc).toContain("isAllowed('allow_repeat_scheduled')");
    });
  });

  describe('7. GAP-06, GAP-07, GAP-08, GAP-09: Bulk Reaction Purge, FormattedDate, Group Call Comments, Suggest Birthday', () => {
    it('GAP-06: dispatches deleteParticipantReactions to bulk member reactions endpoint', async () => {
      const chatId = goGroupIdToTgId('g_r29_reacts');
      const peerId = goUserIdToTgId('u_spammer');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({ ok: true });

      const res = await dispatchFdbV34Method('deleteParticipantReactions', [{
        chat: { id: chatId },
        peer: { id: peerId },
      }]);
      expect(res).toEqual({ handled: true, value: true });
      expect(apiSpy).toHaveBeenCalledWith(
        '/api/v1/groups/g_r29_reacts/members/u_spammer/reactions',
        { method: 'DELETE' },
      );
    });

    it('GAP-07: round-trips FormattedDate entities with all flags', () => {
      const entities: ApiMessageEntity[] = [{
        type: ApiMessageEntityTypes.FormattedDate,
        offset: 0,
        length: 10,
        date: 1766800000,
        relative: true,
        shortTime: true,
        longDate: true,
        dayOfWeek: true,
      }];
      const serialized = apiEntitiesToServerEntities(entities);
      expect(serialized).toEqual([{
        type: 'formatted_date',
        offset: 0,
        length: 10,
        date: 1766800000,
        relative: true,
        short_time: true,
        long_date: true,
        day_of_week: true,
      }]);
      const restored = serverEntitiesToApiEntities(serialized);
      expect(restored).toEqual(entities);
    });

    it('GAP-08: hydrates, sends, deletes Go message_text group call comments, syncs wrapped WS events, and clears live on revocation', async () => {
      fdbClient.usersByUid.set('u_bob', { uid: 'u_bob', username: 'bob', nickname: 'Bob' });
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          comments: [{
            id: 101,
            call_id: 'call_r29',
            group_id: 'g_r29_call',
            from_uid: 'u_bob',
            from_admin: false,
            message_text: '历史弹幕1',
            created_at: '2026-12-27T10:00:00Z',
          }],
        })
        .mockResolvedValueOnce({
          comment: {
            id: 102,
            call_id: 'call_r29',
            group_id: 'g_r29_call',
            from_uid: 'u_r29_me',
            from_admin: true,
            message_text: '讲得好！',
            created_at: '2026-12-27T10:01:00Z',
          },
        })
        .mockResolvedValueOnce({ ok: true });

      // Hydrate initial comments using exact Go models.GroupCallMessage JSON (message_text, numeric id, RFC3339 created_at)
      const hydrated = await dispatchFdbV34Method('fetchGroupCallComments', [{
        callId: 'call_r29',
        limit: 60,
      }]);
      expect(hydrated.handled).toBe(true);
      expect(apiSpy.mock.calls[0][0]).toBe('/api/v1/group-calls/call_r29/comments?limit=60');
      expect(fdbClient.getGroupCallComments('call_r29')).toHaveLength(1);
      expect(fdbClient.getGroupCallComments('call_r29')[0]).toMatchObject({
        id: '101',
        callId: 'call_r29',
        fromUid: 'u_bob',
        fromName: 'Bob',
        fromAdmin: false,
        text: '历史弹幕1',
        date: 1798365600,
        isEmojiOnly: false,
      });

      const sent = await dispatchFdbV34Method('sendGroupCallMessage', [{
        call: { id: 'call_r29' },
        message: { text: '讲得好！' },
      }]);
      expect(sent.handled).toBe(true);
      expect(apiSpy.mock.calls[1][0]).toBe('/api/v1/group-calls/call_r29/comments');
      expect(fdbClient.getGroupCallComments('call_r29')).toHaveLength(2);
      expect(fdbClient.getGroupCallComments('call_r29')[1]).toMatchObject({
        id: '102',
        fromAdmin: true,
        text: '讲得好！',
        date: 1798365660,
      });

      // Exact Go WS wrapped payload { call_id, group_id, comment: GroupCallMessage }
      (fdbClient as any).handleWSEvent({
        type: 'group_call.comment',
        payload: {
          call_id: 'call_r29',
          group_id: 'g_r29_call',
          comment: {
            id: 103,
            call_id: 'call_r29',
            group_id: 'g_r29_call',
            from_uid: 'u_bob',
            from_admin: false,
            message_text: '👏',
            created_at: '2026-12-27T10:02:00Z',
          },
        },
      });
      expect(fdbClient.getGroupCallComments('call_r29')).toHaveLength(3);
      expect(fdbClient.getGroupCallComments('call_r29')[2]).toMatchObject({
        id: '103',
        text: '👏',
        isEmojiOnly: true,
        date: 1798365720,
      });

      // Re-hydrating older history merges without dropping live WS events
      fdbClient.hydrateGroupCallComments('call_r29', [{
        id: 100,
        call_id: 'call_r29',
        from_uid: 'u_bob',
        message_text: '更早弹幕',
        created_at: '2026-12-27T09:59:00Z',
      }]);
      expect(fdbClient.getGroupCallComments('call_r29').map((c) => c.id)).toEqual(['100', '101', '102', '103']);

      await dispatchFdbV34Method('deleteGroupCallMessages', [{
        call: { id: 'call_r29' },
        messageIds: ['102'],
      }]);
      expect(apiSpy.mock.calls[2][0]).toBe('/api/v1/group-calls/call_r29/comments/102');
      expect(fdbClient.getGroupCallComments('call_r29').map((c) => c.id)).toEqual(['100', '101', '103']);

      // GroupCall.tsx hydrates via fetchGroupCallComments on open
      const groupCallSrc = readSource('components/calls/group/GroupCall.tsx');
      expect(groupCallSrc).toContain("dispatchFdbMethod('fetchGroupCallComments'");

      // Live revocation clears comments immediately
      (fdbClient as any).handleWSEvent({
        type: 'config.updated',
        payload: { features: { allow_group_call_comments: false } },
      });
      expect(fdbClient.getGroupCallComments('call_r29')).toHaveLength(0);
    });

    it('GAP-09: dispatches suggestBirthday, maps suggest_birthday service action, and wires one-click updateBirthday', async () => {
      const userId = goUserIdToTgId('u_friend');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({ ok: true });
      const res = await dispatchFdbV34Method('suggestBirthday', [{
        user: { id: userId },
        birthday: { day: 15, month: 8, year: 1995 },
      }]);
      expect(res).toEqual({ handled: true, value: true });
      expect(apiSpy).toHaveBeenCalledWith(
        '/api/v1/users/u_friend/suggest-birthday',
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ day: 15, month: 8, year: 1995 }),
        }),
      );

      const actionMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_bday_1',
        channel_id: 'u_friend',
        channel_type: 1,
        from_uid: 'u_friend',
        msg_type: 13,
        payload_json: JSON.stringify({ service_action: 'suggest_birthday', birthday: { day: 15, month: 8, year: 1995 } }),
      }, userId, 'u_r29_me');
      expect(actionMsg.content.action).toEqual({
        mediaType: 'action',
        type: 'suggestBirthday',
        birthday: { day: 15, month: 8, year: 1995 },
      });

      const suggestedSrc = readSource('components/middle/message/actions/SuggestedBirthday.tsx');
      expect(suggestedSrc).toContain("updateBirthday({ birthday, successMessage: '已采纳好友建议的生日' })");
    });
  });

  describe('8. GAP-17: Private AI Tooling Gating + Zero Premium/Cocoon Leaks', () => {
    it('blocks all AI endpoints when allow_ai_tools=false and executes full CRUD/summarize/compose when enabled', async () => {
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch');

      // Default OFF -> zero HTTP requests
      const blockedSummary = await dispatchFdbV34Method('fetchMessageSummary', [{ chat: { id: '1' }, id: 10, text: 'hello' }]);
      expect(blockedSummary).toEqual({ handled: true, value: undefined });
      const blockedCompose = await dispatchFdbV34Method('composeMessageWithAI', [{ text: { text: 'hello' } }]);
      expect(blockedCompose).toEqual({ handled: true, value: { error: 'aiError' } });
      expect(apiSpy).not.toHaveBeenCalled();

      // Enable both allow_ai_tools & ai_compose_enabled
      fdbFeatureFlags.applyServerSettings({
        ai_api_configured: true,
        ai_compose_enabled: true,
        features: { allow_ai_tools: true },
      });

      const chatId = goGroupIdToTgId('g_r29_ai');
      apiSpy
        .mockResolvedValueOnce({ summary: '这是一段简洁摘要。' })
        .mockResolvedValueOnce({ result_text: '润色后的正式文案' })
        .mockResolvedValueOnce({ result_text: '按ID改写' })
        .mockResolvedValueOnce({ result_text: '按Slug改写' })
        .mockResolvedValueOnce({ result_text: '按自定义提示词改写' })
        .mockResolvedValueOnce({ result_text: '富文本默认风格' })
        .mockResolvedValueOnce({ result_text: '富文本ID风格' })
        .mockResolvedValueOnce({ result_text: '富文本Slug风格' })
        .mockResolvedValueOnce({ result_text: '富文本单次风格' })
        .mockRejectedValueOnce(new FdbApiError('rate limited', 429, 'RATE_LIMIT'))
        .mockResolvedValueOnce({ tones: [{ id: 1, slug: 'pro', title: '专业', prompt: '正式专业', emoji_id: 0 }] })
        .mockResolvedValueOnce({ tones: [{ id: 1, slug: 'tone_abc123', title: '共享风格', prompt: '共享提示', emoji_id: 0 }] })
        .mockResolvedValueOnce({ from: '原始文本', to: '改写示例文本', num: 1 })
        .mockResolvedValueOnce({ tone: { id: 2, slug: 'warm', title: '温和', prompt: '温和友好', emoji_id: 0 } })
        .mockResolvedValueOnce({ tone: { id: 2, slug: 'warm', title: '温和v2', prompt: '温和友好', emoji_id: 0 } })
        .mockResolvedValueOnce({ tone: { id: 2, slug: 'warm', title: '温和v2', prompt: '温和友好', emoji_id: 0, display_author: false } })
        .mockResolvedValueOnce({ ok: true })
        .mockRejectedValueOnce(new FdbApiError('forbidden', 403, 'FORBIDDEN'))
        .mockResolvedValueOnce({ ok: true })
        .mockResolvedValueOnce({ ok: true })
        .mockResolvedValueOnce({ ok: true });

      const summary = await dispatchFdbV34Method('fetchMessageSummary', [{ chat: { id: chatId }, id: 1, text: '长文本' }]);
      expect(summary.value).toEqual({ text: '这是一段简洁摘要。' });

      // ALL 4 ApiInputAiComposeTone variants send FLAT canonical JSON keys (NEVER object `tone`!)
      const toneVariants: Array<{ input: any; expectBody: Record<string, any> }> = [
        { input: { type: 'default', tone: 'formal' }, expectBody: { tone: 'formal' } },
        { input: { type: 'id', id: '42', accessHash: '42' }, expectBody: { tone_id: 42 } },
        { input: { type: 'slug', slug: 'tone_abc123' }, expectBody: { tone_slug: 'tone_abc123' } },
        { input: { type: 'singleUse', customPrompt: '用专业商务口吻重写' }, expectBody: { custom_prompt: '用专业商务口吻重写' } },
      ];

      for (const variant of toneVariants) {
        const res = await dispatchFdbV34Method('composeMessageWithAI', [{
          text: { text: '草稿' },
          shouldProofread: true,
          tone: variant.input,
        }]);
        expect(res.value?.result?.resultText?.text).toBeTruthy();
        const body = JSON.parse(String(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][1]?.body || '{}'));
        expect(typeof body.tone).not.toBe('object');
        for (const [k, v] of Object.entries(variant.expectBody)) {
          expect(body[k]).toBe(v);
        }
        for (const absentKey of ['tone', 'tone_id', 'tone_slug', 'custom_prompt']) {
          if (!(absentKey in variant.expectBody)) {
            expect(body[absentKey]).toBeUndefined();
          }
        }
      }

      // Same flat canonical keys for composeRichMessageWithAI across ALL 4 tone variants
      for (const variant of toneVariants) {
        const res = await dispatchFdbV34Method('composeRichMessageWithAI', [{
          text: { blocks: [{ type: 'paragraph', text: { type: 'plain', text: '富文本草稿' } }] },
          tone: variant.input,
        }]);
        expect(res.value?.result?.blocks?.[0]?.text?.text).toBeTruthy();
        const body = JSON.parse(String(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][1]?.body || '{}'));
        expect(typeof body.tone).not.toBe('object');
        for (const [k, v] of Object.entries(variant.expectBody)) {
          expect(body[k]).toBe(v);
        }
        for (const absentKey of ['tone', 'tone_id', 'tone_slug', 'custom_prompt']) {
          if (!(absentKey in variant.expectBody)) {
            expect(body[absentKey]).toBeUndefined();
          }
        }
      }

      const rateLimited = await dispatchFdbV34Method('composeMessageWithAI', [{ text: { text: '超频' } }]);
      expect(rateLimited.value?.error).toBe('floodPremium');

      const tones = await dispatchFdbV34Method('fetchAiComposeTones', [{}]);
      expect(tones.value.tones).toHaveLength(1);

      const fetchedBySlug = await dispatchFdbV34Method('fetchAiTone', [{ tone: { type: 'slug', slug: 'tone_abc123' } }]);
      expect(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][0]).toBe('/api/v1/ai/tones?slug=tone_abc123');
      expect(fetchedBySlug.value.tones).toHaveLength(1);

      const example = await dispatchFdbV34Method('fetchAiToneExample', [{ tone: { type: 'slug', slug: 'tone_abc123' }, num: 1 }]);
      expect(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][0]).toBe('/api/v1/ai/tones/tone_abc123/example?num=1');
      expect(example.value).toEqual({ from: { text: '原始文本' }, to: { text: '改写示例文本' } });

      const created = await dispatchFdbV34Method('createAiTone', [{ title: '温和', prompt: '温和友好', emojiId: '0' }]);
      expect(created.value?.id).toBe('2');

      // Title-only partial update omits emoji_id and display_author
      const updatedTitleOnly = await dispatchFdbV34Method('updateAiTone', [{ tone: { type: 'id', id: '2' }, title: '温和v2' }]);
      expect(updatedTitleOnly.value?.title).toBe('温和v2');
      const titleOnlyPatch = JSON.parse(String(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][1]?.body || '{}'));
      expect(titleOnlyPatch).toEqual({ title: '温和v2' });
      expect('emoji_id' in titleOnlyPatch).toBe(false);
      expect('display_author' in titleOnlyPatch).toBe(false);

      // Explicit shouldDisplayAuthor: false sends display_author: false
      await dispatchFdbV34Method('updateAiTone', [{ tone: { type: 'id', id: '2' }, shouldDisplayAuthor: false }]);
      const hideAuthorPatch = JSON.parse(String(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][1]?.body || '{}'));
      expect(hideAuthorPatch).toEqual({ display_author: false });

      // saveAiTone sends PATCH { save: true }, returns false on HTTP error, and PATCH { unsave: true } on unsave: true (WEB-P1-13)
      const savedToneOk = await dispatchFdbV34Method('saveAiTone', [{ tone: { type: 'slug', slug: 'tone_abc123' } }]);
      expect(savedToneOk.value).toBe(true);
      expect(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][0]).toBe('/api/v1/ai/tones/tone_abc123');
      expect(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][1]).toEqual({
        method: 'PATCH',
        body: JSON.stringify({ save: true }),
      });

      const savedToneErr = await dispatchFdbV34Method('saveAiTone', [{ tone: { type: 'slug', slug: 'tone_abc123' } }]);
      expect(savedToneErr.value).toBe(false);

      const unsavedToneOk = await dispatchFdbV34Method('saveAiTone', [{ tone: { type: 'slug', slug: 'tone_abc123' }, unsave: true }]);
      expect(unsavedToneOk.value).toBe(true);
      expect(apiSpy.mock.calls[apiSpy.mock.calls.length - 1][1]).toEqual({
        method: 'PATCH',
        body: JSON.stringify({ unsave: true }),
      });

      const deleted = await dispatchFdbV34Method('deleteAiTone', [{ tone: { type: 'id', id: '2' } }]);
      expect(deleted.value).toBe(true);

      const styled = await dispatchFdbV34Method('setAiChatStyle', [{ peer: { id: chatId }, style: { isEmojify: true } }]);
      expect(styled.value).toBe(true);
    });

    it('scrubs residual openPremiumModal, openCocoonModal, COCOON_EMOJI_ID, and legacy AI brand domains across UI & localization', () => {
      const aiSharedSrc = readSource('components/middle/composer/AiMessageEditorModal/AiEditorShared.tsx');
      const aiModalSrc = readSource('components/middle/composer/AiMessageEditorModal/AiMessageEditorModal.tsx');
      const aiToneEditorSrc = readSource('components/middle/composer/AiMessageEditorModal/AiToneEditorModal.tsx');
      const aiActionsSrc = readSource('global/actions/api/ai.ts');
      const headerSrc = readSource('components/middle/HeaderActions.tsx');
      const miscUiSrc = readSource('global/actions/ui/misc.ts');
      const composerSrc = readSource('components/common/Composer.tsx');
      const fallbackStrings = readSource('assets/localization/fallback.strings').toLowerCase();
      const zhHansSrc = readSource('api/fadianbao/zhHansPack.ts').toLowerCase();

      const legacyDomain = ['cocoon', 'org'].join('.');
      const legacyHandle = `${'@'}cocoon`;
      const legacyPath = '/cocoon';

      expect(aiSharedSrc).not.toContain('openPremiumModal');
      expect(aiSharedSrc).not.toContain('TelegramPremium');
      expect(aiModalSrc).not.toContain('openCocoonModal');
      expect(aiModalSrc).toContain('isAiComposeEnabled');
      expect(aiToneEditorSrc).toContain('shouldDisplayAuthor: Boolean(shouldDisplayAuthor)');
      expect(aiToneEditorSrc).not.toContain('shouldDisplayAuthor: shouldDisplayAuthor || undefined');
      expect(aiActionsSrc).not.toContain('openPremiumModal');
      expect(headerSrc).not.toContain('openCocoonModal');
      expect(headerSrc).not.toContain('COCOON_EMOJI_ID');
      expect(miscUiSrc).not.toContain('isCocoonModalOpen: true');
      expect(composerSrc).toContain('fdbFlags.isAiComposeEnabled()');
      expect(fallbackStrings).not.toContain(legacyDomain);
      expect(fallbackStrings).not.toContain(legacyHandle);
      expect(fallbackStrings).not.toContain(legacyPath);
      expect(zhHansSrc).not.toContain(legacyDomain);
      expect(zhHansSrc).not.toContain(legacyHandle);
      expect(zhHansSrc).not.toContain(legacyPath);
    });
  });

  describe('9. telegram-tt 13.0.7 Four Stability Patches', () => {
    it('① c777a3c2: createMessageStore & mergeGlobalDiff sanitize missing chat stores and malformed partial messages', () => {
      const store = createMessageStore();
      expect(store).toEqual({
        byId: {},
        ephemeralById: {},
        anchoredById: {},
        threadsById: {},
        summaryById: {},
      });

      const fullMessage: ApiMessage = {
        id: 101,
        chatId: '-1001',
        content: { text: { text: '完整消息' } },
        date: 1766800000,
        isOutgoing: true,
      };
      const oldGlobal = {
        messages: {
          byChatId: {
            '-1001': {
              ...createMessageStore(),
              byId: { 101: fullMessage },
            },
          },
        },
      } as any;

      // Diff contains: (a) a partial patch for missing msg 999 in existing chat -1001,
      // and (b) a partial patch for a brand-new chat -2002 missing store sections!
      const merged = mergeGlobalDiff(oldGlobal, {
        messages: {
          byChatId: {
            '-1001': {
              byId: {
                999: { viewsCount: 42 },
              },
            },
            '-2002': {
              byId: {
                555: { isEdited: true },
                556: { id: 556, chatId: '-2002', content: { text: { text: 'OK' } }, date: 1766800001, isOutgoing: false },
              },
            },
          },
        },
      });

      // Valid messages kept, malformed partial messages stripped, missing sections initialized
      expect(merged.messages.byChatId['-1001'].byId[101]).toEqual(fullMessage);
      expect(merged.messages.byChatId['-1001'].byId[999]).toBeUndefined();
      expect(merged.messages.byChatId['-2002'].threadsById).toEqual({});
      expect(merged.messages.byChatId['-2002'].ephemeralById).toEqual({});
      expect(merged.messages.byChatId['-2002'].anchoredById).toEqual({});
      expect(merged.messages.byChatId['-2002'].summaryById).toEqual({});
      expect(merged.messages.byChatId['-2002'].byId[555]).toBeUndefined();
      expect(merged.messages.byChatId['-2002'].byId[556]?.content?.text?.text).toBe('OK');
    });

    it('② f46bd8e2: useWebAppMediaAccess checks revocation before pending request guard and contains zero t.me leaks', () => {
      const hookSrc = readSource('components/modals/browser/hooks/useWebAppMediaAccess.ts');
      const revokedIdx = hookSrc.indexOf('const revokedKinds =');
      const pendingIdx = hookSrc.indexOf('if (isRequestPendingRef.current) {');
      expect(revokedIdx).toBeGreaterThan(0);
      expect(pendingIdx).toBeGreaterThan(revokedIdx);
      expect(hookSrc).toContain('forceReloadFrame(webApp.url)');
      expect(hookSrc).not.toContain('t.me');
      expect(hookSrc).not.toContain('TME_LINK_PREFIX');
    });

    it('③ bed73e85: selectCanSetVideoCover allows supergroups in addition to channels, self, and bots', () => {
      const global = {
        currentUserId: '100',
        chats: {
          byId: {
            '-10010': { id: '-10010', type: 'chatTypeSuperGroup' },
            '-10020': { id: '-10020', type: 'chatTypeChannel' },
            '200': { id: '200', type: 'chatTypePrivate' },
          },
        },
        users: {
          byId: {
            200: { id: '200', type: 'userTypeRegular' },
            300: { id: '300', type: 'userTypeBot' },
          },
        },
      } as any;

      expect(selectCanSetVideoCover(global, '-10010')).toBe(true);
      expect(selectCanSetVideoCover(global, '-10020')).toBe(true);
      expect(selectCanSetVideoCover(global, '100')).toBe(true);
      expect(selectCanSetVideoCover(global, '300')).toBe(true);
      expect(selectCanSetVideoCover(global, '200')).toBe(false);
    });

    it('④ 86539268: LONG_TAP_DURATION_MS is raised to 400ms to prevent context-menu misclicks', () => {
      expect(LONG_TAP_DURATION_MS).toBe(400);
    });
  });
});
