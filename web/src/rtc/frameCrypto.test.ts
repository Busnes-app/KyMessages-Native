import { describe, expect, it, vi } from 'vitest';
import vectors from './call-frame-vectors.json';
import { FrameCipher, frameKey, openFrame, sealFrame } from './frameCrypto';

const raw = (n: number) => new Uint8Array(32).fill(n);
const frame = (bytes: number[], type?: string) => ({ data: new Uint8Array(bytes).buffer, type });
const bytes = (b: ArrayBuffer) => [...new Uint8Array(b)];
const unhex = (h: string) => Uint8Array.from(h.match(/../g)!, (x) => parseInt(x, 16));

describe('call frame encryption (LiveKit FrameCryptor format)', () => {
  it('seals a frame so only the same key opens it, with the codec header clear but bound', async () => {
    const k = await frameKey(raw(1));
    const plain = [9, 8, 7, 1, 2, 3, 4, 5, 6, 7, 8, 9];
    const sealed = await sealFrame(k, 21, new Uint8Array(plain).buffer, 3);
    const s = new Uint8Array(sealed);
    expect(bytes(sealed).slice(0, 3)).toEqual([9, 8, 7]);
    // Trailer: IV length, then the key index (generation mod 16).
    expect([...s.slice(-2)]).toEqual([12, 5]);
    expect(s.length).toBe(3 + 9 + 16 + 12 + 2);
    expect(bytes(sealed).join()).not.toContain(plain.slice(3).join());
    expect(bytes((await openFrame(() => k, sealed, 3))!)).toEqual(plain);

    // Another key, a missing index, a changed header, ciphertext, IV length or index: refused.
    expect(await openFrame(() => undefined, sealed, 3)).toBeUndefined();
    const other = await frameKey(raw(2));
    expect(await openFrame(() => other, sealed, 3)).toBeUndefined();
    expect(await openFrame((i) => (i === 4 ? k : undefined), sealed, 3)).toBeUndefined();
    for (const at of [0, 4, s.length - 2, s.length - 1]) {
      const bad = s.slice();
      bad[at] ^= 1;
      expect(await openFrame((i) => (i === 5 ? k : undefined), bad.buffer, 3)).toBeUndefined();
    }
    // The receiver reads the header length from the frame type, so a wrong one never opens.
    expect(await openFrame(() => k, sealed, 10)).toBeUndefined();
  });

  it('reproduces the checked-in vectors native clients test against', async () => {
    for (const v of vectors.vectors) {
      const key = await frameKey(unhex(v.call_key));
      const sealed = await sealFrame(key, v.generation, unhex(v.plaintext).buffer, v.clear_bytes, unhex(v.iv));
      expect(bytes(sealed), v.name).toEqual([...unhex(v.frame)]);
      const cipher = new FrameCipher();
      cipher.setPeerKey('p', v.generation, key);
      const out = await cipher.transform({ side: 'recv', peer: 'p', kind: v.kind as 'audio' | 'video' }, { data: unhex(v.frame).buffer, type: v.frame_type ?? undefined });
      expect(bytes(out!.data), v.name).toEqual([...unhex(v.plaintext)]);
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
    expect(await bob.transform(recv, frame([1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 12, 1], 'key'))).toBeUndefined();
    // Once alice is gone, her key goes with her.
    bob.dropPeer('p_alice');
    expect(await bob.transform(recv, { data: wire.slice(0), type: 'key' })).toBeUndefined();
  });

  // The receive side of the barrier: a frame being decrypted when its sender is dropped is
  // dropped too, while one in flight across a new key from that sender still plays.
  it('plays nothing still being decrypted when its sender was dropped', async () => {
    const alice = new FrameCipher();
    const bob = new FrameCipher();
    const send = { side: 'send', peer: 'p_bob', kind: 'audio' } as const;
    const recv = { side: 'recv', peer: 'p_alice', kind: 'audio' } as const;
    const k = await frameKey(raw(1));
    alice.setSendKey(1, k);
    const wire = (await alice.transform(send, frame([1, 2, 3, 4])))!.data;
    const real = crypto.subtle.decrypt.bind(crypto.subtle);
    let release: () => void = () => undefined;
    const spy = vi.spyOn(crypto.subtle, 'decrypt').mockImplementation(async (...a: Parameters<SubtleCrypto['decrypt']>) => {
      await new Promise<void>((r) => (release = r));
      return real(...a);
    });
    try {
      bob.setPeerKey('p_alice', 1, k);
      const dropped = bob.transform(recv, { data: wire.slice(0) });
      bob.dropPeer('p_alice');
      bob.setPeerKey('p_alice', 1, k);
      release();
      expect(await dropped).toBeUndefined();
      const rotated = bob.transform(recv, { data: wire.slice(0) });
      bob.setPeerKey('p_alice', 17, await frameKey(raw(2)));
      release();
      expect(bytes((await rotated)!.data)).toEqual([1, 2, 3, 4]);
    } finally {
      spy.mockRestore();
    }
  });

  it('refuses video in any codec but VP8, and passes empty frames as LiveKit does', async () => {
    const alice = new FrameCipher();
    alice.setSendKey(1, await frameKey(raw(1)));
    const send = { side: 'send', peer: 'p_bob', kind: 'video' } as const;
    const h264 = { ...frame([0, 0, 0, 1, 0x65, 1, 2, 3], 'key'), getMetadata: () => ({ mimeType: 'video/H264' }) };
    expect(await alice.transform(send, h264)).toBeUndefined();
    const vp8 = { ...frame([1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11], 'key'), getMetadata: () => ({ mimeType: 'video/VP8' }) };
    expect(await alice.transform(send, vp8)).toBeDefined();
    const empty = frame([]);
    expect(await alice.transform(send, empty)).toBe(empty);
    expect(empty.data.byteLength).toBe(0);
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
