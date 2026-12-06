// FaDianBao v3.3.0: Offline-First IndexedDB Cache for <10ms Instant Chat Open on Mainland China Links
// Automatically disabled and wiped whenever Admin Console enables `global_protect_content` (anti-leak mode) or on logout.

import type { ApiChat, ApiMessage } from '../types';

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

export function setLocalCacheEnabled(enabled: boolean) {
  cacheEnabled = enabled;
  if (!enabled) {
    void clearAllLocalCache();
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
