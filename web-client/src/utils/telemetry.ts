// Lightweight, privacy-scrubbed client anomaly telemetry reporter (Stage 3)
import { getPlatformTag, getServerBaseUrl } from '../api/fadianbao/endpointRouter';
import { readSessionValue } from '../util/passcode/sessionStore';

export type TelemetrySeverity = 'P0' | 'P1' | 'P2';

const DEDUP_WINDOW_MS = 5000;
const MAX_REPORTS_PER_SESSION = 10;
const MAX_MESSAGE_LEN = 360;
const MAX_STACK_LEN = 1200;
const MAX_ROUTE_HINT_LEN = 180;
const STORAGE_TOKEN_KEY = 'fdb_jwt_token';

const recentFingerprints = new Map<string, number>();
let sessionReportCount = 0;
let initialized = false;

export function sanitizeTelemetryText(raw?: string, maxLen = MAX_MESSAGE_LEN): string {
  if (!raw) return '';
  let text = String(raw);
  // Redact JWT tokens
  text = text.replace(/eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}/g, '[REDACTED_JWT]');
  // Redact Bearer / Basic auth headers
  text = text.replace(/\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{8,}/gi, '$1 [REDACTED]');
  // Redact sensitive query/body parameters
  text = text.replace(
    new RegExp(
      '([?&"\'\\s](?:token|fdb_proxy_token|fdb_proxy_ticket|access_token|refresh_token|sig|password|passwd|secret|api_key|ak|sk)'
      + '\\s*[=:]\\s*["\']?)([^&\\s"\',;)}]+)',
      'gi',
    ),
    '$1[REDACTED]',
  );
  // Redact email addresses
  text = text.replace(/[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}/g, '[REDACTED_EMAIL]');
  // Redact China mobile numbers
  text = text.replace(/(?<!\d)1[3-9]\d{9}(?!\d)/g, '[REDACTED_PHONE]');
  // Redact IPv4 addresses
  text = text.replace(/\b(?:\d{1,3}\.){3}\d{1,3}\b/g, '[REDACTED_IP]');
  // Collapse whitespace
  text = text.replace(/\s+/g, ' ').trim();
  if (text.length > maxLen) {
    return `${text.slice(0, maxLen)}…`;
  }
  return text;
}

function getSafeRouteHint(explicitHint?: string): string {
  if (explicitHint) {
    return sanitizeTelemetryText(explicitHint, MAX_ROUTE_HINT_LEN);
  }
  if (typeof window === 'undefined') return '';
  try {
    const { pathname, hash } = window.location;
    const cleanHash = (hash || '').split('?')[0].slice(0, 64);
    return sanitizeTelemetryText(`${pathname || '/'}${cleanHash}`, MAX_ROUTE_HINT_LEN);
  } catch {
    return '';
  }
}

function getSafeClientVersion(): string {
  try {
    if (typeof APP_VERSION === 'string' && APP_VERSION.trim()) {
      return APP_VERSION.trim();
    }
  } catch {
    // APP_VERSION may be undefined in isolated tests
  }
  return 'web';
}

function getSafePlatform(): string {
  const tag = getPlatformTag();
  if (tag === 'windows-desktop') return 'windows';
  return 'web';
}

function shouldIgnoreNoise(message: string): boolean {
  if (!message) return true;
  const lower = message.toLowerCase();
  if (lower.includes('resizeobserver loop')) return true;
  if (lower.includes('a wait of')) return true;
  if (lower.includes('aborterror') || lower.includes('user aborted')) return true;
  if (lower === 'script error.' || lower === 'script error') return true;
  if (lower.includes('/api/v1/telemetry/report')) return true;
  return false;
}

function dispatchReport(payload: {
  platform: string;
  version: string;
  category: string;
  severity: TelemetrySeverity;
  message: string;
  stack_sample?: string;
  route_hint?: string;
}) {
  if (typeof window === 'undefined' || typeof fetch !== 'function') return;
  let baseUrl: string;
  try {
    baseUrl = getServerBaseUrl().replace(/\/+$/, '');
  } catch {
    return;
  }
  if (!baseUrl) return;

  const endpoint = `${baseUrl}/api/v1/telemetry/report`;
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
  };
  try {
    const token = (readSessionValue(STORAGE_TOKEN_KEY) || '').trim();
    if (token) {
      headers.Authorization = `Bearer ${token}`;
    }
  } catch {
    // Ignore storage access errors
  }

  try {
    void fetch(endpoint, {
      method: 'POST',
      headers,
      body: JSON.stringify(payload),
      keepalive: true,
    }).catch(() => {
      // Never propagate telemetry network errors
    });
  } catch {
    // Never throw from telemetry
  }
}

export function reportClientAnomaly(
  category: string,
  message: string,
  routeHint?: string,
  severity: TelemetrySeverity = 'P1',
  stackSample?: string,
): void {
  try {
    if (sessionReportCount >= MAX_REPORTS_PER_SESSION) return;

    const cleanCategory = sanitizeTelemetryText(category || 'runtime', 48) || 'runtime';
    const cleanMessage = sanitizeTelemetryText(message, MAX_MESSAGE_LEN);
    if (shouldIgnoreNoise(cleanMessage)) return;

    const now = Date.now();
    const dedupKey = `${cleanCategory}::${cleanMessage}`;
    const lastSent = recentFingerprints.get(dedupKey);
    if (lastSent !== undefined && now - lastSent < DEDUP_WINDOW_MS) {
      return;
    }

    // Prune stale dedup entries to keep memory bounded
    if (recentFingerprints.size > 64) {
      for (const [k, ts] of recentFingerprints.entries()) {
        if (now - ts >= DEDUP_WINDOW_MS) {
          recentFingerprints.delete(k);
        }
      }
    }

    recentFingerprints.set(dedupKey, now);
    sessionReportCount += 1;

    dispatchReport({
      platform: getSafePlatform(),
      version: getSafeClientVersion(),
      category: cleanCategory,
      severity,
      message: cleanMessage,
      stack_sample: stackSample ? sanitizeTelemetryText(stackSample, MAX_STACK_LEN) : undefined,
      route_hint: getSafeRouteHint(routeHint),
    });
  } catch {
    // Telemetry must never disrupt application execution
  }
}

export function initClientTelemetry(): void {
  if (initialized || typeof window === 'undefined') return;
  initialized = true;

  window.addEventListener('error', (event: ErrorEvent) => {
    try {
      const errObj = event.error instanceof Error ? event.error : undefined;
      const rawMessage = errObj?.message || event.message || '';
      if (!rawMessage || shouldIgnoreNoise(rawMessage)) return;
      const stack = errObj?.stack || (event.filename ? `${event.filename}:${event.lineno}:${event.colno}` : undefined);
      reportClientAnomaly('js_runtime_error', rawMessage, undefined, 'P1', stack);
    } catch {
      // Ignore listener failure
    }
  });

  window.addEventListener('unhandledrejection', (event: PromiseRejectionEvent) => {
    try {
      const reason = event.reason;
      const rawMessage = reason instanceof Error
        ? reason.message
        : (typeof reason === 'string' ? reason : (reason && typeof reason.message === 'string' ? reason.message : ''));
      if (!rawMessage || shouldIgnoreNoise(rawMessage)) return;
      const stack = reason instanceof Error ? reason.stack : undefined;
      reportClientAnomaly('unhandled_rejection', rawMessage, undefined, 'P1', stack);
    } catch {
      // Ignore listener failure
    }
  });
}
