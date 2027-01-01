import type {
  ApiOnProgress,
  ApiParsedMedia,
  ApiPreparedMedia,
} from '../api/types';
import {
  ApiMediaFormat,
} from '../api/types';

import {
  DEBUG, MEDIA_CACHE_DISABLED, MEDIA_CACHE_MAX_BYTES, MEDIA_CACHE_NAME,
  MEDIA_CACHE_NAME_AVATARS,
} from '../config';
import { isLocalCacheEnabled } from '../api/fadianbao/localCache';
import {
  directStreamUrlRegistry,
  mediaUrlRegistry,
  resolveDirectStreamUrl,
} from '../api/fadianbao/mappers';
import {
  getBundledBuiltinStickerUrl,
  isBundledBuiltinStickerId,
  resolveStickerAssetInfo,
} from '../api/fadianbao/stickers';
import { callApi, cancelApiProgress } from '../api/gramjs';
import {
  IS_OPUS_SUPPORTED, IS_PROGRESSIVE_SUPPORTED,
} from './browser/windowEnvironment';
import * as cacheApi from './cacheApi';
import { fetchBlob } from './files';
import { ACCOUNT_SLOT } from './multiaccount';
import { oggToWav } from './oggToWav';

const asCacheApiType = {
  [ApiMediaFormat.BlobUrl]: cacheApi.Type.Blob,
  [ApiMediaFormat.Text]: cacheApi.Type.Text,
  [ApiMediaFormat.DownloadUrl]: undefined,
  [ApiMediaFormat.Progressive]: undefined,
};

const PROGRESSIVE_URL_PREFIX = './progressive/';
const DOWNLOAD_URL_PREFIX = './download/';
const MAX_MEDIA_RETRIES = 5;
const MAX_MEMORY_CACHE_ENTRIES = 250;
const RELEASE_REVOKE_DELAY = 60000; // Lets the browser finish reading a blob it started saving

const memoryCache = new Map<string, ApiPreparedMedia>();
const fetchPromises = new Map<string, Promise<ApiPreparedMedia | undefined>>();
const progressCallbacks = new Map<string, Map<string, ApiOnProgress>>();
const cancellableCallbacks = new Map<string, ApiOnProgress>();

let memoryCacheGeneration = 0;

function isOggAudioMime(mime?: string): boolean {
  const lower = String(mime || '').trim().toLowerCase();
  return /^(?:audio|application)\/ogg(?:\s*;|$)/i.test(lower) || lower.includes('audio/opus');
}

function isDirtyHtmlMime(mime?: string): boolean {
  const lower = String(mime || '').trim().toLowerCase();
  return lower.includes('text/html') || lower.includes('application/xhtml+xml');
}

function getMemoryCacheEntry(url: string): ApiPreparedMedia | undefined {
  const val = memoryCache.get(url);
  if (val !== undefined) {
    // Refresh LRU recency
    memoryCache.delete(url);
    memoryCache.set(url, val);
  }
  return val;
}

function setMemoryCacheEntry(url: string, value: ApiPreparedMedia) {
  const existing = memoryCache.get(url);
  if (existing !== undefined) {
    memoryCache.delete(url);
    if (typeof existing === 'string' && existing.startsWith('blob:') && existing !== value) {
      setTimeout(() => URL.revokeObjectURL(existing), RELEASE_REVOKE_DELAY);
    }
  }
  memoryCache.set(url, value);
  while (memoryCache.size > MAX_MEMORY_CACHE_ENTRIES) {
    const oldestKey = memoryCache.keys().next().value;
    if (oldestKey === undefined) break;
    const evicted = memoryCache.get(oldestKey);
    memoryCache.delete(oldestKey);
    if (typeof evicted === 'string' && evicted.startsWith('blob:')) {
      setTimeout(() => URL.revokeObjectURL(evicted), RELEASE_REVOKE_DELAY);
    }
  }
}

