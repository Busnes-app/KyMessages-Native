// The device's end-to-end encryption state in IndexedDB (docs/superpowers/specs/2026-11-22-e2ee-design.md
// §3, §4): the vodozemac Account, Olm and Megolm sessions, pinned device keys and the replay log.
// Every pickle is encrypted by vodozemac under a random 32-byte pickle key, and that key is stored
// only wrapped by a non-extractable AES-GCM key that never leaves this database. Signing out
// deletes the database.

import { allDone } from '../localData';
import { StorageUnavailable } from './records';

const DB_PREFIX = 'kymessages-crypto-';
const KV = 'kv';

export interface CryptoStore {
  get<T>(key: string): Promise<T | undefined>;
  /** Every [key, value] whose key starts with prefix. */
  list<T>(prefix: string): Promise<[string, T][]>;
  /** Writes and deletes in one transaction. */
  write(puts: [string, unknown][], deletes?: string[]): Promise<void>;
  /** Stores value under key unless one is there; returns what is stored afterwards. */
  putIfAbsent<T>(key: string, value: T): Promise<T>;
  /**
   * Reads key and writes next(current) in one transaction (nothing when it returns current
   * itself), so concurrent tabs and unlocked paths cannot interleave; returns what is stored.
   * next must be synchronous.
   */
  update<T>(key: string, next: (current: T | undefined) => T | undefined): Promise<T | undefined>;
  /** Reads keys and writes what next(their values) returns, in one transaction; next must be synchronous. */
  transact(keys: string[], next: (current: unknown[]) => [string, unknown][]): Promise<void>;
  /** The 32-byte key vodozemac encrypts pickles under. */
  pickleKey(): Promise<Uint8Array>;
  close(): void;
  /** Calls fn once if another tab deletes this store and the connection is closed under us. */
  onClosed(fn: () => void): void;
}

// How long a delete waits for other tabs to let go before reporting failure.
const DELETE_TIMEOUT_MS = 5_000;

// Storage failures always reject as StorageUnavailable, an aborted request or transaction
// included (it may carry no error of its own, or an AbortError), so callers tell them from
// unreadable data and keep the work for a retry.
const storageError = (e: DOMException | null, what: string) => new StorageUnavailable(e ? `${what}: ${e.name} ${e.message}` : what, { cause: e });

function req<T>(r: IDBRequest<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    r.onsuccess = () => resolve(r.result);
    r.onerror = () => reject(storageError(r.error, 'IndexedDB request failed'));
  });
}

function done(tx: IDBTransaction): Promise<void> {
  return new Promise((resolve, reject) => {
    tx.oncomplete = () => resolve();
    tx.onerror = () => reject(storageError(tx.error, 'IndexedDB transaction failed'));
    tx.onabort = () => reject(storageError(tx.error, 'IndexedDB transaction aborted'));
  });
}

interface WrappedKey {
  iv: Uint8Array;
  ct: ArrayBuffer;
}

class IdbCryptoStore implements CryptoStore {
  private key?: Promise<Uint8Array>;
  private closedFns: (() => void)[] = [];

  constructor(private readonly db: IDBDatabase) {
    // Sign-out in any tab deletes this database: let go at once so the delete
    // completes, and tell the owner, which drops this device instead of using a deleted one.
    db.onversionchange = () => {
      this.close();
      for (const fn of this.closedFns.splice(0)) fn();
    };
  }

  onClosed(fn: () => void): void {
    this.closedFns.push(fn);
  }

  async get<T>(key: string): Promise<T | undefined> {
    return (await req(this.db.transaction(KV).objectStore(KV).get(key))) as T | undefined;
  }

  async list<T>(prefix: string): Promise<[string, T][]> {
    const store = this.db.transaction(KV).objectStore(KV);
    const range = IDBKeyRange.bound(prefix, prefix + '￿');
    const [keys, values] = await Promise.all([req(store.getAllKeys(range)), req(store.getAll(range))]);
    return keys.map((k, i) => [String(k), values[i] as T]);
  }

  async write(puts: [string, unknown][], deletes: string[] = []): Promise<void> {
    if (puts.length === 0 && deletes.length === 0) return;
    const tx = this.db.transaction(KV, 'readwrite');
    const store = tx.objectStore(KV);
    for (const [k, v] of puts) store.put(v, k);
    for (const k of deletes) store.delete(k);
    await done(tx);
  }

