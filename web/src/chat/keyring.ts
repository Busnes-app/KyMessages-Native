// Hosted sign-in's end-to-end key: the KyIdentity keyring subkey (`#kh=`) is the secret that wraps
// Chat's master and backup seeds, so one Emergency Kit restores Chat (spec 2026-12-07 §3.2,
// owner option b). Nothing here is shown to the user. The protocol, the cache and the HKDF
// derivation are @busnes/ky-ui's keyring module; this file wires it to Messages' own X-Wing WASM,
// IndexedDB and sign-in. Never log or store a key, a fragment or a binding.
import {
  assertAuthorizeUrl, beginHandoff, captureFragment, clearCachedKek, consumeHandoff, deriveSecret, errorForStatus, KeyringError,
  loadCachedKek, openKeyringStore, restoreReturnHash, stashReturnTo, wipeSeed,
  type HandoffBinding, type KeyringErrorCode, type KeyringStore, type RawFragment, type XWingAdapter,
} from '../ky-ui/keyring';
import { secureFetch } from '../api';
import { loadPQC } from '../pqc/index';
import { names } from '../brand';
import type { KeyringWrapSecrets } from '../crypto/identity';

const APP = 'messages';
const PENDING_KEY = 'ky-keyring-pending';
/** The removal (IdentityStatus removed) a sign-in under way was started for, with its keyring_pk. */
const CONFIRMS_KEY = 'ky-keyring-confirms';
const START_PATH = '/api/sso/kyidentity/login';

/** What /api/settings says about this install's KyIdentity (hosted only). */
export interface KeyringSettings { issuer: string; client_id: string; redirect_uri: string }
/** The signed-in account: the KyIdentity subject and org the subkey is bound to. */
export interface KeyringAccount { orgId: string; userId: string }

export type KeyringLock = KeyringErrorCode | 'no_key' | 'unavailable';

/** KyIdentity or this server could not be reached: a retry, never a passphrase or a plaintext write. */
export class KeyringUnavailable extends Error {
  constructor() {
    super(`${names.account} is unavailable`);
  }
}
export type KeyringStatus =
  | { kind: 'off' }
  | { kind: 'loading' }
  | { kind: 'skipped' }
  | { kind: 'ready' }
  | { kind: 'locked'; code: KeyringLock };

let status: KeyringStatus = { kind: 'off' };
const listeners = new Set<() => void>();
const set = (s: KeyringStatus) => {
  status = s;
  for (const fn of listeners) fn();
};
export const keyringStatus = (): KeyringStatus => status;
export function onKeyringStatus(fn: () => void): () => void {
  listeners.add(fn);
  return () => listeners.delete(fn);
}

let store: KeyringStore | undefined;
const keyringStore = (): KeyringStore => (store ??= openKeyringStore(APP));

const toB64 = (bytes: Uint8Array): string => btoa(String.fromCharCode(...bytes)).replace(/=+$/, '');

// The shared pqwasm command (ky-primitives cmd/pqwasm) runs inside Messages' own WASM, so the
// handoff costs no second download: xwingGenerate() and xwingOpen(seed, info, aad, packet).
// A failed call returns {error} rather than throwing.
type Shared = { xwingGenerate(): { seed: Uint8Array; publicKey: Uint8Array; error?: string }; xwingOpen(seed: Uint8Array, info: Uint8Array, aad: Uint8Array, packet: Uint8Array): Uint8Array & { error?: string } };
async function shared(): Promise<Shared> {
  // Sign-in starts before anything else has loaded the module, so load it here (idempotent).
  await loadPQC();
  const s: unknown = Reflect.get(globalThis, 'pqwasm');
  if (typeof s !== 'object' || s === null || !('xwingGenerate' in s) || !('xwingOpen' in s)) throw new KeyringUnavailable();
  return s as Shared;
}
export const adapter: XWingAdapter = {
  async generate() {
    const k = (await shared()).xwingGenerate();
    if (k.error) throw new KeyringUnavailable();
    return k;
  },
  async open(seed, info, aad, packet) {
    // Copies, so each is this realm's Uint8Array, which is all the WASM bridge accepts.
    const out = (await shared()).xwingOpen(new Uint8Array(seed), new Uint8Array(info), new Uint8Array(aad), new Uint8Array(packet));
    if (out.error) throw new Error('open failed');
    return out;
  },
};

