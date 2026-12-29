import { test, expect } from '@playwright/test';
import { ensureEncryption } from './identity.mjs';

// A message still "Sending…" when its page goes is sent by the next page, and arrives once. Real
// reloads, IndexedDB and Web Locks; only the network between the page and the server is held up.
// One Chromium and one Firefox project: nothing here depends on size or colour.
test.beforeEach(({}, testInfo) => {
  test.skip(!['light-1280', 'firefox-light-1280'].includes(testInfo.project.name), 'one project per browser');
});

test('a message still sending when its page goes arrives once', async ({ page, context }, testInfo) => {
  testInfo.setTimeout(120_000); // may wait out a sign-in limiter window
  await page.goto('/');
  let login = await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } });
  for (let i = 0; i < 3 && login.status() === 429; i++) {
    await page.waitForTimeout(1000 * (Number(login.headers()['retry-after']) || 20));
    login = await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } });
  }
  expect(login.status(), await login.text()).toBe(200);
  const csrf = (await context.cookies()).find((c) => c.name === 'ky_csrf').value;
  const name = `unsent-${testInfo.project.name}`;
  const made = await page.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name, topic: '', is_private: false, member_ids: [] } });
  expect(made.ok()).toBe(true);
  const { room } = await made.json();
  const stored = async () => (await (await page.request.get(`/api/v1/rooms/${room.id}/messages?limit=50`)).json()).messages.length;

  // hold: 'request' stops a send before the server, 'answer' after it; undefined lets it through.
  let hold;
  const sends = [];
  await context.route(`**/api/v1/rooms/${room.id}/messages`, async (route) => {
    if (route.request().method() !== 'POST') return route.fallback();
    sends.push(route.request().postDataJSON().idempotency_key);
    if (hold === 'request') return undefined;
    if (hold === 'answer') return void (await route.fetch());
    return route.continue();
  });

  const openRoom = async (tab) => {
    await tab.getByRole('complementary', { name: 'Workspace and conversations' }).locator('.chat-room-btn', { hasText: name }).first().click();
    await expect(tab.getByLabel('Message input')).toHaveAttribute('placeholder', `Message #${room.name}`);
  };
  const say = async (tab, text) => {
    await tab.getByLabel('Message input').fill(text);
    await tab.getByLabel('Message input').press('Enter');
  };
  const shows = async (tab, text) => {
    const chat = tab.getByRole('region', { name: 'Conversation' });
    await expect(chat.getByText(text)).toHaveCount(1);
    await expect(chat.getByText('Sending…')).toHaveCount(0);
  };

  await page.goto('/');
  await openRoom(page);
  await ensureEncryption(page);

  // Before the request reached the server.
  hold = 'request';
  await say(page, 'kept before the request');
  await expect.poll(() => sends.length).toBe(1);
  expect(await stored()).toBe(0);
  hold = undefined;
  await page.reload();
  await expect.poll(stored).toBe(1);
  await openRoom(page);
  await shows(page, 'kept before the request');

  // After the server stored it, before the answer.
  hold = 'answer';
  await say(page, 'kept before the answer');
  await expect.poll(stored).toBe(2);
  hold = undefined;
  await page.reload();
  await openRoom(page);
  await shows(page, 'kept before the answer');
  expect(await stored()).toBe(2);

  // Two tabs start at once: one of them sends it.
  hold = 'request';
  sends.length = 0;
  await say(page, 'kept for two tabs');
  await expect.poll(() => sends.length).toBe(1);
  hold = undefined;
  const other = await context.newPage();
  await Promise.all([page.reload(), other.goto('/')]);
  await expect.poll(stored).toBe(3);
  for (const tab of [page, other]) {
    await openRoom(tab);
    await shows(tab, 'kept for two tabs');
  }
  expect(sends).toEqual([sends[0], sends[0]]); // the held one, and one more
  await other.close();

  // The key server is busy for a moment: both messages go out by themselves, in order.
  let busy = 2;
  await context.route('**/api/v1/keys/query', (route) => (busy-- > 0
    ? route.fulfill({ status: 429, contentType: 'application/json', body: '{"error":"Too many chat actions; try again shortly"}' })
    : route.fallback()));
  sends.length = 0;
  await say(page, 'first while busy');
  await say(page, 'second while busy');
  await expect.poll(stored, { timeout: 15_000 }).toBe(5);
  await shows(page, 'first while busy');
  await shows(page, 'second while busy');
  expect(busy).toBeLessThan(0);
  expect(new Set(sends).size).toBe(2);
  expect(sends).toHaveLength(2);
  const at = async (text) => (await page.getByRole('region', { name: 'Conversation' }).getByText(text).boundingBox()).y;
  expect(await at('first while busy')).toBeLessThan(await at('second while busy'));
});

