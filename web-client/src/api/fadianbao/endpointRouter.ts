// FaDianBao v3.3.0 Anti-DDoS & Mainland China Multi-Route Auto-Racing Router
// - Automatically heals stale localhost/127.0.0.1 WebView2 caches left behind by older EXE installs
// - Supports multi-endpoint build-time injection (FDB_DEFAULT_SERVER_URLS) + signed route beacons
// - Supports Tauri native Rust HTTP fallback bypassing broken Windows system proxies/PNA

import { isSessionStoreLocked, readSessionValue } from '../../util/passcode/sessionStore';
import { verifyEd25519PureJs } from './ed25519Verify';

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
  refresh_token?: string;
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
      isSessionStoreLocked()
      || (readSessionValue(STORAGE_TOKEN_KEY) || '').trim()
      || (readSessionValue(STORAGE_SESSION_ID_KEY) || '').trim(),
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

const STORAGE_INSTALL_ID_KEY = 'fdb_install_id';
const STORAGE_MEDIA_CDN_KEY = 'fdb_media_cdn_base_url';
const STORAGE_MEDIA_CDN_URLS_KEY = 'fdb_media_cdn_urls';
const STORAGE_ROUTE_REV_KEY = 'fdb_route_revision';
const STORAGE_DOH_HOSTS_KEY = 'fdb_route_doh_hosts';

const CDN_CB_FAILURE_THRESHOLD = 3;
const CDN_CB_WINDOW_MS = 30_000;
const CDN_CB_COOLDOWN_MS = 60_000;

export const FDB_ROUTE_PUBLIC_KEY_B64 = '3FVtzCDKphxRWY5Z/KaYuhJFmVjUYxxLTbF+c/FWurQ=';
export const FDB_DEFAULT_ROUTE_BEACONS: string[] = [
  'https://dl.aiwl2027.com/downloads/routes.signed.json',
  'https://github.com/qianshou330-cyber/fadianbao-im/releases/latest/download/routes.signed.json',
];
export const FDB_DEFAULT_DOH_TXT_HOSTS: string[] = [
  '_fdb-routes.aiwl2027.com',
];
export const FDB_CHINA_DOH_ENDPOINTS: string[] = [
  'https://223.5.5.5/resolve',
  'https://dns.alidns.com/resolve',
  'https://doh.pub/resolve',
  'https://1.12.12.12/resolve',
];

export interface SignedRouteEndpoint {
  api_url?: string;
  ws_url?: string;
  mtproto_host?: string;
  mtproto_port?: number;
  mtproto_ws_url?: string;
  priority?: number;
  label?: string;
}

export interface SignedRoutePayload {
  revision?: number;
  version?: number;
  cluster_id?: string;
  issued_at?: string | number;
  expires_at?: string | number;
  endpoints?: SignedRouteEndpoint[];
  api_endpoints?: string[];
  ws_endpoints?: string[];
  beacon_urls?: string[];
  doh_txt_hosts?: string[];
  media_cdn_base_url?: string;
  media_cdn_urls?: string[];
}

export interface SignedRouteEnvelope {
  signed?: boolean;
  alg?: string;
  key_id?: string;
  payload_b64?: string;
  signature_b64?: string;
  payload?: SignedRoutePayload;
  // Legacy flat fields
  revision?: number;
  version?: number;
  expires_at?: string | number;
  api_endpoints?: string[];
}

interface CdnHostHealth {
  failures: number[];
  trippedUntil: number;
  lastError?: string;
  lastOkAt?: number;
}

let runtimeMediaCdnBaseUrl = '';
let runtimeMediaCdnUrls: string[] = [];
const cdnHostHealthMap = new Map<string, CdnHostHealth>();

