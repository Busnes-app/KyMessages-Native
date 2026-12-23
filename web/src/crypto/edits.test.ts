import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { CryptoEngine, type RoomInner } from './engine';
import { FakeKeyServer } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { OLDER, versionAfter, type RevisionRecord } from './records';
import { loadPQCFrom } from '../pqc/index';
import { deleteCryptoStores, openCryptoStore } from './store';

// Spec §4, versions of an edited message.
beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
let server: FakeKeyServer;
let alice: CryptoEngine;
let bob: CryptoEngine;
const opened: CryptoEngine[] = [];
async function open(user: string, store = user): Promise<CryptoEngine> {
  const e = await CryptoEngine.open(user, server.as(user), await openCryptoStore(store));
  opened.push(e);
  return e;
}
beforeEach(async () => {
  server = new FakeKeyServer();
  alice = await open('u_alice');
  await (await alice.prepareIdentity()).commit();
  bob = await open('u_bob');
  await (await bob.prepareIdentity()).commit();
  server.join('r1', 'u_alice', 'u_bob');
});
afterEach(async () => {
  for (const e of opened.splice(0)) e.close();
  await deleteCryptoStores();
});
const at = (body: string) => ({ id: 'm1', room_id: 'r1', sender_id: 'u_alice', body });
async function read(e: CryptoEngine, body: string) {
  const r = await e.decrypt(at(body));
  return r.state === 'decrypted' ? r.inner.body : r.state === 'failed' ? r.reason : r.state;
}
const seal = (e: CryptoEngine, inner: Omit<RoomInner, 'room_id'>) => e.encrypt('r1', inner);
const edit = (e: CryptoEngine, body: string, revision?: number) => seal(e, { type: 'edit', body, message_id: 'm1', revision });
const revision = async (e: CryptoEngine, body: string) => {
  const r = await e.decrypt(at(body));
  return r.state === 'decrypted' ? r.inner.revision : r;
};
/** An edit as a client from before revisions seals it. */
async function unnumbered(e: CryptoEngine, body: string): Promise<string> {
  const own = e as unknown as { nextRevision(): Promise<number | undefined> };
  own.nextRevision = async () => undefined;
  try {
    return await edit(e, body);
  } finally {
    delete (own as Partial<typeof own>).nextRevision;
  }
}

interface Kept { revision: number; hash: string }
const shared = JSON.parse(readFileSync('../agent-skill/tests/edit_versions.json', 'utf8')) as {
  hashes: { ciphertext: string; sha256: string }[];
  revisions: { json: string; valid: boolean }[];
  next: { kept: number | null; shown: number; next: number | null }[];
  sequences: { name: string; steps: { revision?: number; hash: string; proven: boolean; shown: boolean; kept: Kept | null }[] }[];
};

