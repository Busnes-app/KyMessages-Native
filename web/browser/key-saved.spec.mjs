import { createServer, request } from 'node:http';
import { connect } from 'node:net';
import { test, expect } from '@playwright/test';
import { newIdentity } from './identity.mjs';

// A person may close the page as soon as they read a message: its key is in their key backup by then,
// so their next browser reads it too.

async function login(page) {
  await page.goto('/');
  const send = () => page.request.post('/api/auth/login', { data: { username: 'resetter', password: 'ResetterUpdated456!' } });
  let r = await send();
  for (let i = 0; i < 3 && r.status() === 429; i++) {
    const wait = 1000 * (Number(r.headers()['retry-after']) || 20);
    test.info().setTimeout(test.info().timeout + wait); // the wait is not the test's fault
    await page.waitForTimeout(wait);
    r = await send();
  }
  expect(r.ok()).toBe(true);
  await page.goto('/');
}

const conversation = (page) => page.getByRole('region', { name: 'Conversation' });

async function openRoom(page, name) {
  await expect(conversation(page)).toBeVisible();
  await page.getByRole('complementary', { name: 'Workspace and conversations' }).locator('.chat-room-btn', { hasText: name }).first().click();
}

async function verify(page, key) {
  const banner = page.getByRole('status').filter({ hasText: 'Verify this device' });
  await banner.getByRole('button').click();
  await page.getByRole('radio', { name: /recovery key/ }).check();
  await page.getByLabel('Recovery key', { exact: true }).fill(key);
  await page.getByRole('button', { name: 'Verify', exact: true }).click();
  // The open dialog hides the banner from the accessibility tree: wait for it to close first.
  await expect(page.getByRole('dialog')).toHaveCount(0, { timeout: 15_000 });
  await expect(banner).toHaveCount(0);
}

/** A slow way to the server for uploads to the key backup: one whose page gave it up meanwhile never arrives.
 * A forward proxy and no page.route, which would end the request with its page. onUpload
 * hears of each, onEnd once it arrived or was dropped. It reaches the server at baseURL only. */
async function slowWay(baseURL, onUpload, onEnd) {
  const { hostname, port, host } = new URL(baseURL);
  const proxy = createServer((req, res) => {
    const to = new URL(req.url, baseURL);
    if (to.host !== host) return void res.writeHead(502).end(); // what the browser itself asks for
    const pass = () => {
      const up = request({ hostname, port, path: to.pathname + to.search, method: req.method, headers: req.headers }, (r) => { res.writeHead(r.statusCode, r.rawHeaders); r.pipe(res); });
      up.on('error', () => res.destroy());
      return up;
    };
    if (req.method !== 'PUT' || !req.url.endsWith('/api/v1/keys/backup')) return void req.pipe(pass());
    const body = [];
    req.on('data', (d) => body.push(d)).on('end', () => {
      onUpload();
      setTimeout(() => {
        if (res.destroyed) return onEnd();
        res.on('close', onEnd);
        pass().end(Buffer.concat(body));
      }, 700);
    });
  });
  // The live socket.
  proxy.on('connect', (req, client, head) => {
    client.on('error', () => client.destroy());
    if (req.url !== host) return void client.end('HTTP/1.1 502 Bad Gateway\r\n\r\n');
    const up = connect(Number(port), hostname, () => { client.write('HTTP/1.1 200 OK\r\n\r\n'); up.write(head); up.pipe(client).pipe(up); });
    up.on('error', () => client.destroy());
    client.on('close', () => up.destroy());
  });
  await new Promise((r) => proxy.listen(0, '127.0.0.1', r));
  return { server: `http://127.0.0.1:${proxy.address().port}`, close: () => { proxy.closeAllConnections(); proxy.close(); } };
}

for (const [when, closeOn] of [['just before the page closed', 'shown'], ['while its key was on the way to the key backup', 'upload']]) {
  test(`a message that arrived ${when} opens in the next browser`, async ({ browser, baseURL }, testInfo) => {
    test.skip(!['light-1280', 'firefox-light-1280'].includes(testInfo.project.name), 'Once in each browser engine.');
    test.setTimeout(90_000);
    let uploading = () => {};
    let ended = () => {};
    const proxy = await slowWay(baseURL, () => uploading(), () => ended());
    const reader = await browser.newContext({ baseURL, proxy: { server: proxy.server } });
    const page = await reader.newPage();
    const sender = await (await browser.newContext({ baseURL })).newPage();
    const next = await (await browser.newContext({ baseURL })).newPage();
    try {
      await login(page);
      const headers = { 'X-CSRF-Token': (await reader.cookies()).find((c) => c.name === 'ky_csrf').value };
      const name = `key-saved-${closeOn}-${testInfo.project.name}`;
      expect((await page.request.post('/api/v1/rooms', { headers, data: { kind: 'channel', name, member_ids: [] } })).ok()).toBe(true);
      await page.reload();
      await openRoom(page, name);
      const recoveryKey = await newIdentity(page);
      await login(sender);
      await openRoom(sender, name);
      await verify(sender, recoveryKey);
      // Only the reader can save this key: the sender's own upload never gets through.
      await sender.route('**/api/v1/keys/backup', (route) => (route.request().method() === 'PUT' ? route.fulfill({ status: 503, json: { error: 'busy' } }) : route.continue()));
      const upload = new Promise((r) => { uploading = r; });
      const over = new Promise((r) => { ended = r; });
      const text = `read and closed ${name}`;
      await sender.getByLabel('Message input').fill(text);
      await sender.getByLabel('Message input').press('Enter');
      if (closeOn === 'upload') await upload;
      else await conversation(page).getByText(text, { exact: true }).waitFor({ timeout: 15_000 });
      await page.close(); // its browser stays open, as when a person closes one tab
      await over; // so that the next browser does not read the backup too early

      await login(next);
      await openRoom(next, name);
      await verify(next, recoveryKey);
      await expect(conversation(next).getByText(text, { exact: true })).toBeVisible({ timeout: 15_000 });
    } finally {
      for (const p of [reader, sender.context(), next.context()]) await p.close();
      proxy.close();
    }
  });
}
