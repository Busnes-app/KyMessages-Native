import { describe, expect, it, vi } from 'vitest';
import type { CallKey } from '../crypto/engine';
import { CallKeys, type CallCrypto } from './callE2EE';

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

function fakeFrames() {
  return {
    send: [] as number[],
    peers: new Map<string, number[]>(),
    async setSendKey(index: number) { this.send.push(index); },
    async setPeerKey(peer: string, index: number) { this.peers.set(peer, [...(this.peers.get(peer) ?? []), index]); },
    dropPeer(peer: string) { this.peers.delete(peer); },
  };
}

const TRUSTED = new Set(['u_alice/DEV_ALICE_1', 'u_bob/DEV_BOB_01', 'u_carol/DEV_CAROL1']);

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
      { peer: 'p_bob', data: { v: 1, t: 'device', device_id: 'DEV_ALICE_1' } },
      { peer: 'p_mallory', data: { v: 1, t: 'device', device_id: 'DEV_ALICE_1' } },
    ]);
    a.wire.length = 0;
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    await a.keys.onSignal('p_mallory', { v: 1, t: 'device', device_id: 'DEV_MALLORY' });
    // A guest or stranger peer the server makes up gets nothing, nor a device it names.
    await a.keys.onSignal('p_guest', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    expect(a.sealedFor).toEqual(['u_bob/DEV_BOB_01#1']);
    // Each member's first hello is answered once with ours (it may have missed ours); a hello
    // names a device and carries no key. The key goes only to bob's trusted device.
    expect(a.wire.map((w) => [w.peer, w.data.t])).toEqual([['p_bob', 'device'], ['p_bob', 'key'], ['p_mallory', 'device']]);
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    expect(a.wire.filter((w) => w.data.t === 'device')).toHaveLength(2);

    // Bob's key arrives: stored for bob's peer. One labelled as from another peer (not its
    // sender) or for another call is refused.
    const bob = JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation: 7, key: 'x' } });
    await expect(a.keys.onSignal('p_mallory', { v: 1, t: 'key', sealed: bob })).rejects.toThrow(/unverified/);
    await a.keys.onSignal('p_bob', { v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_0', generation: 6, key: btoa('k'.repeat(32)) } }) });
    await a.keys.onSignal('p_bob', { v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_BOB_01', key: { room_id: 'r1', call_id: 'call_1', generation: 7, key: btoa('k'.repeat(32)) } }) });
    expect(a.frames.peers.get('p_bob')).toEqual([7]);
    expect(a.frames.peers.has('p_mallory')).toBe(false);
  });

  it('makes a new key when anyone leaves, for those still there only, before using it', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob'], ['p_carol', 'u_carol']]));
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    await a.keys.onSignal('p_carol', { v: 1, t: 'device', device_id: 'DEV_CAROL1' });
    await a.keys.onSignal('p_carol', { v: 1, t: 'key', sealed: JSON.stringify({ from: 'DEV_CAROL1', key: { room_id: 'r1', call_id: 'call_1', generation: 1, key: btoa('c'.repeat(32)) } }) });
    expect(a.sealedFor).toEqual(['u_bob/DEV_BOB_01#1', 'u_carol/DEV_CAROL1#1']);

    let sealed: (s: string) => void = () => undefined;
    vi.mocked(a.crypto.seal).mockImplementationOnce(() => new Promise((resolve) => { sealed = resolve; }));
    a.wire.length = 0;
    const left = a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    // Carol left: her key is dropped, and only bob gets generation 2, before it is used.
    await new Promise((r) => setTimeout(r, 0));
    expect(a.frames.peers.has('p_carol')).toBe(false);
    expect(vi.mocked(a.crypto.seal).mock.calls.at(-1)![0]).toEqual({ user_id: 'u_bob', device_id: 'DEV_BOB_01' });
    expect(vi.mocked(a.crypto.seal).mock.calls.at(-1)![1].generation).toBe(2);
    expect(a.frames.send).toEqual([1]);
    sealed('sealed_2');
    await left;
    expect(a.wire).toEqual([{ peer: 'p_bob', data: { v: 1, t: 'key', sealed: 'sealed_2' } }]);
    expect(a.frames.send).toEqual([1, 2]);
    // Carol's later messages are ignored: she is not in the call.
    await a.keys.onSignal('p_carol', { v: 1, t: 'device', device_id: 'DEV_CAROL1' });
    expect(vi.mocked(a.crypto.seal).mock.calls).toHaveLength(3);
  });

  it('drops a key that opens after its peer left', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    let opened: (k: CallKey) => void = () => undefined;
    vi.mocked(a.crypto.open).mockImplementationOnce(() => new Promise((resolve) => { opened = resolve; }));
    const arriving = a.keys.onSignal('p_bob', { v: 1, t: 'key', sealed: 'from bob' });
    await a.keys.setMembers(new Map());
    opened({ room_id: 'r1', call_id: 'call_1', generation: 1, key: btoa('b'.repeat(32)) });
    await arriving;
    expect(a.frames.peers.has('p_bob')).toBe(false);
  });

  it('answers a device named before the roster names its peer', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.start();
    await a.keys.onSignal('p_bob', { v: 1, t: 'device', device_id: 'DEV_BOB_01' });
    expect(a.sealedFor).toEqual([]);
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    expect(a.sealedFor).toEqual(['u_bob/DEV_BOB_01#1']);
  });

  it('refuses malformed wire data', async () => {
    const a = participant('DEV_ALICE_1');
    await a.keys.setMembers(new Map([['p_bob', 'u_bob']]));
    for (const bad of [null, 'x', { v: 2, t: 'device', device_id: 'DEV_BOB_01' }, { v: 1, t: 'device', device_id: 'bad id!' }, { v: 1, t: 'key', sealed: 'x'.repeat(8193) }]) {
      await a.keys.onSignal('p_bob', bad);
    }
    expect(a.crypto.seal).not.toHaveBeenCalled();
    expect(a.crypto.open).not.toHaveBeenCalled();
  });
});
