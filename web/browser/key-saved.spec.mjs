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

test('a message read just before the page closed opens in the next browser', async ({ page, context, browser }, testInfo) => {
  test.skip(!['light-1280', 'firefox-light-1280'].includes(testInfo.project.name), 'Once in each browser engine.');
  test.setTimeout(90_000);
  await login(page);
  const headers = { 'X-CSRF-Token': (await context.cookies()).find((c) => c.name === 'ky_csrf').value };
  const name = `key-saved-${testInfo.project.name}`;
  expect((await page.request.post('/api/v1/rooms', { headers, data: { kind: 'channel', name, member_ids: [] } })).ok()).toBe(true);
  await page.reload();
  await openRoom(page, name);
  const recoveryKey = await newIdentity(page);
  const baseURL = new URL(page.url()).origin;
  const sender = await (await browser.newContext({ baseURL })).newPage();
  const next = await (await browser.newContext({ baseURL })).newPage();
  try {
    await login(sender);
    await openRoom(sender, name);
    await verify(sender, recoveryKey);
    // Only the reader can save this key: the sender's own upload never gets through.
    await sender.route('**/api/v1/keys/backup', (route) => (route.request().method() === 'PUT' ? route.fulfill({ status: 503, json: { error: 'busy' } }) : route.continue()));
    // A slow way to the server, and what is still under way as the page closes never arrives.
    await page.route('**/api/v1/keys/backup', async (route) => {
      if (route.request().method() === 'PUT') await new Promise((r) => setTimeout(r, 500));
      await (page.isClosed() ? route.abort() : route.continue()).catch(() => {});
    });
    const text = `read and closed ${name}`;
    await sender.getByLabel('Message input').fill(text);
    await sender.getByLabel('Message input').press('Enter');
    await conversation(page).getByText(text, { exact: true }).waitFor({ timeout: 15_000 });
    await page.close();

    await login(next);
    await openRoom(next, name);
    await verify(next, recoveryKey);
    await expect(conversation(next).getByText(text, { exact: true })).toBeVisible({ timeout: 15_000 });
  } finally {
    await sender.context().close();
    await next.context().close();
  }
});
