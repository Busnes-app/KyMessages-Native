import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { CallKey } from '../crypto/engine';
import { CallFrames, CallKeys, type CallCrypto } from './callE2EE';
import { FrameCipher, frameKey } from './frameCrypto';

// A stand-in Olm side: "sealed" is the key's JSON naming its recipient; open checks the sender.
function fakeCrypto(deviceId: string, trusted: Set<string>) {
  const sealedFor: string[] = [];
  const crypto: CallCrypto = {
    deviceId,
    seal: vi.fn(async (to: { user_id: string; device_id: string }, key: CallKey) => {
      if (!trusted.has(`${to.user_id}/${to.device_id}`)) return undefined;
      sealedFor.push(`${to.user_id}/${to.device_id}#${key.generation}`);
      return JSON.stringify({ from: deviceId, key });
    }),
    open: vi.fn(async (from: string, sealed: string) => {
      const s = JSON.parse(sealed) as { from: string; key: CallKey };
      if (!trusted.has(`${from}/${s.from}`)) throw new Error('Call key from an unverified device');
      return s.key;
    }),
  };
  return { crypto, sealedFor };
}

// Records what CallKeys asks for, and runs a real send-side cipher.
function fakeFrames() {
  const cipher = new FrameCipher();
  return {
    cipher,
    send: [] as number[],
    suspends: 0,
    peers: new Map<string, number[]>(),
    async setSendKey(index: number, raw: Uint8Array) { this.send.push(index); cipher.setSendKey(index, await frameKey(raw)); },
    suspendSend() { this.suspends++; cipher.suspend(); },
    async setPeerKey(peer: string, index: number) { this.peers.set(peer, [...(this.peers.get(peer) ?? []), index]); },
    dropPeer(peer: string) { this.peers.delete(peer); },
  };
}

const TRUSTED = new Set(['u_alice/DEV_ALICE_1', 'u_bob/DEV_BOB_01', 'u_carol/DEV_CAROL1']);
const BOB_TRUSTED = new Set(['u_alice/DEV_ALICE_1']);

function participant(deviceId: string) {
  const { crypto, sealedFor } = fakeCrypto(deviceId, TRUSTED);
  const frames = fakeFrames();
  const wire: { peer: string; data: Record<string, unknown> }[] = [];
  const errors: unknown[] = [];
  const keys = new CallKeys('call_1', 'r1', crypto, frames, (peer, data) => wire.push({ peer, data }), (e) => errors.push(e));
  return { keys, frames, wire, sealedFor, errors, crypto };
}

