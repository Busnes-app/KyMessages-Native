import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { CryptoEngine, type RoomInner } from './engine';
import { FakeKeyServer, TENANT } from './fakeKeyServer';
import { heldOnlyHere } from './identity';
import { InboundGroupSession, loadCryptoSync } from './index';
import { backupCoverKey, backupQueueKey, type InboundRecord } from './records';
import { deleteCryptoStores, openCryptoStore, type CryptoStore } from './store';
import { loadPQCFrom, pqc } from '../pqc/index';
import { openMessage } from '../chat/e2ee';
import { parseMessage } from '../chat/types';

// A room key whose sender signed out before it was read (InboundRecord.vouched, spec §3.1): in the
// key backup, but it never says which version of a message is the newest.
beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
interface Device { e: CryptoEngine; store: CryptoStore }
let server: FakeKeyServer;
let alice: Device & { recoveryKey: string };
let bob: Device & { recoveryKey: string };
let n = 0;
const open: { close(): void }[] = [];
async function device(user: string): Promise<Device> {
  const name = `${user}-${n++}`;
  const e = await CryptoEngine.open(user, server.as(user), await openCryptoStore(name));
  const store = await openCryptoStore(name);
  open.push(e, store);
  return { e, store };
}
async function person(user: string) {
  const d = await device(user);
  const p = await d.e.prepareIdentity();
  await p.commit();
  return { ...d, recoveryKey: p.recoveryKey };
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
const seal = (from: Device, inner: Omit<RoomInner, 'room_id'>) => from.e.encrypt('r', inner);
const hello = () => seal(alice, { type: 'text', body: 'hello' });
const at = (body: string) => ({ id: 'm1', room_id: 'r', sender_id: 'u_alice', body });
const row = async (d: Device, body: string) => {
  const m = await openMessage(parseMessage({ ...at(body), encoding: 'e2ee_room_v1' }), d.e);
  return [m.body, m.e2ee];
};
async function signOut(d: Device) {
  await d.e.delistDevices([d.e.deviceId]);
  server.devices.get(d.e.userId)!.delete(d.e.deviceId);
}
const mail = () => server.mail.get(`u_bob\n${bob.e.deviceId}`)!;
const list = () => server.masters.get('u_alice')!.device_list!;
const seed = () => pqc.recoveryUnwrap(pqc.recoveryParse(alice.recoveryKey), 'master-key', TENANT, 'u_alice', server.masters.get('u_alice')!.recovery.wrapped_master_key);
/** Alice's next message carries the session's key again, from there on. */
async function reshare() {
  const out = (await alice.store.get<{ shared: Record<string, string> }>('out:r'))!;
  delete out.shared[`u_bob\n${bob.e.deviceId}`];
  await alice.store.write([['out:r', out]]);
}
const unsigned = (i: number) => { delete (mail()[i].sender_keys as { master_signature?: unknown }).master_signature; };
const primary = async (d: Device) => (await d.store.list<InboundRecord>('in:')).filter(([, r]) => r.sender_user === 'u_alice')[0];
const covers = async (d: Device) => (await d.store.list<InboundRecord>('inb:')).map(([, r]) => r);
const keys = async (d: Device) => (await d.store.list<InboundRecord>('in:')).map(([, r]) => r).filter((r) => r.sender_user === 'u_alice');
const repickle = (pickle: string, from: Uint8Array, to: Uint8Array) => {
  const s = InboundGroupSession.fromPickle(pickle, from);
  try {
    return s.pickle(to);
  } finally {
    s.free();
  }
};
async function newBrowser() {
  const next = await device('u_bob');
  await next.e.restoreIdentity(bob.recoveryKey);
  return next;
}

describe('a key from a device that signed out before it was read', () => {
  it('goes to the key backup, marked, and stays marked when a restored browser saves it again', async () => {
    const m = await hello();
    await signOut(alice);
    await bob.e.receive();
    expect(await keys(bob)).toMatchObject([{ verified: false, vouched: true }]);
    expect(await row(bob, m)).toEqual(['hello', { kind: 'decrypted', trust: 'unverified' }]);
    await bob.e.finishBackup();
    expect(await heldOnlyHere(bob.store)).toBe(false);

    const second = await newBrowser();
    expect(await row(second, m)).toEqual(['hello', { kind: 'decrypted', trust: 'backup-unproven' }]);
    server.backups.clear();
    await second.store.write((await second.store.list('in:')).map(([k]): [string, unknown] => [backupQueueKey(k), k]));
    await second.e.finishBackup();
    expect(await row(await newBrowser(), m)).toEqual(['hello', { kind: 'decrypted', trust: 'backup-unproven' }]);
  });

  it('an earlier part of a session goes there too, beside the part from a listed device', async () => {
    const first = await hello();
    await bob.e.receive();
    const [[ik, held]] = (await bob.store.list<InboundRecord>('in:')).filter(([, r]) => r.sender_user === 'u_alice');
    await bob.e.finishBackup();
    server.backups.clear();
    await bob.store.write([[ik, { ...held, verified: false, vouched: true }]]);
    await reshare();
    const second = await seal(alice, { type: 'text', body: 'second' });
    await bob.e.receive();
    expect(await bob.store.list('inb:')).toMatchObject([[expect.any(String), { vouched: true }]]);
    await bob.e.finishBackup();
    expect(await heldOnlyHere(bob.store)).toBe(false);
    const next = await newBrowser();
    expect((await row(next, first))[0]).toBe('hello');
    // The backup holds one entry a session, the earliest: the later part is unproven too then.
    expect(await bob.e.decrypt({ ...at(second), id: 'm2' })).toMatchObject({ state: 'decrypted', authenticated: true, proven: true });
    expect(await next.e.decrypt({ ...at(second), id: 'm2' })).toMatchObject({ state: 'decrypted', restored: true, proven: false });
  });

  it.each(['first', 'last'])('stays in charge, and in the backup, beside an earlier part without a signature that arrives %s', async (when) => {
    const first = await hello();
    await reshare();
    const second = { ...at(await seal(alice, { type: 'text', body: 'second' })), id: 'm2' };
    await signOut(alice);
    unsigned(0);
    if (when === 'last') mail().reverse();
    await bob.e.receive();
    expect((await primary(bob))[1]).toMatchObject({ first_index: 1, vouched: true });
    expect(await covers(bob)).toMatchObject([{ first_index: 0, verified: false }]);
    expect((await covers(bob))[0].vouched).toBeUndefined();
    expect((await row(bob, first))[0]).toBe('hello');
    await bob.e.finishBackup();
    const next = await newBrowser();
    expect((await next.e.decrypt(second)).state).toBe('decrypted');
    expect(await next.e.decrypt(at(first))).toMatchObject({ state: 'failed' });
  });

  it('takes over from a copy without a signature that reaches as far', async () => {
    await hello();
    await reshare();
    const second = { ...at(await seal(alice, { type: 'text', body: 'second' })), id: 'm2' };
    await signOut(alice);
    unsigned(0);
    const [late] = mail().splice(1);
    await bob.e.receive();
    const [k, held] = await primary(bob);
    await bob.store.write([[k, { ...held, first_index: 1 }]]);
    mail().push(late);
    await bob.e.receive();
    expect((await primary(bob))[1]).toMatchObject({ first_index: 1, vouched: true });
    await bob.e.finishBackup();
    expect((await (await newBrowser()).e.decrypt(second)).state).toBe('decrypted');
  });

  it.each([[0, 0], [9, 1]])('never takes over from a restored copy of a listed device (from message %i on)', async (from, beside) => {
    await hello();
    await reshare();
    await seal(alice, { type: 'text', body: 'second' });
    await signOut(alice);
    const [late] = mail().splice(1);
    await bob.e.receive();
    const [k, held] = await primary(bob);
    const { vouched: _, ...rest } = held;
    const restored = { ...rest, verified: true, from_backup: true, first_index: from };
    await bob.store.write([[k, restored]], [backupQueueKey(k)]);
    mail().push(late);
    await bob.e.receive();
    expect((await primary(bob))[1]).toEqual(restored);
    // What reaches further back than it goes beside it.
    expect(await covers(bob)).toMatchObject(Array(beside).fill({ first_index: 1, vouched: true }));
  });

  it('a marked entry of the backup goes beside a restored copy without the mark', async () => {
    await hello();
    await signOut(alice);
    await bob.e.receive();
    await bob.e.finishBackup();
    const [k, held] = await primary(await newBrowser());
    const { vouched: _, ...rest } = held;
    const next = await device('u_bob');
    await next.store.write([[k, { ...rest, verified: true, first_index: 4 }]]);
    await next.e.restoreIdentity(bob.recoveryKey);
    expect((await primary(next))[1]).toMatchObject({ first_index: 4, verified: true });
    expect(await covers(next)).toMatchObject([{ first_index: 0, vouched: true, from_backup: true }]);
  });

  /** A new browser of Bob's that holds copies of a session beside the backup's one, from `entry` on. */
  async function restoredBeside(entry: number, marked: boolean, held: Partial<InboundRecord>, cover?: Partial<InboundRecord>) {
    const ms: { id: string; room_id: string; sender_id: string; body: string }[] = [];
    for (let i = 0; i < 3; i++) {
      if (i > 0) await reshare();
      ms.push({ ...at(await hello()), id: `m${i}` });
    }
    await signOut(alice);
    const all = mail().splice(0);
    // The same session read from each of its messages on, by a browser of its own.
    const copies: InboundRecord[] = [];
    let k = '';
    for (const m of all) {
      for (const [ik] of await bob.store.list('in:')) await bob.store.write([], [ik]);
      mail().push(m);
      await bob.e.receive();
      const [ik, r] = await primary(bob);
      copies.push(r);
      k = ik;
    }
    const { vouched: _, ...plain } = copies[entry];
    await bob.store.write([[k, marked ? copies[entry] : { ...plain, verified: true }], [backupQueueKey(k), k]]);
    server.backups.clear();
    await bob.e.finishBackup();
    // Pickles open with the key of their own browser, so the copies are read in anew.
    const next = await device('u_bob');
    const pick = (r: Partial<InboundRecord>): InboundRecord => {
      const { vouched: _v, ...rest } = copies[r.first_index!];
      return { ...rest, pickle: repickle(copies[r.first_index!].pickle, bobKey, nextKey), ...r };
    };
    const [bobKey, nextKey] = [await bob.store.pickleKey(), await next.store.pickleKey()];
    await next.store.write([[k, pick(held)], [backupQueueKey(k), k], ...(cover ? [[backupCoverKey(copies[0].sender_key, k.split(':')[2]), pick(cover)] as [string, unknown]] : [])]);
    await next.e.restoreIdentity(bob.recoveryKey);
    return { next, ms };
  }

  it('an earlier marked entry of the backup never takes the place of a cover without the mark', async () => {
    const { next, ms } = await restoredBeside(0, true, { first_index: 2, verified: true }, { first_index: 1, verified: true, from_backup: true });
    expect((await primary(next))[1]).toMatchObject({ first_index: 2, verified: true });
    expect(await covers(next)).toMatchObject([{ first_index: 1, verified: true, from_backup: true }]);
    expect((await covers(next))[0].vouched).toBeUndefined();
    expect((await next.e.decrypt(ms[1])).state).toBe('decrypted');
  });

  it.each<[string, Partial<InboundRecord>, boolean]>([
    ['an unverified', { verified: false }, false],
    ['a marked', { verified: false, vouched: true }, true],
  ])('an entry without the mark takes over from %s copy that reaches further back', async (_, held, saved) => {
    const { next, ms } = await restoredBeside(1, false, { first_index: 0, ...held });
    expect((await primary(next))[1]).toMatchObject({ first_index: 1, verified: true, from_backup: true });
    expect(await covers(next)).toMatchObject([{ first_index: 0, ...held }]);
    expect(await next.e.decrypt(ms[1])).toMatchObject({ state: 'decrypted', proven: true });
    expect(await next.e.decrypt(ms[0])).toMatchObject({ state: 'decrypted', proven: false });
    // The copy it moved aside still goes to the backup, if it belongs there.
    await next.e.finishBackup();
    expect((await (await newBrowser()).e.decrypt(ms[0])).state).toBe(saved ? 'decrypted' : 'failed');
  });

  it('never decides which edit is the newest, here or after a restore', async () => {
    const laptop = await device('u_alice');
    await laptop.e.restoreIdentity(alice.recoveryKey);
    const v1 = await seal(alice, { type: 'edit', body: 'v1', message_id: 'm1', revision: 1 });
    const v9 = await seal(laptop, { type: 'edit', body: 'v9', message_id: 'm1', revision: 9 });
    await signOut(laptop);
    await bob.e.receive();
    expect((await keys(bob)).map((r) => [r.verified, r.vouched]).sort()).toEqual([[false, true], [true, undefined]]);
    await bob.e.finishBackup();
    for (const [d, proven, not] of [[bob, undefined, 'unverified'], [await newBrowser(), 'backup', 'backup-unproven']] as const) {
      const [old, late] = [{ kind: 'decrypted', ...(proven ? { trust: proven } : {}) }, { kind: 'decrypted', trust: not }];
      expect(await row(d, v9)).toEqual(['v9', late]);
      expect(await d.store.list('rev:')).toEqual([]);
      expect(await row(d, v1)).toEqual(['v1', old]);
      expect(await row(d, v9)).toEqual(['v9', late]);
      expect(await d.store.list('rev:')).toMatchObject([[expect.any(String), { n: 1 }]]);
      expect(await row(d, v1)).toEqual(['v1', old]);
    }
  });
});

/** Alice starts over on a new browser; Bob is told, and accepts it or not. */
async function reset(accept: boolean) {
  const again = await device('u_alice');
  await (await again.e.prepareIdentity(true)).commit();
  await bob.e.verifiedDevices(['u_alice']);
  const changes = await bob.e.identityChanges();
  expect(changes).toHaveLength(1);
  if (accept) await bob.e.acceptIdentity('u_alice', changes[0].previous, changes[0].fingerprint);
}

let first: ReturnType<typeof list>;
describe('stays out of the key backup', () => {
  it.each<[string, () => Promise<void> | void]>([
    ['without a signature', () => { for (const m of mail()) delete (m.sender_keys as { master_signature?: unknown }).master_signature; }],
    ['signed by another identity', () => {
      const k = mail()[0].sender_keys!;
      const { seed: other } = pqc.masterGenerate();
      k.master_signature = pqc.signDeviceV3(other, TENANT, 'u_alice', k.device_id, k.curve25519, k.ed25519, k.xwing_key!);
    }],
    ['signed for another device', async () => {
      const laptop = await device('u_alice');
      await laptop.e.restoreIdentity(alice.recoveryKey);
      const { master_signature, xwing_key } = server.devices.get('u_alice')!.get(laptop.e.deviceId)!;
      Object.assign(mail()[0].sender_keys!, { master_signature, xwing_key });
    }],
    ['signed by the identity before a reset', () => reset(true)],
    ['while a changed identity is not accepted', () => reset(false)],
    ['when the server shows an older device list', async () => {
      await bob.e.verifiedDevices(['u_alice']); // Bob sees the newest
      server.masters.get('u_alice')!.device_list = first;
    }],
    ['when the server shows two lists of one epoch', async () => {
      await bob.e.verifiedDevices(['u_alice']);
      const { epoch } = list();
      const ids = ['OTHER_DEVICE_01'];
      server.masters.get('u_alice')!.device_list = { epoch, device_ids: ids, signature: pqc.signDeviceList(seed(), TENANT, 'u_alice', server.masters.get('u_alice')!.version, epoch, ids) };
    }],
    ['when a newer list names the device again', async () => {
      await bob.e.verifiedDevices(['u_alice']); // Bob sees it gone
      const m = server.masters.get('u_alice')!;
      const [epoch, ids] = [list().epoch + 1, [alice.e.deviceId]];
      m.device_list = { epoch, device_ids: ids, signature: pqc.signDeviceList(seed(), TENANT, 'u_alice', m.version, epoch, ids) };
    }],
    ['when the server shows no device list', () => { delete server.masters.get('u_alice')!.device_list; }],
    ['when the sender left the room', () => server.leave('r', 'u_alice')],
  ])('%s', async (_, change) => {
    await bob.e.verifiedDevices(['u_alice']); // Bob knows Alice's identity
    first = structuredClone(list());
    const m = await hello();
    await signOut(alice);
    await change();
    await bob.e.receive();
    expect((await bob.e.decrypt(at(m))).state).toBe('decrypted'); // it still reads here
    await bob.e.finishBackup();
    expect(await heldOnlyHere(bob.store)).toBe(true);
    const sessions = (await keys(bob)).map((r) => r.sender_key);
    expect([...(server.backups.get('u_bob')?.values() ?? [])].filter((b) => sessions.includes(b.sender_key))).toEqual([]);
    expect((await (await newBrowser()).e.decrypt(at(m))).state).toBe('waiting');
  });
});
