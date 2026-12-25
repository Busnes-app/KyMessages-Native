// What the user's devices and colleagues do after the server was restored from a backup.
import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { botDeviceCode, CryptoEngine, type KeyServer } from './engine';
import { FakeKeyServer, TENANT } from './fakeKeyServer';
import { signableCount } from './identity';
import { loadCryptoSync } from './index';
import { Transient } from './records';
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
const seconds = () => Math.floor(Date.now() / 1000);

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
    const pins = own(server).pins.counter;

    server.restore(backup);
    expect(server.backups.get('u_bob')?.size ?? 0).toBe(0);
    // Each opens its app again. The server has no row for the laptop, which starts as a new device
    // with the identity it holds (chat/e2ee.ts does this on the server's 404).
    await CryptoEngine.resetDevice('u_bob', laptop.deviceId, await openCryptoStore('bob_laptop'));
    const again = await open(server, 'u_bob', 'bob_laptop');
    const back = [await open(server, 'u_alice'), await open(server, 'u_bob'), await open(server, 'u_carol')];
    for (const e of [...back, again]) expect(await e.identityStatus()).toMatchObject({ state: 'verified' });
    expect(own(server).pins.counter).toBeGreaterThan(pins);
    expect(own(server).device_list!.epoch).toBeGreaterThan(seconds() - 60);
    expect(listed(server)).toEqual(expect.arrayContaining(ids(bob, again)));
    const [a, b, c] = back;
    const warned = vi.fn();
    for (const e of [a, c]) e.onIdentityChange(warned);
    expect(await passes('r1', a, b, again, c)).toEqual(['read', 'read', 'read']);
    expect(await passes('r1', b, a, again, c)).toEqual(['read', 'read', 'read']);
    expect(await passes('r1', c, a, b, again)).toEqual(['read', 'read', 'read']);
    await b.resumeWork();
    expect(server.backups.get('u_bob')!.size).toBeGreaterThanOrEqual(2);
    for (const e of [a, b, c]) {
      expect(await e.identityChanges()).toEqual([]);
      expect(await e.changedMembers('r1')).toEqual([]);
    }
    expect(warned).not.toHaveBeenCalled();

    // Restored once more from the same backup: the numbers go on above the first time's.
    const epoch = own(server).device_list!.epoch;
    server.restore(backup, Date.now() + 60_000);
    expect(await b.identityStatus()).toMatchObject({ state: 'verified' });
    expect(own(server).device_list!.epoch).toBeGreaterThan(epoch);
    expect(await passes('r1', a, b)).toEqual(['read']);
  }, 40_000);

  // The first repair's numbers are unknown to a backup made before it, and the clock may be behind.
  it.each([
    ['seconds later', 3000],
    ['with the clock an hour behind', -3_600_000],
  ])('goes on above the first repair when the same backup is restored again %s', async (_, shift) => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    const [alice] = await firstDevice(server, 'u_alice');
    await open(server, 'bot_helper');
    server.botOwners.set('bot_helper', 'u_bob');
    server.join('r1', 'u_bob', 'u_alice', 'bot_helper');
    await passes('r1', alice, bob, phone);
    const backup = server.backup();
    await verified(server, 'u_bob', 'bob_tablet', rk);
    await phone.identityStatus();
    await bob.identityStatus();
    const vouch = async () => {
      await open(server, 'bot_helper'); // started again, it uploads new one-time keys
      const v = await bob.botDevices('bot_helper');
      await bob.vouchForBot('bot_helper', v.epoch, { add: v.uploaded[0] });
    };
    const botMail = () => server.sent.filter((s) => s.from === 'u_alice' && s.to === 'bot_helper').length;

    const at = Math.floor(Date.now() / 1000) * 1000;
    server.restore(backup, at);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    const first = own(server).device_list!;
    expect(first.device_ids).toEqual(ids(bob));
    await vouch();
    await alice.encrypt('r1', { type: 'text', body: 'sees the first repair' });
    const mail = botMail();
    expect(mail).toBeGreaterThan(0);

    server.restore(backup, at + 1 + shift);
    await phone.identityStatus();
    // The phone was not opened after the first restore.
    const second = own(server).device_list!;
    expect(second.device_ids).toEqual(ids(phone));
    expect(second.epoch - first.epoch).toBe(shift / 1000);
    const warned = vi.fn();
    alice.onIdentityChange(warned);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(own(server).device_list!.epoch).toBeGreaterThan(first.epoch);
    expect(await phone.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed(server)).toEqual(ids(bob, phone));
    expect(await passes('r1', alice, bob, phone)).toEqual(['read', 'read']);
    expect(botMail()).toBe(mail);
    await vouch();
    await alice.encrypt('r1', { type: 'text', body: 'the bot is checked again' });
    expect(botMail()).toBeGreaterThan(mail);
    expect(warned).not.toHaveBeenCalled();
    expect(await alice.identityChanges()).toEqual([]);
  }, 30_000);

  it('sends the room keys again once for each restore, not at every check', async () => {
    const server = new FakeKeyServer();
    const api = server.as('u_bob');
    const put = vi.spyOn(api, 'putBackup');
    const [bob] = await firstDevice(server, 'u_bob', api);
    server.join('r1', 'u_bob');
    await firstDevice(server, 'u_alice');
    server.join('r1', 'u_alice');
    await bob.encrypt('r1', { type: 'text', body: 'x' });
    await vi.waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    server.restore(server.backup());
    for (let i = 0; i < 3; i++) {
      await bob.identityStatus();
      await bob.resumeWork();
    }
    expect(put).toHaveBeenCalledTimes(2);
  });

  it.each(['saw it on a newer list than the backup has', 'saw nothing since the backup'])('never lists a removed device again when the only device opened missed the removal and %s', async (what) => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob, rk] = await firstDevice(server, 'u_bob');
    server.join('r1', 'u_alice', 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    const tablet = await verified(server, 'u_bob', 'bob_tablet', rk);
    await phone.identityStatus();
    const backup = server.backup();
    if (what.startsWith('saw it')) {
      await verified(server, 'u_bob', 'bob_other', rk);
      await phone.identityStatus();
    }
    expect(await passes('r1', alice, bob, phone, tablet)).toEqual(['read', 'read', 'read']);
    await bob.delistDevices([tablet.deviceId]);
    expect(listed(server)).not.toContain(tablet.deviceId);

    server.restore(backup);
    expect(listed(server)).toContain(tablet.deviceId);
    expect(await phone.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed(server)).toEqual(ids(phone));
    expect(await passes('r1', alice, phone, tablet)).toEqual(['read', 'waiting']);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed(server)).toEqual(ids(bob, phone));
    expect(await passes('r1', alice, bob, phone, tablet)).toEqual(['read', 'read', 'waiting']);
  }, 20_000);

  // Every order of opening the two devices left, after one restore and after a second one of the same
  // backup, which knows nothing of the first repair.
  type Order = ('bob' | 'phone')[];
  const openings: Order[] = [['bob', 'phone'], ['phone', 'bob']];
  const cases = openings.flatMap((a): [number, Order, Order][] => [[0, a, []], ...[3000, -3_600_000].flatMap((second) => openings.map((b): [number, Order, Order] => [second, a, b]))]);
  it.each(cases)(
    'keeps a removed device off: a second restore %d ms after the first (0: none), opened %j, then %j', async (second, ...orders) => {
      const server = new FakeKeyServer();
      const [alice] = await firstDevice(server, 'u_alice');
      const [bob, rk] = await firstDevice(server, 'u_bob');
      const phone = await verified(server, 'u_bob', 'bob_phone', rk);
      const lost = await verified(server, 'u_bob', 'bob_lost', rk);
      server.join('r1', 'u_alice', 'u_bob');
      await phone.identityStatus();
      expect(await passes('r1', alice, bob, phone, lost)).toEqual(['read', 'read', 'read']);
      const backup = server.backup();
      await bob.delistDevices([lost.deviceId]); // the phone doesn't hear of it
      const warned = vi.fn();
      alice.onIdentityChange(warned);
      const at = Date.now();
      for (const [i, order] of orders.filter((o) => o.length > 0).entries()) {
        server.restore(backup, i === 0 ? at : at + second);
        for (const e of [alice, bob, phone, lost]) await e.publishKeys(); // as each does when it is opened
        for (const name of order) {
          expect(await { bob, phone }[name].identityStatus()).toMatchObject({ state: 'verified' });
          expect(listed(server)).not.toContain(lost.deviceId);
        }
        // Whoever had a higher number may have started the list once more: the other joins again.
        for (const e of [bob, phone]) await e.identityStatus();
        expect(listed(server)).toEqual(ids(bob, phone));
        expect(await passes('r1', alice, bob, phone, lost)).toEqual(['read', 'read', 'waiting']);
        expect(await passes('r1', phone, alice, bob, lost)).toEqual(['read', 'read', 'waiting']);
      }
      expect(warned).not.toHaveBeenCalled();
    }, 40_000);

  it('starts the list anew before it sends a key, when a message is written before anything else', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    const lost = await verified(server, 'u_bob', 'bob_lost', rk);
    server.join('r1', 'u_alice', 'u_bob');
    await phone.identityStatus();
    const backup = server.backup();
    await bob.delistDevices([lost.deviceId]);
    server.restore(backup);
    for (const e of [alice, lost]) await e.publishKeys();
    expect(await passes('r1', phone, alice, lost)).toEqual(['read', 'waiting']);
    expect(listed(server)).toEqual(ids(phone));
    expect(server.sent.filter((s) => s.from === 'u_bob' && s.to === 'u_bob')).toEqual([]);
  }, 20_000);

  it('sends no key by an old list that only the key query shows', async () => {
    const server = new FakeKeyServer();
    const api = server.as('u_bob');
    const [bob, rk] = await firstDevice(server, 'u_bob', api);
    await firstDevice(server, 'u_alice');
    await verified(server, 'u_bob', 'bob_lost', rk);
    server.join('r1', 'u_alice', 'u_bob');
    await bob.identityStatus();
    server.restore(server.backup());
    const getMaster = api.getMaster;
    api.getMaster = async (...args) => {
      const r = await getMaster(...args);
      if (r.master?.device_list) r.master.device_list.epoch++; // not what its owner signed
      return r;
    };
    await expect(bob.encrypt('r1', { type: 'text', body: 'x' })).rejects.toThrow(/signed anew/);
    expect(server.sent).toEqual([]);
  });

  it('starts an old list anew after an interruption, also when the server then names an earlier restore', async () => {
    const server = new FakeKeyServer();
    const api = server.as('u_bob');
    const [bob, rk] = await firstDevice(server, 'u_bob', api);
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    const at = Date.now();
    server.restore(server.backup(), at);
    for (const e of [bob, phone, bob]) await e.identityStatus();
    expect(listed(server)).toEqual(ids(bob, phone));
    server.restore(server.backup(), at + 60_000);
    vi.spyOn(api, 'reserveDeviceList').mockRejectedValueOnce(new Transient('503'));
    await bob.identityStatus();
    expect(listed(server)).toEqual(ids(bob, phone));
    server.restoredAt = at;
    await bob.identityStatus();
    expect(listed(server)).toEqual(ids(bob));
  });

  it('says that the list is older than seen when the server cannot number past it', async () => {
    const server = new FakeKeyServer();
    const [bob] = await firstDevice(server, 'u_bob');
    const backup = server.backup();
    const at = Date.now();
    server.restore(backup, at);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    server.restore(backup, at - 2 * 86_400_000);
    expect(await bob.identityStatus()).toMatchObject({ state: 'rollback' });
  });

  it('starts nothing over two lists at one number, also when the server names a restore', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    await bob.identityStatus();
    const m = own(server);
    const { epoch } = m.device_list!;
    const seed = pqc.recoveryUnwrap(pqc.recoveryParse(rk), 'master-key', TENANT, 'u_bob', m.recovery.wrapped_master_key);
    m.device_list = { epoch, device_ids: ids(phone), signature: pqc.signDeviceList(seed, TENANT, 'u_bob', 1, epoch, ids(phone)) };
    server.restoredAt = Date.now();
    const signs = vi.spyOn(pqc, 'signDeviceList');
    expect(await bob.identityStatus()).toMatchObject({ state: 'fork' });
    server.restoredAt++;
    expect(await bob.identityStatus()).toMatchObject({ state: 'fork' });
    expect(signs).not.toHaveBeenCalled();
  });

  it('takes one restore for one, however often the server names it, and says when it names too many', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    await firstDevice(server, 'u_alice');
    server.join('r1', 'u_alice', 'u_bob');
    const old = server.backup();
    const at = Date.now();
    for (const t of [at, at + 5000]) {
      server.restore(old, t);
      for (const e of [bob, phone, bob]) expect(await e.identityStatus()).toMatchObject({ state: 'verified' });
    }
    const now = own(server).device_list!;
    expect(now.device_ids).toEqual(ids(bob, phone));
    const signs = vi.spyOn(pqc, 'signDeviceList');
    // The two times in turn change nothing, and bring no old list back.
    for (const t of [at, at + 5000, at, at + 5000]) {
      server.restoredAt = t;
      own(server).device_list = old.masters.get('u_bob')!.device_list;
      expect(await bob.identityStatus()).toMatchObject({ state: 'rollback' });
      own(server).device_list = now;
      for (const e of [bob, phone]) expect(await e.identityStatus()).toMatchObject({ state: 'verified' });
    }
    // A third within a day is shown, and nothing is signed or sent.
    server.restoredAt = at + 60_000;
    expect(await bob.identityStatus()).toMatchObject({ state: 'restores' });
    await expect(bob.encrypt('r1', { type: 'text', body: 'x' })).rejects.toThrow(/more often/);
    await expect(bob.delistDevices([phone.deviceId])).rejects.toThrow(/more often/);
    expect(signs).not.toHaveBeenCalled();
    expect(own(server).device_list).toEqual(now);
    // A day later it is taken like any other.
    const real = Date.now;
    vi.spyOn(Date, 'now').mockImplementation(() => real() + 24 * 3_600_000);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed(server)).toEqual(ids(bob));
  }, 30_000);

  it('gives colleagues the key again when they had not fetched it before the restore', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob] = await firstDevice(server, 'u_bob');
    server.join('r1', 'u_alice', 'u_bob');
    await alice.encrypt('r1', { type: 'text', body: 'bob has not fetched its key' });
    server.restore(server.backup());
    await bob.identityStatus();
    await bob.publishKeys();
    expect(await passes('r1', alice, bob)).toEqual(['read']);
  });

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
    server.restore(backup);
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

  it('lets an owner check a bot first thing after the restore', async () => {
    const server = new FakeKeyServer();
    await firstDevice(server, 'u_bob');
    const bot = await open(server, 'bot_helper');
    server.botOwners.set('bot_helper', 'u_bob');
    server.restore(server.backup());
    const bob = await open(server, 'u_bob');
    const v = await bob.botDevices('bot_helper');
    await bob.vouchForBot('bot_helper', v.epoch, { add: v.uploaded.find((u) => u.device_id === bot.deviceId)! });
    expect(server.botLists.get('bot_helper')!.devices).toHaveLength(1);
  });

  it('reads the key backup again for a message whose key another device puts there later', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    server.join('r1', 'u_alice', 'u_bob');
    await phone.identityStatus();
    const backup = server.backup();
    await phone.delistDevices([phone.deviceId]); // so only bob gets the next key
    const m = { id: 'msg_later', room_id: 'r1', sender_id: 'u_alice', body: await alice.encrypt('r1', { type: 'text', body: 'later' }) };
    await bob.receive();
    bob.close();
    server.restore(backup);
    const tablet = await verified(server, 'u_bob', 'bob_tablet', rk); // before bob is opened
    await tablet.resumeWork();
    expect(await tablet.decrypt(m)).toMatchObject({ state: 'waiting' });
    const again = await open(server, 'u_bob');
    await again.identityStatus();
    await again.resumeWork();
    const real = Date.now;
    let ahead = 0;
    vi.spyOn(Date, 'now').mockImplementation(() => real() + ahead);
    await vi.waitFor(async () => {
      ahead += 120_000;
      expect(await tablet.decrypt(m)).toMatchObject({ state: 'decrypted' });
    });
  }, 20_000);

  it('tries again when the device could not store what a restore needs', async () => {
    const server = new FakeKeyServer();
    await firstDevice(server, 'u_bob');
    const store = await openCryptoStore('u_bob');
    const bob = await CryptoEngine.open('u_bob', server.as('u_bob'), store);
    opened.push(bob);
    server.restore(server.backup());
    const write = store.write.bind(store);
    let full = true;
    vi.spyOn(store, 'write').mockImplementation(async (puts, deletes) => {
      if (full && puts.some(([k]) => k === 'restored:resent')) throw new DOMException('full', 'QuotaExceededError');
      return write(puts, deletes);
    });
    const retry = vi.fn();
    bob.onTransient(retry);
    expect(await bob.identityStatus()).not.toHaveProperty('restoredAt');
    expect(retry).toHaveBeenCalled();
    full = false;
    await bob.resumeWork(); // what the retry does
    expect(await store.get('restored:resent')).toBe(1);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified', restoredAt: server.restoredAt });
  });

  it('signs a list without itself on a device that is signing out', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    await verified(server, 'u_bob', 'bob_tablet', rk);
    const backup = server.backup();
    server.restore(backup);
    await bob.delistDevices([bob.deviceId]);
    expect(listed(server)).toEqual([]);
    server.restore(backup, Date.now() + 1000);
    await bob.delistDevices(['bob_abandoned']); // one it had left earlier, taken off by the same sign-out
    expect(listed(server)).toEqual([]);
  });

  it('never signs an old list again, whatever time the server names', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const tablet = await verified(server, 'u_bob', 'bob_tablet', rk);
    const old = server.backup();
    await bob.delistDevices([tablet.deviceId]);
    server.restore(old, 5000); // so early that the old list's number lies above it
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed(server)).toEqual(ids(bob));
  });

  it('gives a device that is opened later the messages sent meanwhile, from the key backup', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    server.join('r1', 'u_alice', 'u_bob');
    await passes('r1', alice, bob, phone);
    server.restore(server.backup());
    await bob.identityStatus();
    const m = { id: 'msg_meanwhile', room_id: 'r1', sender_id: 'u_alice', body: await alice.encrypt('r1', { type: 'text', body: 'meanwhile' }) };
    await bob.receive();
    expect(await bob.decrypt(m)).toMatchObject({ state: 'decrypted' });
    await bob.resumeWork();
    await phone.receive();
    expect(await phone.decrypt(m)).toMatchObject({ state: 'waiting' });
    await phone.identityStatus();
    await phone.resumeWork();
    expect(await phone.decrypt(m)).toMatchObject({ state: 'decrypted' });
    expect(await passes('r1', alice, bob, phone)).toEqual(['read', 'read']);
  }, 20_000);

  it('tells the user once for each restore, on the devices from before it', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    expect(await bob.identityStatus()).not.toHaveProperty('restoredAt');
    const at = Date.now();
    server.restore(server.backup(), at);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified', restoredAt: at });
    expect(await bob.identityStatus()).toMatchObject({ restoredAt: at });
    await bob.closeRestoredNote();
    expect(await bob.identityStatus()).not.toHaveProperty('restoredAt');
    const tablet = await verified(server, 'u_bob', 'bob_tablet', rk);
    expect(await tablet.identityStatus()).not.toHaveProperty('restoredAt');
    server.restore(server.backup(), at + 10_000);
    expect(await bob.identityStatus()).toMatchObject({ restoredAt: at + 10_000 });
  });

  it.each(['has signed its list', 'holds the reservation'])('ends with one list when another device %s at the same moment', async (how) => {
    const server = new FakeKeyServer();
    const api = server.as('u_bob');
    const [bob, rk] = await firstDevice(server, 'u_bob', api);
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    const backup = server.backup();
    await verified(server, 'u_bob', 'bob_tablet', rk);
    await bob.identityStatus();
    server.restore(backup);

    // The other device starts the list anew between this one's read of it and its reservation.
    const m = own(server);
    const seed = pqc.recoveryUnwrap(pqc.recoveryParse(rk), 'master-key', TENANT, 'u_bob', m.recovery.wrapped_master_key);
    const other = server.as('u_bob');
    const expected = m.device_list!.epoch;
    const next = ids(phone);
    const digest = pqc.hash('kymessages.device-list', ...next);
    let epoch = 0;
    const land = () => other.putDeviceList(1, expected, epoch, next, pqc.signDeviceList(seed, TENANT, 'u_bob', 1, epoch, next));
    const reserve = api.reserveDeviceList;
    let first = true;
    api.reserveDeviceList = async (...args) => {
      if (first) {
        first = false;
        ({ epoch } = await other.reserveDeviceList(1, expected, digest, pqc.signDeviceListReserve(seed, TENANT, 'u_bob', 1, expected, digest)));
        if (how === 'has signed its list') await land();
      }
      return reserve(...args);
    };
    const signs = vi.spyOn(pqc, 'signDeviceList');
    if (how === 'holds the reservation') {
      expect(await bob.identityStatus()).toMatchObject({ state: 'unchecked' }); // and is tried again
      await land();
    }
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(await phone.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed(server)).toEqual(ids(bob, phone));
    // Nothing was signed for the proposal that lost: only the other's list, then this device added to it.
    expect(signs.mock.calls.map((c) => c[5])).toEqual([next, ids(bob, phone)]);
  }, 20_000);

  it('signs nothing for a claim that repeats, comes too early or goes with no higher number', async () => {
    const server = new FakeKeyServer();
    const api = server.as('u_bob');
    const reserve = api.reserveDeviceList;
    let lies = false;
    api.reserveDeviceList = async (...args) => { const g = await reserve(...args); return lies ? { ...g, epoch: args[1] + 1 } : g; };
    const [bob, rk] = await firstDevice(server, 'u_bob', api);
    await firstDevice(server, 'u_alice');
    server.join('r1', 'u_bob', 'u_alice');
    const old = server.backup();
    await verified(server, 'u_bob', 'bob_laptop', rk);
    await bob.identityStatus();
    await bob.encrypt('r1', { type: 'text', body: 'pins alice' });
    const lists = vi.spyOn(pqc, 'signDeviceList');
    const pinSets = vi.spyOn(pqc, 'signPinsWrite');
    const older = (at: number) => { server.restore(old, at); };
    const refuses = async () => {
      expect(await bob.identityStatus()).toMatchObject({ state: 'rollback' });
      await expect(bob.encrypt('r1', { type: 'text', body: 'x' })).rejects.toThrow(/older/);
      expect(lists).not.toHaveBeenCalled();
      expect(pinSets).not.toHaveBeenCalled();
    };
    older(Date.now() + 3 * 86_400_000); // a time that has not come
    await refuses();
    older(Date.now());
    lies = true; // the number after the old list's
    await refuses();
    lies = false;

    const at = Date.now();
    older(at);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    lists.mockClear();
    pinSets.mockClear();
    // The same restore once more: neither an older list nor older pins are taken for it.
    const now = structuredClone(own(server));
    const then = old.masters.get('u_bob')!;
    server.masters.set('u_bob', { ...now, device_list: then.device_list });
    await refuses();
    server.masters.set('u_bob', { ...now, pins: then.pins });
    await refuses();
  }, 20_000);

  it('takes no list and no pin set that the identity did not sign', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const [alice] = await firstDevice(server, 'u_alice');
    server.join('r1', 'u_bob', 'u_alice');
    const old = server.backup();
    const laptop = await verified(server, 'u_bob', 'bob_laptop', rk);
    expect(await passes('r1', alice, bob, laptop)).toEqual(['read', 'read']);
    server.restore(old);
    // A colleague takes no older list, restored or not, until a device of bob's signed it again.
    await expect(alice.encrypt('r1', { type: 'text', body: 'x' })).rejects.toThrow();
    const list = own(server).device_list!;
    own(server).device_list = { ...list, epoch: seconds() + 5 };
    const signs = vi.spyOn(pqc, 'signDeviceList');
    await expect(bob.identityStatus()).rejects.toThrow(/not signed/);
    await expect(alice.encrypt('r1', { type: 'text', body: 'x' })).rejects.toThrow();
    expect(signs).not.toHaveBeenCalled();
    own(server).device_list = list;
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(await passes('r1', alice, bob)).toEqual(['read']);
  }, 20_000);

  it('does not sign over two lists shown at one number, restored or not', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const old = server.backup();
    await verified(server, 'u_bob', 'bob_laptop', rk);
    await bob.identityStatus();
    const m = own(server);
    const { epoch } = m.device_list!;
    const seed = pqc.recoveryUnwrap(pqc.recoveryParse(rk), 'master-key', TENANT, 'u_bob', m.recovery.wrapped_master_key);
    m.device_list = { epoch, device_ids: ids(bob), signature: pqc.signDeviceList(seed, TENANT, 'u_bob', 1, epoch, ids(bob)) };
    expect(await bob.identityStatus()).toMatchObject({ state: 'fork' });
    server.restore(old);
    const signs = vi.spyOn(pqc, 'signDeviceList');
    expect(await bob.identityStatus()).toMatchObject({ state: 'rollback' });
    expect(signs).not.toHaveBeenCalled();
  });

  it('limits the number a server can have it sign', () => {
    const restored = 1_800_000_000_000;
    expect(() => signableCount(1_800_000_001, 3, restored)).not.toThrow();
    for (const [n, at] of [[1_800_000_001, 0], [1_801_000_001, restored], [2, restored], [2 ** 53, restored]]) {
      expect(() => signableCount(n, 3, at)).toThrow(/impossible/);
    }
  });

  it('says when an identity made after the backup is gone, and a reset makes a new one', async () => {
    const server = new FakeKeyServer();
    const bob = await open(server, 'u_bob');
    const none = server.backup();
    await (await bob.prepareIdentity()).commit();
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    const before = server.backup();
    await (await bob.prepareIdentity(true)).commit();
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });

    const at = Date.now();
    server.restore(before, at);
    expect(await bob.identityStatus()).toMatchObject({ state: 'unverified', quarantined: true, restoredAt: at });
    server.restore(none, at + 1);
    expect(await bob.identityStatus()).toEqual({ state: 'none', quarantined: true, restoredAt: at + 1 });
    await (await bob.prepareIdentity(true)).commit();
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    // One that goes later has another reason.
    server.masters.clear();
    expect(await bob.identityStatus()).toEqual({ state: 'none', quarantined: true });
  }, 20_000);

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
    server.restore(backup);
    await alice.identityStatus();
    await bob.identityStatus();
    await bob.encrypt('r1', { type: 'text', body: 'x' });
    expect(mail()).toBe(1);
    await vouch();
    await bob.encrypt('r1', { type: 'text', body: 'x' });
    expect(mail()).toBe(2);
  }, 20_000);
});