function extractCdnHostKey(urlOrHost: string): string {
  const trimmed = String(urlOrHost || '').trim();
  if (!trimmed) return '';
  try {
    const parsed = new URL(/^https?:\/\//i.test(trimmed) ? trimmed : `https://${trimmed}`);
    return parsed.host.toLowerCase();
  } catch {
    return trimmed.replace(/^https?:\/\//i, '').split('/')[0].toLowerCase();
  }
}

function normalizeCdnUrlList(urls?: string[] | string): string[] {
  const rawList = Array.isArray(urls)
    ? urls
    : (typeof urls === 'string' ? urls.split(/[\r\n,;]+/) : []);
  const out: string[] = [];
  for (const item of rawList) {
    const norm = normalizeBaseUrl(String(item || ''));
    if (norm && !isLoopbackServerUrl(norm) && !out.includes(norm)) {
      out.push(norm);
    }
  }
  return out;
}

export function getOrCreateInstallId(): string {
  if (typeof window === 'undefined') return 'web_ssr';
  try {
    const existing = (localStorage.getItem(STORAGE_INSTALL_ID_KEY) || '').trim();
    if (existing) return existing;
    const prefix = isTauriRuntime() ? 'win' : 'web';
    const rand = typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
      ? crypto.randomUUID().replace(/-/g, '')
      : `${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 12)}`;
    const next = `${prefix}_${rand}`;
    localStorage.setItem(STORAGE_INSTALL_ID_KEY, next);
    return next;
  } catch {
    return `web_${Date.now().toString(36)}`;
  }
}

export function getMediaCdnBaseUrl(): string {
  const list = getMediaCdnUrls();
  if (list.length > 0) return list[0];
  if (runtimeMediaCdnBaseUrl) return runtimeMediaCdnBaseUrl;
  if (typeof window === 'undefined') return '';
  try {
    const saved = normalizeBaseUrl(localStorage.getItem(STORAGE_MEDIA_CDN_KEY) || '');
    if (saved && !isLoopbackServerUrl(saved)) {
      runtimeMediaCdnBaseUrl = saved;
      return saved;
    }
  } catch {
    // ignore
  }
  return '';
}

export function getMediaCdnUrls(): string[] {
  if (runtimeMediaCdnUrls.length > 0) {
    return [...runtimeMediaCdnUrls];
  }
  if (typeof window !== 'undefined') {
    try {
      const raw = localStorage.getItem(STORAGE_MEDIA_CDN_URLS_KEY);
      if (raw) {
        const parsed = JSON.parse(raw);
        const normalized = normalizeCdnUrlList(parsed);
        if (normalized.length > 0) {
          runtimeMediaCdnUrls = normalized;
          runtimeMediaCdnBaseUrl = normalized[0];
          return [...normalized];
        }
      }
      const single = normalizeBaseUrl(localStorage.getItem(STORAGE_MEDIA_CDN_KEY) || '');
      if (single && !isLoopbackServerUrl(single)) {
        runtimeMediaCdnBaseUrl = single;
        runtimeMediaCdnUrls = [single];
        return [single];
      }
    } catch {
      // ignore
    }
  }
  if (runtimeMediaCdnBaseUrl && !isLoopbackServerUrl(runtimeMediaCdnBaseUrl)) {
    return [runtimeMediaCdnBaseUrl];
  }
  return [];
}

export function setMediaCdnUrls(urls?: string[] | string): string[] {
  const normalized = normalizeCdnUrlList(urls);
  runtimeMediaCdnUrls = normalized;
  runtimeMediaCdnBaseUrl = normalized[0] || '';
  if (typeof window !== 'undefined') {
    try {
      if (normalized.length > 0) {
        localStorage.setItem(STORAGE_MEDIA_CDN_URLS_KEY, JSON.stringify(normalized));
        localStorage.setItem(STORAGE_MEDIA_CDN_KEY, normalized[0]);
      } else {
        localStorage.removeItem(STORAGE_MEDIA_CDN_URLS_KEY);
        localStorage.removeItem(STORAGE_MEDIA_CDN_KEY);
      }
    } catch {
      // ignore
    }
  }
  return [...normalized];
}

export function setMediaCdnBaseUrl(url?: string): string {
  const norm = normalizeBaseUrl(url || '');
  const valid = norm && !isLoopbackServerUrl(norm) ? norm : '';
  runtimeMediaCdnBaseUrl = valid;
  if (valid) {
    if (!runtimeMediaCdnUrls.includes(valid)) {
      runtimeMediaCdnUrls = [valid, ...runtimeMediaCdnUrls];
    }
  } else if (runtimeMediaCdnUrls.length <= 1) {
    runtimeMediaCdnUrls = [];
  }
  if (typeof window !== 'undefined') {
    try {
      if (valid) {
        localStorage.setItem(STORAGE_MEDIA_CDN_KEY, valid);
        localStorage.setItem(STORAGE_MEDIA_CDN_URLS_KEY, JSON.stringify(runtimeMediaCdnUrls));
      } else {
        localStorage.removeItem(STORAGE_MEDIA_CDN_KEY);
        if (runtimeMediaCdnUrls.length === 0) {
          localStorage.removeItem(STORAGE_MEDIA_CDN_URLS_KEY);
        }
      }
    } catch {
      // ignore
    }
  }
  return valid;
}

export function isMediaCdnHostTripped(urlOrHost: string): boolean {
  const hostKey = extractCdnHostKey(urlOrHost);
  if (!hostKey) return false;
  const entry = cdnHostHealthMap.get(hostKey);
  if (!entry) return false;
  if (entry.trippedUntil > Date.now()) {
    return true;
  }
  if (entry.trippedUntil > 0 && entry.trippedUntil <= Date.now()) {
    entry.trippedUntil = 0;
    entry.failures = [];
  }
  return false;
}

export function recordMediaCdnFailure(urlOrHost: string, reason?: string): void {
  const hostKey = extractCdnHostKey(urlOrHost);
  if (!hostKey) return;
  const now = Date.now();
  const entry = cdnHostHealthMap.get(hostKey) || { failures: [], trippedUntil: 0 };
  entry.failures = entry.failures.filter((ts) => now - ts <= CDN_CB_WINDOW_MS);
  entry.failures.push(now);
  if (reason) entry.lastError = reason.slice(0, 120);
  if (entry.failures.length >= CDN_CB_FAILURE_THRESHOLD) {
    entry.trippedUntil = now + CDN_CB_COOLDOWN_MS;
  }
  cdnHostHealthMap.set(hostKey, entry);
}

export function recordMediaCdnSuccess(urlOrHost: string): void {
  const hostKey = extractCdnHostKey(urlOrHost);
  if (!hostKey) return;
  cdnHostHealthMap.set(hostKey, {
    failures: [],
    trippedUntil: 0,
    lastOkAt: Date.now(),
  });
}

export function getHealthyMediaCdnUrls(): string[] {
  return getMediaCdnUrls().filter((cdnUrl) => !isMediaCdnHostTripped(cdnUrl));
}

export function getMediaCdnHealthSnapshot(): {
  configured: string[];
  healthy: string[];
  tripped: Array<{ host: string; cooldownRemainingMs: number; recentFailures: number; lastError?: string }>;
} {
  const configured = getMediaCdnUrls();
  const now = Date.now();
  const healthy: string[] = [];
  const tripped: Array<{ host: string; cooldownRemainingMs: number; recentFailures: number; lastError?: string }> = [];
  for (const url of configured) {
    const host = extractCdnHostKey(url);
    const entry = cdnHostHealthMap.get(host);
    if (entry && entry.trippedUntil > now) {
      tripped.push({
        host,
        cooldownRemainingMs: Math.max(0, entry.trippedUntil - now),
        recentFailures: entry.failures.filter((ts) => now - ts <= CDN_CB_WINDOW_MS).length,
        lastError: entry.lastError,
      });
    } else {
      healthy.push(url);
    }
  }
  return { configured, healthy, tripped };
}

export function isKnownMediaCdnUrl(url: string): boolean {
  const hostKey = extractCdnHostKey(url);
  if (!hostKey) return false;
  return getMediaCdnUrls().some((u) => extractCdnHostKey(u) === hostKey);
}

export function swapUrlOrigin(rawUrl: string, newBaseUrl: string): string | undefined {
  const cleanBase = normalizeBaseUrl(newBaseUrl);
  if (!cleanBase || !rawUrl) return undefined;
  try {
    const parsed = new URL(rawUrl, typeof window !== 'undefined' ? window.location.origin : 'https://localhost');
    const target = new URL(cleanBase);
    return `${target.origin}${parsed.pathname}${parsed.search}`;
  } catch {
    return undefined;
  }
}

const MAX_OSS_MEDIA_FALLBACK_ENTRIES = 1500;
const ossMediaOriginFallbackMap = new Map<string, string>();

function extractOssMediaKey(urlOrPath: string): string {
  if (!urlOrPath) return '';
  if (/^\/oss-media\//i.test(urlOrPath)) {
    return urlOrPath.split('?')[0];
  }
  try {
    const parsed = new URL(urlOrPath, typeof window !== 'undefined' ? window.location.origin : 'https://localhost');
    return /^\/oss-media\//i.test(parsed.pathname) ? parsed.pathname : '';
  } catch {
    return '';
  }
}

export function isOssMediaPath(urlOrPath: string): boolean {
  return Boolean(extractOssMediaKey(urlOrPath));
}

export function registerOssMediaFallback(ossUrlOrPath: string, fallbackApiUrl?: string): void {
  const key = extractOssMediaKey(ossUrlOrPath);
  const cleanFallback = String(fallbackApiUrl || '').trim();
  if (!key || !cleanFallback || isOssMediaPath(cleanFallback)) return;
  if (ossMediaOriginFallbackMap.has(key)) {
    ossMediaOriginFallbackMap.delete(key);
  }
  ossMediaOriginFallbackMap.set(key, cleanFallback);
  while (ossMediaOriginFallbackMap.size > MAX_OSS_MEDIA_FALLBACK_ENTRIES) {
    const oldest = ossMediaOriginFallbackMap.keys().next().value;
    if (oldest === undefined) break;
    ossMediaOriginFallbackMap.delete(oldest);
  }
}

export function getOssMediaFallback(ossUrlOrPath: string): string | undefined {
  const key = extractOssMediaKey(ossUrlOrPath);
  return key ? ossMediaOriginFallbackMap.get(key) : undefined;
}

export function clearOssMediaFallbacks(): void {
  ossMediaOriginFallbackMap.clear();
}

export function buildMediaCdnFallbackUrls(
  rawUrl: string,
  baseUrl = getServerBaseUrl(),
  explicitFallbackUrl?: string,
): string[] {
  const out: string[] = [];
  const push = (u?: string) => {
    if (u && !out.includes(u)) out.push(u);
  };
  if (!rawUrl) return out;
  try {
    const parsed = new URL(rawUrl, typeof window !== 'undefined' ? window.location.origin : 'https://localhost');
    const isApiMedia = /^\/api\/v1\/media\//i.test(parsed.pathname);
    const isOssMedia = /^\/oss-media\//i.test(parsed.pathname);
    if (!isApiMedia && !isOssMedia) {
      push(rawUrl);
      return out;
    }
    const healthyCdns = getHealthyMediaCdnUrls();
    const rawHost = parsed.host.toLowerCase();
    const rawIsCdn = isKnownMediaCdnUrl(rawUrl);
    if (rawIsCdn && !isMediaCdnHostTripped(rawHost)) {
      push(rawUrl);
    }
    for (const cdn of healthyCdns) {
      push(swapUrlOrigin(rawUrl, cdn));
    }
    // If original URL was a non-CDN external URL (e.g. a signed CDN returned by server not yet in media_cdn_urls), keep it if not tripped
    const serverNorm = normalizeBaseUrl(baseUrl);
    const serverHost = extractCdnHostKey(serverNorm);
    if (!rawIsCdn && rawHost !== serverHost && !isMediaCdnHostTripped(rawHost)) {
      push(rawUrl);
    }
    // Finally add origin fallback:
    // - For /api/v1/media/... rewrite to API origin.
    // - For /oss-media/... NEVER rewrite to origin /oss-media/; instead fall back to retained /api/v1/media/<fid> URL!
    if (isApiMedia && serverNorm) {
      push(swapUrlOrigin(rawUrl, serverNorm));
    } else if (isOssMedia) {
      const originFallback = explicitFallbackUrl || getOssMediaFallback(parsed.pathname);
      if (originFallback && !isOssMediaPath(originFallback)) {
        if (serverNorm) {
          if (/^https?:\/\//i.test(originFallback)) {
            push(swapUrlOrigin(originFallback, serverNorm) || originFallback);
          } else if (originFallback.startsWith('/')) {
            push(`${serverNorm}${originFallback}`);
          } else {
            push(`${serverNorm}/api/v1/media/${encodeURIComponent(originFallback)}`);
          }
        } else {
          push(originFallback);
        }
      } else if (!out.length) {
        push(rawUrl);
      }
    } else if (!out.length) {
      push(rawUrl);
    }
  } catch {
    push(rawUrl);
  }
  return out;
}

export function resolveMediaUrl(
  fileIdOrUrl: string,
  baseUrl = getServerBaseUrl(),
  fallbackApiUrl?: string,
): string {
  if (!fileIdOrUrl) return '';
  if (fileIdOrUrl.startsWith('./') || fileIdOrUrl.startsWith('blob:') || fileIdOrUrl.startsWith('data:')) {
    return fileIdOrUrl;
  }

  if (fallbackApiUrl && isOssMediaPath(fileIdOrUrl)) {
    registerOssMediaFallback(fileIdOrUrl, fallbackApiUrl);
  }

  const healthyCdnBase = getHealthyMediaCdnUrls()[0] || '';
  const serverBase = normalizeBaseUrl(baseUrl);

  const resolveOssFallback = (pathAndQuery: string, original?: string): string => {
    if (healthyCdnBase) {
      return `${healthyCdnBase}${pathAndQuery}`;
    }
    const retainedFallback = fallbackApiUrl || getOssMediaFallback(pathAndQuery);
    if (retainedFallback && !isOssMediaPath(retainedFallback)) {
      return resolveMediaUrl(retainedFallback, baseUrl);
    }
    // Never rewrite /oss-media/ onto API origin server
    return original || pathAndQuery;
  };

  const resolvePath = (pathAndQuery: string, original?: string): string => {
    if (/^\/oss-media\//i.test(pathAndQuery)) {
      return resolveOssFallback(pathAndQuery, original);
    }
    if (
      healthyCdnBase
      && /^\/api\/v1\/media\//i.test(pathAndQuery)
      && /[?&]sig=/.test(pathAndQuery)
    ) {
      return `${healthyCdnBase}${pathAndQuery}`;
    }
    return `${serverBase}${pathAndQuery}`;
  };

  if (/^https?:\/\//i.test(fileIdOrUrl)) {
    try {
      const parsed = new URL(fileIdOrUrl);
      const pathAndQuery = `${parsed.pathname}${parsed.search}`;
      const isApiMedia = /^\/api\/v1\/media\//i.test(parsed.pathname);
      const isOssMedia = /^\/oss-media\//i.test(parsed.pathname);
      if (!isLoopbackServerUrl(parsed.origin)) {
        if ((isApiMedia || isOssMedia) && isMediaCdnHostTripped(parsed.host)) {
          return resolvePath(pathAndQuery, fileIdOrUrl);
        }
        return fileIdOrUrl;
      }
      return resolvePath(pathAndQuery, fileIdOrUrl);
    } catch {
      return fileIdOrUrl;
    }
  }

  if (fileIdOrUrl.startsWith('/')) {
    return resolvePath(fileIdOrUrl);
  }

  return `${serverBase}/api/v1/media/${encodeURIComponent(fileIdOrUrl)}`;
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
    const deduped = Array.from(new Set(beacons.map((b) => b.trim()).filter(Boolean)));
    localStorage.setItem(STORAGE_BEACONS_KEY, JSON.stringify(deduped));
  } catch {
    // ignore
  }
}

function getSavedDoHHosts(): string[] {
  try {
    const raw = localStorage.getItem(STORAGE_DOH_HOSTS_KEY);
    if (raw) {
      const parsed = JSON.parse(raw);
      if (Array.isArray(parsed)) return parsed.filter((x) => typeof x === 'string' && x.trim());
    }
  } catch {
    // ignore
  }
  return [];
}

function saveDoHHosts(hosts: string[]) {
  try {
    const deduped = Array.from(new Set(hosts.map((h) => h.trim()).filter(Boolean)));
    if (deduped.length) {
      localStorage.setItem(STORAGE_DOH_HOSTS_KEY, JSON.stringify(deduped));
    }
  } catch {
    // ignore
  }
}

function getLastAcceptedRouteRevision(): number {
  try {
    const raw = Number(localStorage.getItem(STORAGE_ROUTE_REV_KEY) || '0');
    return Number.isFinite(raw) && raw > 0 ? raw : 0;
  } catch {
    return 0;
  }
}

function saveAcceptedRouteRevision(rev: number) {
  if (!Number.isFinite(rev) || rev <= 0) return;
  try {
    const prev = getLastAcceptedRouteRevision();
    if (rev > prev) {
      localStorage.setItem(STORAGE_ROUTE_REV_KEY, String(rev));
    }
  } catch {
    // ignore
  }
}

function decodeBase64Bytes(input: string): Uint8Array {
  const clean = input.trim().replace(/-/g, '+').replace(/_/g, '/');
  const pad = clean.length % 4 === 0 ? '' : '='.repeat(4 - (clean.length % 4));
  const bin = atob(clean + pad);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) {
    out[i] = bin.charCodeAt(i);
  }
  return out;
}

