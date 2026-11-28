import { describe, expect, it } from 'vitest';
import { FrameCipher, frameKey, openFrame, sealFrame } from './frameCrypto';

const raw = (n: number) => new Uint8Array(32).fill(n);
const frame = (bytes: number[], type?: string) => ({ data: new Uint8Array(bytes).buffer, type });
const bytes = (b: ArrayBuffer) => [...new Uint8Array(b)];

describe('call frame encryption', () => {
  it('seals a frame so only the same key opens it, with the codec header clear but bound', async () => {
    const k = await frameKey(raw(1));
    const plain = [9, 8, 7, 1, 2, 3, 4, 5, 6, 7, 8, 9];
    const sealed = await sealFrame(k, 5, new Uint8Array(plain).buffer, 3);
    const s = new Uint8Array(sealed);
    expect(bytes(sealed).slice(0, 3)).toEqual([9, 8, 7]);
    expect([...s.slice(-2)]).toEqual([3, 5]);
    expect(bytes(sealed).join()).not.toContain(plain.slice(3).join());
    expect(bytes((await openFrame(() => k, sealed))!)).toEqual(plain);

    // Another key, a missing index, a changed header byte or ciphertext byte: refused.
    const other = await frameKey(raw(2));
    expect(await openFrame(() => other, sealed)).toBeUndefined();
    expect(await openFrame((i) => (i === 4 ? k : undefined), sealed)).toBeUndefined();
    // The header, the ciphertext, the clear length or the index changed: refused.
    for (const at of [0, 4, s.length - 2]) {
      const bad = s.slice();
      bad[at] ^= 1;
      expect(await openFrame(() => k, bad.buffer)).toBeUndefined();
    }
  });

  it('sends nothing without a key and plays nothing that does not open', async () => {
    const alice = new FrameCipher();
    const bob = new FrameCipher();
    const send = { side: 'send', peer: 'p_bob', kind: 'video' } as const;
    const recv = { side: 'recv', peer: 'p_alice', kind: 'video' } as const;
    expect(await alice.transform(send, frame([1, 2, 3, 4, 5]))).toBeUndefined();

    alice.setSendKey(1, await frameKey(raw(1)));
    const out = await alice.transform(send, frame([1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12], 'key'));
    expect(out).toBeDefined();
    const wire = out!.data.slice(0);
    // Bob has no key for alice yet, or has another peer's: dropped.
    expect(await bob.transform(recv, { data: wire.slice(0), type: 'key' })).toBeUndefined();
    bob.setPeerKey('p_carol', 1, await frameKey(raw(1)));
    expect(await bob.transform(recv, { data: wire.slice(0), type: 'key' })).toBeUndefined();
    bob.setPeerKey('p_alice', 1, await frameKey(raw(1)));
    expect(bytes((await bob.transform(recv, { data: wire.slice(0), type: 'key' }))!.data)).toEqual([1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12]);
    // A plaintext frame the server injects is never played.
    expect(await bob.transform(recv, frame([1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 1], 'key'))).toBeUndefined();
    // Once alice is gone, her key goes with her.
    bob.dropPeer('p_alice');
    expect(await bob.transform(recv, { data: wire.slice(0), type: 'key' })).toBeUndefined();
  });

  it('keeps a few recent keys per peer, so frames in flight across a rotation open', async () => {
    const alice = new FrameCipher();
    const bob = new FrameCipher();
    const send = { side: 'send', peer: 'p_bob', kind: 'audio' } as const;
    const recv = { side: 'recv', peer: 'p_alice', kind: 'audio' } as const;
    const wires: ArrayBuffer[] = [];
    for (let g = 1; g <= 5; g++) {
      const k = await frameKey(raw(g));
      alice.setSendKey(g, k);
      bob.setPeerKey('p_alice', g, k);
      wires.push((await alice.transform(send, frame([g, 1, 2, 3])))!.data);
    }
    expect(await bob.transform(recv, { data: wires[0] })).toBeUndefined(); // the oldest is gone
    for (const w of wires.slice(1)) expect(await bob.transform(recv, { data: w })).toBeDefined();
  });
});
