// Dynamic Server Built-in + Public DB Animated Sticker Packs with Offline Local Fallback
import type { ApiSticker, ApiStickerSet } from '../types';

import { readSessionValue } from '../../util/passcode/sessionStore';
import {
  getServerBaseUrl,
  invokeTauriNativeHttp,
  isTauriRuntime,
  normalizeBaseUrl,
  resolveMediaUrl,
} from './endpointRouter';

export type StickerFormat = 'tgs' | 'webp' | 'png' | 'webm' | 'gif';

export interface LocalStickerEntry {
  id: string;
  file: string;
  emoji: string;
}

export interface StickerAssetInfo {
  url: string;
  rawUrl: string;
  mimeType: string;
  format: StickerFormat;
  isLottie: boolean;
  isVideo: boolean;
  fileId?: string;
  fileName?: string;
}

export interface BackendStickerItem {
  id?: string | number;
  doc_id?: string | number;
  file_id?: string;
  emoji?: string;
  format?: string;
  url?: string;
  media_url?: string;
  file_name?: string;
  filename?: string;
  mime_type?: string;
  width?: number;
  height?: number;
  is_custom_emoji?: boolean;
}

export interface BackendStickerPack {
  pack_id?: string | number;
  id?: string | number;
  name?: string;
  short_name?: string;
  shortName?: string;
  title?: string;
  is_public?: boolean;
  is_builtin?: boolean;
  builtin?: boolean;
  is_official?: boolean;
  is_custom_emoji?: boolean;
  is_emoji?: boolean;
  items?: BackendStickerItem[];
  stickers?: BackendStickerItem[];
  created_at?: string;
}

export interface LoadStickerPacksOptions {
  force?: boolean;
  token?: string;
  baseUrl?: string;
  fetcher?: () => Promise<{ packs?: BackendStickerPack[] } | BackendStickerPack[] | undefined>;
}

const STORAGE_TOKEN_KEY = 'fdb_jwt_token';
const REMOTE_CACHE_TTL_MS = 60_000;
const DEFAULT_INSTALLED_DATE = 1735689600;

// All 282 built-in animated .tgs stickers bundled statically under public/stickers/builtin/<docId>.tgs
const BUNDLED_BUILTIN_DOC_ID_RANGES: ReadonlyArray<readonly [number, number]> = [
  [900101, 900114],
  [900201, 900213],
  [900301, 900318],
  [900401, 900415],
  [900501, 900544],
  [900601, 900626],
  [900701, 900724],
  [900801, 900832],
  [900901, 900910],
  [909001, 909032],
  [909100, 909120],
  [909200, 909206],
  [909300, 909306],
  [909400, 909405],
  [909500, 909505],
  [909600, 909606],
];

export function isBundledBuiltinStickerId(id?: string | number): boolean {
  const s = String(id ?? '').trim();
  if (!/^\d{6}$/.test(s)) return false;
  const n = Number(s);
  for (let i = 0; i < BUNDLED_BUILTIN_DOC_ID_RANGES.length; i += 1) {
    const [min, max] = BUNDLED_BUILTIN_DOC_ID_RANGES[i];
    if (n >= min && n <= max) return true;
  }
  return false;
}

export function getBundledBuiltinStickerUrl(docId: string | number): string {
  return `./stickers/builtin/${String(docId).trim()}.tgs?v=461`;
}

const PACK_OFFICIAL: LocalStickerEntry[] = [
  { id: '900101', file: 'greeting.tgs', emoji: '👋' },
  { id: '900105', file: 'cake.tgs', emoji: '🎂' },
  { id: '900103', file: 'sparkles_emoji.tgs', emoji: '✨' },
  { id: '900104', file: 'reaction_effect.tgs', emoji: '❤️' },
  { id: '900106', file: 'diamond.tgs', emoji: '💎' },
  { id: '900107', file: 'winners.tgs', emoji: '🏆' },
  { id: '900108', file: 'robot.tgs', emoji: '🤖' },
  { id: '900109', file: 'palette.tgs', emoji: '🎨' },
  { id: '900110', file: 'writing.tgs', emoji: '✍️' },
  { id: '900102', file: 'hello_status.tgs', emoji: '😊' },
];

