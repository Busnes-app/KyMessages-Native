// A stand-in for chat/e2ee.ts in page tests, which run without the WebAssembly core: "sealing"
// base64-encodes the inner JSON under a session name, and a message opens once its session's key
// has "arrived". Use with vi.mock('../chat/e2ee', () => import('../chat/e2eeFake')).
import { expectOriginal, messageFiles, needsOriginal, type OpenedEnvelope } from '../crypto/attachments';
import { NoRecipient, type RoomInner } from '../crypto/engine';
import { Transient } from '../crypto/records';
import { AddedSince, type UnsentMessage } from '../crypto/unsent';
import type { ChatMessage } from './types';

export const UNAVAILABLE = 'Encryption is not available in this browser yet.';
export const NOT_YET = 'This message could not be opened yet.';
export const EARLY = 'This message was sent before this device could read the room.';
export const retryable = (reason: string) => reason === UNAVAILABLE || reason === NOT_YET || reason === EARLY;
export const MAX_MESSAGE_BYTES = 16 << 10;
export const MAX_INNER_BYTES = 32 << 10;

const keys = new Set<string>(['s_own']);
const listeners = new Set<() => void>();

/** A stored envelope as another member's device would have written it. */
export function fakeEnvelope(inner: RoomInner, session = 's_own'): string {
  return JSON.stringify({ alg: 'megolm.v1', sender_key: 'k', device_id: 'DEVICE0001', session_id: session, ciphertext: btoa(JSON.stringify(inner)) });
}

/** Lets messages in session open, and wakes whoever waits for keys. */
let keyGen = 0;
export const keyGeneration = () => keyGen;

const sessionGen = new Map<string, number>();
export const keysArrivedFor = (session: string | undefined, since: number) => (session === undefined ? keyGen : sessionGen.get(session) ?? 0) > since;

export function deliverKey(session: string): void {
  keys.add(session);
  keyGen++;
  sessionGen.set(session, keyGen);
  for (const fn of listeners) fn();
}

/** Stores a key without telling listeners, as when keys land between an open and its display. */
export function storeKeySilently(session: string): void {
  keys.add(session);
  keyGen++;
  sessionGen.set(session, keyGen);
}

let unavailable = false;

/** Makes every encrypted message fail as if this browser's device had not started. */
export function setFakeUnavailable(v: boolean): void {
  unavailable = v;
}

export function resetFakeE2EE(): void {
  keys.clear();
  sessionGen.clear();
  keys.add('s_own');
  unavailable = false;
  started = true;
  fakeIdentity = { state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false };
  fakeChanges = [];
  fakePending = { pending: false, exhausted: false };
  fakeUnsent.kept.clear();
  fakeUnsent.full = false;
  fakeUnsent.noRecipient = undefined;
  fakeUnsent.delay = 0;
  fakeUnsent.changed = [];
  fakeUnsent.lists = 0;
  fakeUnsent.failReads = 0;
  fakeUnsent.sealing = undefined;
  fakeUnsent.busy = 0;
  fakeUnsent.members = ['u_alice'];
  signedOut = false;
}

// The device starts unless a test says it failed; a later retry can bring it up (setFakeStarted).
let started = true;
let signedOut = false;
export class SignedOut extends Error {}
export const startE2EE = async () => {
  if (signedOut) throw new SignedOut('You are signed out');
  if (!started) throw new Error('The post-quantum module did not load');
  return {};
};
export const encryptionReadyFor = () => started;
/** Fails (false) or brings up (true) the device, announcing it as a real start-up does. */
export function setFakeStarted(v: boolean): void {
  started = v;
  if (v) {
    keyGen++;
    for (const fn of listeners) fn();
  }
}
/** The session ended before the page's device started. */
export function setFakeSignedOut(): void {
  signedOut = true;
  started = false;
}
export const receiveRoomKeys = () => undefined;
export const roomMemberLeft = () => undefined;
export const lostAtSignOut = async (_userId: string) => ({ keys: false, unsent: [...fakeUnsent.kept.keys()] });
export const finishKeyBackup = lostAtSignOut;
export const retireDevice = () => ({
  wait: Promise.resolve(true),
  unsaved: () => false,
  replaceIfRetired: async () => undefined,
});
export const abandonDevice = async () => undefined;
export const forgetCryptoStore = async () => undefined;
export const forgetOtherCryptoStores = async () => false;
export const closeDevice = () => undefined;
export const replaceDevice = async () => undefined;

