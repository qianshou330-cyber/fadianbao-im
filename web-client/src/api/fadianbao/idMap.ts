// Deterministic bijective ID mapping between FaDianBao string IDs (u_*, g_*, msg_*)
// and Telegram Web A numeric-string peer IDs / int32 message IDs.
import { CHANNEL_ID_BASE } from '../../config';

const USER_ID_BASE = 100_000_000;
const CHANNEL_RAW_BASE = 100_000;
const EPOCH_BASE_SEC = 1_700_000_000;
const MAX_MSG_ID = 2_147_000_000;

const goUserToTg = new Map<string, string>();
const tgToGoUser = new Map<string, string>();

const goGroupToTg = new Map<string, string>();
const tgToGoGroup = new Map<string, string>();

const goTopicToTg = new Map<string, number>();
const tgToGoTopic = new Map<string, string>(); // key: `${groupId}:${tgTopicId}` -> goTopicId

const goMsgToTg = new Map<string, number>();
const tgToGoMsg = new Map<string, string>(); // key: `${tgChatId}:${tgMsgId}` -> goMsgId

const folderTgToGoId = new Map<number, string>();

let monotonicMsgSeed = 1000;

function fnv1a32(input: string): number {
  let hash = 0x811c9dc5;
  for (let i = 0; i < input.length; i++) {
    hash ^= input.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  return (hash >>> 0) % 900_000_000;
}

function normalizeFdbId(fdbId?: number | string): string | undefined {
  if (typeof fdbId === 'number') {
    if (Number.isSafeInteger(fdbId) && fdbId > 0) {
      return String(fdbId);
    }
    return undefined;
  }
  if (typeof fdbId === 'string') {
    const trimmed = fdbId.trim();
    if (/^[1-9]\d{0,15}$/.test(trimmed)) {
      return trimmed;
    }
  }
  return undefined;
}

export function goUserIdToTgId(uid: string, fdbId?: number | string): string {
  if (!uid) return '100000001';
  if (uid === 'sys_777000' || uid === '777000') {
    goUserToTg.set('sys_777000', '777000');
    goUserToTg.set('777000', '777000');
    tgToGoUser.set('777000', 'sys_777000');
    return '777000';
  }
  const normalizedFdbId = normalizeFdbId(fdbId);
  const existing = goUserToTg.get(uid);
  if (existing) {
    // Keep existing forward mapping stable so cached messages/chats in Redux remain intact,
    // while still binding reverse lookup for the canonical server fdb_id if unclaimed.
    if (normalizedFdbId && normalizedFdbId !== existing && !tgToGoUser.has(normalizedFdbId)) {
      tgToGoUser.set(normalizedFdbId, uid);
    }
    return existing;
  }

  // Prefer authoritative server fdb_id (100000 + db id) so Web matches MTProto numeric IDs 1:1
  let tgId: string;
  if (normalizedFdbId && (!tgToGoUser.has(normalizedFdbId) || tgToGoUser.get(normalizedFdbId) === uid)) {
    tgId = normalizedFdbId;
  } else if (/^[1-9]\d{4,12}$/.test(uid)) {
    // Keep numeric positive IDs if already strictly numeric
    tgId = uid;
  } else {
    let candidate = USER_ID_BASE + fnv1a32(uid);
    while (tgToGoUser.has(String(candidate)) && tgToGoUser.get(String(candidate)) !== uid) {
      candidate += 1;
    }
    tgId = String(candidate);
  }

  goUserToTg.set(uid, tgId);
  tgToGoUser.set(tgId, uid);
  return tgId;
}

export function registerGoUserFdbId(uid?: string, fdbId?: number | string): string | undefined {
  if (!uid) return undefined;
  return goUserIdToTgId(uid, fdbId);
}

export function tgIdToGoUserId(tgId: string): string | undefined {
  if (tgId === '777000') {
    return tgToGoUser.get('777000') || 'sys_777000';
  }
  return tgToGoUser.get(tgId);
}

export const uidToTgUserId = goUserIdToTgId;
export const tgUserIdToUid = tgIdToGoUserId;

export function goGroupIdToTgId(groupId: string): string {
  if (!groupId) return String(-CHANNEL_ID_BASE - 100001n);
  const existing = goGroupToTg.get(groupId);
  if (existing) return existing;

  let offset = BigInt(CHANNEL_RAW_BASE + fnv1a32(groupId));
  let tgId = String(-CHANNEL_ID_BASE - offset);
  while (tgToGoGroup.has(tgId) && tgToGoGroup.get(tgId) !== groupId) {
    offset += 1n;
    tgId = String(-CHANNEL_ID_BASE - offset);
  }

  goGroupToTg.set(groupId, tgId);
  tgToGoGroup.set(tgId, groupId);
  return tgId;
}

export function tgIdToGoGroupId(tgId: string): string | undefined {
  return tgToGoGroup.get(tgId);
}

export function resolveGoPeer(tgChatId: string): { channelId: string; channelType: 1 | 2 } | undefined {
  if (tgChatId === '777000') {
    return { channelId: tgToGoUser.get('777000') || 'sys_777000', channelType: 1 };
  }
  const groupId = tgToGoGroup.get(tgChatId);
  if (groupId) {
    return { channelId: groupId, channelType: 2 };
  }
  const userId = tgToGoUser.get(tgChatId);
  if (userId) {
    return { channelId: userId, channelType: 1 };
  }
  return undefined;
}

export function goTopicIdToTgId(groupId: string, topicId: string): number {
  if (!topicId || topicId === 'general') return 1;
  const key = `${groupId}:${topicId}`;
  const existing = goTopicToTg.get(key);
  if (existing) return existing;

  let num = 10 + (fnv1a32(key) % 900_000);
  while (tgToGoTopic.has(`${groupId}:${num}`) && tgToGoTopic.get(`${groupId}:${num}`) !== topicId) {
    num += 1;
  }
  goTopicToTg.set(key, num);
  tgToGoTopic.set(`${groupId}:${num}`, topicId);
  return num;
}

export function tgTopicIdToGoId(groupId: string, tgTopicId?: number): string | undefined {
  if (!tgTopicId || tgTopicId <= 1) return undefined;
  return tgToGoTopic.get(`${groupId}:${tgTopicId}`);
}

export function goMsgIdToTgNum(
  tgChatId: string,
  goMsgId: string,
  createdAtIso?: string,
  serverTgMsgId?: number,
): number {
  const numericServerId = typeof serverTgMsgId === 'number'
    ? Math.trunc(serverTgMsgId)
    : Number.NaN;
  if (Number.isSafeInteger(numericServerId) && numericServerId > 0 && numericServerId <= MAX_MSG_ID) {
    const prev = goMsgToTg.get(goMsgId);
    if (prev && prev !== numericServerId && tgToGoMsg.get(`${tgChatId}:${prev}`) === goMsgId) {
      tgToGoMsg.delete(`${tgChatId}:${prev}`);
    }
    goMsgToTg.set(goMsgId, numericServerId);
    tgToGoMsg.set(`${tgChatId}:${numericServerId}`, goMsgId);
    return numericServerId;
  }

  const existing = goMsgToTg.get(goMsgId);
  if (existing) {
    tgToGoMsg.set(`${tgChatId}:${existing}`, goMsgId);
    return existing;
  }

  let base: number;
  if (createdAtIso) {
    const ms = Date.parse(createdAtIso);
    if (!Number.isNaN(ms)) {
      const secDelta = Math.max(1, Math.floor(ms / 1000) - EPOCH_BASE_SEC);
      base = Math.min(MAX_MSG_ID - 10000, secDelta * 10 + Math.floor((ms % 1000) / 100));
    } else {
      base = ++monotonicMsgSeed;
    }
  } else {
    const secDelta = Math.max(1, Math.floor(Date.now() / 1000) - EPOCH_BASE_SEC);
    base = Math.min(MAX_MSG_ID - 10000, secDelta * 10);
  }

  let candidate = Math.max(100, base);
  while (tgToGoMsg.has(`${tgChatId}:${candidate}`) && tgToGoMsg.get(`${tgChatId}:${candidate}`) !== goMsgId) {
    candidate += 1;
  }

  goMsgToTg.set(goMsgId, candidate);
  tgToGoMsg.set(`${tgChatId}:${candidate}`, goMsgId);
  return candidate;
}

export function tgMsgNumToGoId(tgChatId: string, tgMsgNum: number): string | undefined {
  return tgToGoMsg.get(`${tgChatId}:${tgMsgNum}`);
}

export function setGoFolderIdMapping(tgFolderId: number, goFolderId: string): void {
  if (Number.isFinite(tgFolderId) && goFolderId) {
    folderTgToGoId.set(tgFolderId, goFolderId);
  }
}

export function deleteGoFolderIdMapping(tgFolderId: number): void {
  if (Number.isFinite(tgFolderId)) {
    folderTgToGoId.delete(tgFolderId);
  }
}

export function clearGoFolderIdMappings(): void {
  folderTgToGoId.clear();
}

export function resolveGoFolderId(tgFolderId: number | string | undefined | null): string | undefined {
  if (tgFolderId === undefined || tgFolderId === null) return undefined;
  if (typeof tgFolderId === 'string') {
    const trimmed = tgFolderId.trim();
    if (!trimmed) return undefined;
    const numeric = Number(trimmed);
    if (Number.isFinite(numeric) && folderTgToGoId.has(numeric)) {
      return folderTgToGoId.get(numeric);
    }
    if (/^(fld_|mtf:|mtfolder_)/.test(trimmed)) {
      return trimmed;
    }
    return undefined;
  }
  if (typeof tgFolderId === 'number' && Number.isFinite(tgFolderId)) {
    return folderTgToGoId.get(tgFolderId);
  }
  return undefined;
}

export function clearIdMappings() {
  goUserToTg.clear();
  tgToGoUser.clear();
  goGroupToTg.clear();
  tgToGoGroup.clear();
  goTopicToTg.clear();
  tgToGoTopic.clear();
  goMsgToTg.clear();
  tgToGoMsg.clear();
  folderTgToGoId.clear();
}
