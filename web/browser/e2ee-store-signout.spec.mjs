import { test, expect } from '@playwright/test';
import { ensureEncryption } from './identity.mjs';

// Sign-out deletes this browser's encryption store (device keys, room sessions and their wrapping
// key) even while another tab holds it open, and says so when it cannot. Signs in on its own (it
// signs out), once per test.

const stores = (page) => page.evaluate(async () => (await indexedDB.databases()).map((d) => d.name).filter((n) => n?.startsWith('kymessages-crypto-')));

async function signInAndOpenChat(page, context) {
  await page.goto('/');
  // Every project shares the server's sign-in limit (20 a minute per client): wait it out.
  let login = await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } });
  for (let i = 0; i < 3 && login.status() === 429; i++) {
    const wait = 1000 * (Number(login.headers()['retry-after']) || 20);
    test.info().setTimeout(test.info().timeout + wait); // the wait is not the test's fault
    await page.waitForTimeout(wait);
    login = await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } });
  }
  expect(login.ok()).toBe(true);
  await page.goto('/');
  await expect(page.getByRole('region', { name: 'Conversation' })).toBeVisible();
  // The device starts with the chat; its store exists once the device is set up.
  // Its name comes from this one look: Firefox can leave a store it is just creating out of the next.
  let names;
  await expect.poll(async () => (names = await stores(page))).toHaveLength(1);
  return names[0];
}

async function signOut(page) {
  const button = page.getByRole('button', { name: 'Sign out' }).filter({ visible: true });
  if (!(await button.count())) {
    const openList = page.getByRole('button', { name: 'Open room list' }).filter({ visible: true });
    if (await openList.count()) await openList.first().click();
  }
  await button.first().click();
  await expect(page.locator('#login-username')).toBeVisible();
}

test('a started device asks the browser to keep the storage that holds its keys', async ({ page, context }) => {
  // Counts the requests; the browser still answers them itself.
  await page.addInitScript(() => {
    const storage = navigator.storage;
    const persist = storage.persist.bind(storage);
    window.persistAsked = 0;
    storage.persist = () => {
      window.persistAsked += 1;
      return persist();
    };
  });
  await signInAndOpenChat(page, context);
  // Asked once the device's store is open, unless the browser already keeps this site's storage.
  await expect.poll(() => page.evaluate(async () => window.persistAsked > 0 || (await navigator.storage.persisted()))).toBe(true);
  await signOut(page);
});

test('sign-out deletes the encryption store while another tab holds it open', async ({ page, context }) => {
  await signInAndOpenChat(page, context);
  // Tab B hears neither the WebSocket nor the other tab: only the store's own versionchange
  // handler can let the delete through.
  const other = await context.newPage();
  await other.routeWebSocket(/\/api\/v1\/ws/, () => {});
  await other.addInitScript(() => {
    delete window.BroadcastChannel;
    const open = IDBFactory.prototype.open;
    IDBFactory.prototype.open = function (name, ...rest) {
      const request = open.call(this, name, ...rest);
      if (String(name).startsWith('kymessages-crypto-')) request.addEventListener('success', () => { window.storeOpen = true; });
      return request;
    };
  });
  await other.goto('/');
  await expect(other.getByRole('region', { name: 'Conversation' })).toBeVisible();
  // Its device starts after the chat shows; opened after the sign-out, it would make a new store.
  await other.waitForFunction(() => window.storeOpen);

  await signOut(page);
  await expect(page.getByText('could not delete')).toHaveCount(0);
  await expect.poll(() => stores(page)).toEqual([]);
  await other.close();
});

test('a tab that finishes loading after a sign-out makes no new store and shows the sign-in', async ({ page, context }) => {
  await signInAndOpenChat(page, context);
  // Tab B hears neither the WebSocket nor the other tab, and its chat data arrives after the sign-out.
  const other = await context.newPage();
  await other.routeWebSocket(/\/api\/v1\/ws/, () => {});
  await other.addInitScript(() => { delete window.BroadcastChannel; });
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  const asked = new Promise((resolve) => {
    void other.route('**/api/v1/bootstrap', async (route) => {
      const response = await route.fetch();
      resolve();
      await held;
      await route.fulfill({ response });
    });
  });
  await other.goto('/');
  await asked;

  await signOut(page);
  await expect.poll(() => stores(page)).toEqual([]);
  release();
  await expect(other.locator('#login-username')).toBeVisible();
  expect(await stores(page)).toEqual([]);
  await other.close();
});

