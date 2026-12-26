// What the user's devices and colleagues do after the server was restored from a backup.
import 'fake-indexeddb/auto';
import { AsyncLocalStorage } from 'node:async_hooks';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { botDeviceCode, CryptoEngine, type KeyServer } from './engine';
import { FakeKeyServer, TENANT } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { BOT_COUNT_MAX, NewerIdentity } from './identity';
import { deleteCryptoStores, openCryptoStore } from './store';
import { loadPQCFrom, pqc } from '../pqc/index';

beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});

// The key backup is read again at once, unless a test says otherwise.
beforeEach(() => { vi.spyOn(Math, 'random').mockReturnValue(0); });

const opened: CryptoEngine[] = [];
afterEach(async () => {
  vi.restoreAllMocks();
  for (const e of opened.splice(0)) e.close();
  await deleteCryptoStores();
  vi.unstubAllGlobals();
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
    // The tablet's place was lost, not taken away: nobody else takes it for removed. It cannot tell
    // that from a removal itself, and asks to be verified once more.
    const l = own(server);
    for (const name of ['u_alice', 'u_bob', 'bob_phone', 'bob_desk']) {
      const mark = await (await openCryptoStore(name)).get<{ removed?: string[] }>(`dlh:${TENANT}:u_bob:${pqc.fingerprint(l.master_key)}:${l.version}`);
      expect(mark).toBeDefined();
      expect([name, mark!.removed?.includes(tablet.deviceId) ?? false]).toEqual([name, false]);
    }
    expect(await tablet.identityStatus()).toMatchObject({ state: 'unverified', removed: expect.any(String) });
    await CryptoEngine.resetDevice('u_bob', tablet.deviceId, await openCryptoStore('bob_tablet'));
    const again = await verified(server, 'u_bob', 'bob_tablet', rk);
    for (const e of [bob, phone, desk, again]) expect(await e.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed(server)).toEqual(ids(bob, phone, desk, again));
  }, 40_000);

  it('puts an identity back that was made or reset since the backup, and at the next sign-in when this one is too old', async () => {
    const server = new FakeKeyServer();
    const [bob, oldKey] = await firstDevice(server, 'u_bob');
    const first = server.backup();
    const [alice] = await firstDevice(server, 'u_alice');
    server.join('r1', 'u_alice', 'u_bob');
    const p = await bob.prepareIdentity(true);
    await p.commit();
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(await passes('r1', bob, alice)).toEqual(['read']);
    const newest = structuredClone(own(server));

    for (const lost of [first, { ...first, masters: new Map() }]) {
      server.restoreFrom({ ...lost, devices: server.backup().devices });
      if (lost === first) {
        server.staleSignIn = true;
        for (let i = 0; i < 2; i++) expect(await bob.identityStatus()).toMatchObject({ state: 'unverified', quarantined: true, putBack: true });
        // The older one is not taken on meanwhile, whoever has its key, and the newer stays kept.
        await expect(bob.restoreIdentity(oldKey)).rejects.toBeInstanceOf(NewerIdentity);
        await expect(bob.putBackIdentity()).rejects.toThrow('403');
        expect(own(server).version).toBe(1);
        expect(await bob.identityStatus()).toMatchObject({ state: 'unverified', putBack: true });
        server.staleSignIn = false;
        await bob.putBackIdentity();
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

  it('goes on with an identity the user makes over a newer one that is lost', async () => {
    const server = new FakeKeyServer();
    const [bob, oldKey] = await firstDevice(server, 'u_bob');
    await bob.identityStatus();
    const first = server.backup();
    for (let i = 0; i < 2; i++) {
      await (await bob.prepareIdentity(true)).commit();
      await bob.identityStatus();
    }
    server.restoreFrom({ ...first, devices: server.backup().devices });
    // Version 3 can't follow version 1, so nothing is put back, and version 1 is still not taken on.
    const unverified = await bob.identityStatus();
    expect(unverified).toMatchObject({ state: 'unverified', quarantined: true });
    expect(unverified).not.toHaveProperty('putBack');
    await expect(bob.restoreIdentity(oldKey)).rejects.toBeInstanceOf(NewerIdentity);
    await (await bob.prepareIdentity(true)).commit();
    const made = own(server).master_key;
    for (let i = 0; i < 2; i++) expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(own(server)).toMatchObject({ version: 2, master_key: made });
    // Set aside and shown again, it is still the newest that counts.
    const now = structuredClone(own(server));
    server.masters.delete('u_bob');
    server.refusesKept = true;
    expect(await bob.identityStatus()).toMatchObject({ state: 'none' });
    server.masters.set('u_bob', now);
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
  }, 20_000);

  it('puts its identity back over the one it replaced, and over no other', async () => {
    const server = new FakeKeyServer();
    const [bob, oldKey] = await firstDevice(server, 'u_bob');
    const first = server.backup();
    await (await bob.prepareIdentity(true)).commit();
    const second = server.backup();
    const p = await bob.prepareIdentity(true);
    await p.commit();
    await bob.identityStatus();
    const newest = own(server).master_key;
    const tablet = await verified(server, 'u_bob', 'bob_tablet', p.recoveryKey);

    // The tablet did not make it, so it can't tell what it replaced.
    server.restoreFrom({ ...second, devices: server.backup().devices });
    const shown = own(server).master_key;
    expect(await tablet.identityStatus()).toEqual({ state: 'unverified', fingerprint: expect.any(String) as string, quarantined: true });
    expect(own(server)).toMatchObject({ version: 2, master_key: shown });
    expect(await bob.identityStatus()).toMatchObject({ state: 'verified' });
    expect(own(server)).toMatchObject({ version: 3, master_key: newest });
    expect(await tablet.identityStatus()).toMatchObject({ state: 'verified' });

    // The user makes another second one meanwhile.
    server.restoreFrom({ ...first, devices: server.backup().devices });
    const phone = await verified(server, 'u_bob', 'bob_phone', oldKey);
    await (await phone.prepareIdentity(true)).commit();
    const now = structuredClone(own(server));
    expect(now.version).toBe(2);
    for (const e of [bob, tablet]) {
      expect(await e.identityStatus()).toEqual({ state: 'unverified', fingerprint: expect.any(String) as string, quarantined: true });
      await e.putBackIdentity();
    }
    expect(own(server)).toEqual(now);
    expect(await phone.identityStatus()).toMatchObject({ state: 'verified' });
  }, 40_000);

  it.each(['its identity', 'only newer keys'])('backs up again what it had out of the backup, when the server lost %s', async (lost) => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const before = server.backup();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    for (const r of ['r1', 'r2']) server.join(r, 'u_alice', 'u_bob');
    const backup = lost === 'its identity' ? before : server.backup();
    const messages: { id: string; room_id: string; sender_id: string; body: string }[] = [];
    const say = async (r: string) => {
      messages.push({ id: `msg_${nextId++}`, room_id: r, sender_id: 'u_alice', body: await alice.encrypt(r, { type: 'text', body: r }) });
    };
    await say('r1');
    await say('r2');
    await bob.receive();
    await bob.resumeWork();
    const tablet = await verified(server, 'u_bob', 'bob_tablet', rk);
    // It gets this room's key from alice too, for messages from here on.
    await say('r2');
    await tablet.receive();
    await tablet.resumeWork();
    const reads = async (e: CryptoEngine) => {
      const got = [];
      for (const m of messages) got.push(await e.decrypt(m));
      return got.map((r) => r.state === 'decrypted' && [r.authenticated, r.restored]);
    };
    const its = [[false, true], [false, true], [true, false]];
    expect(await reads(tablet)).toEqual(its);

    server.restoreFrom({ ...backup, devices: server.backup().devices });
    expect(server.backups.get('u_bob')?.size ?? 0).toBe(0);
    // With its identity they go up at once, else once the backup was read again.
    if (lost === 'its identity') vi.mocked(Math.random).mockReturnValue(0.5);
    expect(await tablet.identityStatus()).toMatchObject({ state: 'verified' });
    await tablet.resumeWork();
    expect([...server.backups.get('u_bob')!.values()].map((e) => [e.room_id, e.first_index]).sort()).toEqual([['r1', 0], ['r2', 0]]);
    expect(await reads(tablet)).toEqual(its);
    const desk = await verified(server, 'u_bob', 'bob_desk', rk);
    expect(await reads(desk)).toEqual(messages.map(() => [false, true]));

    // What the backup still has is not sent again.
    const api = server.as('u_bob');
    const puts = vi.fn();
    const again = await open(server, 'u_bob', 'bob_tablet', { ...api, putBackup: (...a) => { puts(); return api.putBackup(...a); } });
    vi.mocked(Math.random).mockReturnValue(0);
    vi.spyOn(Date, 'now').mockReturnValue(Date.now() + 25 * 3_600_000);
    server.restoreFrom(server.backup());
    await again.identityStatus();
    await again.resumeWork();
    expect(puts).not.toHaveBeenCalled();
  }, 40_000);

  it.each(['the one with the older pins', 'the one with the newest'])('takes what two devices put back at once, when %s is first', async (first) => {
    const server = new FakeKeyServer();
    const users = ['u_alice', 'u_carol', 'u_dave'];
    for (const u of users) await firstDevice(server, u);
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const phone = await verified(server, 'u_bob', 'bob_phone', rk);
    await bob.identityStatus();
    const backup = server.backup();
    // Each pins one more person; the phone sees neither of the last two.
    for (const [i, u] of users.entries()) {
      server.join(`r${i}`, 'u_bob', u);
      await bob.encrypt(`r${i}`, { type: 'text', body: 'pins them' });
      if (i === 0) await phone.encrypt('r0', { type: 'text', body: 'reads that pin' });
    }
    const newest = structuredClone(own(server).pins);
    server.restoreFrom({ ...backup, devices: server.backup().devices });

    // Both have read the old set before either writes, and the first write of the second one waits.
    const api = server.as('u_bob');
    let reads = 0;
    let bothRead = () => {};
    const read = new Promise<void>((r) => { bothRead = r; });
    let firstWrote = () => {};
    const wrote = new Promise<void>((r) => { firstWrote = r; });
    const conflicts = vi.fn();
    const racing = (leads: boolean): KeyServer => {
      let asked = false;
      return { ...api,
        getMaster: async () => {
          const got = await api.getMaster();
          if (!asked) { asked = true; if (++reads === 2) bothRead(); await read; }
          return got;
        },
        putPins: async (...a) => {
          if (!leads) await wrote;
          try {
            await api.putPins(...a);
          } catch (e) { conflicts(); throw e; } finally { if (leads) firstWrote(); }
        } };
    };
    // Two browsers: each has locks of its own.
    const browser = new AsyncLocalStorage<{ queue: Promise<unknown> }>();
    vi.stubGlobal('navigator', { locks: { request: (_: string, a: unknown, b?: unknown) => {
      const mine = browser.getStore() ?? { queue: Promise.resolve() };
      const run = mine.queue.then((b ?? a) as () => Promise<unknown>);
      mine.queue = run.catch(() => undefined);
      return run;
    } } });
    const bobLeads = first === 'the one with the newest';
    const both = await Promise.all([['u_bob', bobLeads], ['bob_phone', !bobLeads]].map(([store, leads]) => browser.run({ queue: Promise.resolve() }, async () => {
      const e = await open(server, 'u_bob', store as string, racing(leads as boolean));
      expect(await e.identityStatus()).toMatchObject({ state: 'verified' });
      return e;
    })));
    expect(conflicts).toHaveBeenCalled();
    for (const e of both) expect(await e.identityStatus()).toMatchObject({ state: 'verified' });
    expect(own(server).pins.counter).toBeGreaterThanOrEqual(newest.counter);
    for (const u of users) expect(await both[1].colleagueIdentity(u)).toMatchObject({ theirs: expect.any(String) as string });
  }, 30_000);

  it('reads the key backup some minutes later, and adds only the keys it lost', async () => {
    const server = new FakeKeyServer();
    const [bob] = await firstDevice(server, 'u_bob');
    const [alice] = await firstDevice(server, 'u_alice');
    for (const r of ['r1', 'r2', 'r3']) server.join(r, 'u_alice', 'u_bob');
    const say = async (r: string) => { await alice.encrypt(r, { type: 'text', body: r }); await bob.receive(); await bob.resumeWork(); };
    await say('r1');
    await say('r2');
    const backup = server.backup();
    await say('r3');
    expect(server.backups.get('u_bob')?.size).toBe(3);
    server.restoreFrom({ ...backup, devices: server.backup().devices });

    const api = server.as('u_bob');
    const reads = vi.fn();
    const added: string[] = [];
    const again = await open(server, 'u_bob', 'u_bob', { ...api,
      getBackup: (...a) => { reads(); return api.getBackup(...a); },
      putBackup: (v, g, sessions, s) => { added.push(...sessions.map((e) => e.room_id)); return api.putBackup(v, g, sessions, s); } });
    vi.mocked(Math.random).mockReturnValue(0.5);
    const start = Date.now();
    await again.identityStatus();
    await again.resumeWork();
    expect(reads).not.toHaveBeenCalled();
    expect(added).toEqual([]);
    vi.spyOn(Date, 'now').mockReturnValue(start + 151_000);
    await again.resumeWork();
    expect(reads).toHaveBeenCalled();
    expect(added).toEqual(['r3']);
    expect(server.backups.get('u_bob')?.size).toBe(3);
  }, 20_000);

  it('keeps a device off that was taken off by the first list after a restore', async () => {
    const server = new FakeKeyServer();
    const [bob, rk] = await firstDevice(server, 'u_bob');
    const laptop = await verified(server, 'u_bob', 'bob_laptop', rk);
    await bob.identityStatus();
    const backup = server.backup();
    server.restoreFrom(backup);
    await bob.delistDevices([laptop.deviceId]);
    expect(listed(server)).toEqual(ids(bob));
    // Lost again, and a device that saw nothing of it signs the list first.
    server.restoreFrom(backup, 50_000);
    const desk = await verified(server, 'u_bob', 'bob_desk', rk);
    expect(listed(server)).toEqual(ids(bob, laptop, desk));
    await bob.identityStatus();
    expect(listed(server)).toEqual(ids(bob, desk));
  }, 20_000);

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

    // The same backup once more, where the number goes less far: the list still lies above the last.
    const seen = server.botLists.get('bot_helper')!.epoch;
    vi.spyOn(Date, 'now').mockReturnValue(Date.now() + 25 * 3_600_000);
    server.restoreFrom(backup, 1000);
    await bob.identityStatus();
    expect(server.botEpochs.get('bot_helper')!.epoch).toBeLessThan(seen);
    await vouch();
    expect(server.botLists.get('bot_helper')!.epoch).toBe(seen + 1);
    await bob.encrypt('r1', { type: 'text', body: 'x' });
    expect(mail()).toBe(3);
  }, 20_000);

  it('lets an owner check a bot in a new browser after many restores, and signs no absurd number', async () => {
    const server = new FakeKeyServer();
    const [alice] = await firstDevice(server, 'u_alice');
    const bot = await open(server, 'bot_helper');
    server.botOwners.set('bot_helper', 'u_alice');
    const vouchAt = async (epoch: number) => {
      server.botLists.clear();
      server.botEpochs.set('bot_helper', { owner_id: 'u_alice', version: 1, epoch });
      const v = await alice.botDevices('bot_helper');
      await alice.vouchForBot('bot_helper', v.epoch, { add: v.uploaded.find((u) => u.device_id === bot.deviceId)! });
      return server.botLists.get('bot_helper')!.epoch;
    };
    await expect(vouchAt(BOT_COUNT_MAX + 1)).rejects.toThrow('impossible number');
    expect(server.botLists.size).toBe(0);
    expect(await vouchAt(40 * 100_000)).toBe(4_000_001);
  });
});
