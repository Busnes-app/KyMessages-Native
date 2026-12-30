// On-device message search (docs/superpowers/specs/2026-11-22-e2ee-design.md §6). The server
// cannot read encrypted rooms, so each browser keeps an index of the messages it has read, in
// IndexedDB, with every entry encrypted at rest under a non-extractable AES-GCM key that never
// leaves this database. Signing out deletes the index in every tab.
import { OLDER, revisionKey, versionAfter, type RevisionRecord } from '../crypto/records';
import { copyVersion, replaces, type CopyVersion } from './state';
import type { ChatMessage } from './types';
import { profile } from '../brand';
import { allDone, ownMark, signInOf } from '../localData';

const STORE = 'messages';
const META = 'meta';
const PREFIX = 'kymessages-search-';
// The newest messages kept per device; older ones fall out of search.
export const MAX_INDEXED = 50_000;
// Entries read and decrypted per step of a search.
const PAGE = 200;
// How long sign-out waits for other tabs to let go of the index before reporting failure.
const DELETE_TIMEOUT_MS = 5_000;

interface Entry {
  id: string;
  room_id: string;
  created_at: number;
  // In the clear like created_at, so a stale copy can be told from a newer one without decrypting.
  edited_at: number;
  // The version this text is, for the same reason. An entry from before versions has none: it
  // counts as the original, so any version this device has shown since hides it.
  n?: number;
  h?: string;
  proven?: boolean;
  iv: Uint8Array;
  ct: ArrayBuffer;
}

// The fields kept for a hit: enough to show it and jump to it. `files` holds decrypted file
// names only, never their keys.
export type SearchHit = Pick<ChatMessage, 'id' | 'room_id' | 'seq' | 'sender_id' | 'sender_name' | 'body' | 'created_at' | 'edited_at' | 'e2ee'> & {
  files?: string[];
  version?: RevisionRecord;
};

const replacesEntry = (e: CopyVersion, old: Entry) => replaces(e, { n: old.n ?? 0, h: old.h ?? '', proven: old.proven ?? e.proven, edited_at: old.edited_at ?? 0 });

/** Whether this device has shown a newer version of the message than the text h was indexed from. */
export function outdated(h: SearchHit, shown: Map<string, RevisionRecord>): boolean {
  return !versionAfter(shown.get(revisionKey(h)), h.version ?? { n: 0, h: '' }, false).show;
}

/** In the hosted app only opened messages are found: an earlier version may have indexed others. */
const shows = (h: SearchHit) => profile !== 'krotri' || h.e2ee?.kind === 'decrypted';

const dbName = (userId: string) => PREFIX + userId;

function req<T>(r: IDBRequest<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    r.onsuccess = () => resolve(r.result);
    r.onerror = () => reject(r.error);
  });
}

function done(tx: IDBTransaction): Promise<void> {
  return new Promise((resolve, reject) => {
    tx.oncomplete = () => resolve();
    tx.onerror = () => reject(tx.error);
    tx.onabort = () => reject(tx.error);
  });
}

function open(userId: string): Promise<IDBDatabase> {
  const r = indexedDB.open(dbName(userId), 2);
  r.onupgradeneeded = (ev) => {
    const db = r.result;
    // Version 2 only adds indexes for paged, newest-first and per-room reads.
    if (ev.oldVersion < 1) {
      db.createObjectStore(META);
      db.createObjectStore(STORE, { keyPath: 'id' }).createIndex('created_at', 'created_at');
    }
    const store = r.transaction!.objectStore(STORE);
    store.createIndex('newest', ['created_at', 'id']);
    store.createIndex('room_newest', ['room_id', 'created_at', 'id']);
  };
  return req(r);
}

