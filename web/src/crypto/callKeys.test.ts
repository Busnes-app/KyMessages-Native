import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { CALL_KEY_TYPE, CryptoEngine, NotVerified, OLD_CALL_CLIENT, type CallKey } from './engine';
import { FakeKeyServer } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { deleteCryptoStores, openCryptoStore } from './store';
import { loadPQCFrom, pqc, type CallKeyRef } from '../pqc/index';

beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});

const opened: CryptoEngine[] = [];
afterEach(async () => {
  vi.restoreAllMocks();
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

// KM-1 (H1): a call key travels only as kymessages.call_key.v3 (v2 before E6 PR 2), sealed to the recipient device's
// X-Wing key inside Olm and bound to both ends, the room, the call and the generation.
describe('post-quantum call keys (call_key.v3)', () => {
  it('seals the key to the recipient’s X-Wing key: its Olm keys alone do not open it', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    const seal = vi.spyOn(pqc, 'callKeySeal');
    const sealed = await alice.sealCallKey(to(bob), key(3));
    expect(seal).toHaveBeenCalledWith(bob.xwing, { sender_user: 'u_alice', sender_device: alice.deviceId, sender_key: alice.curve25519,
      recipient_user: 'u_bob', recipient_device: bob.deviceId, room_id: 'r1', call_id: 'call_1', generation: 3 }, key(3).key);
    // All of Bob's Olm state but not his X-Wing key, as after a later break of X25519.
    const store = await openCryptoStore('u_bob');
    await store.write([], ['xwing']);
    store.close();
    await expect(bob.openCallKey('u_alice', sealed!)).rejects.toThrow(/does not open/);
  });

  it('gives a device listed without its X-Wing key, or with another, no call key', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    const rec = server.devices.get('u_bob')!.get(bob.deviceId)!;
    delete rec.xwing_key;
    expect(await alice.sealCallKey(to(bob), key())).toBeUndefined();
    rec.xwing_key = pqc.xwingGenerate().public;
    expect(await alice.sealCallKey(to(bob), key())).toBeUndefined();
  });

  it('refuses a classical call_key.v1', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    const stringify = JSON.stringify;
    vi.spyOn(JSON, 'stringify').mockImplementation((v: unknown, ...rest: unknown[]) => {
      const p = v as { type?: string; content?: Record<string, unknown> };
      if (p?.type === 'kymessages.call_key.v3' && p.content) {
        const { sealed_key: _, ...content } = p.content;
        v = { ...p, type: 'kymessages.call_key.v1', content: { ...content, key: key(3).key } };
      }
      return stringify(v, ...(rest as [undefined]));
    });
    const sealed = await alice.sealCallKey(to(bob), key(3));
    vi.mocked(JSON.stringify).mockRestore();
    await expect(bob.openCallKey('u_alice', sealed!)).rejects.toThrow(/addressed elsewhere/);
  });

  // E6 PR 2: v2 keys are for PR 1's frame format. Refused with a reason the call screen shows.
  it('refuses a PR 1 client\'s call_key.v2, saying it needs updating', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    const stringify = JSON.stringify;
    vi.spyOn(JSON, 'stringify').mockImplementation((v: unknown, ...rest: unknown[]) => {
      const p = v as { type?: string };
      if (p?.type === CALL_KEY_TYPE) v = { ...p, type: 'kymessages.call_key.v2' };
      return stringify(v, ...(rest as [undefined]));
    });
    const sealed = await alice.sealCallKey(to(bob), key(3));
    vi.mocked(JSON.stringify).mockRestore();
    await expect(bob.openCallKey('u_alice', sealed!)).rejects.toThrow(OLD_CALL_CLIENT);
  });

  it('refuses a key sealed for another call, generation or room', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    const real = pqc.callKeySeal;
    for (const moved of [{ call_id: 'call_2' }, { generation: 4 }, { room_id: 'r2' }] as Partial<CallKeyRef>[]) {
      const seal = vi.spyOn(pqc, 'callKeySeal').mockImplementation((x, r, k) => real(x, { ...r, ...moved }, k));
      const sealed = await alice.sealCallKey(to(bob), key(3));
      seal.mockRestore();
      await expect(bob.openCallKey('u_alice', sealed!)).rejects.toThrow(/does not open/);
    }
  });
});
