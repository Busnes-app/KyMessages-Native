import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, describe, expect, it } from 'vitest';
import { CryptoEngine, NotVerified, type CallKey } from './engine';
import { FakeKeyServer } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { deleteCryptoStores, openCryptoStore } from './store';
import { loadPQCFrom } from '../pqc/index';

beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});

const opened: CryptoEngine[] = [];
afterEach(async () => {
  for (const e of opened.splice(0)) e.close();
  await deleteCryptoStores();
});

async function open(server: FakeKeyServer, userId: string, storeName = userId): Promise<CryptoEngine> {
  const e = await CryptoEngine.open(userId, server.as(userId), await openCryptoStore(storeName));
  opened.push(e);
  return e;
}

async function firstDevice(server: FakeKeyServer, userId: string, storeName = userId): Promise<[CryptoEngine, string]> {
  const e = await open(server, userId, storeName);
  const p = await e.prepareIdentity();
  await p.commit();
  return [e, p.recoveryKey];
}

const key = (generation = 1): CallKey => ({ room_id: 'r1', call_id: 'call_1', generation, key: btoa(String.fromCharCode(...new Uint8Array(32).fill(generation))).replace(/=+$/, ''), gone: ['p_gone'] });
const to = (e: CryptoEngine) => ({ user_id: e.userId, device_id: e.deviceId });

// E6 (spec §7, §8): a call key goes over Olm only to a device on its user's final signed list,
// and is accepted only from a current such device, by the same trust decision as room keys.
describe('call keys over Olm', () => {
  it('reaches the named verified device, once, and only as from its real sender', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    await firstDevice(server, 'u_carol');
    const sealed = await alice.sealCallKey(to(bob), key(3));
    expect(sealed).toBeDefined();
    expect(sealed).not.toContain(key(3).key);
    // The server relabels it as another member's: refused.
    await expect(bob.openCallKey('u_carol', sealed!)).rejects.toThrow(/unverified device/);
    expect(await bob.openCallKey('u_alice', sealed!)).toEqual(key(3));
    // Replayed by the server: the Olm message key is spent.
    await expect(bob.openCallKey('u_alice', sealed!)).rejects.toThrow();
    // The same sender's next key opens on the established session.
    expect(await bob.openCallKey('u_alice', (await alice.sealCallKey(to(bob), key(4)))!)).toEqual(key(4));
  });

  it('goes to no unverified or delisted device, and is refused from one', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const laptop = await open(server, 'u_bob', 'bob_laptop');
    // Signed in but not verified: not a recipient, and it cannot send one either.
    expect(await alice.sealCallKey(to(laptop), key())).toBeUndefined();
    await expect(laptop.sealCallKey(to(alice), key())).rejects.toBeInstanceOf(NotVerified);

    await laptop.restoreIdentity(rk);
    const early = await laptop.sealCallKey(to(alice), key());
    expect(early).toBeDefined();
    expect(await alice.sealCallKey(to(laptop), key())).toBeDefined();

    // The laptop signs out: off the signed list. It gets nothing new, and a key it sealed while
    // listed is refused (a call is live: there is no send-time fallback).
    await laptop.delistDevices([laptop.deviceId]);
    expect(await alice.sealCallKey(to(laptop), key(2))).toBeUndefined();
    await expect(alice.openCallKey('u_bob', early!)).rejects.toThrow(/unverified device/);
    expect(await alice.sealCallKey(to(bob), key(2))).toBeDefined();
  });

  it('refuses a key whose departed-peer list is malformed', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    for (const gone of [Array.from({ length: 65 }, (_, i) => `p_${i}`), ['x'.repeat(65)], [7], 'p_gone']) {
      const sealed = await alice.sealCallKey(to(bob), { ...key(), gone } as unknown as CallKey);
      await expect(bob.openCallKey('u_alice', sealed!)).rejects.toThrow(/Malformed/);
    }
  });

  it('refuses a key sealed for another device of the same user', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const laptop = await open(server, 'u_bob', 'bob_laptop');
    await laptop.restoreIdentity(rk);
    const forLaptop = await alice.sealCallKey(to(laptop), key());
    await expect(bob.openCallKey('u_alice', forLaptop!)).rejects.toThrow();
  });
});
