import type { FileDescriptor } from './attachments';
import { isObj, isStr } from './records';
import type { CryptoStore } from './store';

// Messages whose send the server has not confirmed yet, kept so a reload does not lose them. They
// live in the user's own crypto store, so another account never sees them and sign-out deletes
// them, and are encrypted under a key derived from the store's pickle key.

const PREFIX = 'unsent:';
/** More are not kept: the page then warns before it is left. Nothing kept is ever dropped for room. */
export const MAX_UNSENT = 20;

export interface UnsentMessage {
  /** The send's idempotency key: the server takes it once, whoever sends it and how often. */
  key: string;
  room_id: string;
  room_name: string;
  body: string;
  reply_to_id?: string;
  /** Uploaded files only, with their keys. */
  files: FileDescriptor[];
  /** When Send was pressed, by this browser's clock. */
  sent_at: number;
  /** Why the server or this device refused it. Such a message waits for the person's Retry. */
  error?: string;
}

// `error` is no message content and stays readable, so it can be set without opening the rest.
interface UnsentRecord { iv: Uint8Array; ct: ArrayBuffer; error?: string }

export class UnsentMessages {
  private wrap?: Promise<CryptoKey>;

  constructor(private readonly store: CryptoStore, private readonly pickleKey: Uint8Array, private readonly userId: string) {}

  /** Keeps m, or replaces the copy of the same send; rejects when MAX_UNSENT others are kept. */
  async save(m: UnsentMessage): Promise<void> {
    const kept = await this.store.list<UnsentRecord>(PREFIX);
    if (kept.length >= MAX_UNSENT && !kept.some(([k]) => k === PREFIX + m.key)) throw new Error('Too many unsent messages');
    const { key, error, ...content } = m;
    const iv = crypto.getRandomValues(new Uint8Array(12));
    const ct = await crypto.subtle.encrypt(this.params(key, iv), await this.wrapKey(), new TextEncoder().encode(JSON.stringify(content)));
    await this.store.write([[PREFIX + key, { iv, ct, ...(error === undefined ? {} : { error }) } satisfies UnsentRecord]]);
  }

  /** Records why a kept message was refused; nothing when it is no longer kept. */
  async refuse(key: string, error: string): Promise<void> {
    await this.store.update<UnsentRecord>(PREFIX + key, (r) => (r ? { ...r, error } : r));
  }

  async drop(key: string): Promise<void> {
    await this.store.write([], [PREFIX + key]);
  }

  async get(key: string): Promise<UnsentMessage | undefined> {
    const r = await this.store.get<UnsentRecord>(PREFIX + key);
    return r && this.open(key, r);
  }

  /** Every kept message, oldest first. */
  async list(): Promise<UnsentMessage[]> {
    const rows = await this.store.list<UnsentRecord>(PREFIX);
    const all = await Promise.all(rows.map(([k, r]) => this.open(k.slice(PREFIX.length), r)));
    return all.filter((m) => m !== undefined).sort((a, b) => a.sent_at - b.sent_at);
  }

  private async open(key: string, r: UnsentRecord): Promise<UnsentMessage | undefined> {
    try {
      const c: unknown = JSON.parse(new TextDecoder().decode(await crypto.subtle.decrypt(this.params(key, r.iv), await this.wrapKey(), r.ct)));
      if (!isObj(c) || !isStr(c.room_id) || !isStr(c.body) || typeof c.sent_at !== 'number' || !Array.isArray(c.files)) return undefined;
      return { ...(c as Omit<UnsentMessage, 'key' | 'error'>), key, ...(r.error === undefined ? {} : { error: r.error }) };
    } catch {
      return undefined; // not this device's to read
    }
  }

  // The user and the send are bound in, so a record moved to another store or key does not open.
  private params(key: string, iv: Uint8Array): AesGcmParams {
    return { name: 'AES-GCM', iv: iv as BufferSource, additionalData: new TextEncoder().encode(`${this.userId}\n${key}`) };
  }

  private wrapKey(): Promise<CryptoKey> {
    this.wrap ??= crypto.subtle.importKey('raw', this.pickleKey as BufferSource, 'HKDF', false, ['deriveKey']).then((base) => crypto.subtle.deriveKey(
      { name: 'HKDF', hash: 'SHA-256', salt: new Uint8Array(0), info: new TextEncoder().encode('kymessages.local.v1/unsent') },
      base, { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'],
    ));
    return this.wrap;
  }
}