const PACK_GAMES: LocalStickerEntry[] = [
  { id: '900201', file: 'dice_6.tgs', emoji: '🎲' },
  { id: '900202', file: 'dice_idle.tgs', emoji: '🎯' },
  { id: '900203', file: 'dart_idle.tgs', emoji: '🏹' },
  { id: '900204', file: 'bball_idle.tgs', emoji: '🏀' },
  { id: '900205', file: 'fball_idle.tgs', emoji: '⚽' },
  { id: '900206', file: 'slot_pull.tgs', emoji: '🎰' },
  { id: '900207', file: 'dog_empty.tgs', emoji: '🐶' },
  { id: '900208', file: 'sleep.tgs', emoji: '😴' },
  { id: '900209', file: 'hours.tgs', emoji: '⏰' },
  { id: '900210', file: 'stats.tgs', emoji: '📊' },
];

const PACK_ACTIONS: LocalStickerEntry[] = [
  { id: '900301', file: 'stop.tgs', emoji: '🛑' },
  { id: '900302', file: 'toast_pin.tgs', emoji: '📌' },
  { id: '900303', file: 'toast_unpin.tgs', emoji: '📍' },
  { id: '900304', file: 'toast_saved.tgs', emoji: '🔖' },
  { id: '900305', file: 'toast_copy.tgs', emoji: '📋' },
  { id: '900306', file: 'toast_forward.tgs', emoji: '↪️' },
  { id: '900307', file: 'toast_archived.tgs', emoji: '📦' },
  { id: '900308', file: 'toast_mute.tgs', emoji: '🔇' },
  { id: '900309', file: 'toast_unmute.tgs', emoji: '🔔' },
  { id: '900310', file: 'toast_delete.tgs', emoji: '🗑️' },
];

export const BUILTIN_STICKER_URL_BY_ID = new Map<string, string>();
export const BUILTIN_STICKER_BY_ID = new Map<string, ApiSticker>();
export const BUILTIN_STICKER_MIME_BY_ID = new Map<string, string>();

const stickerAssetById = new Map<string, StickerAssetInfo>();
const stickerSetThumbById = new Map<string, StickerAssetInfo>();

// Preserve immutable local fallback entries so offline startup and legacy IDs never break
const fallbackStickerById = new Map<string, ApiSticker>();
const fallbackAssetById = new Map<string, StickerAssetInfo>();
const fallbackSetThumbById = new Map<string, StickerAssetInfo>();

