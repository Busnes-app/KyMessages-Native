// Call frame encryption (E6, spec §7): every encoded audio/video frame to or from a member is
// AES-256-GCM sealed under the sending participant's call key, inside the browser, before the
// packetizer. Frame: clear codec header (authenticated) | ciphertext+tag | IV (12) | key index (1).
// It fails closed: no send key means the frame is dropped, and a frame that does not open under
// one of that peer's keys is dropped, never played.

/** HKDF info binding a raw 32-byte call key to frame encryption only. */
export const FRAME_INFO = 'kymessages.call-frame.v1';
const IV_BYTES = 12;
/** Keys kept per sender, so frames still in flight across a rotation open. */
const KEPT = 4;
const MAX_CLEAR = 10;

export type Side = 'send' | 'recv';
export type MediaKind = 'audio' | 'video';
export interface FrameOptions { side: Side; peer: string; kind: MediaKind }
interface EncodedFrame { data: ArrayBuffer; type?: string }

/** The AES-GCM key a raw call key derives (non-extractable; structured-clones into a worker). */
export async function frameKey(raw: Uint8Array): Promise<CryptoKey> {
  if (raw.byteLength !== 32) throw new Error('A call key is 32 bytes');
  const base = await crypto.subtle.importKey('raw', raw as BufferSource, 'HKDF', false, ['deriveKey']);
  return crypto.subtle.deriveKey(
    { name: 'HKDF', hash: 'SHA-256', salt: new Uint8Array(32), info: new TextEncoder().encode(FRAME_INFO) },
    base, { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'],
  );
}

// The codec bytes the packetizer and depacketizer read stay clear, as in LiveKit: a VP8 key
// frame's 10-byte header, a delta frame's 3, and Opus's TOC byte. They are authenticated.
function clearBytes(kind: MediaKind, frame: EncodedFrame): number {
  const n = kind === 'audio' ? 1 : frame.type === 'key' ? 10 : 3;
  return Math.min(n, frame.data.byteLength);
}

// The trailer names the clear length and key index; both are authenticated with the header.
const aad = (header: Uint8Array, clear: number, index: number) => {
  const a = new Uint8Array(header.byteLength + 2);
  a.set(header, 0);
  a[header.byteLength] = clear;
  a[header.byteLength + 1] = index;
  return a;
};

export async function sealFrame(key: CryptoKey, index: number, data: ArrayBuffer, clear: number): Promise<ArrayBuffer> {
  const bytes = new Uint8Array(data);
  const iv = crypto.getRandomValues(new Uint8Array(IV_BYTES));
  const header = bytes.slice(0, clear);
  const sealed = new Uint8Array(await crypto.subtle.encrypt({ name: 'AES-GCM', iv, additionalData: aad(header, clear, index & 0xff) }, key, bytes.subarray(clear)));
  const out = new Uint8Array(clear + sealed.byteLength + IV_BYTES + 2);
  out.set(header, 0);
  out.set(sealed, clear);
  out.set(iv, clear + sealed.byteLength);
  out[out.byteLength - 2] = clear;
  out[out.byteLength - 1] = index & 0xff;
  return out.buffer;
}

/** The frame's plaintext, or undefined when it does not open under the key its index names. */
export async function openFrame(keyFor: (index: number) => CryptoKey | undefined, data: ArrayBuffer): Promise<ArrayBuffer | undefined> {
  const bytes = new Uint8Array(data);
  const index = bytes[bytes.byteLength - 1];
  const clear = bytes[bytes.byteLength - 2];
  if (bytes.byteLength < 16 + IV_BYTES + 2 || clear > MAX_CLEAR || bytes.byteLength < clear + 16 + IV_BYTES + 2) return undefined;
  const key = keyFor(index);
  if (!key) return undefined;
  const end = bytes.byteLength - 2 - IV_BYTES;
  try {
    const plain = new Uint8Array(await crypto.subtle.decrypt(
      { name: 'AES-GCM', iv: bytes.slice(end, end + IV_BYTES), additionalData: aad(bytes.slice(0, clear), clear, index) },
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
  private readonly peers = new Map<string, Map<number, CryptoKey>>();

  setSendKey(index: number, key: CryptoKey): void {
    this.send = { index: index & 0xff, key };
  }

  /** No frame is sent until the next send key. */
  suspend(): void {
    this.send = undefined;
  }

  setPeerKey(peer: string, index: number, key: CryptoKey): void {
    const keys = this.peers.get(peer) ?? new Map<number, CryptoKey>();
    keys.delete(index & 0xff);
    keys.set(index & 0xff, key);
    while (keys.size > KEPT) keys.delete(keys.keys().next().value as number);
    this.peers.set(peer, keys);
  }

  dropPeer(peer: string): void {
    this.peers.delete(peer);
  }

  async transform(opts: FrameOptions, frame: EncodedFrame): Promise<EncodedFrame | undefined> {
    if (opts.side === 'send') {
      const s = this.send;
      if (!s) return undefined;
      frame.data = await sealFrame(s.key, s.index, frame.data, clearBytes(opts.kind, frame));
      return frame;
    }
    const keys = this.peers.get(opts.peer);
    const plain = await openFrame((i) => keys?.get(i), frame.data);
    if (!plain) return undefined;
    frame.data = plain;
    return frame;
  }

  /** onFrame hears whether each frame was passed on (a dropped one leaves the decoder needing a key frame). */
  stream(opts: FrameOptions, onFrame?: (passed: boolean) => void): TransformStream<EncodedFrame, EncodedFrame> {
    return new TransformStream({
      transform: async (frame, out) => {
        const done = await this.transform(opts, frame);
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
  | { op: 'drop'; peer: string };

export function applyMessage(cipher: FrameCipher, m: WorkerMessage): void {
  if (m.op === 'send') cipher.setSendKey(m.index, m.key);
  else if (m.op === 'suspend') cipher.suspend();
  else if (m.op === 'peer') cipher.setPeerKey(m.peer, m.index, m.key);
  else cipher.dropPeer(m.peer);
}
