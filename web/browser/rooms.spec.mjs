import { test, expect } from '@playwright/test';
import { signIn } from './hosted.mjs';
import { ensureEncryption, newIdentity } from './identity.mjs';

// What a member sees of rooms while the connection comes and goes. Two browsers, real server and
// encryption; only the reader's socket goes through the test, which can end it, or shorten a frame
// as PostgreSQL's notices do with a long message (this server runs on SQLite, which never does).
test.beforeEach(({}, testInfo) => {
  test.skip(!['light-1280', 'firefox-light-1280'].includes(testInfo.project.name), 'one project per browser');
  testInfo.setTimeout(150_000); // may wait out a sign-in limiter window
});

const PEOPLE = { admin: 'BrowserUpdated456!', callee: 'CalleeUpdated456!' };

async function person(browser, username, prepare = async () => undefined) {
  const { baseURL, colorScheme, viewport } = test.info().project.use;
  const context = await browser.newContext({ baseURL, colorScheme, viewport });
  const page = await context.newPage();
  await prepare(page);
  const data = { username, password: PEOPLE[username] };
  let r = await page.request.post('/api/auth/login', { data });
  for (let i = 0; i < 3 && r.status() === 429; i++) {
    await page.waitForTimeout(1000 * (Number(r.headers()['retry-after']) || 20));
    r = await page.request.post('/api/auth/login', { data });
  }
  expect(r.status(), await r.text()).toBe(200);
  const csrf = (await context.cookies()).find((c) => c.name === 'ky_csrf').value;
  const post = async (path, body) => {
    const res = await page.request.post(path, { headers: { 'X-CSRF-Token': csrf }, data: body });
    expect(res.ok(), await res.text()).toBe(true);
    return res.json();
  };
  return {
    context, page, post,
    chat: page.getByRole('region', { name: 'Conversation' }),
    row: (name) => page.getByRole('complementary', { name: 'Workspace and conversations' }).locator('.chat-room-btn', { hasText: name }).first(),
    async open(name) {
      await this.row(name).click();
      await expect(page.getByLabel('Message input')).toHaveAttribute('placeholder', `Message #${name}`);
    },
    async say(text) {
      await page.getByLabel('Message input').fill(text);
      await page.getByLabel('Message input').press('Enter');
      await expect(this.chat.getByText(text)).toBeVisible();
      await expect(this.chat.getByText('Sending…')).toHaveCount(0);
    },
    lastRead: async (id) => (await (await page.request.get('/api/v1/rooms')).json()).rooms.find((x) => x.id === id).last_read_seq,
  };
}

