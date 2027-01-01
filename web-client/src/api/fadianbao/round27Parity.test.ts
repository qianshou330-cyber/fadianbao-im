import { existsSync, readFileSync } from 'node:fs';
import path from 'node:path';
import {
  afterEach, beforeEach, describe, expect, it, vi,
} from 'vitest';

import { ApiMediaFormat, ApiMessageEntityTypes } from '../types';
import { getIsChatMuted } from '../../global/helpers/notifications';
import { addNotifyException } from '../../global/reducers/settings';
import { FDB_CLIENT_VERSION } from './appUpdater';
import { FdbApiError, fdbClient, mapGoTypingActionToApiType } from './client';
import {
  canInteractWithPeer,
  DEFAULT_FDB_FEATURE_FLAGS,
  fdbFeatureFlags,
  NO_ADMIN_BYPASS_FLAGS,
} from './featureFlags';
import { groupCallMesh, parseSfuTrackAttribution } from './groupCallMesh';
import {
  goGroupIdToTgId, goMsgIdToTgNum, goUserIdToTgId, tgMsgNumToGoId,
} from './idMap';
import {
  apiEntitiesToServerEntities,
  mapGoAuditMessageToApiMessage,
  mapGoReactionsToApiReactions,
  mapGoSessionToApiSession,
  registerMediaUrl,
  serverEntitiesToApiEntities,
} from './mappers';
import { dispatchFdbMethod, REACTION_TGS_BY_EMOJI } from './methods';
import { dispatchFdbV34Method, mapSearchTypeToMediaFilter } from './methodsV34';
import {
  getBuiltinAnimatedEmojiEffectsSet,
  getBuiltinAnimatedEmojiSet,
  getBuiltinDiceStickerSet,
} from './stickers';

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

