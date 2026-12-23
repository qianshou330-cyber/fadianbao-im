import { beforeEach, describe, expect, it, vi } from 'vitest';

const mockActions = {
  focusMessage: vi.fn(),
  checkChatlistInvite: vi.fn(),
  requestMasterAndJoinGroupCall: vi.fn(),
  checkChatInvite: vi.fn(),
  openChatByContactToken: vi.fn(),
  openChatByUsername: vi.fn(),
  openChatByPhoneNumber: vi.fn(),
  openStoryViewerByUsername: vi.fn(),
  openWalletModal: vi.fn(),
  openWalletTonConnect: vi.fn(),
  showNotification: vi.fn(),
};

vi.mock('../global', async (importOriginal) => {
  const actual = await importOriginal<Record<string, unknown>>();
  return {
    ...actual,
    getActions: () => mockActions,
    getGlobal: () => ({
      appConfig: { isWalletAvailable: false },
    }),
  };
});

import { goGroupIdToTgId, goUserIdToTgId } from '../api/fadianbao/idMap';
import { processDeepLink, resolveDeeplinkPeerToChatId } from './deeplink';
import { isDeepLink, tryParseDeepLink } from './deepLinkParser';
import { resolveBrandedInitialHashTarget } from './routing';

describe('Round 27 Internal Deeplinks (#msg/, #addlist/, #call/, /join/, fdb://)', () => {
  beforeEach(() => {
    Object.values(mockActions).forEach((fn) => fn.mockClear());
  });

  it('recognizes all internal hash, custom-origin, branded domain, and fdb:// deeplinks in isDeepLink', () => {
    expect(isDeepLink('https://web.example.com/#msg/g_team1/42')).toBe(true);
    expect(isDeepLink('https://web.example.com/#addlist/folder_abc')).toBe(true);
    expect(isDeepLink('https://web.example.com/#call/call_9988')).toBe(true);
    expect(isDeepLink('https://web.example.com/#join/invite_xyz')).toBe(true);
    expect(isDeepLink('https://web.example.com/#joinchat/invite_xyz')).toBe(true);
    expect(isDeepLink('fdb://msg/g_team1/42')).toBe(true);
    expect(isDeepLink('fdb://addlist/folder_abc')).toBe(true);
    expect(isDeepLink('fdb://call/call_9988')).toBe(true);
    expect(isDeepLink('https://aiwl2027.com/join/invite_xyz')).toBe(true);
    expect(isDeepLink('https://fdb.im/join/invite_xyz')).toBe(true);
    expect(isDeepLink('https://fadianbao.im/joinchat/invite_xyz')).toBe(true);
    expect(isDeepLink('https://im.example.com/join/inv123')).toBe(true);
    expect(isDeepLink('https://im.example.com/joinchat/inv123')).toBe(true);
    expect(isDeepLink('https://im.example.com/msg/g_team1/42')).toBe(true);
    expect(isDeepLink('https://im.example.com/addlist/folder_abc')).toBe(true);
    expect(isDeepLink('https://im.example.com/call/call_9988')).toBe(true);
    expect(isDeepLink(`${window.location.origin}/join/local_inv`)).toBe(true);
  });

  it('captures #msg/, #addlist/, #call/, and #join/ in routing.ts initial hash resolver', () => {
    expect(resolveBrandedInitialHashTarget('msg/g_team1/42', 'https://app.example.com'))
      .toBe('https://app.example.com/#msg/g_team1/42');
    expect(resolveBrandedInitialHashTarget('addlist/folder_abc', 'https://app.example.com'))
      .toBe('https://app.example.com/#addlist/folder_abc');
    expect(resolveBrandedInitialHashTarget('call/call_9988', 'https://app.example.com'))
      .toBe('https://app.example.com/#call/call_9988');
    expect(resolveBrandedInitialHashTarget('join/slug123', 'https://app.example.com'))
      .toBe('https://aiwl2027.com/join/slug123');
    expect(resolveBrandedInitialHashTarget('joinchat/slug123', 'https://app.example.com'))
      .toBe('https://aiwl2027.com/join/slug123');
  });

  it('resolves Go g_/u_ and numeric TgIds cleanly for #msg/ links', () => {
    expect(resolveDeeplinkPeerToChatId('g_team1')).toBe(goGroupIdToTgId('g_team1'));
    expect(resolveDeeplinkPeerToChatId('u_alice')).toBe(goUserIdToTgId('u_alice'));
    expect(resolveDeeplinkPeerToChatId('-100123456')).toBe('-100123456');
  });

  it('dispatches exact actions for #msg/, #addlist/, #call/, custom-origin /join/, branded domains, and fdb:// variants', () => {
    expect(processDeepLink('https://app.example.com/#msg/g_team1/42')).toBe(true);
    expect(mockActions.focusMessage).toHaveBeenCalledWith({
      chatId: goGroupIdToTgId('g_team1'),
      messageId: 42,
    });

    expect(processDeepLink('fdb://msg/u_alice/15')).toBe(true);
    expect(mockActions.focusMessage).toHaveBeenCalledWith({
      chatId: goUserIdToTgId('u_alice'),
      messageId: 15,
    });

    expect(processDeepLink('https://im.example.com/msg/g_team1/77')).toBe(true);
    expect(mockActions.focusMessage).toHaveBeenCalledWith({
      chatId: goGroupIdToTgId('g_team1'),
      messageId: 77,
    });

    expect(processDeepLink('https://app.example.com/#addlist/shared_slug_1')).toBe(true);
    expect(mockActions.checkChatlistInvite).toHaveBeenCalledWith({ slug: 'shared_slug_1' });

    expect(processDeepLink('fdb://addlist/shared_slug_2')).toBe(true);
    expect(mockActions.checkChatlistInvite).toHaveBeenCalledWith({ slug: 'shared_slug_2' });

    expect(processDeepLink('https://im.example.com/addlist/shared_slug_3')).toBe(true);
    expect(mockActions.checkChatlistInvite).toHaveBeenCalledWith({ slug: 'shared_slug_3' });

    expect(processDeepLink('https://app.example.com/#call/gc_7788')).toBe(true);
    expect(mockActions.requestMasterAndJoinGroupCall).toHaveBeenCalledWith({
      id: 'gc_7788',
      accessHash: '0',
    });

    expect(processDeepLink('fdb://call/gc_9900')).toBe(true);
    expect(mockActions.requestMasterAndJoinGroupCall).toHaveBeenCalledWith({
      id: 'gc_9900',
      accessHash: '0',
    });

    expect(processDeepLink('https://im.example.com/call/gc_custom')).toBe(true);
    expect(mockActions.requestMasterAndJoinGroupCall).toHaveBeenCalledWith({
      id: 'gc_custom',
      accessHash: '0',
    });

    expect(processDeepLink('https://aiwl2027.com/join/group_inv_1')).toBe(true);
    expect(mockActions.checkChatInvite).toHaveBeenCalledWith({ hash: 'group_inv_1' });

    expect(processDeepLink('https://fdb.im/join/group_inv_fdb')).toBe(true);
    expect(mockActions.checkChatInvite).toHaveBeenCalledWith({ hash: 'group_inv_fdb' });

    expect(processDeepLink('https://fadianbao.im/joinchat/group_inv_full')).toBe(true);
    expect(mockActions.checkChatInvite).toHaveBeenCalledWith({ hash: 'group_inv_full' });

    expect(processDeepLink('https://im.example.com/join/inv123')).toBe(true);
    expect(mockActions.checkChatInvite).toHaveBeenCalledWith({ hash: 'inv123' });

    expect(processDeepLink('https://app.example.com/#join/group_inv_2')).toBe(true);
    expect(mockActions.checkChatInvite).toHaveBeenCalledWith({ hash: 'group_inv_2' });
  });

  it('safely handles malformed percent-encoding, rejects trailing garbage/zero/extra on /msg/ and fdb://msg/, and never misroutes empty reserved fdb:// verbs', () => {
    // 1. Malformed percent-encoding must NEVER throw and must return false in BOTH isDeepLink AND processDeepLink
    const malformedPercentUrls = [
      'https://im.example.com/#msg/%ZZ/42',
      'https://im.example.com/#addlist/%ZZ',
      'https://im.example.com/join/%ZZ',
      'fdb://msg/%ZZ/42',
      'fdb://addlist/%ZZ',
      'fdb://join/%ZZ',
      'https://fdb.im/join/%ZZ',
      'https://aiwl2027.com/u/%ZZ',
    ];
    for (const badPctUrl of malformedPercentUrls) {
      expect(() => isDeepLink(badPctUrl), `isDeepLink no-throw(${badPctUrl})`).not.toThrow();
      expect(isDeepLink(badPctUrl), `isDeepLink(${badPctUrl})`).toBe(false);
      expect(() => processDeepLink(badPctUrl), `processDeepLink no-throw(${badPctUrl})`).not.toThrow();
      expect(processDeepLink(badPctUrl), `processDeepLink(${badPctUrl})`).toBe(false);
    }

    // 2. Trailing garbage, non-positive IDs, and extra path segments on #msg/, /msg/, and fdb://msg/
    //    MUST return false consistently in BOTH isDeepLink AND processDeepLink
    const invalidMsgUrls = [
      'https://im.example.com/#msg/g_abc123/42notanumber',
      'https://aiwl2027.com/#msg/g_abc123/42notanumber',
      'https://aiwl2027.com/msg/g_abc123/42notanumber',
      'https://fdb.im/msg/g_abc123/42notanumber',
      'https://im.example.com/msg/g_abc123/42notanumber',
      'https://fdb.im/msg/g_abc123/42/extra',
      'https://aiwl2027.com/msg/g_abc123/42/extra',
      'https://im.example.com/msg/g_abc123/42/extra',
      'https://im.example.com/#msg/g_abc123/42/extra',
      'https://im.example.com/#msg/g_abc123/0',
      'https://fdb.im/msg/g_abc123/0',
      'fdb://msg/g_abc123/42bad',
      'fdb://msg/g_abc123/notanumber',
      'fdb://msg/g_abc123/0',
      'fdb://msg/g_abc123/42/extra',
    ];
    for (const badUrl of invalidMsgUrls) {
      expect(isDeepLink(badUrl), `isDeepLink(${badUrl})`).toBe(false);
      expect(processDeepLink(badUrl), `processDeepLink(${badUrl})`).toBe(false);
    }

    // 3. Empty-slug reserved fdb:// verbs return false/undefined consistently and NEVER dispatch openChatByUsername
    const emptyVerbUrls = [
      'fdb://addlist/',
      'fdb://joinchat/',
      'fdb://join/',
      'fdb://call/',
      'fdb://msg/',
      'fdb://contact/',
    ];
    for (const emptyUrl of emptyVerbUrls) {
      expect(isDeepLink(emptyUrl), `isDeepLink(${emptyUrl})`).toBe(false);
      expect(tryParseDeepLink(emptyUrl), `tryParseDeepLink(${emptyUrl})`).toBeUndefined();
      expect(processDeepLink(emptyUrl), `processDeepLink(${emptyUrl})`).toBe(false);
    }
    expect(mockActions.openChatByUsername).not.toHaveBeenCalled();
    expect(mockActions.focusMessage).not.toHaveBeenCalled();
    expect(mockActions.checkChatlistInvite).not.toHaveBeenCalled();
    expect(mockActions.checkChatInvite).not.toHaveBeenCalled();

    // 4. Valid links with query params & valid UTF-8 percent-encoding MUST still pass BOTH isDeepLink & processDeepLink
    const validEdgeUrls = [
      'https://aiwl2027.com/join/slug?ref=1',
      'https://fdb.im/msg/g_1/42',
      'https://im.example.com/#msg/g_1/42',
      'https://im.example.com/#addlist/%E4%B8%AD%E6%96%87',
      'fdb://addlist?slug=query_folder',
    ];
    for (const goodUrl of validEdgeUrls) {
      expect(isDeepLink(goodUrl), `isDeepLink(${goodUrl})`).toBe(true);
      expect(processDeepLink(goodUrl), `processDeepLink(${goodUrl})`).toBe(true);
    }
  });
});