function parseTimestampMs(raw?: string | number): number | undefined {
  if (raw === undefined || raw === null || raw === '') return undefined;
  if (typeof raw === 'number' && Number.isFinite(raw)) {
    return raw > 1e12 ? raw : raw * 1000;
  }
  const asNum = Number(raw);
  if (Number.isFinite(asNum) && asNum > 0) {
    return asNum > 1e12 ? asNum : asNum * 1000;
  }
  const parsed = Date.parse(String(raw));
  return Number.isNaN(parsed) ? undefined : parsed;
}

const ED25519_SPKI_PREFIX = new Uint8Array([
  0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00,
]);

let cachedEd25519Key: CryptoKey | null | undefined;

async function getEd25519PublicKey(): Promise<CryptoKey | null> {
  if (cachedEd25519Key !== undefined) return cachedEd25519Key;
  if (typeof crypto === 'undefined' || !crypto.subtle) {
    cachedEd25519Key = null;
    return null;
  }
  const rawPub = decodeBase64Bytes(FDB_ROUTE_PUBLIC_KEY_B64);
  if (rawPub.byteLength !== 32) {
    cachedEd25519Key = null;
    return null;
  }
  try {
    cachedEd25519Key = await crypto.subtle.importKey(
      'raw',
      rawPub as Uint8Array<ArrayBuffer>,
      { name: 'Ed25519' },
      false,
      ['verify'],
    );
    return cachedEd25519Key;
  } catch {
    try {
      const spki = new Uint8Array(ED25519_SPKI_PREFIX.length + rawPub.length);
      spki.set(ED25519_SPKI_PREFIX, 0);
      spki.set(rawPub, ED25519_SPKI_PREFIX.length);
      cachedEd25519Key = await crypto.subtle.importKey(
        'spki',
        spki as Uint8Array<ArrayBuffer>,
        { name: 'Ed25519' },
        false,
        ['verify'],
      );
      return cachedEd25519Key;
    } catch {
      cachedEd25519Key = null;
      return null;
    }
  }
}