export function detectStickerFormat(
  format?: string,
  url?: string,
  fileName?: string,
  mimeType?: string,
): {
  format: StickerFormat;
  mimeType: string;
  isLottie: boolean;
  isVideo: boolean;
} {
  const fmt = String(format || '').trim().toLowerCase();
  const mime = String(mimeType || '').trim().toLowerCase();
  const cleanUrl = String(url || '').split('?')[0].toLowerCase();
  const fname = String(fileName || '').trim().toLowerCase();

  if (
    fmt === 'tgs'
    || fmt === 'lottie'
    || fmt === 'lottie_json'
    || mime.includes('tgsticker')
    || cleanUrl.endsWith('.tgs')
    || fname.endsWith('.tgs')
  ) {
    return {
      format: 'tgs',
      mimeType: 'application/x-tgsticker',
      isLottie: true,
      isVideo: false,
    };
  }
  if (
    fmt === 'webm'
    || fmt === 'video'
    || mime.startsWith('video/')
    || cleanUrl.endsWith('.webm')
    || fname.endsWith('.webm')
  ) {
    return {
      format: 'webm',
      mimeType: 'video/webm',
      isLottie: false,
      isVideo: true,
    };
  }
  if (
    fmt === 'gif'
    || mime === 'image/gif'
    || cleanUrl.endsWith('.gif')
    || fname.endsWith('.gif')
  ) {
    return {
      format: 'gif',
      mimeType: 'image/gif',
      isLottie: false,
      isVideo: false,
    };
  }
  if (
    fmt === 'png'
    || mime === 'image/png'
    || cleanUrl.endsWith('.png')
    || fname.endsWith('.png')
  ) {
    return {
      format: 'png',
      mimeType: 'image/png',
      isLottie: false,
      isVideo: false,
    };
  }
  if (
    fmt === 'webp'
    || mime === 'image/webp'
    || cleanUrl.endsWith('.webp')
    || fname.endsWith('.webp')
  ) {
    return {
      format: 'webp',
      mimeType: 'image/webp',
      isLottie: false,
      isVideo: false,
    };
  }
  if (cleanUrl.includes('/stickers/builtin/')) {
    return {
      format: 'tgs',
      mimeType: 'application/x-tgsticker',
      isLottie: true,
      isVideo: false,
    };
  }
  return {
    format: 'webp',
    mimeType: 'image/webp',
    isLottie: false,
    isVideo: false,
  };
}

function groupStickersByEmoji(stickers: ApiSticker[]): Record<string, ApiSticker[]> {
  const packs: Record<string, ApiSticker[]> = {};
  for (const s of stickers) {
    const key = s.emoji || '✨';
    if (!packs[key]) {
      packs[key] = [];
    }
    packs[key].push(s);
  }
  return packs;
}

function buildLocalSticker(entry: LocalStickerEntry, shortName: string): ApiSticker {
  return {
    mediaType: 'sticker',
    id: entry.id,
    stickerSetInfo: { shortName },
    emoji: entry.emoji,
    isLottie: true,
    isVideo: false,
    width: 512,
    height: 512,
    isFree: true,
  };
}

function buildFallbackPack(
  id: string,
  shortName: string,
  title: string,
  entries: LocalStickerEntry[],
): ApiStickerSet {
  const stickers = entries.map((e) => {
    const s = buildLocalSticker(e, shortName);
    const relPath = isBundledBuiltinStickerId(e.id)
      ? getBundledBuiltinStickerUrl(e.id)
      : `./stickers/tg_placeholder/${e.file}`;
    const asset: StickerAssetInfo = {
      url: relPath,
      rawUrl: relPath,
      mimeType: 'application/x-tgsticker',
      format: 'tgs',
      isLottie: true,
      isVideo: false,
      fileName: e.file,
    };
    fallbackStickerById.set(e.id, s);
    fallbackAssetById.set(e.id, asset);
    BUILTIN_STICKER_URL_BY_ID.set(e.id, relPath);
    BUILTIN_STICKER_BY_ID.set(e.id, s);
    BUILTIN_STICKER_MIME_BY_ID.set(e.id, asset.mimeType);
    stickerAssetById.set(e.id, asset);
    return s;
  });
  if (entries.length > 0) {
    const firstPath = isBundledBuiltinStickerId(entries[0].id)
      ? getBundledBuiltinStickerUrl(entries[0].id)
      : `./stickers/tg_placeholder/${entries[0].file}`;
    const thumbAsset: StickerAssetInfo = {
      url: firstPath,
      rawUrl: firstPath,
      mimeType: 'application/x-tgsticker',
      format: 'tgs',
      isLottie: true,
      isVideo: false,
      fileName: entries[0].file,
    };
    fallbackSetThumbById.set(id, thumbAsset);
    BUILTIN_STICKER_URL_BY_ID.set(id, firstPath);
    BUILTIN_STICKER_MIME_BY_ID.set(id, thumbAsset.mimeType);
    stickerSetThumbById.set(id, thumbAsset);
  }
  return {
    id,
    accessHash: id,
    shortName,
    title,
    count: stickers.length,
    installedDate: DEFAULT_INSTALLED_DATE,
    hasAnimatedThumb: true,
    stickers,
    packs: groupStickersByEmoji(stickers),
    covers: stickers.slice(0, 5),
  };
}

