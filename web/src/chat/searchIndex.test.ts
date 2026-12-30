import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { OLDER, type RevisionRecord } from '../crypto/records';
import { forgetSearchIndex, freshHits, type MessageState, outdated, readAgain, SearchIndex, type SearchHit, searchIndexFor } from './searchIndex';
import type { ChatMessage } from './types';

const msg = (id: string, room: string, body: string, created: number, extra: Partial<ChatMessage> = {}): ChatMessage => ({
  id, tenant_id: 't', room_id: room, seq: created, sender_id: 'u1', sender_name: 'Ana Lima', encoding: 'plain_v1', body,
  created_at: created, reactions: [], attachments: [], delivery: { kind: 'synced' }, ...extra,
});

afterEach(async () => {
  await forgetSearchIndex();
});

describe('on-device search index', () => {
  it('finds every word, newest first, scoped to a room, and drops deleted messages', async () => {
    const index = await searchIndexFor('u-alice');
    await index.put([
      msg('m1', 'r1', 'Budget review on Friday', 1),
      msg('m2', 'r2', 'The budget sheet is ready', 2),
      msg('m3', 'r1', 'Lunch?', 3),
      msg('m4', 'r1', '', 4),
      msg('m5', 'r1', 'pending budget', 5, { delivery: { kind: 'sending' } as ChatMessage['delivery'] }),
    ]);
    expect((await index.search('budget')).map((h) => h.id)).toEqual(['m2', 'm1']);
    expect((await index.search('BUDGET friday')).map((h) => h.id)).toEqual(['m1']);
    expect((await index.search('budget', 'r2')).map((h) => h.id)).toEqual(['m2']);
    expect((await index.search('ana lima', 'r1')).map((h) => h.id)).toEqual(['m3', 'm1']);
    await index.put([msg('m1', 'r1', 'Budget review on Friday', 1, { deleted_at: 9 })]);
    expect((await index.search('friday')).map((h) => h.id)).toEqual([]);
  });

  it('finds decrypted file names, and keeps names but never file keys', async () => {
    const index = await searchIndexFor('u-alice');
    const file = { attachment_id: 'att_1', key: 'KEYKEYKEY', name: 'Q3-forecast.xlsx' } as NonNullable<ChatMessage['files']>[number];
    await index.put([msg('m1', 'r1', '', 1, { encoding: 'e2ee_room_v1', envelope: '{}', e2ee: { kind: 'decrypted' }, files: [file] })]);
    const hits = await index.search('forecast');
    expect(hits.map((h) => h.id)).toEqual(['m1']);
    expect(hits[0].files).toEqual(['Q3-forecast.xlsx']);
    expect(JSON.stringify(hits)).not.toContain('KEYKEYKEY');
  });

  it('stores only ciphertext at rest and keeps each user apart', async () => {
    const alice = await searchIndexFor('u-alice');
    await alice.put([msg('m1', 'r1', 'quarterly secret plan', 1)]);
    const raw = await new Promise<unknown[]>((resolve) => {
      const r = indexedDB.open('kymessages-search-u-alice');
      r.onsuccess = () => {
        const all = r.result.transaction('messages').objectStore('messages').getAll();
        all.onsuccess = () => {
          r.result.close();
          resolve(all.result);
        };
      };
    });
    expect(raw).toHaveLength(1);
    expect(JSON.stringify(raw)).not.toContain('quarterly');
    const bob = await SearchIndex.open('u-bob');
    expect(await bob.search('quarterly')).toEqual([]);
    bob.close();
  });

  it('indexes decrypted text only, never an envelope or a message it could not open', async () => {
    const index = await searchIndexFor('u-alice');
    const sealed = { encoding: 'e2ee_room_v1' as const, envelope: '{"alg":"megolm.v1","ciphertext":"budgetAAAA"}' };
    await index.put([
      msg('m1', 'r1', 'budget is approved', 1, { ...sealed, e2ee: { kind: 'decrypted' } }),
      msg('m2', 'r1', '', 2, { ...sealed, e2ee: { kind: 'waiting' } }),
      // Even a body left behind by mistake is not indexed until the message is decrypted.
      msg('m3', 'r1', 'budget leak', 3, { ...sealed, e2ee: { kind: 'failed', reason: 'x' } }),
    ]);
    expect((await index.search('budget')).map((h) => h.id)).toEqual(['m1']);
  });

  it('is deleted for every user on sign-out', async () => {
    await (await searchIndexFor('u-alice')).put([msg('m1', 'r1', 'keep me private', 1)]);
    const bob = await SearchIndex.open('u-bob');
    await bob.put([msg('m2', 'r1', 'also private', 1)]);
    bob.close();
    await forgetSearchIndex();
    const names = (await indexedDB.databases()).map((d) => d.name);
    expect(names.filter((n) => n?.startsWith('kymessages-search-'))).toEqual([]);
    expect(await (await searchIndexFor('u-alice')).search('private')).toEqual([]);
  });

  it.each([
    ['leaves it out', () => Promise.resolve([]), undefined],
    ['fails', () => Promise.reject(new DOMException('listing refused', 'UnknownError')), 'listing refused'],
  ])("is deleted by name on sign-out when the browser's list %s", async (_, list, error) => {
    await (await searchIndexFor('u-alice')).put([msg('m1', 'r1', 'keep me private', 1)]);
    const spy = vi.spyOn(indexedDB, 'databases').mockImplementation(list);
    const failed = await forgetSearchIndex().then(() => undefined, (e: Error) => e.message);
    spy.mockRestore();
    expect((await indexedDB.databases()).map((d) => d.name)).not.toContain('kymessages-search-u-alice');
    expect(failed).toBe(error); // others may remain, so sign-out still warns
  });

  it('pages newest first across many entries, scopes by room, and stops when aborted', async () => {
    const index = await searchIndexFor('u-alice');
    const many = Array.from({ length: 450 }, (_, i) => msg(`m${String(i).padStart(3, '0')}`, i % 2 ? 'r1' : 'r2', i === 0 ? 'note oldest' : `note ${i}`, 1000 + i));
    await index.put(many);
    const newest = await index.search('note', undefined, 5);
    expect(newest.map((h) => h.id)).toEqual(['m449', 'm448', 'm447', 'm446', 'm445']);
    // Room-scoped reads use the room index and still cross page boundaries.
    const r2 = await index.search('note', 'r2', 300);
    expect(r2).toHaveLength(225);
    expect(r2.every((h) => h.room_id === 'r2')).toBe(true);
    expect(r2[0].id).toBe('m448');
    expect(r2[224].id).toBe('m000');
    // The oldest entry is found even though every page before it misses.
    expect((await index.search('oldest')).map((h) => h.id)).toEqual(['m000']);
    const abort = new AbortController();
    abort.abort();
    await expect(index.search('note', undefined, 50, abort.signal)).rejects.toThrow();
  });

  it('closes another tab\'s connection on sign-out, which then refuses reads', async () => {
    const mine = await searchIndexFor('u-alice');
    await mine.put([msg('m1', 'r1', 'shared browser secret', 1)]);
    const otherTab = await SearchIndex.open('u-alice');
    expect((await otherTab.search('secret')).map((h) => h.id)).toEqual(['m1']);
    await forgetSearchIndex();
    expect(otherTab.isClosed).toBe(true);
    await expect(otherTab.search('secret')).rejects.toThrow();
    expect((await indexedDB.databases()).map((d) => d.name)).not.toContain('kymessages-search-u-alice');
  });

  it('reports failure when a tab holds the index open and will not let go', async () => {
    await (await searchIndexFor('u-alice')).put([msg('m1', 'r1', 'stuck', 1)]);
    // An old tab without a versionchange handler blocks the delete.
    const stuck = await new Promise<IDBDatabase>((resolve) => {
      const r = indexedDB.open('kymessages-search-u-alice');
      r.onsuccess = () => resolve(r.result);
    });
    await expect(forgetSearchIndex()).rejects.toThrow('still open in another tab');
    stuck.close();
  }, 15_000);

  it('shows only hits the server still vouches for and drops the rest from the index', async () => {
    const index = await searchIndexFor('u-alice');
    await index.put([
      msg('kept', 'r1', 'quarterly plan', 1),
      msg('edited', 'r1', 'quarterly draft', 2, { edited_at: 5 }),
      msg('deleted', 'r1', 'quarterly secret', 3),
      msg('left', 'r2', 'quarterly gossip', 4),
    ]);
    const server: MessageState[] = [
      { id: 'kept', deleted: false, edited_at: 0 },
      { id: 'edited', deleted: false, edited_at: 9 }, // edited again while this browser was away
      { id: 'deleted', deleted: true, edited_at: 0 },
      // 'left': the reader left r2, so the server does not answer for it
    ];
    const asked: string[][] = [];
    const states = async (ids: string[]) => {
      asked.push(ids);
      return server.filter((s) => ids.includes(s.id));
    };
    const hits = await freshHits(index, await index.search('quarterly'), states);
    expect(hits.map((h) => h.id)).toEqual(['kept']);
    expect(asked).toEqual([['left', 'deleted', 'edited', 'kept']]);
    // The stale copies are gone from the device, not just hidden once.
    expect((await index.search('quarterly')).map((h) => h.id)).toEqual(['kept']);
    // If the server cannot be asked, nothing unverified is shown.
    await expect(freshHits(index, await index.search('quarterly'), async () => { throw new Error('offline'); })).rejects.toThrow('offline');
  });

  it('keeps searching past rejected hits until the limit holds only verified ones', async () => {
    const index = await searchIndexFor('u-alice');
    // The newest 55 matches were deleted while this browser was away; 5 older ones are fine.
    await index.put(Array.from({ length: 60 }, (_, i) => msg(`m${i}`, 'r1', 'standup notes', i + 1)));
    const asked: number[] = [];
    const verify = async (h: SearchHit[]) => {
      asked.push(h.length);
      return h.filter((x) => Number(x.id.slice(1)) < 5);
    };
    const hits = await index.search('standup', undefined, 50, undefined, verify);
    expect(hits.map((h) => h.id)).toEqual(['m4', 'm3', 'm2', 'm1', 'm0']);
    // Never more IDs per check than the server accepts (50).
    expect(Math.max(...asked)).toBeLessThanOrEqual(50);
  });

  it('applies writes in call order, so a slow batch never overwrites a newer edit', async () => {
    const index = await searchIndexFor('u-alice');
    const batch = Array.from({ length: 300 }, (_, i) => msg(`m${i}`, 'r1', `filler ${i}`, i + 1));
    batch.push(msg('x', 'r1', 'old wording', 1000));
    const first = index.put(batch); // still encrypting when the edit arrives
    const edit = index.put([msg('x', 'r1', 'new wording', 1000, { edited_at: 2000 })]);
    await Promise.all([first, edit]);
    expect((await index.search('wording')).map((h) => h.body)).toEqual(['new wording']);
  });

  it('keeps a newer copy written while the server was checking the old one', async () => {
    const index = await searchIndexFor('u-alice');
    await index.put([msg('x', 'r1', 'roadmap first draft', 1)]);
    const [old] = await index.search('roadmap');
    // The message is edited and re-indexed while search is still asking about the old copy.
    await index.put([msg('x', 'r1', 'roadmap final', 1, { edited_at: 7 })]);
    const shown = await freshHits(index, [old], async () => [{ id: 'x', deleted: false, edited_at: 7 }]);
    expect(shown).toEqual([]); // the old copy is not shown
    expect((await index.search('roadmap')).map((h) => h.body)).toEqual(['roadmap final']);
  });

  it('never lets another tab overwrite a newer edit with an older copy', async () => {
    const tabA = await SearchIndex.open('u-alice');
    const tabB = await SearchIndex.open('u-alice');
    await tabB.put([msg('x', 'r1', 'budget final', 1, { edited_at: 9 })]);
    // Tab A loaded the message before the edit and writes its batch afterwards.
    await tabA.put([msg('x', 'r1', 'budget draft', 1)]);
    expect((await tabA.search('budget')).map((h) => h.body)).toEqual(['budget final']);
    tabA.close();
    tabB.close();
  });

  it('never lets another tab drop a newer edit for an older unindexable copy', async () => {
    const tabA = await SearchIndex.open('u-alice');
    const tabB = await SearchIndex.open('u-alice');
    await tabB.put([msg('x', 'r1', 'roadmap final', 1, { edited_at: 9 })]);
    // Tab A still holds the message from before the edit, unreadable (empty) at the time.
    await tabA.put([msg('x', 'r1', '', 1)]);
    expect((await tabA.search('roadmap')).map((h) => h.body)).toEqual(['roadmap final']);
    // A deletion still removes it whatever the version.
    await tabA.put([msg('x', 'r1', '', 1, { deleted_at: 10 })]);
    expect(await tabA.search('roadmap')).toEqual([]);
    tabA.close();
    tabB.close();
  });

  it('drops an earlier copy when a message stops being indexable without being deleted', async () => {
    const index = await searchIndexFor('u-alice');
    await index.put([msg('m1', 'r1', 'readable secret', 1), msg('m2', 'r1', 'another secret', 2), msg('m3', 'r1', 'third secret', 3)]);
    expect((await index.search('secret')).map((h) => h.id)).toEqual(['m3', 'm2', 'm1']);
    await index.put([
      msg('m1', 'r1', '', 1), // emptied, e.g. a decrypt that now fails
      msg('m2', 'r1', 'another secret', 2, { encoding: 'system_v1' }),
      msg('m3', 'r1', 'third secret', 3, { delivery: { kind: 'sending' } as ChatMessage['delivery'] }),
    ]);
    expect(await index.search('secret')).toEqual([]);
  });

  // Versions of an edited message (spec §4): what the server says of an edit's time decides nothing.
  const version = (id: string, n: number, body: string, extra: Partial<ChatMessage> = {}) =>
    msg(id, 'r1', body, 1, { encoding: 'e2ee_room_v1', e2ee: { kind: 'decrypted' }, ...(n ? { revision: n, revisionHash: `h${n}` } : {}), ...extra });
  const shown = (...list: [string, number, string?][]) => new Map<string, RevisionRecord>(list.map(([id, n, sender = 'u1']) => [`rev:r1:${sender}:${id}`, { n, h: `h${n}` }]));
  const text = async (index: SearchIndex) => (await index.search('plan')).map((h) => h.body);

  it('keeps the newest version, whatever time the server gives an older one', async () => {
    const index = await searchIndexFor('u-alice');
    await index.put([version('x', 2, 'plan two', { edited_at: 5 })]);
    await index.put([version('x', 1, 'plan one', { edited_at: 9 }), version('x', 0, 'plan zero', { edited_at: 9 })]);
    expect(await text(index)).toEqual(['plan two']);
    await index.put([version('x', 3, 'plan three', { edited_at: 1 })]);
    expect(await text(index)).toEqual(['plan three']);
    // One whose sender could not be checked never takes the place of one that was, however new.
    const unverified = { e2ee: { kind: 'decrypted', trust: 'unverified' } } as const;
    await index.put([version('x', 9, 'plan nine', unverified)]);
    expect(await text(index)).toEqual(['plan three']);
    await index.put([version('x', 9, 'plan nine', { e2ee: { kind: 'decrypted', trust: 'backup-unproven' } })]);
    expect(await text(index)).toEqual(['plan three']);
    await index.put([version('y', 9, 'plan of y nine', unverified)]);
    await index.put([version('y', 1, 'plan of y')]);
    expect(await text(index)).toEqual(['plan of y', 'plan three']);
    // The refused older version the server sends says nothing about the copy here.
    await index.put([version('x', 0, '', { edited_at: 99, e2ee: { kind: 'failed', reason: OLDER } })]);
    expect(await text(index)).toEqual(['plan of y', 'plan three']);
  });

  it('knows which texts are older than what this device has shown, also from before versions', async () => {
    const index = await searchIndexFor('u-alice');
    await index.put([version('x', 1, 'plan one'), version('y', 2, 'plan two'), version('z', 0, 'plan zero'), version('old', 0, 'plan of old', { edited_at: 3 })]);
    // An entry as the version before this one stored it.
    const db = (index as unknown as { db: IDBDatabase }).db;
    const store = db.transaction('messages', 'readwrite').objectStore('messages');
    const get = store.get('old');
    await new Promise<void>((resolve) => { get.onsuccess = () => { const { n: _n, h: _h, proven: _p, ...before } = get.result as Record<string, unknown>; store.put(before).onsuccess = () => resolve(); }; });
    const older = async (s: Map<string, RevisionRecord>) => (await index.older(s)).map((h) => h.id).sort();
    expect(await older(shown())).toEqual([]);
    expect(await older(shown(['x', 1], ['y', 1], ['gone', 4]))).toEqual([]);
    expect(await older(shown(['x', 2], ['y', 3], ['z', 1], ['old', 1]))).toEqual(['old', 'x', 'y', 'z']);
    // Two edits with one number: the hash decides. Someone else's edit of the message counts for nothing.
    expect(await older(new Map([['rev:r1:u1:x', { n: 1, h: 'h0' }], ['rev:r1:u1:y', { n: 2, h: 'h3' }]]))).toEqual(['y']);
    expect(await older(shown(['x', 2, 'u2']))).toEqual([]);
    const hits = await index.search('plan');
    expect(hits.filter((h) => outdated(h, shown(['y', 3], ['old', 1]))).map((h) => h.id).sort()).toEqual(['old', 'y']);
    // An old entry takes a newer text as before, by its time.
    await index.put([version('old', 0, 'plan of old, stale copy')]);
    expect(await index.search('stale copy')).toEqual([]);
    await index.put([version('old', 0, 'plan of old, edited', { edited_at: 4 })]);
    expect((await index.search('edited')).map((h) => h.id)).toEqual(['old']);
  });

  const vectors = JSON.parse(readFileSync('../agent-skill/tests/edit_versions.json', 'utf8')) as { index: { name: string; held: { revision: number; hash: string } | null; kept: { revision: number; hash: string } | null; shown: boolean }[] };
  it.each(vectors.index)('follows the shared vectors: $name', ({ held, kept, shown: may }) => {
    const hit = { ...version('x', 0, 'plan'), files: undefined, ...(held ? { version: { n: held.revision, h: held.hash } } : {}) };
    expect(!outdated(hit, new Map(kept ? [['rev:r1:u1:x', { n: kept.revision, h: kept.hash }]] : []))).toBe(may);
  });

  it('reads an older text again, and says when it could not', async () => {
    const index = await searchIndexFor('u-alice');
    const again = async (read: (h: SearchHit) => Promise<ChatMessage | undefined>, signal = new AbortController().signal) => {
      const s = shown(['x', 2]);
      return readAgain(index, await index.older(s), s, read, signal);
    };
    await index.put([version('x', 1, 'plan one'), version('y', 1, 'plan of y')]);
    expect(await again(async () => { throw new Error('offline'); })).toBe(false);
    // The server still sends the old version, which does not open any more.
    expect(await again(async () => version('x', 0, '', { e2ee: { kind: 'failed', reason: OLDER } }))).toBe(false);
    const stop = new AbortController();
    await expect(again(async () => { stop.abort(new Error('closed')); throw new Error('aborted'); }, stop.signal)).rejects.toThrow('closed');
    const asked: string[] = [];
    expect(await again(async (h) => { asked.push(h.room_id, h.id); return version('x', 2, 'plan two'); })).toBe(true);
    expect(asked).toEqual(['r1', 'x']);
    expect((await text(index)).sort()).toEqual(['plan of y', 'plan two']);
    expect(await again(async () => { throw new Error('nothing left to read'); })).toBe(true);
    // Deleted meanwhile, or no longer readable for this user.
    await index.remove(['x']);
    await index.put([version('x', 1, 'plan one')]);
    expect(await again(async () => undefined)).toBe(true);
    expect(await text(index)).toEqual(['plan of y']);
  });

  it('drops only the very version a hit was', async () => {
    const index = await searchIndexFor('u-alice');
    await index.put([version('x', 1, 'plan one', { edited_at: 5 })]);
    const [old] = await index.search('plan');
    await index.put([version('x', 2, 'plan two', { edited_at: 5 })]);
    await index.removeStale([old]);
    expect(await text(index)).toEqual(['plan two']);
    await index.removeStale(await index.search('plan'));
    expect(await text(index)).toEqual([]);
  });
});
