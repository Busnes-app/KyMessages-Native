import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { handoffTranscript, openKeyringStore, type HandoffBinding } from '../ky-ui/keyring';
import { loadPQCFrom } from '../pqc/index';
import { closeKeyring, confirmedRemoval, forgetKey, takeRestart, initKeyring, keyringActive, keyringStatus, startKeyringSignIn, wrapSecrets, encryptionOff, captureHandoffFragment, type KeyringSettings } from './keyring';

// The real artifact: Messages' own WASM (with the shared pqwasm), a real X-Wing seal made the way
// KyIdentity makes it, ky-ui's keyring module and IndexedDB. Only the network is faked.
const settings: KeyringSettings = { issuer: 'https://id.example.test', client_id: 'chat-client', redirect_uri: 'https://chat.example.test/api/sso/kyidentity/callback' };
const who = { orgId: '00000000-0000-4000-8000-0000000000aa', userId: 'ky-user-1' };
const KEYRING_VERSION = '0b4e1d6a-5f3c-4a52-9c4e-2f1f8e4d7a10';
const subkey = Uint8Array.from({ length: 32 }, (_, i) => i);

interface Shared { xwingSeal(pk: Uint8Array, info: Uint8Array, aad: Uint8Array, msg: Uint8Array): Uint8Array & { error?: string } }
const pqwasm = () => Reflect.get(globalThis, 'pqwasm') as Shared;
const b64url = (b: Uint8Array) => btoa(String.fromCharCode(...b)).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');

beforeAll(async () => {
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});

let requests: { url: string; init?: RequestInit }[];
let respond: (url: string, init?: RequestInit) => Response | Promise<Response>;
const assign = vi.fn();

beforeEach(async () => {
  requests = [];
  respond = () => new Response('{}', { status: 404 });
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    requests.push({ url, init });
    return respond(url, init);
  }));
  vi.stubGlobal('location', { ...window.location, assign, pathname: '/', search: '', hash: '' });
  sessionStorage.clear();
  localStorage.clear();
  closeKeyring();
  await forgetKey();
});
afterEach(() => vi.unstubAllGlobals());

/** What the browser did at sign-in start: the seed it kept, and the keyring_pk it sent. */
async function startFlow(confirms?: string): Promise<{ keyringPk: string; authorizeUrl: string }> {
  let authorizeUrl = '';
  respond = (_url, init) => {
    const pk = (JSON.parse(String(init?.body)) as { keyring_pk: string }).keyring_pk;
    authorizeUrl = `${settings.issuer}/oauth/authorize?client_id=chat-client&keyring_pk=${pk}`;
    return new Response(JSON.stringify({ authorization_url: authorizeUrl }), { status: 200 });
  };
  await startKeyringSignIn('/console#room=1', settings, false, confirms);
  const keyringPk = new URL(authorizeUrl).searchParams.get('keyring_pk')!;
  return { keyringPk, authorizeUrl };
}

function binding(keyringPk: string, over: Partial<HandoffBinding> = {}): HandoffBinding {
  return {
    issuer: settings.issuer, org_id: who.orgId, user_id: who.userId, client_id: settings.client_id, redirect_uri: settings.redirect_uri,
    code: 'spent-code', nonce: 'public-nonce', keyring_pk: keyringPk, ...over,
  };
}

/** The fragment KyIdentity would redirect with: the subkey sealed to keyringPk over the transcript of `sealed`. */
function fragmentFor(keyringPk: string, sealedFor: HandoffBinding, over: { kh_pk?: string; kh_kv?: string } = {}): string {
  const { info, aad } = handoffTranscript(sealedFor, { kh_kv: 1, kh_rv: KEYRING_VERSION });
  const pk = Uint8Array.from(atob(keyringPk.replaceAll('-', '+').replaceAll('_', '/') + '='.repeat((4 - (keyringPk.length % 4)) % 4)), (c) => c.charCodeAt(0));
  const packet = pqwasm().xwingSeal(new Uint8Array(pk), new Uint8Array(info), new Uint8Array(aad), new Uint8Array(subkey));
  expect(packet.error).toBeUndefined();
  return `#kh=${b64url(packet)}&kh_pk=${over.kh_pk ?? 'xwing%3A1'}&kh_kv=${over.kh_kv ?? '1'}&kh_rv=${KEYRING_VERSION}`;
}

