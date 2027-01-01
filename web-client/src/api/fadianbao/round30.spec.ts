import { readFileSync } from 'node:fs';
import path from 'node:path';
import {
  afterEach, beforeEach, describe, expect, it, vi,
} from 'vitest';

import type { ApiAttachment, ApiChat, ApiMessage, ApiUpdate } from '../types';
import { ApiMediaFormat } from '../types';
import requestActionTimeout from '../../util/requestActionTimeout';
import { FDB_CLIENT_VERSION } from './appUpdater';
import { FdbApiError, fdbClient } from './client';
import { DEFAULT_FDB_FEATURE_FLAGS, fdbFeatureFlags } from './featureFlags';
import { goGroupIdToTgId, goMsgIdToTgNum, goUserIdToTgId } from './idMap';
import { mediaUrlRegistry, registerMediaUrl } from './mappers';
import { dispatchFdbMethod, normalizeDownloadMediaUrl } from './methods';
import { dispatchFdbV34Method } from './methodsV34';

const REPO_ROOT = path.resolve(__dirname, '../../../..');
const VERSION_MANIFEST_PATH = path.resolve(__dirname, '../../../public/fdb-version.json');
const ADMIN_POLICIES_PATH = path.join(REPO_ROOT, 'admin-web/src/pages/PoliciesAndOpsPages.tsx');
const ADMIN_API_PATH = path.join(REPO_ROOT, 'admin-web/src/api.ts');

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

function enableAiTools() {
  fdbFeatureFlags.applyServerSettings({
    admin_bypass_flags: false,
    is_admin: false,
    ai_api_configured: true,
    ai_compose_enabled: true,
    features: {
      ...DEFAULT_FDB_FEATURE_FLAGS,
      allow_ai_tools: true,
    },
  });
}

