// FaDianBao v3.4.1 Unified Cross-Platform Realtime Updater Engine
// - Web: checks /api/v1/updater/check + /fdb-version.json + WS `app.update_available`, 1-click cache-clean reload
// - Windows .exe (Tauri): direct high-speed server download (GitHub fallback) + SHA-256 verify + silent /S in-place upgrade & auto-relaunch
import { useEffect, useState } from '../../lib/teact/teact';

import {
  getServerBaseUrl,
  invokeTauriNativeHttp,
  isTauriRuntime,
} from './endpointRouter';

declare const __FDB_APP_VERSION__: string | undefined;

export const FDB_CLIENT_VERSION = (
  typeof __FDB_APP_VERSION__ === 'string' && __FDB_APP_VERSION__.trim()
    ? __FDB_APP_VERSION__.trim()
    : '4.6.15'
);

export interface FdbPendingUpdate {
  platform: string;
  version: string;
  changelog?: string;
  downloadUrl?: string;
  fallbackUrl?: string;
  sha256?: string;
  forceUpdate?: boolean;
}

export interface FdbUpdateProgress {
  stage: 'idle' | 'downloading' | 'verifying' | 'installing' | 'reloading' | 'error';
  percent: number;
  errorMessage?: string;
}

export interface FdbUpdaterSnapshot {
  pendingUpdate?: FdbPendingUpdate;
  progress: FdbUpdateProgress;
}

type Listener = (snap: FdbUpdaterSnapshot) => void;

export function compareSemver(remote: string, current: string): number {
  const parse = (raw: string): [number, number, number] => {
    const clean = String(raw || '').trim().replace(/^v/i, '').split(/[-+]/)[0];
    const parts = clean.split('.');
    return [
      Number.parseInt(parts[0] || '0', 10) || 0,
      Number.parseInt(parts[1] || '0', 10) || 0,
      Number.parseInt(parts[2] || '0', 10) || 0,
    ];
  };
  const a = parse(remote);
  const b = parse(current);
  for (let i = 0; i < 3; i += 1) {
    if (a[i] !== b[i]) return a[i] > b[i] ? 1 : -1;
  }
  return 0;
}

export function getUpdaterPlatform(): string {
  if (!isTauriRuntime()) return 'web';
  if (typeof navigator !== 'undefined') {
    const ua = `${navigator.userAgent} ${navigator.platform || ''}`.toLowerCase();
    if (ua.includes('win')) return 'windows';
    if (ua.includes('mac')) return 'macos';
    if (ua.includes('linux')) return 'linux';
  }
  return 'windows';
}