function land(hash: string): void {
  const replaceState = vi.spyOn(window.history, 'replaceState');
  vi.stubGlobal('location', { ...window.location, assign, pathname: '/console', search: '', hash });
  captureHandoffFragment();
  // The fragment is gone from the URL before anything else runs.
  expect(replaceState).toHaveBeenCalledWith(null, '', '/console');
}

const claims = (b: HandoffBinding | null) => {
  respond = (url) => (url.endsWith('/keyring-binding') && b ? new Response(JSON.stringify(b), { status: 200 }) : new Response('{}', { status: 404 }));
};

describe('first-write restart', () => {
  it('restarts sign-in once, then stops, until a fresh sign-in lands', async () => {
    expect([takeRestart(), takeRestart(), takeRestart()]).toEqual([true, false, false]);
    const { keyringPk } = await startFlow();
    const b = binding(keyringPk);
    land(fragmentFor(keyringPk, b));
    claims(b);
    await initKeyring(settings, who, 'expected');
    expect(takeRestart()).toBe(true);
  });
});

describe('a sign-in started to verify this browser again', () => {
  const signIn = async (keyringPk: string) => {
    const b = binding(keyringPk);
    land(fragmentFor(keyringPk, b));
    claims(b);
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'ready' });
  };

  it('confirms the removal it was started for, in the page it came back to only', async () => {
    await signIn((await startFlow('removal-1')).keyringPk);
    expect(confirmedRemoval()).toBe('removal-1');
    await initKeyring(settings, who, 'expected'); // a reload, or another tab: the cached key
    expect(keyringStatus()).toEqual({ kind: 'ready' });
    expect(confirmedRemoval()).toBeUndefined();
  });

  it('confirms nothing with any other sign-in', async () => {
    await signIn((await startFlow()).keyringPk);
    expect(confirmedRemoval()).toBeUndefined();
    // Started for it and given up; a later one was not.
    await startFlow('removal-1');
    await signIn((await startFlow()).keyringPk);
    expect(confirmedRemoval()).toBeUndefined();
    // Come back from without the key.
    const { keyringPk } = await startFlow('removal-1');
    claims(binding(keyringPk));
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus().kind).toBe('locked');
    expect(confirmedRemoval()).toBeUndefined();
  });

  it('confirms nothing with the key of another sign-in', async () => {
    const { keyringPk } = await startFlow();
    sessionStorage.setItem('ky-keyring-confirms', JSON.stringify([`${keyringPk}x`, 'removal-1']));
    await signIn(keyringPk);
    expect(confirmedRemoval()).toBeUndefined();
  });

  it('confirms nothing after a sign-out', async () => {
    await signIn((await startFlow('removal-1')).keyringPk);
    closeKeyring();
    expect(confirmedRemoval()).toBeUndefined();
  });
});

describe('keyring sign-in start (§7 item 9)', () => {
  it('POSTs the key and navigates only to the configured issuer with that exact key', async () => {
    const { keyringPk, authorizeUrl } = await startFlow();
    expect(requests).toHaveLength(1);
    expect(requests[0].init?.method).toBe('POST');
    expect(requests[0].url).toBe('/api/sso/kyidentity/login');
    expect(requests[0].url).not.toContain(keyringPk);
    expect(JSON.parse(String(requests[0].init?.body))).toMatchObject({ keyring_pk: keyringPk, return_to: '/console' });
    expect(assign).toHaveBeenCalledWith(authorizeUrl);
    // The deep link's hash waits in sessionStorage; it is not sent anywhere.
    expect(sessionStorage.getItem('ky-keyring-return-hash')).toBe('#room=1');
    expect(requests[0].init?.body).not.toContain('room=1');
  });

  it('aborts on an authorize URL of another origin or carrying another keyring_pk', async () => {
    for (const make of [
      (pk: string) => `https://evil.example.test/oauth/authorize?keyring_pk=${pk}`,
      () => `${settings.issuer}/oauth/authorize?keyring_pk=${'A'.repeat(1622)}`,
      () => `${settings.issuer}/oauth/authorize`,
    ]) {
      assign.mockClear();
      respond = (_url, init) => new Response(JSON.stringify({ authorization_url: make((JSON.parse(String(init?.body)) as { keyring_pk: string }).keyring_pk) }), { status: 200 });
      await expect(startKeyringSignIn('/', settings, false)).rejects.toMatchObject({ code: 'invalid_authorize_url' });
      expect(assign).not.toHaveBeenCalled();
    }
  });

  it('refuses a return path that could leave the origin before any request', async () => {
    for (const bad of ['https://evil.example.test/', '//evil.example.test/', '/\\evil.example.test']) {
      await expect(startKeyringSignIn(bad, settings, false)).rejects.toMatchObject({ code: 'invalid_return_to' });
    }
    expect(requests).toHaveLength(0);
  });
});