function isUnsignedManifestAllowed(): boolean {
  if (typeof window === 'undefined') return false;
  if (isTauriRuntime()) return false;
  const host = (window.location?.hostname || '').toLowerCase();
  const isDevLocal = host === 'localhost' || host === '127.0.0.1';
  const appEnv = (import.meta as unknown as { env?: Record<string, string | undefined> })?.env?.TG_APP_ENV;
  return isDevLocal && appEnv !== 'production';
}

async function verifyEd25519Signature(
  sigBytes: Uint8Array<ArrayBuffer>,
  messageBytes: Uint8Array<ArrayBuffer>,
  pubKey: CryptoKey | null,
): Promise<boolean> {
  if (pubKey) {
    try {
      return await crypto.subtle.verify(
        { name: 'Ed25519' },
        pubKey,
        sigBytes,
        messageBytes,
      );
    } catch {
      // fall through to pure-JS verifier
    }
  }
  try {
    const rawPub = decodeBase64Bytes(FDB_ROUTE_PUBLIC_KEY_B64);
    if (rawPub.byteLength === 32) {
      return verifyEd25519PureJs(sigBytes, messageBytes, rawPub);
    }
  } catch {
    return false;
  }
  return false;
}

/**
 * Verifies a canonical `routesign.go` signed route envelope using Ed25519 over BOTH
 * canonical `new TextEncoder().encode(payload_b64)` AND legacy decoded raw JSON bytes,
 * enforces `expires_at` and monotonic anti-rollback on `revision` (or `version`),
 * rejects unsigned manifests in production, and updates multi-CDN / beacon / DoH config.
 */