function resolveBuiltinStickerAsset(url: string): { matched: boolean; resolvedUrl?: string } {
  const [baseKey, qs = ''] = url.split('?');
  const m = baseKey.match(/^(?:document|sticker|stickerSet)(.+)$/);
  if (!m) return { matched: false };
  const kind = baseKey.startsWith('stickerSet') ? 'stickerSet' : 'sticker';
  const docId = m[1];

  // Zero backend round-trip: resolve any bundled numeric <docId> directly from ./stickers/builtin/${docId}.tgs
  if (kind === 'sticker' && isBundledBuiltinStickerId(docId)) {
    if (/(?:^|&)size=/.test(qs)) {
      return { matched: true, resolvedUrl: undefined };
    }
    const relPath = getBundledBuiltinStickerUrl(docId);
    const absUrl = typeof window !== 'undefined'
      ? new URL(relPath, window.location.href).href
      : relPath;
    return { matched: true, resolvedUrl: absUrl };
  }

  const asset = resolveStickerAssetInfo(kind, docId);
  if (!asset) return { matched: false };
  // Lottie (.tgs) and video (.webm) stickers are not raster thumbnails — skip ?size=m <img> preview downloads!
  if (/(?:^|&)size=/.test(qs) && (asset.isLottie || asset.isVideo)) {
    return { matched: true, resolvedUrl: undefined };
  }
  // Zero-copy direct asset URL for bundled local fallback files; remote API URLs go through downloadMedia for auth/cache
  if (asset.url.startsWith('./')) {
    const absUrl = typeof window !== 'undefined'
      ? new URL(asset.url, window.location.href).href
      : asset.url;
    return { matched: true, resolvedUrl: absUrl };
  }
  return { matched: false };
}

export function fetch<T extends ApiMediaFormat>(
  url: string,
  mediaFormat: T,
  onProgress?: ApiOnProgress,
  callbackUniqueId?: string,
): Promise<ApiPreparedMedia> {
  if (mediaFormat === ApiMediaFormat.Progressive) {
    // v3.2.0: Direct HTTP 206 Partial Content Range streaming (0 JS RAM buffering, works on HTTP & HTTPS!)
    const directUrl = resolveDirectStreamUrl(url);
    if (directUrl) {
      setMemoryCacheEntry(url, directUrl);
      return Promise.resolve(directUrl);
    }
    return (
      IS_PROGRESSIVE_SUPPORTED
        ? Promise.resolve(getProgressiveUrl(url))
        : fetch(url, ApiMediaFormat.BlobUrl, onProgress, callbackUniqueId)
    );
  }

  if (mediaFormat === ApiMediaFormat.DownloadUrl) {
    const directUrl = resolveDirectStreamUrl(url);
    if (directUrl) {
      setMemoryCacheEntry(url, directUrl);
      return Promise.resolve(directUrl);
    }
    return (
      IS_PROGRESSIVE_SUPPORTED
        ? Promise.resolve(getDownloadUrl(url))
        : fetch(url, ApiMediaFormat.BlobUrl, onProgress, callbackUniqueId)
    );
  }

  // Fetching again would replace the cached blob URL, which stays in use, without revoking it
  const cached = getMemoryCacheEntry(url);
  if (cached !== undefined) {
    const isDirectHttpForBlobRequest = mediaFormat === ApiMediaFormat.BlobUrl
      && typeof cached === 'string'
      && /^https?:\/\//i.test(cached);
    if (!isDirectHttpForBlobRequest) {
      return Promise.resolve(cached);
    }
  }

  // v3.4.1: Zero-copy direct asset URL for built-in .tgs animated stickers (0ms, no double-fetch!)
  const builtinSticker = resolveBuiltinStickerAsset(url);
  if (builtinSticker.matched) {
    if (builtinSticker.resolvedUrl) {
      setMemoryCacheEntry(url, builtinSticker.resolvedUrl);
    }
    return Promise.resolve(builtinSticker.resolvedUrl as ApiPreparedMedia);
  }

  if (!fetchPromises.has(url)) {
    const generation = memoryCacheGeneration;
    const promise = fetchFromCacheOrRemote(url, mediaFormat, generation)
      .catch((err) => {
        if (DEBUG) {
          // eslint-disable-next-line no-console
          console.warn(err);
        }

        return undefined;
      })
      .finally(() => {
        if (fetchPromises.get(url) !== promise) return;
        fetchPromises.delete(url);
        progressCallbacks.delete(url);
        cancellableCallbacks.delete(url);
      });

    fetchPromises.set(url, promise);
  }

  if (onProgress && callbackUniqueId) {
    let activeCallbacks = progressCallbacks.get(url);
    if (!activeCallbacks) {
      activeCallbacks = new Map<string, ApiOnProgress>();
      progressCallbacks.set(url, activeCallbacks);
    }
    activeCallbacks.set(callbackUniqueId, onProgress);
  }

  return fetchPromises.get(url) as Promise<ApiPreparedMedia>;
}