describe('CallKeys', () => {
  it('sends its key only to the device a member peer names, if trusted, and takes theirs', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    expect(a.frames.send).toEqual([1]);
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_mallory', 'u_mallory']]));
    // It asks each member for their key, naming its own device.
    expect(a.wire).toEqual([
      { peer: 'p_bob', data: { v: 1, t: 'device', device_id: 'DEV_ALICE_1', caps: ['rot2'] } },
      { peer: 'p_mallory', data: { v: 1, t: 'device', device_id: 'DEV_ALICE_1', caps: ['rot2'] } },
    ]);
    a.wire.length = 0;
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    await a.keys.onSignal('p_mallory', { v: 1, t: 'device', device_id: 'DEV_MALLORY' });
    // A guest or stranger peer the server makes up gets nothing, nor a device it names.
    await a.keys.onSignal('p_guest', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    // Bob's joining minted key 17 (rotation v2: +16, the same slot): no one but bob ever holds it.
    expect(a.sealedFor).toEqual(['u_bob/DEV_BOB_01#17']);
    // Each member's first hello is answered once with ours (it may have missed ours); a hello
    // names a device and carries no key. The key goes only to bob's trusted device.
    expect(a.wire.map((w) => [w.peer, w.data.t])).toEqual([['p_bob', 'device'], ['p_bob', 'key'], ['p_mallory', 'device']]);
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    expect(a.wire.filter((w) => w.data.t === 'device')).toHaveLength(2);

    // Bob's key arrives: stored for bob's peer. One labelled as from another peer (not its
    // sender) or for another call is refused.
    const bob = JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation: 7, key: 'x', gone: [] } });
    await expect(a.keys.onSignal('p_mallory', { v: 1, t: 'key', sealed: bob })).rejects.toThrow(/unverified/);
    await a.keys.onSignal('p_bob', { v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_0', generation: 6, key: btoa('k'.repeat(32)), gone: [] } }) });
    await a.keys.onSignal('p_bob', { v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation: 7, key: btoa('k'.repeat(32)), gone: [] } }) });
    expect(a.frames.peers.get('p_bob')).toEqual([7]);
    expect(a.frames.peers.has('p_mallory')).toBe(false);
  });

  it('makes a new key when anyone leaves, for those still there only, before using it', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    await a.keys.onSignal('p_carol', { v: 1, t: 'device', device_id: 'DEV_CAROL1' });
    await a.keys.onSignal('p_carol', { v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_CAROL1', key: { room_id: 'r1', call_id: 'call_1', generation: 1, key: btoa('c'.repeat(32)), gone: [] } }) });
    expect(a.sealedFor).toEqual(['u_bob/DEV_BOB_01#17', 'u_carol/DEV_CAROL1#17']);

    let sealed: (s: string) => void = () => undefined;
    vi.mocked(a.crypto.seal).mockImplementationOnce(() => new Promise((resolve) => { sealed = resolve; }));
    a.wire.length = 0;
    const left = a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    // Carol left: her key is dropped, and only bob gets generation 33, before it is used.
    await new Promise((r) => setTimeout(r, 0));
    expect(a.frames.peers.has('p_carol')).toBe(false);
    expect(vi.mocked(a.crypto.seal).mock.calls.at(-1)![0]).toEqual({ user_id: 'u_bob', device_id: 'DEV_BOB_01' });
    expect(vi.mocked(a.crypto.seal).mock.calls.at(-1)![1].generation).toBe(33);
    expect(a.frames.send).toEqual([1, 17]);
    sealed('sealed_3');
    await left;
    expect(a.wire).toEqual([{ peer: 'p_bob', data: { v: 1, t: 'key', sealed: 'sealed_3' } }]);
    expect(a.frames.send).toEqual([1, 17, 33]);
    // Carol's later messages are ignored: she is not in the call.
    await a.keys.onSignal('p_carol', { v: 1, t: 'device', device_id: 'DEV_CAROL1' });
    expect(vi.mocked(a.crypto.seal).mock.calls).toHaveLength(3);
  });

  it('sends nothing while a departure rotation is pending, then only under the new key', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    const frame = async () => (await a.frames.cipher.transform({ side: 'send', peer: 'p_bob', kind: 'audio' }, { data: new Uint8Array([1, 2, 3]).buffer }))?.data;
    const index = (d: ArrayBuffer | undefined) => d && new Uint8Array(d).at(-1);
    // Rotation v2: every key of ours is in slot 1; only the generation (the key) changes.
    expect(index(await frame())).toBe(1);
    expect(a.frames.send.at(-1)).toBe(17);

    let sealed: (s: string) => void = () => undefined;
    vi.mocked(a.crypto.seal).mockImplementationOnce(() => new Promise((resolve) => { sealed = resolve; }));
    const left = a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    // Suspended before anything is awaited: carol's key opens nothing sent from now on.
    expect(a.frames.suspends).toBe(1);
    expect(await frame()).toBeUndefined();
    await new Promise((r) => setTimeout(r, 0));
    expect(await frame()).toBeUndefined();
    sealed('sealed_3');
    await left;
    expect(index(await frame())).toBe(1);
    expect(a.frames.send.at(-1)).toBe(33);
  });

  it('takes a remaining peer\'s frames after a departure only under a key that names it', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol'], ['p_dave', 'u_carol']]));
    const bobKey = (generation: number, gone: string[]) => ({ v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation, key: btoa('b'.repeat(32)), gone } }) });
    const daveKey = (generation: number, gone: string[]) => ({ v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_CAROL1', key: { room_id: 'r1', call_id: 'call_1', generation, key: btoa('d'.repeat(32)), gone } }) });
    await a.keys.onSignal('p_bob', bobKey(1, []));
    // Dave saw carol leave before we did: his new key names her.
    await a.keys.onSignal('p_dave', daveKey(1, []));
    await a.keys.onSignal('p_dave', daveKey(2, ['p_carol']));
    expect(a.frames.peers.get('p_bob')).toEqual([1]);

    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_dave', 'u_carol']]));
    // Bob's key 1 is one carol holds: dropped at once. Dave's key 2 is kept.
    expect(a.frames.peers.has('p_bob')).toBe(false);
    expect(a.frames.peers.get('p_dave')).toEqual([2]);
    // A key from bob that does not name carol (old, or minted before he saw her go) is not taken.
    await a.keys.onSignal('p_bob', bobKey(1, []));
    await a.keys.onSignal('p_bob', bobKey(2, ['p_someone']));
    expect(a.frames.peers.has('p_bob')).toBe(false);
    await a.keys.onSignal('p_bob', bobKey(3, ['p_someone', 'p_carol']));
    expect(a.frames.peers.get('p_bob')).toEqual([3]);
    // Our own next key names carol, for the peers to check.
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    expect(JSON.parse(a.wire.filter((w) => w.data.t === 'key').at(-1)!.data.sealed as string).key.gone).toEqual(['p_carol']);
  });

  it('sends nothing under a closed call\'s key', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    a.keys.close();
    expect(await a.frames.cipher.transform({ side: 'send', peer: 'p_bob', kind: 'audio' }, { data: new Uint8Array([1, 2, 3]).buffer })).toBeUndefined();
  });

  it('never takes back an older key once a departure-safe one is in use', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    const bobKey = (generation: number, gone: string[]) => ({ v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation, key: btoa('b'.repeat(32)), gone } }) });
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    await a.keys.onSignal('p_bob', bobKey(2, ['p_carol']));
    // Bob's key 1, which carol holds, delivered late: never installed.
    await a.keys.onSignal('p_bob', bobKey(1, []));
    expect(a.frames.peers.get('p_bob')).toEqual([2]);
  });

  // Bob's keys miss 70 departures, one at a time; his own keys name only his newest 64.
  async function seventyGone() {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    const others = Array.from({ length: 70 }, (_, i) => `p_x${i}`);
    const now = new Map([['p_bob', 'u_bob'], ...others.map((p) => [p, 'u_carol'] as [string, string])]);
    await a.keys.setMembers(new Map(now));
    const bobKey = (generation: number, gone: string[]) => ({ v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation, key: btoa('b'.repeat(32)), gone } }) });
    await a.keys.onSignal('p_bob', bobKey(1, []));
    for (const p of others) {
      now.delete(p);
      await a.keys.setMembers(new Map(now));
    }
    expect(a.frames.peers.has('p_bob')).toBe(false);
    return { a, others, bobKey };
  }

  it('takes a peer back after more than 64 departures once its key has named them all', async () => {
    const { a, others, bobKey } = await seventyGone();
    a.wire.length = 0;
    await a.keys.onSignal('p_bob', bobKey(71, others.slice(-64)));
    // Its key names its newest 64: we ask for the other six by name, and it names them.
    expect(a.frames.peers.has('p_bob')).toBe(false);
    expect(a.wire).toEqual([{ peer: 'p_bob', data: { v: 1, t: 'ask', gone: others.slice(0, 6) } }]);
    // Names sent with another key are not this key's.
    const other = JSON.parse(bobKey(71, others.slice(0, 6)).sealed);
    other.key.key = btoa('o'.repeat(32));
    await a.keys.onSignal('p_bob', { v: 1, t: 'key', sealed: JSON.stringify(other) });
    expect(a.frames.peers.has('p_bob')).toBe(false);
    await a.keys.onSignal('p_bob', bobKey(71, others.slice(0, 6)));
    expect(a.frames.peers.get('p_bob')).toEqual([71]);
  });

  it('after more than 64 departures still refuses a key minted before the latest one', async () => {
    const { a, others, bobKey } = await seventyGone();
    // Minted before the last departure: names the 64 before it.
    await a.keys.onSignal('p_bob', bobKey(70, others.slice(-65, -1)));
    await a.keys.onSignal('p_bob', bobKey(70, others.slice(0, 5)));
    expect(a.frames.peers.has('p_bob')).toBe(false);
    await a.keys.onSignal('p_bob', bobKey(71, others.slice(-64)));
    await a.keys.onSignal('p_bob', bobKey(71, others.slice(0, 6)));
    expect(a.frames.peers.get('p_bob')).toEqual([71]);
  });

  // Alice and bob, both real, joined by the signal; bob saw the 70 others in the reverse order.
  async function pair() {
    const a = participant('DEV_ALICE_1');
    const { crypto } = fakeCrypto('DEV_BOB_01', BOB_TRUSTED);
    const bWire: { peer: string; data: Record<string, unknown> }[] = [];
    const b = new CallKeys('call_1', 'r1', crypto, fakeFrames(), (peer, data) => bWire.push({ peer, data }), () => undefined);
    const pump = async () => {
      while (a.wire.length + bWire.length > 0) {
        for (const w of a.wire.splice(0)) if (w.peer === 'p_bob') await b.onSignal('p_alice', w.data);
        for (const w of bWire.splice(0)) if (w.peer === 'p_alice') await a.keys.onSignal('p_bob', w.data);
      }
    };
    const others = Array.from({ length: 70 }, (_, i) => `p_x${i}`);
    const roster = (self: [string, string], ps: string[]) => new Map([self, ...ps.map((p) => [p, 'u_carol'] as [string, string])]);
    await Promise.all([a.keys.start(), b.start()]);
    await a.keys.setMembers(roster(['p_bob', 'u_bob'], others));
    await b.setMembers(roster(['p_alice', 'u_alice'], [...others].reverse()));
    await pump();
    expect(a.frames.peers.get('p_bob')).toEqual([17]);
    // Bob sees 64 of them leave first: his key 33 names them, and x0..x5 still hold it.
    await b.setMembers(roster(['p_alice', 'u_alice'], others.slice(0, 6).reverse()));
    await pump();
    expect(a.frames.peers.get('p_bob')).toEqual([17, 33]);
    // Alice sees all 70 leave in one roster update, in her own order.
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    await pump();
    return { a, b, pump, others };
  }

  it('refuses a key a departed peer holds whatever order 65+ departures arrive in', async () => {
    const { a } = await pair();
    // Bob's key 33 names alice's newest 64 but not x0..x5, who hold it; bob cannot name them yet.
    expect(a.frames.peers.has('p_bob')).toBe(false);
  });

  it('takes the peer back after 65+ departures once its current key names them all', async () => {
    const { a, b, pump } = await pair();
    await b.setMembers(new Map([['p_alice', 'u_alice']]));
    await pump();
    expect(a.frames.peers.get('p_bob')).toEqual([49]);
  });

  it('answers an ask only while none of the peers it names is a member', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    const answers = () => a.wire.filter((w) => w.data.t === 'key').map((w) => JSON.parse(w.data.sealed as string).key.gone);
    await a.keys.onSignal('p_bob', { v: 1, t: 'ask', gone: ['p_carol'] });
    expect(answers()).toEqual([[]]);
    // Dave names no key of ours yet; he joins while the answer naming him is sealed. His joining
    // mints a new key, so the answer is never sent, and the new key does not name him.
    let sealed: (s: string) => void = () => undefined;
    vi.mocked(a.crypto.seal).mockImplementationOnce(() => new Promise((resolve) => { sealed = resolve; }));
    const asked = a.keys.onSignal('p_bob', { v: 1, t: 'ask', gone: ['p_dave'] });
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol'], ['p_dave', 'u_carol']]));
    sealed('sealed');
    await asked;
    expect(answers()).toEqual([[], []]);
    await a.keys.onSignal('p_bob', { v: 1, t: 'ask', gone: ['p_erin'] });
    expect(answers()).toEqual([[], [], ['p_erin']]);
  });

  // What each peer was sent, opened, in order.
  const keysTo = (wire: { peer: string; data: Record<string, unknown> }[], peer: string) =>
    wire.filter((w) => w.peer === peer && w.data.t === 'key').map((w) => (JSON.parse(w.data.sealed as string) as { key: CallKey }).key);

  it('mints a new key before its key reaches a peer it has named absent', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    await a.keys.onSignal('p_bob', { v: 1, t: 'ask', gone: ['p_carol'] });
    const attested = keysTo(a.wire, 'p_bob').at(-1)!;
    expect(attested.gone).toEqual(['p_carol']);
    // Carol is admitted: the key bob holds as "carol is absent" never reaches her.
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await a.keys.onSignal('p_carol', { v: 1, t: 'device', device_id: 'DEV_CAROL1' });
    const carols = keysTo(a.wire, 'p_carol');
    expect(carols).toHaveLength(1);
    expect(carols[0].generation).toBeGreaterThan(attested.generation);
    expect(carols[0].key).not.toBe(attested.key);
    expect(carols[0].gone).not.toContain('p_carol');
    // Bob gets that key too, and it is what we send under.
    expect(keysTo(a.wire, 'p_bob').at(-1)).toEqual(carols[0]);
    expect(a.frames.send.at(-1)).toBe(carols[0].generation);
  });

  it('a peer back under the same ID gets a new key that does not name it', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    const both = new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]);
    await a.keys.setMembers(both);
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    const naming = keysTo(a.wire, 'p_bob').filter((k) => k.gone.includes('p_carol'));
    expect(naming).toHaveLength(1);
    await a.keys.setMembers(both);
    await a.keys.onSignal('p_carol', { v: 1, t: 'device', device_id: 'DEV_CAROL1' });
    const carols = keysTo(a.wire, 'p_carol');
    expect(carols).toHaveLength(1);
    expect(carols[0].generation).toBeGreaterThan(naming[0].generation);
    expect(carols[0].key).not.toBe(naming[0].key);
    expect(carols[0].gone).toEqual([]);
    // Carol's name is not handed back as absent while she is in.
    await a.keys.onSignal('p_bob', { v: 1, t: 'ask', gone: ['p_carol'] });
    expect(keysTo(a.wire, 'p_bob').at(-1)).toEqual(carols[0]);
  });

  it('never takes a key a departed peer was given, when the sender saw it join but not leave', async () => {
    // Alice receives, bob sends; both real. Carol is only a name in the rosters.
    const a = participant('DEV_ALICE_1');
    const bob = fakeCrypto('DEV_BOB_01', TRUSTED);
    const bWire: { peer: string; data: Record<string, unknown> }[] = [];
    const b = new CallKeys('call_1', 'r1', bob.crypto, fakeFrames(), (peer, data) => bWire.push({ peer, data }), () => undefined);
    const pump = async () => {
      while (a.wire.length + bWire.length > 0) {
        for (const w of a.wire.splice(0)) if (w.peer === 'p_bob') await b.onSignal('p_alice', w.data);
        for (const w of bWire.splice(0)) if (w.peer === 'p_alice') await a.keys.onSignal('p_bob', w.data);
      }
    };
    const carolHas = () => bob.sealedFor.filter((s) => s.startsWith('u_carol/')).map((s) => Number(s.split('#')[1]));
    const withCarol = (self: [string, string]) => new Map([self, ['p_carol', 'u_carol']]);
    await Promise.all([a.keys.start(), b.start()]);
    // Carol was in and left: bob's key names her absent, and alice has taken it.
    await a.keys.setMembers(withCarol(['p_bob', 'u_bob']));
    await b.setMembers(withCarol(['p_alice', 'u_alice']));
    await pump();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    await b.setMembers(new Map([['p_alice', 'u_alice']]));
    await pump();
    const named = a.frames.peers.get('p_bob')!.at(-1)!;
    // Carol joins on both sides and bob gives her his key; alice then sees her leave first.
    await b.setMembers(withCarol(['p_alice', 'u_alice']));
    await b.onSignal('p_carol', { v: 1, t: 'device', device_id: 'DEV_CAROL1' });
    await a.keys.setMembers(withCarol(['p_bob', 'u_bob']));
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    // Before bob's new key reaches alice, and after.
    expect(carolHas()).not.toContain(named);
    for (const k of a.frames.peers.get('p_bob') ?? []) expect(carolHas()).not.toContain(k);
    await pump();
    for (const k of a.frames.peers.get('p_bob') ?? []) expect(carolHas()).not.toContain(k);
    // Bob sees her go: his next key names her, and alice takes it.
    await b.setMembers(new Map([['p_alice', 'u_alice']]));
    await pump();
    const now = a.frames.peers.get('p_bob')!.at(-1)!;
    expect(now).toBeGreaterThan(Math.max(...carolHas()));
  });

  it('owes nothing for a departed peer back as the same user, and still owes it under another', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    const bobKey = (generation: number) => ({ v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation, key: btoa('b'.repeat(32)), gone: [] } }) });
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await a.keys.onSignal('p_bob', bobKey(1));
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    expect(a.frames.peers.has('p_bob')).toBe(false);
    // Back as carol: she may hold bob's key, as any member may.
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    expect(a.frames.peers.get('p_bob')).toEqual([1]);
    // The server says carol is back under her ID as someone else: bob's key, which she holds, stays out.
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_mallory']]));
    expect(a.frames.peers.has('p_bob')).toBe(false);
    // Carol and mallory both left under that ID, so neither one's return is enough.
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_mallory']]));
    expect(a.frames.peers.has('p_bob')).toBe(false);
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    expect(a.frames.peers.has('p_bob')).toBe(false);
  });

  it('holds a peer back on the roster to departures seen while it was away', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    const bobKey = (gone: string[]) => ({ v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation: 1, key: btoa('b'.repeat(32)), gone } }) });
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_dave', 'u_carol']]));
    await a.keys.setMembers(new Map([['p_dave', 'u_carol']]));
    await a.keys.setMembers(new Map());
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    a.wire.length = 0;
    // Bob may not have seen dave go: his key, which dave may hold, waits for him to say so.
    await a.keys.onSignal('p_bob', bobKey([]));
    expect(a.frames.peers.has('p_bob')).toBe(false);
    expect(a.wire).toEqual([{ peer: 'p_bob', data: { v: 1, t: 'ask', gone: ['p_dave'] } }]);
    await a.keys.onSignal('p_bob', bobKey(['p_dave']));
    expect(a.frames.peers.get('p_bob')).toEqual([1]);
  });

  it('retries a failed seal while the peer and key are current', async () => {
    vi.useFakeTimers();
    try {
      const a = participant('DEV_ALICE_1');
      await a.keys.start();
      await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
      vi.mocked(a.crypto.seal).mockRejectedValueOnce(new Error('offline'));
      const hello = a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
      await vi.advanceTimersByTimeAsync(1000);
      await hello;
      expect(a.wire.filter((w) => w.data.t === 'key')).toHaveLength(1);
      expect(a.errors).toEqual([]);
    } finally {
      vi.useRealTimers();
    }
  });

  it('a rotation pending at close installs nothing, so a later call keeps its own key', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    let sealed: (s: string) => void = () => undefined;
    vi.mocked(a.crypto.seal).mockImplementationOnce(() => new Promise((resolve) => { sealed = resolve; }));
    const left = a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    a.keys.close();
    // The next call shares the frame worker and installs its own key.
    const next = new CallKeys('call_2', 'r1', a.crypto, a.frames, () => undefined, () => undefined);
    await next.start();
    sealed('sealed_2');
    await left;
    expect(a.frames.send).toEqual([1, 17, 1]);
  });

  it('drops a key that opens after its peer left', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    let opened: (k: CallKey) => void = () => undefined;
    vi.mocked(a.crypto.open).mockImplementationOnce(() => new Promise((resolve) => { opened = resolve; }));
    const arriving = a.keys.onSignal('p_bob', { v: 1, t: 'key', sealed: 'from bob' });
    await a.keys.setMembers(new Map());
    opened({ room_id: 'r1', call_id: 'call_1', generation: 1, key: btoa('b'.repeat(32)), gone: [] });
    await arriving;
    expect(a.frames.peers.has('p_bob')).toBe(false);
  });

  it('answers a device named before the roster names its peer', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    expect(a.sealedFor).toEqual([]);
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    expect(a.sealedFor).toEqual(['u_bob/DEV_BOB_01#17']);
  });

  it('keeps an early hello for a peer the roster names only later (M10)', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    await a.keys.onSignal('p_carol', { v: 1, t: 'device', device_id: 'DEV_CAROL1' });
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    expect(a.sealedFor.some((s) => s.startsWith('u_carol/DEV_CAROL1#'))).toBe(true);
  });

  it('refuses malformed wire data', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    for (const bad of [null, 'x', { v: 2, t: 'device', device_id: 'DEV_BOB_01' }, { v: 1, t: 'device', device_id: 'bad id!' }, { v: 1, t: 'key', sealed: 'x'.repeat(8193) },
      { v: 1, t: 'ask', gone: [] }, { v: 1, t: 'ask', gone: Array(65).fill('p_x') }, { v: 1, t: 'ask', gone: [7] }]) {
      await a.keys.onSignal('p_bob', bad);
    }
    expect(a.crypto.seal).not.toHaveBeenCalled();
    expect(a.crypto.open).not.toHaveBeenCalled();
  });
});

