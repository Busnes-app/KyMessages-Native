import { createHmac } from 'node:crypto';
import { test, expect } from '@playwright/test';

const PROJECTS = ['light-1280', 'firefox-light-1280'];

// totp is the code of an RFC 6238 authenticator app for the base32 key.
function totp(key, at = Date.now()) {
  const bits = [...key.replace(/[\s=]/g, '')].map((c) => 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'.indexOf(c).toString(2).padStart(5, '0')).join('');
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(Math.floor(at / 30_000)));
  const mac = createHmac('sha1', Buffer.from(bits.match(/.{8}/g).map((b) => parseInt(b, 2)))).update(counter).digest();
  return String((mac.readUInt32BE(mac.at(-1) & 15) & 0x7fffffff) % 1_000_000).padStart(6, '0');
}

async function signIn(context) {
  const page = await context.newPage();
  const data = { username: 'twofactor', password: 'TwofactorUpdated456!' };
  let login = await page.request.post('/api/auth/login', { data });
  for (let i = 0; i < 3 && login.status() === 429; i++) {
    await page.waitForTimeout(1000 * (Number(login.headers()['retry-after']) || 20));
    login = await page.request.post('/api/auth/login', { data });
  }
  expect((await login.json()).authenticated, await login.text()).toBe(true);
  // Each chat connection of the page, once the server greeted it.
  let greeted = 0;
  page.on('websocket', (ws) => ws.once('framereceived', () => { greeted++; }));
  await page.goto('/');
  await expect.poll(() => greeted).toBe(1);
  return { page, greeted: () => greeted };
}

test('the browser that turns on two-factor sign-in keeps the recovery codes on the screen', async ({ browser, baseURL }, testInfo) => {
  test.skip(!PROJECTS.includes(testInfo.project.name), 'one project per browser');
  testInfo.setTimeout(150_000); // may wait out a sign-in limiter window
  const { colorScheme, viewport } = testInfo.project.use;
  const contexts = await Promise.all([0, 1].map(() => browser.newContext({ baseURL, colorScheme, viewport })));
  const own = await signIn(contexts[0]);
  const other = await signIn(contexts[1]);
  const { page } = own;

  // This account never answered whether it is new to Chat: Settings opens from that question as well.
  await expect(page.getByText('Is this your first time using')).toBeVisible();
  await page.getByRole('button', { name: 'Settings', exact: true }).click();
  const security = page.getByRole('region', { name: 'Account security' });
  // A sign-in older than ten minutes is asked for again, here in the page (the server's refusal, early).
  await page.route('**/api/auth/totp/begin', (route) => route.fulfill({ status: 403, json: { code: 'reauthentication_required', error: "Confirm it's you to continue." } }), { times: 1 });
  await security.getByRole('button', { name: 'Set up two-factor sign-in' }).click();
  const again = page.getByRole('dialog', { name: "Confirm it's you" });
  // The shared server allows 20 sign-ins a minute: wait out a refusal here too, as signIn does.
  for (let i = 0; ; i++) {
    const answer = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/auth/login');
    await again.getByLabel('Password for @twofactor').fill('TwofactorUpdated456!');
    await again.getByRole('button', { name: 'Sign in again' }).click();
    if ((await answer).status() !== 429 || i >= 3) break;
    await page.waitForTimeout(20_000);
  }
  await expect(again).toBeHidden();
  await expect.poll(own.greeted).toBe(2); // one browser, one session: its chat goes on with the new one
  const key = await security.locator('code').innerText();
  const codes = security.getByRole('list', { name: 'Recovery codes' });
  const refused = security.getByRole('alert');
  const turnOn = async () => {
    await security.getByLabel('Code from the app').fill(totp(key));
    await security.getByRole('button', { name: 'Turn on' }).click();
    await expect(codes.or(refused)).toBeVisible();
  };
  await turnOn();
  if (await refused.isVisible()) { // the other project spent this half minute's code: take the next
    await page.waitForTimeout(30_000 - (Date.now() % 30_000));
    await turnOn();
  }
  await expect(codes).toBeVisible();
  const shown = await codes.getByRole('listitem').allInnerTexts();
  expect(shown).toHaveLength(10);

  // Every other browser is signed out at once. This one connects again with its new session and
  // still shows the codes.
  await expect(other.page.getByText('Your session ended. Sign in again to continue.')).toBeVisible();
  await expect.poll(own.greeted).toBe(3);
  await page.waitForTimeout(1000); // whatever the page still hears of its sessions before
  expect(await codes.getByRole('listitem').allInnerTexts()).toEqual(shown);
  await expect(codes).toBeVisible();

  // And it is signed in: off again, for the next project.
  await security.getByRole('button', { name: 'I have saved them' }).click();
  await security.getByLabel('Code or recovery code').fill(shown[0]);
  await security.getByRole('button', { name: 'Turn off' }).click();
  await expect(security.getByText('Two-factor sign-in is off.')).toBeVisible();
  await Promise.all(contexts.map((c) => c.close()));
});