export async function verifySignedRouteManifest(
  envelope: SignedRouteEnvelope | null | undefined,
): Promise<SignedRoutePayload | undefined> {
  if (!envelope || typeof envelope !== 'object') return undefined;

  let payload: SignedRoutePayload | undefined;

  if (typeof envelope.payload_b64 === 'string' && envelope.payload_b64.trim()) {
    const payloadB64 = envelope.payload_b64.trim();
    const sigB64 = String(envelope.signature_b64 || '').trim();
    if (!sigB64) return undefined;

    let rawBytes: Uint8Array<ArrayBuffer>;
    let sigBytes: Uint8Array<ArrayBuffer>;
    try {
      rawBytes = decodeBase64Bytes(payloadB64) as Uint8Array<ArrayBuffer>;
      sigBytes = decodeBase64Bytes(sigB64) as Uint8Array<ArrayBuffer>;
    } catch {
      return undefined;
    }
    if (sigBytes.byteLength !== 64) return undefined;

    const canonicalBytes = new TextEncoder().encode(payloadB64) as Uint8Array<ArrayBuffer>;
    const pubKey = await getEd25519PublicKey();
    let verified = await verifyEd25519Signature(sigBytes, canonicalBytes, pubKey);
    if (!verified) {
      verified = await verifyEd25519Signature(sigBytes, rawBytes, pubKey);
    }
    if (!verified) {
      return undefined;
    }

    try {
      const jsonText = new TextDecoder().decode(rawBytes);
      payload = JSON.parse(jsonText) as SignedRoutePayload;
    } catch {
      return undefined;
    }
  } else if (envelope.signed === true || !isUnsignedManifestAllowed()) {
    // Reject unsigned manifests in production (or whenever explicitly marked signed without signature)
    return undefined;
  } else if (envelope.payload && typeof envelope.payload === 'object') {
    payload = envelope.payload;
  } else if (Array.isArray(envelope.api_endpoints)) {
    payload = {
      revision: envelope.revision ?? envelope.version,
      version: envelope.version,
      expires_at: envelope.expires_at,
      api_endpoints: envelope.api_endpoints,
    };
  }

  if (!payload || typeof payload !== 'object') return undefined;

  // Enforce expiration
  const expMs = parseTimestampMs(payload.expires_at);
  if (expMs !== undefined && expMs < Date.now()) {
    return undefined;
  }

  // Enforce anti-rollback on revision (alias: version)
  const revision = Number(payload.revision ?? payload.version ?? 0);
  const lastRev = getLastAcceptedRouteRevision();
  if (revision > 0 && lastRev > 0 && revision < lastRev) {
    return undefined;
  }
  if (revision > 0) {
    saveAcceptedRouteRevision(revision);
  }

  if (Array.isArray(payload.beacon_urls) && payload.beacon_urls.length > 0) {
    const merged = [...getSavedBeacons(), ...payload.beacon_urls];
    saveBeacons(merged);
  }
  if (Array.isArray(payload.doh_txt_hosts) && payload.doh_txt_hosts.length > 0) {
    saveDoHHosts([...getSavedDoHHosts(), ...payload.doh_txt_hosts]);
  }
  if (Array.isArray(payload.media_cdn_urls) && payload.media_cdn_urls.length > 0) {
    setMediaCdnUrls(payload.media_cdn_urls);
  } else if (payload.media_cdn_base_url) {
    setMediaCdnBaseUrl(payload.media_cdn_base_url);
  }

  return payload;
}

