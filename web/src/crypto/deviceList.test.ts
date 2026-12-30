// What a browser does once another of its user's devices took it off the signed device list.
import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { CryptoEngine, NotVerified, type KeyServer } from './engine';
import { FakeKeyServer, TENANT } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { loadPQCFrom, pqc } from '../pqc/index';
import { TakenOff, Transient } from './records';
import { deleteCryptoStores, openCryptoStore } from './store';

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

const LAPTOP = 'bob_laptop';

async function open(server: FakeKeyServer, userId: string, storeName = userId, api: KeyServer = server.as(userId)): Promise<CryptoEngine> {
  const e = await CryptoEngine.open(userId, api, await openCryptoStore(storeName));
  opened.push(e);
  return e;
}

/** A new device ID for the laptop's browser, as the app makes it before verifying. */
async function newDevice(server: FakeKeyServer, old: CryptoEngine, api?: KeyServer): Promise<CryptoEngine> {
  old.close();
  const store = await openCryptoStore(LAPTOP);
  await CryptoEngine.resetDevice('u_bob', old.deviceId, store);
  store.close();
  const e = await open(server, 'u_bob', LAPTOP, api);
  expect(e.deviceId).not.toBe(old.deviceId);
  return e;
}

/** alice, and bob with a phone and a verified laptop, all in r1. */
async function people() {
  const server = new FakeKeyServer();
  const alice = await open(server, 'u_alice');
  await (await alice.prepareIdentity()).commit();
  const phone = await open(server, 'u_bob');
  const p = await phone.prepareIdentity();
  await p.commit();
  server.join('r1', 'u_alice', 'u_bob');
  const alone = server.masters.get('u_bob')!.device_list!; // before the laptop
  const api = server.as('u_bob');
  const laptop = await open(server, 'u_bob', LAPTOP, api);
  await laptop.restoreIdentity(p.recoveryKey);
  const listed = () => [...server.masters.get('u_bob')!.device_list!.device_ids];
  expect(listed()).toEqual([phone, laptop].map((e) => e.deviceId).sort());
  return { server, alice, phone, laptop, api, alone, rk: p.recoveryKey, listed };
}

let nextId = 1;
async function send(from: CryptoEngine, body = `message ${nextId}`) {
  return { id: `msg_${nextId++}`, room_id: 'r1', sender_id: from.userId, body: await from.encrypt('r1', { type: 'text', body }) };
}
async function reads(m: Awaited<ReturnType<typeof send>>, ...to: CryptoEngine[]): Promise<string[]> {
  return Promise.all(to.map(async (e) => {
    await e.receive();
    return (await e.decrypt(m)).state;
  }));
}
/** Sends a message whose room key could not go to the backup yet. */
async function keyWaits(e: CryptoEngine, api: KeyServer) {
  const { putBackup } = api;
  api.putBackup = async () => { throw new Transient('busy'); };
  const m = await send(e);
  await e.resumeWork().catch(() => undefined);
  api.putBackup = putBackup;
  return m;
}
/** The backup that runs by itself after a room key came or was made (backupSoon), refused ones too. */
const flush = (e: CryptoEngine) => e['locked'](() => e['identity'].flushBackup(true));
const OFF = { state: 'unverified', removed: expect.any(String) };

