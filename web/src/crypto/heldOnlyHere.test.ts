import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, describe, expect, it } from 'vitest';
import { CryptoEngine, type SealedMessage } from './engine';
import { FakeKeyServer } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { loadPQCFrom } from '../pqc/index';
import { heldOnlyHere, unsavedKeys } from './identity';
import type { InboundRecord } from './records';
import { deleteCryptoStores, openCryptoStore, type CryptoStore } from './store';

// Which room keys a browser holds that a new one could not get from the key backup (heldOnlyHere).
beforeAll(async () => {
  loadCryptoSync(readFileSync('src/crypto/pkg/kycrypto_bg.wasm'));
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});
const opened: CryptoEngine[] = [];
const stores: CryptoStore[] = [];
afterEach(async () => {
  for (const e of opened.splice(0)) e.close();
  for (const s of stores.splice(0)) s.close();
  await deleteCryptoStores();
});
let n = 0;
async function device(server: FakeKeyServer, userId: string) {
  const name = `${userId}-${n++}`;
  const e = await CryptoEngine.open(userId, server.as(userId), await openCryptoStore(name));
  opened.push(e);
  const store = await openCryptoStore(name);
  stores.push(store);
  return { e, store };
}
async function person(server: FakeKeyServer, userId: string) {
  const d = await device(server, userId);
  const p = await d.e.prepareIdentity();
  await p.commit();
  return { ...d, recoveryKey: p.recoveryKey };
}
const send = async (from: CryptoEngine, body: string): Promise<SealedMessage> => ({
  id: `m_${n++}`, room_id: 'r', sender_id: from.userId, body: await from.encrypt('r', { type: 'text', body }),
});
async function read(e: CryptoEngine, m: SealedMessage) {
  await e.receive();
  const r = await e.decrypt(m);
  return r.state === 'decrypted' ? r.inner.body : r.state;
}
/** What a new browser of Bob, set up with the recovery key, reads after this one signed out. */
async function onNewBrowser(server: FakeKeyServer, recoveryKey: string, m: SealedMessage) {
  const next = await device(server, 'u_bob');
  await next.e.restoreIdentity(recoveryKey);
  expect(await heldOnlyHere(next.store)).toBe(false); // what came from the backup is there
  return read(next.e, m);
}