describe('versions of an edited message', () => {
  it.each(shared.sequences)('follows the shared vectors: $name', ({ steps }) => {
    let kept: RevisionRecord | undefined;
    for (const s of steps) {
      const r = versionAfter(kept, { n: s.revision ?? 0, h: s.hash }, s.proven);
      expect({ shown: r.show, kept: r.kept ? { revision: r.kept.n, hash: r.kept.h } : null }).toEqual({ shown: s.shown, kept: s.kept });
      kept = r.kept;
    }
  });

  it('reads, counts and hashes as the shared vectors do', async () => {
    const own = alice as unknown as { nextRevision(i: object): Promise<unknown>; store: { write(w: [string, unknown][], d?: string[]): Promise<void> }; newestVersion(m: { id: string; sender_id: string }, n: number, c: string, p: boolean): Promise<boolean> };
    for (const { kept, shown, next } of shared.next) {
      await own.store.write(kept === null ? [] : [['rev:u_alice:m1', { n: kept, h: '' }]], kept === null ? ['rev:u_alice:m1'] : []);
      const got = own.nextRevision({ message_id: 'm1', revision: shown + 1 });
      if (next === null) await expect(got).rejects.toThrow(/cannot be edited any more/);
      else expect(await got).toBe(next);
    }
    await own.store.write([], ['rev:u_alice:m1']);
    for (const { json, valid } of shared.revisions) {
      const real = own.nextRevision;
      own.nextRevision = async () => JSON.parse(json) as unknown;
      const sealed = await edit(alice, 'x');
      own.nextRevision = real;
      expect([json, await read(alice, sealed)]).toEqual([json, valid ? 'x' : 'This message is damaged.']);
    }
    for (const [i, { ciphertext, sha256 }] of shared.hashes.entries()) {
      expect(await own.newestVersion({ id: `h${i}`, sender_id: 'u_bob' }, 1, ciphertext, true)).toBe(true);
      expect(await (alice as unknown as { store: { get(k: string): Promise<unknown> } }).store.get(`rev:u_bob:h${i}`)).toEqual({ n: 1, h: sha256 });
    }
  });

  it('numbers each edit past the newest version its device has shown', async () => {
    const v1 = await edit(alice, 'v1', 1);
    expect(await revision(alice, v1)).toBe(1);
    // The caller's own view is behind what this device has shown.
    expect(await revision(alice, await edit(alice, 'v2', 1))).toBe(2);
    // And the other way round: the message shown is ahead (one this device could not check).
    expect(await revision(alice, await edit(alice, 'v9', 9))).toBe(9);
    // Only an edit has one.
    const text = await seal(alice, { type: 'text', body: 'hi' });
    expect(await alice.decrypt({ ...at(text), id: 'm2' })).toMatchObject({ inner: { type: 'text' } });
    expect(await alice.decrypt({ ...at(text), id: 'm2' })).not.toHaveProperty('inner.revision');
  });

  it('never shows an older version than one it has shown, also after a reload', async () => {
    const v = [await seal(alice, { type: 'text', body: 'v0' })];
    for (const body of ['v1', 'v2']) {
      v.push(await edit(alice, body));
      expect(await read(alice, v.at(-1)!)).toBe(body);
    }
    await bob.receive();
    for (const i of [0, 1, 2]) expect(await read(bob, v[i])).toBe(`v${i}`);
    expect([await read(bob, v[1]), await read(bob, v[0]), await read(bob, v[2])]).toEqual([OLDER, OLDER, 'v2']);
    expect(await bob.wasEdited(at(v[0]))).toBe(true);
    bob.close();
    bob = await open('u_bob');
    expect([await read(bob, v[1]), await read(bob, v[0]), await read(bob, v[2])]).toEqual([OLDER, OLDER, 'v2']);
    // The first envelope still opens as what holds the files, and another message is not affected.
    expect(await bob.decrypt(at(v[0]), () => undefined)).toMatchObject({ state: 'decrypted' });
    expect(await bob.wasEdited({ ...at(v[0]), id: 'm2' })).toBe(false);
  });

  it('picks the same one of two edits with one number, in whichever order they come', async () => {
    const [a, b] = [await edit(alice, 'a', 1), await edit(alice, 'b', 1)];
    await bob.receive();
    const carol = await open('u_carol');
    await (await carol.prepareIdentity()).commit();
    server.join('r1', 'u_carol');
    const [c, d] = [await edit(alice, 'c', 1), await edit(alice, 'd', 1)];
    await Promise.all([bob.receive(), carol.receive()]);
    const last = async (e: CryptoEngine, list: string[]) => {
      for (const x of list) await read(e, x);
      const shown = [];
      for (const x of list) shown.push(await read(e, x));
      return shown.filter((x) => x !== OLDER);
    };
    const won = await last(bob, [c, d]);
    expect(won).toHaveLength(1);
    expect(await last(carol, [d, c])).toEqual(won);
    // Fixed: the greater SHA-256 of the ciphertext bytes.
    const hash = async (x: string) => Buffer.from(await crypto.subtle.digest('SHA-256', Buffer.from(JSON.parse(x).ciphertext, 'base64'))).toString('hex');
    expect(won).toEqual([(await hash(c)) > (await hash(d)) ? 'c' : 'd']);
    expect(a).not.toBe(b);
  });

  it('shows edits without a number as before, until a numbered one was shown', async () => {
    const [v0, old1, old2] = [await seal(alice, { type: 'text', body: 'v0' }), await unnumbered(alice, 'old1'), await unnumbered(alice, 'old2')];
    await bob.receive();
    expect([await read(bob, old2), await read(bob, old1), await read(bob, v0), await read(bob, old2)]).toEqual(['old2', 'old1', 'v0', 'old2']);
    const v1 = await edit(alice, 'v1');
    expect(await revision(bob, v1)).toBe(1);
    expect(await read(bob, old2)).toBe(OLDER);
  });

  it('counts only its own sender\'s versions of a message', async () => {
    const carol = await open('u_carol');
    await (await carol.prepareIdentity()).commit();
    server.join('r1', 'u_carol');
    const v1 = await edit(alice, 'v1', 1);
    const other = { ...at(await edit(carol, 'c', 9)), sender_id: 'u_carol' }; // the same message ID
    await Promise.all([bob.receive(), alice.receive()]);
    for (const e of [alice, bob]) {
      expect(await e.decrypt(other)).toMatchObject({ inner: { body: 'c', revision: 9 } });
      expect(await read(e, v1)).toBe('v1');
    }
    expect(await revision(alice, await edit(alice, 'v2', 1))).toBe(2);
    expect(await bob.wasEdited({ ...at(v1), sender_id: 'u_dora' })).toBe(false);
  });

  it('refuses a number on a message that is no edit, and none past the last', async () => {
    expect(await read(alice, await seal(alice, { type: 'text', body: 'x', revision: 3 }))).toBe('This message is damaged.');
    await expect(edit(alice, 'x', 2 ** 53)).rejects.toThrow(/cannot be edited any more/);
  });

  it('lets a version it cannot prove raise nothing', async () => {
    const v1 = await edit(alice, 'v1', 1);
    const v5 = await edit(alice, 'v5', 5);
    await bob.receive();
    // The session of v5 as one whose sender could not be checked.
    const store = (bob as unknown as { store: { list(p: string): Promise<[string, { verified?: boolean }][]>; write(w: [string, unknown][]): Promise<void> } }).store;
    const rows = await store.list('in:');
    await store.write(rows.map(([k, r]) => [k, { ...r, verified: false }]));
    expect(await read(bob, v5)).toBe('v5');
    await store.write(rows);
    expect(await read(bob, v1)).toBe('v1');
    expect(await read(bob, v5)).toBe('v5');
    await store.write(rows.map(([k, r]) => [k, { ...r, verified: false }]));
    expect(await read(bob, v1)).toBe(OLDER);
  });
});
