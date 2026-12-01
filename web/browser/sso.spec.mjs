import { expect, test } from '@playwright/test';

async function routeEmail(page, email) {
  await page.goto('/console#dm=colleague');
  await expect(page.getByLabel('Password', { exact: true })).toHaveCount(0);
  await page.getByLabel('Email address').fill(email);
  await page.getByRole('button', { name: 'Continue', exact: true }).click();
}

test('suite email reaches the real SSO start with a login hint', async ({ page }) => {
  await routeEmail(page, 'alex+test@suite.test');
  await expect(page.getByRole('heading', { name: 'Continue with Zentri.me Account' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Use a password instead' })).toBeVisible();
  await page.getByRole('button', { name: 'Continue to Zentri.me Account' }).click();
  await expect(page.getByText('KyIdentity fixture: alex+test@suite.test')).toBeVisible();
  const url = new URL(page.url());
  expect(url.pathname).toBe('/authorize');
  expect(url.searchParams.get('login_hint')).toBe('alex+test@suite.test');
});

test('non-suite email offers the existing password prompt', async ({ page }) => {
  await routeEmail(page, 'alex@local.test');
  await expect(page.getByLabel('Username')).toBeVisible();
  await expect(page.getByLabel('Password', { exact: true })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Continue to Zentri.me Account' })).toHaveCount(0);
  await expect(page.getByRole('link', { name: 'Sign in with Zentri.me Account' })).toBeVisible();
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
      await page.getByRole('link', { name: 'Sign in with Zentri.me Account' }).click();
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
