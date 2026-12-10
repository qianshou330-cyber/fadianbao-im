// FaDianBao v3.3.0 Anti-DDoS & Mainland China Multi-Route Auto-Racing Router
// - Automatically heals stale localhost/127.0.0.1 WebView2 caches left behind by older EXE installs
// - Supports multi-endpoint build-time injection (FDB_DEFAULT_SERVER_URLS) + signed route beacons
// - Supports Tauri native Rust HTTP fallback bypassing broken Windows system proxies/PNA

declare const __FDB_DEFAULT_SERVER_URL__: string | undefined;
declare const __FDB_DEFAULT_SERVER_URLS__: string | undefined;

const STORAGE_SERVER_KEY = 'fdb_server_url';
const STORAGE_BUILD_STAMP_KEY = 'fdb_server_build_default';
const STORAGE_BEACONS_KEY = 'fdb_route_beacons';

const BUILD_DEFAULT_SERVER = (
  typeof __FDB_DEFAULT_SERVER_URL__ === 'string' ? __FDB_DEFAULT_SERVER_URL__ : ''
).trim();

const BUILD_EXTRA_SERVERS_RAW = (
  typeof __FDB_DEFAULT_SERVER_URLS__ === 'string' ? __FDB_DEFAULT_SERVER_URLS__ : ''
).trim();

const DEFAULT_LOCAL_SERVER = 'http://127.0.0.1:8080';

export interface RouteHealthResult {
  url: string;
  ok: boolean;
  latencyMs: number;
  version?: string;
  wsMode?: string;
  via?: 'fetch' | 'tauri-native';
  error?: string;
}

export interface SignedRouteManifest {
  version: number;
  cluster_id?: string;
  issued_at?: string;
  expires_at?: string;
  api_endpoints: string[];
  ws_endpoints?: string[];
  signature?: string;
}

export interface NativeHttpResponse {
  status: number;
  body: string;
  content_type?: string;
}

