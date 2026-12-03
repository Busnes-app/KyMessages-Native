// E6 PR 2: our P2P frames and LiveKit's FrameCryptor (the code Android's and the SFU path's
// encryption follow) are one format. LiveKit's worker source is loaded as it ships in
// livekit-client, with our key provider options.
import { describe, expect, it } from 'vitest';
import vectors from './call-frame-vectors.json';
import { FrameCipher, frameKey } from './frameCrypto';
import { forceEncrypted } from './sfuGuard';
import { SFU_KEY_OPTIONS } from './sfuE2EE';

type LKFrame = { data: ArrayBuffer; timestamp: number; type?: string; getMetadata: () => Record<string, unknown> };
const LK = '../../node_modules/livekit-client/src/e2ee/worker/';
const unhex = (h: string) => Uint8Array.from(h.match(/../g)!, (x) => parseInt(x, 16));
const bytes = (b: ArrayBuffer) => [...new Uint8Array(b)];
const material = (raw: Uint8Array) => crypto.subtle.importKey('raw', raw as BufferSource, 'HKDF', false, ['deriveBits', 'deriveKey']);

// One LiveKit cryptor for one participant, fed frames one at a time.
async function livekit(mode: 'encode' | 'decode', raw: Uint8Array, index: number) {
  const { FrameCryptor, setLocalEncryptionEnabled } = await import(/* @vite-ignore */ `${LK}FrameCryptor`);
  const { ParticipantKeyHandler } = await import(/* @vite-ignore */ `${LK}ParticipantKeyHandler`);
  const keys = new ParticipantKeyHandler('p_alice', SFU_KEY_OPTIONS);
  await keys.setKey(await material(raw), index);
  setLocalEncryptionEnabled(true);
  const cryptor = new FrameCryptor({ participantIdentity: 'p_alice', keys, keyProviderOptions: SFU_KEY_OPTIONS, sifTrailer: new Uint8Array() });
  cryptor.setEncrypted(true);
  let push!: (f: LKFrame) => void;
  const out: LKFrame[] = [];
  let wrote: () => void = () => undefined;
  cryptor.setupTransform(mode,
    new ReadableStream<LKFrame>({ start: (c) => { push = (f) => c.enqueue(f); } }),
    new WritableStream<LKFrame>({ write: (f) => { out.push(f); wrote(); } }), 'track', 'vp8');
  return async (f: LKFrame): Promise<ArrayBuffer | undefined> => {
    const n = out.length;
    const done = new Promise<void>((r) => { wrote = r; });
    push(f);
    await Promise.race([done, new Promise((r) => setTimeout(r, 200))]);
    return out.length > n ? out[out.length - 1].data : undefined;
  };
}

const lkFrame = (data: Uint8Array, kind: string, type: string | null): LKFrame => {
  const f: LKFrame = { data: data.slice().buffer, timestamp: 90_000, getMetadata: () => ({ synchronizationSource: 1234, mimeType: kind === 'video' ? 'video/VP8' : 'audio/opus' }) };
  if (kind === 'video') f.type = type ?? 'delta';
  return f;
};

describe('LiveKit FrameCryptor interop', () => {
  it('LiveKit opens every checked-in vector', async () => {
    for (const v of vectors.vectors) {
      const decode = await livekit('decode', unhex(v.call_key), v.key_index);
      expect(bytes((await decode(lkFrame(unhex(v.frame), v.kind, v.frame_type)))!), v.name).toEqual([...unhex(v.plaintext)]);
    }
  });

  it('a frame the PWA transform seals opens in LiveKit, and LiveKit\'s opens in the PWA transform', async () => {
    for (const v of vectors.vectors) {
      const raw = unhex(v.call_key);
      const kind = v.kind as 'audio' | 'video';
      const type = v.frame_type ?? undefined;
      const plain = unhex(v.plaintext);

      const pwa = new FrameCipher();
      pwa.setSendKey(v.generation, await frameKey(raw));
      const sealed = await pwa.transform({ side: 'send', peer: 'p_bob', kind }, { data: plain.slice().buffer, type });
      const decode = await livekit('decode', raw, v.key_index);
      expect(bytes((await decode(lkFrame(new Uint8Array(sealed!.data), v.kind, v.frame_type)))!), v.name).toEqual([...plain]);

      const encode = await livekit('encode', raw, v.key_index);
      const lkSealed = (await encode(lkFrame(plain, v.kind, v.frame_type)))!;
      expect(bytes(lkSealed).slice(-2), v.name).toEqual([12, v.key_index]);
      const recv = new FrameCipher();
      recv.setPeerKey('p_alice', v.generation, await frameKey(raw));
      const opened = await recv.transform({ side: 'recv', peer: 'p_alice', kind }, { data: lkSealed, type });
      expect(bytes(opened!.data), v.name).toEqual([...plain]);
    }
  });

  it('LiveKit refuses a frame under another key: nothing falls back to plaintext', async () => {
    const v = vectors.vectors[0];
    const decode = await livekit('decode', new Uint8Array(32).fill(9), v.key_index);
    expect(await decode(lkFrame(unhex(v.frame), v.kind, v.frame_type))).toBeUndefined();
  });
});

describe('SFU worker guard', () => {
  it('never lets a message turn encryption off or mark a received track clear', () => {
    expect(forceEncrypted({ kind: 'enable', data: { enabled: false, local: true } }).data).toMatchObject({ enabled: true, local: true });
    expect(forceEncrypted({ kind: 'decode', data: { encrypted: false, trackId: 't' } }).data).toMatchObject({ encrypted: true, trackId: 't' });
    expect(forceEncrypted({ kind: 'updateCodec', data: { encrypted: false } }).data).toMatchObject({ encrypted: true });
    const key = { kind: 'setKey', data: { keyIndex: 1 } };
    expect(forceEncrypted(key)).toBe(key);
  });
});
