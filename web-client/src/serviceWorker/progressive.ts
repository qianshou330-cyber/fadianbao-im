import {
  DEBUG,
  MEDIA_CACHE_MAX_BYTES,
  MEDIA_PROGRESSIVE_CACHE_DISABLED,
  MEDIA_PROGRESSIVE_CACHE_NAME,
} from '../config';
import { getAccountSlot } from '../util/accountSlot';
import generateUniqueId from '../util/generateUniqueId';
import { loadPasscodeMeta, requestPasscodeStateLock } from '../util/passcode/meta';
import { pause } from '../util/schedulers';

declare const self: ServiceWorkerGlobalScope;

export type PartInfo = {
  type: 'PartInfo';
  arrayBuffer: ArrayBuffer;
  mimeType: 'string';
  fullSize: number;
};

type RequestStates = {
  resolve: (response: PartInfo) => void;
  reject: () => void;
};

const MB = 1024 * 1024;
const DEFAULT_PART_SIZE = 0.5 * MB;
const MAX_END_TO_CACHE = 2 * MB - 1; // We only cache the first 2 MB of each file
const PART_TIMEOUT = 60000;
const CLIENT_CHECK_INTERVAL = 3000;

export const FDB_SW_POLICY_CACHE = 'fdb-sw-policy';
export const FDB_SW_POLICY_URL = '/__fdb_media_cache_disabled';

const requestStates = new Map<string, RequestStates>();
let swMediaCacheDisabled: boolean | undefined;
let swPolicyEpoch = 0;

function getSwCacheStorage(): CacheStorage | undefined {
  if (typeof self !== 'undefined' && self.caches) return self.caches;
  if (typeof caches !== 'undefined') return caches;
  return undefined;
}

export function isProgressiveMediaCacheDisabled(): boolean {
  return Boolean(swMediaCacheDisabled);
}

export function resetProgressiveMediaCachePolicyForTest(): void {
  swMediaCacheDisabled = undefined;
  swPolicyEpoch += 1;
}

async function persistSwMediaCacheDisabled(disabled: boolean): Promise<void> {
  const cacheStorage = getSwCacheStorage();
  if (!cacheStorage || typeof cacheStorage.open !== 'function') return;
  try {
    const cache = await cacheStorage.open(FDB_SW_POLICY_CACHE);
    if (!cache) return;
    if (disabled) {
      await cache.put(
        FDB_SW_POLICY_URL,
        new Response('1', { headers: { 'Content-Type': 'text/plain' } }),
      );
    } else {
      await cache.delete(FDB_SW_POLICY_URL);
    }
  } catch {
    // ignore CacheStorage policy errors
  }
}

export async function loadProgressiveMediaCacheDisabled(): Promise<boolean> {
  if (swMediaCacheDisabled !== undefined) {
    return swMediaCacheDisabled;
  }
  const epochAtStart = swPolicyEpoch;
  const cacheStorage = getSwCacheStorage();
  if (!cacheStorage || typeof cacheStorage.open !== 'function') {
    return false;
  }
  try {
    const cache = await cacheStorage.open(FDB_SW_POLICY_CACHE);
    const matched = cache ? await cache.match(FDB_SW_POLICY_URL) : undefined;
    const disabled = Boolean(matched);
    if (swPolicyEpoch === epochAtStart && swMediaCacheDisabled === undefined) {
      swMediaCacheDisabled = disabled;
    }
    return swMediaCacheDisabled ?? disabled;
  } catch {
    // Fail closed if policy bucket cannot be read
    return true;
  }
}

export async function clearProgressiveMediaCaches(): Promise<void> {
  const cacheStorage = getSwCacheStorage();
  if (!cacheStorage || typeof cacheStorage.keys !== 'function') return;
  try {
    const names = await cacheStorage.keys();
    const targets = names.filter((name) => (
      name === MEDIA_PROGRESSIVE_CACHE_NAME
      || name.startsWith(`${MEDIA_PROGRESSIVE_CACHE_NAME}_`)
      || name.startsWith('tt-media')
    ));
    await Promise.all(targets.map((name) => cacheStorage.delete(name).catch(() => false)));
  } catch {
    // ignore CacheStorage errors
  }
}

export function handleProgressiveMessage(event: ExtendableMessageEvent) {
  if (event.data?.type !== 'setMediaCacheEnabled') return;
  const enabled = Boolean(event.data.enabled);
  swPolicyEpoch += 1;
  swMediaCacheDisabled = !enabled;
  const tasks: Promise<unknown>[] = [persistSwMediaCacheDisabled(!enabled)];
  if (!enabled) {
    tasks.push(clearProgressiveMediaCaches());
  }
  if (typeof event.waitUntil === 'function') {
    event.waitUntil(Promise.all(tasks));
  }
}