test('missed and long messages show, in order, and a changed identity is named above them', async ({ browser }, testInfo) => {
  let down = false;
  let short = false;
  const sockets = new Set();
  const reader = await person(browser, 'admin', (page) => page.routeWebSocket('**/api/v1/ws', (ws) => {
    if (down) return void ws.close({ code: 3001, reason: 'down' });
    const server = ws.connectToServer();
    sockets.add(ws);
    server.onMessage((raw) => {
      const ev = JSON.parse(raw);
      if (short && ev.t === 'message.new') ev.d = { refetch: true, id: ev.d.id };
      ws.send(JSON.stringify(ev));
    });
  }));
  const writer = await person(browser, 'callee');
  const { user: callee } = await (await writer.page.request.get('/api/auth/me')).json();
  const names = ['open', 'visited', 'unseen'].map((n) => `${n}-${testInfo.project.name}`);
  const rooms = [];
  for (const name of names) rooms.push((await reader.post('/api/v1/rooms', { kind: 'channel', name, topic: '', is_private: false, member_ids: [callee.id] })).room);
  for (const who of [reader, writer]) {
    await who.page.goto('/');
    await ensureEncryption(who.page);
    await who.open(names[0]);
  }
  const say = async (name, ...texts) => {
    await writer.open(name);
    for (const text of texts) await writer.say(text);
  };

  await say(names[1], 'visited one');
  await say(names[0], 'open one');
  await expect(reader.chat.getByText('open one')).toBeVisible();
  await reader.open(names[1]);
  await expect(reader.chat.getByText('visited one')).toBeVisible();
  await reader.open(names[0]);

  // The connection goes, others go on writing, and it comes back.
  down = true;
  for (const ws of sockets) await ws.close({ code: 3001, reason: 'down' });
  await say(names[1], 'visited two', 'visited three');
  await say(names[0], 'open two');
  await expect(reader.chat.getByText('open two')).toHaveCount(0);
  down = false;
  await expect(reader.chat.getByText('open two')).toBeVisible({ timeout: 30_000 });
  await expect(reader.row(names[1]).locator('.chat-unread-pill')).toHaveText(/^2/);
  await say(names[1], 'visited four');
  await expect(reader.row(names[1]).locator('.chat-unread-pill')).toHaveText(/^3/);
  expect(await reader.lastRead(rooms[1].id)).toBe(1);
  await reader.open(names[1]);
  await expect(reader.chat.locator('.chat-msg-body')).toHaveText(['visited one', 'visited two', 'visited three', 'visited four'].map((t) => new RegExp(t)));
  await expect.poll(() => reader.lastRead(rooms[1].id)).toBe(4);

  // Messages too long for a notice: unread in a room never opened, and shown in the open one.
  short = true;
  await say(names[2], 'long unseen');
  await expect(reader.row(names[2]).locator('.chat-unread-pill')).toHaveText(/^1/);
  await say(names[1], 'long open');
  await expect(reader.chat.getByText('long open')).toBeVisible();
  await expect.poll(() => reader.lastRead(rooms[1].id)).toBe(5);
  short = false;
  await reader.open(names[2]);
  await expect(reader.chat.getByText('long unseen')).toBeVisible();

  // The writer starts again in another browser without their recovery key: a new identity.
  await writer.context.close();
  const again = await person(browser, 'callee');
  await again.page.goto('/');
  await again.open(names[0]);
  await newIdentity(again.page);
  await reader.open(names[0]);
  const warning = reader.page.getByRole('alert').filter({ hasText: 'identity changed' });
  await expect(warning).toContainText('Messages you send here are not shared with their devices until you accept the new identity.');
  await expect(reader.page.getByRole('button', { name: 'Room details' })).toBeVisible(); // the panel is closed
  await reader.say('for the new identity');
  await expect(reader.chat.getByText(/^Failed to send: .* Accept the new identity at the top/)).toBeVisible();
  await reader.page.screenshot({ path: testInfo.outputPath('identity.png') });
  await warning.getByRole('button', { name: 'Accept new identity' }).click();
  await expect(warning).toHaveCount(0);
  await reader.chat.getByRole('button', { name: 'Retry' }).click();
  await expect(again.chat.getByText('for the new identity')).toBeVisible();
  await again.context.close();
  await reader.context.close();
});

test('a check of the encryption identity that fails says so, and tries again', async ({ browser }) => {
  const { baseURL, colorScheme, viewport } = test.info().project.use;
  const context = await browser.newContext({ baseURL, colorScheme, viewport });
  const page = await signIn(context, {});
  let failing = true;
  await context.route('**/api/v1/keys/master*', (route) => (failing && route.request().method() === 'GET'
    ? route.fulfill({ status: 400, json: { error: 'Not now' } })
    : route.fallback()));
  await page.goto('/');
  const alert = page.getByRole('alert').filter({ has: page.getByRole('button', { name: 'Retry' }) });
  await expect(alert).toBeVisible({ timeout: 15_000 });
  failing = false;
  await alert.getByRole('button', { name: 'Retry' }).click();
  await expect(alert).toHaveCount(0);
  // The account key opens Chat by itself, or asks once whether this is the first time.
  const first = page.getByRole('button', { name: /^Yes, set up/ });
  const ready = page.getByRole('button', { name: 'Verify a device' }).filter({ visible: true });
  await expect(first.or(ready).first()).toBeVisible({ timeout: 15_000 });
  await context.close();
});