test('sign-out reports a store it cannot delete, which goes once the holder lets go', async ({ page, context }) => {
  const name = await signInAndOpenChat(page, context);
  // A connection that never closes on versionchange, as an old tab's would. It is held in this
  // same foreground page, so no browser drops it or throttles the sign-out's timers.
  await page.evaluate((n) => new Promise((resolve) => {
    const r = indexedDB.open(n);
    r.onsuccess = () => { window.held = r.result; resolve(); };
  }), name);

  await signOut(page);
  await expect(page.getByText('could not delete all of its local message data')).toBeVisible({ timeout: 10_000 });
  expect(await stores(page)).toHaveLength(1);
  await page.evaluate(() => window.held.close());
  await expect.poll(() => stores(page)).toEqual([]);
});

// Opens Chat again in the same browser, after `between`, and returns the page once it shows the sign-in.
async function reopen(page, context, between) {
  await page.close();
  await between();
  const again = await context.newPage();
  await again.goto('/');
  await expect(again.locator('#login-username')).toBeVisible();
  return again;
}

test('a session that something ended takes the stores with it when Chat opens again', async ({ page, context, playwright, baseURL }) => {
  await signInAndOpenChat(page, context);
  const storageState = await context.storageState();
  const again = await reopen(page, context, async () => {
    const elsewhere = await playwright.request.newContext({ baseURL, storageState });
    const csrf = storageState.cookies.find((c) => c.name === 'ky_csrf').value;
    expect((await elsewhere.post('/api/auth/logout', { headers: { 'X-CSRF-Token': csrf }, data: {} })).ok()).toBe(true);
    await elsewhere.dispose();
  });
  await expect.poll(() => stores(again)).toEqual([]);
});

test('the stores stay for the next sign-in when nobody knows how the session ended', async ({ page, context }) => {
  const name = await signInAndOpenChat(page, context);
  const again = await reopen(page, context, () => context.clearCookies());
  await again.waitForTimeout(1000);
  expect(await stores(again)).toEqual([name]);
  expect(await signInAndOpenChat(again, context)).toBe(name);
  await signOut(again);
  await expect.poll(() => stores(again)).toEqual([]);
});

test('keys that could not be saved to the key backup are asked about, and go there at the next sign-out', async ({ page, context }, testInfo) => {
  test.skip(!['light-1280', 'firefox-light-1280', 'dark-390'].includes(testInfo.project.name), 'one project per browser, and a phone width');
  testInfo.setTimeout(120_000); // may wait out a limiter window
  let down = false;
  const saved = [];
  await context.route('**/api/v1/keys/backup', async (route) => {
    if (route.request().method() !== 'PUT') return route.fallback();
    if (down) return route.fulfill({ status: 503, contentType: 'application/json', body: '{"error":"down"}' });
    const response = await route.fetch();
    saved.push(response.status());
    return route.fulfill({ response });
  });
  const name = await signInAndOpenChat(page, context);
  await ensureEncryption(page);
  const csrf = (await context.cookies()).find((c) => c.name === 'ky_csrf').value;
  const room = `backup-${testInfo.project.name}`;
  expect((await page.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name: room, topic: '', is_private: false, member_ids: [] } })).ok()).toBe(true);
  await page.goto('/');
  await expect(page.getByRole('region', { name: 'Conversation' })).toBeVisible();
  const openList = page.getByRole('button', { name: 'Open room list' }).filter({ visible: true });
  if (await openList.count()) await openList.first().click();
  await page.locator('.chat-room-btn', { hasText: room }).filter({ visible: true }).first().click();
  const composer = page.getByLabel('Message input');
  await expect(composer).toHaveAttribute('placeholder', `Message #${room}`);

  down = true;
  await composer.fill('its key is only here');
  await composer.press('Enter');
  const chat = page.getByRole('region', { name: 'Conversation' });
  await expect(chat.getByText('its key is only here')).toHaveCount(1);
  await expect(chat.getByText('Sending…')).toHaveCount(0);

  if (await openList.count()) await openList.first().click();
  const button = page.getByRole('button', { name: 'Sign out' }).filter({ visible: true }).first();
  await button.click();
  const question = page.getByRole('dialog', { name: 'Some messages may become unreadable' });
  await expect(question).toBeVisible({ timeout: 10_000 });
  await expect(question.getByRole('button', { name: 'Stay signed in' })).toBeFocused();
  await page.screenshot({ path: testInfo.outputPath('sign-out-question.png') });
  await question.getByRole('button', { name: 'Stay signed in' }).click();
  await expect(question).toHaveCount(0);
  expect(await stores(page)).toEqual([name]);

  down = false;
  saved.length = 0;
  await signOut(page);
  expect(saved).toContain(200);
  await expect.poll(() => stores(page)).toEqual([]);
});