describe('CallKeys install', () => {
  const bobKey = (generation: number, gone: string[] = []) => ({ v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01',
    key: { room_id: 'r1', call_id: 'call_1', generation, key: btoa(String.fromCharCode(generation).repeat(32)), gone } }) });

  async function withBob() {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01', caps: ['rot2'] });
    a.wire.length = 0;
    const install = a.frames.setPeerKey.bind(a.frames);
    const acks = () => a.wire.filter((w) => w.peer === 'p_bob' && w.data.t === 'ack').map((w) => w.data.generation);
    return { ...a, install, acks };
  }

  it('installs a key sent again after its first install failed, and acks it only then', async () => {
    const a = await withBob();
    a.frames.setPeerKey = vi.fn(a.install).mockRejectedValueOnce(new Error('sink gone'));
    await expect(a.keys.onSignal('p_bob', bobKey(1))).rejects.toThrow('sink gone');
    expect(a.acks()).toEqual([]);
    // Bob resends the unacked key: this time it is installed, and acked.
    await a.keys.onSignal('p_bob', bobKey(1));
    expect(a.frames.peers.get('p_bob')).toEqual([1]);
    expect(a.acks()).toEqual([1]);
  });

  it('installs a key once while it is being installed, and never counts one whose peer was dropped meanwhile', async () => {
    const a = await withBob();
    const held: (() => void)[] = [];
    const setPeerKey = vi.fn((peer: string, index: number) => new Promise<void>((r) => held.push(r)).then(() => a.install(peer, index)));
    a.frames.setPeerKey = setPeerKey;
    const first = a.keys.onSignal('p_bob', bobKey(1));
    await vi.waitFor(() => expect(held).toHaveLength(1));
    // The same key again while the first install is in flight: no second install, no early ack.
    await a.keys.onSignal('p_bob', bobKey(1));
    expect(setPeerKey).toHaveBeenCalledTimes(1);
    expect(a.acks()).toEqual([]);
    held[0]();
    await first;
    expect(a.acks()).toEqual([1]);

    // Carol leaves while bob's next key is being installed: bob's keys are dropped, so that
    // install neither counts nor is acked, and bob is asked for a key naming carol.
    const second = a.keys.onSignal('p_bob', bobKey(17));
    await vi.waitFor(() => expect(held).toHaveLength(2));
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    held[1]();
    await second;
    expect(a.acks()).toEqual([1]);
    expect(a.wire.filter((w) => w.peer === 'p_bob' && w.data.t === 'ask').map((w) => w.data.gone)).toEqual([['p_carol']]);
    // Once it names carol, the same key installs again and is acked.
    a.frames.setPeerKey = vi.fn(a.install);
    await a.keys.onSignal('p_bob', bobKey(17, ['p_carol']));
    expect(a.frames.setPeerKey).toHaveBeenCalledWith('p_bob', 17, expect.any(Uint8Array));
    expect(a.acks()).toEqual([1, 17]);
  });
});

