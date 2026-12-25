// A hosted sign-in for a test server that has none: the test adds what one brings to two real answers
// (the account key's coordinates, and `extra` for the session) and puts the key where a sign-in leaves
// it. Everything else is the server's own. For the account `exporter`.
import { expect } from '@playwright/test';

const keyring = { issuer: 'https://id.example.test', client_id: 'chat', redirect_uri: 'https://chat.example.test/callback' };
const org = '00000000-0000-4000-8000-000000000001';

export async function signIn(context, extra) {
  const page = await context.newPage();
  await context.route('**/api/settings', async (route) => {
    const res = await route.fetch();
    return route.fulfill({ response: res, json: { ...(await res.json()), keyring } });
  });
  await context.route('**/api/auth/me', async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    return route.fulfill({ response: res, json: body.authenticated ? { ...body, ...extra, keyring: 'expected', user: { ...body.user, org_id: org, sso_subject: 'exporter' } } : body });
  });
  const data = { username: 'exporter', password: 'ExporterUpdated456!' };
  let login = await page.request.post('/api/auth/login', { data });
  for (let i = 0; i < 3 && login.status() === 429; i++) {
    await page.waitForTimeout(1000 * (Number(login.headers()['retry-after']) || 20));
    login = await page.request.post('/api/auth/login', { data });
  }
  expect(login.status(), await login.text()).toBe(200);
  await page.goto('/app-icon.png'); // this origin, without the app
  await page.evaluate(async (scope) => {
    const kek = await crypto.subtle.importKey('raw', new Uint8Array(32).fill(7), 'HKDF', false, ['deriveKey', 'deriveBits']);
    const open = indexedDB.open('ky-messages-keyring', 1);
    open.onupgradeneeded = () => { open.result.createObjectStore('seed', { keyPath: 'keyring_pk' }); open.result.createObjectStore('kek'); };
    await new Promise((resolve, reject) => { open.onsuccess = resolve; open.onerror = () => reject(open.error); });
    const tx = open.result.transaction('kek', 'readwrite');
    tx.objectStore('kek').put({ scope, keyring_version: 'browser-test', key_version: 1, kek, cachedAt: Date.now() }, 'current');
    await new Promise((resolve, reject) => { tx.oncomplete = resolve; tx.onerror = () => reject(tx.error); });
    open.result.close();
  }, [keyring.issuer, org, 'exporter', keyring.client_id]);
  return page;
}
