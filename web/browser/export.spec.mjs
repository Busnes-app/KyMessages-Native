import { spawnSync } from 'node:child_process';
import { readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { test, expect } from '@playwright/test';

// A member writes in one browser; a browser that never held anything signs in for an export only
// and reads it all with the account key. The server, its data and the crypto are real. This server
// has no hosted sign-in, so the test adds what one brings to two answers: the account key's
// coordinates, and `export_only` for the second browser. The key itself is put where a sign-in
// leaves it.
const PROJECTS = ['light-1280', 'dark-390', 'firefox-light-1280'];
const keyring = { issuer: 'https://id.example.test', client_id: 'chat', redirect_uri: 'https://chat.example.test/callback' };
const org = '00000000-0000-4000-8000-000000000001';

async function signIn(context, extra) {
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

test('a fresh browser exports messages and files with the account key, and only reads', async ({ browser, baseURL }, testInfo) => {
  test.skip(!PROJECTS.includes(testInfo.project.name), 'one project per browser and width');
  testInfo.setTimeout(150_000); // may wait out a sign-in limiter window
  const { colorScheme, viewport } = testInfo.project.use;
  const fresh = () => browser.newContext({ baseURL, colorScheme, viewport, acceptDownloads: true });

  const writing = await fresh();
  const writer = await signIn(writing, {});
  const csrf = (await writing.cookies()).find((c) => c.name === 'ky_csrf').value;
  const name = `export-${testInfo.project.name}`;
  const made = await writer.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name, topic: '', is_private: false, member_ids: [] } });
  expect(made.ok()).toBe(true);
  const { room } = await made.json();
  // The other projects' browsers of this account are listed already; this one has to be as well.
  const devices = async () => (await (await writer.request.get('/api/v1/keys/master')).json()).master?.device_list?.device_ids.length ?? 0;
  const others = await devices();
  await writer.goto(`/#room=${room.id}`);
  const input = writer.getByLabel('Message input');
  await expect(input).toHaveAttribute('placeholder', `Message #${room.name}`);
  const chat = writer.getByRole('region', { name: 'Conversation' });
  // The account's first browser is asked before it makes an encryption identity; the account key
  // sets up the next ones by itself. Until then a send is refused.
  if (others === 0) await writer.getByRole('button', { name: /^Yes, set up/ }).click();
  await expect.poll(devices, { timeout: 20_000 }).toBeGreaterThan(others);
  await input.fill('written <b>before</b> the export');
  await input.press('Enter');
  await expect(chat.getByText('written <b>before</b> the export')).toBeVisible();
  await writer.locator('input[type="file"]').first().setInputFiles({ name: 'notes für später.txt', mimeType: 'text/plain', buffer: Buffer.from('file content') });
  await expect(writer.getByRole('list', { name: 'Pending attachments' }).getByText('notes für später.txt')).toBeVisible();
  await input.fill('with a file');
  const send = writer.getByRole('button', { name: 'Send message' });
  await expect(send).toBeEnabled(); // once the upload is done
  await send.click();
  await expect(chat.getByText('with a file')).toBeVisible();
  await expect.poll(async () => (await (await writer.request.get(`/api/v1/rooms/${room.id}/messages`)).json()).messages.length).toBe(2);
  const { master } = await (await writer.request.get('/api/v1/keys/master')).json();
  await expect.poll(async () => (await (await writer.request.get(`/api/v1/keys/backup?version=${master.version}`)).json()).sessions.filter((s) => s.room_id === room.id).length, { timeout: 20_000 }).toBeGreaterThan(0);
  await writing.close();

  const reading = await fresh();
  const reader = await signIn(reading, { export_only: true });
  const asked = [];
  reader.on('request', (r) => { if (r.url().includes('/api/')) asked.push(`${r.method()} ${new URL(r.url()).pathname}`); });
  await reader.goto('/');
  await expect(reader.getByRole('heading', { name: 'Export your messages' })).toBeVisible();
  // Other projects' rooms of this account stay out of it.
  await reader.getByLabel('All rooms').uncheck();
  await reader.getByLabel(room.name, { exact: true }).check();
  expect(await reader.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth)).toBe(true);
  const saving = reader.waitForEvent('download');
  // The sign-in ends while the messages are read; the export waits for a new one and goes on.
  await reader.route('**/api/v1/rooms/*/messages*', (route) => route.fulfill({ status: 401, json: { error: 'Session expired', code: 'session_expired' } }), { times: 1 });
  await reader.getByRole('button', { name: 'Export', exact: true }).click();
  await expect(reader.getByRole('link', { name: 'Sign in again' })).toBeVisible();
  expect(await reader.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth)).toBe(true);
  await reader.screenshot({ path: testInfo.outputPath('waiting.png'), fullPage: true });
  await reader.getByRole('button', { name: 'Go on' }).click();
  const download = await saving;
  await expect(reader.getByText(/^The export is complete\. It goes up to /)).toBeVisible();
  await reader.screenshot({ path: testInfo.outputPath('export.png'), fullPage: true });
  expect(download.suggestedFilename()).toMatch(/-export-[\d-]+\.zip$/);

  expect(asked.filter((a) => !a.startsWith('GET '))).toEqual([]);
  expect(await reader.evaluate(async () => (await indexedDB.databases()).map((d) => d.name).filter((n) => n.startsWith('kymessages-')))).toEqual([]);
  const after = (await (await reader.request.get('/api/v1/keys/master')).json()).master;
  expect(after.device_list).toEqual(master.device_list);

  // Another program unpacks it, and the pages open from the disk.
  const zip = testInfo.outputPath('export.zip');
  await download.saveAs(zip);
  const dir = testInfo.outputPath('unpacked');
  const unzip = spawnSync('unzip', ['-q', zip, '-d', dir], { encoding: 'utf8' });
  expect(unzip.status, unzip.stderr).toBe(0);
  const room1 = join(dir, 'rooms', `1-${room.name}`);
  const { messages } = JSON.parse(await readFile(join(room1, 'messages.json'), 'utf8'));
  expect(messages.map((m) => m.text)).toEqual(['written <b>before</b> the export', 'with a file']);
  expect(messages[1].files).toHaveLength(1);
  expect(messages[1].files[0].name).toBe('notes für später.txt');
  expect(await readFile(join(dir, messages[1].files[0].path), 'utf8')).toBe('file content');
  const saved = await reading.newPage();
  await saved.goto(pathToFileURL(join(dir, 'index.html')).href);
  await saved.getByRole('link', { name: room.name }).click();
  await expect(saved.getByText('written <b>before</b> the export')).toBeVisible();
  await expect(saved.getByRole('link', { name: 'notes für später.txt' })).toBeVisible();
  await reading.close();
});
