import 'fake-indexeddb/auto';
import { readFileSync } from 'node:fs';
import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest';
import { handoffTranscript, type HandoffBinding } from '../ky-ui/keyring';
import type { KeyringSettings } from './keyring';

// Hosted sign-in runs before anything has loaded the post-quantum module: a signed-out page, the
// page a KyIdentity redirect lands on, and a reload with a cached key all start cold. Each test
// imports fresh copies of the modules and the real loadPQC() (pqc.wasm served from disk).
const settings: KeyringSettings = { issuer: 'https://id.example.test', client_id: 'chat-client', redirect_uri: 'https://chat.example.test/api/sso/kyidentity/callback' };
const who = { orgId: '00000000-0000-4000-8000-0000000000aa', userId: 'ky-user-1' };
const RV = '0b4e1d6a-5f3c-4a52-9c4e-2f1f8e4d7a10';
const subkey = Uint8Array.from({ length: 32 }, (_, i) => i);
const wasm = readFileSync('src/pqc/pqc.wasm');
const b64url = (b: Uint8Array) => btoa(String.fromCharCode(...b)).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '');

type Seal = (pk: Uint8Array, info: Uint8Array, aad: Uint8Array, msg: Uint8Array) => Uint8Array;
let respond: (url: string, init?: RequestInit) => Response;
const assign = vi.fn();
let wasmFetches: number;

beforeEach(() => {
  wasmFetches = 0;
  assign.mockClear();
  respond = () => new Response('{}', { status: 404 });
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url.endsWith('/pqc.wasm')) {
      wasmFetches++;
      return new Response(wasm, { headers: { 'Content-Type': 'application/wasm' } });
    }
    return respond(url, init);
  }));
  vi.stubGlobal('location', { ...window.location, assign, pathname: '/', search: '', hash: '', toString: () => 'http://localhost/' });
  sessionStorage.clear();
});
afterEach(() => vi.unstubAllGlobals());

// A page load: new module instances and no WASM program running, as in a fresh tab.
async function coldPage() {
  vi.resetModules();
  Reflect.deleteProperty(globalThis, 'pqwasm');
  Reflect.deleteProperty(globalThis, 'kyPQCReady');
  const pqc = await import('../pqc/index');
  const keyring = await import('./keyring');
  expect(pqc.pqcRunning()).toBe(false);
  return keyring;
}

function startResponder(): () => string {
  let pk = '';
  respond = (_url, init) => {
    pk = (JSON.parse(String(init?.body)) as { keyring_pk: string }).keyring_pk;
    return new Response(JSON.stringify({ authorization_url: `${settings.issuer}/oauth/authorize?keyring_pk=${pk}` }), { status: 200 });
  };
  return () => pk;
}

describe('hosted keyring sign-in from a cold module', () => {
  it('starts sign-in on a signed-out page', async () => {
    const { startKeyringSignIn } = await coldPage();
    const pk = startResponder();
    await startKeyringSignIn('/', settings, false);
    expect(wasmFetches).toBe(1);
    expect(assign).toHaveBeenCalledWith(`${settings.issuer}/oauth/authorize?keyring_pk=${pk()}`);
  });

  it('opens the handoff on the landing page and then restarts from the cached key on a reload', async () => {
    // The sign-in page (module warmed here, so only the later pages exercise a cold load), keeping
    // the seal function its WASM gave us.
    const first = await coldPage();
    await (await import('../pqc/index')).loadPQC();
    const pk = startResponder();
    await first.startKeyringSignIn('/', settings, false);
    const keyringPk = pk();
    const binding: HandoffBinding = {
      issuer: settings.issuer, org_id: who.orgId, user_id: who.userId, client_id: settings.client_id, redirect_uri: settings.redirect_uri,
      code: 'spent-code', nonce: 'public-nonce', keyring_pk: keyringPk,
    };
    const { info, aad } = handoffTranscript(binding, { kh_kv: 1, kh_rv: RV });
    const pkBytes = Uint8Array.from(atob(keyringPk.replaceAll('-', '+').replaceAll('_', '/') + '='.repeat((4 - (keyringPk.length % 4)) % 4)), (c) => c.charCodeAt(0));
    const seal = (Reflect.get(globalThis, 'pqwasm') as { xwingSeal: Seal }).xwingSeal;
    const packet = seal(new Uint8Array(pkBytes), new Uint8Array(info), new Uint8Array(aad), new Uint8Array(subkey));

    // The redirect lands on a new page: cold again, with the fragment.
    const landing = await coldPage();
    vi.stubGlobal('location', { ...window.location, assign, pathname: '/', search: '', hash: `#kh=${b64url(packet)}&kh_pk=xwing%3A1&kh_kv=1&kh_rv=${RV}`, toString: () => 'http://localhost/' });
    landing.captureHandoffFragment();
    respond = (url) => (url.endsWith('/keyring-binding') ? new Response(JSON.stringify(binding), { status: 200 }) : new Response('{}', { status: 404 }));
    await landing.initKeyring(settings, who, 'expected');
    expect(landing.keyringStatus()).toEqual({ kind: 'ready' });

    // A reload: cold, the key opens from the cache, and a restart still starts sign-in.
    const reload = await coldPage();
    await reload.initKeyring(settings, who, 'expected');
    expect(reload.keyringStatus()).toEqual({ kind: 'ready' });
    assign.mockClear();
    const again = startResponder();
    await reload.startKeyringSignIn('/', settings, true);
    expect(assign).toHaveBeenCalledWith(`${settings.issuer}/oauth/authorize?keyring_pk=${again()}`);
  });
});
