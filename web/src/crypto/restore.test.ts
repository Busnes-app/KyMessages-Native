// What the user's devices and colleagues do after the server was restored from a backup.
import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { botDeviceCode, CryptoEngine, type KeyServer } from './engine';
import { FakeKeyServer, TENANT } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { deleteCryptoStores, openCryptoStore } from './store';
import { loadPQCFrom, pqc } from '../pqc/index';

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

async function open(server: FakeKeyServer, userId: string, storeName = userId, api: KeyServer = server.as(userId)): Promise<CryptoEngine> {
  const e = await CryptoEngine.open(userId, api, await openCryptoStore(storeName));
  opened.push(e);
  return e;
}

async function firstDevice(server: FakeKeyServer, userId: string, api?: KeyServer): Promise<[CryptoEngine, string]> {
  const e = await open(server, userId, userId, api);
  const p = await e.prepareIdentity();
  await p.commit();
  return [e, p.recoveryKey];
}

async function verified(server: FakeKeyServer, userId: string, storeName: string, rk: string): Promise<CryptoEngine> {
  const e = await open(server, userId, storeName);
  await e.restoreIdentity(rk);
  return e;
}

let nextId = 1;
async function passes(roomId: string, from: CryptoEngine, ...to: CryptoEngine[]): Promise<string[]> {
  const body = `message ${nextId}`;
  const m = { id: `msg_${nextId++}`, room_id: roomId, sender_id: from.userId, body: await from.encrypt(roomId, { type: 'text', body }) };
  return Promise.all(to.map(async (e) => {
    await e.receive();
    const r = await e.decrypt(m);
    return r.state === 'decrypted' && r.inner.body === body ? 'read' : r.state;
  }));
}

const own = (server: FakeKeyServer, userId = 'u_bob') => server.masters.get(userId)!;
const listed = (server: FakeKeyServer) => [...own(server).device_list!.device_ids].sort();
const ids = (...e: CryptoEngine[]) => e.map((d) => d.deviceId).sort();

