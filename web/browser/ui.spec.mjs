import { test, expect } from '@playwright/test';
import { readFile } from 'node:fs/promises';
import { ensureEncryption } from './identity.mjs';

async function fits(page) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
}

// Everyone lands in chat; settings and the admin pages sit behind the gear in its rail,
// which a narrow screen keeps behind the room-list button.
async function openSettings(page) {
  // count() does not wait: let chat render before asking whether the rail is hidden.
  await expect(page.getByRole('region', { name: 'Conversation' })).toBeVisible();
  const openList = page.getByRole('button', { name: 'Open room list' }).filter({ visible: true });
  if (await openList.count()) await openList.first().click();
  await page.getByRole('complementary', { name: 'Workspace and conversations' })
    .getByRole('button', { name: 'Settings', exact: true }).click();
  await expect(page.getByRole('heading', { name: 'System Settings & Architecture' })).toBeVisible();
}

// The server takes 20 sign-ins a minute from one client, and all specs share it: wait and try again.
async function signIn(page, password) {
  await page.getByLabel('Password').fill(password);
  for (let attempt = 0; ; attempt++) {
    const answer = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/auth/login');
    await page.getByRole('button', { name: 'Sign In', exact: true }).click();
    if ((await answer).status() !== 429 || attempt >= 3) return;
    test.info().setTimeout(test.info().timeout + 25_000);
    await page.waitForTimeout(20_000);
  }
}

