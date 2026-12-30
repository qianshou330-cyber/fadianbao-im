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
  // 18 canonical 50%-centered reaction center_icon .tgs assets under public/stickers/reaction_center/
  [905001, 905018],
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
  const trimmed = String(docId).trim();
  const n = Number(trimmed);
  if (n >= 905001 && n <= 905018) {
    return `./stickers/reaction_center/${trimmed}.tgs?v=462`;
  }
  return `./stickers/builtin/${trimmed}.tgs?v=461`;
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

interface BuiltinEmojiTgsDef {
  id: string;
  emoji: string;
}

const BUILTIN_ANIMATED_EMOJI_DEFS: ReadonlyArray<BuiltinEmojiTgsDef> = [
  // Primary 32 official custom/animated emojis (909001..909032)
  { id: '909001', emoji: '😂' },
  { id: '909002', emoji: '🤣' },
  { id: '909003', emoji: '😍' },
  { id: '909004', emoji: '🥰' },
  { id: '909005', emoji: '😎' },
  { id: '909006', emoji: '🥳' },
  { id: '909007', emoji: '😭' },
  { id: '909008', emoji: '😡' },
  { id: '909009', emoji: '🤔' },
  { id: '909010', emoji: '🤯' },
  { id: '909011', emoji: '🥺' },
  { id: '909012', emoji: '🤗' },
  { id: '909013', emoji: '❤️' },
  { id: '909014', emoji: '💖' },
  { id: '909015', emoji: '🔥' },
  { id: '909016', emoji: '💯' },
  { id: '909017', emoji: '🎉' },
  { id: '909018', emoji: '🚀' },
  { id: '909019', emoji: '✨' },
  { id: '909020', emoji: '👍' },
  { id: '909021', emoji: '👏' },
  { id: '909022', emoji: '🙏' },
  { id: '909023', emoji: '🤝' },
  { id: '909024', emoji: '🤑' },
  { id: '909025', emoji: '💎' },
  { id: '909026', emoji: '👑' },
  { id: '909027', emoji: '🏆' },
  { id: '909028', emoji: '🐱' },
  { id: '909029', emoji: '🐼' },
  { id: '909030', emoji: '☕' },
  { id: '909031', emoji: '🍻' },
  { id: '909032', emoji: '🦆' },
  // Extended bundled classic faces, gestures, celebration & nature emojis (900101..900910)
  { id: '900503', emoji: '😀' },
  { id: '900504', emoji: '😁' },
  { id: '900505', emoji: '😆' },
  { id: '900506', emoji: '😅' },
  { id: '900507', emoji: '😊' },
  { id: '900508', emoji: '😇' },
  { id: '900509', emoji: '😉' },
  { id: '900510', emoji: '😌' },
  { id: '900513', emoji: '😘' },
  { id: '900514', emoji: '😋' },
  { id: '900515', emoji: '😜' },
  { id: '900516', emoji: '🤪' },
  { id: '900517', emoji: '🤨' },
  { id: '900518', emoji: '🤓' },
  { id: '900520', emoji: '🤩' },
  { id: '900522', emoji: '😏' },
  { id: '900523', emoji: '😔' },
  { id: '900525', emoji: '😢' },
  { id: '900527', emoji: '😱' },
  { id: '900527', emoji: '😮' },
  { id: '900528', emoji: '😳' },
  { id: '900531', emoji: '😤' },
  { id: '900533', emoji: '🤭' },
  { id: '900534', emoji: '🤫' },
  { id: '900536', emoji: '🙄' },
  { id: '900537', emoji: '😴' },
  { id: '900538', emoji: '🥱' },
  { id: '900539', emoji: '😷' },
  { id: '900540', emoji: '🤠' },
  { id: '900541', emoji: '🤡' },
  { id: '900542', emoji: '👻' },
  { id: '900543', emoji: '👽' },
  { id: '900544', emoji: '💩' },
  { id: '900602', emoji: '🧡' },
  { id: '900604', emoji: '💕' },
  { id: '900605', emoji: '💞' },
  { id: '900606', emoji: '💔' },
  { id: '900607', emoji: '💋' },
  { id: '900608', emoji: '💝' },
  { id: '900609', emoji: '💌' },
  { id: '900610', emoji: '🌹' },
  { id: '900612', emoji: '👎' },
  { id: '900614', emoji: '🙌' },
  { id: '900617', emoji: '👌' },
  { id: '900618', emoji: '✌️' },
  { id: '900619', emoji: '🤞' },
  { id: '900620', emoji: '🤘' },
  { id: '900621', emoji: '💪' },
  { id: '900622', emoji: '👊' },
  { id: '900623', emoji: '👋' },
  { id: '900624', emoji: '✋' },
  { id: '900625', emoji: '👀' },
  { id: '900626', emoji: '🙈' },
  { id: '900702', emoji: '💸' },
  { id: '900703', emoji: '🪙' },
  { id: '900710', emoji: '🌟' },
  { id: '900711', emoji: '⚡' },
  { id: '900715', emoji: '🎊' },
  { id: '900716', emoji: '🎆' },
  { id: '900717', emoji: '🎈' },
  { id: '900718', emoji: '🎁' },
  { id: '900719', emoji: '🎀' },
  { id: '900721', emoji: '🎂' },
  { id: '900722', emoji: '🍾' },
  { id: '900724', emoji: '🥂' },
  { id: '900801', emoji: '🐒' },
  { id: '900802', emoji: '🐵' },
  { id: '900803', emoji: '🧐' },
  { id: '900804', emoji: '🫣' },
  { id: '900809', emoji: '🐻' },
  { id: '900810', emoji: '🦊' },
  { id: '900811', emoji: '🦁' },
  { id: '900812', emoji: '🐸' },
  { id: '900813', emoji: '🦄' },
  { id: '900814', emoji: '🐧' },
  { id: '900815', emoji: '🦉' },
  { id: '900816', emoji: '🐣' },
  { id: '900817', emoji: '🦚' },
  { id: '900818', emoji: '🐢' },
  { id: '900819', emoji: '🐙' },
  { id: '900820', emoji: '🦋' },
  { id: '900821', emoji: '🐝' },
  { id: '900822', emoji: '🌸' },
  { id: '900823', emoji: '🍀' },
  { id: '900824', emoji: '🌈' },
  { id: '900825', emoji: '🌞' },
  { id: '900827', emoji: '🍷' },
  { id: '900828', emoji: '🍔' },
  { id: '900829', emoji: '🍕' },
  { id: '900830', emoji: '🍜' },
  { id: '900831', emoji: '🍩' },
  { id: '900832', emoji: '🍓' },
  { id: '900108', emoji: '🤖' },
  { id: '900109', emoji: '🎨' },
  { id: '900110', emoji: '✍️' },
  { id: '900112', emoji: '🔑' },
  { id: '900113', emoji: '💠' },
  { id: '900207', emoji: '🐶' },
  { id: '900209', emoji: '⏰' },
  { id: '900210', emoji: '📊' },
  { id: '900311', emoji: '⭐' },
  { id: '900312', emoji: '🌠' },
  { id: '900313', emoji: '💫' },
  { id: '900315', emoji: '💥' },
  { id: '900403', emoji: '🤷' },
  { id: '900405', emoji: '📞' },
  { id: '900406', emoji: '📸' },
  { id: '900409', emoji: '🔒' },
  { id: '900411', emoji: '📅' },
  { id: '900412', emoji: '📱' },
  { id: '900902', emoji: '🔗' },
  { id: '900903', emoji: '💬' },
  { id: '900909', emoji: '🎶' },
  { id: '900910', emoji: '🔔' },
  // Theme picker emoticons mapped to bundled local .tgs assets
  { id: '900113', emoji: '🌊' },
  { id: '900823', emoji: '🌲' },
  { id: '900825', emoji: '🌅' },
  { id: '900312', emoji: '🌌' },
];