export function onRoomKeys(fn: () => void): () => void {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

export async function sealRoomMessage(roomId: string, inner: Omit<RoomInner, 'room_id'>, unsent?: UnsentMessage): Promise<string> {
  // As the engine: a device that is not verified does not send.
  if (fakeIdentity.state !== 'verified') throw new Error('Set up encryption or verify this device to send encrypted messages.');
  if (fakeUnsent.sealing) await fakeUnsent.sealing;
  if (fakeUnsent.busy > 0) {
    fakeUnsent.busy--;
    throw new Transient('Too many chat actions; try again shortly');
  }
  const added = unsent?.members && fakeUnsent.members.find((id) => !unsent.members!.includes(id));
  if (added) throw new AddedSince(added);
  if (unsent && fakeUnsent.noRecipient) throw new NoRecipient(...fakeUnsent.noRecipient);
  const kept = unsent && fakeUnsent.kept.get(unsent.key);
  if (kept && !kept.members) fakeUnsent.kept.set(kept.key, { ...kept, members: [...fakeUnsent.members] });
  return fakeEnvelope({ ...inner, room_id: roomId });
}

export const versionsShown = async () => new Map<string, never>();

export async function openMessage(m: ChatMessage): Promise<ChatMessage> {
  const out = openNow(m);
  // A held open has already read the key store, as a slow decrypt would have.
  if (held) {
    heldOpens++;
    await held;
  }
  return out;
}

function openNow(m: ChatMessage): ChatMessage {
  if (m.encoding !== 'e2ee_room_v1' || !m.envelope || m.deleted_at) return m;
  if (unavailable) return { ...m, body: '', e2ee: { kind: 'failed', reason: UNAVAILABLE, gen: keyGen } };
  const env = JSON.parse(m.envelope) as { session_id: string; ciphertext: string };
  if (!keys.has(env.session_id)) return { ...m, body: '', e2ee: { kind: 'waiting', gen: keyGen } };
  const inner = JSON.parse(atob(env.ciphertext)) as RoomInner;
  if (inner.room_id !== m.room_id) return { ...m, body: '', e2ee: { kind: 'failed', reason: 'This message was encrypted for another room.' } };
  let original: OpenedEnvelope | undefined;
  if (needsOriginal(inner) && m.original) {
    const o = JSON.parse(m.original) as { session_id: string; ciphertext: string };
    const opened = keys.has(o.session_id) ? (JSON.parse(atob(o.ciphertext)) as RoomInner) : undefined;
    const refused = opened && expectOriginal(inner)(opened);
    original = !opened ? { state: 'waiting', sessionId: o.session_id } : refused ? { state: 'failed', reason: refused } : { state: 'decrypted', inner: opened };
  }
  const files = messageFiles(inner, original, m.attachments, keyGen);
  if (!files) return { ...m, body: '', e2ee: { kind: 'failed', reason: 'This message is damaged.' } };
  return { ...m, body: inner.body, reply_to_id: inner.reply_to_id, e2ee: { kind: 'decrypted' }, files: undefined, filesState: undefined, plainIds: undefined, provenance: undefined, ref: undefined, revision: inner.revision, revisionHash: inner.revision ? env.ciphertext : undefined, ...files };
}

// Survives an unmount, as the browser's store survives a reload. fakeUnsent.full refuses new ones, delay (ms) holds the
// list back, lists counts its reads, failReads fails the next ones, sealing holds a seal back,
// busy fails that many seals as a 429 from the key server does, session changes at a sign-out, members are the room's and
// noRecipient says why none of the others gets the key.
export const fakeUnsent = {
  kept: new Map<string, UnsentMessage>(), full: false, changed: [] as string[], delay: 0, lists: 0, failReads: 0,
  sealing: undefined as Promise<void> | undefined, members: ['u_alice'], busy: 0, session: 1, noRecipient: undefined as ConstructorParameters<typeof NoRecipient> | undefined,
};
const readable = () => {
  if (fakeUnsent.failReads > 0) {
    fakeUnsent.failReads--;
    throw new Error('The browser storage did not answer');
  }
};
export const saveUnsent = async (m: UnsentMessage) => {
  if (fakeUnsent.full) throw new Error('Too many unsent messages');
  fakeUnsent.kept.set(m.key, m);
};
export const recordMembers = async (m: UnsentMessage, members: string[]) => {
  const old = fakeUnsent.kept.get(m.key);
  if (old) fakeUnsent.kept.set(m.key, { ...old, members });
};
export const refuseUnsent = async (key: string, error: string) => {
  const m = fakeUnsent.kept.get(key);
  if (m) fakeUnsent.kept.set(key, { ...m, error });
};
export const dropUnsent = async (key: string) => {
  await new Promise((r) => setTimeout(r, 5)); // a write takes a moment
  fakeUnsent.kept.delete(key);
};
export const deviceSession = () => fakeUnsent.session;
export const readUnsent = async (key: string) => {
  readable();
  return fakeUnsent.kept.get(key);
};
export const listUnsent = async () => {
  fakeUnsent.lists++;
  if (fakeUnsent.delay) await new Promise((r) => setTimeout(r, fakeUnsent.delay));
  readable();
  return [...fakeUnsent.kept.values()].sort((a, b) => a.sent_at - b.sent_at);
};
export const changedMembers = async (_roomId: string) => fakeUnsent.changed;

let held: Promise<void> | undefined;
let heldOpens = 0;
/** How many opens have paused on holdFakeOpens since it was last called. */
export const heldOpenCount = () => heldOpens;

/** Holds opens after they read the key store (as a slow decrypt would) until release is called. */
export function holdFakeOpens(): () => void {
  let release = () => undefined as void;
  held = new Promise((r) => (release = r));
  heldOpens = 0;
  return () => {
    held = undefined;
    release();
  };
}

export function openMessages(list: ChatMessage[]): Promise<ChatMessage[]> {
  return Promise.all(list.map(openMessage));
}

// Identity (E3): page tests see a verified device with no identity changes unless they say so.
type FakeIdentity = { state: 'none'; quarantined: boolean; putBack?: true } | { state: 'unverified'; fingerprint: string; quarantined: boolean; putBack?: true; removed?: string } |
  { state: 'verified' | 'unchecked' | 'unlisted' | 'rollback' | 'fork'; fingerprint: string; restoring: boolean; backupFull: boolean };
let fakeIdentity: FakeIdentity = { state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false };
let fakeChanges: { user_id: string; fingerprint: string; previous: string }[] = [];
const identityListeners = new Set<() => void>();
export function setFakeIdentity(s: typeof fakeIdentity, changes: typeof fakeChanges = []): void {
  fakeIdentity = s;
  fakeChanges = changes;
  for (const fn of identityListeners) fn();
}
export class StaleStatus extends Error {}
export const identityStatus = async () => fakeIdentity;
export const identityChanges = async () => fakeChanges;
export const onIdentityChanged = (fn: () => void) => {
  identityListeners.add(fn);
  return () => identityListeners.delete(fn);
};
export async function acceptIdentity(userId: string, previous: string, fingerprint: string): Promise<void> {
  if (!fakeChanges.some((c) => c.user_id === userId && c.previous === previous && c.fingerprint === fingerprint)) throw new Error('This identity changed again.');
  fakeChanges = fakeChanges.filter((c) => c.user_id !== userId);
  for (const fn of identityListeners) fn();
}
export const prepareIdentity = async () => ({ recoveryKey: 'ABCD '.repeat(14).trim(), commit: async () => setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false }) });
export const restoreIdentity = async () => 0;
export const putBackIdentity = async () => setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
export const createKeyringIdentity = async (_secrets?: unknown) => setFakeIdentity({ state: 'verified', fingerprint: 'f'.repeat(64), restoring: false, backupFull: false });
export const restoreKeyringIdentity = async (_secrets?: unknown, _confirmed?: string) => 0;
export const checkRoomIdentities = () => undefined;
let fakePending = { pending: false, exhausted: false };
const pendingListeners = new Set<() => void>();
export const encryptionRetry = () => fakePending;
export const onBackupStateChanged = (fn: (full: boolean) => void) => {
  backupListeners.add(fn);
  return () => backupListeners.delete(fn);
};
const backupListeners = new Set<(full: boolean) => void>();
/** Says the backup started or stopped refusing sessions, as the engine does. */
export function setFakeBackupFull(full: boolean): void {
  for (const fn of backupListeners) fn(full);
}
export const onEncryptionPending = (fn: () => void) => {
  pendingListeners.add(fn);
  return () => pendingListeners.delete(fn);
};
export async function retryEncryptionNow(): Promise<void> {
  setFakePending(false);
}
/** Makes encryption work wait for a retry (exhausted: the automatic retries ran out). */
export function setFakePending(pending: boolean, exhausted = false): void {
  fakePending = { pending, exhausted };
  for (const fn of pendingListeners) fn();
}
export const offerVerification = async () => ({ text: 'x'.repeat(108), expiresInMs: 180_000, poll: async (): Promise<{ code: string; device: string } | undefined> => undefined, approve: async () => undefined, cancel: async () => undefined });
export const ownDeviceVerified = async (_deviceId: string, _signal?: AbortSignal) => true;
export const joinVerification = async () => ({ code: '123456', finish: async () => 0, cancel: async () => undefined });

