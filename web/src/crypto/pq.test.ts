import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { CryptoEngine, NotVerified, parseEnvelope, type SealedMessage } from './engine';
import { FakeKeyServer, TENANT } from './fakeKeyServer';
import { loadCryptoSync } from './index';
import { loadPQCFrom, pqc } from '../pqc/index';
import { heldOnlyHere, unsavedKeys } from './identity';
import type { InboundRecord } from './records';
import { deleteCryptoStores, openCryptoStore } from './store';

// E7 (docs/superpowers/specs/2026-11-22-e2ee-design.md §3.2): room keys sealed to each device's
// X-Wing key inside Olm, the key vouched for by the master key with the device, never downgraded.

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

let n = 0;
/** A verified device of a new user, and that user's master seed (to play their older self). */
async function person(server: FakeKeyServer, userId: string): Promise<{ e: CryptoEngine; seed: string; store: string }> {
  const store = `${userId}-${n++}`;
  const e = await CryptoEngine.open(userId, server.as(userId), await openCryptoStore(store));
  opened.push(e);
  const gen = vi.spyOn(pqc, 'masterGenerate');
  const p = await e.prepareIdentity();
  const seed = gen.mock.results[0].value.seed as string;
  gen.mockRestore();
  await p.commit();
  return { e, seed, store };
}

const record = (server: FakeKeyServer, e: CryptoEngine) => server.devices.get(e.userId)!.get(e.deviceId)!;

/** What e's device carried before E7: a v2 cross-signature and no X-Wing key. */
function legacy(server: FakeKeyServer, e: CryptoEngine, seed: string): void {
  const d = record(server, e);
  delete d.xwing_key;
  d.master_signature = pqc.signDevice(seed, TENANT, e.userId, e.deviceId, e.curve25519, e.ed25519);
}

const post = (roomId: string, sender: CryptoEngine, body: string): SealedMessage => ({ id: `m_${n++}`, room_id: roomId, sender_id: sender.userId, body });
const mailTo = (server: FakeKeyServer, e: CryptoEngine) => (server.mail.get(`${e.userId}\n${e.deviceId}`) ?? []).length;

async function read(reader: CryptoEngine, m: SealedMessage): Promise<string> {
  await reader.receive();
  const r = await reader.decrypt(m);
  return r.state === 'decrypted' ? r.inner.body : r.state;
}