describe('Round 27 Web A v4.6.20 Parity Suite', () => {
  beforeEach(() => {
    resetFlagsToDefaults();
  });

  afterEach(() => {
    vi.restoreAllMocks();
    ((fdbClient as any).typingTimers as Map<string, number> | undefined)?.forEach((t) => window.clearTimeout(t));
    ((fdbClient as any).typingTimers as Map<string, number> | undefined)?.clear();
    groupCallMesh.leave();
    resetFlagsToDefaults();
  });

  describe('1. Version bump & 70 boolean feature flags', () => {
    it('bumps version to 4.6.23 in appUpdater and public/fdb-version.json', () => {
      expect(FDB_CLIENT_VERSION).toBe('4.6.23');
      const manifest = JSON.parse(readFileSync(VERSION_MANIFEST_PATH, 'utf8'));
      expect(manifest.version).toBe('4.6.23');
      expect(String(manifest.changelog)).toContain('v4.6.23');
    });

    it('defines exactly 70 boolean flags with locked defaults and global non-bypass on allow_custom_proxy & allow_ai_tools', () => {
      const keys = Object.keys(DEFAULT_FDB_FEATURE_FLAGS);
      expect(keys).toHaveLength(70);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_location_share).toBe(false);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_contact_share).toBe(false);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_custom_proxy).toBe(false);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_cloud_drafts).toBe(true);
      expect(DEFAULT_FDB_FEATURE_FLAGS.allow_channel_comments).toBe(true);

      expect(NO_ADMIN_BYPASS_FLAGS.has('allow_custom_proxy')).toBe(true);
      expect(NO_ADMIN_BYPASS_FLAGS.has('allow_user_register')).toBe(true);

      // Even when admin_bypass_flags=true and user is admin, global non-bypass flags stay false!
      fdbFeatureFlags.applyServerSettings({
        is_admin: true,
        admin_bypass_flags: true,
        features: {
          allow_custom_proxy: false,
          allow_user_register: false,
          allow_location_share: false,
        },
      });
      expect(fdbFeatureFlags.isAllowed('allow_custom_proxy')).toBe(false);
      expect(fdbFeatureFlags.isAllowed('allow_user_register')).toBe(false);
      // Regular non-global flags still allow admin bypass
      expect(fdbFeatureFlags.isAllowed('allow_location_share')).toBe(true);
    });

    it('enforces canInteractWithPeer for allow_stranger_dm and allow_saved_messages', () => {
      fdbFeatureFlags.applyServerSettings({
        is_admin: false,
        admin_bypass_flags: false,
        features: {
          allow_stranger_dm: false,
          allow_saved_messages: false,
        },
      });
      expect(canInteractWithPeer({ id: '100', isSelf: true }, '100')).toBe(false);
      expect(canInteractWithPeer({ id: '200', isContact: false, isVerified: false }, '100')).toBe(false);
      expect(canInteractWithPeer({ id: '201', isContact: true }, '100')).toBe(true);
      expect(canInteractWithPeer({ id: '202', isVerified: true }, '100')).toBe(true);

      fdbFeatureFlags.applyServerSettings({
        features: { allow_stranger_dm: true, allow_saved_messages: true },
      });
      expect(canInteractWithPeer({ id: '100', isSelf: true }, '100')).toBe(true);
      expect(canInteractWithPeer({ id: '200', isContact: false }, '100')).toBe(true);
    });
  });

  describe('2. Mappers (P0-WEB-1, P0-WEB-4, P1 Audio/Waveform/Blockquote/Call/Comments/Location/Contact/Session)', () => {
    it('backfills history reactions with standard emoji, ce:<docId> custom emoji, and chosenOrder', () => {
      const mapped = mapGoReactionsToApiReactions({
        '👍': ['u_alice', 'u_bob'],
        'ce:909001': ['u_bob', 'u_carol'],
        'custom:909015': ['u_alice'],
      }, 'u_alice', 1700000000);

      expect(mapped).toBeDefined();
      expect(mapped?.canSeeList).toBe(true);
      expect(mapped?.results).toHaveLength(3);

      const thumbs = mapped?.results.find((r) => r.reaction.type === 'emoji' && r.reaction.emoticon === '👍');
      expect(thumbs?.count).toBe(2);
      expect(thumbs?.chosenOrder).toBe(0);

      const ce1 = mapped?.results.find((r) => r.reaction.type === 'custom' && r.reaction.documentId === '909001');
      expect(ce1?.count).toBe(2);
      expect(ce1?.chosenOrder).toBeUndefined();

      const ce2 = mapped?.results.find((r) => r.reaction.type === 'custom' && r.reaction.documentId === '909015');
      expect(ce2?.count).toBe(1);
      expect(ce2?.chosenOrder).toBe(1);

      // Verify full mapGoAuditMessageToApiMessage hydrates msg.reactions
      const msg = mapGoAuditMessageToApiMessage({
        message_id: 'm_react_1',
        tg_msg_id: 101,
        channel_id: 'g_react',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({ type: 1, text: 'hello' }),
        reactions: { '❤️': ['u_alice'], 'ce:909013': ['u_alice', 'u_bob'] },
        created_at: '2026-12-23T01:00:00Z',
      }, goGroupIdToTgId('g_react'), 'u_alice', 'g_react');

      expect(msg.reactions?.results).toHaveLength(2);
      expect(msg.reactions?.results[0].chosenOrder).toBe(0);
      expect(msg.reactions?.results[1].reaction).toEqual({ type: 'custom', documentId: '909013' });
      expect(msg.reactions?.results[1].chosenOrder).toBe(1);

      // Malformed / whitespace / empty custom keys skipped; uppercase CE:/CUSTOM: normalized
      const edgeMapped = mapGoReactionsToApiReactions({
        '   ': ['u_alice'],
        'ce:': ['u_bob'],
        'custom:': ['u_bob'],
        'CE:909003': ['u_bob', ' u_bob '],
        'CUSTOM:909005': ['u_alice'],
      }, 'u_alice', 1700000000);
      expect(edgeMapped?.results).toHaveLength(2);
      expect(edgeMapped?.results[0]).toMatchObject({
        reaction: { type: 'custom', documentId: '909003' },
        count: 1,
      });
      expect(edgeMapped?.results[1]).toMatchObject({
        reaction: { type: 'custom', documentId: '909005' },
        count: 1,
        chosenOrder: 0,
      });

      // Empty msg.reactions: {} falls back to payload.reactions
      const fallbackReactMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_react_fallback',
        tg_msg_id: 102,
        channel_id: 'g_react',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({ type: 1, text: 'hello', reactions: { '🎉': ['u_alice'] } }),
        reactions: {},
        created_at: '2026-12-23T01:00:00Z',
      }, goGroupIdToTgId('g_react'), 'u_alice', 'g_react');
      expect(fallbackReactMsg.reactions?.results).toHaveLength(1);
      expect(fallbackReactMsg.reactions?.results[0]).toMatchObject({
        reaction: { type: 'emoji', emoticon: '🎉' },
        count: 1,
        chosenOrder: 0,
      });

      // Mixed-case & prefix-alias keys (ce: / CE: / custom:) merge into one pill with unioned UIDs
      const mergedMapped = mapGoReactionsToApiReactions({
        'ce:909003': ['u_alice'],
        'CE:909003': ['u_bob'],
        'custom:909003': ['u_alice'],
        ' 👍 ': ['u_alice'],
        '👍': ['u_bob', ' u_alice '],
      }, 'u_alice', 1700000100);
      expect(mergedMapped?.results).toHaveLength(2);
      expect(mergedMapped?.results[0]).toEqual({
        reaction: { type: 'custom', documentId: '909003' },
        count: 2,
        chosenOrder: 0,
      });
      expect(mergedMapped?.results[1]).toEqual({
        reaction: { type: 'emoji', emoticon: '👍' },
        count: 2,
        chosenOrder: 1,
      });
      expect(mergedMapped?.recentReactions?.filter(
        (r) => r.reaction.type === 'custom' && r.reaction.documentId === '909003',
      )).toHaveLength(2);
    });

    it('maps forwardInfo from MTProto, channel posts, and REST forwarded_from', () => {
      const tgChatId = goGroupIdToTgId('g_fwd');

      const mtprotoFwd = mapGoAuditMessageToApiMessage({
        message_id: 'm_fwd_1',
        tg_msg_id: 201,
        channel_id: 'g_fwd',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'forwarded text',
          fwd_from_uid: 'u_orig',
          fwd_from_name: 'Alice Origin',
          fwd_date: 1700001111,
        }),
      }, tgChatId, 'u_me', 'g_fwd');

      expect(mtprotoFwd.forwardInfo).toMatchObject({
        date: 1700001111,
        isChannelPost: false,
        fromId: goUserIdToTgId('u_orig'),
        hiddenUserName: 'Alice Origin',
      });

      const restFwd = mapGoAuditMessageToApiMessage({
        message_id: 'm_fwd_2',
        tg_msg_id: 202,
        channel_id: 'g_fwd',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'rest forwarded',
          forwarded_from: 'External Sender',
        }),
      }, tgChatId, 'u_me', 'g_fwd');

      expect(restFwd.forwardInfo?.hiddenUserName).toBe('External Sender');
      expect(restFwd.forwardInfo?.isChannelPost).toBe(false);

      // Signed broadcast channel post (Contract W1-5 / WEB-08)
      const signedBroadcastFwd = mapGoAuditMessageToApiMessage({
        message_id: 'm_fwd_3',
        tg_msg_id: 203,
        channel_id: 'g_fwd',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'channel post',
          fwd_from_is_broadcast: true,
          fwd_from_channel_id: 'g_news',
          fwd_from_post_id: 77,
          fwd_from_name: 'News Desk',
          fwd_post_author: 'Editor A',
        }),
      }, tgChatId, 'u_me', 'g_fwd');

      expect(signedBroadcastFwd.forwardInfo).toMatchObject({
        isChannelPost: true,
        fromChatId: goGroupIdToTgId('g_news'),
        fromId: goGroupIdToTgId('g_news'),
        channelPostId: 77,
        postAuthorTitle: 'Editor A',
      });

      // Unsigned broadcast channel post (never duplicate channel name as postAuthorTitle)
      const unsignedBroadcastFwd = mapGoAuditMessageToApiMessage({
        message_id: 'm_fwd_4',
        tg_msg_id: 204,
        channel_id: 'g_fwd',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'unsigned channel post',
          fwd_from_is_broadcast: true,
          fwd_from_channel_id: 'g_news',
          fwd_from_post_id: 78,
          fwd_from_name: 'News Desk',
        }),
      }, tgChatId, 'u_me', 'g_fwd');

      expect(unsignedBroadcastFwd.forwardInfo?.isChannelPost).toBe(true);
      expect(unsignedBroadcastFwd.forwardInfo?.fromId).toBe(goGroupIdToTgId('g_news'));
      expect(unsignedBroadcastFwd.forwardInfo?.postAuthorTitle).toBeUndefined();

      // Non-broadcast group forward (isChannelPost must be false and fromId prefers fwd_from_uid)
      const groupFwd = mapGoAuditMessageToApiMessage({
        message_id: 'm_fwd_5',
        tg_msg_id: 205,
        channel_id: 'g_fwd',
        channel_type: 2,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'group forward',
          fwd_from_channel_id: 'g_grp',
          fwd_from_uid: 'u_orig',
          fwd_from_name: 'Alice',
        }),
      }, tgChatId, 'u_me', 'g_fwd');

      expect(groupFwd.forwardInfo?.isChannelPost).toBe(false);
      expect(groupFwd.forwardInfo?.fromChatId).toBe(goGroupIdToTgId('g_grp'));
      expect(groupFwd.forwardInfo?.fromId).toBe(goUserIdToTgId('u_orig'));
      expect(groupFwd.forwardInfo?.postAuthorTitle).toBeUndefined();
    });

    it('maps msgType=12 dice, msgType=3 audio vs document, msgType=4 real waveform, msgType=10/call_event phoneCall, Blockquote canCollapse, comments, location, contact, and session dedup', () => {
      const tgChatId = goGroupIdToTgId('g_media');

      // 3D Dice
      const diceMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_dice_1',
        tg_msg_id: 301,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 12,
        payload_json: JSON.stringify({ type: 12, dice_emoticon: '🎰', dice_value: 64 }),
      }, tgChatId, 'u_me', 'g_media');
      expect(diceMsg.content.dice).toEqual({ mediaType: 'dice', emoticon: '🎰', value: 64 });
      expect(diceMsg.content.text).toBeUndefined();

      // Audio file (msgType=3 with .mp3) -> content.audio
      const audioMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_aud_1',
        tg_msg_id: 302,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 3,
        payload_json: JSON.stringify({
          type: 3,
          file_id: 'f_mp3_1',
          url: '/api/v1/media/f_mp3_1/orig',
          file_name: 'song.mp3',
          mime_type: 'audio/mpeg',
          size_bytes: 321000,
          duration_ms: 185000,
          title: 'Moonlight',
          performer: 'Artist',
        }),
      }, tgChatId, 'u_me', 'g_media');
      expect(audioMsg.content.audio).toMatchObject({
        mediaType: 'audio',
        fileName: 'song.mp3',
        mimeType: 'audio/mpeg',
        duration: 185,
        title: 'Moonlight',
        performer: 'Artist',
      });
      expect(audioMsg.content.document).toBeUndefined();

      // Voice without waveform -> waveform is undefined (no fake 20-bar placeholder!)
      const voiceNoWave = mapGoAuditMessageToApiMessage({
        message_id: 'm_v_1',
        tg_msg_id: 303,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 4,
        payload_json: JSON.stringify({
          type: 4,
          file_id: 'f_ogg_1',
          url: '/api/v1/media/f_ogg_1/orig',
          duration_ms: 4000,
        }),
      }, tgChatId, 'u_me', 'g_media');
      expect(voiceNoWave.content.voice?.waveform).toBeUndefined();

      // Voice with waveform -> preserved
      const voiceWithWave = mapGoAuditMessageToApiMessage({
        message_id: 'm_v_2',
        tg_msg_id: 304,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 4,
        payload_json: JSON.stringify({
          type: 4,
          file_id: 'f_ogg_2',
          url: '/api/v1/media/f_ogg_2/orig',
          duration_ms: 4000,
          waveform: [5, 10, 20, 30],
        }),
      }, tgChatId, 'u_me', 'g_media');
      expect(voiceWithWave.content.voice?.waveform).toEqual([5, 10, 20, 30]);

      // Phone Call bubble (msgType=10 & call_event=true)
      const callMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_call_1',
        tg_msg_id: 305,
        channel_id: 'g_media',
        channel_type: 1,
        from_uid: 'u_bob',
        msg_type: 10,
        payload_json: JSON.stringify({
          type: 10,
          call_id: 'call_abc',
          is_video: true,
          reason: 'hangup',
          call_duration: 92,
        }),
      }, tgChatId, 'u_me');
      expect(callMsg.content.action).toEqual({
        mediaType: 'action',
        type: 'phoneCall',
        callId: 'call_abc',
        isVideo: true,
        reason: 'hangup',
        duration: 92,
      });

      const missedCallMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_call_2',
        tg_msg_id: 306,
        channel_id: 'g_media',
        channel_type: 1,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          call_event: true,
          call_id: 'call_miss',
          reason: 'missed',
        }),
      }, tgChatId, 'u_me');
      expect(missedCallMsg.content.action).toEqual({
        mediaType: 'action',
        type: 'phoneCall',
        callId: 'call_miss',
        reason: 'missed',
      });

      // Blockquote canCollapse round-trip
      const serverEnts = apiEntitiesToServerEntities([
        { type: ApiMessageEntityTypes.Blockquote, offset: 0, length: 12, canCollapse: true },
      ]);
      expect(serverEnts).toEqual([{ type: 'blockquote', offset: 0, length: 12, collapsed: true }]);
      const restoredEnts = serverEntitiesToApiEntities(serverEnts);
      expect(restoredEnts).toEqual([
        { type: ApiMessageEntityTypes.Blockquote, offset: 0, length: 12, canCollapse: true },
      ]);

      // Channel comments flag & comment_count
      const postWithComments = mapGoAuditMessageToApiMessage({
        message_id: 'm_post_1',
        tg_msg_id: 307,
        channel_id: 'g_chan',
        channel_type: 2,
        from_uid: 'u_admin',
        msg_type: 1,
        payload_json: JSON.stringify({ type: 1, text: 'Channel announcement' }),
        comment_count: 5,
      }, goGroupIdToTgId('g_chan'), 'u_me', 'g_chan', true);
      expect(postWithComments.hasComments).toBe(true);

      fdbFeatureFlags.applyServerSettings({ features: { allow_channel_comments: false } });
      const postCommentsDisabled = mapGoAuditMessageToApiMessage({
        message_id: 'm_post_2',
        tg_msg_id: 308,
        channel_id: 'g_chan',
        channel_type: 2,
        from_uid: 'u_admin',
        msg_type: 1,
        payload_json: JSON.stringify({ type: 1, text: 'Channel announcement 2' }),
        comment_count: 5,
      }, goGroupIdToTgId('g_chan'), 'u_me', 'g_chan', true);
      expect(postCommentsDisabled.hasComments).toBeUndefined();
      resetFlagsToDefaults();

      // Location cards: geo, venue, geoLive
      const geoMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_loc_1',
        tg_msg_id: 309,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 1,
        payload_json: JSON.stringify({ type: 1, kind: 'location', location: { lat: 31.2304, long: 121.4737 } }),
      }, tgChatId, 'u_me');
      expect(geoMsg.content.location).toEqual({
        mediaType: 'geo',
        geo: { lat: 31.2304, long: 121.4737, accessHash: '0' },
      });

      const venueMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_loc_2',
        tg_msg_id: 310,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          kind: 'location',
          location: { lat: 39.9042, long: 116.4074, title: '天安门广场', address: '北京市东城区' },
        }),
      }, tgChatId, 'u_me');
      expect(venueMsg.content.location).toMatchObject({
        mediaType: 'venue',
        title: '天安门广场',
        address: '北京市东城区',
      });

      const liveMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_loc_3',
        tg_msg_id: 311,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          kind: 'location',
          location: { lat: 22.5431, long: 114.0579, period: 900, heading: 120 },
        }),
      }, tgChatId, 'u_me');
      expect(liveMsg.content.location).toMatchObject({
        mediaType: 'geoLive',
        period: 900,
        heading: 120,
      });

      // Contact card
      const contactMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_contact_1',
        tg_msg_id: 312,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          kind: 'contact',
          contact: { first_name: '张三', last_name: '经理', phone_number: '+8613800138000', user_uid: 'u_zhang' },
        }),
      }, tgChatId, 'u_me');
      expect(contactMsg.content.contact).toEqual({
        mediaType: 'contact',
        firstName: '张三',
        lastName: '经理',
        phoneNumber: '+8613800138000',
        userId: goUserIdToTgId('u_zhang'),
      });

      // URL-only audio (.mp3 in URL with omitted file_name) -> content.audio
      const urlOnlyAudioMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_aud_urlonly',
        tg_msg_id: 313,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 3,
        payload_json: JSON.stringify({
          type: 3,
          file_id: 'fa_urlonly',
          url: '/api/v1/media/fa_urlonly/track_demo.mp3',
        }),
      }, tgChatId, 'u_me', 'g_media');
      expect(urlOnlyAudioMsg.content.audio).toMatchObject({
        mediaType: 'audio',
        mimeType: 'audio/mpeg',
        fileName: 'track_demo.mp3',
      });
      expect(urlOnlyAudioMsg.content.document).toBeUndefined();

      // msg_type=1 call_event / location / contact / dice with realistic fallback text must NOT duplicate content.text
      const callWithFallbackText = mapGoAuditMessageToApiMessage({
        message_id: 'm_call_fb_text',
        tg_msg_id: 314,
        channel_id: 'g_media',
        channel_type: 1,
        from_uid: 'u_bob',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          call_event: true,
          call_id: 'call_fb_1',
          reason: 'hangup',
          call_duration: 45,
          text: '📞 语音通话 00:45',
        }),
      }, tgChatId, 'u_me');
      expect(callWithFallbackText.content.action?.type).toBe('phoneCall');
      expect(callWithFallbackText.content.text).toBeUndefined();

      const locWithFallbackText = mapGoAuditMessageToApiMessage({
        message_id: 'm_loc_fb_text',
        tg_msg_id: 315,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          kind: 'location',
          location: { lat: 31.2304, long: 121.4737 },
          text: '📍 位置 (31.23040, 121.47370)',
        }),
      }, tgChatId, 'u_me');
      expect(locWithFallbackText.content.location?.mediaType).toBe('geo');
      expect(locWithFallbackText.content.text).toBeUndefined();

      const contactWithFallbackText = mapGoAuditMessageToApiMessage({
        message_id: 'm_contact_fb_text',
        tg_msg_id: 316,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          kind: 'contact',
          contact: { first_name: '李四', phone_number: '+8613900139000' },
          text: '👤 李四 (+8613900139000)',
        }),
      }, tgChatId, 'u_me');
      expect(contactWithFallbackText.content.contact?.firstName).toBe('李四');
      expect(contactWithFallbackText.content.text).toBeUndefined();

      const diceWithFallbackText = mapGoAuditMessageToApiMessage({
        message_id: 'm_dice_fb_text',
        tg_msg_id: 317,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          dice_emoticon: '🎲',
          dice_value: 5,
          text: '🎲',
        }),
      }, tgChatId, 'u_me');
      expect(diceWithFallbackText.content.dice).toEqual({ mediaType: 'dice', emoticon: '🎲', value: 5 });
      expect(diceWithFallbackText.content.text).toBeUndefined();

      // msg_type=1 with webPage link preview MUST still preserve content.text
      const linkPreviewMsg = mapGoAuditMessageToApiMessage({
        message_id: 'm_link_preview_1',
        tg_msg_id: 318,
        channel_id: 'g_media',
        channel_type: 2,
        from_uid: 'u_me',
        msg_type: 1,
        payload_json: JSON.stringify({
          type: 1,
          text: 'See https://example.com/news',
          link_preview: { url: 'https://example.com/news', title: 'Example News', description: 'Breaking' },
        }),
      }, tgChatId, 'u_me');
      expect(linkPreviewMsg.content.webPage).toBeDefined();
      expect(linkPreviewMsg.content.text?.text).toBe('See https://example.com/news');

      // Session IP/country dedup (complete GoUserSession DTO)
      const session = mapGoSessionToApiSession({
        session_id: 's_1',
        uid: 'u_me',
        device_name: 'Chrome',
        platform: 'Web',
        ip_addr: '127.0.0.1',
        user_agent: 'Chrome/130',
        created_at: '2026-12-23T00:00:00Z',
        last_active_at: '2026-12-23T01:00:00Z',
      }, 's_1');
      expect(session.ip).toBe('安全加密连接');
      expect(session.country).toBe('');
      expect(session.areSecretChatsEnabled).toBe(false);
    });
  });

  describe('3. Builtin 282 .tgs Animated Emojis, Effects, 6 Dice Packs & 😮 Reaction', () => {
    it('wires all builtin animated emojis, effects, 6 dice games with keycap \\u20E3, and every docId exists on disk', async () => {
      const animated = await dispatchFdbMethod('fetchAnimatedEmojis', []);
      const effects = await dispatchFdbMethod('fetchAnimatedEmojiEffects', []);

      expect(animated?.stickers?.length).toBeGreaterThanOrEqual(32);
      expect(effects?.stickers?.length).toBeGreaterThanOrEqual(10);

      for (const st of [...animated.stickers, ...effects.stickers]) {
        expect(st.isLottie).toBe(true);
        const filePath = path.join(BUILTIN_STICKERS_DIR, `${st.id}.tgs`);
        expect(existsSync(filePath), `Missing builtin TGS file: ${filePath}`).toBe(true);
      }

      // Check all 6 dice packs
      const diceExpectations: Array<{ emoji: string; count: number; isSlot?: boolean }> = [
        { emoji: '🎰', count: 21, isSlot: true },
        { emoji: '🎲', count: 7 },
        { emoji: '🎯', count: 7 },
        { emoji: '🏀', count: 6 },
        { emoji: '⚽', count: 6 },
        { emoji: '🎳', count: 7 },
      ];

      for (const spec of diceExpectations) {
        const res = await dispatchFdbMethod('fetchDiceStickers', [{ emoji: spec.emoji }]);
        expect(res, `Missing dice pack for ${spec.emoji}`).toBeDefined();
        expect(res.stickers).toHaveLength(spec.count);
        expect(res.stickers[0].emoji).toBe('#\u20E3');
        if (spec.isSlot) {
          expect(res.stickers[0].id).toBe('909100');
          expect(res.stickers[20].id).toBe('909120');
        } else {
          for (let v = 1; v < spec.count; v += 1) {
            expect(res.stickers[v].emoji).toBe(`${v}\u20E3`);
          }
        }
        for (const st of res.stickers) {
          const filePath = path.join(BUILTIN_STICKERS_DIR, `${st.id}.tgs`);
          expect(existsSync(filePath), `Missing dice TGS file: ${filePath}`).toBe(true);
        }
      }

      // Direct helper sanity
      expect(getBuiltinAnimatedEmojiSet().stickers.some((s) => s.id === '909001' && s.emoji === '😂')).toBe(true);
      expect(getBuiltinAnimatedEmojiEffectsSet().stickers.length).toBeGreaterThan(0);
      expect(getBuiltinDiceStickerSet('🎲')?.stickers.length).toBe(7);

      // '😮' reaction TGS asset verified on disk
      const surprised = REACTION_TGS_BY_EMOJI['😮'];
      expect(surprised).toBeDefined();
      expect(existsSync(path.join(BUILTIN_STICKERS_DIR, `${surprised.iconDocId}.tgs`))).toBe(true);
      if (surprised.aroundDocId) {
        expect(existsSync(path.join(BUILTIN_STICKERS_DIR, `${surprised.aroundDocId}.tgs`))).toBe(true);
      }
    });
  });

  describe('4. Chat Themes, Notification Timed Mute, Unread Badges, Cloud Drafts, Edit Media/Scheduled & Static Map', () => {
    it('returns official ApiChatTheme[] with classic/night ApiThemeSettings, hex colors, integer wallpaper colors, and emits updateChatFullInfo on setShareTheme/setChatTheme', async () => {
      const res = await dispatchFdbMethod('fetchChatThemes', []);
      expect(res.chatThemes.length).toBeGreaterThanOrEqual(5);
      for (const theme of res.chatThemes) {
        expect(theme.emoticon).toBeTruthy();
        expect(Array.isArray(theme.settings)).toBe(true);
        const light = theme.settings.find((s: any) => s.baseTheme === 'classic');
        const dark = theme.settings.find((s: any) => s.baseTheme === 'night');
        expect(light).toBeDefined();
        expect(dark).toBeDefined();
        expect(light.accentColor).toMatch(/^#[0-9A-Fa-f]{6}$/);
        expect(Array.isArray(light.outgoingColors)).toBe(true);
        expect(typeof light.wallpaper.settings.backgroundColor).toBe('number');
        expect(typeof dark.wallpaper.settings.backgroundColor).toBe('number');
      }

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);
      const chatId = goGroupIdToTgId('g_theme_1');

      await dispatchFdbMethod('setShareTheme', [{ peer: { id: chatId }, theme: { emoticon: '🌊' } }]);
      expect(apiSpy).toHaveBeenCalledWith(
        '/api/v1/channels/prefs',
        expect.objectContaining({ method: 'PUT' }),
      );
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateChatFullInfo',
        id: chatId,
        fullInfo: { peerTheme: { type: 'emoticon', emoticon: '🌊' } },
      }));
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updatePeerTheme',
        id: chatId,
        peerTheme: { type: 'emoticon', emoticon: '🌊' },
      }));
    });

    it('hydrates notifyExceptionById with timed/indefinite mute, ignores expired mute, maps real unread badges, and gates cloud drafts', async () => {
      const futureIso = new Date(Date.now() + 3600 * 1000).toISOString();
      const pastIso = new Date(Date.now() - 3600 * 1000).toISOString();
      const gMutedId = goGroupIdToTgId('g_muted');
      const gTimedId = goGroupIdToTgId('g_timed');
      const gExpiredId = goGroupIdToTgId('g_expired');

      const gStaleUnmutedId = goGroupIdToTgId('g_stale_unmuted');

      vi.spyOn(fdbClient, 'isAuthenticated').mockReturnValue(true);
      fdbClient.currentUser = {
        uid: 'u_me', username: 'me', nickname: 'Me', role: 'member',
      };
      vi.spyOn(fdbClient, 'refreshContactsCache').mockResolvedValue(undefined);
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({
        dialogs: [
          {
            channel_id: 'g_muted',
            channel_type: 2,
            group: { group_id: 'g_muted', name: 'Muted Forever', owner_uid: 'u_me' },
            is_muted: true,
            unread_count: 3,
            unread_mentions_count: 2,
            unread_reactions_count: 4,
            draft_text: 'cloud draft',
          },
          {
            channel_id: 'g_timed',
            channel_type: 2,
            group: { group_id: 'g_timed', name: 'Timed Mute', owner_uid: 'u_me' },
            is_muted: true,
            mute_until: futureIso,
            unread_count: 1,
          },
          {
            channel_id: 'g_expired',
            channel_type: 2,
            group: { group_id: 'g_expired', name: 'Expired Mute', owner_uid: 'u_me' },
            is_muted: true,
            mute_until: pastIso,
            unread_count: 0,
          },
          {
            channel_id: 'g_stale_unmuted',
            channel_type: 2,
            group: { group_id: 'g_stale_unmuted', name: 'Explicit Unmuted With Stale Future', owner_uid: 'u_me' },
            is_muted: false,
            mute_until: futureIso,
            unread_count: 0,
          },
        ],
        next_cursor: '',
        has_more: false,
      });

      const res = await dispatchFdbMethod('fetchChats', [{ limit: 30 }]);
      expect(res.notifyExceptionById[gMutedId]).toEqual({ mutedUntil: 2147483647, hasSound: false });
      expect(res.notifyExceptionById[gTimedId]?.hasSound).toBe(false);
      expect(res.notifyExceptionById[gTimedId]?.mutedUntil).toBeGreaterThan(Math.floor(Date.now() / 1000));
      expect(res.notifyExceptionById[gExpiredId]).toBeUndefined();
      // Explicit is_muted: false with stale future mute_until must stay unmuted (matching Go apns_push.go)
      expect(res.notifyExceptionById[gStaleUnmutedId]).toBeUndefined();
      expect(res.threadReadStatesById[gMutedId].unreadMentionsCount).toBe(2);
      expect(res.threadReadStatesById[gMutedId].unreadReactionsCount).toBe(4);
      expect(res.draftsById[gMutedId]?.text?.text).toBe('cloud draft');

      // When allow_cloud_drafts=false, draftsById is empty, fetchDrafts returns [], and saveDraft skips API call
      fdbFeatureFlags.applyServerSettings({ features: { allow_cloud_drafts: false } });
      const resNoDrafts = await dispatchFdbMethod('fetchChats', [{ limit: 30 }]);
      expect(resNoDrafts.draftsById[gMutedId]).toBeUndefined();
      expect(await dispatchFdbMethod('fetchDrafts', [])).toEqual([]);
      expect(await dispatchFdbMethod('loadAllDrafts', [])).toEqual([]);

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });
      apiSpy.mockClear();
      const saveRes = await dispatchFdbMethod('saveDraft', [{ chat: { id: gMutedId }, draft: { text: { text: 'abc' } } }]);
      expect(saveRes).toBe(false);
      expect(apiSpy).not.toHaveBeenCalled();

      // updateChatNotifySettings for isSilentPosting ONLY must NOT clobber mute state
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);
      apiSpy.mockClear();
      emitSpy.mockClear();
      await dispatchFdbMethod('updateChatNotifySettings', [{
        chat: { id: gMutedId },
        settings: { isSilentPosting: true },
      }]);
      expect(apiSpy).not.toHaveBeenCalled();
      expect(emitSpy).toHaveBeenCalledWith({
        '@type': 'updateChatNotifySettings',
        chatId: gMutedId,
        settings: { isSilentPosting: true },
      });

      // updateChatNotifySettings sends mute_until and emits updateChatNotifySettings
      const targetMuteUntil = Math.floor(Date.now() / 1000) + 7200;
      await dispatchFdbMethod('updateChatNotifySettings', [{
        chat: { id: gTimedId },
        settings: { mutedUntil: targetMuteUntil },
      }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/channels/prefs', expect.objectContaining({
        method: 'PUT',
        body: expect.stringContaining(`"mute_until":${targetMuteUntil}`),
      }));
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateChatNotifySettings',
        chatId: gTimedId,
        settings: expect.objectContaining({ mutedUntil: targetMuteUntil, hasSound: false }),
      }));

      // Live Redux addNotifyException preserves mutedUntil when toggling isSilentPosting AND vice versa
      const channelChat = { id: gMutedId, type: 'chatTypeChannel' } as any;
      const notifyDefaults = {
        users: { hasSound: true },
        groups: { hasSound: true },
        channels: { hasSound: true },
      } as any;
      const futureMuteTs = Math.floor(Date.now() / 1000) + 7200;
      const baseGlobal = {
        chats: {
          notifyExceptionById: {
            [gMutedId]: { mutedUntil: futureMuteTs, hasSound: false },
          },
        },
      } as any;
      expect(getIsChatMuted(channelChat, notifyDefaults, baseGlobal.chats.notifyExceptionById[gMutedId])).toBe(true);

      // Direction 1: toggling isSilentPosting on muted channel keeps mute intact in Redux
      const afterSilent = addNotifyException(baseGlobal, gMutedId, { isSilentPosting: true });
      expect(afterSilent.chats.notifyExceptionById[gMutedId]).toEqual({
        mutedUntil: futureMuteTs,
        hasSound: false,
        isSilentPosting: true,
      });
      expect(getIsChatMuted(channelChat, notifyDefaults, afterSilent.chats.notifyExceptionById[gMutedId])).toBe(true);

      // Direction 2: muting a channel with isSilentPosting already enabled keeps isSilentPosting intact
      const silentOnlyGlobal = {
        chats: {
          notifyExceptionById: {
            [gMutedId]: { isSilentPosting: true },
          },
        },
      } as any;
      const afterMute = addNotifyException(silentOnlyGlobal, gMutedId, { mutedUntil: futureMuteTs, hasSound: false });
      expect(afterMute.chats.notifyExceptionById[gMutedId]).toEqual({
        isSilentPosting: true,
        mutedUntil: futureMuteTs,
        hasSound: false,
      });
      expect(getIsChatMuted(channelChat, notifyDefaults, afterMute.chats.notifyExceptionById[gMutedId])).toBe(true);

      // Scheduled unmute ({ mutedUntil: undefined }) clears mute while keeping isSilentPosting
      const afterScheduledUnmute = addNotifyException(afterMute, gMutedId, { mutedUntil: undefined });
      expect(afterScheduledUnmute.chats.notifyExceptionById[gMutedId]).toEqual({
        isSilentPosting: true,
        mutedUntil: undefined,
        hasSound: false,
      });
      expect(
        getIsChatMuted(channelChat, notifyDefaults, afterScheduledUnmute.chats.notifyExceptionById[gMutedId]),
      ).toBe(false);

      // fetchNotifyDefaultSettings returns hasSound
      vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({
        notifications: {
          private: { silent: false, show_previews: true, mute_until: 0 },
          group: { silent: true, show_previews: false, mute_until: 2147483647 },
          channels: { silent: false, show_previews: true, mute_until: 0 },
        },
      });
      const notifyDef = await dispatchFdbV34Method('fetchNotifyDefaultSettings', []);
      expect(notifyDef.handled).toBe(true);
      expect(notifyDef.value.users.hasSound).toBe(true);
      expect(notifyDef.value.groups.hasSound).toBe(false);
    });

    it('supports mapSearchTypeToMediaFilter for gif and polls, offline staticMap SVG, and editMessage media/scheduled', async () => {
      expect(mapSearchTypeToMediaFilter('gif')).toBe('gif');
      expect(mapSearchTypeToMediaFilter('gifs')).toBe('gif');
      expect(mapSearchTypeToMediaFilter('polls')).toBe('polls');
      expect(mapSearchTypeToMediaFilter('poll')).toBe('polls');

      // Offline staticMap SVG card
      const mapMedia = await dispatchFdbMethod('downloadMedia', [{
        url: 'staticMap:0?lat=31.2304&long=121.4737&w=480&h=360&zoom=16',
        mediaFormat: ApiMediaFormat.Text,
      }]);
      expect(mapMedia?.mimeType).toBe('image/svg+xml');
      expect(String(mapMedia?.dataBlob)).toContain('31.2304, 121.4737');

      // Malformed staticMap params must NEVER produce NaN SVG geometry or inject scripts
      const malformedMap = await dispatchFdbMethod('downloadMedia', [{
        url: 'staticMap:0?lat=31<script>alert(1)</script>&long=121.4737&w=abc&h=def',
        mediaFormat: ApiMediaFormat.Text,
      }]);
      const malformedSvg = String(malformedMap?.dataBlob || '');
      expect(malformedSvg).not.toContain('NaN');
      expect(malformedSvg).not.toContain('<script>');
      expect(malformedSvg).toContain('width="480" height="360"');
      expect(malformedSvg).toContain('0.0000, 121.4737');

      // editMessage scheduled message + 404 fallback sends RFC3339 send_at
      const chatId = goGroupIdToTgId('g_edit');
      const schedNum = goMsgIdToTgNum(chatId, 'sched_991');
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({ ok: true });
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);

      await dispatchFdbMethod('editMessage', [{
        chat: { id: chatId },
        message: { id: schedNum, chatId, isScheduled: true, date: 1800000000, content: { text: { text: 'old' } } },
        text: 'updated scheduled text',
      }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/messages/edit', expect.objectContaining({
        method: 'POST',
        body: expect.stringContaining('"scheduled_id":"991"'),
      }));
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateScheduledMessage',
        chatId,
        id: schedNum,
      }));

      // Scheduled 404 fallback must include valid RFC3339 send_at
      apiSpy.mockReset();
      apiSpy
        .mockRejectedValueOnce(new FdbApiError('not found', 404))
        .mockResolvedValueOnce({ scheduled: { id: '991' } });
      await dispatchFdbMethod('editMessage', [{
        chat: { id: chatId },
        message: { id: schedNum, chatId, isScheduled: true, date: 1800000000, content: { text: { text: 'old' } } },
        text: 'fallback scheduled text',
      }]);
      expect(apiSpy).toHaveBeenNthCalledWith(2, '/api/v1/scheduled/991', expect.objectContaining({
        method: 'PATCH',
        body: expect.stringContaining(`"send_at":"${new Date(1800000000 * 1000).toISOString()}"`),
      }));

      // editMessage with replacement media attachment preserves idMap reverse lookup on success AND failure
      apiSpy.mockReset();
      apiSpy.mockResolvedValue({ ok: true });
      const normalNum = goMsgIdToTgNum(chatId, 'm_photo_1');
      const uploadSpy = vi.spyOn(fdbClient, 'uploadFile').mockResolvedValue({
        file_id: 'f_new_img',
        url: '/api/v1/media/f_new_img/orig',
        file_name: 'cropped.jpg',
        mime_type: 'image/jpeg',
        size_bytes: 2048,
        width: 800,
        height: 600,
      });
      const origFetch = globalThis.fetch;
      globalThis.fetch = vi.fn().mockImplementation(
        () => Promise.resolve(new Response('fake-jpeg-bytes', { headers: { 'content-type': 'image/jpeg' } })),
      ) as any;
      try {
        await dispatchFdbMethod('editMessage', [{
          chat: { id: chatId },
          message: { id: normalNum, chatId, content: { text: { text: 'old caption' } } },
          text: 'new caption',
          attachment: {
            blobUrl: 'blob:http://localhost/test-crop',
            filename: 'cropped.jpg',
            mimeType: 'image/jpeg',
            quick: { width: 800, height: 600 },
          },
        }]);
        expect(tgMsgNumToGoId(chatId, normalNum)).toBe('m_photo_1');

        // Failed server edit must ALSO leave idMap reverse lookup untouched
        const failNum = goMsgIdToTgNum(chatId, 'm_photo_fail');
        apiSpy.mockRejectedValueOnce(new FdbApiError('server failure', 500));
        await expect(dispatchFdbMethod('editMessage', [{
          chat: { id: chatId },
          message: { id: failNum, chatId, content: { text: { text: 'old' } } },
          text: 'fail caption',
          attachment: {
            blobUrl: 'blob:http://localhost/test-crop-fail',
            filename: 'cropped.jpg',
            mimeType: 'image/jpeg',
            quick: { width: 800, height: 600 },
          },
        }])).rejects.toThrow();
        expect(tgMsgNumToGoId(chatId, failNum)).toBe('m_photo_fail');

        // image/gif edit must be blocked when allow_stickers_and_gif=false (even if allow_send_video=true)
        fdbFeatureFlags.applyServerSettings({
          features: { allow_stickers_and_gif: false, allow_send_video: true },
        });
        uploadSpy.mockClear();
        apiSpy.mockClear();
        const gifBlockedRes = await dispatchFdbMethod('editMessage', [{
          chat: { id: chatId },
          message: { id: normalNum, chatId, content: { text: { text: 'old' } } },
          text: 'gif edit',
          attachment: {
            blobUrl: 'blob:http://localhost/test-gif',
            filename: 'funny.gif',
            mimeType: 'image/gif',
          },
        }]);
        expect(gifBlockedRes).toBeUndefined();
        expect(uploadSpy).not.toHaveBeenCalled();
        expect(apiSpy).not.toHaveBeenCalled();
        resetFlagsToDefaults();
      } finally {
        globalThis.fetch = origFetch;
      }
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateMessage',
        chatId,
        id: normalNum,
        message: expect.objectContaining({
          isEdited: true,
          content: expect.objectContaining({
            photo: expect.objectContaining({ mediaType: 'photo' }),
          }),
        }),
      }));

      // Unified /join/<slug> invite generation across fetchExportedChatInvites & updatePrivateLink
      const inviteChatId = goGroupIdToTgId('g_inv_uni');
      apiSpy.mockReset();
      apiSpy.mockResolvedValueOnce({ invites: [{ slug: 'inv_slug_1', created_at: '2026-12-23T00:00:00Z' }] });
      const fetchedInvites = await dispatchFdbMethod('fetchExportedChatInvites', [{ chat: { id: inviteChatId } }]);
      expect(fetchedInvites.invites[0].link).toMatch(/\/join\/inv_slug_1$/);
      expect(fetchedInvites.invites[0].link).not.toContain('/#join/');

      apiSpy.mockResolvedValueOnce({ invite_slug: 'inv_slug_2' });
      emitSpy.mockClear();
      await dispatchFdbV34Method('updatePrivateLink', [{ chat: { id: inviteChatId } }]);
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateChatFullInfo',
        id: inviteChatId,
        fullInfo: { inviteLink: expect.stringMatching(/\/join\/inv_slug_2$/) },
      }));
    });

    it('sends existing MusicPickerModal audio (p.audio) when allow_send_file=true and blocks when false', async () => {
      const chatId = goGroupIdToTgId('g_audio_send');
      fdbClient.currentUser = { uid: 'u_me', username: 'me', nickname: 'Me', role: 'member' };
      registerMediaUrl('documentfdba_existing_1', '/api/v1/media/f_music_77/orig', 'audio/mpeg');
      const existingAudio = {
        mediaType: 'audio' as const,
        id: 'fdba_existing_1',
        fileName: 'anthem.mp3',
        mimeType: 'audio/mpeg',
        size: 512000,
        duration: 142,
        title: 'Anthem',
        performer: 'Band',
      };

      const apiSpy = vi.spyOn(fdbClient, 'apiFetch').mockResolvedValue({
        message: {
          message_id: 'm_aud_sent_1',
          tg_msg_id: 401,
          channel_id: 'g_audio_send',
          channel_type: 2,
          from_uid: 'u_me',
          msg_type: 3,
          payload_json: JSON.stringify({
            type: 3,
            kind: 'audio',
            url: '/api/v1/media/f_music_77/orig',
            file_name: 'anthem.mp3',
            mime_type: 'audio/mpeg',
            duration_ms: 142000,
            title: 'Anthem',
            performer: 'Band',
            text: 'Listen to this',
          }),
        },
      });

      await dispatchFdbMethod('sendMessage', [{
        chat: { id: chatId },
        audio: existingAudio,
        text: 'Listen to this',
      }]);
      expect(apiSpy).toHaveBeenCalledWith('/api/v1/messages/send', expect.objectContaining({
        method: 'POST',
      }));
      const sentBody = JSON.parse(String((apiSpy.mock.calls[0]?.[1] as any)?.body || '{}'));
      expect(sentBody.payload).toMatchObject({
        type: 3,
        kind: 'audio',
        url: '/api/v1/media/f_music_77/orig',
        mime_type: 'audio/mpeg',
        file_name: 'anthem.mp3',
        size_bytes: 512000,
        duration_ms: 142000,
        title: 'Anthem',
        performer: 'Band',
        text: 'Listen to this',
      });

      // Blocked when allow_send_file=false
      fdbFeatureFlags.applyServerSettings({ features: { allow_send_file: false } });
      apiSpy.mockClear();
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);
      await dispatchFdbMethod('sendMessage', [{
        chat: { id: chatId },
        audio: existingAudio,
      }]);
      expect(apiSpy).not.toHaveBeenCalled();
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'error',
      }));
    });

    it('enforces allow_location_share and allow_contact_share on sendMessage', async () => {
      const chatId = goGroupIdToTgId('g_loc_gate');
      fdbClient.currentUser = { uid: 'u_me', username: 'me', nickname: 'Me', role: 'member' };

      // Default is false for both
      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);
      await dispatchFdbMethod('sendMessage', [{
        chat: { id: chatId },
        location: { mediaType: 'geo', geo: { lat: 31.2, long: 121.4, accessHash: '0' } },
      }]);
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'error',
        error: expect.objectContaining({ message: expect.stringContaining('位置') }),
      }));

      emitSpy.mockClear();
      await dispatchFdbMethod('sendMessage', [{
        chat: { id: chatId },
        contact: { mediaType: 'contact', firstName: 'Li', lastName: '', phoneNumber: '+86139', userId: '0' },
      }]);
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'error',
        error: expect.objectContaining({ message: expect.stringContaining('名片') }),
      }));
    });
  });

  describe('5. WS Inbound Bypass Seals (typing.update, presence.update, draft.updated) & Custom Reactions', () => {
    it('maps all typing action subtypes and drops typing/presence/draft events when flags are disabled', () => {
      expect(mapGoTypingActionToApiType('record_audio')).toBe('recordAudio');
      expect(mapGoTypingActionToApiType('uploadPhoto')).toBe('uploadPhoto');
      expect(mapGoTypingActionToApiType('record_video')).toBe('recordVideo');
      expect(mapGoTypingActionToApiType('record_video_note')).toBe('recordRound');
      expect(mapGoTypingActionToApiType('choose_sticker')).toBe('chooseSticker');
      expect(mapGoTypingActionToApiType('choose_location')).toBe('chooseLocation');
      expect(mapGoTypingActionToApiType('choose_contact')).toBe('chooseContact');
      expect(mapGoTypingActionToApiType('upload_document')).toBe('uploadFile');
      expect(mapGoTypingActionToApiType('playing_game')).toBe('playingGame');
      expect(mapGoTypingActionToApiType('unknown')).toBe('typing');

      const emitSpy = vi.spyOn(fdbClient, 'emit').mockImplementation(() => undefined);
      const enqueueSpy = vi.spyOn(fdbClient as any, 'enqueueEmit').mockImplementation(() => undefined);
      fdbClient.currentUser = { uid: 'u_me', username: 'me', nickname: 'Me', role: 'member' };

      // Suppress when flags are false
      fdbFeatureFlags.applyServerSettings({
        features: {
          allow_typing_indicator: false,
          allow_online_presence: false,
          allow_cloud_drafts: false,
        },
      });
      (fdbClient as any).handleWSEvent({
        type: 'typing.update',
        channel_id: 'g_ws',
        channel_type: 2,
        from_uid: 'u_other',
        payload: { action: 'record_audio' },
      });
      (fdbClient as any).handleWSEvent({
        type: 'presence.update',
        from_uid: 'u_other',
        payload: { uid: 'u_other', online: true },
      });
      (fdbClient as any).handleWSEvent({
        type: 'presence.snapshot',
        payload: { online: { u_other: true, u_bob: false } },
      });
      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_ws',
        channel_type: 2,
        payload: { text: 'remote draft' },
      });
      expect(emitSpy).not.toHaveBeenCalled();
      expect(enqueueSpy).not.toHaveBeenCalled();

      // Emit with mapped subtype when flags are enabled
      fdbFeatureFlags.applyServerSettings({
        features: {
          allow_typing_indicator: true,
          allow_online_presence: true,
          allow_cloud_drafts: true,
        },
      });
      (fdbClient as any).handleWSEvent({
        type: 'typing.update',
        channel_id: 'g_ws',
        channel_type: 2,
        from_uid: 'u_other',
        payload: { action: 'record_audio' },
      });
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateChatTypingStatus',
        typingStatus: expect.objectContaining({ type: 'recordAudio' }),
      }));

      (fdbClient as any).handleWSEvent({
        type: 'presence.update',
        from_uid: 'u_other',
        payload: { uid: 'u_other', online: true },
      });
      expect(enqueueSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateUserStatus',
      }));

      enqueueSpy.mockClear();
      (fdbClient as any).handleWSEvent({
        type: 'presence.snapshot',
        payload: { online: { u_other: true, u_bob: false } },
      });
      expect(enqueueSpy).toHaveBeenCalledTimes(2);

      (fdbClient as any).handleWSEvent({
        type: 'draft.updated',
        channel_id: 'g_ws',
        channel_type: 2,
        payload: { text: 'remote draft allowed' },
      });
      expect(enqueueSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'draftMessage',
        draft: expect.objectContaining({ text: { text: 'remote draft allowed' } }),
      }));

      // applyReactionsMap supports ce:/CE:/custom:, merges canonical keys, deduplicates UIDs, and skips invalid/empty keys
      emitSpy.mockClear();
      fdbClient.currentUser = { uid: 'u_alice', username: 'alice', nickname: 'Alice', role: 'member' };
      fdbClient.applyReactionsMap(goGroupIdToTgId('g_ws'), 55, {
        'ce:909003': ['u_alice'],
        'CE:909003': ['u_bob', ' u_bob ', ''],
        'custom:909003': ['u_alice'],
        'ce:': ['u_other'],
        '   ': ['u_alice'],
      });
      expect(emitSpy).toHaveBeenCalledWith(expect.objectContaining({
        '@type': 'updateMessageReactions',
        reactions: expect.objectContaining({
          results: [{
            reaction: { type: 'custom', documentId: '909003' },
            count: 2,
            chosenOrder: 0,
          }],
        }),
      }));
    });
  });

  describe('6. Mini App CloudStorage & Callback Bridge (P0-WEB-6)', () => {
    it('routes CloudStorage custom methods, sendWebViewData, prolongWebView, write access, and download checks', async () => {
      const bot = { id: '777001' };
      const apiSpy = vi.spyOn(fdbClient, 'apiFetch')
        .mockResolvedValueOnce({ result: true })
        .mockResolvedValueOnce({ result: { theme: 'dark' } })
        .mockResolvedValueOnce({ result: ['theme'] })
        .mockResolvedValueOnce({ result: true })
        .mockResolvedValueOnce({ ok: true });

      const saveRes = await dispatchFdbMethod('invokeWebViewCustomMethod', [{
        bot,
        customMethod: 'saveStorageValue',
        parameters: JSON.stringify({ key: 'theme', value: 'dark' }),
      }]);
      expect(saveRes).toEqual({ result: true });
      expect(apiSpy).toHaveBeenNthCalledWith(1, '/api/v1/mini-apps/777001/custom-method', expect.objectContaining({
        method: 'POST',
      }));

      const getRes = await dispatchFdbMethod('invokeWebViewCustomMethod', [{
        bot,
        customMethod: 'getStorageValues',
        parameters: JSON.stringify({ keys: ['theme'] }),
      }]);
      expect(getRes).toEqual({ result: { theme: 'dark' } });

      const keysRes = await dispatchFdbMethod('invokeWebViewCustomMethod', [{
        bot,
        customMethod: 'getStorageKeys',
        parameters: '{}',
      }]);
      expect(keysRes).toEqual({ result: ['theme'] });

      const delRes = await dispatchFdbMethod('invokeWebViewCustomMethod', [{
        bot,
        customMethod: 'deleteStorageValues',
        parameters: JSON.stringify({ keys: ['theme'] }),
      }]);
      expect(delRes).toEqual({ result: true });

      const dataRes = await dispatchFdbMethod('sendWebViewData', [{
        bot,
        buttonText: 'Submit',
        data: '{"ok":1}',
      }]);
      expect(dataRes).toBe(true);
      expect(apiSpy).toHaveBeenNthCalledWith(5, '/api/v1/mini-apps/777001/web-view-data', expect.objectContaining({
        method: 'POST',
      }));

      // Error handling must return { error }, never throw
      vi.spyOn(fdbClient, 'apiFetch').mockRejectedValueOnce(new Error('STORAGE_QUOTA'));
      const errRes = await dispatchFdbMethod('invokeWebViewCustomMethod', [{
        bot,
        customMethod: 'saveStorageValue',
        parameters: '{"key":"a","value":"b"}',
      }]);
      expect(errRes).toEqual({ error: 'STORAGE_QUOTA' });

      // prolongWebView returns true when enabled
      expect(await dispatchFdbMethod('prolongWebView', [{ bot }])).toBe(true);

      // Write access
      const uniqueBot = { id: `777999_${Date.now()}` };
      expect(await dispatchFdbMethod('fetchBotCanSendMessage', [{ bot: uniqueBot }])).toBe(false);
      expect(await dispatchFdbMethod('allowBotSendMessages', [{ bot: uniqueBot }])).toBe(true);
      expect(await dispatchFdbMethod('fetchBotCanSendMessage', [{ bot: uniqueBot }])).toBe(true);

      // checkBotDownloadFileParams validation & flag gating
      expect(await dispatchFdbMethod('checkBotDownloadFileParams', [{
        bot,
        url: 'https://cdn.example.com/report.pdf',
        fileName: 'report.pdf',
      }])).toBe(true);
      expect(await dispatchFdbMethod('checkBotDownloadFileParams', [{
        bot,
        url: 'javascript:alert(1)',
        fileName: 'report.pdf',
      }])).toBe(false);
      expect(await dispatchFdbMethod('checkBotDownloadFileParams', [{
        bot,
        url: 'https://cdn.example.com/report.pdf',
        fileName: '../etc/passwd',
      }])).toBe(false);

      fdbFeatureFlags.applyServerSettings({ features: { allow_media_download: false } });
      expect(await dispatchFdbMethod('checkBotDownloadFileParams', [{
        bot,
        url: 'https://cdn.example.com/report.pdf',
        fileName: 'report.pdf',
      }])).toBe(false);
    });
  });

  describe('7. GroupCallMesh SFU UID Attribution, Per-User Volume & Sender Removal Renegotiation (P1 #1)', () => {
    it('parses fdb-u-<uid>-cam/scr/aud and Pion track attribution accurately', () => {
      expect(parseSfuTrackAttribution('fdb-u-u_alice-cam', 't1', 'video')).toEqual({
        uid: 'u_alice',
        slot: 'video',
      });
      expect(parseSfuTrackAttribution('fdb-u-u_bob-scr', 't2', 'video')).toEqual({
        uid: 'u_bob',
        slot: 'presentation',
      });
      expect(parseSfuTrackAttribution('fdb-u-u_carol-aud', 't3', 'audio')).toEqual({
        uid: 'u_carol',
        slot: 'audio',
      });
      expect(parseSfuTrackAttribution('u_dave', 'u_dave:presentation:scr0:track0:1234', 'video')).toEqual({
        uid: 'u_dave',
        slot: 'presentation',
      });
    });

    it('attributes distinct remote SFU cameras/screens to their own participants without collapsing and applies per-user SFU volume', () => {
      const uidToTg = (uid: string) => `tg_${uid}`;
      const tgToUid = (tgId: string) => tgId.replace(/^tg_/, '');

      groupCallMesh.configure({
        sendSignal: async () => undefined,
        fetchIceServers: async () => [],
        tgToUid,
        uidToTg,
      });
      groupCallMesh.setActiveCallContext('call_sfu_1', 'u_me', 'tg_u_me', 'g_sfu_1');
      (groupCallMesh as any).knownParticipantTgIds = ['tg_u_me', 'tg_u_alice', 'tg_u_bob'];

      const camAliceStream = { id: 'fdb-u-u_alice-cam', getTracks: () => [] } as unknown as MediaStream;
      const camBobStream = { id: 'fdb-u-u_bob-cam', getTracks: () => [] } as unknown as MediaStream;
      const scrBobStream = { id: 'fdb-u-u_bob-scr', getTracks: () => [] } as unknown as MediaStream;
      const audAliceStream = { id: 'fdb-u-u_alice-aud', getTracks: () => [] } as unknown as MediaStream;
      const audBobStream = { id: 'fdb-u-u_bob-aud', getTracks: () => [] } as unknown as MediaStream;

      const makeTrack = (id: string, kind: 'audio' | 'video') => ({
        id,
        kind,
        readyState: 'live',
        stop: vi.fn(),
        onended: null as any,
        onmute: null as any,
      }) as unknown as MediaStreamTrack;

      const aliceCamTrack = makeTrack('t_a_cam', 'video');
      groupCallMesh.attachSfuRemoteTrack({ track: aliceCamTrack, streams: [camAliceStream] } as unknown as RTCTrackEvent);
      groupCallMesh.attachSfuRemoteTrack({ track: makeTrack('t_b_cam', 'video'), streams: [camBobStream] } as unknown as RTCTrackEvent);
      groupCallMesh.attachSfuRemoteTrack({ track: makeTrack('t_b_scr', 'video'), streams: [scrBobStream] } as unknown as RTCTrackEvent);
      groupCallMesh.attachSfuRemoteTrack({ track: makeTrack('t_a_aud', 'audio'), streams: [audAliceStream] } as unknown as RTCTrackEvent);
      groupCallMesh.attachSfuRemoteTrack({ track: makeTrack('t_b_aud', 'audio'), streams: [audBobStream] } as unknown as RTCTrackEvent);

      // Distinct video & presentation attribution (never collapsed onto first user!)
      expect(groupCallMesh.getUserStreams('tg_u_alice').video).toBe(camAliceStream);
      expect(groupCallMesh.getUserStreams('tg_u_bob').video).toBe(camBobStream);
      expect(groupCallMesh.getUserStreams('tg_u_bob').presentation).toBe(scrBobStream);

      // Per-user SFU volume applies independently
      groupCallMesh.setVolume('tg_u_alice', 0.25);
      groupCallMesh.setVolume('tg_u_bob', 0.8);
      expect(groupCallMesh.getSfuAudioElement('tg_u_alice')?.volume).toBeCloseTo(0.25);
      expect(groupCallMesh.getSfuAudioElement('tg_u_bob')?.volume).toBeCloseTo(0.8);

      // Ending Alice's video track cleans up Alice's video slot without affecting Bob
      aliceCamTrack.onended?.(new Event('ended'));
      expect(groupCallMesh.getUserStreams('tg_u_alice').video).toBeUndefined();
      expect(groupCallMesh.getUserStreams('tg_u_bob').video).toBe(camBobStream);
    });

    it('removes stopped camera/screen senders and calls renegotiateSfu with updated hasVideo/hasPresentation flags', async () => {
      const renegotiateSpy = vi.fn().mockResolvedValue({ sfu_enabled: true, sdp_answer: 'v=0\r\n' });
      const removeTrackSpy = vi.fn();
      const camTrack = { id: 'local_cam_1', kind: 'video', readyState: 'live', stop: vi.fn() };
      const scrTrack = { id: 'local_scr_1', kind: 'video', readyState: 'live', stop: vi.fn() };
      const audTrack = { id: 'local_aud_1', kind: 'audio', readyState: 'live', stop: vi.fn() };

      const camSender = { track: camTrack } as unknown as RTCRtpSender;
      const scrSender = { track: scrTrack } as unknown as RTCRtpSender;
      const audSender = { track: audTrack } as unknown as RTCRtpSender;

      const fakeSfuPc = {
        iceGatheringState: 'complete',
        signalingState: 'have-local-offer',
        localDescription: { sdp: 'v=0\r\noffer' },
        getSenders: vi.fn(() => [audSender, camSender, scrSender]),
        removeTrack: removeTrackSpy,
        addTrack: vi.fn(),
        createOffer: vi.fn().mockResolvedValue({ type: 'offer', sdp: 'v=0\r\noffer' }),
        setLocalDescription: vi.fn().mockResolvedValue(undefined),
        setRemoteDescription: vi.fn().mockResolvedValue(undefined),
        close: vi.fn(),
      } as unknown as RTCPeerConnection;

      const localTracks = [audTrack, camTrack];
      const fakeLocalStream = {
        getTracks: () => [...localTracks],
        getVideoTracks: () => localTracks.filter((t) => t.kind === 'video'),
        removeTrack: (t: any) => {
          const idx = localTracks.indexOf(t);
          if (idx >= 0) localTracks.splice(idx, 1);
        },
      } as unknown as MediaStream;
      const fakeScreenStream = {
        getTracks: () => [scrTrack],
      } as unknown as MediaStream;

      groupCallMesh.configure({
        sendSignal: async () => undefined,
        fetchIceServers: async () => [],
        tgToUid: (tg) => tg,
        uidToTg: (u) => u,
        renegotiateSfu: renegotiateSpy,
      });
      groupCallMesh.setActiveCallContext('call_reneg_1', 'u_me', 'tg_u_me', 'g_reneg_1');
      (groupCallMesh as any).isSfuMode = true;
      (groupCallMesh as any).sfuPc = fakeSfuPc;
      (groupCallMesh as any).localStream = fakeLocalStream;
      (groupCallMesh as any).screenStream = fakeScreenStream;
      (groupCallMesh as any).isVideoEnabled = true;
      (groupCallMesh as any).isPresentationEnabled = true;

      // Stop camera -> removes camSender & triggers SFU renegotiation
      await groupCallMesh.toggleStream('video', false);
      await new Promise((r) => setTimeout(r, 10));
      expect(camTrack.stop).toHaveBeenCalled();
      expect(removeTrackSpy).toHaveBeenCalledWith(camSender);
      expect(renegotiateSpy).toHaveBeenCalledWith(
        'g_reneg_1',
        expect.any(String),
        'call_reneg_1',
        { hasVideo: false, hasPresentation: true },
      );

      // Stop screen share -> removes scrSender & triggers SFU renegotiation
      renegotiateSpy.mockClear();
      await groupCallMesh.toggleStream('presentation', false);
      await new Promise((r) => setTimeout(r, 10));
      expect(scrTrack.stop).toHaveBeenCalled();
      expect(removeTrackSpy).toHaveBeenCalledWith(scrSender);
      expect(renegotiateSpy).toHaveBeenCalledWith(
        'g_reneg_1',
        expect.any(String),
        'call_reneg_1',
        { hasVideo: false, hasPresentation: false },
      );
    });

    it('clears speaking interval & amplitude on track.onended, survives transient onmute->onunmute, and prunes departed SFU peers in syncParticipants', async () => {
      const apiUpdates: any[] = [];
      const sourceDisconnect = vi.fn();
      const analyserDisconnect = vi.fn();
      const origAudioCtx = (globalThis as any).AudioContext;
      (globalThis as any).AudioContext = class FakeAudioContext {
        state = 'running';
        resume = vi.fn().mockResolvedValue(undefined);
        close = vi.fn().mockResolvedValue(undefined);
        createMediaStreamSource = vi.fn(() => ({
          connect: vi.fn(),
          disconnect: sourceDisconnect,
        }));
        createAnalyser = vi.fn(() => ({
          fftSize: 256,
          frequencyBinCount: 16,
          disconnect: analyserDisconnect,
          getByteTimeDomainData: (arr: Uint8Array) => {
            arr.fill(128);
          },
        }));
      };

      try {
        groupCallMesh.configure({
          sendSignal: async () => undefined,
          fetchIceServers: async () => [],
          tgToUid: (tg) => tg.replace(/^tg_/, ''),
          uidToTg: (u) => `tg_${u}`,
        });
        (groupCallMesh as any).onApiUpdate = (upd: any) => apiUpdates.push(upd);
        groupCallMesh.setActiveCallContext('call_sfu_rec', 'u_me', 'tg_u_me', 'g_sfu_rec');
        (groupCallMesh as any).isSfuMode = true;
        (groupCallMesh as any).sfuPc = { close: vi.fn() };
        (groupCallMesh as any).knownParticipantTgIds = ['tg_u_me', 'tg_u_alice', 'tg_u_bob'];

        const camAliceStream = { id: 'fdb-u-u_alice-cam', getTracks: () => [] } as unknown as MediaStream;
        const audAliceStream = { id: 'fdb-u-u_alice-aud', getTracks: () => [] } as unknown as MediaStream;
        const camBobStream = { id: 'fdb-u-u_bob-cam', getTracks: () => [] } as unknown as MediaStream;
        const audBobStream = { id: 'fdb-u-u_bob-aud', getTracks: () => [] } as unknown as MediaStream;

        const makeTrack = (id: string, kind: 'audio' | 'video') => ({
          id,
          kind,
          readyState: 'live',
          stop: vi.fn(),
          onended: null as any,
          onmute: null as any,
          onunmute: null as any,
        }) as unknown as MediaStreamTrack;

        const aliceCamTrack = makeTrack('t_rec_a_cam', 'video');
        const aliceAudTrack = makeTrack('t_rec_a_aud', 'audio');
        const bobCamTrack = makeTrack('t_rec_b_cam', 'video');
        const bobAudTrack = makeTrack('t_rec_b_aud', 'audio');

        groupCallMesh.attachSfuRemoteTrack({ track: aliceCamTrack, streams: [camAliceStream] } as unknown as RTCTrackEvent);
        groupCallMesh.attachSfuRemoteTrack({ track: aliceAudTrack, streams: [audAliceStream] } as unknown as RTCTrackEvent);

        // Simulate Alice actively speaking
        const aliceEntry = ((groupCallMesh as any).remoteAnalysersByTgId as Map<string, any>).get('tg_u_alice');
        expect(aliceEntry).toBeDefined();
        expect((groupCallMesh as any).speakingInterval).toBeDefined();
        aliceEntry.wasSpeaking = true;

        // 1. Transient onmute preserves video bucket and clears speaking indicator without losing recovery
        aliceCamTrack.onmute?.(new Event('mute'));
        expect(groupCallMesh.getUserStreams('tg_u_alice').video).toBe(camAliceStream);
        aliceAudTrack.onmute?.(new Event('mute'));
        expect(apiUpdates.some((u) => u['@type'] === 'updateGroupCallParticipants'
          && u.participants?.some((p: any) => p.id === 'tg_u_alice' && p.amplitude === 0))).toBe(true);

        // onunmute restores video and ensures remote audio analyser is attached
        aliceCamTrack.onunmute?.(new Event('unmute'));
        aliceAudTrack.onunmute?.(new Event('unmute'));
        expect(groupCallMesh.getUserStreams('tg_u_alice').video).toBe(camAliceStream);
        expect(((groupCallMesh as any).remoteAnalysersByTgId as Map<string, any>).has('tg_u_alice')).toBe(true);

        // 2. track.onended in listen-only mode (no local analyser) emits amplitude: 0 and clears speakingInterval
        apiUpdates.length = 0;
        ((groupCallMesh as any).remoteAnalysersByTgId as Map<string, any>).get('tg_u_alice').wasSpeaking = true;
        aliceAudTrack.onended?.(new Event('ended'));
        expect(sourceDisconnect).toHaveBeenCalled();
        expect(analyserDisconnect).toHaveBeenCalled();
        expect(((groupCallMesh as any).remoteAnalysersByTgId as Map<string, any>).size).toBe(0);
        expect((groupCallMesh as any).speakingInterval).toBeUndefined();
        expect(apiUpdates.some((u) => u['@type'] === 'updateGroupCallParticipants'
          && u.participants?.some((p: any) => p.id === 'tg_u_alice' && p.amplitude === 0))).toBe(true);

        // 3. SFU syncParticipants prunes departed peers (Alice leaves, Bob stays)
        groupCallMesh.attachSfuRemoteTrack({ track: aliceAudTrack, streams: [audAliceStream] } as unknown as RTCTrackEvent);
        groupCallMesh.attachSfuRemoteTrack({ track: bobCamTrack, streams: [camBobStream] } as unknown as RTCTrackEvent);
        groupCallMesh.attachSfuRemoteTrack({ track: bobAudTrack, streams: [audBobStream] } as unknown as RTCTrackEvent);
        expect(groupCallMesh.getUserStreams('tg_u_alice').video).toBe(camAliceStream);
        expect(groupCallMesh.getSfuAudioElement('tg_u_alice')).toBeDefined();

        await groupCallMesh.syncParticipants([
          { id: 'tg_u_me', isSelf: true } as any,
          { id: 'tg_u_bob' } as any,
          { id: 'tg_u_alice', isLeft: true } as any,
        ]);

        expect(groupCallMesh.getUserStreams('tg_u_alice')).toEqual({});
        expect(groupCallMesh.getSfuAudioElement('tg_u_alice')).toBeUndefined();
        expect(((groupCallMesh as any).remoteAnalysersByTgId as Map<string, any>).has('tg_u_alice')).toBe(false);
        expect(groupCallMesh.getUserStreams('tg_u_bob').video).toBe(camBobStream);
        expect(groupCallMesh.getSfuAudioElement('tg_u_bob')).toBeDefined();

        // 4. SFU audio track-replacement onended race: superseded track ending must NOT kill live replacement track
        (groupCallMesh as any).knownParticipantTgIds = ['tg_u_me', 'tg_u_bob', 'tg_u_race'];
        const raceStream1 = { id: 'fdb-u-u_race-aud-1', getTracks: () => [] } as unknown as MediaStream;
        const raceStream2 = { id: 'fdb-u-u_race-aud-2', getTracks: () => [] } as unknown as MediaStream;
        const raceTrack1 = makeTrack('t_race_aud_1', 'audio');
        const raceTrack2 = makeTrack('t_race_aud_2', 'audio');

        groupCallMesh.attachSfuRemoteTrack({ track: raceTrack1, streams: [raceStream1] } as unknown as RTCTrackEvent);
        groupCallMesh.attachSfuRemoteTrack({ track: raceTrack2, streams: [raceStream2] } as unknown as RTCTrackEvent);

        const liveRaceAudioEl = groupCallMesh.getSfuAudioElement('tg_u_race');
        expect(liveRaceAudioEl).toBeDefined();
        expect(liveRaceAudioEl?.srcObject).toBe(raceStream2);

        // Stale track fires onmute & onended AFTER replacement stream is already live
        raceTrack1.onmute?.(new Event('mute'));
        raceTrack1.onended?.(new Event('ended'));

        expect(groupCallMesh.getUserStreams('tg_u_race').audio).toBe(raceStream2);
        expect(groupCallMesh.getSfuAudioElement('tg_u_race')).toBe(liveRaceAudioEl);
        expect(groupCallMesh.getSfuAudioElement('tg_u_race')?.srcObject).toBe(raceStream2);
        const liveRaceAnalyser = ((groupCallMesh as any).remoteAnalysersByTgId as Map<string, any>).get('tg_u_race');
        expect(liveRaceAnalyser).toBeDefined();
        expect(liveRaceAnalyser?.stream).toBe(raceStream2);

        // Ending the LIVE replacement track cleans up bucket, <audio> element, and analyser properly
        raceTrack2.onended?.(new Event('ended'));
        expect(groupCallMesh.getUserStreams('tg_u_race').audio).toBeUndefined();
        expect(groupCallMesh.getSfuAudioElement('tg_u_race')).toBeUndefined();
        expect(((groupCallMesh as any).remoteAnalysersByTgId as Map<string, any>).has('tg_u_race')).toBe(false);
      } finally {
        (globalThis as any).AudioContext = origAudioCtx;
      }
    });
  });
});
