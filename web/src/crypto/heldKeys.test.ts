import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { CryptoEngine, type SealedMessage } from './engine';
import { FakeKeyServer, TENANT } from './fakeKeyServer';
import { heldOnlyHere } from './identity';
import { loadCryptoSync } from './index';
import { Transient, type InboundRecord } from './records';
import { deleteCryptoStores, openCryptoStore, type CryptoStore } from './store';
import { loadPQCFrom, pqc } from '../pqc/index';

// Room keys that stayed out of the key backup as they arrived, and go there later (spec §3.1): the
// sender had left the room, or their changed identity was not accepted yet.
beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
interface Device { e: CryptoEngine; store: CryptoStore; name: string }
let server: FakeKeyServer;
let alice: Device & { recoveryKey: string };
let bob: Device & { recoveryKey: string };
let n = 0;
const open: { close(): void }[] = [];
async function device(user: string, name = `${user}-${n++}`): Promise<Device> {
  const e = await CryptoEngine.open(user, server.as(user), await openCryptoStore(name));
  const store = await openCryptoStore(name);
  open.push(e, store);
  return { e, store, name };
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
  await bob.e.verifiedDevices(['u_alice']); // Bob knows Alice's identity
});
afterEach(async () => {
  vi.restoreAllMocks();
  for (const o of open.splice(0)) o.close();
  await deleteCryptoStores();
});
const send = async (from: Device, body: string): Promise<SealedMessage> => ({
  id: `m_${n++}`, room_id: 'r', sender_id: from.e.userId, body: await from.e.encrypt('r', { type: 'text', body }),
});
/** The sender's next message carries the session's key again, from there on. */
async function reshare(from: Device) {
  const out = (await from.store.get<{ shared: Record<string, string> }>('out:r'))!;
  delete out.shared[`u_bob\n${bob.e.deviceId}`];
  await from.store.write([['out:r', out]]);
}
async function signOut(d: Device) {
  await d.e.delistDevices([d.e.deviceId]);
  server.devices.get(d.e.userId)!.delete(d.e.deviceId);
}
const mail = () => server.mail.get(`u_bob\n${bob.e.deviceId}`)!;
const text = async (d: Device, m: SealedMessage) => {
  const r = await d.e.decrypt(m);
  return r.state === 'decrypted' ? r.inner.body : r.state;
};
/** Bob's keys from one device, primary and cover. */
const from = async (d: Device, sender: Device) =>
  [...(await d.store.list<InboundRecord>('in:')), ...(await d.store.list<InboundRecord>('inb:'))].map(([, r]) => r).filter((r) => r.sender_device === sender.e.deviceId);
const kept = () => bob.store.list('held:');
async function onNewBrowser(m: SealedMessage) {
  const next = await device('u_bob');
  await next.e.restoreIdentity(bob.recoveryKey);
  return text(next, m);
}