describe('post-quantum room keys (E7)', () => {
  it('cross-signs every device with its X-Wing key', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const d = record(server, alice);
    expect(d.xwing_key).toBe(alice.xwing);
    expect(pqc.verifyDeviceV3(server.masters.get('u_alice')!.master_key, TENANT, 'u_alice', alice.deviceId, alice.curve25519, alice.ed25519, alice.xwing, d.master_signature!)).toBe(true);
  });

  it('is not verified while the server lists it without its X-Wing key', async () => {
    const server = new FakeKeyServer();
    const { e: alice, seed } = await person(server, 'u_alice');
    server.join('r', 'u_alice');
    const full = structuredClone(record(server, alice));
    // An older signed record of this device, which every check but the one of all its keys takes.
    legacy(server, alice, seed);
    await expect(alice.encrypt('r', { type: 'text', body: 'refused' })).rejects.toBeInstanceOf(NotVerified);
    expect(await alice.identityStatus()).toMatchObject({ state: 'verified' }); // signed again, with it
    expect(record(server, alice).xwing_key).toBe(full.xwing_key);
    await alice.encrypt('r', { type: 'text', body: 'works' });
  });

  it('seals the room key to the recipient’s X-Wing key: its Olm keys alone do not open it', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const { e: bob, store: bobStore } = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    const m1 = post('r', alice, await alice.encrypt('r', { type: 'text', body: 'one' }));
    expect(await read(bob, m1)).toBe('one');

    // A second room's key, read by someone holding all of Bob's Olm state but not his X-Wing
    // key (as after a later break of X25519): it stays sealed.
    server.join('r2', 'u_alice', 'u_bob');
    const m2 = post('r2', alice, await alice.encrypt('r2', { type: 'text', body: 'two' }));
    const store = await openCryptoStore(bobStore);
    await store.write([], ['xwing']);
    store.close();
    expect(await read(bob, m2)).toBe('waiting');
  });

  it('gives a device listed without its X-Wing key, or with another, no room key', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const { e: bob } = await person(server, 'u_bob');
    await person(server, 'u_carol'); // can always read, so the sends go out
    server.join('r', 'u_alice', 'u_bob', 'u_carol');
    delete record(server, bob).xwing_key;
    await alice.encrypt('r', { type: 'text', body: 'stripped' });
    expect(mailTo(server, bob)).toBe(0);
    record(server, bob).xwing_key = pqc.xwingGenerate().public;
    await alice.encrypt('r', { type: 'text', body: 'swapped' });
    expect(mailTo(server, bob)).toBe(0);
  });

  it('does not send while the server lists this device with an X-Wing key that is not its own', async () => {
    const server = new FakeKeyServer();
    const { e: alice, seed } = await person(server, 'u_alice');
    await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    // Even one the master key signed: others would seal this device's room keys to it.
    const other = pqc.xwingGenerate().public;
    const d = record(server, alice);
    d.xwing_key = other;
    d.master_signature = pqc.signDeviceV3(seed, TENANT, alice.userId, alice.deviceId, alice.curve25519, alice.ed25519, other);
    await expect(alice.encrypt('r', { type: 'text', body: 'x' })).rejects.toThrow();
  });

  it('vouches for a bot device with its X-Wing key, which its code covers, and seals room keys to it', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const botStore = `bot-${n++}`;
    const bot = await CryptoEngine.open('bot_helper', server.as('bot_helper'), await openCryptoStore(botStore));
    opened.push(bot);
    server.botOwners.set('bot_helper', 'u_alice');
    const rec = server.devices.get('bot_helper')!.get(bot.deviceId)!;
    rec.xwing_key = bot.xwing; // as kybot.py uploads it
    const [up] = (await alice.botDevices('bot_helper')).uploaded;
    expect(up.xwing_key).toBe(bot.xwing);
    // A key the server swaps in changes the code, so the owner, comparing codes, never signs it.
    rec.xwing_key = pqc.xwingGenerate().public;
    const [swapped] = (await alice.botDevices('bot_helper')).uploaded;
    expect(swapped.code).not.toBe(up.code);
    await expect(alice.vouchForBot('bot_helper', 0, { add: { ...swapped, code: up.code } })).rejects.toThrow();
    rec.xwing_key = bot.xwing;
    await alice.vouchForBot('bot_helper', 0, { add: up });
    expect(server.botLists.get('bot_helper')!.devices[0].xwing_key).toBe(bot.xwing);

    server.join('r', 'u_alice', 'bot_helper');
    expect(await read(bot, post('r', alice, await alice.encrypt('r', { type: 'text', body: 'one' })))).toBe('one');
    server.join('r2', 'u_alice', 'bot_helper');
    const m2 = post('r2', alice, await alice.encrypt('r2', { type: 'text', body: 'two' }));
    const store = await openCryptoStore(botStore);
    await store.write([], ['xwing']);
    store.close();
    expect(await read(bot, m2)).toBe('waiting');
  });

  it('never downgrades a device once seen with its X-Wing key, even to its valid older signature', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const { e: bob, seed } = await person(server, 'u_bob');
    await person(server, 'u_carol'); // can always read, so the sends go out
    server.join('r', 'u_alice', 'u_bob', 'u_carol');
    await alice.encrypt('r', { type: 'text', body: 'sealed' });
    expect(mailTo(server, bob)).toBe(1);
    legacy(server, bob, seed);
    server.mail.clear();
    await alice.memberLeft('r');
    await alice.encrypt('r', { type: 'text', body: 'downgraded' });
    expect(mailTo(server, bob)).toBe(0);
  });

  it('still shares over Olm alone with a device from before E7, and rotates once it gains a key', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const { e: bob, seed, store: bobStore } = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    legacy(server, bob, seed);
    const m1 = post('r', alice, await alice.encrypt('r', { type: 'text', body: 'legacy' }));
    // Its X-Wing key is not needed for a v1 room key. A device from before E7 signed itself
    // without one, so it still takes v1 (Daybreak DB-M2 refuses v1 only after that).
    const store = await openCryptoStore(bobStore);
    const xw = await store.get('xwing');
    await store.write([['identity:signed', { version: 1, device_id: bob.deviceId }]], ['xwing']);
    expect(await read(bob, m1)).toBe('legacy');
    // The device signs itself again, with its key, at its next status check (as a device
    // signed before E7 does), and the next message goes out under a new, sealed session.
    await store.write([['xwing', xw], ['identity:signed', { version: 1, device_id: bob.deviceId }]]);
    store.close();
    await bob.identityStatus();
    expect(record(server, bob).xwing_key).toBe(bob.xwing);
    const m2 = post('r', alice, await alice.encrypt('r', { type: 'text', body: 'sealed now' }));
    expect(parseEnvelope(m2.body)!.session_id).not.toBe(parseEnvelope(m1.body)!.session_id);
    expect(await read(bob, m2)).toBe('sealed now');
  });

  it('refuses a classical room key once its own X-Wing key is published (Daybreak DB-M2)', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const { e: bob, seed } = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    // A server replays Bob's valid pre-E7 record to a sender who never saw his key.
    legacy(server, bob, seed);
    const m = post('r', alice, await alice.encrypt('r', { type: 'text', body: 'downgraded' }));
    expect(mailTo(server, bob)).toBe(1);
    expect(await read(bob, m)).not.toBe('downgraded');
  });

  it('still reads a key whose sender left the room before it arrived (DB-M1, history kept)', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const { e: bob } = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    const m = post('r', alice, await alice.encrypt('r', { type: 'text', body: 'sent before leaving' }));
    server.leave('r', 'u_alice');
    expect(await read(bob, m)).toBe('sent before leaving');
  });

  it('keeps a key whose sender is not in the room out of the key backup, until they are seen to be a member', async () => {
    const server = new FakeKeyServer();
    const { e: alice, store: aliceStore } = await person(server, 'u_alice');
    const { e: bob, store: bobStore } = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    const store = await openCryptoStore(bobStore);
    const backedUp = () => server.backups.get('u_bob')?.size ?? 0;
    // Alice shares her session with Bob again, from its current index.
    const reshare = async (body: string) => {
      const s = await openCryptoStore(aliceStore);
      const out = (await s.get<{ shared: Record<string, string> }>('out:r'))!;
      delete out.shared[`u_bob\n${bob.deviceId}`];
      await s.write([['out:r', out]]);
      s.close();
      return post('r', alice, await alice.encrypt('r', { type: 'text', body }));
    };
    await alice.encrypt('r', { type: 'text', body: 'sent before leaving' });
    server.leave('r', 'u_alice');
    await bob.receive(); // the message itself is not opened: that would show them to be a member (heldKeys.test.ts)
    const [[ik, held]] = await store.list<InboundRecord>('in:');
    expect(held).toMatchObject({ verified: true, outside: true, first_index: 0 });
    expect(await store.list('bq:')).toEqual([]);
    // Nor does anything that is queued some other way: it does not wait for the backup, it is held only here.
    await store.write([[`bqr:${ik}`, ik]]);
    expect((await unsavedKeys(store)).keys).toBe(false);
    expect(await heldOnlyHere(store)).toBe(true);
    await bob.finishBackup();
    expect(await store.list('bqr:')).toEqual([]);
    expect(backedUp()).toBe(0);

    // Back in the room: the same session counts, as far back as this device holds it.
    server.join('r', 'u_alice');
    expect(await read(bob, await reshare('back again'))).toBe('back again');
    const [[, lifted]] = await store.list<InboundRecord>('in:');
    expect(lifted).toMatchObject({ verified: true, first_index: 0 });
    expect(lifted.outside).toBeUndefined();
    await vi.waitFor(() => expect(backedUp()).toBe(1));
    expect(await heldOnlyHere(store)).toBe(false);

    // A session taken from a member stays one when they leave and share it once more.
    const late = await reshare('and gone');
    server.leave('r', 'u_alice');
    expect(await read(bob, late)).toBe('and gone');
    const [[, kept]] = await store.list<InboundRecord>('in:');
    expect(kept.outside).toBeUndefined();

    // Also when that later copy reaches further back and takes the place of the one held.
    server.join('r', 'u_alice');
    const further = await reshare('further back');
    server.leave('r', 'u_alice');
    await store.write([[ik, { ...kept, first_index: 99 }]]);
    expect(await read(bob, further)).toBe('further back');
    const [[, longer]] = await store.list<InboundRecord>('in:');
    expect(longer.first_index).toBeLessThan(99);
    expect(longer.outside).toBeUndefined();
    store.close();
  });

  it('stores no room key, nor queues it for backup, from outside its room (Daybreak DB-M1)', async () => {
    const server = new FakeKeyServer();
    const { e: alice } = await person(server, 'u_alice');
    const { e: bob, store: bobStore } = await person(server, 'u_bob');
    server.join('r', 'u_alice', 'u_bob');
    const m = post('r', alice, await alice.encrypt('r', { type: 'text', body: 'not your room' }));
    expect(mailTo(server, bob)).toBe(1);
    server.leave('r', 'u_bob');
    expect(await read(bob, m)).not.toBe('not your room');
    const store = await openCryptoStore(bobStore);
    expect((await store.list('bq:')).length).toBe(0);
    expect((await store.list('in:')).length).toBe(0);
    store.close();
  });
});