test('production CSP, worker, themes, keyboard, dialog and responsive shell', async ({ page, context }, testInfo) => {
  const violations = [];
  page.on('console', message => {
    if (/Content Security Policy|violates.*directive/i.test(message.text())) violations.push(message.text());
  });
  const response = await page.goto('/');
  // WebAssembly compilation (the encryption core) is the only script exception.
  expect(response.headers()['content-security-policy']).toContain("script-src 'self' 'wasm-unsafe-eval';");
  expect(response.headers()['content-security-policy']).not.toContain("script-src 'self' 'unsafe-inline'");
  await expect.poll(() => page.evaluate(async () => (await navigator.serviceWorker.getRegistration())?.active?.state)).toBe('activated');
  await page.evaluate(async () => {
    const key = (await caches.keys())[0];
    await (await caches.open(key)).put('/', new Response('<h1>Stale shell</h1>', {
      headers: { 'Content-Type': 'text/html' },
    }));
  });
  // Online navigation must refresh the shell rather than pinning a previous deploy.
  await page.reload();
  await page.getByLabel('Username').fill('admin');
  // The server allows 10 attempts per account per 15 minutes; setup plus one login per
  // project leaves room for only two wrong passwords, one per theme, width and browser.
  if (['dark-390', 'firefox-light-1280'].includes(testInfo.project.name)) {
    await signIn(page, 'IncorrectPassword123!');
    await expect(page.getByRole('alert')).toContainText('Invalid credentials');
    await fits(page);
  }
  await signIn(page, 'BrowserUpdated456!');
  await expect(page.getByRole('region', { name: 'Conversation' })).toBeVisible();
  await fits(page);
  // A chat modal opens focused on its first field, fits the screen and closes.
  const openList = page.getByRole('button', { name: 'Open room list' }).filter({ visible: true });
  if (await openList.count()) await openList.first().click();
  await page.getByRole('complementary', { name: 'Workspace and conversations' })
    .getByRole('button', { name: 'New channel' }).click();
  const dialog = page.getByRole('dialog', { name: 'Create channel' });
  await expect(dialog).toBeVisible();
  await expect(dialog.getByLabel('Channel name')).toBeFocused();
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('dialog.png'), fullPage: true });
  await dialog.getByRole('button', { name: 'Close' }).click();
  await expect(dialog).toHaveCount(0);
  await page.reload();

  // Upload a real PNG image + text file, send them in chat, preview the image in the lightbox and
  // save the text file. Files are end-to-end encrypted (E5): the server receives and serves only
  // opaque ciphertext named encrypted.bin; the button decrypts. Both survive reload, zero CSP violations.
  await expect(page.getByRole('region', { name: 'Conversation' })).toBeVisible();
  const createGeneral = page.getByRole('button', { name: 'Create #general' });
  if (await createGeneral.isVisible().catch(() => false)) {
    await createGeneral.click();
  }
  // A channel of its own: in #general nobody else may have keys yet, and then nothing is sent.
  const csrf = (await context.cookies()).find((c) => c.name === 'ky_csrf').value;
  const made = await page.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name: `ui-${testInfo.project.name}`, topic: '', is_private: false, member_ids: [] } });
  expect(made.ok()).toBe(true);
  await page.goto('about:blank'); // the open page would put its own room back into the address
  await page.goto(`/#room=${(await made.json()).room.id}`);
  await expect(page.getByRole('region', { name: 'Conversation' })).toContainText(`ui-${testInfo.project.name}`);
  const uploadInput = page.getByLabel('Upload files');
  await expect(uploadInput).toBeAttached();
  const suffix = testInfo.project.name;
  const pngName = `pixel-${suffix}.png`;
  const txtName = `report-${suffix}.txt`;
  const pngBytes = Buffer.from(
    'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=',
    'base64',
  );
  const txtBody = `attachment-e2e-${suffix}`;
  const uploads = [];
  const onUpload = (req) => {
    if (req.method() === 'POST' && /\/api\/v1\/rooms\/[^/]+\/attachments/.test(new URL(req.url()).pathname)) uploads.push(req);
  };
  page.on('request', onUpload);
  await uploadInput.setInputFiles([
    { name: pngName, mimeType: 'image/png', buffer: pngBytes },
    { name: txtName, mimeType: 'text/plain', buffer: Buffer.from(txtBody) },
  ]);
  const stagedTray = page.getByRole('list', { name: 'Pending attachments' });
  await expect(stagedTray.getByText(pngName)).toBeVisible();
  await expect(stagedTray.getByText(txtName)).toBeVisible();
  // An encrypted send needs a verified device.
  await ensureEncryption(page);
  const sendBtn = page.getByRole('button', { name: 'Send message' });
  await expect(sendBtn).toBeEnabled();
  page.off('request', onUpload);
  // Every upload is ciphertext: the flag, a generic name, never the file's name, type or bytes.
  // Exactly three: the image, its thumbnail and the text file (a text file has no thumbnail).
  expect(uploads).toHaveLength(3);
  for (const req of uploads) {
    expect(new URL(req.url()).search).toBe('?encrypted=1');
    // Firefox shows Playwright the multipart body; Chromium leaves a Blob-backed body empty. The
    // stored names and the ciphertext download below are checked in both.
    const body = req.postDataBuffer()?.toString('latin1') ?? '';
    if (testInfo.project.name.startsWith('firefox')) expect(body).toContain('filename="encrypted.bin"');
    expect(body).not.toContain(pngName);
    expect(body).not.toContain(txtName);
    expect(body).not.toContain(txtBody);
  }
  // The message is sealed (and its room key shared) before it is posted: wait for the post. The
  // specs share one account: with its key requests for this minute used up, the page sends the
  // message by itself once the minute is over.
  test.info().setTimeout(test.info().timeout + 60_000);
  const posted = page.waitForResponse((r) => /\/api\/v1\/rooms\/[^/]+\/messages$/.test(new URL(r.url()).pathname) && r.request().method() === 'POST', { timeout: 75_000 });
  await sendBtn.click();
  const postedResp = await posted;
  expect(postedResp.status()).toBe(201);
  const sent = (await postedResp.json()).message;
  const postedJSON = JSON.stringify(postedResp.request().postDataJSON());
  expect(postedJSON).not.toContain(txtName);
  expect(postedJSON).not.toContain(pngName);
  expect(postedResp.request().postDataJSON()).toMatchObject({ encoding: 'e2ee_room_v1', attachment_ids: expect.any(Array) });
  expect(sent.attachments).toHaveLength(3);

  const inlineImg = page.getByRole('img', { name: pngName }).last();
  await expect(inlineImg).toBeVisible();
  await expect.poll(() => inlineImg.evaluate((el) => el.complete && el.naturalWidth > 0 && el.src.startsWith('blob:'))).toBe(true);
  await page.getByRole('button', { name: `Preview ${pngName}` }).last().click();
  const lightbox = page.getByRole('dialog', { name: `Image preview: ${pngName}` });
  await expect(lightbox).toBeVisible();
  await expect.poll(() => lightbox.getByRole('img', { name: pngName }).evaluate((el) => el.complete && el.naturalWidth === 1)).toBe(true);
  await fits(page);
  await page.keyboard.press('Escape');
  await expect(lightbox).toHaveCount(0);

  // Over HTTP the text file is only its ciphertext, as an opaque download.
  const txtCiphertext = sent.attachments.find((a) => a.size_bytes === Buffer.byteLength(txtBody) + 16);
  expect(sent.attachments.every((a) => a.filename === 'encrypted.bin' && a.mime_type === 'application/octet-stream')).toBe(true);
  const dlResp = await page.request.get(`/api/v1/attachments/${txtCiphertext.id}?inline=1`);
  expect(dlResp.status()).toBe(200);
  expect(dlResp.headers()['content-type']).toBe('application/octet-stream');
  expect(dlResp.headers()['content-disposition']).toBe('attachment; filename=encrypted.bin');
  expect(dlResp.headers()['x-content-type-options']).toBe('nosniff');
  const cipherBody = await dlResp.body();
  expect(cipherBody.length).toBe(Buffer.byteLength(txtBody) + 16);
  expect(cipherBody.toString('latin1')).not.toContain(txtBody);

  // Caption the files afterwards. The edit seals only text and what the files are, never their
  // keys; the server keeps the envelope the files were sent in.
  const caption = `caption-${suffix}`;
  // By message ID: while editing, the row shows the edit form in place of its files.
  const row = page.locator(`article[data-msg-id="${sent.id}"]`);
  await row.hover();
  await row.getByRole('button', { name: 'Edit message' }).click();
  const editBox = row.getByRole('textbox', { name: 'Edit message' });
  await editBox.fill(caption);
  const patched = page.waitForResponse((r) => r.request().method() === 'PATCH' && r.url().includes(`/messages/${sent.id}`));
  await editBox.press('Enter');
  const patchedResp = await patched;
  expect(patchedResp.status()).toBe(200);
  const patchBody = patchedResp.request().postDataJSON();
  expect(patchBody.encoding).toBe('e2ee_room_v1');
  expect(JSON.stringify(patchBody)).not.toContain(caption);
  expect((await patchedResp.json()).message.original_body).toBe(sent.body);
  await expect(row.getByText(caption)).toBeVisible();

  // After a reload the caption, the thumbnail (from the kept first envelope), the preview and the
  // real file all still decrypt.
  await page.reload();
  const reloaded = page.locator(`article[data-msg-id="${sent.id}"]`);
  await expect(reloaded.getByText(caption)).toBeVisible();
  await expect(reloaded.getByRole('img', { name: pngName })).toBeVisible();
  await expect.poll(() => reloaded.getByRole('img', { name: pngName }).evaluate((el) => el.complete && el.naturalWidth > 0)).toBe(true);
  await reloaded.getByRole('button', { name: `Preview ${pngName}` }).click();
  await expect(page.getByRole('dialog', { name: `Image preview: ${pngName}` }).getByRole('img', { name: pngName })).toBeVisible();
  await page.keyboard.press('Escape');
  // The button decrypts and saves the real file under its real name.
  const saveTxt = reloaded.getByRole('button', { name: `Download ${txtName}` });
  await expect(saveTxt).toBeVisible();
  const download = page.waitForEvent('download');
  await saveTxt.click();
  const saved = await download;
  expect(saved.suggestedFilename()).toBe(txtName);
  expect(await readFile(await saved.path(), 'utf8')).toBe(txtBody);
  await expect(page.getByText('File not encrypted')).toHaveCount(0);
  await expect(page.getByText(/unavailable|were replaced/)).toHaveCount(0);

  await openSettings(page);
  const nav = page.getByRole('navigation', { name: 'Settings and administration' });
  await expect(nav.getByRole('button', { name: 'Settings & DB' })).toHaveAttribute('aria-current', 'page');
  await fits(page);
  const theme = page.getByLabel('Color theme');
  await theme.selectOption('paper');
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(236, 239, 244)');
  await theme.selectOption('busnes-dark');
  await page.reload();
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(24, 35, 38)');
  const other = await context.newPage();
  await other.goto('/');
  await openSettings(other);
  await other.getByLabel('Color theme').selectOption('busnes-light');
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(248, 246, 240)');
  await other.close();
  await openSettings(page);
  await theme.selectOption('system');
  await page.emulateMedia({ colorScheme: 'dark' });
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(24, 35, 38)');
  await page.emulateMedia({ colorScheme: 'light' });
  await expect(page.locator('body')).toHaveCSS('background-color', 'rgb(248, 246, 240)');
  await page.emulateMedia({ colorScheme: testInfo.project.use.colorScheme });
  await nav.getByRole('button').first().focus();
  await page.keyboard.press('Tab');
  await expect(nav.getByRole('button').nth(1)).toBeFocused();
  await expect(nav.getByRole('button').nth(1)).toHaveCSS('outline-style', 'solid');
  await page.evaluate(() => fetch('/browser-regression-uncached'));
  const cachedDynamic = await page.evaluate(async () => {
    const keys = await caches.keys();
    for (const key of keys) for (const req of await (await caches.open(key)).keys()) {
      if (/^\/(api|scim|saml|browser-regression-uncached)(\/|$)/.test(new URL(req.url).pathname)) return true;
    }
    return false;
  });
  expect(cachedDynamic).toBe(false);
  expect(violations).toEqual([]);
  await page.screenshot({ path: testInfo.outputPath('settings.png'), fullPage: true });
  // Branding, by keyboard, with a 64-character name that must wrap rather than widen the shell.
  // Matrix is off here: Settings has no KyIdentity sync panel. The sign-in above is recent, so
  // there is no step-up prompt. The projects share one server: start from the defaults (a failed
  // earlier project may have left a name or logo) and undo every change below.
  const branding = page.getByRole('region', { name: 'Branding' });
  await expect(branding).toBeVisible();
  await expect(page.getByRole('region', { name: 'KyIdentity sync' })).toHaveCount(0);
  await expect(branding.getByLabel('Product name')).toBeVisible();
  const resetName = branding.getByRole('button', { name: /^Use default/ });
  if (await resetName.isEnabled()) {
    await resetName.click();
    await expect(branding.getByRole('status')).toContainText('Name reset to KyMessages');
  }
  const resetLogo = branding.getByRole('button', { name: 'Reset logo' });
  if (await resetLogo.isEnabled()) {
    await resetLogo.click();
    await expect(branding.getByRole('status')).toContainText('Logo reset');
  }
  const brandName = `Browser-${testInfo.project.name}-`.padEnd(64, 'x');
  await branding.getByLabel('Product name').fill('');
  await page.keyboard.type(brandName);
  await page.keyboard.press('Enter');
  await expect(branding.getByRole('status')).toContainText('Name saved');
  await expect(page.locator('.app-brand')).toContainText(brandName);
  await fits(page);
  const icon = await readFile(new URL('../public/app-icon-192.png', import.meta.url));
  await branding.getByLabel(/^Logo/).setInputFiles({ name: 'logo.png', mimeType: 'image/png', buffer: icon });
  await branding.getByRole('button', { name: 'Upload logo' }).click();
  await expect(branding.getByRole('status')).toContainText('Logo saved');
  await expect(branding.getByAltText('Current logo')).toHaveAttribute('src', /^\/app-icon\.png\?v=[0-9a-f]{64}$/);
  expect(await page.evaluate(async () => (await fetch('/app-icon.png')).headers.get('cache-control'))).toBe('no-cache');
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('branding.png'), fullPage: true });
  await branding.getByRole('button', { name: 'Reset logo' }).click();
  await expect(branding.getByAltText('Current logo')).toHaveAttribute('src', '/app-icon.png?v=default');
  await branding.getByRole('button', { name: /^Use default/ }).focus();
  await page.keyboard.press('Enter');
  await expect(branding.getByRole('status')).toContainText('Name reset to KyMessages');
  await expect(page.locator('.app-brand')).toHaveText('KyMessages');
  expect(violations).toEqual([]);
  const fixture = JSON.parse(await readFile(new URL('../../internal/backup/testdata/pairing-v050.json', import.meta.url), 'utf8'));
  const pinned = await page.evaluate(async publicKey => {
    const csrf = document.cookie.split('; ').find(cookie => cookie.startsWith('ky_csrf='))?.slice('ky_csrf='.length);
    const response = await fetch('/api/backup/pin-key', { method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf ?? '' },
      body: JSON.stringify({ public_key: publicKey, threshold: 2, total_shares: 3 }),
    });
    return response.status;
  }, fixture.PublicKey);
  expect(pinned).toBe(200);
  await nav.getByRole('button', { name: 'Backup & recovery' }).click();
  await page.getByRole('button', { name: 'Back up now', exact: true }).click();
  await expect(page.getByText(/Last recorded backup attempt: Succeeded/)).toBeVisible();
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('backup.png'), fullPage: true });
  // Console pages: Health checks the app and its database (with the network check moved
  // from Settings), Audit lists the backup that just ran, then Directory by keyboard.
  await nav.getByRole('button', { name: 'Health', exact: true }).click();
  const components = page.getByRole('region', { name: 'Components' });
  // The service and database, and LiveKit when the run has one (calls.spec.mjs's SFU call).
  await expect(components.getByText('Up', { exact: true })).toHaveCount(process.env.KY_BROWSER_LIVEKIT_URL ? 3 : 2);
  await expect(page.getByRole('heading', { name: 'Network path' })).toBeVisible();
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('health.png'), fullPage: true });
  await nav.getByRole('button', { name: 'Health', exact: true }).focus();
  await page.keyboard.press('Tab');
  await expect(nav.getByRole('button', { name: 'Audit', exact: true })).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(nav.getByRole('button', { name: 'Audit', exact: true })).toHaveAttribute('aria-current', 'page');
  // Under All the sign-in rows are listed, so their absence after filtering is the filter.
  await expect(page.getByRole('cell', { name: 'auth.login', exact: true }).first()).toBeVisible();
  await page.getByLabel('Kind').selectOption('backup');
  await expect(page.getByRole('cell', { name: 'admin.backup_run', exact: true }).first()).toBeVisible();
  await expect(page.getByRole('cell', { name: 'auth.login', exact: true })).toHaveCount(0);
  await fits(page);
  await page.screenshot({ path: testInfo.outputPath('audit.png'), fullPage: true });
  await nav.getByRole('button', { name: 'Audit', exact: true }).focus();
  await page.keyboard.press('Tab');
  await expect(nav.getByRole('button', { name: 'Directory & SCIM', exact: true })).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(nav.getByRole('button', { name: 'Directory & SCIM', exact: true })).toHaveAttribute('aria-current', 'page');
  await fits(page);
  await nav.getByRole('button', { name: 'Overview', exact: true }).click();
  await expect(page.getByText(/^Last backup: Succeeded/)).toBeVisible();
  await expect(page.getByText(/not set up yet/)).toHaveCount(0);
  await fits(page);
  expect(violations).toEqual([]);
  await context.setOffline(true);
  const offline = await page.reload();
  expect(offline.ok()).toBe(true);
  expect(await offline.text()).toContain('id="root"');
  await context.setOffline(false);
});
