// FaDianBao Anti-DDoS & Multi-Endpoint Router for Commercial Web & Desktop Client

declare const __FDB_DEFAULT_SERVER_URL__: string | undefined;

const STORAGE_SERVER_KEY = 'fdb_server_url';
const STORAGE_BEACONS_KEY = 'fdb_route_beacons';
const BUILD_DEFAULT_SERVER = (
  typeof __FDB_DEFAULT_SERVER_URL__ === 'string' ? __FDB_DEFAULT_SERVER_URL__ : ''
).trim();
const DEFAULT_LOCAL_SERVER = 'http://127.0.0.1:8080';

export interface RouteHealthResult {
  url: string;
  ok: boolean;
  latencyMs: number;
  version?: string;
  wsMode?: string;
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

function normalizeBaseUrl(raw: string): string {
  const trimmed = raw.trim().replace(/\/+$/, '');
  if (!trimmed) return '';
  if (/^https?:\/\//i.test(trimmed)) return trimmed;
  if (/^(localhost|127\.0\.0\.1|10\.|192\.168\.|172\.)/.test(trimmed)) {
    return `http://${trimmed}`;
  }
  return `https://${trimmed}`;
}

export function bootstrapServerFromQuery(): string | undefined {
  if (typeof window === 'undefined') return undefined;
  try {
    const params = new URLSearchParams(window.location.search);
    const serverParam = params.get('server') || params.get('api');
    if (serverParam) {
      const normalized = normalizeBaseUrl(serverParam);
      if (normalized) {
        localStorage.setItem(STORAGE_SERVER_KEY, normalized);
        return normalized;
      }
    }
  } catch {
    // ignore
  }
  return undefined;
}

function isTauriRuntime(): boolean {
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

export function getServerBaseUrl(): string {
  const fromQuery = bootstrapServerFromQuery();
  if (fromQuery) return fromQuery;

  try {
    const saved = localStorage.getItem(STORAGE_SERVER_KEY);
    if (saved) return normalizeBaseUrl(saved);
  } catch {
    // ignore
  }

  if (typeof window !== 'undefined' && !isTauriRuntime()) {
    const { origin, protocol, hostname } = window.location;
    // Hosted directly by our production Go backend (same-origin zero-config login!)
    if (
      (protocol === 'http:' || protocol === 'https:')
      && !hostname.endsWith('.github.io')
    ) {
      return origin;
    }
  }

  if (BUILD_DEFAULT_SERVER) {
    return normalizeBaseUrl(BUILD_DEFAULT_SERVER);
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
  // Extract /api/v1/media/<id> so moving across hosts/relays never breaks media links
  const match = fileIdOrUrl.match(/(\/api\/v1\/media\/[A-Za-z0-9_-]+)/);
  if (match) {
    return `${normalizeBaseUrl(baseUrl)}${match[1]}`;
  }
  if (/^https?:\/\//i.test(fileIdOrUrl)) {
    return fileIdOrUrl;
  }
  return `${normalizeBaseUrl(baseUrl)}/api/v1/media/${encodeURIComponent(fileIdOrUrl)}`;
}

export async function probeServerHealth(url: string, timeoutMs = 4500): Promise<RouteHealthResult> {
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
      return { url: normalized, ok: false, latencyMs, error: `HTTP ${res.status}` };
    }
    const data = await res.json().catch(() => ({}));
    return {
      url: normalized,
      ok: true,
      latencyMs,
      version: data.version || data.app_version,
      wsMode: data.ws_mode || 'native',
    };
  } catch (err: any) {
    return {
      url: normalized,
      ok: false,
      latencyMs: Math.round(performance.now() - start),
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

// Anti-DDoS Multi-Beacon Failover Discovery: fetches signed route manifest and picks fastest healthy origin
export async function discoverHealthyEndpoint(beacons: string[] = getSavedBeacons()): Promise<RouteHealthResult | undefined> {
  const candidates = new Set<string>();
  const current = getServerBaseUrl();
  if (current) candidates.add(current);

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

  const probes = await Promise.all(Array.from(candidates).map((ep) => probeServerHealth(ep, 4000)));
  const healthy = probes.filter((p) => p.ok).sort((a, b) => a.latencyMs - b.latencyMs);
  if (healthy.length > 0) {
    setServerBaseUrl(healthy[0].url);
    return healthy[0];
  }
  return probes[0];
}