describe('Round 30 Web A & Admin Console Deep Bug & Official Parity Suite (v4.6.23)', () => {
  let emittedUpdates: ApiUpdate[] = [];

  beforeEach(() => {
    resetFlagsToDefaults();
    emittedUpdates = [];
    vi.spyOn(fdbClient, 'emit').mockImplementation((u: ApiUpdate) => {
      emittedUpdates.push(u);
    });
    fdbClient.currentUser = {
      uid: 'u_r30_me',
      fdb_id: 300001,
      username: 'r30me',
      nickname: 'R30 Me',
      role: 'member',
    };
    fdbClient.sessionId = 'sess_r30_local';
    fdbClient.token = 'jwt_r30_test';
    fdbClient.clearPending2FA();
    fdbClient.groupsById.clear();
    fdbClient.usersByUid.clear();
    fdbClient.messagesByChatTgId.clear();
    fdbClient.aiStylesByChatId.clear();
    mediaUrlRegistry.clear();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    fdbClient.clearPending2FA();
    resetFlagsToDefaults();
  });

  describe('WEB-P0-1: fetchConfig expiresAt & requestActionTimeout NaN guard', () => {
    it('returns valid ApiConfig with future expiresAt from fetchConfig, separate from fetchAppConfig', async () => {
      const nowSec = Math.floor(Date.now() / 1000);
      const cfg = await dispatchFdbMethod('fetchConfig', []);
      expect(cfg).toBeDefined();
      expect(Number.isFinite(cfg.expiresAt)).toBe(true);
      expect(cfg.expiresAt).toBeGreaterThanOrEqual(nowSec + 3500);
      expect(cfg.expiresAt).toBeLessThanOrEqual(nowSec + 3700);
      expect(cfg.maxMessageLength).toBe(4096);
      expect(cfg.maxGroupSize).toBeGreaterThan(0);

      const appCfg = await dispatchFdbMethod('fetchAppConfig', []);
      expect(appCfg).toBeDefined();
      expect(appCfg.pollMaxAnswers).toBe(12);
      expect((appCfg as any).expiresAt).toBeUndefined();
    });

    it('guards requestActionTimeout against NaN, Infinity, 0, and negative delays', () => {
      const setTimeoutSpy = vi.spyOn(window, 'setTimeout');
      requestActionTimeout({ action: 'loadConfig', payload: undefined }, Number.NaN);
      requestActionTimeout({ action: 'loadConfig', payload: undefined }, Number.POSITIVE_INFINITY);
      requestActionTimeout({ action: 'loadConfig', payload: undefined }, 0);
      requestActionTimeout({ action: 'loadConfig', payload: undefined }, -500);
      expect(setTimeoutSpy).not.toHaveBeenCalled();

      requestActionTimeout({ action: 'loadConfig', payload: undefined }, 60_000);
      expect(setTimeoutSpy).toHaveBeenCalledTimes(1);
      expect(setTimeoutSpy.mock.calls[0][1]).toBe(60_000);
      // Clean up scheduled timer
      requestActionTimeout({ action: 'loadConfig', payload: undefined }, 0);
    });
  });

  describe('WEB-P0-2: sendPollVote & closePoll pollId resolution', () => {
    it('resolves pollId from cached message when caller only passes { chat, messageId, options } and emits updateMessagePoll', async () => {
      const chatId = goGroupIdToTgId('g_r30_poll');
      const msgId = 701;
      const pollId = 'poll_r30_001';
      fdbClient.messagesByChatTgId.set(chatId, new Map([[msgId, {
        id: msgId,
        chatId,
        date: 1735000000,
        isOutgoing: true,
        content: { pollId },
      } as ApiMessage]]));

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        poll: {
          poll_id: pollId,
          question: 'Lunch?',
          options: [
            { text: 'Noodles', vote_count: 1, voter_uids: ['u_r30_me'] },
            { text: 'Rice', vote_count: 0, voter_uids: [] },
          ],
          total_voters: 1,
          my_votes: [0],
          is_closed: false,
        },
      });

      const ok = await dispatchFdbMethod('sendPollVote', [{
        chat: { id: chatId } as ApiChat,
        messageId: msgId,
        options: ['0'],
      }]);

      expect(ok).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/polls/${pollId}/vote`,
        expect.objectContaining({
          method: 'POST',
          body: JSON.stringify({ option_indices: [0], option_indexes: [0] }),
        }),
      );
      const pollUpdate = emittedUpdates.find((u) => u['@type'] === 'updateMessagePoll');
      expect(pollUpdate).toBeDefined();
      expect((pollUpdate as any).pollId).toBe(pollId);
    });

    it('also resolves pollId from cached message in closePoll', async () => {
      const chatId = goGroupIdToTgId('g_r30_poll2');
      const msgId = 702;
      const pollId = 'poll_r30_002';
      fdbClient.messagesByChatTgId.set(chatId, new Map([[msgId, {
        id: msgId,
        chatId,
        date: 1735000000,
        isOutgoing: true,
        content: { pollId },
      } as ApiMessage]]));

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        poll: {
          poll_id: pollId,
          question: 'Closed?',
          options: [{ text: 'Yes', vote_count: 1 }],
          total_voters: 1,
          is_closed: true,
        },
      });

      const ok = await dispatchFdbMethod('closePoll', [{ chat: { id: chatId }, messageId: msgId }]);
      expect(ok).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith(`/api/v1/polls/${pollId}/close`, { method: 'POST' });
    });
  });

  describe('WEB-P0-3: checkChatInvite { invite } wrapper and already-joined { chat, users }', () => {
    it('wraps unjoined invite preview in { invite: { ... } }', async () => {
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        group: {
          group_id: 'g_r30_inv_preview',
          name: 'R30 Preview Group',
          description: 'About preview',
          kind: 'group',
          member_count: 42,
          request_needed: true,
        },
      });

      const result = await dispatchFdbMethod('checkChatInvite', ['inv_slug_abc']);
      expect(result).toBeDefined();
      expect(result.invite).toBeDefined();
      expect(result.invite.title).toBe('R30 Preview Group');
      expect(result.invite.about).toBe('About preview');
      expect(result.invite.participantsCount).toBe(42);
      expect(result.invite.isSupergroup).toBe(true);
      expect(result.invite.isChannel).toBe(false);
      expect(result.invite.isRequestNeeded).toBe(true);
      expect(result.chat).toBeUndefined();
    });

    it('returns { chat, users: [] } when user is already a member', async () => {
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        already_member: true,
        group: {
          group_id: 'g_r30_joined',
          name: 'Already Joined',
          kind: 'group',
          member_count: 5,
          my_role: 'member',
        },
      });

      const result = await dispatchFdbMethod('checkChatInvite', [{ hash: 'https://host/join/slug_joined' }]);
      expect(result.chat).toBeDefined();
      expect(result.chat.id).toBe(goGroupIdToTgId('g_r30_joined'));
      expect(result.users).toEqual([]);
      expect(result.invite).toBeUndefined();
    });
  });

  describe('WEB-P0-4: editExportedChatInvite returns { oldInvite, newInvite }', () => {
    it('returns { oldInvite, newInvite } after PATCH /api/v1/groups/{id}/invites/{slug}', async () => {
      const groupId = 'g_r30_edit_inv';
      const chatId = goGroupIdToTgId(groupId);
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        invite: {
          slug: 'inv_xyz999',
          creator_uid: 'u_r30_me',
          title: 'VIP Link',
          usage_limit: 50,
          usage_count: 3,
          request_needed: true,
          is_revoked: true,
          created_at: '2026-12-29T00:00:00Z',
        },
      });

      const result = await dispatchFdbMethod('editExportedChatInvite', [{
        peer: { id: chatId },
        link: 'https://im.example.com/join/inv_xyz999',
        title: 'VIP Link',
        usageLimit: 50,
        isRequestNeeded: true,
        isRevoked: true,
      }]);

      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/groups/${groupId}/invites/inv_xyz999`,
        expect.objectContaining({ method: 'PATCH' }),
      );
      expect(result).toBeDefined();
      expect(result.oldInvite.link).toBe('https://im.example.com/join/inv_xyz999');
      expect(result.newInvite.title).toBe('VIP Link');
      expect(result.newInvite.isRevoked).toBe(true);
      expect(result.newInvite.adminId).toBe(goUserIdToTgId('u_r30_me', 300001));
    });
  });

  describe('WEB-P0-5: fetchPinnedDialogs returns { dialogIds, chats, users, messages }', () => {
    it('returns full dialogIds, chats, users, and messages collections for pinned dialogs', async () => {
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        dialogs: [
          {
            channel_id: 'g_r30_pin1',
            channel_type: 2,
            is_pinned: true,
            group: { group_id: 'g_r30_pin1', name: 'Pinned Group', kind: 'group', member_count: 10 },
            last_message: {
              message_id: 'm_pin_g1',
              from_uid: 'u_r30_me',
              channel_id: 'g_r30_pin1',
              channel_type: 2,
              payload_json: JSON.stringify({ type: 1, text: 'Hello pinned group' }),
              created_at: '2026-12-29T05:00:00Z',
            },
          },
          {
            channel_id: 'u_r30_bob',
            channel_type: 1,
            is_pinned: true,
            peer_user: { uid: 'u_r30_bob', fdb_id: 300002, username: 'bob', nickname: 'Bob', role: 'member' },
          },
          {
            channel_id: 'u_r30_unpinned',
            channel_type: 1,
            is_pinned: false,
            peer_user: { uid: 'u_r30_unpinned', username: 'unpinned', nickname: 'Unpinned', role: 'member' },
          },
        ],
      });

      const res = await dispatchFdbMethod('fetchPinnedDialogs', [{ listType: 'active' }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/dialogs?archived=false&limit=50');
      expect(res.dialogIds).toEqual([
        goGroupIdToTgId('g_r30_pin1'),
        goUserIdToTgId('u_r30_bob', 300002),
      ]);
      expect(res.chats).toHaveLength(2);
      expect(res.users).toHaveLength(1);
      expect(res.users[0].id).toBe(goUserIdToTgId('u_r30_bob', 300002));
      expect(res.messages).toHaveLength(1);
      expect(res.messages[0].content.text?.text).toBe('Hello pinned group');
    });
  });

  describe('WEB-P0-6: 2FA Settings (/api/v1/account/2fa), Login Challenge (/api/v1/auth/2fa/verify), and fetchFutureCreatorAfterLeave', () => {
    it('wires getPasswordInfo, checkPassword, updatePassword, and clearPassword to /api/v1/account/2fa', async () => {
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({ enabled: true, hint: 'my cloud hint' })
        .mockResolvedValueOnce({ ok: true })
        .mockResolvedValueOnce({ enabled: true, hint: 'new hint' })
        .mockResolvedValueOnce({ enabled: false, hint: '' })
        .mockRejectedValueOnce(new FdbApiError('PASSWORD_HASH_INVALID', 400, 'PASSWORD_HASH_INVALID'));

      const info = await dispatchFdbV34Method('getPasswordInfo', []);
      expect(info.handled).toBe(true);
      expect(info.value).toEqual({
        hasPassword: true,
        hint: 'my cloud hint',
        hasRecovery: false,
        noRecoveryEmail: true,
      });
      expect(apiSpy.mock.calls[0][0]).toBe('/api/v1/account/2fa');

      const checked = await dispatchFdbV34Method('checkPassword', ['oldSecret']);
      expect(checked.value).toBe(true);
      expect(apiSpy.mock.calls[1]).toEqual([
        '/api/v1/account/2fa',
        {
          method: 'POST',
          body: JSON.stringify({ current_password: 'oldSecret', check_only: true }),
        },
      ]);

      const updated = await dispatchFdbV34Method('updatePassword', ['oldSecret', 'newSecret123', 'new hint']);
      expect(updated.value).toBe(true);
      expect(apiSpy.mock.calls[2]).toEqual([
        '/api/v1/account/2fa',
        {
          method: 'POST',
          body: JSON.stringify({
            current_password: 'oldSecret',
            new_password: 'newSecret123',
            hint: 'new hint',
            disable: false,
          }),
        },
      ]);

      const cleared = await dispatchFdbV34Method('clearPassword', ['newSecret123']);
      expect(cleared.value).toBe(true);
      expect(apiSpy.mock.calls[3]).toEqual([
        '/api/v1/account/2fa',
        {
          method: 'POST',
          body: JSON.stringify({ current_password: 'newSecret123', disable: true }),
        },
      ]);

      const badCheck = await dispatchFdbV34Method('checkPassword', ['wrong']);
      expect(badCheck.value).toBe(false);
      expect(emittedUpdates.some((u) => (
        u['@type'] === 'updateTwoFaError' && (u as any).messageKey?.key === 'ErrorIncorrectPassword'
      ))).toBe(true);
    });

    it('transitions login/SMS/QR to authorizationStateWaitPassword on 401 SESSION_PASSWORD_NEEDED and completes via /api/v1/auth/2fa/verify', async () => {
      const challengeErr = new FdbApiError('SESSION_PASSWORD_NEEDED', 401, 'SESSION_PASSWORD_NEEDED', {
        error: 'SESSION_PASSWORD_NEEDED',
        code: 'SESSION_PASSWORD_NEEDED',
        two_fa_required: true,
        pending_token: 'ptok_r30_abc',
        hint: 'birthday year',
      });
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockRejectedValueOnce(challengeErr)
        .mockRejectedValueOnce(new FdbApiError('PASSWORD_HASH_INVALID', 400, 'PASSWORD_HASH_INVALID'))
        .mockResolvedValueOnce({
          token: 'jwt_verified_2fa',
          session_id: 'sess_2fa_ok',
          user: { uid: 'u_r30_2fa', username: 'alice2fa', nickname: 'Alice 2FA', role: 'member' },
        });
      vi.spyOn(fdbClient as any, 'finishAuthenticatedBootstrap').mockImplementation(() => {});

      await expect(fdbClient.login({ username: 'alice2fa', password: 'loginPass' }))
        .rejects.toMatchObject({ code: 'SESSION_PASSWORD_NEEDED', status: 401 });

      expect(fdbClient.pending2FAToken).toBe('ptok_r30_abc');
      expect(fdbClient.pending2FAHint).toBe('birthday year');
      expect(emittedUpdates.some((u) => (
        u['@type'] === 'updateAuthorizationState'
        && u.authorizationState === 'authorizationStateWaitPassword'
        && u.hint === 'birthday year'
      ))).toBe(true);

      // Wrong 2FA password via provideAuthPassword emits updateAuthorizationError and returns false
      const wrongRes = await dispatchFdbMethod('provideAuthPassword', ['wrong2fa']);
      expect(wrongRes).toBe(false);
      expect(emittedUpdates.some((u) => u['@type'] === 'updateAuthorizationError')).toBe(true);

      // Correct 2FA password succeeds via POST /api/v1/auth/2fa/verify
      const okRes = await dispatchFdbMethod('provideAuthPassword', ['correct2fa']);
      expect(okRes).toBe(true);
      expect(apiSpy.mock.calls[2][0]).toBe('/api/v1/auth/2fa/verify');
      const verifyBody = JSON.parse(String(apiSpy.mock.calls[2][1]?.body || '{}'));
      expect(verifyBody.pending_token).toBe('ptok_r30_abc');
      expect(verifyBody.password).toBe('correct2fa');
      expect(fdbClient.pending2FAToken).toBe('');
      expect(fdbClient.token).toBe('jwt_verified_2fa');
    });

    it('handles 2FA challenge in SMS login and QR status polling', async () => {
      const challengeErr = new FdbApiError('SESSION_PASSWORD_NEEDED', 401, 'SESSION_PASSWORD_NEEDED', {
        code: 'SESSION_PASSWORD_NEEDED',
        two_fa_required: true,
        pending_token: 'ptok_sms_qr',
        hint: 'sms hint',
      });
      vi.spyOn(fdbClient, 'apiFetch')
        .mockRejectedValueOnce(challengeErr)
        .mockRejectedValueOnce(challengeErr);

      await expect(fdbClient.smsLoginOrRegister({ phone: '13800138000', code: '123456' }))
        .rejects.toMatchObject({ code: 'SESSION_PASSWORD_NEEDED' });
      expect(fdbClient.pending2FAToken).toBe('ptok_sms_qr');

      const qrRes = await fdbClient.pollQrLoginStatus('qr_tok_1');
      expect(qrRes).toEqual({
        status: 'two_fa_required',
        pendingToken: 'ptok_sms_qr',
        hint: 'sms hint',
      });
    });

    it('implements fetchFutureCreatorAfterLeave via GET /api/v1/groups/{id}/future-creator', async () => {
      const groupId = 'g_r30_future';
      const chatId = goGroupIdToTgId(groupId);
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        user: {
          uid: 'u_r30_heir',
          fdb_id: 300099,
          username: 'heir_admin',
          nickname: 'Heir Admin',
          role: 'member',
        },
      });

      const heir = await dispatchFdbMethod('fetchFutureCreatorAfterLeave', [{ chat: { id: chatId } }]);
      expect(apiSpy).toHaveBeenCalledWith(`/api/v1/groups/${groupId}/future-creator`);
      expect(heir).toBeDefined();
      expect(heir.id).toBe(goUserIdToTgId('u_r30_heir', 300099));
      expect(heir.firstName).toBe('Heir Admin');
    });
  });

  describe('WEB-P0-7: Secondary-tab SW /progressive/ and /download/ URL normalization in downloadMedia', () => {
    it('strips /progressive/ and /download/ prefixes, decodes hash, preserves ?size=, and strips SW params', () => {
      expect(normalizeDownloadMediaUrl('https://im.example.com/progressive/document12345?account=1&start=0&end=524287'))
        .toBe('document12345');
      expect(normalizeDownloadMediaUrl('https://im.example.com/progressive/photo42%3Fsize%3Du?account=2&start=0'))
        .toBe('photo42?size=u');
      expect(normalizeDownloadMediaUrl('https://im.example.com/progressive/photo42?size=m&account=1'))
        .toBe('photo42?size=m');
      expect(normalizeDownloadMediaUrl('https://im.example.com/download/document99?fileName=report.pdf&account=1'))
        .toBe('document99');
      expect(normalizeDownloadMediaUrl('document12345?size=x')).toBe('document12345?size=x');
    });

    it('resolves secondary-tab /progressive/ URL against mediaUrlRegistry in downloadMedia', async () => {
      registerMediaUrl('document98765', 'https://cdn.example.com/media/video.mp4', 'video/mp4');
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
        new Response(new Uint8Array([0, 0, 0, 24, 102, 116, 121, 112]), {
          status: 206,
          headers: {
            'Content-Type': 'video/mp4',
            'Content-Range': 'bytes 0-7/1024',
          },
        }),
      );

      const res = await dispatchFdbMethod('downloadMedia', [{
        url: 'https://im.example.com/progressive/document98765?account=1&start=0&end=7',
        mediaFormat: ApiMediaFormat.Progressive,
        start: 0,
        end: 7,
      }]);

      expect(fetchSpy).toHaveBeenCalledTimes(1);
      expect(String(fetchSpy.mock.calls[0][0])).toBe('https://cdn.example.com/media/video.mp4');
      expect(res).toBeDefined();
      expect(res.mimeType).toBe('video/mp4');
      expect(res.fullSize).toBe(1024);
    });
  });

  describe('WEB-P1-1..14: All Positional/Key Adapter Fixes, Auto-Delete TTL, AI Save/Unsave, and fetchChat', () => {
    it('WEB-P1-1 & WEB-P1-2: addChatMembers, updateChatTitle, updateChatAbout accept positional arguments', async () => {
      const groupId = 'g_r30_pos';
      const chatId = goGroupIdToTgId(groupId);
      const bobTgId = goUserIdToTgId('u_r30_bob');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({
        group: { group_id: groupId, name: 'New Title', description: 'New About', kind: 'group' },
      });

      await dispatchFdbMethod('addChatMembers', [{ id: chatId }, [{ id: bobTgId }]]);
      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/groups/${groupId}/members`,
        { method: 'POST', body: JSON.stringify({ member_uids: ['u_r30_bob'] }) },
      );

      await dispatchFdbMethod('updateChatTitle', [{ id: chatId }, 'New Title']);
      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/groups/${groupId}/settings`,
        { method: 'PATCH', body: JSON.stringify({ name: 'New Title' }) },
      );

      await dispatchFdbMethod('updateChatAbout', [{ id: chatId }, 'New About']);
      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/groups/${groupId}/settings`,
        { method: 'PATCH', body: JSON.stringify({ description: 'New About' }) },
      );
    });

    it('WEB-P1-3: updateProfilePhoto & deleteProfilePhotos accept positional arguments', async () => {
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ avatar_url: '/media/a.jpg' });

      await dispatchFdbMethod('updateProfilePhoto', [{ id: 'ph_101' }, false]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/users/u_r30_me/photos/ph_101/primary', { method: 'PUT' });

      await dispatchFdbMethod('deleteProfilePhotos', [[{ id: 'ph_102' }]]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/users/u_r30_me/photos/ph_102', { method: 'DELETE' });
    });

    it('WEB-P1-4 & WEB-P1-5: faveSticker handles unfave:true and fetchStickers reads stickerSetInfo', async () => {
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({});

      await dispatchFdbMethod('faveSticker', [{ sticker: { id: 'st_99', emoji: '😀' }, unfave: true }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/stickers/user/fave/st_99', { method: 'DELETE' });

      const setRes = await dispatchFdbMethod('fetchStickers', [{
        stickerSetInfo: { shortName: 'fdb_emotions' },
      }]);
      expect(setRes.set).toBeDefined();
      expect(Array.isArray(setRes.stickers)).toBe(true);
    });

    it('WEB-P1-6 & WEB-P1-7: hideChatJoinRequest/All reads peer.id and toggleSignatures reads areSignaturesEnabled', async () => {
      const groupId = 'g_r30_gov';
      const chatId = goGroupIdToTgId(groupId);
      const userTgId = goUserIdToTgId('u_r30_req');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      await dispatchFdbMethod('hideChatJoinRequest', [{
        peer: { id: chatId },
        user: { id: userTgId },
        isApproved: true,
      }]);
      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/groups/${groupId}/join-requests/review`,
        { method: 'POST', body: JSON.stringify({ user_uid: 'u_r30_req', approve: true }) },
      );

      await dispatchFdbMethod('hideAllChatJoinRequests', [{ peer: { id: chatId }, isApproved: false }]);
      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/groups/${groupId}/join-requests/review`,
        { method: 'POST', body: JSON.stringify({ all: true, approve: false }) },
      );

      await dispatchFdbMethod('toggleSignatures', [{ chat: { id: chatId }, areSignaturesEnabled: true }]);
      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/groups/${groupId}/settings`,
        { method: 'PATCH', body: JSON.stringify({ signatures_enabled: true }) },
      );
    });

    it('WEB-P1-8: uploadContactProfilePhoto reads p.photo', async () => {
      const userTgId = goUserIdToTgId('u_r30_contact');
      const uploadSpy = vi.spyOn(fdbClient, 'uploadFile').mockResolvedValueOnce({
        file_id: 'f_cp1',
        url: '/media/contact.jpg',
        mime_type: 'image/jpeg',
        size_bytes: 123,
        file_name: 'contact.jpg',
      });
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({ ok: true });
      const blob = new Blob(['img'], { type: 'image/jpeg' });

      const res = await dispatchFdbV34Method('uploadContactProfilePhoto', [{
        user: { id: userTgId },
        photo: blob,
      }]);

      expect(res.value).toBe(true);
      expect(uploadSpy).toHaveBeenCalledWith(blob, 'contact-avatar.jpg', 'avatar');
      expect(apiSpy).toHaveBeenCalledWith(
        '/api/v1/contacts/u_r30_contact/photo',
        { method: 'POST', body: JSON.stringify({ photo_url: '/media/contact.jpg' }) },
      );
    });

    it('WEB-P1-9: setHistoryTtl & setChatTtl unify to POST /api/v1/channels/auto-delete with auto_delete_ttl_sec', async () => {
      const groupId = 'g_r30_ttl';
      const chatId = goGroupIdToTgId(groupId);
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      await dispatchFdbMethod('setHistoryTtl', [{ peer: { id: chatId }, period: 86400 }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/channels/auto-delete', {
        method: 'POST',
        body: JSON.stringify({ channel_id: groupId, channel_type: 2, auto_delete_ttl_sec: 86400 }),
      });

      await dispatchFdbMethod('setChatTtl', [{ chat: { id: chatId }, period: 604800 }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/channels/auto-delete', {
        method: 'POST',
        body: JSON.stringify({ channel_id: groupId, channel_type: 2, auto_delete_ttl_sec: 604800 }),
      });
    });

    it('WEB-P1-10 & WEB-P1-11: fetchCommonChats reads user.id + count; reportMessages returns { result: { type: "reported" } } and reportSpam accepts positional peer', async () => {
      const bobTgId = goUserIdToTgId('u_r30_bob');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          groups: [{ group_id: 'g_common_1', name: 'Common 1', kind: 'group', member_count: 3 }],
        })
        .mockResolvedValue({ ok: true });

      const common = await dispatchFdbMethod('fetchCommonChats', [{ user: { id: bobTgId } }]);
      expect(apiSpy.mock.calls[0][0]).toBe('/api/v1/users/u_r30_bob/common-chats');
      expect(common.chatIds).toEqual([goGroupIdToTgId('g_common_1')]);
      expect(common.count).toBe(1);

      const repMsg = await dispatchFdbMethod('reportMessages', [{
        peer: { id: bobTgId },
        messageIds: [12],
        description: 'spam msg',
      }]);
      expect(repMsg).toEqual({ result: { type: 'reported' }, error: undefined });

      const repSpam = await dispatchFdbMethod('reportSpam', [{ id: bobTgId }]);
      expect(repSpam).toBe(true);
      const spamBody = JSON.parse(String(apiSpy.mock.calls[2][1]?.body || '{}'));
      expect(spamBody.target_uid).toBe('u_r30_bob');
    });

    it('WEB-P1-12: exportChatInvite posts to /api/v1/groups/{id}/invites and maps adminId via goUserIdToTgId', async () => {
      const groupId = 'g_r30_exp';
      const chatId = goGroupIdToTgId(groupId);
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        invite: {
          slug: 'inv_new_01',
          creator_uid: 'u_r30_me',
          title: 'Team Invite',
          usage_limit: 25,
          request_needed: false,
          is_permanent: false,
        },
      });

      const inv = await dispatchFdbMethod('exportChatInvite', [{
        peer: { id: chatId },
        title: 'Team Invite',
        usageLimit: 25,
      }]);

      expect(apiSpy).toHaveBeenCalledWith(
        `/api/v1/groups/${groupId}/invites`,
        expect.objectContaining({ method: 'POST' }),
      );
      expect(inv.link).toContain('/join/inv_new_01');
      expect(inv.adminId).toBe(goUserIdToTgId('u_r30_me', 300001));
    });

    it('WEB-P1-13: saveAiTone sends PATCH { unsave: true } rather than DELETE', async () => {
      enableAiTools();
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      const okSave = await dispatchFdbV34Method('saveAiTone', [{ tone: { type: 'slug', slug: 'tone_shared' } }]);
      expect(okSave.value).toBe(true);
      expect(apiSpy).toHaveBeenLastCalledWith('/api/v1/ai/tones/tone_shared', {
        method: 'PATCH',
        body: JSON.stringify({ save: true }),
      });

      const okUnsave = await dispatchFdbV34Method('saveAiTone', [{ tone: { type: 'slug', slug: 'tone_shared' }, unsave: true }]);
      expect(okUnsave.value).toBe(true);
      expect(apiSpy).toHaveBeenLastCalledWith('/api/v1/ai/tones/tone_shared', {
        method: 'PATCH',
        body: JSON.stringify({ unsave: true }),
      });
    });

    it('WEB-P1-14: fetchChat supports self, support (777000), and user with { chatId, chat, peerDialog.aiStyle }', async () => {
      enableAiTools();
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      const selfChatId = goUserIdToTgId('u_r30_me', 300001);
      await dispatchFdbV34Method('setAiChatStyle', [{
        peer: { id: selfChatId },
        style: { isEmojify: true, translateToLang: 'en' },
      }]);

      const selfRes = await dispatchFdbMethod('fetchChat', [{ type: 'self' }]);
      expect(selfRes.chatId).toBe(selfChatId);
      expect(selfRes.chat.id).toBe(selfChatId);
      expect(selfRes.peerDialog.aiStyle).toEqual({ isEmojify: true, translateToLang: 'en' });

      const supportRes = await dispatchFdbMethod('fetchChat', [{ type: 'support' }]);
      expect(supportRes.chatId).toBe('777000');
      expect(supportRes.chat.id).toBe('777000');
      expect(supportRes.peerDialog).toBeDefined();
    });
  });

  describe('WEB-P1-15: 5 New WS Handlers + Local Reaction & Scheduled Emits', () => {
    it('handles message.reactions_updated, group.deleted, pin.updated, channel.theme_updated, and scheduled.sent', () => {
      const groupId = 'g_r30_ws';
      const tgChatId = goGroupIdToTgId(groupId);
      fdbClient.groupsById.set(groupId, { group_id: groupId, name: 'WS Group', kind: 'group' });
      const msgNum = goMsgIdToTgNum(tgChatId, 'm_ws_1');
      const schedNum = goMsgIdToTgNum(tgChatId, 'sched_s_1');

      const handleWS = (evt: any) => (fdbClient as any).handleWSEvent(evt);

      // 1. message.reactions_updated
      handleWS({
        type: 'message.reactions_updated',
        channel_id: groupId,
        channel_type: 2,
        payload: {
          message_id: 'm_ws_1',
          reactions: [{ emoji: '🔥', uid: 'u_r30_me' }],
        },
      });
      expect(emittedUpdates.some((u) => (
        u['@type'] === 'updateMessageReactions' && u.chatId === tgChatId && u.id === msgNum
      ))).toBe(true);

      // 2. pin.updated
      handleWS({
        type: 'pin.updated',
        channel_id: groupId,
        channel_type: 2,
        payload: {
          action: 'unpin_all',
          channel_id: groupId,
          channel_type: 2,
          message_ids: ['m_ws_1'],
        },
      });
      expect(emittedUpdates.some((u) => (
        u['@type'] === 'updatePinnedIds' && u.chatId === tgChatId && u.isPinned === false && u.messageIds.includes(msgNum)
      ))).toBe(true);

      // 3. channel.theme_updated
      handleWS({
        type: 'channel.theme_updated',
        payload: {
          channel_id: groupId,
          channel_type: 2,
          theme_emoticon: '🌊',
        },
      });
      expect(emittedUpdates.some((u) => (
        u['@type'] === 'updateChatFullInfo' && u.id === tgChatId && (u.fullInfo.peerTheme as any)?.emoticon === '🌊'
      ))).toBe(true);
      expect(emittedUpdates.some((u) => (
        u['@type'] === 'updatePeerTheme' && u.id === tgChatId && (u.peerTheme as any)?.emoticon === '🌊'
      ))).toBe(true);

      // 4. scheduled.sent
      handleWS({
        type: 'scheduled.sent',
        channel_id: groupId,
        channel_type: 2,
        payload: {
          scheduled_id: 's_1',
          message_id: 'm_ws_sent_1',
          channel_id: groupId,
          channel_type: 2,
        },
      });
      expect(emittedUpdates.some((u) => (
        u['@type'] === 'deleteScheduledMessages' && u.chatId === tgChatId && u.ids.includes(schedNum)
      ))).toBe(true);

      // 5. group.deleted
      handleWS({
        type: 'group.deleted',
        channel_id: groupId,
        channel_type: 2,
        payload: { group_id: groupId, deleted: true },
      });
      expect(fdbClient.groupsById.has(groupId)).toBe(false);
      expect(emittedUpdates.some((u) => u['@type'] === 'updateChatLeave' && u.id === tgChatId)).toBe(true);
    });

    it('emits local updates for deleteParticipantReaction, rescheduleMessage, deleteScheduledMessages, and sendScheduledMessages', async () => {
      const groupId = 'g_r30_loc';
      const chatId = goGroupIdToTgId(groupId);
      const msgNum = goMsgIdToTgNum(chatId, 'm_react_del');
      const schedNum = goMsgIdToTgNum(chatId, 'sched_loc_1');
      const targetTgId = goUserIdToTgId('u_r30_bob');

      vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({ reactions: {} }) // deleteParticipantReaction
        .mockResolvedValueOnce({ ok: true }) // rescheduleMessage
        .mockResolvedValueOnce({ ok: true }) // deleteScheduledMessages
        .mockResolvedValueOnce({ scheduled: [{ id: 'loc_1', payload_json: JSON.stringify({ type: 1, text: 'now' }) }] }) // sendScheduledMessages list
        .mockResolvedValueOnce({
          message: {
            message_id: 'm_sent_now',
            from_uid: 'u_r30_me',
            channel_id: groupId,
            channel_type: 2,
            payload_json: JSON.stringify({ type: 1, text: 'now' }),
            created_at: '2026-12-29T06:00:00Z',
          },
        }) // send
        .mockResolvedValueOnce({ ok: true }); // delete sched

      await dispatchFdbV34Method('deleteParticipantReaction', [{
        chat: { id: chatId },
        messageId: msgNum,
        peer: { id: targetTgId },
      }]);
      expect(emittedUpdates.some((u) => u['@type'] === 'updateMessageReactions' && u.id === msgNum)).toBe(true);

      await dispatchFdbMethod('rescheduleMessage', [{
        chat: { id: chatId },
        message: { id: schedNum },
        scheduledAt: 1800000000,
      }]);
      expect(emittedUpdates.some((u) => u['@type'] === 'updateScheduledMessage' && u.id === schedNum)).toBe(true);

      await dispatchFdbMethod('deleteScheduledMessages', [{ chat: { id: chatId }, messageIds: [schedNum] }]);
      expect(emittedUpdates.some((u) => u['@type'] === 'deleteScheduledMessages' && u.ids.includes(schedNum))).toBe(true);

      emittedUpdates = [];
      await dispatchFdbMethod('sendScheduledMessages', [{ chat: { id: chatId }, ids: [schedNum] }]);
      expect(emittedUpdates.some((u) => u['@type'] === 'newMessage' && u.chatId === chatId)).toBe(true);
      expect(emittedUpdates.some((u) => u['@type'] === 'deleteScheduledMessages' && u.ids.includes(schedNum))).toBe(true);
    });
  });

  describe('WEB-P2-1..7: Shared Folders, Session TTL, Saved Dialogs, Translations, Content Settings, Unread Poll Votes, Rich Media', () => {
    it('WEB-P2-1: fetchChatlistInvites passes folder_id, leaveChatlist & editChatlistInvite hit locked endpoints', async () => {
      const groupId = 'g_r30_cl';
      const chatId = goGroupIdToTgId(groupId);
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({ invites: [{ slug: 'cl_1', title: 'Folder 5', group_ids: [groupId] }] })
        .mockResolvedValueOnce({ invite: { slug: 'cl_1', title: 'Updated Folder', peer_ids: [groupId] } })
        .mockResolvedValueOnce({ ok: true });

      const listed = await dispatchFdbV34Method('fetchChatlistInvites', [{ folderId: 5 }]);
      expect(apiSpy.mock.calls[0][0]).toBe('/api/v1/chatlists/invites?folder_id=5');
      expect(listed.value.invites).toHaveLength(1);

      const edited = await dispatchFdbV34Method('editChatlistInvite', [{
        folderId: 5,
        slug: 'cl_1',
        title: 'Updated Folder',
        peers: [{ id: chatId }],
      }]);
      expect(apiSpy.mock.calls[1]).toEqual([
        '/api/v1/chatlists/invites/cl_1',
        {
          method: 'PATCH',
          body: JSON.stringify({
            title: 'Updated Folder',
            group_ids: [groupId],
            peers: [groupId],
            peer_ids: [groupId],
          }),
        },
      ]);
      expect(edited.value.title).toBe('Updated Folder');
      expect(edited.value.peerIds).toEqual([chatId]);

      const left = await dispatchFdbV34Method('leaveChatlist', [{ folderId: 5, peers: [{ id: chatId }] }]);
      expect(left.value).toBe(true);
      expect(apiSpy.mock.calls[2]).toEqual([
        '/api/v1/chatlists/leave',
        { method: 'POST', body: JSON.stringify({ folder_id: 5, leave_peers: true, group_ids: [groupId] }) },
      ]);
      expect(emittedUpdates.some((u) => u['@type'] === 'updateChatFolder' && u.id === 5 && u.folder === undefined)).toBe(true);
    });

    it('WEB-P2-2..6: changeSessionTtl, deleteSavedHistory, toggleSavedDialogPinned, translations, content-settings, and unread poll votes', async () => {
      const bobTgId = goUserIdToTgId('u_r30_bob');
      const groupId = 'g_r30_tr';
      const groupTgId = goGroupIdToTgId(groupId);
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValue({ ok: true, messages: [], sensitive_enabled: true });

      expect(await dispatchFdbMethod('changeSessionTtl', [{ days: 180 }])).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/account/sessions/ttl', {
        method: 'PUT',
        body: JSON.stringify({ ttl_days: 180 }),
      });

      expect((await dispatchFdbV34Method('deleteSavedHistory', [{ chat: { id: bobTgId } }])).value).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/saved/dialogs/u_r30_bob', { method: 'DELETE' });
      expect(emittedUpdates.some((u) => u['@type'] === 'deleteSavedHistory' && u.chatId === bobTgId)).toBe(true);

      expect((await dispatchFdbV34Method('toggleSavedDialogPinned', [{ chat: { id: bobTgId }, shouldBePinned: true }])).value).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/saved/dialogs/u%3Au_r30_bob/pin', {
        method: 'POST',
        body: JSON.stringify({ pinned: true }),
      });
      expect(emittedUpdates.some((u) => u['@type'] === 'updateSavedDialogPinned' && u.id === bobTgId && u.isPinned === true)).toBe(true);

      expect(await dispatchFdbMethod('togglePeerTranslations', [{ chat: { id: groupTgId }, isEnabled: false }])).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/channels/translations', {
        method: 'PUT',
        body: JSON.stringify({ channel_id: groupId, channel_type: 2, disabled: true }),
      });

      expect(await dispatchFdbMethod('toggleAutoTranslation', [{ chat: { id: groupTgId }, isEnabled: true }])).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/channels/translations', {
        method: 'PUT',
        body: JSON.stringify({ channel_id: groupId, channel_type: 2, auto_translate: true }),
      });

      expect(await dispatchFdbMethod('updateContentSettings', [true])).toBe(true);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/account/content-settings', {
        method: 'PUT',
        body: JSON.stringify({ sensitive_enabled: true }),
      });

      const pollVotes = await dispatchFdbMethod('fetchUnreadPollVotes', [{ chat: { id: groupTgId } }]);
      expect(pollVotes).toEqual({ messages: [], topics: [], totalCount: 0 });
      expect(await dispatchFdbMethod('readAllPollVotes', [{ chat: { id: groupTgId } }])).toBe(true);
    });

    it('WEB-P2-7: uploadRichMedia uploads via fdbClient.uploadFile and returns valid ApiPhoto/ApiDocument', async () => {
      const uploadSpy = vi.spyOn(fdbClient, 'uploadFile').mockResolvedValueOnce({
        file_id: 'rich_img_1',
        url: '/media/rich.png',
        mime_type: 'image/png',
        size_bytes: 512,
        file_name: 'rich.png',
      });
      const blob = new Blob(['png-bytes'], { type: 'image/png' });
      const attachment = {
        blobUrl: '',
        filename: 'rich.png',
        mimeType: 'image/png',
        size: 512,
        quick: { width: 800, height: 600 },
        file: blob,
      } as unknown as ApiAttachment;

      const media = await dispatchFdbMethod('uploadRichMedia', [{ chat: { id: '1' }, attachment }]);
      expect(uploadSpy).toHaveBeenCalledTimes(1);
      expect(media).toBeDefined();
      expect(media.mediaType).toBe('photo');
      expect(media.id).toBe('rich_img_1');
      expect(mediaUrlRegistry.get('photorich_img_1')).toBeDefined();
    });
  });

  describe('ADM-P1-1 & Version 4.6.23 Integrity', () => {
    it('ensures PoliciesAndOpsPages.tsx policy save never spreads ...settings.features and version is 4.6.23', () => {
      const policiesSrc = readFileSync(ADMIN_POLICIES_PATH, 'utf8');
      const policyBlockMatch = policiesSrc.match(/if \(section === 'policy'\) \{[\s\S]*?\} else if \(section === 'retention'\)/);
      expect(policyBlockMatch).not.toBeNull();
      expect(policyBlockMatch![0]).not.toContain('...settings.features');
      expect(policyBlockMatch![0]).toContain('anti_recall_mode: effectiveAntiRecallMode');
      expect(policyBlockMatch![0]).toContain('allow_message_recall: true');

      const adminApiSrc = readFileSync(ADMIN_API_PATH, 'utf8');
      expect(adminApiSrc).toContain('4.6.23');

      expect(FDB_CLIENT_VERSION).toBe('4.6.23');
      const manifest = JSON.parse(readFileSync(VERSION_MANIFEST_PATH, 'utf8'));
      expect(manifest.version).toBe('4.6.23');
    });
  });
});