// Bots (E4): one owned bot whose uploads and signed list a test sets; vouching edits the list.
type FakeBotDevice = { device_id: string; curve25519: string; ed25519: string };
export const fakeBots = {
  bots: [] as { user_id: string; username: string; display_name: string }[],
  uploaded: [] as (FakeBotDevice & { code: string })[],
  vouched: [] as FakeBotDevice[],
  epoch: 0,
};
export const ownBots = async () => fakeBots.bots;
export const botDevices = async () => ({ uploaded: fakeBots.uploaded, vouched: fakeBots.vouched, epoch: fakeBots.epoch });
export const vouchForBot = async (_bot: string, expected: number, { add, remove }: { add?: FakeBotDevice; remove?: string }) => {
  if (expected !== fakeBots.epoch) throw new Error('The bot device list changed; reload it');
  const keep = fakeBots.vouched.filter((d) => d.device_id !== remove && d.device_id !== add?.device_id);
  fakeBots.vouched = add ? [...keep, { device_id: add.device_id, curve25519: add.curve25519, ed25519: add.ed25519 }] : keep;
  fakeBots.epoch++;
};

/** A device that seals nothing: page tests never exchange call keys. */
export const callCrypto = async () => ({ deviceId: 'DEVICE0001', seal: async () => undefined, open: async (): Promise<never> => { throw new Error('no call keys in page tests'); } });
