// E2EE SFU calls (E6 PR 2, spec §7): livekit-client's own frame encryption, fed our call keys,
// one per participant (LiveKit identity = our peer ID). Loaded only with livekit-client.
import { BaseKeyProvider, type KeyInfo, type KeyProviderOptions } from 'livekit-client';

import { keyFrameAsker, type KeySink } from './callE2EE';
import { FRAME_SALT, KEY_RING } from './frameCrypto';

/** frameCrypto.ts's format: HKDF key bytes, AES-256-GCM, no ratchet, a key never written off. */
export const SFU_KEY_OPTIONS: KeyProviderOptions = {
  sharedKey: false, ratchetSalt: FRAME_SALT, ratchetWindowSize: 0, failureTolerance: -1, keyringSize: KEY_RING, keySize: 256,
};

// LiveKit derives an ArrayBuffer key with HKDF from this material (createKeyMaterialFromBuffer).
const material = (raw: Uint8Array) => crypto.subtle.importKey('raw', raw as BufferSource, 'HKDF', false, ['deriveBits', 'deriveKey']);

/**
 * Our keys in force, as LiveKit keys. LiveKit has no way to remove a key or stop sending, so a cut
 * (suspend, drop) puts a key nobody else holds over the slots instead: what is sent under it, or
 * what opens only under the old key, is unreadable. As in CallFrames, a key still being imported
 * is installed only if nothing for that participant came after it.
 */
export class SfuKeys extends BaseKeyProvider implements KeySink {
  private readonly cuts = new Map<string, number>();
  private sendIndex = 0;
  private readonly ask = keyFrameAsker();
  /** What we send video with on the SFU (hybridCall.ts), for askSenders. */
  videoSenders: () => RTCRtpSender[] = () => [];

  private constructor(private readonly self: string, private readonly junk: CryptoKey) {
    super(SFU_KEY_OPTIONS);
  }

  static async create(self: string): Promise<SfuKeys> {
    return new SfuKeys(self, await material(crypto.getRandomValues(new Uint8Array(32))));
  }

  // LiveKit posts these again on reconnect, the current index set by whichever came last: an old
  // send key could become current again. Only the keys put below reach the worker.
  override getKeys(): KeyInfo[] {
    return [];
  }

  private next(id: string): number {
    const cut = (this.cuts.get(id) ?? 0) + 1;
    this.cuts.set(id, cut);
    return cut;
  }

  private async install(id: string, index: number, raw: Uint8Array): Promise<void> {
    const cut = this.next(id);
    const key = await material(raw);
    if (this.cuts.get(id) !== cut) return;
    if (id === this.self) this.sendIndex = index % KEY_RING;
    this.onSetEncryptionKey(key, id, index % KEY_RING);
  }

  setSendKey(index: number, raw: Uint8Array): Promise<void> {
    return this.install(this.self, index, raw);
  }

  suspendSend(): void {
    this.next(this.self);
    this.onSetEncryptionKey(this.junk, this.self, this.sendIndex);
  }

  setPeerKey(peer: string, index: number, raw: Uint8Array): Promise<void> {
    return this.install(peer, index, raw);
  }

  askSenders(): void {
    this.ask(this.videoSenders());
  }

  dropPeer(peer: string): void {
    this.next(peer);
    for (let i = 0; i < KEY_RING; i++) this.onSetEncryptionKey(this.junk, peer, i);
  }
}