async function atRestKey(db: IDBDatabase): Promise<CryptoKey> {
  const found = await req(db.transaction(META).objectStore(META).get('key'));
  if (found instanceof CryptoKey) return found;
  const key = await crypto.subtle.generateKey({ name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt']);
  // Another tab may have stored one first; keep whichever is there.
  const tx = db.transaction(META, 'readwrite');
  const meta = tx.objectStore(META);
  const raced = await req(meta.get('key'));
  if (raced instanceof CryptoKey) return raced;
  meta.put(key, 'key');
  await done(tx);
  return key;
}

export class SearchIndex {
  private closed = false;
  // Writes run one at a time, in call order: a slow batch can never land after a newer edit.
  private writes: Promise<unknown> = Promise.resolve();

  private constructor(
    private readonly db: IDBDatabase,
    private readonly key: CryptoKey,
  ) {
    // Sign-out in any tab deletes the database; let it go at once so the delete completes, and
    // refuse every later read from this connection.
    db.onversionchange = () => this.close();
  }

  static async open(userId: string): Promise<SearchIndex> {
    const db = await open(userId);
    return new SearchIndex(db, await atRestKey(db));
  }

  get isClosed(): boolean {
    return this.closed;
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    this.db.close();
    if (current && currentIndex === this) {
      current = undefined;
      currentIndex = undefined;
      currentUser = '';
    }
  }

  private live(): void {
    if (this.closed) throw new DOMException('The search index was closed', 'InvalidStateError');
  }

  private serial(fn: () => Promise<void>): Promise<void> {
    const run = this.writes.then(fn, fn);
    this.writes = run.catch(() => undefined);
    return run;
  }

  /** Indexes readable messages and drops the entry of any message that is no longer indexable. */
  put(messages: ChatMessage[]): Promise<void> {
    return this.serial(() => this.write(messages));
  }

  private async write(messages: ChatMessage[]): Promise<void> {
    this.live();
    const keep: { version: CopyVersion; entry: Entry }[] = [];
    // A deletion always drops the copy; other unindexable states only drop a copy no newer than them.
    const drop: { id: string; edited_at?: number }[] = [];
    for (const m of messages) {
      // Only text this device has read: never an envelope, a message still waiting for its key or
      // one that failed to decrypt (their body is empty, and e2ee says why). Anything not indexable
      // now (deleted, emptied, unreadable, not yet stored) also loses an earlier copy, so the
      // device never keeps old text it would not index now.
      const unread = m.encoding === 'e2ee_room_v1' && m.e2ee?.kind !== 'decrypted';
      const files = m.files?.map((f) => f.name) ?? [];
      // An older version than one shown says nothing about the copy here, which may be that one.
      if (m.e2ee?.kind === 'failed' && m.e2ee.reason === OLDER && !m.deleted_at) continue;
      if (m.deleted_at || unread || (!m.body.trim() && files.length === 0) || m.encoding === 'system_v1' || m.delivery.kind !== 'synced') {
        drop.push(m.deleted_at ? { id: m.id } : { id: m.id, edited_at: m.edited_at ?? 0 });
        continue;
      }
      const plain: SearchHit = { id: m.id, room_id: m.room_id, seq: m.seq, sender_id: m.sender_id, sender_name: m.sender_name, body: m.body, created_at: m.created_at, edited_at: m.edited_at, ...(m.e2ee ? { e2ee: m.e2ee } : {}), ...(files.length ? { files } : {}) };
      const iv = crypto.getRandomValues(new Uint8Array(12));
      const ct = await crypto.subtle.encrypt({ name: 'AES-GCM', iv }, this.key, new TextEncoder().encode(JSON.stringify(plain)));
      const version = copyVersion(m);
      keep.push({ version, entry: { id: m.id, room_id: m.room_id, created_at: m.created_at, ...version, iv, ct } });
    }
    if (keep.length === 0 && drop.length === 0) return;
    this.live();
    const tx = this.db.transaction(STORE, 'readwrite');
    const store = tx.objectStore(STORE);
    // Tabs share the database: never replace a copy with an older version of the message.
    for (const { version, entry } of keep) {
      const get = store.get(entry.id);
      get.onsuccess = () => {
        const old = get.result as Entry | undefined;
        if (!old || replacesEntry(version, old)) store.put(entry);
      };
    }
    for (const d of drop) {
      if (d.edited_at === undefined) {
        store.delete(d.id);
        continue;
      }
      const v = d.edited_at;
      const get = store.get(d.id);
      get.onsuccess = () => {
        const old = get.result as Entry | undefined;
        if (old && (old.edited_at ?? 0) <= v) store.delete(d.id);
      };
    }
    await done(tx);
    await this.prune();
  }

  /** Drops entries, for messages deleted or edited while their room was not loaded here. */
  remove(ids: string[]): Promise<void> {
    return ids.length === 0 ? Promise.resolve() : this.serial(() => this.drop(ids));
  }

  /**
   * Drops the indexed copies hits came from, but only where the stored copy is still that
   * version: a newer copy written meanwhile (an edit) stays.
   */
  removeStale(hits: SearchHit[]): Promise<void> {
    if (hits.length === 0) return Promise.resolve();
    return this.serial(async () => {
      this.live();
      const tx = this.db.transaction(STORE, 'readwrite');
      const store = tx.objectStore(STORE);
      for (const h of hits) {
        const get = store.get(h.id);
        get.onsuccess = () => {
          const e = get.result as Entry | undefined;
          // An entry from before edited_at was stored has no version to compare: drop it.
          if (e && (e.edited_at === undefined || (e.edited_at === (h.edited_at ?? 0) && (e.n ?? 0) === (h.version?.n ?? 0) && (e.h ?? '') === (h.version?.h ?? '')))) store.delete(h.id);
        };
      }
      await done(tx);
    });
  }

  private async open(e: Entry): Promise<SearchHit> {
    const bytes = await crypto.subtle.decrypt({ name: 'AES-GCM', iv: e.iv }, this.key, e.ct);
    return { ...(JSON.parse(new TextDecoder().decode(bytes)) as SearchHit), version: { n: e.n ?? 0, h: e.h ?? '' } };
  }

  /** What is indexed of the messages this device has since shown a newer version of. */
  async older(shown: Map<string, RevisionRecord>): Promise<SearchHit[]> {
    this.live();
    const store = this.db.transaction(STORE).objectStore(STORE);
    const entries = await Promise.all([...shown.keys()].map((k) => req<Entry | undefined>(store.get(k.slice(k.lastIndexOf(':') + 1)))));
    const hits = await Promise.all(entries.filter((e) => e !== undefined).map((e) => this.open(e)));
    return hits.filter((h) => outdated(h, shown));
  }

  private async drop(ids: string[]): Promise<void> {
    this.live();
    const tx = this.db.transaction(STORE, 'readwrite');
    const store = tx.objectStore(STORE);
    for (const id of ids) store.delete(id);
    await done(tx);
  }

  private async prune(): Promise<void> {
    this.live();
    const tx = this.db.transaction(STORE, 'readwrite');
    const store = tx.objectStore(STORE);
    let extra = (await req(store.count())) - MAX_INDEXED;
    if (extra > 0) {
      await new Promise<void>((resolve, reject) => {
        const cursor = store.index('newest').openCursor();
        cursor.onerror = () => reject(cursor.error);
        cursor.onsuccess = () => {
          const c = cursor.result;
          if (!c || extra <= 0) return resolve();
          c.delete();
          extra--;
          c.continue();
        };
      });
    }
    await done(tx);
  }

  /** Up to `count` entries strictly older than `before`, newest first, in one short transaction. */
  private page(roomId: string | undefined, before: IDBValidKey[] | undefined, count: number): Promise<Entry[]> {
    this.live();
    const index = this.db.transaction(STORE).objectStore(STORE).index(roomId ? 'room_newest' : 'newest');
    let range: IDBKeyRange | undefined;
    if (roomId) range = IDBKeyRange.bound([roomId], before ?? [roomId, []], false, !!before);
    else if (before) range = IDBKeyRange.upperBound(before, true);
    return new Promise((resolve, reject) => {
      const out: Entry[] = [];
      const cursor = index.openCursor(range, 'prev');
      cursor.onerror = () => reject(cursor.error);
      cursor.onsuccess = () => {
        const c = cursor.result;
        if (!c || out.length >= count) return resolve(out);
        out.push(c.value as Entry);
        c.continue();
      };
    });
  }

  /**
   * Newest first: messages whose text or sender contains every word of query. Reads a page at a
   * time, decrypts each page in parallel, and stops at `limit` hits or when `signal` aborts.
   * `verify` vets matches in batches of at most `limit`; a rejected match never takes a place
   * from an older one that is still valid.
   */
  async search(query: string, roomId?: string, limit = 50, signal?: AbortSignal, verify = async (h: SearchHit[]) => h): Promise<SearchHit[]> {
    const words = query.toLowerCase().split(/\s+/).filter(Boolean);
    if (words.length === 0) return [];
    const hits: SearchHit[] = [];
    let pending: SearchHit[] = [];
    // True once `limit` verified hits are in.
    const flush = async () => {
      const batch = pending;
      pending = [];
      for (const h of batch.length ? await verify(batch) : []) if (hits.push(h) >= limit) return true;
      return false;
    };
    let before: IDBValidKey[] | undefined;
    for (;;) {
      signal?.throwIfAborted();
      const entries = await this.page(roomId, before, PAGE);
      if (entries.length === 0) {
        await flush();
        return hits;
      }
      const last = entries[entries.length - 1];
      before = roomId ? [roomId, last.created_at, last.id] : [last.created_at, last.id];
      const plain = await Promise.all(entries.map((e) => this.open(e)));
      for (const m of plain.filter(shows)) {
        const text = [m.body, m.sender_name, ...(m.files ?? [])].join('\n').toLowerCase();
        if (!words.every((w) => text.includes(w))) continue;
        pending.push(m);
        if (pending.length >= limit - hits.length && (await flush())) return hits;
      }
      if (entries.length < PAGE) {
        await flush();
        return hits;
      }
    }
  }
}

/**
 * Reads the messages in stale again, whose indexed text is older than a version this device has
 * shown, and indexes what it gets; answers whether none is left. Which ones those are has
 * nothing to do with what is searched for, so the server learns nothing about a search.
 */
export async function readAgain(index: SearchIndex, stale: SearchHit[], shown: Map<string, RevisionRecord>, read: (h: SearchHit) => Promise<ChatMessage | undefined>, signal: AbortSignal): Promise<boolean> {
  for (const h of stale) {
    signal.throwIfAborted();
    try {
      const m = await read(h);
      await (m ? index.put([m]) : index.removeStale([h]));
    } catch {
      signal.throwIfAborted();
    }
  }
  return (await index.older(shown)).length === 0;
}

/** The server's word on a message: still readable by this user, deleted, or edited since. */
export interface MessageState {
  id: string;
  deleted: boolean;
  edited_at: number;
}

/**
 * Keeps only hits the server still vouches for: the reader can see the message, it is not
 * deleted, and it has not been edited since it was indexed. The rest leave the index. A message
 * changed while this browser was away is never shown from its old copy.
 */
export async function freshHits(index: SearchIndex, hits: SearchHit[], states: (ids: string[]) => Promise<MessageState[]>): Promise<SearchHit[]> {
  if (hits.length === 0) return hits;
  const live = new Map((await states(hits.map((h) => h.id))).map((s) => [s.id, s]));
  const stale: SearchHit[] = [];
  const fresh = hits.filter((h) => {
    const s = live.get(h.id);
    const ok = !!s && !s.deleted && (s.edited_at || 0) === (h.edited_at || 0);
    if (!ok) stale.push(h);
    return ok;
  });
  await index.removeStale(stale).catch(() => undefined);
  return fresh;
}

/**
 * Deletes a user's index. It resolves only once the database is gone; other tabs close their
 * connections on `versionchange`, and a tab that still holds it past the timeout makes it reject.
 */
export function deleteSearchIndex(userId: string): Promise<void> {
  return new Promise((resolve, reject) => {
    const r = indexedDB.deleteDatabase(dbName(userId));
    const timer = setTimeout(() => reject(new Error('The search index is still open in another tab')), DELETE_TIMEOUT_MS);
    r.onsuccess = () => {
      clearTimeout(timer);
      resolve();
    };
    r.onerror = () => {
      clearTimeout(timer);
      reject(r.error ?? new Error('Could not delete the search index'));
    };
  });
}

let current: Promise<SearchIndex> | undefined;
let currentIndex: SearchIndex | undefined;
let currentUser = '';

/** The signed-in user's index, opened once (and reopened after another tab deleted it). */
export function searchIndexFor(userId: string): Promise<SearchIndex> {
  if (!current || currentUser !== userId) {
    currentIndex?.close();
    currentUser = userId;
    const opening: Promise<SearchIndex> = SearchIndex.open(userId).then(
      (i) => {
        if (current === opening) currentIndex = i;
        return i;
      },
      (e: unknown) => {
        if (current === opening) current = undefined;
        throw e;
      },
    );
    current = opening;
  }
  return current;
}

/**
 * Closes the open index and deletes every KyMessages search index in this browser, for sign-out.
 * It rejects if any index could not be deleted, so the caller can tell the user. The signed-in
 * user's goes by name too: Firefox's list can leave out one just being created.
 */
export async function forgetSearchIndex(): Promise<void> {
  const own = currentUser;
  await closeSearchIndex();
  if (typeof indexedDB === 'undefined') return;
  await allDone([own ? deleteSearchIndex(own) : undefined, forgetOtherSearchIndexes(own)]);
}

/** Closes the open index and keeps it: the session only ran out. */
export async function closeSearchIndex(): Promise<void> {
  const opening = current;
  current = undefined;
  currentIndex = undefined;
  currentUser = '';
  await opening?.then((i) => i.close()).catch(() => undefined);
}

/** Deletes every search index in this browser but userId's, who is signing in, and says whether there
 * were any; rejects if one remains. */
export async function forgetOtherSearchIndexes(userId: string): Promise<boolean> {
  if (typeof indexedDB === 'undefined') return false;
  const users = (await indexedDB.databases()).filter((d) => d.name?.startsWith(PREFIX)).map((d) => d.name!.slice(PREFIX.length));
  const others = users.filter((u) => u !== userId);
  await allDone(others.map(deleteSearchIndex));
  return others.length > 0;
}

// A tab that deletes this browser's data tells the others, even one whose WebSocket missed the end:
// somebody signed out, or something ended the session. It names the sign-in that is over: the word can
// come late, to a tab with a new one. The bare word is for tabs of an older version.
const CHANNEL = 'kymessages-session';
export type SessionOver = 'signed-out' | 'ended';

export function announceSignOut(how: SessionOver, signIn: string | undefined): void {
  if (typeof BroadcastChannel === 'undefined') return;
  const ch = new BroadcastChannel(CHANNEL);
  if (signIn) ch.postMessage({ how, signIn });
  ch.postMessage(how);
  ch.close();
}

/** Calls onSignOut when another tab says so of the sign-in this tab runs under; returns the
 * unsubscribe function. */
export function onSignOutElsewhere(onSignOut: (how: SessionOver) => void): () => void {
  if (typeof BroadcastChannel === 'undefined') return () => undefined;
  const ch = new BroadcastChannel(CHANNEL);
  ch.onmessage = (ev: MessageEvent) => {
    const said = ev.data as { how?: unknown; signIn?: unknown } | null;
    if (typeof said?.signIn !== 'string' || said.signIn !== signInOf(ownMark())) return;
    if (said.how === 'signed-out' || said.how === 'ended') onSignOut(said.how);
  };
  return () => ch.close();
}