const BUILTIN_ANIMATED_EMOJI_EFFECT_DEFS: ReadonlyArray<BuiltinEmojiTgsDef> = [
  { id: '900104', emoji: '❤️' },
  { id: '900104', emoji: '💖' },
  { id: '900314', emoji: '🔥' },
  { id: '900315', emoji: '💥' },
  { id: '900316', emoji: '🎉' },
  { id: '900317', emoji: '🎊' },
  { id: '900318', emoji: '🎁' },
  { id: '900311', emoji: '⭐' },
  { id: '900312', emoji: '🌠' },
  { id: '900313', emoji: '💫' },
  { id: '900103', emoji: '✨' },
  { id: '900106', emoji: '💎' },
  { id: '900107', emoji: '🏆' },
  { id: '900105', emoji: '🎂' },
  { id: '900316', emoji: '🥳' },
  { id: '900316', emoji: '😂' },
  { id: '900316', emoji: '👍' },
  { id: '900314', emoji: '🚀' },
  { id: '900313', emoji: '😮' },
  { id: '900313', emoji: '🤯' },
];

interface BuiltinDicePackSpec {
  id: string;
  shortName: string;
  title: string;
  docIds: string[];
  isSlotMachine?: boolean;
}

const BUILTIN_DICE_SPECS: Record<string, BuiltinDicePackSpec> = {
  '🎰': {
    id: '9091',
    shortName: 'fadianbao_dice_slot',
    title: '幸运老虎机',
    isSlotMachine: true,
    docIds: Array.from({ length: 21 }, (_, idx) => String(909100 + idx)),
  },
  '🎲': {
    id: '9092',
    shortName: 'fadianbao_dice_cube',
    title: '幸运骰子',
    docIds: ['909200', '909201', '909202', '909203', '909204', '909205', '909206'],
  },
  '🎯': {
    id: '9093',
    shortName: 'fadianbao_dice_dart',
    title: '飞镖靶心',
    docIds: ['909300', '909301', '909302', '909303', '909304', '909305', '909306'],
  },
  '🏀': {
    id: '9094',
    shortName: 'fadianbao_dice_basketball',
    title: '趣味投篮',
    docIds: ['909400', '909401', '909402', '909403', '909404', '909405'],
  },
  '⚽': {
    id: '9095',
    shortName: 'fadianbao_dice_football',
    title: '点球射门',
    docIds: ['909500', '909501', '909502', '909503', '909504', '909505'],
  },
  '🎳': {
    id: '9096',
    shortName: 'fadianbao_dice_bowling',
    title: '保龄球大作战',
    docIds: ['909600', '909601', '909602', '909603', '909604', '909605', '909606'],
  },
};

