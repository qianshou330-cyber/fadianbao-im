// FaDianBao v3.3.0: Offline-First IndexedDB Cache for <10ms Instant Chat Open on Mainland China Links
// Automatically disabled and wiped whenever Admin Console enables `global_protect_content` (anti-leak mode) or on logout.

import type { ApiChat, ApiMessage } from '../types';
import {
  MEDIA_CACHE_NAME,
  MEDIA_CACHE_NAME_AVATARS,
  MEDIA_PROGRESSIVE_CACHE_NAME,
} from '../../config';

const DB_NAME = 'fdb_instant_cache_v1';
const DB_VERSION = 1;
const STORE_CHATS = 'chats';
const STORE_MESSAGES = 'messages';
const MAX_CACHED_MSGS_PER_CHAT = 50;

let dbPromise: Promise<IDBDatabase | undefined> | undefined;
let cacheEnabled = true;

function isIDBSupported(): boolean {
  return typeof indexedDB !== 'undefined';
}

function openDB(): Promise<IDBDatabase | undefined> {
  if (!cacheEnabled || !isIDBSupported()) return Promise.resolve(undefined);
  if (dbPromise) return dbPromise;
  dbPromise = new Promise((resolve) => {
    try {
      const req = indexedDB.open(DB_NAME, DB_VERSION);
      req.onupgradeneeded = () => {
        const db = req.result;
        if (!db.objectStoreNames.contains(STORE_CHATS)) {
          db.createObjectStore(STORE_CHATS, { keyPath: 'key' });
        }
        if (!db.objectStoreNames.contains(STORE_MESSAGES)) {
          db.createObjectStore(STORE_MESSAGES, { keyPath: 'key' });
        }
      };
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => resolve(undefined);
    } catch {
      resolve(undefined);
    }
  });
  return dbPromise;
}

export function notifyServiceWorkerMediaCache(enabled: boolean): void {
  if (typeof navigator === 'undefined' || !('serviceWorker' in navigator) || !navigator.serviceWorker) {
    return;
  }
  const msg = { type: 'setMediaCacheEnabled', enabled: Boolean(enabled) };
  try {
    if (navigator.serviceWorker.controller) {
      navigator.serviceWorker.controller.postMessage(msg);
      return;
    }
    const readyPromise = navigator.serviceWorker.ready;
    if (readyPromise && typeof readyPromise.then === 'function') {
      void readyPromise.then((reg) => {
        try {
          reg?.active?.postMessage(msg);
        } catch {
          // ignore SW messaging errors
        }
      }).catch(() => undefined);
    }
  } catch {
    // ignore SW messaging errors
  }
}

export const FDB_SW_POLICY_CACHE = 'fdb-sw-policy';
export const FDB_SW_POLICY_URL = '/__fdb_media_cache_disabled';

