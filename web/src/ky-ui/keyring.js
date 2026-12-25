// Browser side of the KyIdentity suite-keyring handoff (`#kh=`), shared by every hosted app.
// Dependency-free. X-Wing runs in the app's own WASM through an injected adapter:
//   { generate(): {seed, publicKey}, open(seed, info, aad, packet): bytes }.
// Never log or persist key material, `#kh=` fragments or bindings; the only raw secret
// stored is the ephemeral seed, for at most ten minutes, and it is deleted after one use.

const utf8 = new TextEncoder();
const XWING_PK_BYTES = 1216;
const PACKET_BYTES = 1169;
const MAX_KEY_VERSION = 2147483647;
const UUID_V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
export const SEED_TTL_MS = 10 * 60_000;
export const RETURN_HASH_KEY = 'ky-keyring-return-hash';

export class KeyringError extends Error {
  constructor(code, message = code) {
    super(message);
    this.name = 'KeyringError';
    this.code = code;
  }
}
const fail = code => { throw new KeyringError(code); };

export function encodeBytes(bytes) {
  return btoa(String.fromCharCode(...bytes)).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');
}

// Canonical unpadded base64url of exactly `length` bytes, else null.
function decodeBytes(text, length) {
  if (typeof text !== 'string' || !/^[A-Za-z0-9_-]+$/.test(text) || text.length !== Math.ceil(length * 8 / 6)) return null;
  try {
    const bytes = Uint8Array.from(atob(text.replaceAll('-', '+').replaceAll('_', '/')), c => c.charCodeAt(0));
    return bytes.length === length && encodeBytes(bytes) === text ? bytes : null;
  } catch {
    return null;
  }
}

// ---- Flow start ----------------------------------------------------------------------

// A same-origin relative path. `#kh=` follows a fragment-free redirect, so anything that can
// leave the origin (absolute, `//host`, `/\host`) is refused.
export function safeReturnTo(value) {
  if (typeof value !== 'string' || !value.startsWith('/') || value.startsWith('//') || [...value].some(c => c === '\\' || c.charCodeAt(0) < 32 || c.charCodeAt(0) === 127)) {
    fail('invalid_return_to');
  }
  const base = 'https://ky-keyring.invalid';
  if (new URL(value, base).origin !== base) fail('invalid_return_to');
  return value;
}

// Validates `returnTo`, moves its `#hash` into sessionStorage and returns it without the hash.
export function stashReturnTo(value, storage = globalThis.sessionStorage) {
  const hashAt = typeof value === 'string' ? value.indexOf('#') : -1;
  const path = safeReturnTo(hashAt < 0 ? value : value.slice(0, hashAt));
  if (hashAt >= 0 && value.length > hashAt + 1) storage.setItem(RETURN_HASH_KEY, value.slice(hashAt));
  else storage.removeItem(RETURN_HASH_KEY);
  return path;
}