export function normalizeBaseUrl(raw: string): string {
  const trimmed = raw.trim().replace(/\/+$/, '');
  if (!trimmed) return '';
  if (/^https?:\/\//i.test(trimmed)) return trimmed;
  if (/^(localhost|127\.0\.0\.1|10\.|192\.168\.|172\.)/.test(trimmed)) {
    return `http://${trimmed}`;
  }
  return `https://${trimmed}`;
}

export function isLoopbackServerUrl(url: string): boolean {
  const n = normalizeBaseUrl(url).toLowerCase();
  return n.startsWith('http://127.0.0.1') || n.startsWith('http://localhost') || n.startsWith('https://127.0.0.1') || n.startsWith('https://localhost');
}

export function isTauriRuntime(): boolean {
  if (typeof window === 'undefined') return false;
  const { protocol, hostname } = window.location;
  return (
    '__TAURI__' in window
    || '__TAURI_INTERNALS__' in window
    || 'tauri' in window
    || protocol === 'tauri:'
    || hostname === 'tauri.localhost'
    || hostname.endsWith('.tauri.localhost')
  );
}

/**
 * Invokes Tauri v2 Rust `native_http_request` command (bypasses WebView2 CORS/PNA and broken system proxies).
 * Returns undefined if not running inside Tauri or command is unavailable.
 */
export async function invokeTauriNativeHttp(req: {
  url: string;
  method: string;
  headers?: Record<string, string>;
  body?: string;
  timeoutMs?: number;
  bypassProxy?: boolean;
}): Promise<NativeHttpResponse | undefined> {
  if (!isTauriRuntime()) return undefined;
  const tauriInternals = (window as any).__TAURI_INTERNALS__;
  if (tauriInternals && typeof tauriInternals.invoke === 'function') {
    return tauriInternals.invoke('native_http_request', {
      req: {
        url: req.url,
        method: req.method,
        headers: req.headers || {},
        body: req.body,
        timeout_ms: req.timeoutMs || 10000,
        bypass_proxy: req.bypassProxy ?? true,
      },
    }) as Promise<NativeHttpResponse>;
  }
  return undefined;
}

export interface NativeBinaryResult {
  status: number;
  buffer: ArrayBuffer;
  contentType: string;
  contentRange?: string;
  contentLength?: number;
}

export async function invokeTauriNativeBinary(req: {
  url: string;
  method?: string;
  headers?: Record<string, string>;
  timeoutMs?: number;
  bypassProxy?: boolean;
}): Promise<NativeBinaryResult | undefined> {
  if (!isTauriRuntime()) return undefined;
  const tauriInternals = (window as any).__TAURI_INTERNALS__;
  if (!tauriInternals || typeof tauriInternals.invoke !== 'function') return undefined;
  const res = await tauriInternals.invoke('native_http_binary', {
    req: {
      url: req.url,
      method: req.method || 'GET',
      headers: req.headers || {},
      timeout_ms: req.timeoutMs || 30000,
      bypass_proxy: req.bypassProxy ?? true,
    },
  }) as {
    status: number;
    body_b64: string;
    content_type?: string;
    content_range?: string;
    content_length?: number;
  };
  const binStr = atob(res.body_b64 || '');
  const bytes = new Uint8Array(binStr.length);
  for (let i = 0; i < binStr.length; i++) {
    bytes[i] = binStr.charCodeAt(i);
  }
  return {
    status: res.status,
    buffer: bytes.buffer,
    contentType: res.content_type || 'application/octet-stream',
    contentRange: res.content_range,
    contentLength: res.content_length,
  };
}

export function getBuildServerCandidates(): string[] {
  const list: string[] = [];
  const push = (raw: string) => {
    const n = normalizeBaseUrl(raw);
    if (n && !list.includes(n)) list.push(n);
  };
  if (BUILD_EXTRA_SERVERS_RAW) {
    BUILD_EXTRA_SERVERS_RAW.split(/[\s,;]+/).forEach(push);
  }
  if (BUILD_DEFAULT_SERVER) {
    push(BUILD_DEFAULT_SERVER);
  }
  return list;
}

const STORAGE_TOKEN_KEY = 'fdb_jwt_token';
const STORAGE_SESSION_ID_KEY = 'fdb_session_id';

function hasExistingAuthSession(): boolean {
  if (typeof window === 'undefined') return false;
  try {
    return Boolean(
      (localStorage.getItem(STORAGE_TOKEN_KEY) || '').trim()
      || (localStorage.getItem(STORAGE_SESSION_ID_KEY) || '').trim(),
    );
  } catch {
    return false;
  }
}

function parseSafeQueryServerUrl(raw: string): string | undefined {
  const trimmed = raw.trim();
  if (!trimmed || !/^https?:\/\//i.test(trimmed)) return undefined;
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return undefined;
    if (!parsed.hostname || parsed.username || parsed.password) return undefined;
    if (parsed.search || parsed.hash) return undefined;
    return `${parsed.origin}${parsed.pathname}`.replace(/\/+$/, '');
  } catch {
    return undefined;
  }
}

export function bootstrapServerFromQuery(): string | undefined {
  if (typeof window === 'undefined') return undefined;
  try {
    const params = new URLSearchParams(window.location.search);
    const serverParam = params.get('server') || params.get('api');
    if (!serverParam) return undefined;

    const validated = parseSafeQueryServerUrl(serverParam);
    if (!validated) return undefined;

    // Security (B-P0-13): Never overwrite localStorage['fdb_server_url'] or redirect requests
    // to a query-injected host while an auth token/session already exists, preventing JWT exfiltration.
    if (hasExistingAuthSession()) {
      const existingSaved = normalizeBaseUrl(localStorage.getItem(STORAGE_SERVER_KEY) || '');
      if (existingSaved && existingSaved.toLowerCase() === validated.toLowerCase()) {
        return existingSaved;
      }
      return undefined;
    }

    localStorage.setItem(STORAGE_SERVER_KEY, validated);
    return validated;
  } catch {
    // ignore
  }
  return undefined;
}

/**
 * Self-heals poisoned `localStorage['fdb_server_url']` from older EXE installs (e.g. v3.0.0 saved
 * `http://127.0.0.1:8080` permanently into WebView2's %LOCALAPPDATA% profile).
 */
function healStaleLocalServerCache() {
  if (typeof window === 'undefined') return;
  try {
    const buildCandidates = getBuildServerCandidates();
    const primaryBuild = buildCandidates[0] || '';
    const saved = localStorage.getItem(STORAGE_SERVER_KEY) || '';
    const prevStamp = localStorage.getItem(STORAGE_BUILD_STAMP_KEY) || '';

    if (primaryBuild && !isLoopbackServerUrl(primaryBuild)) {
      // Case 1: Saved URL is a stale loopback address left over from an unconfigured older build
      if (saved && isLoopbackServerUrl(saved)) {
        localStorage.setItem(STORAGE_SERVER_KEY, primaryBuild);
      }
      // Case 2: Upgrade changed the compiled default production endpoint and user was on the old default
      if (prevStamp && prevStamp !== primaryBuild && saved === prevStamp) {
        localStorage.setItem(STORAGE_SERVER_KEY, primaryBuild);
      }
      if (prevStamp !== primaryBuild) {
        localStorage.setItem(STORAGE_BUILD_STAMP_KEY, primaryBuild);
      }
    }
  } catch {
    // ignore storage errors
  }
}

healStaleLocalServerCache();

export function getServerBaseUrl(): string {
  const fromQuery = bootstrapServerFromQuery();
  if (fromQuery) return fromQuery;

  healStaleLocalServerCache();

  try {
    const saved = localStorage.getItem(STORAGE_SERVER_KEY);
    if (saved) {
      const norm = normalizeBaseUrl(saved);
      const buildCandidates = getBuildServerCandidates();
      // Never get trapped on loopback if we have a real compiled production endpoint
      if (!(isLoopbackServerUrl(norm) && buildCandidates.some((c) => !isLoopbackServerUrl(c)))) {
        return norm;
      }
    }
  } catch {
    // ignore
  }

  if (typeof window !== 'undefined' && !isTauriRuntime()) {
    const { origin, protocol, hostname } = window.location;
    if (
      (protocol === 'http:' || protocol === 'https:')
      && !hostname.endsWith('.github.io')
    ) {
      return origin;
    }
  }

  const buildCandidates = getBuildServerCandidates();
  if (buildCandidates.length > 0) {
    return buildCandidates[0];
  }

  return DEFAULT_LOCAL_SERVER;
}

export function setServerBaseUrl(url: string): string {
  const normalized = normalizeBaseUrl(url);
  try {
    if (normalized) {
      localStorage.setItem(STORAGE_SERVER_KEY, normalized);
    } else {
      localStorage.removeItem(STORAGE_SERVER_KEY);
    }
  } catch {
    // ignore
  }
  return normalized || getServerBaseUrl();
}

export function getWebSocketUrl(token: string, baseUrl = getServerBaseUrl()): string {
  const normalized = normalizeBaseUrl(baseUrl) || DEFAULT_LOCAL_SERVER;
  const wsBase = normalized.replace(/^https:\/\//i, 'wss://').replace(/^http:\/\//i, 'ws://');
  const qs = new URLSearchParams({ token, platform: getPlatformTag() });
  return `${wsBase}/ws?${qs.toString()}`;
}

export function getAdminConsoleUrl(baseUrl = getServerBaseUrl()): string {
  if (typeof window !== 'undefined' && window.location.hostname.endsWith('.github.io')) {
    const base = window.location.href.split('?')[0].split('#')[0].replace(/\/index\.html$/, '');
    const prefix = base.endsWith('/') ? base : `${base}/`;
    const server = getServerBaseUrl();
    return `${prefix}admin/?server=${encodeURIComponent(server)}`;
  }
  return `${normalizeBaseUrl(baseUrl)}/admin/`;
}

export function getPlatformTag(): string {
  if (isTauriRuntime()) {
    return 'windows-desktop';
  }
  return 'web';
}

export function resolveMediaUrl(fileIdOrUrl: string, baseUrl = getServerBaseUrl()): string {
  if (!fileIdOrUrl) return '';
  if (fileIdOrUrl.startsWith('./') || fileIdOrUrl.startsWith('blob:') || fileIdOrUrl.startsWith('data:')) {
    return fileIdOrUrl;
  }
  // Preserve query parameters (?v=m&exp=...&sig=...) for signed media URLs, built-in GIFs & built-in stickers!
  const signedMatch = fileIdOrUrl.match(/(\/api\/v1\/(?:media|gifs\/builtin|stickers\/builtin)\/[^\s]+)/);
  if (signedMatch) {
    return `${normalizeBaseUrl(baseUrl)}${signedMatch[1]}`;
  }
  if (fileIdOrUrl.startsWith('/')) {
    return `${normalizeBaseUrl(baseUrl)}${fileIdOrUrl}`;
  }
  if (/^https?:\/\//i.test(fileIdOrUrl)) {
    return fileIdOrUrl;
  }
  return `${normalizeBaseUrl(baseUrl)}/api/v1/media/${encodeURIComponent(fileIdOrUrl)}`;
}

export async function probeServerHealth(url: string, timeoutMs = 5000): Promise<RouteHealthResult> {
  const normalized = normalizeBaseUrl(url);
  if (!normalized) {
    return { url, ok: false, latencyMs: 0, error: '服务器地址为空' };
  }
  const start = performance.now();
  const controller = new AbortController();
  const timer = window.setTimeout(() => controller.abort(), timeoutMs);
  try {
    const res = await fetch(`${normalized}/api/v1/health`, {
      method: 'GET',
      signal: controller.signal,
      cache: 'no-store',
    });
    const latencyMs = Math.round(performance.now() - start);
    if (!res.ok) {
      return { url: normalized, ok: false, latencyMs, via: 'fetch', error: `HTTP ${res.status}` };
    }
    const data = await res.json().catch(() => ({}));
    return {
      url: normalized,
      ok: true,
      latencyMs,
      via: 'fetch',
      version: data.version || data.app_version,
      wsMode: data.ws_mode || data.engine_mode || 'native',
    };
  } catch (err: any) {
    // Fallback to Tauri Rust direct native HTTP (bypasses faulty Windows proxy / PNA!)
    if (isTauriRuntime()) {
      try {
        const nativeRes = await invokeTauriNativeHttp({
          url: `${normalized}/api/v1/health`,
          method: 'GET',
          timeoutMs,
          bypassProxy: true,
        });
        const latencyMs = Math.round(performance.now() - start);
        if (nativeRes && nativeRes.status >= 200 && nativeRes.status < 300) {
          const data = JSON.parse(nativeRes.body || '{}');
          return {
            url: normalized,
            ok: true,
            latencyMs,
            via: 'tauri-native',
            version: data.version || data.app_version,
            wsMode: data.ws_mode || data.engine_mode || 'native',
          };
        }
      } catch {
        // fall through to fetch error
      }
    }
    return {
      url: normalized,
      ok: false,
      latencyMs: Math.round(performance.now() - start),
      via: 'fetch',
      error: err?.name === 'AbortError' ? '连接超时' : (err?.message || '无法连接服务器'),
    };
  } finally {
    window.clearTimeout(timer);
  }
}

export function getSavedBeacons(): string[] {
  try {
    const raw = localStorage.getItem(STORAGE_BEACONS_KEY);
    if (raw) {
      const parsed = JSON.parse(raw);
      if (Array.isArray(parsed)) return parsed.filter((x) => typeof x === 'string' && x.trim());
    }
  } catch {
    // ignore
  }
  return [];
}

export function saveBeacons(beacons: string[]) {
  try {
    localStorage.setItem(STORAGE_BEACONS_KEY, JSON.stringify(beacons.map((b) => b.trim()).filter(Boolean)));
  } catch {
    // ignore
  }
}

export function getAllCandidateEndpoints(): string[] {
  const candidates = new Set<string>();
  const current = getServerBaseUrl();
  if (current) candidates.add(current);
  getBuildServerCandidates().forEach((c) => candidates.add(c));
  if (typeof window !== 'undefined' && !isTauriRuntime()) {
    const { origin, protocol, hostname } = window.location;
    if ((protocol === 'http:' || protocol === 'https:') && !hostname.endsWith('.github.io')) {
      candidates.add(origin);
    }
  }
  return Array.from(candidates);
}

// Multi-Route Auto-Racing Failover: races all compiled endpoints + beacons and picks lowest-latency healthy origin
export async function discoverHealthyEndpoint(beacons: string[] = getSavedBeacons()): Promise<RouteHealthResult | undefined> {
  const candidates = new Set<string>(getAllCandidateEndpoints());

  await Promise.allSettled(
    beacons.map(async (beacon) => {
      try {
        const res = await fetch(beacon, { cache: 'no-store' });
        if (!res.ok) return;
        const manifest = (await res.json()) as SignedRouteManifest;
        if (Array.isArray(manifest.api_endpoints)) {
          manifest.api_endpoints.forEach((ep) => {
            const norm = normalizeBaseUrl(ep);
            if (norm) candidates.add(norm);
          });
        }
      } catch {
        // ignore unreachable beacon
      }
    }),
  );

  const probes = await Promise.all(Array.from(candidates).map((ep) => probeServerHealth(ep, 4500)));
  const healthy = probes.filter((p) => p.ok).sort((a, b) => a.latencyMs - b.latencyMs);
  if (healthy.length > 0) {
    setServerBaseUrl(healthy[0].url);
    return healthy[0];
  }
  return probes[0];
}