export async function respondForProgressive(e: FetchEvent) {
  const { url } = e.request;
  const accountSlot = getAccountSlot(url);
  const range = e.request.headers.get('range');
  const bytes = /^bytes=(\d+)-(\d+)?$/i.exec(range || '');
  const start = bytes ? Number(bytes[1]) : 0;
  const originalEnd = bytes ? Number(bytes[2]) : DEFAULT_PART_SIZE - 1;

  let end = originalEnd;
  if (!end || (end - start + 1) > DEFAULT_PART_SIZE) {
    end = start + DEFAULT_PART_SIZE - 1;
  }

  const parsedUrl = new URL(url);

  // Optimization for Safari
  if (start === 0 && end === 1) {
    const fileSizeParam = parsedUrl.searchParams.get('fileSize');
    const fileSize = fileSizeParam && Number(fileSizeParam);
    const mimeType = parsedUrl.searchParams.get('mimeType');

    if (fileSize && mimeType) {
      return new Response(new Uint8Array(2).buffer, {
        status: 206,
        statusText: 'Partial Content',
        headers: [
          ['Content-Range', `bytes 0-1/${fileSize}`],
          ['Accept-Ranges', 'bytes'],
          ['Content-Length', '2'],
          ['Content-Type', mimeType],
          ...MEDIA_SECURITY_HEADERS,
        ],
      });
    }
  }

  const [hasPasscode, isMediaCacheDisabled] = await Promise.all([
    loadPasscodeMeta().then(Boolean).catch(() => true),
    loadProgressiveMediaCacheDisabled(),
  ]);
  parsedUrl.searchParams.set('start', String(start));
  parsedUrl.searchParams.set('end', String(end));
  const cacheKey = parsedUrl.href;
  const [cachedArrayBuffer, cachedHeaders] = !MEDIA_PROGRESSIVE_CACHE_DISABLED
    && !isMediaCacheDisabled
    && !hasPasscode
    ? await fetchFromCache(accountSlot, cacheKey) : [];

  if (DEBUG) {
    // eslint-disable-next-line no-console
    console.log(
      `FETCH PROGRESSIVE ${cacheKey} (request: ${start}-${originalEnd}) CACHED: ${Boolean(cachedArrayBuffer)}`,
    );
  }

  if (cachedArrayBuffer) {
    return new Response(cachedArrayBuffer, {
      status: 206,
      statusText: 'Partial Content',
      headers: [...(cachedHeaders || []), ...MEDIA_SECURITY_HEADERS],
    });
  }

  let partInfo;
  try {
    partInfo = await requestPart(e, { url, start, end });
  } catch (err) {
    if (DEBUG) {
      // eslint-disable-next-line no-console
      console.error('FETCH PROGRESSIVE', err);
    }
  }

  if (!partInfo) {
    return new Response('', {
      status: 500,
      statusText: 'Failed to fetch progressive part',
    });
  }

  const { arrayBuffer, fullSize, mimeType } = partInfo;
  const normalizedMime = String(mimeType || '').toLowerCase();
  const isDirtyHtml = normalizedMime.includes('text/html') || normalizedMime.includes('application/xhtml+xml');
  if (
    !arrayBuffer
    || arrayBuffer.byteLength <= 0
    || !Number.isFinite(fullSize)
    || fullSize <= 0
    || start >= fullSize
    || isDirtyHtml
  ) {
    return new Response('', {
      status: 502,
      statusText: 'Invalid media payload',
    });
  }

  if (start > 0 && arrayBuffer.byteLength > fullSize - start) {
    return new Response('', {
      status: 502,
      statusText: 'Invalid ranged media payload',
    });
  }

  const partSize = Math.min(end - start + 1, arrayBuffer.byteLength, fullSize - start);
  if (partSize <= 0) {
    return new Response('', {
      status: 416,
      statusText: 'Range Not Satisfiable',
    });
  }
  end = start + partSize - 1;
  const arrayBufferPart = arrayBuffer.slice(0, partSize);
  const headers: [string, string][] = [
    ['Content-Range', `bytes ${start}-${end}/${fullSize}`],
    ['Accept-Ranges', 'bytes'],
    ['Content-Length', String(partSize)],
    ['Content-Type', mimeType || 'application/octet-stream'],
  ];

  if (
    !MEDIA_PROGRESSIVE_CACHE_DISABLED
    && !isMediaCacheDisabled
    && !swMediaCacheDisabled
    && !hasPasscode
    && partSize <= MEDIA_CACHE_MAX_BYTES
    && end < MAX_END_TO_CACHE
  ) {
    await requestPasscodeStateLock(async () => {
      if (await loadProgressiveMediaCacheDisabled() || await loadPasscodeMeta()) return;
      await saveToCache(accountSlot, cacheKey, arrayBufferPart, headers);
    });
  }

  return new Response(arrayBufferPart, {
    status: 206,
    statusText: 'Partial Content',
    headers: [...headers, ...MEDIA_SECURITY_HEADERS],
  });
}