function buildBundledTgsSticker(
  docId: string,
  emoji: string,
  shortName: string,
  setId: string,
): ApiSticker {
  const url = getBundledBuiltinStickerUrl(docId);
  const sticker: ApiSticker = {
    mediaType: 'sticker',
    id: docId,
    stickerSetInfo: { id: setId, accessHash: setId, shortName },
    emoji,
    isLottie: true,
    isVideo: false,
    width: 512,
    height: 512,
    isFree: true,
  };
  if (!stickerAssetById.has(docId)) {
    stickerAssetById.set(docId, {
      url,
      rawUrl: url,
      mimeType: 'application/x-tgsticker',
      format: 'tgs',
      isLottie: true,
      isVideo: false,
      fileName: `${docId}.tgs`,
    });
  }
  if (!BUILTIN_STICKER_URL_BY_ID.has(docId)) {
    BUILTIN_STICKER_URL_BY_ID.set(docId, url);
    BUILTIN_STICKER_BY_ID.set(docId, sticker);
    BUILTIN_STICKER_MIME_BY_ID.set(docId, 'application/x-tgsticker');
  }
  return sticker;
}

let cachedAnimatedEmojiResult: { set: ApiStickerSet; stickers: ApiSticker[] } | undefined;
let cachedAnimatedEmojiEffectsResult: { set: ApiStickerSet; stickers: ApiSticker[] } | undefined;
const cachedDiceSetByEmoji = new Map<
  string,
  { set: ApiStickerSet; stickers: ApiSticker[]; packs: Record<string, ApiSticker[]> }