test('sign-out asks about a message that was not sent, and staying lets Retry send it', async ({ page, context }, testInfo) => {
  testInfo.setTimeout(120_000); // may wait out a sign-in limiter window
  await page.goto('/');
  let login = await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } });
  for (let i = 0; i < 3 && login.status() === 429; i++) {
    await page.waitForTimeout(1000 * (Number(login.headers()['retry-after']) || 20));
    login = await page.request.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } });
  }
  expect(login.status(), await login.text()).toBe(200);
  const csrf = (await context.cookies()).find((c) => c.name === 'ky_csrf').value;
  const name = `unsent-out-${testInfo.project.name}`;
  const made = await page.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name, topic: '', is_private: false, member_ids: [] } });
  expect(made.ok()).toBe(true);
  const { room } = await made.json();
  let down = true;
  await context.route(`**/api/v1/rooms/${room.id}/messages`, (route) => (
    down && route.request().method() === 'POST' ? route.abort() : route.fallback()));
  await page.goto('/');
  await page.getByRole('complementary', { name: 'Workspace and conversations' }).locator('.chat-room-btn', { hasText: name }).first().click();
  await expect(page.getByLabel('Message input')).toHaveAttribute('placeholder', `Message #${room.name}`);
  await ensureEncryption(page);
  await page.getByLabel('Message input').fill('not sent yet');
  await page.getByLabel('Message input').press('Enter');
  const chat = page.getByRole('region', { name: 'Conversation' });
  await expect(chat.getByText('Failed to send')).toBeVisible();

  const signOut = page.getByRole('button', { name: 'Sign out' }).filter({ visible: true }).first();
  await signOut.click();
  const question = page.getByRole('dialog', { name: 'A message has not been sent' });
  await expect(question).toBeVisible({ timeout: 10_000 });
  await page.screenshot({ path: testInfo.outputPath('unsent-question.png') });
  await question.getByRole('button', { name: 'Stay signed in' }).click();
  down = false;
  await chat.getByRole('button', { name: 'Retry' }).click();
  await expect(chat.getByText('Failed to send')).toHaveCount(0);
  await expect(chat.getByText('Sending…')).toHaveCount(0);
  await expect(chat.getByText('not sent yet')).toHaveCount(1);
  expect((await (await page.request.get(`/api/v1/rooms/${room.id}/messages?limit=50`)).json()).messages).toHaveLength(1);

  // A message only another tab holds (chat/leaveGuard.ts) counts too.
  const other = await context.newPage();
  await other.goto('/');
  await expect(other.getByRole('region', { name: 'Conversation' })).toBeVisible();
  await other.evaluate(() => { void navigator.locks.request('kymessages-held:other-tab', { mode: 'shared' }, () => new Promise(() => {})); });
  await signOut.click();
  await expect(question).toBeVisible({ timeout: 10_000 });
  await question.getByRole('button', { name: 'Sign out anyway' }).click();
  await expect(page.getByLabel('Username')).toBeVisible({ timeout: 15_000 });
  await expect(other.getByLabel('Username')).toBeVisible({ timeout: 15_000 });
  // Sends are free again once the stores are gone, which the sign-in form does not wait for.
  await expect.poll(() => page.evaluate(() => Object.keys(localStorage).filter((k) => k.startsWith('kymessages-signing-out'))), { timeout: 15_000 }).toEqual([]);
});
