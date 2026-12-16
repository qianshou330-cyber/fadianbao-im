import { ASSET_CACHE_NAME } from '../config';
import { pause } from '../util/schedulers';

declare const self: ServiceWorkerGlobalScope;

// An attempt to fix freezing UI on iOS
const TIMEOUT = 3000;
const CACHE_UPDATE_TIMEOUT = 30000;

export async function respondWithCacheNetworkFirst(e: FetchEvent) {
  const abortController = new AbortController();
  const cachePromise = self.caches.open(ASSET_CACHE_NAME);
  const remotePromise = fetchAsset(e.request, abortController.signal);

  e.waitUntil(cacheAssetResponse(e.request, cachePromise, remotePromise, abortController));

  const remote = await resolveWithTimeout(remotePromise, TIMEOUT);
  if (remote && isValidAssetResponse(e.request, remote.response)) {
    return remote.response;
  }

  const cached = await resolveCachedResponse(e.request, cachePromise);
  if (cached) {
    abortController.abort();
    return cached;
  }

  return remote ? remote.response : (await remotePromise).response;
}

export function respondWithCache(e: FetchEvent) {
  const abortController = new AbortController();
  const cachePromise = self.caches.open(ASSET_CACHE_NAME);
  const responsePromise = resolveCacheFirst(e.request, cachePromise, abortController.signal);

  e.waitUntil(cacheAssetResponse(e.request, cachePromise, responsePromise, abortController));

  return responsePromise.then(({ response }) => response);
}

export function clearAssetCache() {
  return self.caches.delete(ASSET_CACHE_NAME);
}

interface AssetResponse {
  response: Response;
  responseToCache?: Response;
  shouldDeleteStaleCache?: boolean;
}

const EXTENSION_MIME_VALIDATORS: Record<string, (mime: string) => boolean> = {
  js: (m) => m.includes('javascript') || m.includes('ecmascript'),
  mjs: (m) => m.includes('javascript') || m.includes('ecmascript'),
  cjs: (m) => m.includes('javascript') || m.includes('ecmascript'),
  css: (m) => m === 'text/css',
  wasm: (m) => m === 'application/wasm' || m === 'application/octet-stream',
  json: (m) => m.includes('json'),
  svg: (m) => m === 'image/svg+xml',
  png: (m) => m.startsWith('image/'),
  jpg: (m) => m.startsWith('image/'),
  jpeg: (m) => m.startsWith('image/'),
  webp: (m) => m.startsWith('image/'),
  avif: (m) => m.startsWith('image/'),
  gif: (m) => m.startsWith('image/'),
  ico: (m) => m.startsWith('image/'),
  woff: (m) => m.startsWith('font/') || m.includes('font') || m === 'application/octet-stream',
  woff2: (m) => m.startsWith('font/') || m.includes('font') || m === 'application/octet-stream',
  ttf: (m) => m.startsWith('font/') || m.includes('font') || m === 'application/octet-stream',
  otf: (m) => m.startsWith('font/') || m.includes('font') || m === 'application/octet-stream',
  eot: (m) => m.startsWith('font/') || m.includes('font') || m === 'application/octet-stream',
  tgs: (m) => !m || (
    m !== 'text/html'
    && m !== 'application/xhtml+xml'
    && !m.startsWith('text/')
  ),
  bin: (m) => !m || (
    m !== 'text/html'
    && m !== 'application/xhtml+xml'
    && !m.startsWith('text/')
  ),
};

function isValidAssetResponse(request: Request, response: Response): boolean {
  if (!response.ok) return false;

  let pathname: string;
  try {
    pathname = new URL(request.url).pathname.toLowerCase();
  } catch {
    return false;
  }

  const contentType = (response.headers.get('Content-Type') || '').split(';')[0].trim().toLowerCase();
  const isHtmlRequest = request.mode === 'navigate'
    || request.destination === 'document'
    || pathname.endsWith('.html')
    || pathname.endsWith('.htm')
    || pathname.endsWith('/');

  if (isHtmlRequest) {
    return !contentType || contentType === 'text/html' || contentType === 'application/xhtml+xml';
  }

  // Never cache or serve HTML fallback error pages for non-HTML asset requests
  if (contentType === 'text/html' || contentType === 'application/xhtml+xml') {
    return false;
  }

  const extMatch = pathname.match(/\.([a-z0-9]+)$/);
  if (extMatch) {
    const validator = EXTENSION_MIME_VALIDATORS[extMatch[1]];
    if (validator) {
      return Boolean(validator(contentType));
    }
  }

  return true;
}

async function resolveCacheFirst(
  request: Request,
  cachePromise: Promise<Cache>,
  abortSignal: AbortSignal,
): Promise<AssetResponse> {
  const cached = await resolveCachedResponse(request, cachePromise);
  if (cached) return { response: cached };

  return fetchAsset(request, abortSignal);
}

async function resolveCachedResponse(request: Request, cachePromise: Promise<Cache>) {
  const cached = await resolveWithTimeout(
    cachePromise.then((cache) => cache.match(request)),
    TIMEOUT,
  );

  if (!cached) return undefined;
  if (isValidAssetResponse(request, cached)) return cached;

  const cache = await cachePromise;
  await cache.delete(request);
  return undefined;
}

async function fetchAsset(request: Request, abortSignal: AbortSignal): Promise<AssetResponse> {
  const response = await fetch(request, { signal: abortSignal });
  const isCacheable = isValidAssetResponse(request, response);

  return {
    response,
    responseToCache: isCacheable ? response.clone() : undefined,
    shouldDeleteStaleCache: !isCacheable,
  };
}

async function cacheAssetResponse(
  request: Request,
  cachePromise: Promise<Cache>,
  responsePromise: Promise<AssetResponse>,
  abortController: AbortController,
) {
  const isCompleted = await Promise.race([
    updateAssetCache(request, cachePromise, responsePromise).then(
      () => true,
      () => true,
    ),
    pause(CACHE_UPDATE_TIMEOUT).then(() => false),
  ]);

  if (!isCompleted) abortController.abort();
}

async function updateAssetCache(
  request: Request,
  cachePromise: Promise<Cache>,
  responsePromise: Promise<AssetResponse>,
) {
  const { responseToCache, shouldDeleteStaleCache } = await responsePromise;
  if (!responseToCache) {
    if (shouldDeleteStaleCache) {
      const cache = await cachePromise;
      await cache.delete(request);
    }
    return;
  }

  const cache = await cachePromise;
  await cache.put(request, responseToCache);
}

async function resolveWithTimeout<T>(promise: Promise<T>, timeout: number) {
  let isResolved = false;

  try {
    return await Promise.race([
      pause(timeout).then(() => (isResolved ? undefined : Promise.reject(new Error('TIMEOUT')))),
      promise,
    ]);
  } catch (err) {
    // eslint-disable-next-line no-console
    console.error(err);
    return undefined;
  } finally {
    isResolved = true;
  }
}