function extractEndpointsFromPayload(payload: SignedRoutePayload): string[] {
  const ordered: string[] = [];
  const push = (raw?: string) => {
    const norm = normalizeBaseUrl(raw || '');
    if (norm && !ordered.includes(norm)) ordered.push(norm);
  };
  if (Array.isArray(payload.endpoints)) {
    const sorted = [...payload.endpoints].sort(
      (a, b) => (a.priority ?? 100) - (b.priority ?? 100),
    );
    sorted.forEach((ep) => push(ep.api_url));
  }
  if (Array.isArray(payload.api_endpoints)) {
    payload.api_endpoints.forEach((ep) => push(ep));
  }
  return ordered;
}

async function fetchJsonWithTimeout(url: string, timeoutMs = 3000, headers?: Record<string, string>): Promise<any> {
  const controller = new AbortController();
  const timer = window.setTimeout(() => controller.abort(), timeoutMs);
  try {
    const res = await fetch(url, {
      cache: 'no-store',
      headers,
      signal: controller.signal,
    });
    if (!res.ok) return undefined;
    const ct = (res.headers.get('Content-Type') || '').toLowerCase();
    if (ct.includes('text/html') || ct.includes('application/xhtml+xml')) {
      return undefined;
    }
    return await res.json();
  } catch {
    if (isTauriRuntime()) {
      try {
        const nativeRes = await invokeTauriNativeHttp({
          url,
          method: 'GET',
          headers,
          timeoutMs,
          bypassProxy: true,
        });
        if (nativeRes && nativeRes.status >= 200 && nativeRes.status < 300) {
          const nct = String(nativeRes.content_type || '').toLowerCase();
          if (nct.includes('text/html') || nct.includes('application/xhtml+xml')) {
            return undefined;
          }
          return JSON.parse(nativeRes.body || '{}');
        }
      } catch {
        // ignore
      }
    }
    return undefined;
  } finally {
    window.clearTimeout(timer);
  }
}