const FALLBACK_STICKER_SETS: ApiStickerSet[] = [
  buildFallbackPack('9001', 'fdb_official_tgs', '发电报动态贴纸', PACK_OFFICIAL),
  buildFallbackPack('9002', 'fdb_games_tgs', '趣味互动贴纸', PACK_GAMES),
  buildFallbackPack('9003', 'fdb_status_tgs', '快捷状态贴纸', PACK_ACTIONS),
];

export const BUILTIN_STICKER_SETS: ApiStickerSet[] = [...FALLBACK_STICKER_SETS];

let activeRegularSets: ApiStickerSet[] = [...FALLBACK_STICKER_SETS];
let activeCustomEmojiSets: ApiStickerSet[] = [];
let activeAllSets: ApiStickerSet[] = [...FALLBACK_STICKER_SETS];

let hasLoadedRemote = false;
let lastLoadedAt = 0;
let lastLoadedBaseUrl = '';
let inFlightPromise: Promise<ApiStickerSet[]> | undefined;

function buildSetThumbFlags(firstAsset?: StickerAssetInfo): Pick<
  ApiStickerSet,
  'hasThumbnail' | 'hasAnimatedThumb' | 'hasVideoThumb' | 'hasStaticThumb'
> {
  if (!firstAsset) return {};
  if (firstAsset.isLottie) {
    return {
      hasAnimatedThumb: true,
    };
  }
  if (firstAsset.isVideo) {
    return {
      hasThumbnail: true,
      hasVideoThumb: true,
    };
  }
  return {
    hasThumbnail: true,
    hasStaticThumb: true,
  };
}

function parseInstalledDate(iso?: string): number {
  if (!iso) return DEFAULT_INSTALLED_DATE;
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? DEFAULT_INSTALLED_DATE : Math.floor(ms / 1000);
}

function isRemotePackBuiltin(pack: BackendStickerPack): boolean {
  if (pack.is_builtin || pack.builtin || pack.is_official) return true;
  const pid = String(pack.pack_id ?? pack.id ?? '');
  if (/^90\d{2}$/.test(pid)) return true;
  const items = pack.items || pack.stickers || [];
  return items.some((it) => String(it.url || it.media_url || '').includes('/stickers/builtin/'));
}