export function getFromMemory(url: string) {
  return getMemoryCacheEntry(url) as ApiPreparedMedia;
}

function extractCanonicalMediaPath(rawUrl: string): string {
  try {
    const parsed = new URL(rawUrl, typeof window !== 'undefined' ? window.location.origin : 'https://localhost');
    return parsed.pathname.replace(/\/+$/, '');
  } catch {
    return rawUrl.split('?')[0].replace(/\/+$/, '');
  }
}

export function findMediaHashByUrl(targetUrl?: string): string | undefined {
  const cleanTarget = String(targetUrl || '').trim();
  if (!cleanTarget || !/^https?:\/\//i.test(cleanTarget)) return undefined;

  for (const [key, val] of memoryCache.entries()) {
    if (val === cleanTarget && !/(?:^|[?&])size=/.test(key)) {
      return key;
    }
  }
  for (const [key, val] of directStreamUrlRegistry.entries()) {
    if (val === cleanTarget) return key;
  }

  const targetPath = extractCanonicalMediaPath(cleanTarget);
  if (!targetPath) return undefined;

  for (const [key, val] of directStreamUrlRegistry.entries()) {
    if (extractCanonicalMediaPath(val) === targetPath) return key;
  }
  let thumbFallbackKey: string | undefined;
  for (const [key, entry] of mediaUrlRegistry.entries()) {
    const matches = entry.url === cleanTarget
      || entry.fallbackUrl === cleanTarget
      || extractCanonicalMediaPath(entry.url) === targetPath
      || (entry.fallbackUrl ? extractCanonicalMediaPath(entry.fallbackUrl) === targetPath : false);
    if (!matches) continue;
    if (!/(?:^|[?&])size=/.test(key)) return key;
    if (!thumbFallbackKey) thumbFallbackKey = key;
  }
  return thumbFallbackKey;
}

export function seedMemoryBlob(url: string, blob: Blob): string {
  if (!blob || blob.size === 0 || isDirtyHtmlMime(blob.type)) {
    return '';
  }

  // Safari self-sent voice notes: do NOT expose unplayable raw audio/ogg blob URL synchronously;
  // register oggToWav() conversion promise into fetchPromises so useMedia() awaits WAV and triggers re-render.
  if (!IS_OPUS_SUPPORTED && isOggAudioMime(blob.type)) {
    const generation = memoryCacheGeneration;
    const promise: Promise<ApiPreparedMedia | undefined> = oggToWav(blob)
      .then((wavBlob) => {
        if (generation !== memoryCacheGeneration) return undefined;
        const wavUrl = URL.createObjectURL(wavBlob);
        setMemoryCacheEntry(url, wavUrl);
        return wavUrl;
      })
      .catch(() => {
        if (generation !== memoryCacheGeneration) return undefined;
        const fallbackUrl = URL.createObjectURL(blob);
        setMemoryCacheEntry(url, fallbackUrl);
        return fallbackUrl;
      })
      .finally(() => {
        if (fetchPromises.get(url) !== promise) return;
        fetchPromises.delete(url);
        progressCallbacks.delete(url);
        cancellableCallbacks.delete(url);
      });

    fetchPromises.set(url, promise);
    return '';
  }

  const blobUrl = URL.createObjectURL(blob);
  setMemoryCacheEntry(url, blobUrl);
  return blobUrl;
}

// For media that nothing shows, such as a saved download
export function release(url: string) {
  const media = memoryCache.get(url);
  memoryCache.delete(url);

  if (typeof media === 'string' && media.startsWith('blob:')) {
    setTimeout(() => URL.revokeObjectURL(media), RELEASE_REVOKE_DELAY);
  }
}

export function clearMemoryCache() {
  memoryCacheGeneration += 1;
  cancellableCallbacks.forEach(cancelApiProgress);
  memoryCache.forEach((media) => {
    if (typeof media === 'string' && media.startsWith('blob:')) URL.revokeObjectURL(media);
  });
  memoryCache.clear();
  fetchPromises.clear();
  progressCallbacks.clear();
  cancellableCallbacks.clear();
}

export function clearAllMediaCaches() {
  clearMemoryCache();
  cacheApi.purgeClearableCache();
}

export function cancelProgress(progressCallback: ApiOnProgress) {
  progressCallbacks.forEach((map, url) => {
    map.forEach((callback) => {
      if (callback === progressCallback) {
        const parentCallback = cancellableCallbacks.get(url);
        if (!parentCallback) return;

        cancelApiProgress(parentCallback);
        cancellableCallbacks.delete(url);
        progressCallbacks.delete(url);
        return;
      }
    });
  });
}

export function removeCallback(url: string, callbackUniqueId: string) {
  const callbacks = progressCallbacks.get(url);
  if (!callbacks) return;
  callbacks.delete(callbackUniqueId);
}

export function getProgressiveUrl(url: string) {
  const directUrl = resolveDirectStreamUrl(url);
  if (directUrl) {
    return directUrl;
  }
  const base = new URL(`${PROGRESSIVE_URL_PREFIX}${url}`, window.location.href);
  if (ACCOUNT_SLOT) base.searchParams.set('account', ACCOUNT_SLOT.toString());
  return base.href;
}

function getDownloadUrl(url: string) {
  const base = new URL(`${DOWNLOAD_URL_PREFIX}${url}`, window.location.href);
  if (ACCOUNT_SLOT) base.searchParams.set('account', ACCOUNT_SLOT.toString());
  return base.href;
}

// The service worker serves only download URLs it signed, so other sites cannot trigger downloads
export function signDownloadUrl(url: string) {
  const { controller } = navigator.serviceWorker;
  if (!controller) return Promise.resolve(url);

  const { port1, port2 } = new MessageChannel();
  return new Promise<string | undefined>((resolve) => {
    port1.onmessage = (e) => {
      port1.close();
      resolve(e.data);
    };
    controller.postMessage({ type: 'signDownload', url }, [port2]);
  });
}

async function fetchFromCacheOrRemote(
  url: string,
  mediaFormat: ApiMediaFormat,
  generation: number,
  retryNumber = 0,
): Promise<string> {
  ensureCurrentMemoryCacheGeneration(generation);

  if (!MEDIA_CACHE_DISABLED && isLocalCacheEnabled()) {
    const cacheName = url.startsWith('avatar') ? MEDIA_CACHE_NAME_AVATARS : MEDIA_CACHE_NAME;
    const cached = await cacheApi.fetch(cacheName, url, asCacheApiType[mediaFormat]!);

    if (cached) {
      let media = cached;

      if (cached instanceof Blob && isDirtyHtmlMime(cached.type)) {
        await cacheApi.remove(cacheName, url);
      } else {
        if (cached instanceof Blob && isOggAudioMime(cached.type) && !IS_OPUS_SUPPORTED) {
          try {
            media = await oggToWav(media);
          } catch {
            // Fall through with original blob if transcode fails
          }
        }

        const prepared = prepareMedia(media);

        ensureCurrentMemoryCacheGeneration(generation, prepared);
        setMemoryCacheEntry(url, prepared);

        return prepared;
      }
    }
  }

  const onProgress = makeOnProgress(url, generation);
  cancellableCallbacks.set(url, onProgress);

  const remote = await callApi('downloadMedia', { url, mediaFormat }, onProgress);
  ensureCurrentMemoryCacheGeneration(generation);
  if (!remote) {
    if (retryNumber >= MAX_MEDIA_RETRIES) {
      throw new Error(`Failed to fetch media ${url}`);
    }
    await new Promise((resolve) => {
      setTimeout(resolve, getRetryTimeout(retryNumber));
    });
    // eslint-disable-next-line no-console
    if (DEBUG) console.debug(`Retrying to fetch media ${url}`);
    return fetchFromCacheOrRemote(url, mediaFormat, generation, retryNumber + 1);
  }

  const { mimeType } = remote;
  if (isDirtyHtmlMime(mimeType) || (remote.dataBlob instanceof Blob && isDirtyHtmlMime(remote.dataBlob.type))) {
    throw new Error(`Rejected dirty HTML media response for ${url}`);
  }

  if (
    !MEDIA_CACHE_DISABLED
    && isLocalCacheEnabled()
    && remote.dataBlob instanceof Blob
    && remote.dataBlob.size > 0
    && remote.dataBlob.size <= MEDIA_CACHE_MAX_BYTES
    && asCacheApiType[mediaFormat] === cacheApi.Type.Blob
  ) {
    const cacheName = url.startsWith('avatar') ? MEDIA_CACHE_NAME_AVATARS : MEDIA_CACHE_NAME;
    void cacheApi.save(cacheName, url, remote.dataBlob);
  }

  let prepared = prepareMedia(remote.dataBlob);

  const effectiveMime = mimeType || (remote.dataBlob instanceof Blob ? remote.dataBlob.type : '');
  if (isOggAudioMime(effectiveMime) && !IS_OPUS_SUPPORTED) {
    try {
      const blob = remote.dataBlob instanceof Blob ? remote.dataBlob : await fetchBlob(prepared);
      const media = await oggToWav(blob);
      if (typeof prepared === 'string' && prepared.startsWith('blob:')) {
        URL.revokeObjectURL(prepared);
      }
      prepared = prepareMedia(media);
    } catch {
      // Fall back to original blob URL if transcode fails
    }
  }

  ensureCurrentMemoryCacheGeneration(generation, prepared);
  setMemoryCacheEntry(url, prepared);

  return prepared;
}

export async function unload(url: string) {
  const existing = memoryCache.get(url);
  memoryCache.delete(url);
  if (typeof existing === 'string' && existing.startsWith('blob:')) {
    setTimeout(() => URL.revokeObjectURL(existing), RELEASE_REVOKE_DELAY);
  }
  if (!MEDIA_CACHE_DISABLED) {
    const cacheName = url.startsWith('avatar') ? MEDIA_CACHE_NAME_AVATARS : MEDIA_CACHE_NAME;
    await cacheApi.remove(cacheName, url);
  }
}

function makeOnProgress(url: string, generation: number) {
  const onProgress: ApiOnProgress = (progress: number) => {
    if (generation !== memoryCacheGeneration) {
      onProgress.isCanceled = true;
      onProgress.abortController?.abort();
      return;
    }

    progressCallbacks.get(url)?.forEach((callback) => {
      callback(progress);
      if (callback.isCanceled) {
        onProgress.isCanceled = true;
        onProgress.abortController?.abort();
        memoryCache.delete(url);
      }
    });
  };

  return onProgress;
}

function ensureCurrentMemoryCacheGeneration(generation: number, prepared?: ApiPreparedMedia) {
  if (generation === memoryCacheGeneration) return;

  if (typeof prepared === 'string' && prepared.startsWith('blob:')) URL.revokeObjectURL(prepared);
  throw new Error('MEDIA_REQUEST_CANCELED');
}

function prepareMedia(mediaData: Exclude<ApiParsedMedia, ArrayBuffer>): ApiPreparedMedia {
  if (mediaData instanceof Blob) {
    return URL.createObjectURL(mediaData);
  }

  return mediaData;
}

if (IS_PROGRESSIVE_SUPPORTED) {
  navigator.serviceWorker.addEventListener('message', async (e) => {
    const { type, messageId, params } = e.data as {
      type: string;
      messageId: string;
      params: { url: string; start: number; end: number };
    };

    if (type !== 'requestPart') {
      return;
    }

    async function downloadWithRetry(retryNumber = 0) {
      const result = await callApi('downloadMedia', { mediaFormat: ApiMediaFormat.Progressive, ...params });
      if (!result) {
        if (retryNumber >= MAX_MEDIA_RETRIES) {
          if (DEBUG) {
            // eslint-disable-next-line no-console
            console.warn(`Failed to download media part after ${MAX_MEDIA_RETRIES} retries:`, params.url);
          }
          return undefined;
        }
        await new Promise((resolve) => {
          setTimeout(resolve, getRetryTimeout(retryNumber));
        });
        if (DEBUG) {
          // eslint-disable-next-line no-console
          console.debug(`Retrying to download media part ${params.url}, attempt ${retryNumber + 1}`);
        }
        return downloadWithRetry(retryNumber + 1);
      }
      return result;
    }

    let result;
    try {
      result = await downloadWithRetry();
    } catch {
      result = undefined;
    }
    if (!result) {
      navigator.serviceWorker.controller?.postMessage({
        type: 'partResponse',
        messageId,
        result: undefined,
      });
      return;
    }

    const { arrayBuffer, mimeType, fullSize } = result;

    navigator.serviceWorker.controller?.postMessage({
      type: 'partResponse',
      messageId,
      result: {
        arrayBuffer,
        mimeType,
        fullSize,
      },
    }, [arrayBuffer!]);
  });
}

function getRetryTimeout(retryNumber: number) {
  // 250ms, 500ms, 1s, 2s, 4s
  return 250 * 2 ** retryNumber;
}