function isGithubUrl(url: string): boolean {
  try {
    const host = new URL(url).hostname.toLowerCase();
    return host === 'github.com' || host.endsWith('.github.com') || host.endsWith('.githubusercontent.com');
  } catch {
    return url.toLowerCase().includes('github.com');
  }
}

function raceFirstValid<T>(tasks: Array<Promise<T | undefined>>, timeoutMs = 3000): Promise<T | undefined> {
  if (!tasks.length) return Promise.resolve(undefined);
  return new Promise<T | undefined>((resolve) => {
    let remaining = tasks.length;
    let settled = false;
    const done = (val?: T) => {
      if (settled) return;
      settled = true;
      window.clearTimeout(timer);
      resolve(val);
    };
    const timer = window.setTimeout(() => done(undefined), timeoutMs);
    tasks.forEach((task) => {
      task
        .then((val) => {
          if (val !== undefined) {
            done(val);
            return;
          }
          remaining -= 1;
          if (remaining <= 0) done(undefined);
        })
        .catch(() => {
          remaining -= 1;
          if (remaining <= 0) done(undefined);
        });
    });
  });
}

async function fetchChinaDoHTxtRecords(host: string, timeoutMs = 3000): Promise<string[]> {
  const tasks = FDB_CHINA_DOH_ENDPOINTS.map(async (dohBase): Promise<string[] | undefined> => {
    const qs = `name=${encodeURIComponent(host)}&type=TXT`;
    const data = await fetchJsonWithTimeout(`${dohBase}?${qs}`, timeoutMs, {
      Accept: 'application/dns-json',
    });
    const answers = Array.isArray(data?.Answer) ? data.Answer : [];
    const parsed: string[] = [];
    for (const ans of answers) {
      const raw = String(ans?.data || '').trim();
      if (!raw) continue;
      // DNS JSON TXT records are often wrapped in quotes or split into quoted chunks
      const cleaned = raw.replace(/^"+|"+$/g, '').replace(/"\s+"+/g, '');
      if (cleaned) parsed.push(cleaned);
    }
    return parsed.length > 0 ? Array.from(new Set(parsed)) : undefined;
  });
  const first = await raceFirstValid(tasks, timeoutMs);
  return first || [];
}

async function resolveBeaconManifest(beaconUrl: string, timeoutMs = 3000): Promise<SignedRoutePayload | undefined> {
  const raw = await fetchJsonWithTimeout(beaconUrl, timeoutMs);
  if (!raw) return undefined;
  const verified = await verifySignedRouteManifest(raw as SignedRouteEnvelope);
  if (!verified) return undefined;
  return extractEndpointsFromPayload(verified).length > 0 ? verified : undefined;
}