describe('CallKeys install, review round 1', () => {
  const bobKey = (generation: number, gone: string[] = []) => ({ v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01',
    key: { room_id: 'r1', call_id: 'call_1', generation, key: btoa(String.fromCharCode(generation).repeat(32)), gone } }) });
  const hello = { v: 1, t: 'device', device_id: 'DEV_BOB_01', caps: ['rot2'] };

  async function withBob(opts: ConstructorParameters<typeof CallKeys>[6] = {}) {
    const { crypto } = fakeCrypto('DEV_ALICE_1', TRUSTED);
    const frames = fakeFrames();
    const wire: { peer: string; data: Record<string, unknown> }[] = [];
    const errors: unknown[] = [];
    const keys = new CallKeys('call_1', 'r1', crypto, frames, (peer, data) => wire.push({ peer, data }), (e) => errors.push(e), opts);
    await keys.start();
    await keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await keys.onSignal('p_bob', hello);
    wire.length = 0;
    const install = frames.setPeerKey.bind(frames);
    const acks = () => wire.filter((w) => w.peer === 'p_bob' && w.data.t === 'ack').map((w) => w.data.generation);
    return { keys, frames, crypto, errors, install, acks };
  }

  it('never takes a key opened for a seat its peer left meanwhile, even back as the same user', async () => {
    const a = await withBob();
    let opened!: (k: CallKey) => void;
    vi.mocked(a.crypto.open).mockImplementationOnce(() => new Promise((r) => (opened = r)));
    const pending = a.keys.onSignal('p_bob', bobKey(1));
    await a.keys.setMembers(new Map([['p_carol', 'u_carol']]));
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    opened({ room_id: 'r1', call_id: 'call_1', generation: 1, key: btoa(String.fromCharCode(1).repeat(32)), gone: [] });
    await pending;
    expect(a.frames.peers.has('p_bob')).toBe(false);
  });

  it('reports a failed install a roster change started, after cutting before any await', async () => {
    const a = await withBob();
    // Bob's key already names carol, so carol leaving reinstalls it at once.
    await a.keys.onSignal('p_bob', bobKey(1, ['p_carol']));
    expect(a.acks()).toEqual([1]);
    a.frames.setPeerKey = vi.fn().mockRejectedValue(new Error('sink gone'));
    const done = a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    expect(a.frames.suspends).toBe(1);
    await done;
    await vi.waitFor(() => expect(a.errors.map(String)).toEqual(['Error: sink gone']));
  });

  it('retries a failed install once when the key came again during it, and only once', async () => {
    const a = await withBob();
    let fail!: (e: Error) => void;
    a.frames.setPeerKey = vi.fn(a.install).mockImplementationOnce(() => new Promise<void>((_, r) => (fail = r)));
    const first = a.keys.onSignal('p_bob', bobKey(1));
    await vi.waitFor(() => expect(a.frames.setPeerKey).toHaveBeenCalledTimes(1));
    await a.keys.onSignal('p_bob', bobKey(1));
    fail(new Error('sink busy'));
    await first;
    expect(a.frames.setPeerKey).toHaveBeenCalledTimes(2);
    expect(a.frames.peers.get('p_bob')).toEqual([1]);
    expect(a.acks()).toEqual([1]);

    // Failing again, it waits for the next copy instead of looping.
    const b = await withBob();
    b.frames.setPeerKey = vi.fn().mockRejectedValue(new Error('sink gone'));
    let release!: () => void;
    vi.mocked(b.frames.setPeerKey).mockImplementationOnce(() => new Promise<void>((_, r) => (release = () => r(new Error('sink gone')))));
    const held = b.keys.onSignal('p_bob', bobKey(1));
    await vi.waitFor(() => expect(b.frames.setPeerKey).toHaveBeenCalledTimes(1));
    await b.keys.onSignal('p_bob', bobKey(1));
    release();
    await expect(held).rejects.toThrow('sink gone');
    expect(b.frames.setPeerKey).toHaveBeenCalledTimes(2);
  });

  // The limit counts time the page ran: a tab suspended or a laptop asleep while the install
  // was pending does not use it up (a long gap counts as one tick), so a key is not given up on
  // before the page had a chance to apply it.
  it('ends the call when an install never settles, counting only time the page ran', async () => {
    const onFatal = vi.fn();
    const a = await withBob({ onFatal, limits: { installTimeout: 1000 } });
    a.frames.setPeerKey = vi.fn(() => new Promise<void>(() => undefined));
    vi.useFakeTimers();
    try {
      // The clock the deadline reads, which a sleep moves without running any timer.
      let asleep = 0;
      const clock = Date.now;
      vi.spyOn(Date, 'now').mockImplementation(() => clock.call(Date) + asleep);
      const pending = a.keys.onSignal('p_bob', bobKey(1));
      await vi.advanceTimersByTimeAsync(500);
      asleep = 60_000; // no timer ran for a minute
      await vi.advanceTimersByTimeAsync(250);
      expect(onFatal).not.toHaveBeenCalled(); // 750 ms ran
      await vi.advanceTimersByTimeAsync(250);
      expect(onFatal).not.toHaveBeenCalled(); // 1000 ms ran: one more turn for work already due
      await vi.advanceTimersByTimeAsync(1);
      await pending;
      expect(onFatal).toHaveBeenCalledTimes(1);
      expect(String(onFatal.mock.calls[0][0])).toBe('Error: a call key could not be applied in time');
      expect(a.acks()).toEqual([]);
    } finally {
      vi.useRealTimers();
      vi.restoreAllMocks();
    }
  });

  it('stops an install deadline when its peer drops, a newer key replaces it or the call ends', async () => {
    for (const end of ['drop', 'newer', 'close'] as const) {
      const onFatal = vi.fn();
      const a = await withBob({ onFatal, limits: { installTimeout: 1000 } });
      let installs = 0;
      a.frames.setPeerKey = vi.fn(() => (++installs === 1 ? new Promise<void>(() => undefined) : Promise.resolve()));
      vi.useFakeTimers();
      try {
        void a.keys.onSignal('p_bob', bobKey(1));
        await vi.advanceTimersByTimeAsync(250);
        const ticks = vi.spyOn(globalThis, 'setTimeout');
        if (end === 'drop') await a.keys.setMembers(new Map([['p_carol', 'u_carol']]));
        else if (end === 'newer') await a.keys.onSignal('p_bob', bobKey(17));
        else a.keys.close();
        await vi.advanceTimersByTimeAsync(5000);
        // Only the newer key's own install ticks (once, before it settles).
        expect(ticks.mock.calls.filter(([fn]) => fn.name === 'tick').length, end).toBe(end === 'newer' ? 1 : 0);
        expect(onFatal, end).not.toHaveBeenCalled();
      } finally {
        vi.useRealTimers();
        vi.restoreAllMocks();
      }
    }
  });
});