describe('after the server was restored from a backup', () => {
  it('goes on: devices, pins and backed up room keys made since the backup are there again', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const [carol] = await firstDevice(server, 'u_carol');
    server.join('r1', 'u_alice', 'u_bob', 'u_carol');
    const backup = server.backup();

    const laptop = await verified(server, 'u_bob', 'bob_laptop', rk);
    await bob.identityStatus();
    expect(await passes('r1', alice, bob, laptop, carol)).toEqual(['read', 'read', 'read']);
    expect(await passes('r1', bob, alice, laptop, carol)).toEqual(['read', 'read', 'read']);
    await vi.waitFor(() => expect(server.backups.get('u_bob')?.size).toBe(2));
    const newest = structuredClone(own(server));

    server.restoreFrom(backup);
    expect(listed(server)).toEqual(ids(bob));
    const signs = vi.spyOn(pqc, 'signDeviceList');
    // The list and the pins come back exactly as they were, before anything new is signed.
    const b = await open(server, 'u_bob');
    expect(await b.identityStatus()).toMatchObject({ state: 'verified' });
    expect(signs).not.toHaveBeenCalled();
    expect(own(server).device_list).toEqual(newest.device_list);
    expect(own(server).pins.counter).toBe(newest.pins.counter);
    // The server has no row for the laptop, which starts as a new device with the identity it holds
    // (chat/e2ee.ts does this on the server's 404).
    await CryptoEngine.resetDevice('u_bob', laptop.deviceId, await openCryptoStore('bob_laptop'));
    const again = await open(server, 'u_bob', 'bob_laptop');
    const [a, c] = [await open(server, 'u_alice'), await open(server, 'u_carol')];
    for (const e of [again, a, c]) expect(await e.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed(server)).toEqual(ids(bob, laptop, again));
    expect(own(server).device_list!.epoch).toBeGreaterThan(newest.device_list!.epoch + 1000);
    expect(await passes('r1', a, b, again, c)).toEqual(['read', 'read', 'read']);
    expect(await passes('r1', b, a, again, c)).toEqual(['read', 'read', 'read']);
    await b.resumeWork();
    expect(server.backups.get('u_bob')!.size).toBeGreaterThanOrEqual(2);
    for (const e of [a, b, c]) {
      expect(await e.identityChanges()).toEqual([]);
      expect(await e.changedMembers('r1')).toEqual([]);
    }

    // Restored once more from the same backup.
    const last = structuredClone(own(server).device_list!);
    server.restoreFrom(backup, 1000);
    expect(await b.identityStatus()).toMatchObject({ state: 'verified' });
    expect(own(server).device_list).toEqual(last);
    expect(await passes('r1', a, b)).toEqual(['read']);
  }, 40_000);

  it('takes a device off again that was signed out since the backup, and leaves the others', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    const laptop = await verified(server, 'u_bob', 'bob_laptop', rk);
    server.join('r1', 'u_alice', 'u_bob');
    await phone.identityStatus();
    await bob.identityStatus();
    expect(await passes('r1', alice, bob, laptop)).toEqual(['read', 'read']);
    const backup = server.backup();
    await laptop.delistDevices([laptop.deviceId]);
    const tablet = await verified(server, 'u_bob', 'bob_tablet', rk);
    await bob.identityStatus();
    await alice.encrypt('r1', { type: 'text', body: 'sees the newest list' });

    // The phone knows of neither change, and a new device makes it sign first.
    server.restoreFrom({ ...backup, devices: server.backup().devices });
    const desk = await verified(server, 'u_bob', 'bob_desk', rk);
    expect(listed(server)).toEqual(ids(bob, phone, laptop, desk));
    await laptop.publishKeys();
    // Colleagues send nothing to the laptop, which they saw taken off.
    expect(await passes('r1', alice, bob, laptop)).toEqual(['read', 'waiting']);
    await bob.identityStatus();
    expect(listed(server)).toEqual(ids(bob, phone, desk));
    // The tablet's place was lost, not taken away: it lists itself again and stays.
    await tablet.identityStatus();
    for (const e of [bob, phone, desk]) await e.identityStatus();
    expect(listed(server)).toEqual(ids(bob, phone, desk, tablet));
  }, 40_000);

  it('puts an identity back that was made or reset since the backup, and at the next sign-in when this one is too old', async () => {
    const server = new FakeKeyServer();
    const api = server.as('u_bob');
    const [bob] = await firstDevice(server, 'u_bob', api);
    const first = server.backup();
    const [alice] = await firstDevice(server, 'u_alice');
    server.join('r1', 'u_alice', 'u_bob');
    const p = await bob.prepareIdentity(true);
    await p.commit();
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(await passes('r1', bob, alice)).toEqual(['read']);
    const newest = structuredClone(own(server));

    const putMaster = api.putMaster;
    for (const lost of [first, { ...first, masters: new Map() }]) {
      server.restoreFrom({ ...lost, devices: server.backup().devices });
      if (lost === first) {
        api.putMaster = async () => { throw new Error('403 sign in again'); };
        expect(await bob.identityStatus()).toMatchObject({ state: 'unverified', quarantined: true });
        api.putMaster = putMaster;
        expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
        expect(own(server)).toMatchObject({ version: 2, master_key: newest.master_key, recovery: newest.recovery, device_list: newest.device_list, pins: newest.pins });
        await bob.resumeWork();
        expect(server.backups.get('u_bob')?.size).toBe(1);
        // The same recovery key verifies another device.
        await verified(server, 'u_bob', 'bob_tablet', p.recoveryKey);
      } else {
        // A server that lost both of them takes no second identity without the first.
        expect(await bob.identityStatus()).toEqual({ state: 'none', quarantined: true });
      }
    }
  }, 40_000);

  it('sets its identity aside when the user made another one meanwhile', async () => {
    const server = new FakeKeyServer();
    const none = server.backup();
    const [bob] = await firstDevice(server, 'u_bob');
    server.restoreFrom({ ...none, devices: server.backup().devices });
    const phone = await open(server, 'u_bob', 'bob_phone');
    await (await phone.prepareIdentity()).commit();
    const now = own(server).master_key;
    expect(await bob.identityStatus()).toMatchObject({ state: 'unverified', quarantined: true });
    expect(own(server).master_key).toBe(now);
  });

  it('puts nothing back over two lists at one number', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const old = structuredClone(own(server).device_list!);
    await verified(server, 'u_bob', 'bob_phone', rk);
    await bob.identityStatus();
    const newest = structuredClone(own(server).device_list!);
    const seed = pqc.recoveryUnwrap(pqc.recoveryParse(rk), 'master-key', TENANT, 'u_bob', own(server).recovery.wrapped_master_key);
    own(server).device_list = { epoch: newest.epoch, device_ids: [bob.deviceId], signature: pqc.signDeviceList(seed, TENANT, 'u_bob', 1, newest.epoch, [bob.deviceId]) };
    expect(await bob.identityStatus()).toMatchObject({ state: 'fork' });
    own(server).device_list = old;
    expect(await bob.identityStatus()).toMatchObject({ state: 'rollback' });
    expect(own(server).device_list).toEqual(old);
  });

  it('gives colleagues the key again when they had not fetched it, at most once a day', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    server.join('r1', 'u_alice', 'u_bob');
    await alice.encrypt('r1', { type: 'text', body: 'bob has not fetched its key' });
    const reads = vi.fn();
    const api = server.as('u_alice');
    const again = await open(server, 'u_alice', 'u_alice', { ...api, getBackup: (...a) => { reads(); return api.getBackup(...a); } });
    const restored = async () => {
      server.restoreFrom(server.backup());
      await bob.publishKeys();
      await again.identityStatus();
      await again.resumeWork();
      return reads.mock.calls.splice(0).length > 0;
    };
    expect(await restored()).toBe(true);
    expect(await passes('r1', again, bob)).toEqual(['read']);
    await again.identityStatus();
    await again.resumeWork();
    expect(reads).not.toHaveBeenCalled();
    // A server that names one restore after the other gets no more out of it.
    expect(await restored()).toBe(false);
    vi.spyOn(Date, 'now').mockReturnValue(Date.now() + 25 * 3_600_000);
    await again.identityStatus();
    await again.resumeWork();
    expect(reads).toHaveBeenCalled();
  }, 20_000);

  it('keeps an identity the user accepted since the backup, over several changes, on all devices', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    let [alice] = await firstDevice(server, 'u_alice');
    server.join('r1', 'u_bob', 'u_alice');
    await bob.encrypt('r1', { type: 'text', body: 'pins alice' });
    const backup = server.backup();
    for (let i = 0; i < 2; i++) {
      await (await alice.prepareIdentity(true)).commit();
      await bob.checkRoom('r1');
      const [c] = await bob.identityChanges();
      await bob.acceptIdentity('u_alice', c.previous, c.fingerprint);
    }
    const newest = structuredClone(server.masters.get('u_alice')!);
    const devices = structuredClone(server.devices.get('u_alice')!);
    server.restoreFrom(backup);
    // Alice's newest identity was in the backup of her organization's server too.
    server.masters.set('u_alice', newest);
    server.devices.set('u_alice', devices);
    alice = await open(server, 'u_alice');
    await alice.identityStatus();
    await alice.publishKeys();
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(await bob.identityChanges()).toEqual([]);
    expect(await passes('r1', bob, alice)).toEqual(['read']);
    const tablet = await verified(server, 'u_bob', 'bob_tablet', rk);
    await tablet.checkRoom('r1');
    expect(await tablet.identityChanges()).toEqual([]);
    expect(await passes('r1', tablet, alice)).toEqual(['read']);
  }, 30_000);

  it('lets an owner check a bot again, and colleagues take the new list', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    const bot = await open(server, 'bot_helper');
    server.botOwners.set('bot_helper', 'u_alice');
    server.join('r1', 'u_alice', 'u_bob', 'bot_helper');
    const backup = server.backup();
    const vouch = async () => {
      const v = await alice.botDevices('bot_helper');
      const add = v.uploaded.find((u) => u.device_id === bot.deviceId)!;
      expect(add.code).toBe(botDeviceCode(add, 'bot_helper'));
      await alice.vouchForBot('bot_helper', v.epoch, { add });
    };
    const mail = () => server.sent.filter((s) => s.from === 'u_bob' && s.to === 'bot_helper').length;
    await vouch();
    await bob.encrypt('r1', { type: 'text', body: 'x' });
    expect(mail()).toBe(1);
    server.restoreFrom(backup);
    await alice.identityStatus();
    await bob.identityStatus();
    await bob.encrypt('r1', { type: 'text', body: 'x' });
    expect(mail()).toBe(1);
    await vouch();
    await bob.encrypt('r1', { type: 'text', body: 'x' });
    expect(mail()).toBe(2);
  }, 20_000);
});