async function discoverFromChinaDoH(
  dohHosts: string[],
  timeoutMs = 3000,
): Promise<SignedRoutePayload | undefined> {
  if (!dohHosts.length) return undefined;
  const hostTasks = dohHosts.map(async (host): Promise<SignedRoutePayload | undefined> => {
    const txts = await fetchChinaDoHTxtRecords(host, timeoutMs);
    const beaconUrlsFromDns: string[] = [];
    for (const txt of txts) {
      // Format 1: JSON signed envelope directly in TXT
      if (txt.startsWith('{')) {
        try {
          const env = JSON.parse(txt) as SignedRouteEnvelope;
          const verified = await verifySignedRouteManifest(env);
          if (verified && extractEndpointsFromPayload(verified).length > 0) {
            return verified;
          }
        } catch {
          // ignore malformed TXT JSON
        }
        continue;
      }
      // Format 2: key=value pairs (`p=<payload_b64>;s=<signature_b64>` or `beacon=https://...`)
      const kv: Record<string, string> = {};
      txt.split(/[;\s]+/).forEach((part) => {
        const idx = part.indexOf('=');
        if (idx > 0) {
          kv[part.slice(0, idx).trim().toLowerCase()] = part.slice(idx + 1).trim();
        }
      });
      if (kv.p && kv.s) {
        const verified = await verifySignedRouteManifest({
          signed: true,
          payload_b64: kv.p,
          signature_b64: kv.s,
        });
        if (verified && extractEndpointsFromPayload(verified).length > 0) {
          return verified;
        }
        continue;
      }
      const beaconUrl = kv.beacon || kv.routes || kv['fdb-beacon'] || kv['fdb-route'];
      if (beaconUrl && /^https:\/\//i.test(beaconUrl) && !beaconUrlsFromDns.includes(beaconUrl)) {
        beaconUrlsFromDns.push(beaconUrl);
      }
    }
    if (beaconUrlsFromDns.length > 0) {
      return raceFirstValid(
        beaconUrlsFromDns.map((url) => resolveBeaconManifest(url, timeoutMs)),
        timeoutMs,
      );
    }
    return undefined;
  });
  return raceFirstValid(hostTasks, timeoutMs);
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

// Multi-Route Auto-Racing Failover:
// First-valid-wins parallel race (3.0s timeout) across China ESA beacons + China DoH TXT
// (`_fdb-routes.aiwl2027.com` on cold start), with `github.com` beacons only as last fallback.
export async function discoverHealthyEndpoint(
  extraBeacons: string[] = getSavedBeacons(),
): Promise<RouteHealthResult | undefined> {
  const candidates = new Set<string>(getAllCandidateEndpoints());
  const allBeacons = Array.from(new Set([
    ...extraBeacons,
    ...FDB_DEFAULT_ROUTE_BEACONS,
  ].map((b) => b.trim()).filter(Boolean)));
  const chinaBeacons = allBeacons.filter((b) => !isGithubUrl(b));
  const fallbackGithubBeacons = allBeacons.filter((b) => isGithubUrl(b));
  const dohHosts = Array.from(new Set([
    ...FDB_DEFAULT_DOH_TXT_HOSTS,
    ...getSavedDoHHosts(),
  ].map((h) => h.trim()).filter(Boolean)));

  // Phase 1: First-valid-wins parallel race across China ESA beacons + China DoH (3.0s timeout)
  const chinaManifest = await raceFirstValid<SignedRoutePayload>([
    ...chinaBeacons.map((beacon) => resolveBeaconManifest(beacon, 3000)),
    discoverFromChinaDoH(dohHosts, 3000),
  ], 3000);
  if (chinaManifest) {
    extractEndpointsFromPayload(chinaManifest).forEach((ep) => candidates.add(ep));
  }

  let probes = await Promise.all(Array.from(candidates).map((ep) => probeServerHealth(ep, 3000)));
  let healthy = probes.filter((p) => p.ok).sort((a, b) => a.latencyMs - b.latencyMs);
  if (healthy.length > 0) {
    setServerBaseUrl(healthy[0].url);
    return healthy[0];
  }

  // Phase 2 (Last fallback only): try GitHub beacons if China ESA + DoH did not find a healthy endpoint
  if (fallbackGithubBeacons.length > 0) {
    const beforeSize = candidates.size;
    const ghManifest = await raceFirstValid<SignedRoutePayload>(
      fallbackGithubBeacons.map((beacon) => resolveBeaconManifest(beacon, 3000)),
      3000,
    );
    if (ghManifest) {
      extractEndpointsFromPayload(ghManifest).forEach((ep) => candidates.add(ep));
    }
    if (candidates.size > beforeSize) {
      probes = await Promise.all(Array.from(candidates).map((ep) => probeServerHealth(ep, 3000)));
      healthy = probes.filter((p) => p.ok).sort((a, b) => a.latencyMs - b.latencyMs);
      if (healthy.length > 0) {
        setServerBaseUrl(healthy[0].url);
        return healthy[0];
      }
    }
  }

  return probes[0];
}