  async putIfAbsent<T>(key: string, value: T): Promise<T> {
    const tx = this.db.transaction(KV, 'readwrite');
    const store = tx.objectStore(KV);
    const found = (await req(store.get(key))) as T | undefined;
    if (found === undefined) store.put(value, key);
    await done(tx);
    return found === undefined ? value : found;
  }

  async update<T>(key: string, next: (current: T | undefined) => T | undefined): Promise<T | undefined> {
    const tx = this.db.transaction(KV, 'readwrite');
    const store = tx.objectStore(KV);
    const current = (await req(store.get(key))) as T | undefined;
    const value = next(current);
    if (value !== current && value !== undefined) store.put(value, key);
    await done(tx);
    return value ?? current;
  }

  async transact(keys: string[], next: (current: unknown[]) => [string, unknown][]): Promise<void> {
    const tx = this.db.transaction(KV, 'readwrite');
    const store = tx.objectStore(KV);
    const current = await Promise.all(keys.map((k) => req<unknown>(store.get(k))));
    for (const [k, v] of next(current)) store.put(v, k);
    await done(tx);
  }

  pickleKey(): Promise<Uint8Array> {
    this.key ??= this.loadPickleKey().catch((e: unknown) => {
      this.key = undefined;
      throw e;
    });
    return this.key;
  }