export async function persistMediaCacheDisabledPolicy(disabled: boolean): Promise<void> {
  if (typeof caches === 'undefined' || typeof caches.open !== 'function') return;
  try {
    const cache = await caches.open(FDB_SW_POLICY_CACHE);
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

export async function clearMediaCacheStorage(): Promise<void> {
  if (typeof caches === 'undefined' || typeof caches.keys !== 'function') return;
  try {
    const names = await caches.keys();
    const targets = names.filter((name) => (
      name === MEDIA_CACHE_NAME
      || name.startsWith(`${MEDIA_CACHE_NAME}_`)
      || name.startsWith(`${MEDIA_CACHE_NAME}-`)
      || name === MEDIA_CACHE_NAME_AVATARS
      || name.startsWith(`${MEDIA_CACHE_NAME_AVATARS}_`)
      || name === MEDIA_PROGRESSIVE_CACHE_NAME
      || name.startsWith(`${MEDIA_PROGRESSIVE_CACHE_NAME}_`)
      || name.startsWith('tt-media')
    ));
    await Promise.all(targets.map((name) => caches.delete(name).catch(() => false)));
  } catch {
    // ignore CacheStorage errors
  }
}

export function setLocalCacheEnabled(enabled: boolean) {
  cacheEnabled = enabled;
  void persistMediaCacheDisabledPolicy(!enabled);
  notifyServiceWorkerMediaCache(enabled);
  if (!enabled) {
    void clearAllLocalCache();
    void clearMediaCacheStorage();
  }
}

export function isLocalCacheEnabled(): boolean {
  return cacheEnabled;
}

export async function clearAllLocalCache(): Promise<void> {
  if (!isIDBSupported()) return;
  try {
    const db = dbPromise ? await dbPromise : undefined;
    if (db) {
      await new Promise<void>((resolve) => {
        try {
          const tx = db.transaction([STORE_CHATS, STORE_MESSAGES], 'readwrite');
          tx.objectStore(STORE_CHATS).clear();
          tx.objectStore(STORE_MESSAGES).clear();
          tx.oncomplete = () => resolve();
          tx.onerror = () => resolve();
        } catch {
          resolve();
        }
      });
    } else {
      indexedDB.deleteDatabase(DB_NAME);
    }
  } catch {
    // ignore storage errors
  }
}

export async function cacheChatMessages(uid: string, chatId: string, messages: ApiMessage[]): Promise<void> {
  if (!cacheEnabled || !uid || !chatId || !messages.length) return;
  const db = await openDB();
  if (!db) return;
  const trimmed = messages.slice(-MAX_CACHED_MSGS_PER_CHAT);
  try {
    await new Promise<void>((resolve) => {
      const tx = db.transaction(STORE_MESSAGES, 'readwrite');
      tx.objectStore(STORE_MESSAGES).put({
        key: `${uid}:${chatId}`,
        uid,
        chatId,
        messages: trimmed,
        updatedAt: Date.now(),
      });
      tx.oncomplete = () => resolve();
      tx.onerror = () => resolve();
    });
  } catch {
    // ignore quota errors
  }
}

export async function readCachedChatMessages(uid: string, chatId: string): Promise<ApiMessage[]> {
  if (!cacheEnabled || !uid || !chatId) return [];
  const db = await openDB();
  if (!db) return [];
  try {
    return await new Promise<ApiMessage[]>((resolve) => {
      const tx = db.transaction(STORE_MESSAGES, 'readonly');
      const req = tx.objectStore(STORE_MESSAGES).get(`${uid}:${chatId}`);
      req.onsuccess = () => {
        const val = req.result as { messages?: ApiMessage[] } | undefined;
        resolve(Array.isArray(val?.messages) ? val.messages : []);
      };
      req.onerror = () => resolve([]);
    });
  } catch {
    return [];
  }
}

export async function cacheDialogsSnapshot(uid: string, chats: ApiChat[]): Promise<void> {
  if (!cacheEnabled || !uid || !chats.length) return;
  const db = await openDB();
  if (!db) return;
  try {
    await new Promise<void>((resolve) => {
      const tx = db.transaction(STORE_CHATS, 'readwrite');
      tx.objectStore(STORE_CHATS).put({
        key: `${uid}:dialogs`,
        uid,
        chats: chats.slice(0, 200),
        updatedAt: Date.now(),
      });
      tx.oncomplete = () => resolve();
      tx.onerror = () => resolve();
    });
  } catch {
    // ignore
  }
}

export async function readCachedDialogsSnapshot(uid: string): Promise<ApiChat[]> {
  if (!cacheEnabled || !uid) return [];
  const db = await openDB();
  if (!db) return [];
  try {
    return await new Promise<ApiChat[]>((resolve) => {
      const tx = db.transaction(STORE_CHATS, 'readonly');
      const req = tx.objectStore(STORE_CHATS).get(`${uid}:dialogs`);
      req.onsuccess = () => {
        const val = req.result as { chats?: ApiChat[] } | undefined;
        resolve(Array.isArray(val?.chats) ? val.chats : []);
      };
      req.onerror = () => resolve([]);
    });
  } catch {
    return [];
  }
}