describe('the sender left the room before their key was read', () => {
  it('goes to the backup once a message of theirs in the room opens with it', async () => {
    const m = await send(alice, 'hello');
    server.leave('r', 'u_alice');
    await bob.e.receive();
    await bob.e.finishBackup();
    // The key alone proves no membership.
    expect(await heldOnlyHere(bob.store)).toBe(true);
    expect(await onNewBrowser(m)).toBe('waiting');
    expect(await text(bob, m)).toBe('hello');
    // The message shows once the key is saved (keySaved): no further step is needed.
    expect(await heldOnlyHere(bob.store)).toBe(false);
    expect(await bob.store.list('bq:')).toEqual([]);
    expect(await onNewBrowser(m)).toBe('hello');
  });

  it.each<[string, (m: SealedMessage) => SealedMessage]>([
    ['said to be in another room', (m) => ({ ...m, room_id: 'r2' })],
    ['said to be from somebody else', (m) => ({ ...m, sender_id: 'u_carol' })],
    ['damaged', (m) => {
      const env = JSON.parse(m.body) as { ciphertext: string };
      return { ...m, body: JSON.stringify({ ...env, ciphertext: `${env.ciphertext.slice(0, -8)}AAAAAAAA` }) };
    }],
  ])('stays out when the message is %s', async (_, change) => {
    const m = await send(alice, 'hello');
    server.leave('r', 'u_alice');
    await bob.e.receive();
    expect(await text(bob, change(m))).toBe('failed');
    await bob.e.finishBackup();
    expect(await from(bob, alice)).toMatchObject([{ outside: true }]);
    expect(await onNewBrowser(m)).toBe('waiting');
  });

  it('stays out when the message is a replay of another one', async () => {
    const m = await send(alice, 'hello');
    await bob.store.write([[`seen:${alice.e.curve25519}:${(JSON.parse(m.body) as { session_id: string }).session_id}:0`, 'm_other']]);
    server.leave('r', 'u_alice');
    await bob.e.receive();
    expect(await text(bob, m)).toBe('failed');
    expect(await from(bob, alice)).toMatchObject([{ outside: true }]);
  });

  it('a key nobody vouches for stays out, also after its message opened', async () => {
    const m = await send(alice, 'hello');
    await signOut(alice);
    delete (mail()[0].sender_keys as { master_signature?: unknown }).master_signature;
    server.leave('r', 'u_alice');
    await bob.e.receive();
    expect(await text(bob, m)).toBe('hello');
    await bob.e.finishBackup();
    expect(await heldOnlyHere(bob.store)).toBe(true);
    expect(await onNewBrowser(m)).toBe('waiting');
  });

  it('a signed-out sender who left the room keeps the mark', async () => {
    const m = await send(alice, 'hello');
    await signOut(alice);
    server.leave('r', 'u_alice');
    await bob.e.receive();
    expect(await text(bob, m)).toBe('hello');
    expect(await from(bob, alice)).toMatchObject([{ verified: false, vouched: true }]);
    const next = await device('u_bob');
    await next.e.restoreIdentity(bob.recoveryKey);
    expect(await next.e.decrypt(m)).toMatchObject({ state: 'decrypted', authenticated: false, proven: false });
  });

  it('shows the message when this browser cannot store that the key may go', async () => {
    const m = await send(alice, 'hello');
    server.leave('r', 'u_alice');
    await bob.e.receive();
    const inner = (bob.e as unknown as { store: CryptoStore }).store;
    const transact = inner.transact.bind(inner);
    vi.spyOn(inner, 'transact').mockImplementation((keys, next) => (keys[0].startsWith('in:') ? Promise.reject(new Transient('full')) : transact(keys, next)));
    expect(await text(bob, m)).toBe('hello');
    vi.restoreAllMocks();
    expect(await text(bob, m)).toBe('hello');
    expect(await onNewBrowser(m)).toBe('hello');
  });
});

/** Alice starts over on a new browser, which Bob has not accepted. */
async function startOver(): Promise<Device & { recoveryKey: string }> {
  const again = await device('u_alice');
  const p = await again.e.prepareIdentity(true);
  await p.commit();
  return { ...again, recoveryKey: p.recoveryKey };
}
async function accept(d: Device = bob) {
  const changes = await d.e.identityChanges();
  expect(changes).toHaveLength(1);
  await d.e.acceptIdentity('u_alice', changes[0].previous, changes[0].fingerprint);
}
const listOf = () => server.masters.get('u_alice')!.device_list!;
const sign = (recoveryKey: string, epoch: number, ids: string[]) => {
  const m = server.masters.get('u_alice')!;
  const seed = pqc.recoveryUnwrap(pqc.recoveryParse(recoveryKey), 'master-key', TENANT, 'u_alice', m.recovery.wrapped_master_key);
  return { epoch, device_ids: ids, signature: pqc.signDeviceList(seed, TENANT, 'u_alice', m.version, epoch, ids) };
};