describe('CallFrames', () => {
  it('never installs a key still being derived when sending is suspended or the peer dropped', async () => {
    const posted: { op: string }[] = [];
    vi.stubGlobal('RTCRtpScriptTransform', class {});
    vi.stubGlobal('Worker', class { postMessage(m: { op: string }) { posted.push(m); } terminate() {} });
    try {
      const frames = new CallFrames();
      const raw = new Uint8Array(32).fill(1);
      const send = frames.setSendKey(1, raw);
      const peer = frames.setPeerKey('p_bob', 1, raw);
      frames.suspendSend();
      frames.dropPeer('p_bob');
      await Promise.all([send, peer]);
      expect(posted.map((m) => m.op)).toEqual(['suspend', 'drop']);
      await frames.setSendKey(2, raw);
      expect(posted.map((m) => m.op)).toEqual(['suspend', 'drop', 'send']);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  // Chromium has no generateKeyFrame in the worker, and none at all for encoded streams: without
  // this every picture stands still for 3 s after a key change.
  describe.each(['worker', 'encoded streams'])('key frames asked from the page (%s)', (path) => {
    beforeEach(() => {
      vi.stubGlobal('RTCRtpReceiver', class {});
      if (path === 'worker') {
        vi.stubGlobal('RTCRtpScriptTransform', class {});
        vi.stubGlobal('Worker', class { postMessage() {} terminate() {} });
      } else {
        vi.stubGlobal('RTCRtpSender', class { createEncodedStreams() {} });
      }
    });
    afterEach(() => vi.unstubAllGlobals());

    /** Frames of one link per name, whose senders answer setParameters as given. */
    const linked = (names: string[], setParameters: (name: string, o: { encodingOptions: { keyFrame: boolean }[] }) => unknown) => {
      const frames = new CallFrames();
      const pcs = names.map((peer) => {
        const end = (kind: string) => ({
          track: { kind, readyState: 'live' },
          createEncodedStreams: () => ({ readable: new ReadableStream(), writable: new WritableStream() }),
          getParameters: () => ({ encodings: [{}, {}] }),
          setParameters: (_: unknown, o: { encodingOptions: { keyFrame: boolean }[] }) => setParameters(`${peer} ${kind}`, o),
        });
        const pc = {
          connectionState: 'connected',
          getTransceivers: () => ['audio', 'video'].map((kind) => ({ direction: 'sendrecv', sender: end(kind), receiver: end(kind) })),
        } as unknown as RTCPeerConnection;
        frames.guard(pc, peer);
        return pc;
      });
      return { frames, pcs };
    };
    it('asks each video sender, until its connection is gone', () => {
      const asked: string[] = [];
      const { frames, pcs } = linked(['bob', 'carol'], (name, o) => {
        asked.push(`${name} ${JSON.stringify(o)}`);
        return Promise.reject(new Error('not now')); // never the call's problem
      });
      const each = ['bob', 'carol'].map((p) => `${p} video {"encodingOptions":[{"keyFrame":true},{"keyFrame":true}]}`);
      frames.askSenders();
      expect(asked).toEqual(each);
      frames.forget(pcs[0]);
      frames.askSenders();
      expect(asked).toEqual([...each, each[1]]);
    });

    it('stops asking a browser that does not know the option', () => {
      let calls = 0;
      const { frames } = linked(['bob', 'carol'], () => { calls++; return Promise.resolve(); });
      frames.askSenders();
      frames.askSenders();
      expect(calls).toBe(1);
    });

    it('goes on when the browser refuses the request at once', () => {
      const asked: string[] = [];
      const { frames } = linked(['bob', 'carol'], (name) => { asked.push(name); throw new TypeError('no'); });
      expect(() => frames.askSenders()).not.toThrow();
      expect(asked).toEqual(['bob video', 'carol video']);
    });
  });

  // M10 (Daybreak DB-L1): two join rotations whose derivations finish out of order install the
  // later key, never the older one.
  it('installs the later of two keys whose derivations finish out of order', async () => {
    const posted: { op: string; index?: number }[] = [];
    vi.stubGlobal('RTCRtpScriptTransform', class {});
    vi.stubGlobal('Worker', class { postMessage(m: { op: string; index?: number }) { posted.push(m); } terminate() {} });
    const real = crypto.subtle.importKey.bind(crypto.subtle);
    let release: () => void = () => undefined;
    const held = new Promise<void>((r) => (release = r));
    let first = true;
    const spy = vi.spyOn(crypto.subtle, 'importKey').mockImplementation(async (...a: Parameters<SubtleCrypto['importKey']>) => {
      if (first) {
        first = false;
        await held;
      }
      return real(...a);
    });
    try {
      const frames = new CallFrames();
      const older = frames.setSendKey(1, new Uint8Array(32).fill(1));
      await frames.setSendKey(2, new Uint8Array(32).fill(2));
      release();
      await older;
      expect(posted.filter((m) => m.op === 'send').map((m) => m.index)).toEqual([2]);
    } finally {
      spy.mockRestore();
      vi.unstubAllGlobals();
    }
  });
});

describe('CallKeys close', () => {
  it('runs once, and a cut that throws still drops every peer', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    a.frames.peers.set('p_bob', [1]);
    a.frames.suspendSend = function () {
      this.suspends++;
      throw new Error('sink gone');
    };
    expect(() => a.keys.close()).toThrow('sink gone');
    expect(a.frames.peers.has('p_bob')).toBe(false);
    // dispose() closes again after fatal() did: that call must neither throw nor cut again.
    expect(() => a.keys.close()).not.toThrow();
    expect(a.frames.suspends).toBe(1);
  });
});
