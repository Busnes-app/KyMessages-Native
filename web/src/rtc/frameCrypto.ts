// Call frame encryption (E6, spec §7) in LiveKit's FrameCryptor format, so the web, Android's
// built-in FrameCryptor and LiveKit SFU calls share one wire format. Every encoded frame to or from
// a member is AES-256-GCM sealed under the sending participant's call key, before the packetizer:
// clear codec header | ciphertext+tag | IV (12) | IV length (12) | key index. The clear header is
// the AAD. It fails closed: no send key means the frame is dropped, and a frame that does not open
// under one of that peer's keys is dropped, never played.

/** LiveKit's ratchet salt, the HKDF salt of every frame key (`KeyProviderOptions.ratchetSalt`). */
export const FRAME_SALT = 'LKFrameEncryptionKey';
/** Key indexes are a sender's generation mod this (LiveKit's `keyringSize`). */
export const KEY_RING = 16;
const IV_BYTES = 12;
const TAG_BYTES = 16;
/**
 * Keys kept per sender, so frames still in flight across a rotation open. This helps only senders
 * that move slot on each rotation (old clients); a rotation v2 sender overwrites one slot, so its
 * previous key is gone once the new one is installed (rotation v2 §1.6).
 */
const KEPT = 4;

export type Side = 'send' | 'recv';
export type MediaKind = 'audio' | 'video';
export interface FrameOptions { side: Side; peer: string; kind: MediaKind }
interface EncodedFrame { data: ArrayBuffer; type?: string; getMetadata?: () => { mimeType?: string } }

/**
 * The AES-GCM key a raw call key derives, as LiveKit does for key bytes: HKDF-SHA256 with salt
 * FRAME_SALT and 128 zero bytes of info, 256 bits (non-extractable; structured-clones into a worker).
 */
