import { test, expect } from '@playwright/test';

// Sign-out deletes this browser's encryption store (device keys, room sessions and their wrapping
// key) even while another tab holds it open, and says so when it cannot. Signs in on its own (it
// signs out), once per test.

const stores = (page) => page.evaluate(async () => (await indexedDB.databases()).map((d) => d.name).filter((n) => n?.startsWith('kymessages-crypto-')));

async function signInAndOpenChat(page, context) {
  await page.goto('/');
  // Every project shares the server's sign-in limit (20 a minute per client): wait it out.
  let login = await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } });
  for (let i = 0; i < 3 && login.status() === 429; i++) {
    await page.waitForTimeout(1000 * (Number(login.headers()['retry-after']) || 20));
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