test('two people compare their safety number and mark each other as verified', async ({ browser }, testInfo) => {
  // No rooms until both identities are set up: a page trusts the identity it first sees for a
  // colleague, and these accounts share rooms from earlier tests.
  const roomLists = /\/api\/v1\/(bootstrap|rooms)$/;
  let hidden = true;
  const noRooms = (page) => page.route(roomLists, async (route) => {
    if (!hidden || route.request().method() !== 'GET') return route.continue();
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...(await response.json()), rooms: [] } });
  });
  const people = [await person(browser, 'admin', noRooms), await person(browser, 'callee', noRooms)];
  const [admin, callee] = people;
  for (const who of people) {
    await who.page.goto('/');
    await ensureEncryption(who.page);
    who.me = (await (await who.page.request.get('/api/auth/me')).json()).user;
  }
  const name = `safety-${testInfo.project.name}`;
  await admin.post('/api/v1/rooms', { kind: 'channel', name, topic: '', is_private: false, member_ids: [callee.me.id] });

  const openVerify = async (who, other) => {
    const verify = who.page.getByRole('button', { name: `Verify ${other}`, exact: true });
    const members = who.page.getByRole('tab', { name: /^Members/ });
    if (!(await members.count())) await who.page.getByRole('button', { name: 'Room details' }).click();
    await members.click();
    await verify.click();
  };
  const compare = async (who, other) => {
    await who.page.goto('/');
    await who.open(name);
    await openVerify(who, other);
    const panel = who.page.locator('.chat-verify');
    await expect(panel.getByTestId('safety-number')).toHaveText(/\d{5}/);
    return { panel, number: (await panel.getByTestId('safety-number').textContent()).trim() };
  };
  const label = (who) => who.me.display_name || who.me.username;
  hidden = false;
  let a = await compare(admin, label(callee));
  let c = await compare(callee, label(admin));
  expect(a.number).toBe(c.number);

  // Each person's mark is their own, and is still there after a reload.
  await expect(a.panel).toContainText('Not verified.');
  await a.panel.getByRole('button', { name: 'Mark as verified' }).click();
  await expect(a.panel).toContainText(`You verified ${label(callee)}'s key.`);
  c = await compare(callee, label(admin));
  await expect(c.panel).toContainText('Not verified.');
  await c.panel.getByRole('button', { name: 'Mark as verified' }).click();
  await expect(c.panel).toContainText(`You verified ${label(admin)}'s key.`);
  a = await compare(admin, label(callee));
  await expect(a.panel).toContainText(`You verified ${label(callee)}'s key.`);
  await admin.page.screenshot({ path: testInfo.outputPath('verified.png') });

  // A new identity of the other person is not the one that was verified: nothing to compare until
  // it is accepted, and then another number without the mark.
  await callee.context.close();
  const again = await person(browser, 'callee');
  await again.page.goto('/');
  await again.open(name);
  await newIdentity(again.page);
  await admin.page.goto('/');
  await admin.open(name);
  const warning = admin.page.getByRole('alert').filter({ hasText: 'identity changed' });
  await openVerify(admin, label(callee));
  await expect(admin.page.getByText(`No key to compare yet. ${label(callee)}`)).toBeVisible();
  await expect(admin.page.getByTestId('safety-number')).toHaveCount(0);
  await warning.getByRole('button', { name: 'Accept new identity' }).click();
  await expect(warning).toHaveCount(0);
  const changed = await compare(admin, label(callee));
  await expect(changed.panel).toContainText('Not verified.');
  expect(changed.number).not.toBe(a.number);
  for (const who of [admin, again]) await who.context.close();
});