export async function frameKey(raw: Uint8Array): Promise<CryptoKey> {
  if (raw.byteLength !== 32) throw new Error('A call key is 32 bytes');
  const base = await crypto.subtle.importKey('raw', raw as BufferSource, 'HKDF', false, ['deriveKey']);
  return crypto.subtle.deriveKey(
    { name: 'HKDF', hash: 'SHA-256', salt: new TextEncoder().encode(FRAME_SALT), info: new Uint8Array(128) },
    base, { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'],
  );
}

// The codec bytes the packetizer and depacketizer read stay clear, as LiveKit's: a VP8 key frame's
// 10-byte header, a delta frame's 3, an empty frame's none, and Opus's TOC byte.
function clearBytes(kind: MediaKind, frame: EncodedFrame): number {
  const n = kind === 'audio' ? 1 : frame.type === 'key' ? 10 : frame.type === 'empty' ? 0 : 3;
  return Math.min(n, frame.data.byteLength);
}

/** `iv` is for test vectors only: a frame's IV is otherwise random. */
export async function sealFrame(key: CryptoKey, index: number, data: ArrayBuffer, clear: number, iv = crypto.getRandomValues(new Uint8Array(IV_BYTES))): Promise<ArrayBuffer> {
  const bytes = new Uint8Array(data);
  const header = bytes.slice(0, clear);
  const sealed = new Uint8Array(await crypto.subtle.encrypt({ name: 'AES-GCM', iv: iv as BufferSource, additionalData: header }, key, bytes.subarray(clear)));
  const out = new Uint8Array(clear + sealed.byteLength + IV_BYTES + 2);
  out.set(header, 0);
  out.set(sealed, clear);
  out.set(iv, clear + sealed.byteLength);
  out[out.byteLength - 2] = IV_BYTES;
  out[out.byteLength - 1] = index % KEY_RING;
  return out.buffer;
}

/** The frame's plaintext, or undefined when it does not open under the key its index names. */
export async function openFrame(keyFor: (index: number) => CryptoKey | undefined, data: ArrayBuffer, clear: number): Promise<ArrayBuffer | undefined> {
  const bytes = new Uint8Array(data);
  if (bytes.byteLength < clear + TAG_BYTES + IV_BYTES + 2 || bytes[bytes.byteLength - 2] !== IV_BYTES) return undefined;
  const key = keyFor(bytes[bytes.byteLength - 1]);
  if (!key) return undefined;
  const end = bytes.byteLength - 2 - IV_BYTES;
  try {
    const plain = new Uint8Array(await crypto.subtle.decrypt(
      { name: 'AES-GCM', iv: bytes.slice(end, end + IV_BYTES), additionalData: bytes.slice(0, clear) },
      key, bytes.subarray(clear, end),
    ));
    const out = new Uint8Array(clear + plain.byteLength);
    out.set(bytes.subarray(0, clear), 0);
    out.set(plain, clear);
    return out.buffer;
  } catch {
    return undefined;
  }
}

/** The keys one side of a call holds: its own send key and each peer's recent keys. */
export class FrameCipher {
  private send: { index: number; key: CryptoKey } | undefined;
  // The send barrier (rotation v2 §1.3): every suspend and every new send key advance it. A frame
  // is sealed under the key it looked up, but passed on only if no cut or key came while it was
  // being encrypted, so nothing under a suspended (or replaced) key leaves after the cut.
  private sendEpoch = 0;
  private readonly peers = new Map<string, Map<number, CryptoKey>>();

  setSendKey(index: number, key: CryptoKey): void {
    this.sendEpoch++;
    this.send = { index: index % KEY_RING, key };
  }

  /** No frame is sent until the next send key, including one being encrypted now. */
  suspend(): void {
    this.sendEpoch++;
    this.send = undefined;
  }

  setPeerKey(peer: string, index: number, key: CryptoKey): void {
    const keys = this.peers.get(peer) ?? new Map<number, CryptoKey>();
    keys.delete(index % KEY_RING);
    keys.set(index % KEY_RING, key);
    while (keys.size > KEPT) keys.delete(keys.keys().next().value as number);
    this.peers.set(peer, keys);
  }

  dropPeer(peer: string): void {
    this.peers.delete(peer);
  }

  async transform(opts: FrameOptions, frame: EncodedFrame): Promise<EncodedFrame | undefined> {
    // An empty frame (DTX) carries nothing and passes as it is, as in LiveKit.
    if (frame.data.byteLength === 0) return frame;
    // The clear header sizes are VP8's: other video codecs are refused, never sent or played.
    const mime = frame.getMetadata?.().mimeType;
    if (opts.kind === 'video' && mime && !/^video\/vp8$/i.test(mime)) return undefined;
    if (opts.side === 'send') {
      const s = this.send;
      if (!s) return undefined;
      const epoch = this.sendEpoch;
      const sealed = await sealFrame(s.key, s.index, frame.data, clearBytes(opts.kind, frame));
      // A suspend or another key came while this frame was being encrypted: drop it (§1.3).
      if (this.sendEpoch !== epoch) return undefined;
      frame.data = sealed;
      return frame;
    }
    const keys = this.peers.get(opts.peer);
    const plain = await openFrame((i) => keys?.get(i), frame.data, clearBytes(opts.kind, frame));
    // The receive barrier: dropPeer removes these keys (a key set after it starts a new set), so a
    // frame still being decrypted when its sender's keys were dropped is not played.
    if (!plain || this.peers.get(opts.peer) !== keys) return undefined;
    frame.data = plain;
    return frame;
  }

  /**
   * onFrame hears whether each frame was passed on (a dropped one leaves the decoder needing a key
   * frame). onFault hears when the cipher itself throws: the stream then errors and passes nothing.
   */
  stream(opts: FrameOptions, onFrame?: (passed: boolean) => void, onFault?: () => void): TransformStream<EncodedFrame, EncodedFrame> {
    return new TransformStream({
      transform: async (frame, out) => {
        let done: EncodedFrame | undefined;
        try {
          done = await this.transform(opts, frame);
        } catch (e) {
          onFault?.();
          throw e;
        }
        if (done) out.enqueue(done);
        onFrame?.(done !== undefined);
      },
    });
  }
}

/** Messages from the page to the frame worker. */
export type WorkerMessage =
  | { op: 'send'; index: number; key: CryptoKey }
  | { op: 'suspend' }
  | { op: 'peer'; peer: string; index: number; key: CryptoKey }
  | { op: 'drop'; peer: string }
  // Asks every video sender for a key frame (rotation v2 §1.4).
  | { op: 'keyframe' };

export function applyMessage(cipher: FrameCipher, m: WorkerMessage): void {
  if (m.op === 'send') cipher.setSendKey(m.index, m.key);
  else if (m.op === 'suspend') cipher.suspend();
  else if (m.op === 'peer') cipher.setPeerKey(m.peer, m.index, m.key);
  else if (m.op === 'drop') cipher.dropPeer(m.peer);
}