function mapBackendPackToStickerSet(
  pack: BackendStickerPack,
  packIndex: number,
  baseUrl: string,
): {
  set: ApiStickerSet;
  assets: Array<{ id: string; sticker: ApiSticker; asset: StickerAssetInfo }>;
  thumb?: StickerAssetInfo;
} | undefined {
  const rawItems = Array.isArray(pack.items)
    ? pack.items
    : (Array.isArray(pack.stickers) ? pack.stickers : []);
  if (rawItems.length === 0) return undefined;

  const packId = String(pack.pack_id ?? pack.id ?? pack.name ?? pack.short_name ?? `pack_${packIndex + 1}`).trim();
  const shortName = String(pack.name || pack.short_name || pack.shortName || packId).trim();
  const title = String(pack.title || shortName || '公共贴纸包').trim();
  const isCustomEmoji = Boolean(pack.is_custom_emoji || pack.is_emoji);

  const stickers: ApiSticker[] = [];
  const assets: Array<{ id: string; sticker: ApiSticker; asset: StickerAssetInfo }> = [];

  for (let idx = 0; idx < rawItems.length; idx += 1) {
    const item = rawItems[idx];
    const rawId = item.id !== undefined && String(item.id).trim()
      ? String(item.id).trim()
      : (item.doc_id !== undefined && String(item.doc_id).trim()
        ? String(item.doc_id).trim()
        : (item.file_id && String(item.file_id).trim()
          ? String(item.file_id).trim()
          : `${packId}_${idx + 1}`));

    const isBundledLocal = isBundledBuiltinStickerId(rawId);
    const localBuiltinUrl = isBundledLocal ? getBundledBuiltinStickerUrl(rawId) : '';
    const rawUrl = String(
      item.url
      || item.media_url
      || (item.file_id ? `/api/v1/media/${encodeURIComponent(item.file_id)}` : '')
      || localBuiltinUrl,
    ).trim();
    if (!rawUrl) continue;

    const resolvedUrl = isBundledLocal ? localBuiltinUrl : resolveMediaUrl(rawUrl, baseUrl);
    const fileName = item.file_name || item.filename || (isBundledLocal ? `${rawId}.tgs` : undefined);
    const detected = isBundledLocal
      ? {
        format: 'tgs' as StickerFormat,
        mimeType: 'application/x-tgsticker',
        isLottie: true,
        isVideo: false,
      }
      : detectStickerFormat(item.format, rawUrl, fileName, item.mime_type);

    const sticker: ApiSticker = {
      mediaType: 'sticker',
      id: rawId,
      stickerSetInfo: { shortName },
      emoji: String(item.emoji || '✨').trim() || '✨',
      ...(isCustomEmoji || item.is_custom_emoji ? { isCustomEmoji: true } : {}),
      isLottie: detected.isLottie,
      isVideo: detected.isVideo,
      width: Number(item.width) || 512,
      height: Number(item.height) || 512,
      isFree: true,
    };

    const asset: StickerAssetInfo = {
      url: resolvedUrl,
      rawUrl,
      mimeType: detected.mimeType,
      format: detected.format,
      isLottie: detected.isLottie,
      isVideo: detected.isVideo,
      fileId: item.file_id,
      fileName,
    };

    stickers.push(sticker);
    assets.push({ id: rawId, sticker, asset });
  }

  if (stickers.length === 0) return undefined;

  const firstAsset = assets[0]?.asset;
  const set: ApiStickerSet = {
    id: packId,
    accessHash: packId,
    shortName,
    title,
    ...(isCustomEmoji ? { isEmoji: true as const } : {}),
    count: stickers.length,
    installedDate: parseInstalledDate(pack.created_at),
    ...buildSetThumbFlags(firstAsset),
    stickers,
    packs: groupStickersByEmoji(stickers),
    covers: stickers.slice(0, 5),
  };

  return { set, assets, thumb: firstAsset };
}