  private async loadPickleKey(): Promise<Uint8Array> {
    const unwrap = async (wrap: CryptoKey, w: WrappedKey) =>
      new Uint8Array(await crypto.subtle.decrypt({ name: 'AES-GCM', iv: w.iv }, wrap, w.ct));
    const wrap = await this.get<CryptoKey>('meta:wrap');
    const wrapped = await this.get<WrappedKey>('meta:pickle_key');
    if (wrap instanceof CryptoKey && wrapped) return unwrap(wrap, wrapped);

    const fresh = await crypto.subtle.generateKey({ name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt']);
    const raw = crypto.getRandomValues(new Uint8Array(32));
    const iv = crypto.getRandomValues(new Uint8Array(12));
    const ct = await crypto.subtle.encrypt({ name: 'AES-GCM', iv }, fresh, raw);
    // Another tab may have stored a key first; keep whichever is there.
    const tx = this.db.transaction(KV, 'readwrite');
    const store = tx.objectStore(KV);
    const racedWrap = (await req(store.get('meta:wrap'))) as CryptoKey | undefined;
    const racedKey = (await req(store.get('meta:pickle_key'))) as WrappedKey | undefined;
    if (!(racedWrap instanceof CryptoKey && racedKey)) {
      store.put(fresh, 'meta:wrap');
      store.put({ iv, ct } satisfies WrappedKey, 'meta:pickle_key');
    }
    await done(tx);
    return racedWrap instanceof CryptoKey && racedKey ? unwrap(racedWrap, racedKey) : raw;
  }

  close(): void {
    this.db.close();
  }
}

/** Opens (creating if needed) a user's crypto store in this browser. */
export async function openCryptoStore(userId: string): Promise<CryptoStore> {
  const r = indexedDB.open(DB_PREFIX + userId, 1);
  r.onupgradeneeded = () => {
    r.result.createObjectStore(KV);
  };
  return new IdbCryptoStore(await req(r));
}

/** Opens a user's crypto store if this browser has one; makes none. */
export async function openExistingStore(userId: string): Promise<CryptoStore | undefined> {
  if (typeof indexedDB === 'undefined' || !(await indexedDB.databases()).some((d) => d.name === DB_PREFIX + userId)) return undefined;
  return openCryptoStore(userId);
}

/** What reading history needs of a store: room sessions, their replay log, the newest versions shown and the pickle key. */
export type HistoryStore = Pick<CryptoStore, 'get' | 'write' | 'putIfAbsent' | 'transact' | 'pickleKey'>;

/** Room sessions kept in memory only: an export reads into one, so it never changes this browser's device. */
export class MemoryHistory implements HistoryStore {
  private readonly kv = new Map<string, unknown>();

  constructor(private readonly key: Uint8Array = crypto.getRandomValues(new Uint8Array(32))) {}

  get<T>(key: string): Promise<T | undefined> {
    return Promise.resolve(this.kv.get(key) as T | undefined);
  }

  write(puts: [string, unknown][], deletes: string[] = []): Promise<void> {
    for (const [k, v] of puts) this.kv.set(k, v);
    for (const k of deletes) this.kv.delete(k);
    return Promise.resolve();
  }

  putIfAbsent<T>(key: string, value: T): Promise<T> {
    if (!this.kv.has(key)) this.kv.set(key, value);
    return Promise.resolve(this.kv.get(key) as T);
  }

  transact(keys: string[], next: (current: unknown[]) => [string, unknown][]): Promise<void> {
    return this.write(next(keys.map((k) => this.kv.get(k))));
  }

  pickleKey(): Promise<Uint8Array> {
    return Promise.resolve(this.key);
  }
}

/** The room sessions this browser holds for a user and the newest versions it has shown, copied into memory; empty when it has no store
 * for them (none is made). */
export async function copyHistory(userId: string): Promise<HistoryStore> {
  const store = await openExistingStore(userId);
  if (!store) return new MemoryHistory();
  try {
    const held = (await Promise.all(['in:', 'inb:', 'seen:', 'rev:'].map((prefix) => store.list<unknown>(prefix)))).flat();
    if (held.length === 0) return new MemoryHistory();
    const copy = new MemoryHistory(await store.pickleKey());
    await copy.write(held);
    return copy;
  } finally {
    store.close();
  }
}

// Resolves only once the database is gone. Other tabs close on versionchange; one that still
// holds it past the timeout (an old tab) makes this reject. The delete itself stays queued and
// completes when that connection closes.
function deleteDb(name: string): Promise<void> {
  return new Promise((resolve, reject) => {
    const r = indexedDB.deleteDatabase(name);
    const timer = setTimeout(() => reject(new Error('The encryption store is still open in another tab')), DELETE_TIMEOUT_MS);
    r.onsuccess = () => {
      clearTimeout(timer);
      resolve();
    };
    r.onerror = () => {
      clearTimeout(timer);
      reject(r.error ?? new Error('Could not delete the encryption store'));
    };
  });
}

/** The users this browser has a crypto store for. */
export async function storedUsers(): Promise<string[]> {
  if (typeof indexedDB === 'undefined') return [];
  return (await indexedDB.databases()).flatMap((d) => (d.name?.startsWith(DB_PREFIX) ? [d.name.slice(DB_PREFIX.length)] : []));
}

/** The device in every crypto store in this browser, read before they are wiped. A device whose
 * registration may still be in flight is included: retiring one the server never saw is a 404. */
export async function storedDevices(): Promise<{ user_id: string; device_id: string }[]> {
  const out: { user_id: string; device_id: string }[] = [];
  for (const userId of await storedUsers()) {
    const store = await openCryptoStore(userId);
    try {
      const rec = await store.get<{ device_id?: unknown; registered?: unknown }>('device');
      if (typeof rec?.device_id === 'string') out.push({ user_id: userId, device_id: rec.device_id });
    } finally {
      store.close();
    }
  }
  return out;
}

/** Deletes one user's crypto store in this browser. */
export function deleteCryptoStore(userId: string): Promise<void> {
  return typeof indexedDB === 'undefined' ? Promise.resolve() : deleteDb(DB_PREFIX + userId);
}

/**
 * Deletes every KyMessages crypto store in this browser, for sign-out; rejects if any remains.
 * The signed-in user's goes by name too: Firefox's list can leave out one just being created.
 */
export async function deleteCryptoStores(ownUserId?: string): Promise<void> {
  if (typeof indexedDB === 'undefined') return;
  await allDone([ownUserId === undefined ? undefined : deleteCryptoStore(ownUserId), deleteOtherCryptoStores(ownUserId)]);
}

/** Deletes every crypto store in this browser but this user's, and says whether there were any;
 * rejects if one remains. */
export async function deleteOtherCryptoStores(userId?: string): Promise<boolean> {
  if (typeof indexedDB === 'undefined') return false;
  const own = userId === undefined ? undefined : DB_PREFIX + userId;
  const others = (await indexedDB.databases()).filter((d) => d.name?.startsWith(DB_PREFIX) && d.name !== own);
  await allDone(others.map((d) => deleteDb(d.name!)));
  return others.length > 0;
}