// The fragment is captured and stripped before the app mounts (call from the entry module).
let fragment: RawFragment | null = null;
export function captureHandoffFragment(): void {
  fragment = captureFragment();
}

/** Starts a hosted sign-in that carries a fresh keyring_pk, by POST only, and navigates to KyIdentity.
 * confirms: the removal the user asked to lift with it (confirmedRemoval). */
export async function startKeyringSignIn(returnTo: string, settings: KeyringSettings, retry: boolean, confirms?: string): Promise<void> {
  const path = stashReturnTo(returnTo);
  const keyringPk = await beginHandoff({ adapter, store: keyringStore() });
  sessionStorage.setItem(PENDING_KEY, keyringPk);
  if (confirms) sessionStorage.setItem(CONFIRMS_KEY, JSON.stringify([keyringPk, confirms]));
  else sessionStorage.removeItem(CONFIRMS_KEY);
  let res: Response;
  try {
    res = await fetch(START_PATH, {
      method: 'POST', credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ keyring_pk: keyringPk, return_to: path, retry }),
    });
  } catch {
    throw new KeyringUnavailable();
  }
  if (!res.ok) throw errorForStatus(res.status) ?? new KeyringUnavailable();
  const body: unknown = await res.json().catch(() => null);
  const url = typeof body === 'object' && body !== null ? (body as { authorization_url?: unknown }).authorization_url : undefined;
  if (typeof url !== 'string') throw new KeyringError('invalid_authorize_url');
  // The server may be compromised: go only to the configured issuer, with our own key.
  location.assign(assertAuthorizeUrl(url, { issuerOrigin: settings.issuer, keyringPk }));
}

const wait = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

async function claimBinding(): Promise<HandoffBinding | null> {
  for (let attempt = 0; ; attempt++) {
    const res = await secureFetch('/api/auth/sso/keyring-binding', { method: 'POST', credentials: 'same-origin' });
    if (res.ok) return (await res.json()) as HandoffBinding;
    const err = errorForStatus(res.status);
    if (!err) throw new KeyringUnavailable();
    if (err.code !== 'rate_limited') return null; // 404: replayed or over 60 s
    if (attempt === 2) throw err;
    const after = Number(res.headers.get('Retry-After'));
    await wait(Math.min(Number.isFinite(after) && after > 0 ? after : 1, 10) * 1000 + Math.random() * 500);
  }
}

let configured: KeyringSettings | undefined;
const scopeOf = (s: KeyringSettings, a: KeyringAccount) => [s.issuer, a.orgId, a.userId, s.client_id];
let account: KeyringAccount | undefined;
let loaded: { kek: CryptoKey; keyVersion: number } | undefined;
let confirmed: string | undefined;
/** The removal of this browser from the device list that the user signed in for just now, in this
 * page: never from the cached key, a reload, another tab or a sign-in nobody asked for. */
export const confirmedRemoval = (): string | undefined => confirmed;

/**
 * Called once the account is known. A sign-in that just came back from KyIdentity claims its
 * binding and opens the fragment; otherwise the cached key opens. `declined` is the server's own
 * word (the session's `keyring` field) that this sign-in owes no key: administrators and staff.
 */