>();

export function getBuiltinAnimatedEmojiSet(): { set: ApiStickerSet; stickers: ApiSticker[] } {
  if (cachedAnimatedEmojiResult) return cachedAnimatedEmojiResult;
  const setId = '9090';
  const shortName = 'fadianbao_animated_emojis';
  const stickers = BUILTIN_ANIMATED_EMOJI_DEFS.map(
    (item) => buildBundledTgsSticker(item.id, item.emoji, shortName, setId),
  );
  const set: ApiStickerSet = {
    id: setId,
    accessHash: setId,
    shortName,
    title: '发电报动态表情',
    count: stickers.length,
    installedDate: DEFAULT_INSTALLED_DATE,
    hasAnimatedThumb: true,
    stickers,
    packs: groupStickersByEmoji(stickers),
    covers: stickers.slice(0, 5),
  };
  cachedAnimatedEmojiResult = { set, stickers };
  return cachedAnimatedEmojiResult;
}

export function getBuiltinAnimatedEmojiEffectsSet(): { set: ApiStickerSet; stickers: ApiSticker[] } {
  if (cachedAnimatedEmojiEffectsResult) return cachedAnimatedEmojiEffectsResult;
  const setId = '9099';
  const shortName = 'fadianbao_animated_emoji_effects';
  const stickers = BUILTIN_ANIMATED_EMOJI_EFFECT_DEFS.map(
    (item) => buildBundledTgsSticker(item.id, item.emoji, shortName, setId),
  );
  const set: ApiStickerSet = {
    id: setId,
    accessHash: setId,
    shortName,
    title: '发电报表情交互特效',
    count: stickers.length,
    installedDate: DEFAULT_INSTALLED_DATE,
    hasAnimatedThumb: true,
    stickers,
    packs: groupStickersByEmoji(stickers),
    covers: stickers.slice(0, 5),
  };
  cachedAnimatedEmojiEffectsResult = { set, stickers };
  return cachedAnimatedEmojiEffectsResult;
}

export function getBuiltinDiceStickerSet(
  rawEmoji: string,
): { set: ApiStickerSet; stickers: ApiSticker[]; packs: Record<string, ApiSticker[]> } | undefined {
  const emoji = String(rawEmoji || '').replace(/\ufe0f/g, '').trim();
  const spec = BUILTIN_DICE_SPECS[emoji] || BUILTIN_DICE_SPECS[String(rawEmoji || '').trim()];
  if (!spec) return undefined;

  const cached = cachedDiceSetByEmoji.get(spec.id);
  if (cached) return cached;

  const stickers = spec.docIds.map((docId, idx) => {
    // Web A selectIdleDiceSticker matches '#\u20E3' and selectDiceSticker matches `${value}\u20E3`!
    // SlotMachine indexes stickers[0..20] positionally.
    const keycapEmoji = idx === 0
      ? '#\u20E3'
      : (spec.isSlotMachine ? `${idx}` : `${idx}\u20E3`);
    return buildBundledTgsSticker(docId, keycapEmoji, spec.shortName, spec.id);
  });
  const packs = groupStickersByEmoji(stickers);
  const set: ApiStickerSet = {
    id: spec.id,
    accessHash: spec.id,
    shortName: spec.shortName,
    title: spec.title,
    count: stickers.length,
    installedDate: DEFAULT_INSTALLED_DATE,
    hasAnimatedThumb: true,
    stickers,
    packs,
    covers: stickers.slice(0, 5),
  };
  const result = { set, stickers, packs };
  cachedDiceSetByEmoji.set(spec.id, result);
  return result;
}

