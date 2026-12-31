import { expect, test } from '@playwright/test';
import { newIdentity } from './identity.mjs';

async function routeEmail(page, email) {
  await page.goto('/console#dm=colleague');
  await expect(page.getByLabel('Password', { exact: true })).toHaveCount(0);
  await page.getByLabel('Email address').fill(email);
  await page.getByRole('button', { name: 'Continue', exact: true }).click();
}

test('suite email reaches the real SSO start with a login hint', async ({ page }) => {
  await routeEmail(page, 'alex+test@suite.test');
  await expect(page.getByRole('heading', { name: 'Continue with KyIdentity' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Use a password instead' })).toBeVisible();
  await page.getByRole('button', { name: 'Continue to KyIdentity' }).click();
  await expect(page.getByText('KyIdentity fixture: alex+test@suite.test')).toBeVisible();
  const url = new URL(page.url());
  expect(url.pathname).toBe('/authorize');
  expect(url.searchParams.get('login_hint')).toBe('alex+test@suite.test');
});

test('non-suite email offers the existing password prompt', async ({ page }) => {
  await routeEmail(page, 'alex@local.test');
  await expect(page.getByLabel('Username')).toBeVisible();
  await expect(page.getByLabel('Password', { exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Continue to KyIdentity' })).toHaveCount(0);
  await expect(page.getByRole('link', { name: 'Sign in with KyIdentity' })).toBeVisible();
});

for (const mode of ['empty', 'unavailable']) {
  test(`an ${mode} suite domain list keeps both sign-in options`, async ({ page, request, baseURL }) => {
    const idp = new URL(baseURL);
    idp.port = String(Number(idp.port) + 1);
    const setDomains = async (value) => {
      const response = await request.post(new URL(`/fixture/domains?mode=${value}`, idp).href);
      expect(response.status()).toBe(204);
    };
    await setDomains(mode);
    try {
      await page.goto('/');
      await expect(page.getByLabel('Email address')).toHaveCount(0);
      await expect(page.getByLabel('Password', { exact: true })).toBeVisible();
      await page.getByRole('link', { name: 'Sign in with KyIdentity' }).click();
      await expect(page.getByText('KyIdentity fixture: null')).toBeVisible();
    } finally {
      await setDomains('configured');
    }
  });
}

test('the explicit password fallback lets a local operator sign in', async ({ page }) => {
  await routeEmail(page, 'admin@suite.test');
  await page.getByRole('button', { name: 'Use a password instead' }).click();
  await page.getByLabel('Username').fill('admin');
  await page.getByLabel('Password', { exact: true }).fill('BrowserInitial123!');
  await page.getByRole('button', { name: 'Sign In', exact: true }).click();
  await expect(page.getByText('Change your password', { exact: true })).toBeVisible();
});

// Every sign-in ends when KyIdentity was restored from a backup, but nobody signed out. The key of a
// message that never reached the key backup is only in this browser then.
test('a restored KyIdentity leaves this browser its keys', async ({ page, request, baseURL }, testInfo) => {
  test.setTimeout(90_000);
  const engine = testInfo.project.name.replace('sso-', '');
  const [alice, bob] = [`alice-${engine}`, `bob-${engine}`];
  const idp = new URL(baseURL);
  idp.port = String(Number(idp.port) + 1);
  const fixture = async (path, query, status) => {
    const response = await request.post(new URL(`/fixture/${path}?${new URLSearchParams(query)}`, idp).href);
    expect(response.status()).toBe(status);
  };
  const conversation = page.getByRole('region', { name: 'Conversation' });
  const stores = () => page.evaluate(async () => (await indexedDB.databases()).map((d) => d.name).filter((n) => n.startsWith('kymessages-crypto-')));
  const signIn = async (name, sid = '') => {
    await fixture('person', { name, sid }, 204);
    await page.goto('/api/sso/kyidentity/login');
  };
  const signedOut = page.getByLabel('Email address');
  /** Alice's sign-ins end while the page is open; a later sign-in is in a later second. */
  const logout = async (claims) => {
    await fixture('logout', { name: alice, claims: JSON.stringify({ ky_reason: 'sign_in_again', ...claims }) }, 200);
    await expect(signedOut).toBeVisible({ timeout: 15_000 });
    await page.waitForTimeout(1100);
  };
  const openRoom = async (name) => {
    await expect(conversation).toBeVisible({ timeout: 15_000 });
    const openList = page.getByRole('button', { name: 'Open room list' }).filter({ visible: true });
    if (await openList.count()) await openList.first().click();
    await page.getByRole('complementary', { name: 'Workspace and conversations' }).locator('.chat-room-btn', { hasText: name }).first().click();
  };
  /** The logout for one earlier sign-in of Alice comes again, now for another cause. */
  const lateLogout = (sid) => fixture('logout', { name: alice, claims: JSON.stringify({ ky_reason: 'sign_in_again', sid }) }, 200);
  try {
    await signIn(alice, `first-${engine}`);
    await newIdentity(page);
    let refused = 0;
    await page.route('**/api/v1/keys/backup', (route) => {
      if (route.request().method() !== 'PUT') return route.continue();
      refused++;
      return route.fulfill({ status: 503, json: { error: 'busy' } });
    });
    const headers = { 'X-CSRF-Token': (await page.context().cookies()).find((c) => c.name === 'ky_csrf').value };
    const room = `restored-${engine}`;
    expect((await page.request.post('/api/v1/rooms', { headers, data: { kind: 'channel', name: room, member_ids: [] } })).ok()).toBe(true);
    await page.reload();
    await openRoom(room);
    const text = `only here ${engine}`;
    await page.getByLabel('Message input').fill(text);
    await page.getByLabel('Message input').press('Enter');
    await expect(conversation.getByText(text, { exact: true })).toBeVisible({ timeout: 15_000 });
    await expect.poll(() => refused, { timeout: 15_000 }).toBeGreaterThan(0);

    await logout({ ky_restored: true });
    const kept = await stores();
    expect(kept).toHaveLength(1);
    await signIn(alice);
    await openRoom(room);
    await expect(conversation.getByText(text, { exact: true })).toBeVisible({ timeout: 15_000 });
    expect(await stores()).toEqual(kept);

    // She has signed in again: what is said later about the sign-in before no longer reaches this browser.
    await lateLogout(`first-${engine}`);
    await page.reload();
    await openRoom(room);
    await expect(conversation.getByText(text, { exact: true })).toBeVisible({ timeout: 15_000 });
    expect(await stores()).toEqual(kept);

    // Somebody else who signs in here gets none of it.
    await logout({ ky_restored: true });
    expect(await stores()).toEqual(kept);
    await signIn(bob);
    await expect(page.getByRole('button', { name: /^Yes, set up/ })).toBeVisible({ timeout: 15_000 });
    await expect.poll(stores).not.toContain(kept[0]);
    await lateLogout(`first-${engine}`);
    await page.reload();
    await expect(page.getByRole('button', { name: /^Yes, set up/ })).toBeVisible({ timeout: 15_000 });
    expect(await stores()).not.toContain(kept[0]);

    // A sign-in that was only started doesn't count: the later logout still deletes.
    await signIn(alice, `third-${engine}`);
    await expect.poll(stores, { timeout: 15_000 }).toContain(kept[0]);
    await logout({ ky_restored: true });
    expect(await stores()).toContain(kept[0]);
    await signIn('');
    await expect(page.getByText('KyIdentity fixture:')).toBeVisible();
    await lateLogout(`third-${engine}`);
    await page.goto('/');
    await expect(signedOut).toBeVisible({ timeout: 15_000 });
    await expect.poll(stores).not.toContain(kept[0]);

    // The same logout for any other cause deletes at once.
    await signIn(alice);
    await expect.poll(stores, { timeout: 15_000 }).toContain(kept[0]);
    await logout({});
    await expect.poll(stores).not.toContain(kept[0]);
  } finally {
    await fixture('person', { name: '' }, 204);
  }
});