describe('messages that can only be read in this browser', () => {
  it('a vouched key is in the backup and opens on a new browser', async () => {
    const server = new FakeKeyServer();
    const alice = await person(server, 'u_alice');
    const bob = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    const m = await send(alice.e, 'hello');
    expect(await read(bob.e, m)).toBe('hello');
    await bob.e.finishBackup();
    expect(await heldOnlyHere(bob.store)).toBe(false);
    expect(await onNewBrowser(server, bob.recoveryKey, m)).toBe('hello');
  });

  it.each([['the sender signed out first', false], ['the sender left the room first', true]])('%s', async (_, left) => {
    const server = new FakeKeyServer();
    const alice = await person(server, 'u_alice');
    const bob = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    const m = await send(alice.e, 'hello');
    if (left) server.leave('r', 'u_alice');
    else {
      await alice.e.delistDevices([alice.e.deviceId]);
      server.devices.get('u_alice')!.delete(alice.e.deviceId);
    }
    expect(await read(bob.e, m)).toBe('hello');
    await bob.e.finishBackup();
    expect(await onNewBrowser(server, bob.recoveryKey, m)).toBe(left ? 'waiting' : 'hello');
    expect(await unsavedKeys(bob.store)).toMatchObject({ keys: false }); // none waits for the backup
    expect(await heldOnlyHere(bob.store)).toBe(left);
  });

  it('the key change of the sender is accepted after the key came', async () => {
    const server = new FakeKeyServer();
    const alice = await person(server, 'u_alice');
    const bob = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    expect(await read(bob.e, await send(alice.e, 'before'))).toBe('before');
    // Alice lost her recovery key: she resets on a new browser and writes from there.
    const again = await device(server, 'u_alice');
    await (await again.e.prepareIdentity(true)).commit();
    const m = await send(again.e, 'after');
    expect(await read(bob.e, m)).toBe('after');
    const changes = await bob.e.identityChanges();
    expect(changes).toHaveLength(1);
    for (const c of changes) await bob.e.acceptIdentity('u_alice', c.previous, c.fingerprint);
    await bob.e.receive();
    await bob.e.finishBackup();
    expect(await onNewBrowser(server, bob.recoveryKey, m)).not.toBe('after');
    expect(await unsavedKeys(bob.store)).toMatchObject({ keys: false }); // none waits for the backup
    expect(await heldOnlyHere(bob.store)).toBe(true);
  });

  it('an older unvouched copy kept beside a backed-up one', async () => {
    const server = new FakeKeyServer();
    const alice = await person(server, 'u_alice');
    const bob = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    const first = await send(alice.e, 'first');
    server.leave('r', 'u_alice');
    expect(await read(bob.e, first)).toBe('first');
    const [[ik, held]] = await bob.store.list<InboundRecord>('in:');
    const { outside: _, ...rest } = held;
    await bob.store.write([[ik, { ...rest, verified: false }]]); // as after a sign-out of the sender
    server.join('r', 'u_alice');
    const out = (await alice.store.get<{ shared: Record<string, string> }>('out:r'))!;
    delete out.shared[`u_bob\n${bob.e.deviceId}`];
    await alice.store.write([['out:r', out]]);
    expect(await read(bob.e, await send(alice.e, 'second'))).toBe('second');
    await bob.e.finishBackup();
    expect(await onNewBrowser(server, bob.recoveryKey, first)).not.toBe('first');
    expect(await unsavedKeys(bob.store)).toMatchObject({ keys: false }); // none waits for the backup
    expect(await heldOnlyHere(bob.store)).toBe(true);
  });

  it.each<[string, Partial<InboundRecord> | undefined, Partial<InboundRecord> | undefined, boolean]>([
    ['nothing', undefined, undefined, false],
    ['a vouched copy', { verified: true, first_index: 0 }, undefined, false],
    ['a restored copy', { verified: true, from_backup: true, first_index: 0 }, undefined, false],
    ['an unvouched copy', { verified: false, first_index: 0 }, undefined, true],
    ['one from a device that had signed out', { verified: false, vouched: true, first_index: 0 }, undefined, false],
    ['one from outside the room', { verified: true, outside: true, first_index: 0 }, undefined, true],
    ['an older copy that reaches further back', { verified: true, first_index: 5 }, { verified: false, first_index: 4 }, true],
    ['an older copy that reaches as far back', { verified: true, first_index: 5 }, { verified: false, first_index: 5 }, false],
    ['an older copy that reaches less far back', { verified: true, first_index: 5 }, { verified: false, first_index: 6 }, false],
    ['a restored older copy', { verified: true, first_index: 5 }, { verified: true, from_backup: true, first_index: 0 }, false],
    ['a key from outside the room, with a restored older copy', { verified: true, outside: true, first_index: 5 }, { verified: true, from_backup: true, first_index: 0 }, false],
    ['a key from outside the room, with an unvouched older copy', { verified: true, outside: true, first_index: 5 }, { verified: false, first_index: 0 }, true],
    ['only an older copy', undefined, { verified: false, first_index: 0 }, true],
  ])('counts %s', async (_, primary, cover, only) => {
    const rows: [string, unknown][] = [];
    if (primary) rows.push(['in:k:s', primary]);
    if (cover) rows.push(['inb:k:s', cover]);
    const list = async <T>(prefix: string) => rows.filter(([k]) => k.startsWith(prefix)) as [string, T][];
    expect(await heldOnlyHere({ list })).toBe(only);
  });
});