export async function initKeyring(settings: KeyringSettings, who: KeyringAccount, sessionKeyring: string | undefined): Promise<void> {
  account = who;
  configured = settings;
  loaded = undefined;
  confirmed = undefined;
  set({ kind: 'loading' });
  const pendingPk = sessionStorage.getItem(PENDING_KEY);
  const confirms = JSON.parse(sessionStorage.getItem(CONFIRMS_KEY) ?? 'null') as [string, string] | null;
  sessionStorage.removeItem(CONFIRMS_KEY);
  const frag = fragment;
  fragment = null;
  try {
    if (pendingPk || frag) {
      sessionStorage.removeItem(PENDING_KEY);
      let binding: HandoffBinding | null = null;
      try {
        binding = await claimBinding();
        const record = await consumeHandoff({
          fragment: frag, binding,
          expected: { issuer: settings.issuer, clientId: settings.client_id, redirectUri: settings.redirect_uri },
          adapter, store: keyringStore(),
        });
        loaded = { kek: record.kek, keyVersion: record.key_version };
        if (confirms && confirms[0] === binding?.keyring_pk) confirmed = confirms[1];
        clearRestartAllowance(); // a fresh sign-in earns one more restart
        restoreReturnHash();
        return set({ kind: 'ready' });
      } catch (err) {
        if (!binding && pendingPk) await wipeSeed(keyringStore(), pendingPk);
        if (!(err instanceof KeyringError)) throw err;
        restoreReturnHash();
        // A sign-in the server says owes no key (administrator, staff) carries on without E2EE surfaces.
        if (sessionKeyring === 'declined' && err.code === 'continued_without_key') return set({ kind: 'skipped' });
        return set({ kind: 'locked', code: err.code });
      }
    }
    if (sessionKeyring === 'declined') return set({ kind: 'skipped' });
    const cached = await loadCachedKek(keyringStore(), scopeOf(settings, who));
    if (cached) {
      loaded = { kek: cached.kek, keyVersion: cached.key_version };
      return set({ kind: 'ready' });
    }
    set({ kind: 'locked', code: 'no_key' });
  } catch (err) {
    set({ kind: 'locked', code: err instanceof KeyringError ? err.code : 'unavailable' });
  }
}

/** The session is over: this tab forgets the key and any sign-in it had begun. */
export function closeKeyring(): void {
  loaded = undefined;
  account = undefined;
  confirmed = undefined;
  sessionStorage.removeItem(PENDING_KEY);
  sessionStorage.removeItem(CONFIRMS_KEY);
  set({ kind: 'off' });
}

/** The key cached in this browser goes. Every tab shares it: only under the lock of localData.ts. */
export async function forgetKey(): Promise<void> {
  try {
    await clearCachedKek(keyringStore());
  } catch {
    // Best effort: the key is non-extractable and scoped to this account, and the next sign-in replaces it.
  }
}

/** The two secrets that wrap the master and backup seeds, derived from the cached key. */
export async function wrapSecrets(): Promise<KeyringWrapSecrets> {
  if (!loaded || !account) throw new KeyringError('seed_missing');
  const ctx = { app: APP, orgId: account.orgId, userId: account.userId, keyVersion: loaded.keyVersion };
  const [master, backup] = await Promise.all([
    deriveSecret(loaded.kek, { ...ctx, purpose: 'master' }),
    deriveSecret(loaded.kek, { ...ctx, purpose: 'backup' }),
  ]);
  return { master: toB64(master), backup: toB64(backup) };
}

/** A session the server says owes no key (administrator, staff) runs without E2EE surfaces. */
export const encryptionOff = (): boolean => status.kind === 'skipped';
/** Whether Chat's identity wraps come from the keyring (a hosted sign-in) rather than a recovery key. */
export const keyringActive = (): boolean => status.kind === 'ready';

const RESTARTED_KEY = 'ky-keyring-restarted';
/** Whether a failed first write may restart sign-in: once per browser tab session, then a retry screen. */
export function takeRestart(): boolean {
  if (sessionStorage.getItem(RESTARTED_KEY)) return false;
  sessionStorage.setItem(RESTARTED_KEY, '1');
  return true;
}

/** Restarts sign-in with a fresh keyring_pk, back to the page the user is on. confirms: only from the
 * user's own press of the button, the removal shown to them. */
export function restartKeyringSignIn(confirms?: string): Promise<void> {
  if (!configured) return Promise.reject(new KeyringUnavailable());
  return startKeyringSignIn(location.pathname + location.search + location.hash, configured, true, confirms);
}

const clearRestartAllowance = (): void => sessionStorage.removeItem(RESTARTED_KEY);