// Puts the stashed hash back on the current URL after a successful landing. One use.
export function restoreReturnHash({ storage = globalThis.sessionStorage, location = globalThis.location, history = globalThis.history } = {}) {
  const hash = storage.getItem(RETURN_HASH_KEY);
  storage.removeItem(RETURN_HASH_KEY);
  if (!hash || !hash.startsWith('#') || /^#(?:kh|kh_pk|kh_kv|kh_rv)=/.test(hash)) return false;
  history.replaceState(history.state, '', location.pathname + location.search + hash);
  return true;
}

// Creates the X-Wing pair, keeps the seed (10-minute TTL) and returns the `keyring_pk` to POST.
export async function beginHandoff({ adapter, store, now = Date.now }) {
  const { seed, publicKey } = await adapter.generate();
  try {
    await store.purgeSeeds(now());
    const keyringPk = encodeBytes(publicKey);
    if (publicKey.length !== XWING_PK_BYTES || keyringPk.length !== 1622) fail('downgrade_refused');
    await store.putSeed({ keyring_pk: keyringPk, seed: new Uint8Array(seed), expiresAt: now() + SEED_TTL_MS });
    return keyringPk;
  } catch (err) {
    throw err instanceof KeyringError ? err : new KeyringError('storage_unavailable');
  } finally {
    seed.fill(0);
  }
}

// Check the authorize URL the app server returned before navigating to it.
export function assertAuthorizeUrl(url, { issuerOrigin, keyringPk }) {
  let target;
  try {
    target = new URL(url);
  } catch {
    return fail('invalid_authorize_url');
  }
  const pks = target.searchParams.getAll('keyring_pk');
  if (target.origin !== new URL(issuerOrigin).origin || pks.length !== 1 || pks[0] !== keyringPk) fail('invalid_authorize_url');
  return target.toString();
}

// ---- Landing -------------------------------------------------------------------------

// Reads and strips `location.hash`. Call before the router mounts. Returns the raw fields
// (strings, unchecked) or null when there is no `kh`.
export function captureFragment({ location = globalThis.location, history = globalThis.history } = {}) {
  const hash = location.hash;
  if (!/^#(?:.*&)?kh=/.test(hash)) return null;
  history.replaceState(history.state, '', location.pathname + location.search);
  const params = new URLSearchParams(hash.slice(1));
  const one = name => (params.getAll(name).length === 1 ? params.get(name) : null);
  return { kh: one('kh'), kh_pk: one('kh_pk'), kh_kv: one('kh_kv'), kh_rv: one('kh_rv') };
}

function hasLoneSurrogate(s) {
  for (let i = 0; i < s.length; i += 1) {
    const c = s.charCodeAt(i);
    if (c >= 0xD800 && c <= 0xDBFF) {
      if (i + 1 >= s.length) return true;
      const next = s.charCodeAt(i + 1);
      if (next < 0xDC00 || next > 0xDFFF) return true;
      i += 1;
    } else if (c >= 0xDC00 && c <= 0xDFFF) {
      return true;
    }
  }
  return false;
}

// The server-verified coordinates and the sealed subkey; the info and AAD the sender used.
export function handoffTranscript(binding, { kh_kv: keyVersion, kh_rv: keyringVersion }) {
  const parts = ['ky-keyring/1', 'handoff-xwing/2', binding.issuer, binding.org_id, binding.user_id,
    keyringVersion, binding.client_id, keyVersion, binding.code, binding.redirect_uri, binding.keyring_pk, binding.nonce];
  if (parts.some(p => typeof p === 'string' && hasLoneSurrogate(p))) fail('decrypt_failed');
  const aad = utf8.encode(JSON.stringify(parts));
  const label = utf8.encode('kyidentity/keyring-handoff/2\0');
  const info = new Uint8Array(label.length + aad.length);
  info.set(label);
  info.set(aad, label.length);
  return { info, aad };
}

const BINDING_FIELDS = ['issuer', 'org_id', 'user_id', 'client_id', 'redirect_uri', 'code', 'keyring_pk'];

// Opens the handoff as a non-extractable CryptoKey. Apps that require a fresh sign-in on lock
// must set `persistKek: false` and not use the cache for unlock. Memory-only mode clears any
// older cached key without writing the new key; the seed is still consumed in either mode.
// `expected` is the app's own `{issuer, clientId, redirectUri}`, never read from the URL.
export async function consumeHandoff({ fragment, binding, expected, adapter, store, persistKek = true, now = Date.now }) {
  if (!binding) fail('binding_expired'); // the caller wipes its seed: wipeSeed(store, keyringPk)
  let seed = null;
  try {
    if (BINDING_FIELDS.some(f => typeof binding[f] !== 'string' || !binding[f]) || typeof binding.nonce !== 'string'
      || binding.issuer !== expected.issuer || binding.client_id !== expected.clientId || binding.redirect_uri !== expected.redirectUri) fail('decrypt_failed');
    const row = await store.getSeed(binding.keyring_pk);
    if (!row || row.expiresAt <= now()) fail('seed_missing');
    seed = row.seed;
    if (!fragment?.kh) fail('continued_without_key');
    if (fragment.kh_pk !== 'xwing:1') fail('downgrade_refused');
    const packet = decodeBytes(fragment.kh, PACKET_BYTES);
    if (!packet || packet[0] !== 0x01) fail('downgrade_refused');
    const keyVersion = /^[0-9]{1,10}$/.test(fragment.kh_kv) ? Number(fragment.kh_kv) : 0;
    if (keyVersion < 1 || keyVersion > MAX_KEY_VERSION || !UUID_V4.test(fragment.kh_rv ?? '')) fail('decrypt_failed');
    const { info, aad } = handoffTranscript(binding, { kh_kv: keyVersion, kh_rv: fragment.kh_rv });
    let subkey;
    try {
      subkey = await adapter.open(seed, info, aad, packet);
    } catch {
      return fail('decrypt_failed');
    }
    try {
      if (!(subkey instanceof Uint8Array) || subkey.length !== 32) fail('decrypt_failed');
      const kek = await crypto.subtle.importKey('raw', subkey, 'HKDF', false, ['deriveKey', 'deriveBits']);
      const record = { scope: [binding.issuer, binding.org_id, binding.user_id, binding.client_id], keyring_version: fragment.kh_rv, key_version: keyVersion, kek, cachedAt: now() };
      try {
        if (persistKek) await store.putKek(record);
        else if (await store.getKek() !== undefined) await store.deleteKek();
      } catch {
        fail('storage_unavailable');
      }
      return record;
    } finally {
      subkey?.fill?.(0);
    }
  } finally {
    seed?.fill(0);
    if (binding) await wipeSeed(store, binding.keyring_pk);
  }
}

// Drops the seed after a failure outside consumeHandoff (e.g. the binding call returned 404).
export const wipeSeed = (store, keyringPk) => store.deleteSeed(keyringPk).catch(() => {});

// Maps a binding/claim HTTP status to a KeyringError (null for success).
export function errorForStatus(status) {
  if (status === 404) return new KeyringError('binding_expired');
  if (status === 429) return new KeyringError('rate_limited');
  return null;
}

// ---- Cache ---------------------------------------------------------------------------

const sameScope = (a, b) => Array.isArray(a) && a.length === b.length && a.every((v, i) => v === b[i]);

// The cached key for exactly this [issuer, org_id, user_id, client_id], else null. A cache for
// another scope is deleted: the account or install changed under this browser.
export async function loadCachedKek(store, scope) {
  const record = await store.getKek();
  if (!record) return null;
  if (!sameScope(record.scope, scope) || !(record.kek instanceof CryptoKey) || record.kek.extractable) {
    await store.deleteKek();
    return null;
  }
  return record;
}

export const clearCachedKek = store => store.deleteKek();

// IndexedDB `ky-<app>-keyring`: store `seed` keyed by keyring_pk, store `kek` with one record.
export function openKeyringStore(app, idb = globalThis.indexedDB) {
  if (!/^[a-z][a-z0-9-]{0,31}$/.test(app)) throw new TypeError('Invalid app name.');
  let opened;
  // One connection for the page. A failed opening or a closed connection is forgotten, so the next call opens again.
  const db = () => {
    if (opened) return opened;
    const opening = new Promise((resolve, reject) => {
      if (!idb) return reject(new KeyringError('storage_unavailable'));
      const req = idb.open(`ky-${app}-keyring`, 1);
      req.onupgradeneeded = () => { req.result.createObjectStore('seed', { keyPath: 'keyring_pk' }); req.result.createObjectStore('kek'); };
      req.onsuccess = () => {
        req.result.onclose = () => forget(opening); // the browser closed it, for example because the site's data was cleared
        resolve(req.result);
      };
      req.onerror = () => reject(new KeyringError('storage_unavailable'));
    });
    opening.catch(() => forget(opening));
    return opened = opening;
  };
  const forget = opening => { if (opened === opening) opened = undefined; };
  // Resolves with the result of the request `op` returns, once its transaction is complete.
  const run = (name, mode, op) => {
    const opening = db();
    return opening.then(d => new Promise((resolve, reject) => {
      let tx;
      try {
        tx = d.transaction(name, mode);
      } catch (err) { // closed, but without a close event so far
        forget(opening);
        throw err;
      }
      const req = op(tx.objectStore(name));
      tx.oncomplete = () => resolve(req?.result);
      tx.onerror = tx.onabort = () => reject(new KeyringError('storage_unavailable'));
    })).catch(err => { throw err instanceof KeyringError ? err : new KeyringError('storage_unavailable'); });
  };
  return {
    putSeed: row => run('seed', 'readwrite', s => s.put(row)),
    getSeed: pk => run('seed', 'readonly', s => s.get(pk)),
    deleteSeed: pk => run('seed', 'readwrite', s => s.delete(pk)),
    // Seeds of abandoned sign-ins, past their TTL.
    purgeSeeds: now => run('seed', 'readwrite', s => {
      s.openCursor().onsuccess = e => {
        const cursor = e.target.result;
        if (!cursor) return;
        if (cursor.value.expiresAt <= now) cursor.delete();
        cursor.continue();
      };
    }),
    putKek: record => run('kek', 'readwrite', s => s.put(record, 'current')),
    getKek: () => run('kek', 'readonly', s => s.get('current')),
    deleteKek: () => run('kek', 'readwrite', s => s.delete('current')),
  };
}

// ---- keyring/1 envelopes -------------------------------------------------------------

// Chat's recovery-wrap secrets use the same HKDF info as envelope keys (spec 3.2), so these purposes
// are for deriveSecret only: an envelope under one would be readable by whoever holds the secret.
const SECRET_PURPOSES = ['master', 'backup'];

function wrapInfo({ app, orgId, userId, purpose, keyVersion }, secret = false) {
  if (SECRET_PURPOSES.includes(purpose) !== secret) throw new TypeError('Invalid keyring wrap purpose.');
  const parts = [`${app}/keyring-wrap/v1`, orgId, userId, purpose, String(keyVersion)];
  if (parts.some(p => typeof p !== 'string' || !p || p.includes('\0') || hasLoneSurrogate(p)) || !Number.isInteger(keyVersion) || keyVersion < 1 || keyVersion > MAX_KEY_VERSION) {
    throw new TypeError('Invalid keyring wrap context.');
  }
  return utf8.encode(parts.join('\0'));
}

const hkdf = info => ({ name: 'HKDF', hash: 'SHA-256', salt: new Uint8Array(32), info });

// 32 bytes bound to one app, org, user, purpose and key version (Chat's recovery-wrap secret).
export async function deriveSecret(kek, ctx) {
  return new Uint8Array(await crypto.subtle.deriveBits(hkdf(wrapInfo(ctx, true)), kek, 256));
}

// `0x01 || key_version[4, BE] || nonce[12] || ciphertext || tag[16]`, the info as AAD.
export async function sealEnvelope(kek, ctx, plaintext) {
  const info = wrapInfo(ctx);
  const key = await crypto.subtle.deriveKey(hkdf(info), kek, { name: 'AES-GCM', length: 256 }, false, ['encrypt']);
  const nonce = crypto.getRandomValues(new Uint8Array(12));
  const body = new Uint8Array(await crypto.subtle.encrypt({ name: 'AES-GCM', iv: nonce, additionalData: info }, key, plaintext));
  const out = new Uint8Array(17 + body.length);
  out[0] = 1;
  new DataView(out.buffer).setUint32(1, ctx.keyVersion);
  out.set(nonce, 5);
  out.set(body, 17);
  return out;
}

export async function openEnvelope(kek, ctx, envelope) {
  const info = wrapInfo(ctx);
  if (!(envelope instanceof Uint8Array) || envelope.length < 17 + 16 || envelope[0] !== 1
    || new DataView(envelope.buffer, envelope.byteOffset).getUint32(1) !== ctx.keyVersion) fail('decrypt_failed');
  const key = await crypto.subtle.deriveKey(hkdf(info), kek, { name: 'AES-GCM', length: 256 }, false, ['decrypt']);
  try {
    return new Uint8Array(await crypto.subtle.decrypt({ name: 'AES-GCM', iv: envelope.slice(5, 17), additionalData: info }, key, envelope.slice(17)));
  } catch {
    return fail('decrypt_failed');
  }
}