describe('a device another one took off the list', () => {
  it('stays off, whatever it does by itself, and counts for everybody once verified again', async () => {
    const { server, alice, phone, laptop, rk, listed } = await people();
    await phone.delistDevices([laptop.deviceId]);
    const off = await laptop.identityStatus();
    expect(off).toMatchObject(OFF);
    await laptop.resumeWork();
    // The ID that was taken off is never verified again.
    await expect(laptop.restoreIdentity(rk)).rejects.toBeInstanceOf(TakenOff);
    expect(await laptop.identityStatus()).toEqual(off);
    expect(listed()).toEqual([phone.deviceId]);

    const again = await newDevice(server, laptop);
    expect(await again.identityStatus()).toMatchObject(OFF);
    await again.resumeWork();
    expect(listed()).toEqual([phone.deviceId]);

    await again.restoreIdentity(rk);
    const st = await again.identityStatus();
    expect(st).toMatchObject({ state: 'verified' });
    expect(listed()).toEqual([phone, again].map((e) => e.deviceId).sort());
    expect(await phone.ownDeviceVerified(again.deviceId)).toBe(true);
    await alice.memberLeft('r1');
    expect(await reads(await send(alice), phone, again)).toEqual(['decrypted', 'decrypted']);
    // The next change of the list by another device keeps it.
    await phone.delistDevices(['NOT_LISTED_0001']);
    expect(listed()).toContain(again.deviceId);
    expect(await again.identityStatus()).toMatchObject({ state: 'verified' });
    // That is over: a later new ID lists itself, as any does.
    expect(await (await newDevice(server, again)).identityStatus()).toMatchObject({ state: 'verified' });
  });

  it('stays off when the server shows the identity again after it had none', async () => {
    const { server, phone, laptop, listed } = await people();
    await phone.delistDevices([laptop.deviceId]);
    const off = await laptop.identityStatus();
    const m = server.masters.get('u_bob')!;
    server.masters.delete('u_bob');
    expect(await laptop.identityStatus()).toMatchObject({ state: 'none', removed: expect.any(String) });
    server.masters.set('u_bob', m);
    expect(await laptop.identityStatus()).toEqual({ ...off, quarantined: true });
    expect(listed()).toEqual([phone.deviceId]);
  });

  it('writes nothing for the identity meanwhile, reads its history, and sends its waiting room keys afterwards', async () => {
    const { server, alice, phone, laptop, api, rk } = await people();
    const old = await send(alice);
    expect(await reads(old, laptop)).toEqual(['decrypted']);
    const waiting = await keyWaits(laptop, api);
    const store = await openCryptoStore(LAPTOP);
    const queued = async () => (await store.list('bq:')).length;
    expect(await queued()).toBeGreaterThan(0);

    const colleague = (await laptop.colleagueIdentity('u_alice'))!;
    await phone.delistDevices([laptop.deviceId]);
    // Seen before it signs, lists or sends anything.
    const writes = (['signDevice', 'reserveDeviceList', 'putDeviceList', 'putKeptDeviceList', 'putMaster', 'putPins', 'putBackup', 'pairingStart'] as const).map((k) => vi.spyOn(api, k));
    expect(await laptop.identityStatus()).toMatchObject(OFF);
    await laptop.resumeWork();
    await expect(laptop.encrypt('r1', { type: 'text', body: 'x' })).rejects.toBeInstanceOf(NotVerified);
    await expect(laptop.offerVerification()).rejects.toBeInstanceOf(NotVerified);
    await expect(laptop.markColleagueVerified('u_alice', colleague.theirs, true)).rejects.toBeInstanceOf(NotVerified);
    await expect(laptop.delistDevices([phone.deviceId])).rejects.toThrow('Only a verified device');
    expect(writes.map((w) => w.mock.calls.length)).toEqual(writes.map(() => 0));
    expect(await queued()).toBeGreaterThan(0);
    expect((await laptop.decrypt(old)).state).toBe('decrypted');

    const again = await newDevice(server, laptop);
    expect((await again.decrypt(old)).state).toBe('decrypted');
    await again.restoreIdentity(rk);
    await again.resumeWork();
    expect(await queued()).toBe(0);
    store.close();
    const tablet = await open(server, 'u_bob', 'bob_tablet');
    await tablet.restoreIdentity(rk);
    expect((await tablet.decrypt(waiting)).state).toBe('decrypted');
  });

  it('reads the newest list before a key backup, and sends the waiting keys once its new ID is listed', async () => {
    const { server, phone, laptop, api, rk, listed } = await people();
    const waiting = await keyWaits(laptop, api);
    const store = await openCryptoStore(LAPTOP);
    const queue = (await store.list('bq:')).map(([k]) => k);
    expect(queue.length).toBeGreaterThan(0);
    await phone.delistDevices([laptop.deviceId]);
    // Nothing else of this browser has read the list without it.
    expect(await laptop.removal()).toBeUndefined();
    const put = vi.spyOn(api, 'putBackup');
    await flush(laptop);
    expect(put).not.toHaveBeenCalled();
    expect(await laptop.identityStatus()).toMatchObject(OFF);
    expect((await store.list('bq:')).map(([k]) => k)).toEqual(queue);

    // The new ID is stored, and cannot be listed yet.
    const { reserveDeviceList } = api;
    api.reserveDeviceList = async () => { throw new Transient('busy'); };
    const again = await newDevice(server, laptop, api);
    await again.restoreIdentity(rk).catch(() => undefined);
    expect(await again['identity'].isVerified()).toBe(true);
    await flush(again);
    await again.identityStatus();
    await flush(again);
    expect(put).not.toHaveBeenCalled();
    expect(listed()).toEqual([phone.deviceId]);
    expect((await store.list('bq:')).map(([k]) => k)).toEqual(queue);

    api.reserveDeviceList = reserveDeviceList;
    await again.resumeWork();
    expect(listed()).toContain(again.deviceId);
    expect(put).toHaveBeenCalled();
    expect(await store.list('bq:')).toEqual([]);
    store.close();
    const tablet = await open(server, 'u_bob', 'bob_tablet');
    await tablet.restoreIdentity(rk);
    expect((await tablet.decrypt(waiting)).state).toBe('decrypted');
  });

  it('is not listed under a new ID by itself where its server row went too', async () => {
    const { server, phone, laptop, listed } = await people();
    await phone.delistDevices([laptop.deviceId]);
    server.devices.get('u_bob')!.delete(laptop.deviceId);
    const api = server.as('u_bob');
    const sign = vi.spyOn(api, 'signDevice');
    const again = await newDevice(server, laptop, api); // it never saw the list without it
    expect(await again.identityStatus()).toMatchObject(OFF);
    await again.resumeWork();
    expect(await again.identityStatus()).toMatchObject(OFF);
    expect(sign).not.toHaveBeenCalled();
    expect(listed()).toEqual([phone.deviceId]);
  });

  it.each([1000, 100_000])('stays off after a restore of the server that raised the list number by %i', async (jump) => {
    const secrets = { master: 'A'.repeat(43), backup: `${'B'.repeat(42)}A` };
    for (const rowGone of [false, true]) {
      const server = new FakeKeyServer();
      const phone = await open(server, 'u_bob', `phone_${rowGone}`);
      await (await phone.prepareIdentity(false, secrets)).commit();
      const api = server.as('u_bob');
      const laptop = await open(server, 'u_bob', LAPTOP, api);
      await laptop.restoreKeyring(secrets);
      const { epoch } = server.masters.get('u_bob')!.device_list!;
      server.restoreFrom(server.backup(), jump);
      await phone.delistDevices([laptop.deviceId]);
      const without = structuredClone(server.masters.get('u_bob')!.device_list!);
      expect(without.device_ids).toEqual([phone.deviceId]);
      expect(without.epoch).toBeGreaterThanOrEqual(epoch + jump);

      const sign = vi.spyOn(api, 'signDevice');
      let now = laptop;
      if (rowGone) {
        server.devices.get('u_bob')!.delete(laptop.deviceId);
        now = await newDevice(server, laptop, api);
      }
      const off = await now.identityStatus();
      expect(off).toMatchObject(OFF);
      await now.resumeWork();
      await expect(now.restoreKeyring(secrets)).rejects.toBeInstanceOf(TakenOff);
      expect(await now.identityStatus()).toEqual(off);
      expect(sign).not.toHaveBeenCalled();
      expect(server.masters.get('u_bob')!.device_list).toEqual(without);
      for (const e of opened.splice(0)) e.close();
      await deleteCryptoStores();
    }
  });

  it('goes on by itself with a verification that was cut short, for that device only', async () => {
    const { server, phone, laptop, rk, listed } = await people();
    await phone.delistDevices([laptop.deviceId]);
    await laptop.identityStatus();
    const api = server.as('u_bob');
    const { signDevice } = api;
    // Cut short before it is signed.
    const busy = async () => { throw new Transient('busy'); };
    Object.assign(api, { signDevice: busy, reserveDeviceList: busy });
    const second = await newDevice(server, laptop, api);
    await second.restoreIdentity(rk).catch(() => undefined);
    expect(listed()).toEqual([phone.deviceId]);
    // Its device is replaced before it was listed: that is a new verification to start.
    const third = await newDevice(server, second, api);
    expect(await third.identityStatus()).toMatchObject(OFF);
    // Cut short between signing and listing.
    api.signDevice = signDevice;
    await third.restoreIdentity(rk).catch(() => undefined);
    expect(listed()).toEqual([phone.deviceId]);
    third.close();
    const after = await open(server, 'u_bob', LAPTOP); // a reload
    expect(after.deviceId).toBe(third.deviceId);
    await vi.waitFor(async () => expect(await after.identityStatus()).toMatchObject({ state: 'verified' }));
    expect(listed()).toEqual([phone, after].map((e) => e.deviceId).sort());
    expect(await phone.ownDeviceVerified(after.deviceId)).toBe(true);
  });

  it('is taken off again while its new verification is under way', async () => {
    const { server, phone, laptop, rk, listed } = await people();
    await phone.delistDevices([laptop.deviceId]);
    const first = await laptop.identityStatus();
    const again = await newDevice(server, laptop);
    await again.restoreIdentity(rk);
    await phone.delistDevices([again.deviceId]);
    const st = await again.identityStatus();
    expect(st).toMatchObject(OFF);
    expect((st as { removed: string }).removed).not.toBe((first as { removed: string }).removed);
    expect(listed()).toEqual([phone.deviceId]);
  });

  it('may make a new identity', async () => {
    const { phone, laptop, listed } = await people();
    await phone.delistDevices([laptop.deviceId]);
    expect(await laptop.identityStatus()).toMatchObject(OFF);
    await (await laptop.prepareIdentity(true)).commit();
    expect(await laptop.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed()).toEqual([laptop.deviceId]);
  });

  it('needs the sign-in made for this removal where a keyring unlocks', async () => {
    const secrets = { master: 'A'.repeat(43), backup: `${'B'.repeat(42)}A` };
    const server = new FakeKeyServer();
    const phone = await open(server, 'u_bob');
    await (await phone.prepareIdentity(false, secrets)).commit();
    const laptop = await open(server, 'u_bob', LAPTOP);
    await laptop.restoreKeyring(secrets);
    await phone.delistDevices([laptop.deviceId]);
    const { removed } = (await laptop.identityStatus()) as { removed: string };
    const again = await newDevice(server, laptop);
    for (const other of [undefined, 'another']) await expect(again.restoreKeyring(secrets, other)).rejects.toBeInstanceOf(TakenOff);
    expect(server.masters.get('u_bob')!.device_list!.device_ids).toEqual([phone.deviceId]);
    await again.restoreKeyring(secrets, removed);
    expect(await again.identityStatus()).toMatchObject({ state: 'verified' });
  });

  it('is noticed while a new ID takes on an identity it did not hold', async () => {
    const secrets = { master: 'A'.repeat(43), backup: `${'B'.repeat(42)}A` };
    const server = new FakeKeyServer();
    const phone = await open(server, 'u_bob');
    await (await phone.prepareIdentity(false, secrets)).commit();
    const api = server.as('u_bob');
    // Not put back meanwhile: the server wants a fresher sign-in for that.
    api.putMaster = async () => { throw Object.assign(new Error('confirm'), { status: 403 }); };
    const laptop = await open(server, 'u_bob', LAPTOP, api);
    await laptop.restoreKeyring(secrets);
    const m = server.masters.get('u_bob')!;
    server.masters.delete('u_bob');
    expect(await laptop.identityStatus()).toMatchObject({ state: 'none' }); // set aside
    const again = await newDevice(server, laptop, api);
    await again.identityStatus();
    server.masters.set('u_bob', m);
    await phone.delistDevices([laptop.deviceId]);
    const sign = vi.spyOn(api, 'signDevice');
    await expect(again.restoreKeyring(secrets)).rejects.toBeInstanceOf(TakenOff);
    const off = await again.identityStatus();
    expect(off).toMatchObject(OFF);
    expect(sign).not.toHaveBeenCalled();
    expect(m.device_list!.device_ids).toEqual([phone.deviceId]);
    await again.restoreKeyring(secrets, (off as { removed: string }).removed);
    expect(await again.identityStatus()).toMatchObject({ state: 'verified' });
    expect(server.masters.get('u_bob')!.device_list!.device_ids).toEqual([phone, again].map((e) => e.deviceId).sort());
  });
});

