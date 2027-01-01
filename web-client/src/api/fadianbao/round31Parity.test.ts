import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import {
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from 'vitest';

import { ApiMessageEntityTypes, type ApiUpdate } from '../types';
import {
  MEDIA_CACHE_NAME,
  MEDIA_CACHE_NAME_AVATARS,
  MEDIA_PROGRESSIVE_CACHE_NAME,
} from '../../config';
import {
  FDB_SW_POLICY_CACHE,
  FDB_SW_POLICY_URL,
  handleProgressiveMessage,
  isProgressiveMediaCacheDisabled,
  loadProgressiveMediaCacheDisabled,
  resetProgressiveMediaCachePolicyForTest,
  respondForProgressive,
} from '../../serviceWorker/progressive';
import * as cacheApi from '../../util/cacheApi';
import * as mediaLoader from '../../util/mediaLoader';
import * as passcodeMeta from '../../util/passcode/meta';
import { FDB_CLIENT_VERSION } from './appUpdater';
import { FdbApiError, fdbClient } from './client';
import { DEFAULT_FDB_FEATURE_FLAGS, fdbFeatureFlags } from './featureFlags';
import {
  clearIdMappings,
  goGroupIdToTgId,
  goMsgIdToTgNum,
  goUserIdToTgId,
} from './idMap';
import {
  clearMediaCacheStorage,
  isLocalCacheEnabled,
  setLocalCacheEnabled,
} from './localCache';
import {
  mapApiAdminRightsToServer,
  mapGoPollToApiPoll,
  mapGoSessionToApiSession,
  mapServerAiChatStyleToApi,
  parseServerAdminRights,
} from './mappers';
import { dispatchFdbMethod, resolveGoFolderId } from './methods';
import { dispatchFdbV34Method } from './methodsV34';
import { ZH_HANS_STRINGS } from './zhHansPack';

const WEB_ROOT = resolve(__dirname, '../../..');
const VERSION_MANIFEST_PATH = resolve(WEB_ROOT, 'public/fdb-version.json');
const VITE_CONFIG_PATH = resolve(WEB_ROOT, 'vite.config.ts');
const DOWNLOAD_MANAGER_PATH = resolve(WEB_ROOT, 'src/components/main/DownloadManager.tsx');
const AUTH_TSX_PATH = resolve(WEB_ROOT, 'src/components/auth/Auth.tsx');
const POLL_MODAL_PATH = resolve(WEB_ROOT, 'src/components/modals/poll/PollModal.tsx');
const GROUP_CALL_PATH = resolve(WEB_ROOT, 'src/components/calls/group/GroupCall.tsx');
const WEBAPP_MEDIA_HOOK_PATH = resolve(WEB_ROOT, 'src/components/modals/browser/hooks/useWebAppMediaAccess.ts');
const SUGGESTED_BIRTHDAY_PATH = resolve(WEB_ROOT, 'src/components/middle/message/actions/SuggestedBirthday.tsx');
const SETTINGS_ACTIONS_PATH = resolve(WEB_ROOT, 'src/global/actions/api/settings.ts');

function resetFlagsToDefaults() {
  fdbFeatureFlags.setCurrentRole('member');
  fdbFeatureFlags.applyServerSettings({
    admin_bypass_flags: false,
    is_admin: false,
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

describe('Round 31 Web A Security & Full-Parity Suite (v4.6.23)', () => {
  let emittedUpdates: ApiUpdate[] = [];
  let emittedToasts: string[] = [];

  beforeEach(() => {
    clearIdMappings();
    resetFlagsToDefaults();
    setLocalCacheEnabled(true);
    emittedUpdates = [];
    emittedToasts = [];
    vi.spyOn(fdbClient, 'emit').mockImplementation((u: any) => {
      if (u?.['@type'] === 'fdbToast') {
        emittedToasts.push(String(u.message || ''));
      }
      emittedUpdates.push(u as ApiUpdate);
    });
    fdbClient.currentUser = {
      uid: 'u_r31_me',
      fdb_id: 310001,
      username: 'r31me',
      nickname: 'R31 Me',
      role: 'member',
    };
    fdbClient.sessionId = 'sess_r31_current';
    fdbClient.token = 'jwt_r31_test';
    fdbClient.usersByUid.clear();
    fdbClient.groupsById.clear();
    fdbClient.messagesByChatTgId.clear();
    fdbClient.aiStylesByChatId.clear();
    fdbClient.usersByUid.set('u_r31_me', fdbClient.currentUser);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    setLocalCacheEnabled(true);
    resetFlagsToDefaults();
  });

  describe('WEB-R31-02 [P0]: updateChatAdmin 19-key snake_case rights, role & rank preservation', () => {
    it('maps all 19 ApiChatAdminRights camelCase keys to snake_case and round-trips through parseServerAdminRights', () => {
      const all19Camel = {
        changeInfo: true as const,
        postMessages: true as const,
        editMessages: true as const,
        deleteMessages: true as const,
        banUsers: true as const,
        inviteUsers: true as const,
        pinMessages: true as const,
        addAdmins: true as const,
        anonymous: true as const,
        other: true as const,
        manageCall: true as const,
        manageTopics: true as const,
        postStories: true as const,
        editStories: true as const,
        deleteStories: true as const,
        manageDirectMessages: true as const,
        manageRanks: true as const,
        manageLinkedPeers: true as const,
        manageWelcomeMessages: true as const,
      };
      const snake = mapApiAdminRightsToServer(all19Camel);
      expect(Object.keys(snake)).toHaveLength(19);
      expect(snake).toEqual({
        change_info: true,
        post_messages: true,
        edit_messages: true,
        delete_messages: true,
        ban_users: true,
        invite_users: true,
        pin_messages: true,
        add_admins: true,
        anonymous: true,
        other: true,
        manage_call: true,
        manage_topics: true,
        post_stories: true,
        edit_stories: true,
        delete_stories: true,
        manage_direct_messages: true,
        manage_ranks: true,
        manage_linked_peers: true,
        manage_welcome_messages: true,
      });

      const parsedBack = parseServerAdminRights(snake);
      expect(parsedBack).toEqual(all19Camel);
    });

    it('sends snake_case admin_rights, preserves rank into custom_title, and demotes to member when no rights are true', async () => {
      const groupId = 'g_r31_admin';
      const groupTgId = goGroupIdToTgId(groupId);
      const bobTgId = goUserIdToTgId('u_r31_bob');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      await dispatchFdbMethod('updateChatAdmin', [{
        chat: { id: groupTgId },
        user: { id: bobTgId },
        adminRights: {
          changeInfo: true,
          deleteMessages: true,
          manageLinkedPeers: true,
          manageWelcomeMessages: true,
          banUsers: false,
        },
        rank: '首席运营',
      }]);

      expect(apiSpy).toHaveBeenCalledTimes(1);
      const [url1, init1] = apiSpy.mock.calls[0];
      expect(url1).toBe('/api/v1/groups/g_r31_admin/admins/u_r31_bob');
      expect(init1?.method).toBe('PUT');
      expect(JSON.parse(String(init1?.body))).toEqual({
        role: 'admin',
        admin_rights: {
          change_info: true,
          delete_messages: true,
          manage_linked_peers: true,
          manage_welcome_messages: true,
          ban_users: false,
        },
        custom_title: '首席运营',
      });

      // Demote when all rights are false; fallback to customTitle when rank absent
      await dispatchFdbMethod('updateChatAdmin', [{
        chat: { id: groupTgId },
        user: { id: bobTgId },
        adminRights: { changeInfo: false, deleteMessages: false },
        customTitle: '荣誉成员',
      }]);
      const [, init2] = apiSpy.mock.calls[1];
      expect(JSON.parse(String(init2?.body))).toEqual({
        role: 'member',
        admin_rights: { change_info: false, delete_messages: false },
        custom_title: '荣誉成员',
      });
    });

    it('P1-CHAL-02: includes custom_title for explicit rank (including empty string) and omits custom_title when rank and customTitle are undefined', async () => {
      const groupId = 'g_r31_admin_title';
      const groupTgId = goGroupIdToTgId(groupId);
      const bobTgId = goUserIdToTgId('u_r31_bob_title');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      // 1. Explicit non-empty rank
      await dispatchFdbMethod('updateChatAdmin', [{
        chat: { id: groupTgId },
        user: { id: bobTgId },
        adminRights: { changeInfo: true },
        rank: '架构师',
      }]);
      const bodyExplicit = JSON.parse(String(apiSpy.mock.calls[0][1]?.body));
      expect('custom_title' in bodyExplicit).toBe(true);
      expect(bodyExplicit.custom_title).toBe('架构师');

      // 2. Explicit empty string rank (clears title)
      await dispatchFdbMethod('updateChatAdmin', [{
        chat: { id: groupTgId },
        user: { id: bobTgId },
        adminRights: { changeInfo: true },
        rank: '',
      }]);
      const bodyClear = JSON.parse(String(apiSpy.mock.calls[1][1]?.body));
      expect('custom_title' in bodyClear).toBe(true);
      expect(bodyClear.custom_title).toBe('');

      // 3. Omitted rank & customTitle (preserves existing title on server)
      await dispatchFdbMethod('updateChatAdmin', [{
        chat: { id: groupTgId },
        user: { id: bobTgId },
        adminRights: { changeInfo: true, pinMessages: true },
        rank: undefined,
      }]);
      const bodyOmit = JSON.parse(String(apiSpy.mock.calls[2][1]?.body));
      expect('custom_title' in bodyOmit).toBe(false);
      expect(bodyOmit).toEqual({
        role: 'admin',
        admin_rights: { change_info: true, pin_messages: true },
      });
    });
  });

  describe('WEB-R31-03 [P1]: Scheduled poll sends POST /api/v1/scheduled with models.PollOption[]', () => {
    it('routes scheduled poll to /api/v1/scheduled (never /api/v1/polls) and emits newScheduledMessage', async () => {
      const groupId = 'g_r31_sched_poll';
      const groupTgId = goGroupIdToTgId(groupId);
      const scheduledAt = Math.floor(Date.now() / 1000) + 3600;
      const closeDate = scheduledAt + 7200;
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        scheduled: {
          id: 'sm_poll_01',
          send_at: new Date(scheduledAt * 1000).toISOString(),
          repeat_period_sec: 86400,
          silent: true,
        },
      });

      await dispatchFdbMethod('sendMessage', [{
        chat: { id: groupTgId },
        text: '投票说明文字',
        scheduledAt,
        scheduleRepeatPeriod: 86400,
        isSilent: true,
        poll: {
          summary: {
            question: { text: '明早几点开会？' },
            answers: [
              { option: '0', text: { text: '09:00' } },
              { option: '1', text: { text: '10:30' } },
            ],
            isPublic: true,
            isMultipleChoice: true,
            canAddAnswers: true,
            closeDate,
          },
        },
      }]);

      expect(apiSpy).toHaveBeenCalledTimes(1);
      const [url, init] = apiSpy.mock.calls[0];
      expect(url).toBe('/api/v1/scheduled');
      expect(init?.method).toBe('POST');
      const body = JSON.parse(String(init?.body));
      expect(body.channel_id).toBe(groupId);
      expect(body.channel_type).toBe(2);
      expect(body.repeat_period_sec).toBe(86400);
      expect(body.silent).toBe(true);
      expect(body.payload.type).toBe(5);
      expect(body.payload.poll.question).toBe('明早几点开会？');
      expect(body.payload.poll.description).toBe('投票说明文字');
      expect(body.payload.poll.options).toEqual([
        { index: 0, text: '09:00' },
        { index: 1, text: '10:30' },
      ]);
      expect(body.payload.poll.allow_multiple).toBe(true);
      expect(body.payload.poll.is_anonymous).toBe(false);
      expect(body.payload.poll.open_answers).toBe(true);
      expect(body.payload.poll.close_date).toBe(new Date(closeDate * 1000).toISOString());

      expect(emittedUpdates.some((u) => u['@type'] === 'newScheduledMessage' && u.chatId === groupTgId)).toBe(true);
      expect(emittedUpdates.some((u) => u['@type'] === 'newMessage')).toBe(false);
    });

    it('blocks scheduled poll when allow_scheduled_messages or allow_repeat_scheduled is disabled', async () => {
      const groupTgId = goGroupIdToTgId('g_r31_sched_block');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch');
      const scheduledAt = Math.floor(Date.now() / 1000) + 1800;

      fdbFeatureFlags.applyServerSettings({
        admin_bypass_flags: false,
        is_admin: false,
        features: { ...DEFAULT_FDB_FEATURE_FLAGS, allow_scheduled_messages: false },
      });

      await dispatchFdbMethod('sendMessage', [{
        chat: { id: groupTgId },
        scheduledAt,
        poll: {
          summary: {
            question: { text: '禁定时投票' },
            answers: [{ option: '0', text: { text: 'A' } }, { option: '1', text: { text: 'B' } }],
          },
        },
      }]);
      expect(apiSpy).not.toHaveBeenCalled();

      fdbFeatureFlags.applyServerSettings({
        admin_bypass_flags: false,
        is_admin: false,
        features: {
          ...DEFAULT_FDB_FEATURE_FLAGS,
          allow_scheduled_messages: true,
          allow_repeat_scheduled: false,
        },
      });
      await dispatchFdbMethod('sendMessage', [{
        chat: { id: groupTgId },
        scheduledAt,
        scheduleRepeatPeriod: 86400,
        poll: {
          summary: {
            question: { text: '禁重复定时投票' },
            answers: [{ option: '0', text: { text: 'A' } }, { option: '1', text: { text: 'B' } }],
          },
        },
      }]);
      expect(apiSpy).not.toHaveBeenCalled();
    });

    it('P1-CHAL-03: sendScheduledMessages routes scheduled poll to POST /api/v1/polls with mapped options & unix close_date, then deletes scheduled entry', async () => {
      const groupId = 'g_r31_send_now_poll';
      const groupTgId = goGroupIdToTgId(groupId);
      const schedNum = goMsgIdToTgNum(groupTgId, 'sched_sm_poll_now');
      const closeDateIso = '2027-01-02T00:00:00.000Z';
      const expectedCloseDateUnix = Math.floor(Date.parse(closeDateIso) / 1000);
      const optionMetaJson = JSON.stringify({ 0: { link_url: 'https://example.invalid/opt0' } });

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          scheduled: [{
            id: 'sm_poll_now',
            silent: true,
            payload_json: JSON.stringify({
              type: 5,
              reply_to_msg_id: 'm_parent_1',
              topic_id: 't_topic_9',
              silent: true,
              poll: {
                question: '季度评审时间？',
                description: '请选择最合适的时间段',
                options: [
                  { index: 0, text: '周三上午' },
                  { index: 1, text: '周四下午' },
                ],
                option_meta_json: optionMetaJson,
                allow_multiple: false,
                is_anonymous: false,
                is_quiz: true,
                open_answers: true,
                shuffle_answers: true,
                revoting_disabled: true,
                hide_results_until_close: true,
                correct_option: 0,
                correct_answers: [0],
                solution: '周三全员在线',
                close_period: 3600,
                close_date: closeDateIso,
              },
            }),
          }],
        })
        .mockResolvedValueOnce({
          poll: {
            poll_id: 'poll_live_777',
            message_id: 'm_poll_live_777',
            channel_id: groupId,
            channel_type: 2,
            creator_uid: 'u_r31_me',
            question: '季度评审时间？',
            description: '请选择最合适的时间段',
            options: [
              { index: 0, text: '周三上午', vote_count: 0 },
              { index: 1, text: '周四下午', vote_count: 0 },
            ],
            is_quiz: true,
            correct_option: 0,
            correct_answers: [0],
            solution: '周三全员在线',
            close_date: expectedCloseDateUnix,
            created_at: '2027-01-01T10:00:00Z',
          },
          message_id: 'm_poll_live_777',
          tg_msg_id: 901,
        })
        .mockResolvedValueOnce({ ok: true });

      const result = await dispatchFdbMethod('sendScheduledMessages', [{
        chat: { id: groupTgId },
        ids: [schedNum],
      }]);

      expect(result).toBe(true);
      expect(apiSpy).toHaveBeenCalledTimes(3);
      expect(apiSpy.mock.calls[1][0]).toBe('/api/v1/polls');
      expect(apiSpy.mock.calls[1][1]?.method).toBe('POST');
      expect(apiSpy.mock.calls.some(([path]) => path === '/api/v1/messages/send')).toBe(false);

      const pollBody = JSON.parse(String(apiSpy.mock.calls[1][1]?.body));
      expect(pollBody).toMatchObject({
        channel_id: groupId,
        channel_type: 2,
        question: '季度评审时间？',
        description: '请选择最合适的时间段',
        options: ['周三上午', '周四下午'],
        option_meta_json: optionMetaJson,
        allow_multiple: false,
        is_anonymous: false,
        is_quiz: true,
        open_answers: true,
        shuffle_answers: true,
        revoting_disabled: true,
        hide_results_until_close: true,
        correct_option: 0,
        correct_answers: [0],
        solution: '周三全员在线',
        close_period: 3600,
        close_date: expectedCloseDateUnix,
        reply_to_id: 'm_parent_1',
        thread_id: 't_topic_9',
        silent: true,
      });

      expect(apiSpy.mock.calls[2][0]).toBe('/api/v1/scheduled/sm_poll_now');
      expect(apiSpy.mock.calls[2][1]?.method).toBe('DELETE');
      expect(emittedUpdates.some((u) => u['@type'] === 'updateMessagePoll' && u.pollId === 'poll_live_777')).toBe(true);
      expect(emittedUpdates.some((u) => u['@type'] === 'newMessage' && u.chatId === groupTgId)).toBe(true);
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'deleteScheduledMessages',
        chatId: groupTgId,
        ids: [schedNum],
      }));
    });

    it('P1-CHAL-03: sendScheduledMessages does not delete scheduled item or emit deleteScheduledMessages when delivery fails', async () => {
      const groupId = 'g_r31_send_now_fail';
      const groupTgId = goGroupIdToTgId(groupId);
      const pollSchedNum = goMsgIdToTgNum(groupTgId, 'sched_sm_poll_fail');
      const textSchedNum = goMsgIdToTgNum(groupTgId, 'sched_sm_text_fail');

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          scheduled: [
            {
              id: 'sm_poll_fail',
              payload_json: JSON.stringify({
                type: 5,
                poll: {
                  question: '失败测试投票',
                  options: ['选项1', '选项2'],
                },
              }),
            },
            {
              id: 'sm_text_fail',
              payload_json: JSON.stringify({
                type: 1,
                text: '失败测试文本',
              }),
            },
          ],
        })
        .mockRejectedValueOnce(new FdbApiError('管理员已禁止发起投票', 403))
        .mockRejectedValueOnce(new FdbApiError('您已被禁言，暂时无法发送消息', 403));

      const result = await dispatchFdbMethod('sendScheduledMessages', [{
        chat: { id: groupTgId },
        ids: [pollSchedNum, textSchedNum],
      }]);

      expect(result).toBe(false);
      expect(apiSpy.mock.calls.some(([path, init]) => (
        String(path).startsWith('/api/v1/scheduled/') && init?.method === 'DELETE'
      ))).toBe(false);
      expect(emittedUpdates.some((u) => u['@type'] === 'deleteScheduledMessages')).toBe(false);
      expect(emittedToasts).toContain('管理员已禁止发起投票');
      expect(emittedToasts).toContain('您已被禁言，暂时无法发送消息');
    });
  });

  describe('WEB-R31-04 [P1]: ai_style snake_case mapping & setAiChatStyle HTTP error rollback', () => {
    it('maps server snake_case ai_style to ApiAiComposeStyle in fetchChats', async () => {
      expect(mapServerAiChatStyleToApi({
        tone: { type: 'slug', slug: 'pro_tone' },
        translate_to_lang: 'en',
        emojify: true,
        proofread: true,
      })).toEqual({
        tone: { type: 'slug', slug: 'pro_tone' },
        translateToLang: 'en',
        isEmojify: true,
        shouldProofread: true,
      });

      const peerUid = 'u_r31_ai_peer';
      const peerTgId = goUserIdToTgId(peerUid, 310101);
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        dialogs: [{
          channel_id: peerUid,
          channel_type: 1,
          peer_user: {
            uid: peerUid,
            fdb_id: 310101,
            username: 'aipeer',
            nickname: 'AI Peer',
            role: 'member',
          },
          ai_style: {
            tone: { type: 'default', tone: 'formal' },
            translate_to_lang: 'ja',
            emojify: true,
            proofread: false,
          },
        }],
      });

      const res = await dispatchFdbMethod('fetchChats', [{ limit: 20 }]);
      expect(res.aiStylesById[peerTgId]).toEqual({
        tone: { type: 'default', tone: 'formal' },
        translateToLang: 'ja',
        isEmojify: true,
      });
    });

    it('returns false without mutating aiStylesByChatId or emitting updateAiChatStyle on setAiChatStyle HTTP error', async () => {
      enableAiTools();
      const chatId = goGroupIdToTgId('g_r31_aistyle');
      const prevStyle = { isEmojify: true as const };
      fdbClient.aiStylesByChatId.set(chatId, prevStyle);

      vi.spyOn(fdbClient, 'apiFetch').mockRejectedValueOnce(new FdbApiError('AI服务暂不可用', 503));
      const res = await dispatchFdbV34Method('setAiChatStyle', [{
        peer: { id: chatId },
        style: { shouldProofread: true, translateToLang: 'en' },
      }]);

      expect(res.value).toBe(false);
      expect(fdbClient.aiStylesByChatId.get(chatId)).toEqual(prevStyle);
      expect(emittedUpdates.some((u) => u['@type'] === 'updateAiChatStyle')).toBe(false);
    });
  });

  describe('WEB-R31-05 [P1]: resolveGoFolderId resolves fld_... IDs for chatlist APIs', () => {
    it('exports resolveGoFolderId from methods.ts and sends real fld_... IDs in fetchChatlistInvites, createChatlistInvite, and leaveChatlist', async () => {
      const groupId = 'g_r31_fld';
      const groupTgId = goGroupIdToTgId(groupId);
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          folders: [{
            id: 'fld_real_999',
            owner_uid: 'u_r31_me',
            name: '工作群',
            sort_order: 0,
            items: [{ channel_id: groupId, channel_type: 2 }],
          }],
        })
        .mockResolvedValueOnce({ invites: [] })
        .mockResolvedValueOnce({
          invite: { slug: 'sl_999', title: '工作群链接', group_ids: [groupId] },
        })
        .mockResolvedValueOnce({ ok: true });

      await dispatchFdbMethod('fetchChatFolders', []);
      expect(resolveGoFolderId(2)).toBe('fld_real_999');
      expect(resolveGoFolderId('2')).toBe('fld_real_999');

      await dispatchFdbV34Method('fetchChatlistInvites', [{ folderId: 2 }]);
      expect(apiSpy.mock.calls[1][0]).toBe('/api/v1/chatlists/invites?folder_id=fld_real_999');

      await dispatchFdbV34Method('createChatlistInvite', [{
        folderId: 2,
        title: '工作群链接',
        peers: [{ id: groupTgId }],
      }]);
      expect(JSON.parse(String(apiSpy.mock.calls[2][1]?.body)).folder_id).toBe('fld_real_999');

      await dispatchFdbV34Method('leaveChatlist', [{
        folderId: 2,
        peers: [{ id: groupTgId }],
      }]);
      expect(JSON.parse(String(apiSpy.mock.calls[3][1]?.body)).folder_id).toBe('fld_real_999');
      expect(resolveGoFolderId(2)).toBeUndefined();
    });
  });

  describe('WEB-R31-06 [P1]: 1v1 toggleNoForwards & WS noforwards.updated emit updateChat({ isProtected })', () => {
    it('emits updateChat with isProtected=false immediately when 1v1 noForwards is turned off, and respects global_protect_content', async () => {
      const peerUid = 'u_r31_nf_peer';
      const peerTgId = goUserIdToTgId(peerUid);
      fdbClient.usersByUid.set(peerUid, {
        uid: peerUid,
        username: 'nfpeer',
        nickname: 'NF Peer',
        role: 'member',
        no_forwards_my_enabled: true,
        no_forwards_peer_enabled: false,
      });

      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        ok: true,
        no_forwards_my_enabled: false,
        no_forwards_peer_enabled: false,
      });

      await dispatchFdbMethod('toggleNoForwards', [{
        user: { id: peerTgId },
        isEnabled: false,
      }]);

      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'updateUserFullInfo',
        id: peerTgId,
        fullInfo: { noForwardsMyEnabled: false, noForwardsPeerEnabled: false },
      }));
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'updateChat',
        id: peerTgId,
        chat: { isProtected: false },
      }));

      // WS noforwards.updated with global_protect_content=true keeps isProtected=true
      emittedUpdates = [];
      fdbFeatureFlags.applyServerSettings({
        admin_bypass_flags: false,
        is_admin: false,
        features: { ...DEFAULT_FDB_FEATURE_FLAGS, global_protect_content: true },
      });
      (fdbClient as any).handleWSEvent({
        type: 'noforwards.updated',
        channel_id: peerUid,
        channel_type: 1,
        from_uid: 'u_r31_me',
        payload: {
          channel_id: peerUid,
          channel_type: 1,
          no_forwards_my_enabled: false,
          no_forwards_peer_enabled: false,
        },
      });
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'updateChat',
        id: peerTgId,
        chat: { isProtected: true },
      }));
    });
  });

  describe('WEB-R31-07 [P1]: fetchAuthorizations ttl_days & calls_enabled/secret_chats_enabled', () => {
    it('fetches /api/v1/account/sessions and /api/v1/account/sessions/ttl in parallel and maps session capability flags', async () => {
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (path: string) => {
        if (path === '/api/v1/account/sessions') {
          return {
            sessions: [{
              session_id: 'sess_r31_other',
              uid: 'u_r31_me',
              device_name: 'iPhone 16',
              platform: 'iOS',
              ip_addr: '0.0.0.0',
              user_agent: 'FDB-iOS',
              created_at: '2027-01-01T00:00:00Z',
              last_active_at: '2027-01-01T01:00:00Z',
              calls_enabled: false,
              secret_chats_enabled: true,
            }],
            ttl_days: 90,
          };
        }
        if (path === '/api/v1/account/sessions/ttl') {
          return { ttl_days: 180 };
        }
        return {};
      });

      const res = await dispatchFdbMethod('fetchAuthorizations', []);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/account/sessions');
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/account/sessions/ttl');
      expect(res.ttlDays).toBe(180);
      expect(res.authorizations.sess_r31_other.areCallsEnabled).toBe(false);
      expect(res.authorizations.sess_r31_other.areSecretChatsEnabled).toBe(true);

      const defaultMapped = mapGoSessionToApiSession({
        session_id: 'sess_default',
        uid: 'u_r31_me',
        device_name: 'Web',
        platform: 'Web',
        ip_addr: '',
        user_agent: '',
        created_at: '2027-01-01T00:00:00Z',
        last_active_at: '2027-01-01T00:00:00Z',
      });
      expect(defaultMapped.areCallsEnabled).toBe(true);
      expect(defaultMapped.areSecretChatsEnabled).toBe(false);
    });

    it('P2-CHAL-03: fetchAuthorizations syncs current_session_id and changeSessionSettings resolves hash "0" to current session ID', async () => {
      fdbClient.sessionId = '';
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (path: string) => {
        if (path === '/api/v1/account/sessions') {
          return {
            current_session_id: 'sess_r31_srv_current',
            ttl_days: 180,
            sessions: [{
              session_id: 'sess_r31_srv_current',
              uid: 'u_r31_me',
              device_name: 'Chrome Web',
              platform: 'Web',
              ip_addr: '0.0.0.0',
              user_agent: 'Chrome',
              created_at: '2027-01-01T00:00:00Z',
              last_active_at: '2027-01-01T01:00:00Z',
              calls_enabled: true,
              secret_chats_enabled: false,
            }],
          };
        }
        if (path === '/api/v1/account/sessions/ttl') {
          return { ttl_days: 180 };
        }
        return { ok: true };
      });

      const listRes = await dispatchFdbMethod('fetchAuthorizations', []);
      expect(fdbClient.sessionId).toBe('sess_r31_srv_current');
      expect(listRes.authorizations['0']?.isCurrent).toBe(true);

      apiSpy.mockClear();
      const patchRes = await dispatchFdbMethod('changeSessionSettings', [{
        hash: '0',
        areCallsEnabled: false,
        areSecretChatsEnabled: true,
      }]);
      expect(patchRes).toBe(true);
      expect(apiSpy).toHaveBeenCalledTimes(1);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/account/sessions/sess_r31_srv_current', {
        method: 'PATCH',
        body: JSON.stringify({
          calls_enabled: false,
          secret_chats_enabled: true,
        }),
      });

      // Unknown current session ID with hash === '0' returns false without calling /sessions/0
      apiSpy.mockClear();
      fdbClient.sessionId = '';
      const skippedRes = await dispatchFdbMethod('changeSessionSettings', [{
        hash: '0',
        areCallsEnabled: true,
      }]);
      expect(skippedRes).toBe(false);
      expect(apiSpy).not.toHaveBeenCalled();
    });
  });

  describe('WEB-R31-08 [P1]: Peer translations hydration in fetchFullChat & WS peer.translations_updated', () => {
    it('hydrates GET /api/v1/channels/translations in fetchFullChat and handles WS peer.translations_updated', async () => {
      const groupId = 'g_r31_trans';
      const groupTgId = goGroupIdToTgId(groupId);
      fdbClient.groupsById.set(groupId, {
        group_id: groupId,
        name: 'Trans Group',
        owner_uid: 'u_r31_me',
        member_count: 3,
      });

      vi.spyOn(fdbClient, 'apiFetch').mockImplementation(async (path: string) => {
        if (path.startsWith('/api/v1/channels/pins')) return { pins: [] };
        if (path.startsWith('/api/v1/channels/translations')) {
          return { disabled: true, auto_translate: false };
        }
        if (path.includes('/members')) return { members: [], total: 3 };
        return {};
      });

      const full = await dispatchFdbMethod('fetchFullChat', [{ chat: { id: groupTgId } }]);
      expect(full.fullInfo.isTranslationDisabled).toBe(true);

      emittedUpdates = [];
      (fdbClient as any).handleWSEvent({
        type: 'peer.translations_updated',
        channel_id: groupId,
        channel_type: 2,
        payload: {
          channel_id: groupId,
          channel_type: 2,
          disabled: false,
          auto_translate: true,
        },
      });
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'updateChatFullInfo',
        id: groupTgId,
        fullInfo: { isTranslationDisabled: undefined },
      }));
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'updateChat',
        id: groupTgId,
        chat: { hasAutoTranslation: true },
      }));
    });
  });

  describe('WEB-R31-09 [P1]: toggleSavedDialogPinned sends canonical g:<gid> and u:<uid> keys', () => {
    it('formats group and user saved dialog pin keys with g: and u: prefixes', async () => {
      const groupTgId = goGroupIdToTgId('g_r31_saved');
      const userTgId = goUserIdToTgId('u_r31_saved');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });

      await dispatchFdbV34Method('toggleSavedDialogPinned', [{ chat: { id: groupTgId }, shouldBePinned: true }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/saved/dialogs/g%3Ag_r31_saved/pin', {
        method: 'POST',
        body: JSON.stringify({ pinned: true }),
      });

      await dispatchFdbV34Method('toggleSavedDialogPinned', [{ chat: { id: userTgId }, shouldBePinned: false }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/saved/dialogs/u%3Au_r31_saved/pin', {
        method: 'POST',
        body: JSON.stringify({ pinned: false }),
      });
    });
  });

  describe('WEB-R31-10 [P1]: global_protect_content=true purges CacheStorage, notifies SW, and skips mediaLoader caches', () => {
    it('purges tt-media* caches, posts setMediaCacheEnabled to SW, skips cacheApi, and disables progressive cache', async () => {
      const deletedCaches: string[] = [];
      const mockCaches = {
        keys: vi.fn(async () => [
          MEDIA_CACHE_NAME,
          MEDIA_CACHE_NAME_AVATARS,
          MEDIA_PROGRESSIVE_CACHE_NAME,
          `${MEDIA_PROGRESSIVE_CACHE_NAME}_1`,
          'tt-assets-keep',
        ]),
        delete: vi.fn(async (name: string) => {
          deletedCaches.push(name);
          return true;
        }),
      };
      const postMessageSpy = vi.fn();
      const origCaches = (globalThis as any).caches;
      const origSW = Object.getOwnPropertyDescriptor(navigator, 'serviceWorker');

      Object.defineProperty(globalThis, 'caches', { value: mockCaches, configurable: true, writable: true });
      Object.defineProperty(navigator, 'serviceWorker', {
        value: { controller: { postMessage: postMessageSpy } },
        configurable: true,
      });

      try {
        fdbFeatureFlags.applyServerSettings({
          admin_bypass_flags: false,
          is_admin: false,
          features: { ...DEFAULT_FDB_FEATURE_FLAGS, global_protect_content: true },
        });

        await Promise.resolve();
        await Promise.resolve();

        expect(isLocalCacheEnabled()).toBe(false);
        expect(postMessageSpy).toHaveBeenCalledWith({ type: 'setMediaCacheEnabled', enabled: false });
        expect(deletedCaches).toEqual([
          MEDIA_CACHE_NAME,
          MEDIA_CACHE_NAME_AVATARS,
          MEDIA_PROGRESSIVE_CACHE_NAME,
          `${MEDIA_PROGRESSIVE_CACHE_NAME}_1`,
        ]);
        expect(deletedCaches).not.toContain('tt-assets-keep');

        // Verify mediaLoader skips cacheApi.fetch & cacheApi.save when local cache is disabled
        const cacheFetchSpy = vi.spyOn(cacheApi, 'fetch');
        const cacheSaveSpy = vi.spyOn(cacheApi, 'save');
        const mediaLoaderSrc = readFileSync(resolve(WEB_ROOT, 'src/util/mediaLoader.ts'), 'utf8');
        expect(mediaLoaderSrc).toContain('!MEDIA_CACHE_DISABLED && isLocalCacheEnabled()');
        expect(mediaLoaderSrc).toContain('&& isLocalCacheEnabled()');
        // Touch mediaLoader API to verify clean import and unload behavior
        await mediaLoader.unload('r31_nonexistent_media_key').catch(() => undefined);
        expect(cacheFetchSpy).not.toHaveBeenCalled();
        expect(cacheSaveSpy).not.toHaveBeenCalled();

        // Verify Service Worker progressive handler toggles swMediaCacheDisabled & purges caches
        let waitUntilPromise: Promise<unknown> | undefined;
        deletedCaches.length = 0;
        handleProgressiveMessage({
          data: { type: 'setMediaCacheEnabled', enabled: false },
          waitUntil: (p: Promise<unknown>) => { waitUntilPromise = p; },
        } as unknown as ExtendableMessageEvent);
        await waitUntilPromise;
        expect(isProgressiveMediaCacheDisabled()).toBe(true);
        expect(deletedCaches).toContain(MEDIA_PROGRESSIVE_CACHE_NAME);

        // Re-enable cleanly
        handleProgressiveMessage({
          data: { type: 'setMediaCacheEnabled', enabled: true },
          waitUntil: () => undefined,
        } as unknown as ExtendableMessageEvent);
        expect(isProgressiveMediaCacheDisabled()).toBe(false);
      } finally {
        if (origCaches === undefined) {
          delete (globalThis as any).caches;
        } else {
          Object.defineProperty(globalThis, 'caches', { value: origCaches, configurable: true, writable: true });
        }
        if (origSW) {
          Object.defineProperty(navigator, 'serviceWorker', origSW);
        } else {
          delete (navigator as any).serviceWorker;
        }
      }
    });

    it('P2-2: persists mediaCacheDisabled in fdb-sw-policy across Service Worker cold restarts and keeps policy intact during media purge', async () => {
      const buckets = new Map<string, Map<string, Response>>();
      const getBucket = (name: string) => {
        let store = buckets.get(name);
        if (!store) {
          store = new Map<string, Response>();
          buckets.set(name, store);
        }
        return store;
      };
      const putCalls: Array<{ bucket: string; key: string }> = [];
      const mockCaches = {
        keys: vi.fn(async () => Array.from(buckets.keys())),
        delete: vi.fn(async (name: string) => buckets.delete(name)),
        open: vi.fn(async (name: string) => {
          const store = getBucket(name);
          return {
            put: vi.fn(async (req: RequestInfo | URL, res: Response) => {
              const key = typeof req === 'string' ? req : (req instanceof Request ? req.url : String(req));
              putCalls.push({ bucket: name, key });
              store.set(key, res);
            }),
            match: vi.fn(async (req: RequestInfo | URL) => {
              const key = typeof req === 'string' ? req : (req instanceof Request ? req.url : String(req));
              return store.get(key);
            }),
            delete: vi.fn(async (req: RequestInfo | URL) => {
              const key = typeof req === 'string' ? req : (req instanceof Request ? req.url : String(req));
              return store.delete(key);
            }),
          };
        }),
      };

      // Pre-populate media cache bucket to prove purge removes tt-media* but preserves fdb-sw-policy
      getBucket(MEDIA_PROGRESSIVE_CACHE_NAME).set(
        'https://example.invalid/progressive/doc_r31?start=0&end=524287&type=arrayBuffer',
        new Response(new Uint8Array([9, 9, 9])),
      );
      getBucket(MEDIA_CACHE_NAME).set('https://example.invalid/m1', new Response('cached'));

      const origCaches = (globalThis as any).caches;
      const origClients = (globalThis as any).clients;
      Object.defineProperty(globalThis, 'caches', { value: mockCaches, configurable: true, writable: true });
      vi.spyOn(passcodeMeta, 'loadPasscodeMeta').mockResolvedValue(undefined);
      vi.spyOn(passcodeMeta, 'requestPasscodeStateLock').mockImplementation(async (cb) => cb());

      try {
        // 1. Main thread disables local cache -> persists fdb-sw-policy marker & purges tt-media*
        setLocalCacheEnabled(false);
        await clearMediaCacheStorage();
        await Promise.resolve();
        await Promise.resolve();

        expect(buckets.has(MEDIA_CACHE_NAME)).toBe(false);
        expect(buckets.has(MEDIA_PROGRESSIVE_CACHE_NAME)).toBe(false);
        expect(buckets.has(FDB_SW_POLICY_CACHE)).toBe(true);
        const marker = buckets.get(FDB_SW_POLICY_CACHE)?.get(FDB_SW_POLICY_URL);
        expect(marker).toBeDefined();
        expect(await marker!.text()).toBe('1');

        // 2. Simulate Service Worker cold restart (in-memory flag wiped to undefined)
        resetProgressiveMediaCachePolicyForTest();
        expect(isProgressiveMediaCacheDisabled()).toBe(false);

        // Cold-start lazy load reads persisted fdb-sw-policy marker
        expect(await loadProgressiveMediaCacheDisabled()).toBe(true);
        expect(isProgressiveMediaCacheDisabled()).toBe(true);

        // 3. Simulate another SW cold restart and invoke respondForProgressive directly
        resetProgressiveMediaCachePolicyForTest();
        putCalls.length = 0;
        const mockClient = {
          id: 'client_r31_1',
          postMessage: vi.fn((msg: any) => {
            if (msg?.type === 'requestPart') {
              const payload = new Uint8Array([1, 2, 3, 4]).buffer;
              const messageEvent = new MessageEvent('message', {
                data: {
                  type: 'partResponse',
                  messageId: msg.messageId,
                  result: {
                    type: 'PartInfo',
                    arrayBuffer: payload,
                    mimeType: 'video/mp4',
                    fullSize: 4,
                  },
                },
              });
              self.dispatchEvent(messageEvent);
            }
          }),
        };
        Object.defineProperty(globalThis, 'clients', {
          value: { get: vi.fn(async () => mockClient) },
          configurable: true,
          writable: true,
        });

        const response = await respondForProgressive({
          clientId: 'client_r31_1',
          request: new Request('https://example.invalid/progressive/doc_r31_cold', {
            headers: { range: 'bytes=0-3' },
          }),
        } as unknown as FetchEvent);

        expect(response.status).toBe(206);
        expect(isProgressiveMediaCacheDisabled()).toBe(true);
        expect(putCalls.some((c) => c.bucket.startsWith('tt-media'))).toBe(false);

        // 4. Re-enable via SW message -> clears fdb-sw-policy marker & survives cold restart as enabled
        let reenableWaitUntil: Promise<unknown> | undefined;
        handleProgressiveMessage({
          data: { type: 'setMediaCacheEnabled', enabled: true },
          waitUntil: (p: Promise<unknown>) => { reenableWaitUntil = p; },
        } as unknown as ExtendableMessageEvent);
        await reenableWaitUntil;
        expect(buckets.get(FDB_SW_POLICY_CACHE)?.has(FDB_SW_POLICY_URL)).toBe(false);

        resetProgressiveMediaCachePolicyForTest();
        expect(await loadProgressiveMediaCacheDisabled()).toBe(false);
        expect(isProgressiveMediaCacheDisabled()).toBe(false);
      } finally {
        resetProgressiveMediaCachePolicyForTest();
        if (origCaches === undefined) {
          delete (globalThis as any).caches;
        } else {
          Object.defineProperty(globalThis, 'caches', { value: origCaches, configurable: true, writable: true });
        }
        if (origClients === undefined) {
          delete (globalThis as any).clients;
        } else {
          Object.defineProperty(globalThis, 'clients', { value: origClients, configurable: true, writable: true });
        }
      }
    });
  });

  describe('SRV-R31-12 / P2-CHAL-01: mapGoPollToApiPoll parses poll option entities_json strings', () => {
    it('parses opt.entities_json and option_meta_json entities_json strings cleanly while ignoring malformed JSON', () => {
      const mapped = mapGoPollToApiPoll({
        poll_id: 'poll_r31_entities',
        channel_id: 'g_r31_ent',
        channel_type: 2,
        creator_uid: 'u_r31_me',
        question: '带富文本的投票',
        option_meta_json: JSON.stringify({
          1: {
            entities_json: JSON.stringify([
              { type: 'italic', offset: 0, length: 4 },
              { type: 'text_url', offset: 5, length: 4, url: 'https://example.invalid/docs' },
            ]),
          },
          2: {
            entities_json: '{not-valid-json',
          },
          3: {
            entities: [{ type: 'underline', offset: 0, length: 3 }],
            entities_json: JSON.stringify([{ type: 'bold', offset: 0, length: 3 }]),
          },
        }),
        options: [
          {
            index: 0,
            text: '加粗选项',
            vote_count: 0,
            entities_json: JSON.stringify([{ type: 'bold', offset: 0, length: 2 }]),
          },
          {
            index: 1,
            text: '斜体文本 查看文档',
            vote_count: 0,
          },
          {
            index: 2,
            text: '畸形JSON回退',
            vote_count: 0,
          },
          {
            index: 3,
            text: '数组优先',
            vote_count: 0,
          },
        ],
      }, 'u_r31_me');

      expect(mapped.summary.answers[0].text.entities).toEqual([
        { type: ApiMessageEntityTypes.Bold, offset: 0, length: 2 },
      ]);
      expect(mapped.summary.answers[1].text.entities).toEqual([
        { type: ApiMessageEntityTypes.Italic, offset: 0, length: 4 },
        { type: ApiMessageEntityTypes.TextUrl, offset: 5, length: 4, url: 'https://example.invalid/docs' },
      ]);
      expect(mapped.summary.answers[2].text.entities).toBeUndefined();
      expect(mapped.summary.answers[3].text.entities).toEqual([
        { type: ApiMessageEntityTypes.Underline, offset: 0, length: 3 },
      ]);
    });
  });

  describe('WEB-R31-11 [P1]: DownloadManager single-encoded Chinese filename', () => {
    it('sets raw filename on URL searchParams without double encodeURIComponent', () => {
      const src = readFileSync(DOWNLOAD_MANAGER_PATH, 'utf8');
      expect(src).toContain("url.searchParams.set('filename', filename)");
      expect(src).not.toContain("url.searchParams.set('filename', encodeURIComponent(filename))");

      const u = new URL('https://example.invalid/download/123');
      u.searchParams.set('filename', '季度财务报告.pdf');
      expect(new URL(u.toString()).searchParams.get('filename')).toBe('季度财务报告.pdf');
    });
  });

  describe('WEB-R31-12 [P1]: Voter & reactor entity hydration via updateEntities', () => {
    it('emits updateEntities with users map before returning from loadPollOptionResults and fetchMessageReactionsList', async () => {
      const groupTgId = goGroupIdToTgId('g_r31_voters');
      const msgNum = goMsgIdToTgNum(groupTgId, 'm_r31_react_1', undefined, 888);

      vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({
          votes: [{
            uid: 'u_r31_voter_1',
            option_index: 0,
            voted_at: 1767225600,
            username: 'voter1',
            nickname: '投票成员甲',
            avatar_url: '/media/v1.jpg',
          }],
          count: 1,
          next_offset: '',
        })
        .mockResolvedValueOnce({
          reactions: [{
            uid: 'u_r31_reactor_1',
            emoji: '👍',
            username: 'reactor1',
            nickname: '回应成员乙',
            avatar_url: '/media/r1.jpg',
            reacted_at: '2027-01-01T00:00:00Z',
          }],
          count: 1,
        });

      const pollRes = await dispatchFdbMethod('loadPollOptionResults', [{
        pollId: 'poll_r31_1',
        option: '0',
      }]);
      const voterTgId = goUserIdToTgId('u_r31_voter_1');
      expect(pollRes.users).toHaveLength(1);
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'updateEntities',
        users: expect.objectContaining({
          [voterTgId]: expect.objectContaining({ id: voterTgId, firstName: '投票成员甲' }),
        }),
      }));

      emittedUpdates = [];
      const reactRes = await dispatchFdbV34Method('fetchMessageReactionsList', [{
        chat: { id: groupTgId },
        messageId: msgNum,
      }]);
      const reactorTgId = goUserIdToTgId('u_r31_reactor_1');
      expect(reactRes.value.users).toHaveLength(1);
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'updateEntities',
        users: expect.objectContaining({
          [reactorTgId]: expect.objectContaining({ id: reactorTgId, firstName: '回应成员乙' }),
        }),
      }));
    });
  });

  describe('WEB-R31-14, 15, 16, 17, 18, 19, 20, 21 [P2]: Auth, Dead Routes, WS Sync, PollModal, Error Propagation, Content Settings, Pack & Birthday Toast', () => {
    it('WEB-R31-14: Auth.tsx maps AUTH_TOKEN_EXPIRED, auto-resets 2FA state, and refreshes QR on cancel', () => {
      const authSrc = readFileSync(AUTH_TSX_PATH, 'utf8');
      expect(authSrc).toContain("err?.code === 'AUTH_TOKEN_EXPIRED'");
      expect(authSrc).toContain('二步验证已超时，请重新登录');
      expect(authSrc).toMatch(/handleTwoFaSubmit[\s\S]*AUTH_TOKEN_EXPIRED[\s\S]*clearPending2FA[\s\S]*setTwoFaRequired\(false\)/);
      expect(authSrc).toMatch(/handleCancelTwoFa[\s\S]*authMode === 'qr'[\s\S]*loadQrLoginToken\(\)/);
    });

    it('WEB-R31-15: fetchCallConfig, fetchUnreadPollVotes, and readAllPollVotes return cleanly without dead 404 fetches', async () => {
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch');
      const groupTgId = goGroupIdToTgId('g_r31_dead');

      expect(await dispatchFdbMethod('fetchCallConfig', [])).toEqual({ shouldUseSctp: true });
      expect(await dispatchFdbMethod('fetchUnreadPollVotes', [{ chat: { id: groupTgId } }])).toEqual({
        messages: [],
        topics: [],
        totalCount: 0,
      });
      expect(await dispatchFdbMethod('readAllPollVotes', [{ chat: { id: groupTgId } }])).toBe(true);
      expect(apiSpy).not.toHaveBeenCalled();
    });

    it('WEB-R31-16: WS handles scheduled.created, saved_dialog.pinned, profile.updated, and privacy.updated', async () => {
      const groupId = 'g_r31_ws';
      const groupTgId = goGroupIdToTgId(groupId);
      const bobTgId = goUserIdToTgId('u_r31_ws_bob');

      // 1. scheduled.created (renewal fetch)
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValueOnce({
        scheduled: [{
          id: 'sm_renew_77',
          send_at: '2027-01-02T09:00:00Z',
          repeat_period_sec: 86400,
          silent: true,
          payload_json: JSON.stringify({ type: 1, text: '每日早报' }),
        }],
      });
      (fdbClient as any).handleWSEvent({
        type: 'scheduled.created',
        channel_id: groupId,
        channel_type: 2,
        payload: {
          scheduled_id: 'sm_renew_77',
          channel_id: groupId,
          channel_type: 2,
          send_at: 1798880400,
          repeat_period_sec: 86400,
          silent: true,
        },
      });
      await Promise.resolve();
      await Promise.resolve();
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'newScheduledMessage',
        chatId: groupTgId,
        message: expect.objectContaining({
          isScheduled: true,
          scheduleRepeatPeriod: 86400,
          isSilent: true,
        }),
      }));

      // 2. saved_dialog.pinned (c: and u: prefix support)
      emittedUpdates = [];
      (fdbClient as any).handleWSEvent({
        type: 'saved_dialog.pinned',
        payload: { peer_key: `c:${groupId}`, pinned: true },
      });
      (fdbClient as any).handleWSEvent({
        type: 'saved_dialog.pinned',
        payload: { peer_key: 'u:u_r31_ws_bob', pinned: false },
      });
      expect(emittedUpdates).toContainEqual({ '@type': 'updateSavedDialogPinned', id: groupTgId, isPinned: true });
      expect(emittedUpdates).toContainEqual({ '@type': 'updateSavedDialogPinned', id: bobTgId, isPinned: false });

      // 3. profile.updated
      emittedUpdates = [];
      (fdbClient as any).handleWSEvent({
        type: 'profile.updated',
        payload: { uid: 'u_r31_me', birthday: '1995-08-18' },
      });
      expect(fdbClient.currentUser?.birthday).toBe('1995-08-18');
      expect(emittedUpdates).toContainEqual(expect.objectContaining({
        '@type': 'updateUserFullInfo',
        fullInfo: expect.objectContaining({
          birthday: { day: 18, month: 8, year: 1995 },
        }),
      }));

      // 4. privacy.updated
      emittedUpdates = [];
      (fdbClient as any).handleWSEvent({
        type: 'privacy.updated',
        payload: {
          key: 'addedByPhone',
          rule: {
            visibility: 'contacts',
            allow_user_ids: ['u_r31_ws_bob'],
            block_user_ids: [],
            allow_chat_ids: [],
            block_chat_ids: [],
          },
        },
      });
      expect(emittedUpdates).toContainEqual({
        '@type': 'updatePrivacy',
        key: 'addByPhone',
        rules: {
          visibility: 'contacts',
          allowUserIds: [bobTgId],
          allowChatIds: [],
          blockUserIds: [],
          blockChatIds: [],
        },
      });
    });

    it('WEB-R31-17: PollModal enforces MIN_OPTIONS_COUNT = 2 matching Go server', () => {
      const pollModalSrc = readFileSync(POLL_MODAL_PATH, 'utf8');
      expect(pollModalSrc).toContain('const MIN_OPTIONS_COUNT = 2;');
    });

    it('WEB-R31-18: catches API errors cleanly, propagates Chinese 2FA errors, and catches enumerateDevices()', async () => {
      enableAiTools();
      vi.spyOn(fdbClient, 'apiFetch').mockRejectedValue(
        new FdbApiError('新设备登录未满 24 小时，暂无法修改二步验证', 403, 'SESSION_UNCONFIRMED'),
      );

      const twoFaRes = await dispatchFdbV34Method('updatePassword', ['oldPw', 'newPw123', 'hint']);
      expect(twoFaRes.value).toBe(false);
      expect(emittedToasts).toContain('新设备登录未满 24 小时，暂无法修改二步验证');
      expect(emittedUpdates).toContainEqual({
        '@type': 'updateTwoFaError',
        messageKey: { key: 'ErrorUnexpected' },
      });

      const pollAddRes = await dispatchFdbMethod('addPollAnswer', [{ pollId: 'p1', text: '选项C' }]);
      expect(pollAddRes).toBe(false);

      const commentRes = await dispatchFdbV34Method('sendGroupCallMessage', [{
        call: { id: 'call_1' },
        message: { text: '你好' },
      }]);
      expect(commentRes.value).toBe(false);

      const toneRes = await dispatchFdbV34Method('createAiTone', [{ title: 'T', prompt: 'P' }]);
      expect(toneRes.value).toBeUndefined();

      const groupCallSrc = readFileSync(GROUP_CALL_PATH, 'utf8');
      expect(groupCallSrc).toContain('catch (err: any)');
      expect(groupCallSrc).toContain('fdbClient.showToast');

      const hookSrc = readFileSync(WEBAPP_MEDIA_HOOK_PATH, 'utf8');
      expect(hookSrc).toMatch(/enumerateDevices\(\)\.then\([\s\S]*?\)\.catch\(\(\) =>/);
    });

    it('WEB-R31-19: fetchContentSettings reads sensitive_can_change with fallback to can_change_sensitive', async () => {
      vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({ sensitive_enabled: true, sensitive_can_change: false })
        .mockResolvedValueOnce({ sensitive_enabled: false, can_change_sensitive: false });

      expect(await dispatchFdbMethod('fetchContentSettings', [])).toEqual({
        isSensitiveEnabled: true,
        canChangeSensitive: false,
      });
      expect(await dispatchFdbMethod('fetchContentSettings', [])).toEqual({
        isSensitiveEnabled: false,
        canChangeSensitive: false,
      });
    });

    it('WEB-R31-20: zhHansPack includes AiToneLimitReachedPremium in Simplified Chinese', () => {
      expect(ZH_HANS_STRINGS.AiToneLimitReachedPremium).toBe('自定义风格数量已达上限。');
    });

    it('WEB-R31-21: SuggestedBirthday delegates toast to settings.ts post-success and updateBirthday returns false on error', async () => {
      vi.spyOn(fdbClient, 'apiFetch').mockRejectedValueOnce(new FdbApiError('更新生日失败', 500));
      const failRes = await dispatchFdbV34Method('updateBirthday', [{ day: 1, month: 5, year: 1998 }]);
      expect(failRes.value).toBe(false);
      expect(fdbClient.currentUser?.birthday).toBeUndefined();

      const suggestedSrc = readFileSync(SUGGESTED_BIRTHDAY_PATH, 'utf8');
      expect(suggestedSrc).not.toContain('showNotification(');
      expect(suggestedSrc).toContain("updateBirthday({ birthday, successMessage: '已采纳好友建议的生日' })");

      const settingsSrc = readFileSync(SETTINGS_ACTIONS_PATH, 'utf8');
      expect(settingsSrc).toMatch(/if \(!result\) return;[\s\S]*?if \(successMessage\)[\s\S]*?actions\.showNotification\(\{ message: successMessage, tabId \}\)/);
    });

    it('Version 4.6.23 pins align across appUpdater, public/fdb-version.json, and vite.config.ts', () => {
      expect(FDB_CLIENT_VERSION).toBe('4.6.23');
      const manifest = JSON.parse(readFileSync(VERSION_MANIFEST_PATH, 'utf8'));
      expect(manifest.version).toBe('4.6.23');
      expect(String(manifest.changelog)).toContain('v4.6.23');
      const viteSrc = readFileSync(VITE_CONFIG_PATH, 'utf8');
      expect(viteSrc).toMatch(/FDB_APP_VERSION \|\| '4\.6\.23'/);
      expect(viteSrc).toContain('v4.6.23：');
    });
  });
});