describe('the changed identity of the sender is accepted after their key was read', () => {
  it.each([['is still signed in', false], ['has signed out', true]])('goes to the backup when the sender %s', async (_, gone) => {
    const again = await startOver();
    const m = await send(again, 'after');
    if (gone) await signOut(again);
    await bob.e.receive();
    expect(await text(bob, m)).toBe('after');
    await bob.e.finishBackup();
    expect(await heldOnlyHere(bob.store)).toBe(true);
    await accept();
    await bob.e.finishBackup();
    expect(await heldOnlyHere(bob.store)).toBe(false);
    expect(await kept()).toEqual([]); // nothing is kept for it any longer
    // It never authenticates, and never says which edit is the newest.
    expect(await from(bob, again)).toMatchObject([{ verified: false, vouched: true }]);
    expect(await bob.e.decrypt(m)).toMatchObject({ authenticated: false, proven: false });
    expect(await onNewBrowser(m)).toBe('after');
  });

  it('takes the later part of a session and the earlier one', async () => {
    const again = await startOver();
    const first = await send(again, 'first');
    await reshare(again);
    const second = await send(again, 'second');
    mail().reverse();
    await bob.e.receive();
    await accept();
    await bob.e.finishBackup();
    expect((await from(bob, again)).every((r) => r.vouched)).toBe(true);
    expect(await onNewBrowser(first)).toBe('first');
    expect(await onNewBrowser(second)).toBe('second');
  });

  it('leaves a key without a kept signature out, also while its device is listed', async () => {
    const again = await startOver();
    const m = await send(again, 'after');
    await bob.e.receive();
    await bob.store.write([], (await bob.store.list('held:')).map(([k]) => k));
    await accept();
    await bob.e.finishBackup();
    expect(await onNewBrowser(m)).toBe('waiting');
  });

  it.each([['is still signed in', false], ['has signed out', true]])('takes only the keys that came under the accepted identity when one device had two, and it %s', async (_, gone) => {
    const again = await startOver();
    const first = await send(again, 'first');
    await bob.e.receive();
    // The same browser starts over once more: the same device keys, signed by another identity.
    const p = await again.e.prepareIdentity(true);
    await p.commit();
    await again.store.write([], ['out:r']); // a new session
    const second = await send(again, 'second');
    if (gone) await signOut(again);
    await bob.e.receive();
    expect(await kept()).toHaveLength(2);
    expect(new Set((await from(bob, again)).map((r) => r.sender_key)).size).toBe(1);
    await bob.e.verifiedDevices(['u_alice']);
    await accept();
    await bob.e.finishBackup();
    expect(await kept()).toEqual([]);
    expect((await from(bob, again)).map((r) => r.vouched === true).sort()).toEqual([false, true]);
    expect(await text(bob, first)).toBe('first');
    expect(await onNewBrowser(first)).toBe('waiting');
    expect(await onNewBrowser(second)).toBe('second');
  });

  it('is accepted, and checked later, when this browser can store nothing about the held keys', async () => {
    const again = await startOver();
    const m = await send(again, 'after');
    await bob.e.receive();
    const changes = await bob.e.identityChanges();
    const inner = (bob.e as unknown as { store: CryptoStore }).store;
    const [write, transact] = [inner.write.bind(inner), inner.transact.bind(inner)];
    const about = (keys: string[]) => keys.some((k) => /^(in|inb|held|recheck):/.test(k));
    vi.spyOn(inner, 'write').mockImplementation((set, del) => (about([...set.map(([k]) => k), ...(del ?? [])]) ? Promise.reject(new Transient('full')) : write(set, del)));
    vi.spyOn(inner, 'transact').mockImplementation((keys, next) => (about(keys) ? Promise.reject(new Transient('full')) : transact(keys, next)));
    await bob.e.acceptIdentity('u_alice', changes[0].previous, changes[0].fingerprint);
    expect(await bob.e.identityChanges()).toEqual([]);
    vi.restoreAllMocks();
    await bob.e.receive();
    await bob.e.finishBackup();
    expect(await onNewBrowser(m)).toBe('after');
  });

  it('also when the sender had left the room, in either order', async () => {
    for (const readFirst of [true, false]) {
      server.join('r', 'u_alice');
      const again = await startOver();
      const m = await send(again, 'after');
      server.leave('r', 'u_alice');
      await bob.e.receive();
      if (readFirst) expect(await text(bob, m)).toBe('after');
      await accept();
      await bob.e.finishBackup();
      if (!readFirst) {
        expect(await onNewBrowser(m)).toBe('waiting');
        expect(await text(bob, m)).toBe('after');
      }
      expect(await onNewBrowser(m)).toBe('after');
    }
  });

  it('follows an acceptance on another of the reader\'s browsers', async () => {
    const laptop = await device('u_bob');
    await laptop.e.restoreIdentity(bob.recoveryKey);
    const again = await startOver();
    const m = await send(again, 'after');
    await signOut(again);
    await bob.e.receive();
    await laptop.e.verifiedDevices(['u_alice']);
    await accept(laptop);
    await bob.e.verifiedDevices(['u_alice']); // takes over what the laptop accepted
    expect(await bob.e.identityChanges()).toEqual([]);
    await bob.e.receive();
    await bob.e.finishBackup();
    expect(await onNewBrowser(m)).toBe('after');
  });

  it('checks again for a later change, accepted on another browser while this page stays open', async () => {
    const laptop = await device('u_bob');
    await laptop.e.restoreIdentity(bob.recoveryKey);
    await send(await startOver(), 'first');
    await bob.e.receive();
    await accept(); // checked once in this page
    const again = await startOver();
    const m = await send(again, 'second');
    await bob.e.receive();
    await laptop.e.verifiedDevices(['u_alice']);
    await accept(laptop);
    await bob.e.verifiedDevices(['u_alice']);
    await bob.e.receive();
    await bob.e.finishBackup();
    expect(await onNewBrowser(m)).toBe('second');
  });

  it('is made up for at the next start when the check could not be finished', async () => {
    const again = await startOver();
    const m = await send(again, 'after');
    await signOut(again);
    await bob.e.receive();
    const spy = vi.spyOn(bob.e, 'verifiedDevices').mockRejectedValue(new Transient('offline'));
    await accept(); // the acceptance itself holds
    expect(spy).toHaveBeenCalled();
    spy.mockRestore();
    expect(await bob.e.identityChanges()).toEqual([]);
    expect(await heldOnlyHere(bob.store)).toBe(true);
    bob.e.close();
    const back = await device('u_bob', bob.name);
    await back.e.receive();
    await back.e.finishBackup();
    expect(await onNewBrowser(m)).toBe('after');
  });

  it('is checked at the next start when the server showed an older device list first', async () => {
    const again = await startOver();
    const m = await send(again, 'after');
    await signOut(again);
    await bob.e.receive();
    const older = listOf();
    const newest = sign(again.recoveryKey, older.epoch + 1, []);
    // Seen once the identity is accepted, and then an older one again.
    const real = bob.e.verifiedDevices.bind(bob.e);
    vi.spyOn(bob.e, 'verifiedDevices').mockImplementationOnce(async (...a) => {
      server.masters.get('u_alice')!.device_list = newest;
      await real(['u_alice']);
      server.masters.get('u_alice')!.device_list = older;
      return real(...a);
    });
    await accept();
    expect(await heldOnlyHere(bob.store)).toBe(true);
    server.masters.get('u_alice')!.device_list = newest;
    bob.e.close();
    const back = await device('u_bob', bob.name);
    await back.e.receive();
    await back.e.finishBackup();
    expect(await kept()).toEqual([]);
    expect(await onNewBrowser(m)).toBe('after');
  });

  it.each<[string, () => Promise<void> | void]>([
    ['the change is not accepted', () => undefined],
    ['the mail came without a signature', async () => {
      delete (mail()[0].sender_keys as { master_signature?: unknown }).master_signature;
      await bob.e.receive();
      await accept();
    }],
    ['another identity was accepted than the one that signed', async () => {
      await bob.e.receive();
      await startOver();
      await bob.e.verifiedDevices(['u_alice']);
      await accept();
    }],
    ['the server shows an older device list', () => undefined],
  ])('stays out when %s', async (what, change) => {
    const again = await startOver();
    const m = await send(again, 'after');
    await signOut(again);
    if (what === 'the server shows an older device list') {
      // Bob's browser sees the newest list, but the check after the acceptance is shown an older one.
      const newest = listOf();
      await bob.e.receive();
      const real = bob.e.verifiedDevices.bind(bob.e);
      let shown = 0;
      vi.spyOn(bob.e, 'verifiedDevices').mockImplementation(async (...a) => {
        if (shown++ === 0) {
          server.masters.get('u_alice')!.device_list = sign(again.recoveryKey, newest.epoch + 1, []);
          await real(['u_alice']);
          server.masters.get('u_alice')!.device_list = newest;
        }
        return real(...a);
      });
      await accept();
      expect(shown).toBe(1);
      expect(await kept()).toHaveLength(1); // what the next start checks with
    } else await change();
    await bob.e.receive();
    expect(await text(bob, m)).toBe('after'); // it still reads here
    await bob.e.finishBackup();
    expect(await heldOnlyHere(bob.store)).toBe(true);
    expect(await onNewBrowser(m)).toBe('waiting');
  });

  it('leaves the keys of the identity before the change, and of other people, as they are', async () => {
    await send(alice, 'before');
    await signOut(alice);
    delete (mail()[0].sender_keys as { master_signature?: unknown }).master_signature;
    await bob.e.receive();
    const again = await startOver();
    await send(again, 'after');
    await bob.e.receive();
    await accept();
    expect((await from(bob, alice))[0].vouched).toBeUndefined();
    expect((await from(bob, again))[0].vouched).toBe(true);
  });

  it('keeps no signature for a key that goes to the backup at once', async () => {
    await send(alice, 'hello');
    await bob.e.receive();
    expect(await kept()).toEqual([]);
  });
});