describe('landing (§7 items 1, 2, 3, 6)', () => {
  it('opens the fragment into a non-extractable key, strips it, and leaves no key material or URL trace', async () => {
    const { keyringPk } = await startFlow();
    const b = binding(keyringPk);
    land(fragmentFor(keyringPk, b));
    claims(b);
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'ready' });
    expect(keyringActive()).toBe(true);
    // The sealed return hash comes back to the URL once.
    // Nothing sent to the server carries the subkey, the fragment or the seed.
    const text = JSON.stringify(requests.map((r) => [r.url, r.init?.body, [...new Headers(r.init?.headers)]]));
    for (const enc of [btoa(String.fromCharCode(...subkey)), b64url(subkey), [...subkey].map((x) => x.toString(16).padStart(2, '0')).join('')]) {
      expect(text).not.toContain(enc);
    }
    expect(text).not.toContain('kh=');
    expect(requests.filter((r) => r.url.endsWith('/keyring-binding'))).toHaveLength(1);
    // The cached key is non-extractable and nothing raw sits in web storage.
    const cached = await openKeyringStore('messages').getKek();
    expect(cached?.kek.extractable).toBe(false);
    expect(cached?.scope).toEqual([settings.issuer, who.orgId, who.userId, settings.client_id]);
    const storage = JSON.stringify({ ...localStorage, ...sessionStorage });
    for (const enc of [btoa(String.fromCharCode(...subkey)), b64url(subkey)]) expect(storage).not.toContain(enc);
    // The seed was deleted after its one use.
    expect(await openKeyringStore('messages').getSeed(keyringPk)).toBeUndefined();
  });

  it('derives the master and backup wrap secrets as the spec says, distinct per purpose', async () => {
    const { keyringPk } = await startFlow();
    const b = binding(keyringPk, { org_id: 'org-1', user_id: 'user-1' });
    land(fragmentFor(keyringPk, b));
    claims(b);
    await initKeyring(settings, { orgId: 'org-1', userId: 'user-1' }, 'expected');
    // Frozen against an independent HKDF-SHA-256 (Python: zero salt, info messages/keyring-wrap/v1, org, user, purpose, key_version, NUL-joined).
    expect(await wrapSecrets()).toEqual({
      master: 'cvUDDqZipBOsakyYl7dIq1kQ8FptKvnApYr+HeMaveo',
      backup: '4HtzLpj6Ll+clpS0TQs+f2krKgCIsPYHa4qttslkgcQ',
    });
  });

  it('reloads from the cached key with no call to the server', async () => {
    const { keyringPk } = await startFlow();
    const b = binding(keyringPk);
    land(fragmentFor(keyringPk, b));
    claims(b);
    await initKeyring(settings, who, 'expected');
    const before = await wrapSecrets();
    requests.length = 0;
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'ready' });
    expect(requests).toHaveLength(0);
    expect(await wrapSecrets()).toEqual(before);
    // Another account's cache is never used, and is dropped.
    await initKeyring(settings, { ...who, userId: 'someone-else' }, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'locked', code: 'no_key' });
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'locked', code: 'no_key' });
  });

  it.each([
    ['a tampered code', (b: HandoffBinding) => ({ ...b, code: 'other-code' }), 'decrypt_failed'],
    ['a tampered nonce', (b: HandoffBinding) => ({ ...b, nonce: 'other' }), 'decrypt_failed'],
    ['another org', (b: HandoffBinding) => ({ ...b, org_id: '00000000-0000-4000-8000-0000000000bb' }), 'decrypt_failed'],
    ['another user', (b: HandoffBinding) => ({ ...b, user_id: 'someone-else' }), 'decrypt_failed'],
    ['another client', (b: HandoffBinding) => ({ ...b, client_id: 'drive-client' }), 'decrypt_failed'],
    ['another redirect', (b: HandoffBinding) => ({ ...b, redirect_uri: 'https://evil.example.test/cb' }), 'decrypt_failed'],
  ])('refuses %s: no unlock, seed wiped, no cache', async (_name, tamper, code) => {
    const { keyringPk } = await startFlow();
    const sealedFor = binding(keyringPk);
    land(fragmentFor(keyringPk, sealedFor));
    claims(tamper(sealedFor));
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'locked', code });
    expect(keyringActive()).toBe(false);
    expect(await openKeyringStore('messages').getKek()).toBeUndefined();
    expect(await openKeyringStore('messages').getSeed(keyringPk)).toBeUndefined();
    await expect(wrapSecrets()).rejects.toBeTruthy();
  });

  it('refuses a handoff sealed for another client or redirect even when the server agrees with it', async () => {
    // A server that lies consistently: the binding and the seal both name another app. Only the
    // app's own expectation (from /api/settings, never the URL or the binding) catches it.
    for (const other of [{ client_id: 'drive-client' }, { redirect_uri: 'https://evil.example.test/cb' }, { issuer: 'https://evil.example.test' }]) {
      const { keyringPk } = await startFlow();
      const lie = binding(keyringPk, other);
      land(fragmentFor(keyringPk, lie));
      claims(lie);
      await initKeyring(settings, who, 'expected');
      expect(keyringStatus()).toEqual({ kind: 'locked', code: 'decrypt_failed' });
      expect(await openKeyringStore('messages').getKek()).toBeUndefined();
    }
  });

  it('refuses a downgrade marker, a bad key version and a replayed or expired binding', async () => {
    for (const [over, code] of [[{ kh_pk: 'p256%3A1' }, 'downgrade_refused'], [{ kh_kv: '0' }, 'decrypt_failed']] as const) {
      const { keyringPk } = await startFlow();
      const b = binding(keyringPk);
      land(fragmentFor(keyringPk, b, over));
      claims(b);
      await initKeyring(settings, who, 'expected');
      expect(keyringStatus()).toEqual({ kind: 'locked', code });
    }
    const { keyringPk } = await startFlow();
    land(fragmentFor(keyringPk, binding(keyringPk)));
    claims(null); // the 60 s passed, or it was claimed already
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'locked', code: 'binding_expired' });
    expect(await openKeyringStore('messages').getSeed(keyringPk)).toBeUndefined();
  });

  it('stays locked, with no key and no plaintext path, after "Continue without encryption key"', async () => {
    const { keyringPk } = await startFlow();
    claims(binding(keyringPk));
    await initKeyring(settings, who, 'expected'); // binding claimed, no #kh=
    expect(keyringStatus()).toEqual({ kind: 'locked', code: 'continued_without_key' });
    expect(encryptionOff()).toBe(false);
    expect(keyringActive()).toBe(false);
  });

  it('lets an administrator or staff session (declined by the server) carry on without E2EE surfaces', async () => {
    const { keyringPk } = await startFlow();
    claims({ ...binding(keyringPk), handoff_expected: false } as HandoffBinding);
    await initKeyring(settings, who, 'declined');
    expect(keyringStatus()).toEqual({ kind: 'skipped' });
    expect(encryptionOff()).toBe(true);
    await initKeyring(settings, who, 'declined'); // a reload
    expect(keyringStatus()).toEqual({ kind: 'skipped' });
  });

  it('fails closed when the server or KyIdentity cannot be reached, and asks to wait on 429', async () => {
    const { keyringPk } = await startFlow();
    land(fragmentFor(keyringPk, binding(keyringPk)));
    respond = () => { throw new TypeError('network'); };
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'locked', code: 'unavailable' });
    expect(keyringActive()).toBe(false);

    const second = await startFlow();
    land(fragmentFor(second.keyringPk, binding(second.keyringPk)));
    respond = () => new Response('{}', { status: 429, headers: { 'Retry-After': '0.01' } });
    requests.length = 0;
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'locked', code: 'rate_limited' });
    expect(requests.filter((r) => r.url.endsWith('/keyring-binding'))).toHaveLength(3);
  });

  it('sign-out or a revoked session wipes the cached key and the in-memory secrets', async () => {
    const { keyringPk } = await startFlow();
    const b = binding(keyringPk);
    land(fragmentFor(keyringPk, b));
    claims(b);
    await initKeyring(settings, who, 'expected');
    expect(await openKeyringStore('messages').getKek()).toBeDefined();
    closeKeyring();
    await forgetKey();
    expect(await openKeyringStore('messages').getKek()).toBeUndefined();
    expect(keyringStatus()).toEqual({ kind: 'off' });
    await expect(wrapSecrets()).rejects.toBeTruthy();
    await initKeyring(settings, who, 'expected');
    expect(keyringStatus()).toEqual({ kind: 'locked', code: 'no_key' });
  });
});