// We can not cache 206 responses: https://github.com/GoogleChrome/workbox/issues/1644#issuecomment-638741359
async function fetchFromCache(
  accountSlot: number | undefined,
  cacheKey: string,
): Promise<[ArrayBuffer, [string, string][]] | []> {
  const cacheName = !accountSlot ? MEDIA_PROGRESSIVE_CACHE_NAME : `${MEDIA_PROGRESSIVE_CACHE_NAME}_${accountSlot}`;
  const cache = await self.caches.open(cacheName);

  const [bufRes, hdrRes] = await Promise.all([
    cache.match(`${cacheKey}&type=arrayBuffer`),
    cache.match(`${cacheKey}&type=headers`),
  ]);
  if (!bufRes || !hdrRes) return [];
  const [buf, hdrs] = await Promise.all([
    bufRes.arrayBuffer().catch(() => undefined),
    hdrRes.json().catch(() => undefined),
  ]);
  if (!buf || buf.byteLength <= 0 || !Array.isArray(hdrs)) {
    return [];
  }
  const ctEntry = hdrs.find((pair: any) => Array.isArray(pair) && String(pair[0]).toLowerCase() === 'content-type');
  const ctVal = String(ctEntry?.[1] || '').toLowerCase();
  if (ctVal.includes('text/html') || ctVal.includes('application/xhtml+xml')) {
    void cache.delete(`${cacheKey}&type=arrayBuffer`);
    void cache.delete(`${cacheKey}&type=headers`);
    return [];
  }
  return [buf, hdrs as [string, string][]];
}

async function saveToCache(
  accountSlot: number | undefined, cacheKey: string, arrayBuffer: ArrayBuffer, headers: HeadersInit,
) {
  if (!arrayBuffer || arrayBuffer.byteLength <= 0) return;
  const cacheName = !accountSlot ? MEDIA_PROGRESSIVE_CACHE_NAME : `${MEDIA_PROGRESSIVE_CACHE_NAME}_${accountSlot}`;
  const cache = await self.caches.open(cacheName);
  const nowStr = Date.now().toString();
  const bufHeaders = new Headers({ 'X-Last-Access': nowStr });
  const metaHeaders = new Headers({
    'Content-Type': 'application/json',
    'X-Last-Access': nowStr,
  });

  await Promise.all([
    cache.put(new Request(`${cacheKey}&type=arrayBuffer`), new Response(arrayBuffer, { headers: bufHeaders })),
    cache.put(new Request(`${cacheKey}&type=headers`), new Response(JSON.stringify(headers), { headers: metaHeaders })),
  ]);
}

// Media bytes are sender-controlled, so they must never run as a page or a script on this origin
export const MEDIA_SECURITY_HEADERS: [string, string][] = [
  ['Content-Security-Policy', 'sandbox'],
  ['X-Content-Type-Options', 'nosniff'],
];

export async function requestPart(
  e: FetchEvent,
  params: { url: string; start: number; end: number },
): Promise<PartInfo | undefined> {
  const isDownload = params.url.includes('/download/');
  const client = await (isDownload ? getClientForRequest(params.url) : self.clients.get(e.clientId));
  if (!client) {
    return undefined;
  }

  const messageId = generateUniqueId();
  const requestState = {} as RequestStates;

  let isResolved = false;
  const promise = Promise.race([
    pause(PART_TIMEOUT).then(() => (isResolved ? undefined : Promise.reject(new Error('ERROR_PART_TIMEOUT')))),
    new Promise<PartInfo>((resolve, reject) => {
      Object.assign(requestState, { resolve, reject });
    }),
    // A closed tab never answers, so fail early and let the caller retry with another one
    (async () => {
      while (!isResolved) {
        await pause(CLIENT_CHECK_INTERVAL);
        if (!isResolved && !await self.clients.get(client.id)) throw new Error('ERROR_PART_CLIENT_GONE');
      }
      return undefined;
    })(),
  ]);

  requestStates.set(messageId, requestState);
  promise
    .catch(() => undefined)
    .finally(() => {
      requestStates.delete(messageId);
      isResolved = true;
    });

  client.postMessage({
    type: 'requestPart',
    messageId,
    params,
  });

  return promise;
}

async function getClientForRequest(url: string) {
  const urlAccountSlot = getAccountSlot(url);
  const clients = await self.clients.matchAll();
  return clients.find((c) => (
    c.type === 'window' && c.frameType === 'top-level' && getAccountSlot(c.url) === urlAccountSlot
  ));
}

self.addEventListener('message', (e) => {
  const { type, messageId, result } = e.data as {
    type: string;
    messageId: string;
    result: PartInfo;
  };

  if (type === 'partResponse') {
    const requestState = requestStates.get(messageId);
    if (requestState) {
      requestState.resolve(result);
    }
  }
});