describe('a device nobody else took off the list', () => {
  it('knows its own removal again where the answer to it was lost', async () => {
    const { server, phone, laptop, api, listed } = await people();
    const { putDeviceList } = api;
    api.putDeviceList = async (...a) => {
      await putDeviceList(...a);
      throw new Transient('no answer');
    };
    await expect(laptop.delistDevices([laptop.deviceId])).rejects.toBeInstanceOf(Transient);
    expect(listed()).toEqual([phone.deviceId]);
    const again = await newDevice(server, laptop);
    expect(await again.identityStatus()).toMatchObject({ state: 'verified' });
    // Known for good, also under later lists.
    await phone.delistDevices(['NOT_LISTED_0001']);
    expect(await again.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed()).toEqual([phone, again].map((e) => e.deviceId).sort());
  });

  it.each(['at once', 'under a new ID'])('is to be verified where another device took it off after its own try failed, seen %s', async (seen) => {
    const { server, phone, laptop, api, listed } = await people();
    api.putDeviceList = async () => { throw new Transient('no answer'); };
    await expect(laptop.delistDevices([laptop.deviceId])).rejects.toBeInstanceOf(Transient);
    const { epoch } = server.reservations.get('u_bob')!;
    await phone.delistDevices([laptop.deviceId]); // an equal list, under the same number
    expect(server.masters.get('u_bob')!.device_list!.epoch).toBe(epoch + 1);
    if (seen === 'at once') expect(await laptop.identityStatus()).toMatchObject(OFF);
    const again = await newDevice(server, laptop);
    expect(await again.identityStatus()).toMatchObject(OFF);
    expect(listed()).toEqual([phone.deviceId]);
  });

  it('lists its new ID after a sign-out that did not finish, and takes its old one off', async () => {
    const { server, phone, laptop, listed } = await people();
    await laptop.delistDevices([laptop.deviceId]);
    const second = await newDevice(server, laptop);
    expect(await second.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed()).toEqual([phone, second].map((e) => e.deviceId).sort());

    // An ID given up without that, taken off by the next one, also over a reload.
    const third = await newDevice(server, second);
    await third.delistDevices([second.deviceId]);
    third.close();
    const after = await open(server, 'u_bob', LAPTOP);
    expect(await after.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed()).toEqual([phone, after].map((e) => e.deviceId).sort());
  });

  it('lists its new ID where the server only lost its row', async () => {
    const { server, phone, laptop, listed } = await people();
    server.devices.get('u_bob')!.delete(laptop.deviceId);
    const again = await newDevice(server, laptop);
    expect(await again.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed()).toContain(again.deviceId);
    expect(await phone.ownDeviceVerified(again.deviceId)).toBe(true);
    // Its old ID, taken off by another device later, says nothing about the new one.
    await phone.delistDevices([laptop.deviceId]);
    expect(await again.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed()).toEqual([phone, again].map((e) => e.deviceId).sort());
  });

  it('finishes a sign-out that another device got ahead of', async () => {
    const { server, phone, laptop, listed } = await people();
    await phone.delistDevices([laptop.deviceId]);
    await laptop.delistDevices([laptop.deviceId]);
    expect(listed()).toEqual([phone.deviceId]);
    // The other device was first: signed in again after all, this one is to be verified.
    expect(await (await newDevice(server, laptop)).identityStatus()).toMatchObject(OFF);
  });

  it('keeps backing up while the server shows an older list, and asks nothing with nothing to send', async () => {
    const { server, laptop, api, alone } = await people();
    await laptop.resumeWork();
    const read = vi.spyOn(api, 'getMaster');
    await flush(laptop);
    expect(read).not.toHaveBeenCalled();
    await keyWaits(laptop, api);
    server.masters.get('u_bob')!.device_list = alone;
    server.refusesKept = true;
    const put = vi.spyOn(api, 'putBackup');
    read.mockClear();
    await flush(laptop);
    expect(put).toHaveBeenCalledTimes(1);
    expect(read).toHaveBeenCalledTimes(1);
    const store = await openCryptoStore(LAPTOP);
    expect(await store.list('bq:')).toEqual([]);
    store.close();
    expect(await laptop.identityStatus()).toMatchObject({ state: 'rollback' });
    expect(await laptop.removal()).toBeUndefined();
  });

  it('is not taken off by an older list, or by two at one number', async () => {
    const { server, phone, laptop, alone, rk, listed } = await people();
    const m = server.masters.get('u_bob')!;
    const newest = m.device_list!;
    await phone.delistDevices([laptop.deviceId]);
    const without = m.device_list!;
    server.refusesKept = true;
    for (const shown of [undefined, alone]) {
      m.device_list = shown;
      expect(await laptop.identityStatus()).not.toHaveProperty('removed');
    }
    m.device_list = newest;
    expect(await laptop.identityStatus()).toMatchObject({ state: 'verified' });
    expect(listed()).toContain(laptop.deviceId);
    // A list without it, signed under the number of the one it has seen.
    const seed = pqc.recoveryUnwrap(pqc.recoveryParse(rk), 'master-key', TENANT, 'u_bob', m.recovery.wrapped_master_key);
    m.device_list = { epoch: newest.epoch, device_ids: without.device_ids, signature: pqc.signDeviceList(seed, TENANT, 'u_bob', m.version, newest.epoch, without.device_ids) };
    expect(await laptop.identityStatus()).toMatchObject({ state: 'fork' });
  });
});