function resolveDownloadUrl(raw?: string): string {
  const trimmed = String(raw || '').trim();
  if (!trimmed) return '';
  if (/^https?:\/\//i.test(trimmed)) return trimmed;
  const base = getServerBaseUrl().replace(/\/+$/, '');
  if (!base) return trimmed;
  return `${base}${trimmed.startsWith('/') ? '' : '/'}${trimmed}`;
}

class FdbAppUpdater {
  private pendingUpdate?: FdbPendingUpdate;
  private progress: FdbUpdateProgress = { stage: 'idle', percent: 0 };
  private listeners = new Set<Listener>();
  private monitorStarted = false;
  private initTimer?: number;
  private pollTimer?: number;
  private visibilityHandler?: () => void;
  private lastCheckAt = 0;

  public getSnapshot(): FdbUpdaterSnapshot {
    return {
      pendingUpdate: this.pendingUpdate,
      progress: this.progress,
    };
  }

  public subscribe(listener: Listener): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  private notify() {
    const snap = this.getSnapshot();
    this.listeners.forEach((fn) => {
      try {
        fn(snap);
      } catch {
        // ignore listener errors
      }
    });
  }

  private setProgress(next: FdbUpdateProgress) {
    this.progress = next;
    this.notify();
  }

  public startMonitor() {
    if (this.monitorStarted || typeof window === 'undefined') return;
    this.monitorStarted = true;

    this.initTimer = window.setTimeout(() => {
      this.initTimer = undefined;
      void this.checkForUpdate(true);
    }, 3000);

    this.pollTimer = window.setInterval(() => {
      void this.checkForUpdate(false);
    }, 5 * 60 * 1000);

    this.visibilityHandler = () => {
      if (!document.hidden && Date.now() - this.lastCheckAt > 60_000) {
        void this.checkForUpdate(false);
      }
    };
    document.addEventListener('visibilitychange', this.visibilityHandler);
  }

  public stopMonitor(clearListeners = false) {
    if (this.initTimer) {
      window.clearTimeout(this.initTimer);
      this.initTimer = undefined;
    }
    if (this.pollTimer) {
      window.clearInterval(this.pollTimer);
      this.pollTimer = undefined;
    }
    if (this.visibilityHandler && typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.visibilityHandler);
      this.visibilityHandler = undefined;
    }
    if (clearListeners) {
      this.listeners.clear();
    }
    this.monitorStarted = false;
  }

  public handleWsUpdateAvailable(payload: any) {
    if (!payload) return;
    const rel = payload.release || payload;
    const targetPlatform = String(payload.platform || rel.platform || '').toLowerCase();
    const myPlatform = getUpdaterPlatform();
    if (targetPlatform && targetPlatform !== myPlatform) return;

    const remoteVersion = String(rel.version_name || rel.version || '').trim();
    if (!remoteVersion || compareSemver(remoteVersion, FDB_CLIENT_VERSION) <= 0) return;

    this.pendingUpdate = {
      platform: myPlatform,
      version: remoteVersion,
      changelog: String(rel.changelog || '').trim() || undefined,
      downloadUrl: resolveDownloadUrl(rel.download_url),
      fallbackUrl: resolveDownloadUrl(rel.fallback_url),
      sha256: String(rel.sha256 || '').trim() || undefined,
      forceUpdate: Boolean(rel.force_update),
    };
    if (this.progress.stage === 'error') {
      this.progress = { stage: 'idle', percent: 0 };
    }
    this.notify();
  }

  public async checkForUpdate(force = false): Promise<FdbPendingUpdate | undefined> {
    if (!force && Date.now() - this.lastCheckAt < 15_000) {
      return this.pendingUpdate;
    }
    this.lastCheckAt = Date.now();
    const platform = getUpdaterPlatform();
    const baseUrl = getServerBaseUrl().replace(/\/+$/, '');

    try {
      if (baseUrl) {
        const checkUrl = `${baseUrl}/api/v1/updater/check?platform=${encodeURIComponent(platform)}&version=${encodeURIComponent(FDB_CLIENT_VERSION)}`;
        let data: any;
        if (isTauriRuntime()) {
          const nativeRes = await invokeTauriNativeHttp({
            url: checkUrl,
            method: 'GET',
            timeoutMs: 8000,
          }).catch(() => undefined);
          if (nativeRes && nativeRes.status >= 200 && nativeRes.status < 300) {
            data = JSON.parse(nativeRes.body || '{}');
          }
        }
        if (!data) {
          const res = await fetch(checkUrl, { cache: 'no-store' });
          if (res.ok) {
            data = await res.json();
          }
        }
        if (data?.has_update && data?.latest?.version_name) {
          const remoteVersion = String(data.latest.version_name).trim();
          if (compareSemver(remoteVersion, FDB_CLIENT_VERSION) > 0) {
            this.pendingUpdate = {
              platform,
              version: remoteVersion,
              changelog: String(data.latest.changelog || '').trim() || undefined,
              downloadUrl: resolveDownloadUrl(data.latest.download_url),
              fallbackUrl: resolveDownloadUrl(data.latest.fallback_url),
              sha256: String(data.latest.sha256 || '').trim() || undefined,
              forceUpdate: Boolean(data.latest.force_update),
            };
            this.notify();
            return this.pendingUpdate;
          }
        }
      }

      // Direct static manifest check for Web clients (instant detection after static deploy)
      if (platform === 'web' && typeof window !== 'undefined') {
        const res = await fetch(`./fdb-version.json?t=${Date.now()}`, { cache: 'no-store' }).catch(() => undefined);
        if (res && res.ok) {
          const meta = await res.json().catch(() => undefined);
          const remoteVersion = String(meta?.version || '').trim();
          if (remoteVersion && compareSemver(remoteVersion, FDB_CLIENT_VERSION) > 0) {
            this.pendingUpdate = {
              platform: 'web',
              version: remoteVersion,
              changelog: String(meta?.changelog || '').trim() || undefined,
              downloadUrl: '/',
            };
            this.notify();
            return this.pendingUpdate;
          }
        }
      }
    } catch {
      // Quietly ignore network failures during background update check
    }

    return this.pendingUpdate;
  }

  public async applyUpdate(): Promise<void> {
    const pending = this.pendingUpdate;
    if (this.progress.stage === 'downloading' || this.progress.stage === 'verifying' || this.progress.stage === 'installing') {
      return;
    }

    if (!isTauriRuntime()) {
      this.setProgress({ stage: 'reloading', percent: 100 });
      try {
        if ('serviceWorker' in navigator) {
          const regs = await navigator.serviceWorker.getRegistrations();
          await Promise.all(regs.map((reg) => reg.update().catch(() => undefined)));
        }
        if ('caches' in window) {
          const keys = await caches.keys();
          await Promise.all(
            keys
              .filter((k) => !k.includes('media') && !k.includes('avatar'))
              .map((k) => caches.delete(k).catch(() => undefined)),
          );
        }
      } catch {
        // ignore cache cleanup failures
      }
      window.location.reload();
      return;
    }

    // Tauri Desktop (Windows .exe 1-click silent in-place upgrade & auto-relaunch)
    if (!pending?.downloadUrl && !pending?.fallbackUrl) {
      window.location.reload();
      return;
    }

    this.setProgress({ stage: 'downloading', percent: 0 });

    let unlisten: (() => void) | undefined;
    try {
      const eventMod = await import('@tauri-apps/api/event').catch(() => undefined);
      if (eventMod?.listen) {
        unlisten = await eventMod.listen<{ stage?: string; percent?: number }>('fdb-update-progress', (ev) => {
          const st = ev.payload?.stage;
          const pct = Number(ev.payload?.percent ?? 0);
          if (st === 'verifying' || st === 'installing' || st === 'downloading') {
            this.setProgress({ stage: st, percent: Math.max(0, Math.min(100, Math.round(pct))) });
          }
        });
      }
    } catch {
      // ignore event listener setup errors
    }

    try {
      const tauriInternals = (window as any).__TAURI_INTERNALS__;
      if (!tauriInternals || typeof tauriInternals.invoke !== 'function') {
        throw new Error('桌面更新接口不可用');
      }
      await tauriInternals.invoke('native_install_exe_update', {
        req: {
          download_url: pending.downloadUrl || pending.fallbackUrl || '',
          fallback_url: pending.fallbackUrl || '',
          sha256: pending.sha256 || '',
          version: pending.version,
        },
      });
      this.setProgress({ stage: 'installing', percent: 100 });
    } catch (err: any) {
      const msg = String(err?.message || err || '更新下载失败，请点击重试');
      this.setProgress({ stage: 'error', percent: 0, errorMessage: msg });
    } finally {
      if (unlisten) {
        try {
          unlisten();
        } catch {
          // ignore
        }
      }
    }
  }
}

export const fdbAppUpdater = new FdbAppUpdater();

export function useFdbAppUpdate() {
  const [snap, setSnap] = useState<FdbUpdaterSnapshot>(() => fdbAppUpdater.getSnapshot());

  useEffect(() => {
    setSnap(fdbAppUpdater.getSnapshot());
    fdbAppUpdater.startMonitor();
    return fdbAppUpdater.subscribe((next) => setSnap(next));
  }, []);

  return {
    pendingUpdate: snap.pendingUpdate,
    progress: snap.progress,
    applyUpdate: () => fdbAppUpdater.applyUpdate(),
    checkNow: () => fdbAppUpdater.checkForUpdate(true),
  };
}