function applyMappedStickerPacks(remotePacks: BackendStickerPack[], baseUrl: string) {
  const mappedEntries = remotePacks
    .map((p, idx) => mapBackendPackToStickerSet(p, idx, baseUrl))
    .filter((entry): entry is NonNullable<typeof entry> => Boolean(entry));

  const backendIncludesBuiltin = remotePacks.some(isRemotePackBuiltin);

  // Reset lookup registries with local fallback first so historical/legacy IDs remain resolvable
  BUILTIN_STICKER_URL_BY_ID.clear();
  BUILTIN_STICKER_BY_ID.clear();
  BUILTIN_STICKER_MIME_BY_ID.clear();
  stickerAssetById.clear();
  stickerSetThumbById.clear();

  fallbackStickerById.forEach((sticker, id) => {
    BUILTIN_STICKER_BY_ID.set(id, sticker);
  });
  fallbackAssetById.forEach((asset, id) => {
    stickerAssetById.set(id, asset);
    BUILTIN_STICKER_URL_BY_ID.set(id, asset.url);
    BUILTIN_STICKER_MIME_BY_ID.set(id, asset.mimeType);
  });
  fallbackSetThumbById.forEach((thumb, id) => {
    stickerSetThumbById.set(id, thumb);
    BUILTIN_STICKER_URL_BY_ID.set(id, thumb.url);
    BUILTIN_STICKER_MIME_BY_ID.set(id, thumb.mimeType);
  });

  // Overlay all server-provided built-in + DB packs (takes precedence over local fallbacks!)
  const seenIds = new Set<string>();
  const finalSets: ApiStickerSet[] = [];

  if (!backendIncludesBuiltin) {
    for (const fb of FALLBACK_STICKER_SETS) {
      seenIds.add(fb.id);
      finalSets.push(fb);
    }
  }

  for (const entry of mappedEntries) {
    for (const item of entry.assets) {
      BUILTIN_STICKER_BY_ID.set(item.id, item.sticker);
      BUILTIN_STICKER_URL_BY_ID.set(item.id, item.asset.url);
      BUILTIN_STICKER_MIME_BY_ID.set(item.id, item.asset.mimeType);
      stickerAssetById.set(item.id, item.asset);
    }
    if (entry.thumb) {
      stickerSetThumbById.set(entry.set.id, entry.thumb);
      if (!stickerAssetById.has(entry.set.id)) {
        BUILTIN_STICKER_URL_BY_ID.set(entry.set.id, entry.thumb.url);
        BUILTIN_STICKER_MIME_BY_ID.set(entry.set.id, entry.thumb.mimeType);
      }
    }
    if (!seenIds.has(entry.set.id)) {
      seenIds.add(entry.set.id);
      finalSets.push(entry.set);
    }
  }

  // Never leave user with zero sticker packs if server returned empty packs array
  const effectiveAll = finalSets.length > 0 ? finalSets : [...FALLBACK_STICKER_SETS];
  activeAllSets = effectiveAll;
  activeRegularSets = effectiveAll.filter((s) => !s.isEmoji);
  activeCustomEmojiSets = effectiveAll.filter((s) => Boolean(s.isEmoji));

  // Keep exported BUILTIN_STICKER_SETS array mutated in-place for all existing consumers
  BUILTIN_STICKER_SETS.splice(0, BUILTIN_STICKER_SETS.length, ...activeRegularSets);
}

function readStoredToken(): string {
  if (typeof window === 'undefined') return '';
  try {
    return (readSessionValue(STORAGE_TOKEN_KEY) || '').trim();
  } catch {
    return '';
  }
}

async function fetchRemotePacksRaw(
  baseUrl: string,
  token: string,
): Promise<{ packs?: BackendStickerPack[] } | BackendStickerPack[] | undefined> {
  const cleanBase = normalizeBaseUrl(baseUrl);
  if (!cleanBase) return undefined;
  const endpoint = `${cleanBase}/api/v1/stickers/packs`;
  const headers: Record<string, string> = {};
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }

  try {
    const res = await fetch(endpoint, { headers, cache: 'no-store' });
    if (res.ok) {
      return (await res.json()) as { packs?: BackendStickerPack[] } | BackendStickerPack[];
    }
  } catch {
    // Fallback to Tauri native HTTP below if running inside desktop WebView
  }

  if (isTauriRuntime()) {
    const nativeRes = await invokeTauriNativeHttp({
      url: endpoint,
      method: 'GET',
      headers,
      timeoutMs: 10_000,
    }).catch(() => undefined);
    if (nativeRes && nativeRes.status >= 200 && nativeRes.status < 300 && nativeRes.body) {
      return JSON.parse(nativeRes.body) as { packs?: BackendStickerPack[] } | BackendStickerPack[];
    }
  }

  return undefined;
}

