import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { CryptoEngine, KEY_SAVE_MS } from './engine';
import { FakeKeyServer } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { Transient } from './records';
import { deleteCryptoStores, openCryptoStore, type CryptoStore } from './store';
import { loadPQCFrom } from '../pqc/index';

// A page may close as soon as a message shows, or is sent: its key is in the key backup by then, or
// still queued in this browser (engine.ts keySaved).
beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
type Api = ReturnType<FakeKeyServer['as']>;
interface Device { e: CryptoEngine; store: CryptoStore; api: Api }
let server: FakeKeyServer;
let alice: Device;
let bob: Device;
const open: { close(): void }[] = [];
async function person(user: string): Promise<Device> {
  const api = server.as(user);
  const e = await CryptoEngine.open(user, api, await openCryptoStore(user));
  const store = await openCryptoStore(user);
  open.push(e, store);
  await (await e.prepareIdentity()).commit();
  return { e, store, api };
}
beforeEach(async () => {
  server = new FakeKeyServer();
  alice = await person('u_alice');
  bob = await person('u_bob');
  server.join('r', 'u_alice', 'u_bob');
});
afterEach(async () => {
  for (const o of open.splice(0)) o.close();
  await deleteCryptoStores();
});
const hello = () => alice.e.encrypt('r', { type: 'text', body: 'hello' });
const at = (body: string) => ({ id: 'm1', room_id: 'r', sender_id: 'u_alice', body });
const session = (body: string) => (JSON.parse(body) as { session_id: string }).session_id;
/** Runs fn with every upload to the key backup of d as put answers it; `landed` lists what got there. */
function uploads(d: Device, put: (send: () => Promise<{ refused: number[] }>) => Promise<{ refused: number[] }>) {
  const landed: string[] = [];
  const real = d.api.putBackup;
  d.api.putBackup = (v, g, sessions, s) => put(async () => {
    const res = await real(v, g, sessions, s);
    landed.push(...sessions.map((x) => x.session_id));
    return res;
  });
  return landed;
}
const later = (ms: number) => new Promise((r) => setTimeout(r, ms));
const queued = async (d: Device) => (await d.store.list('bq:')).length;

describe('a new message key', () => {
  it('is in the key backup when a received message shows', async () => {
    const m = await hello();
    const landed = uploads(bob, async (send) => { await later(50); return send(); });
    await bob.e.receive();
    expect(landed).toEqual([]);
    expect(await bob.e.decrypt(at(m))).toMatchObject({ state: 'decrypted' });
    expect(landed).toEqual([session(m)]);
    expect(await queued(bob)).toBe(0);
  });

  it('is in the key backup when the first message of a session is ready to send', async () => {
    const landed = uploads(alice, async (send) => { await later(50); return send(); });
    const m = await hello();
    expect(landed).toEqual([session(m)]);
    // The next one has no new key, so no upload either.
    expect(session(await hello())).toBe(session(m));
    expect(landed).toHaveLength(1);
  });

  it('is waited for in full after a slow key share, which holds the lock longer than the wait', async () => {
    const landed = uploads(alice, async (send) => { await later(50); return send(); });
    const { sendToDevice } = alice.api;
    alice.api.sendToDevice = async (...a) => { await later(KEY_SAVE_MS + 300); return sendToDevice(...a); };
    const m = await hello();
    expect(landed).toEqual([session(m)]);
  });

  it('is waited for in full after a slow mailbox read', async () => {
    const m = await hello();
    const landed = uploads(bob, async (send) => { await later(50); return send(); });
    const { ack } = bob.api;
    bob.api.ack = async (...a) => { await later(KEY_SAVE_MS + 300); return ack(...a); };
    // The app opens a message when its key is announced, before receive() is done.
    const shown = new Promise<[string, string[]]>((r) => {
      bob.e.onKeys(() => void bob.e.decrypt(at(m)).then((o) => r([o.state, [...landed]])));
    });
    await bob.e.receive();
    expect(await shown).toEqual(['decrypted', [session(m)]]);
  });

  it('stays queued when the upload fails, and the message shows at once', async () => {
    const m = await hello();
    uploads(bob, () => Promise.reject(new Transient('busy')));
    await bob.e.receive();
    const began = performance.now();
    expect(await bob.e.decrypt(at(m))).toMatchObject({ state: 'decrypted' });
    expect(performance.now() - began).toBeLessThan(KEY_SAVE_MS / 2);
    expect(await queued(bob)).toBe(1);
  });

  it('stays queued when the newest device list cannot be read, and goes up with the next start', async () => {
    const m = await hello();
    const landed = uploads(bob, (send) => send());
    const { getMaster, roomMembers } = bob.api;
    // The last thing asked before the key is stored.
    bob.api.roomMembers = async (id) => {
      const members = await roomMembers(id);
      bob.api.getMaster = () => Promise.reject(new Transient('busy'));
      return members;
    };
    await bob.e.receive();
    expect(await bob.e.decrypt(at(m))).toMatchObject({ state: 'decrypted' });
    expect([landed.length, await queued(bob)]).toEqual([0, 1]);
    bob.api.getMaster = getMaster;
    bob.e.close();
    const again = await CryptoEngine.open('u_bob', bob.api, await openCryptoStore('u_bob'));
    open.push(again);
    await again.resumeWork();
    expect(landed).toEqual([session(m)]);
    expect(await queued(bob)).toBe(0);
  });

  it('holds a message back for a limited time when the server does not answer', async () => {
    const m = await hello();
    let answer = () => {};
    const landed = uploads(bob, async (send) => { await new Promise<void>((r) => { answer = r; }); return send(); });
    await bob.e.receive();
    const began = performance.now();
    const shown = bob.e.decrypt(at(m));
    expect(await Promise.race([shown, later(KEY_SAVE_MS / 2).then(() => 'held')])).toBe('held');
    expect(await shown).toMatchObject({ state: 'decrypted' });
    expect(performance.now() - began).toBeLessThan(KEY_SAVE_MS + 1000);
    expect([landed.length, await queued(bob)]).toEqual([0, 1]);
    // The wait is over for good: the next look does not start it again.
    const again = performance.now();
    await bob.e.decrypt(at(m));
    expect(performance.now() - again).toBeLessThan(KEY_SAVE_MS / 2);
    answer();
    await expect.poll(() => landed).toEqual([session(m)]);
  });
});