export async function loadRemoteStickerPacks(
  options: LoadStickerPacksOptions = {},
): Promise<ApiStickerSet[]> {
  const baseUrl = normalizeBaseUrl(options.baseUrl || getServerBaseUrl());
  const now = Date.now();
  const isFresh = hasLoadedRemote
    && lastLoadedBaseUrl === baseUrl
    && now - lastLoadedAt < REMOTE_CACHE_TTL_MS;

  if (!options.force && isFresh) {
    return activeAllSets;
  }

  if (inFlightPromise && !options.force) {
    return inFlightPromise;
  }

  const token = options.token !== undefined ? options.token : readStoredToken();
  const run = (async () => {
    try {
      const data = options.fetcher
        ? await options.fetcher()
        : await fetchRemotePacksRaw(baseUrl, token);
      if (data) {
        const packs = Array.isArray(data)
          ? data
          : (Array.isArray(data.packs) ? data.packs : []);
        applyMappedStickerPacks(packs, baseUrl);
        hasLoadedRemote = true;
        lastLoadedAt = Date.now();
        lastLoadedBaseUrl = baseUrl;
      }
    } catch {
      // Offline or unauthenticated: gracefully keep current/fallback local packs
    }
    return activeAllSets;
  })();

  inFlightPromise = run;
  try {
    return await run;
  } finally {
    if (inFlightPromise === run) {
      inFlightPromise = undefined;
    }
  }
}

export function invalidateRemoteStickerPacksCache(): void {
  hasLoadedRemote = false;
  lastLoadedAt = 0;
}

export function resetRemoteStickerPacks(): void {
  hasLoadedRemote = false;
  lastLoadedAt = 0;
  lastLoadedBaseUrl = '';
  inFlightPromise = undefined;
  applyMappedStickerPacks([], getServerBaseUrl());
}

export function getAllStickerSets(): ApiStickerSet[] {
  return activeAllSets;
}

export function getRegularStickerSets(): ApiStickerSet[] {
  return activeRegularSets;
}

export function getCustomEmojiStickerSets(): ApiStickerSet[] {
  return activeCustomEmojiSets;
}

export function getAllStickers(): ApiSticker[] {
  return activeAllSets.flatMap((s) => s.stickers || []);
}

function computeSetsHash(prefix: string, sets: ApiStickerSet[]): string {
  const sig = sets.map((s) => `${s.id}:${s.count}:${s.stickers?.[0]?.id || ''}`).join('|');
  return `${prefix}_${sets.length}_${sig.length}_${sig.slice(0, 64)}`;
}

export function getStickerSetsHash(): string {
  return computeSetsHash('fdb_v4_st', activeRegularSets);
}

export function getCustomEmojiSetsHash(): string {
  return computeSetsHash('fdb_v4_ce', activeCustomEmojiSets);
}

export function findBuiltinStickerSet(shortName?: string, id?: string): ApiStickerSet | undefined {
  return activeAllSets.find(
    (s) => (shortName && s.shortName === shortName) || (id && s.id === id),
  );
}

export function resolveStickerAssetInfo(
  kind: 'sticker' | 'stickerSet',
  id: string,
): StickerAssetInfo | undefined {
  if (!id) return undefined;
  const found = kind === 'stickerSet'
    ? (stickerSetThumbById.get(id) || stickerAssetById.get(id))
    : (stickerAssetById.get(id) || stickerSetThumbById.get(id));

  // Built-in numeric <docId> stickers always resolve locally from ./stickers/builtin/${docId}.tgs (0 backend round-trips)
  if (kind === 'sticker' && isBundledBuiltinStickerId(id)) {
    const localUrl = getBundledBuiltinStickerUrl(id);
    if (found) {
      return found.url === localUrl ? found : { ...found, url: localUrl };
    }
    return {
      url: localUrl,
      rawUrl: localUrl,
      mimeType: 'application/x-tgsticker',
      format: 'tgs',
      isLottie: true,
      isVideo: false,
      fileName: `${id}.tgs`,
    };
  }

  if (!found) return undefined;
  if (
    found.url.startsWith('./')
    || found.url.startsWith('blob:')
    || found.url.startsWith('data:')
    || found.rawUrl.startsWith('./')
    || found.rawUrl.startsWith('blob:')
    || found.rawUrl.startsWith('data:')
  ) {
    return found;
  }
  const freshUrl = resolveMediaUrl(found.rawUrl, getServerBaseUrl());
  if (freshUrl !== found.url) {
    return { ...found, url: freshUrl };
  }
  return found;
}
