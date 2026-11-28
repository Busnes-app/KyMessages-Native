// E6: a real call between two people in two browser processes, frame-encrypted end to end.
// Each browser makes or verifies its own E3 identity through the real screens; the call key goes
// only over Olm on the `e2ee_key` signal. With those signals dropped on the wire, no video decodes:
// what the server relays is ciphertext, and a receiver plays nothing it cannot open.
import { test, expect } from '@playwright/test';
import { ensureEncryption } from './identity.mjs';

const PEOPLE = { admin: 'BrowserUpdated456!', callee: 'CalleeUpdated456!' };

async function login(page, username) {
  await page.goto('/');
  let r = await page.request.post('/api/auth/login', { data: { username, password: PEOPLE[username] } });
  for (let i = 0; i < 3 && r.status() === 429; i++) {
    await page.waitForTimeout(1000 * (Number(r.headers()['retry-after']) || 20));
    r = await page.request.post('/api/auth/login', { data: { username, password: PEOPLE[username] } });
  }
  expect(r.ok()).toBe(true);
  await page.goto('/');
}

async function openRoom(page, name) {
  await expect(page.getByRole('region', { name: 'Conversation' })).toBeVisible();
  await page.getByRole('complementary', { name: 'Workspace and conversations' }).locator('.chat-room-btn', { hasText: name }).first().click();
}

async function person(browserType, browserName, username) {
  const browser = await browserType.launch(browserName === 'firefox'
    ? { firefoxUserPrefs: { 'media.navigator.streams.fake': true, 'media.navigator.permission.disabled': true, 'media.peerconnection.ice.obfuscate_host_addresses': false } }
    : { args: ['--use-fake-device-for-media-stream', '--use-fake-ui-for-media-stream', '--disable-features=WebRtcHideLocalIpsWithMdns'] });
  const context = await browser.newContext({
    baseURL: test.info().project.use.baseURL,
    viewport: { width: 1280, height: 900 },
    ...(browserName === 'chromium' ? { permissions: ['camera', 'microphone'] } : {}),
  });
  // A screen to share without a picker: an animated canvas (headless browsers have none).
  await context.addInitScript(() => {
    navigator.mediaDevices.getDisplayMedia = async () => {
      const c = Object.assign(document.createElement('canvas'), { width: 640, height: 360 });
      const g = c.getContext('2d');
      let n = 0;
      setInterval(() => { g.fillStyle = `hsl(${(n += 7) % 360} 70% 50%)`; g.fillRect(0, 0, 640, 360); }, 50);
      return c.captureStream(15);
    };
  });
  const page = await context.newPage();
  await login(page, username);
  await ensureEncryption(page);
  return { browser, context, page };
}

// Whether a remote participant's camera video has decoded frames (it cannot without its key).
// Screens are left out: one's own shared screen is shown unmirrored.
const remoteVideoDecodes = (page) => page.evaluate(() =>
  [...document.querySelectorAll('.ky-call-tile:not(.is-screen) video.ky-call-video:not(.is-mirrored)')].some((v) => v.videoWidth > 0 && v.currentTime > 0));

// The camera as one solid colour, so a receiver can tell decrypted video from ciphertext
// decoded as noise (VP8's clear header lets a decoder show frames from either).
const PAINT = [230, 40, 200];
const paintCamera = (context) => context.addInitScript((rgb) => {
  const real = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
  navigator.mediaDevices.getUserMedia = async (c) => {
    const audio = c?.audio ? await real({ audio: c.audio }) : new MediaStream();
    if (!c?.video) return audio;
    const canvas = Object.assign(document.createElement('canvas'), { width: 320, height: 240 });
    const g = canvas.getContext('2d');
    let n = 0;
    setInterval(() => {
      g.fillStyle = `rgb(${rgb})`;
      g.fillRect(0, 0, 320, 240);
      g.fillStyle = '#000';
      g.fillRect((n += 4) % 300, 0, 8, 8); // keeps frames coming
    }, 50);
    return new MediaStream([...audio.getTracks(), ...canvas.captureStream(15).getVideoTracks()]);
  };
}, PAINT.join(','));

// Whether a remote camera tile shows the painted colour at its centre.
const remoteVideoPainted = (page) => page.evaluate((rgb) =>
  [...document.querySelectorAll('.ky-call-tile:not(.is-screen) video.ky-call-video:not(.is-mirrored)')].some((v) => {
    if (!v.videoWidth) return false;
    const c = Object.assign(document.createElement('canvas'), { width: v.videoWidth, height: v.videoHeight });
    const g = c.getContext('2d');
    g.drawImage(v, 0, 0);
    const px = g.getImageData(c.width >> 1, c.height >> 1, 1, 1).data;
    return rgb.every((x, i) => Math.abs(px[i] - x) < 40);
  }), PAINT);

const screenDecodes = (page) => page.evaluate(() =>
  [...document.querySelectorAll('.ky-call-tile.is-screen video')].some((v) => v.videoWidth > 0 && v.currentTime > 0));

async function call(browserType, browserName, dropKeys, join = 'video', paint = false) {
  const a = await person(browserType, browserName, 'admin');
  const b = await person(browserType, browserName, 'callee');
  try {
    if (paint) await paintCamera(a.context);
    if (dropKeys) {
      // A server that withholds call keys: the callee's socket loses every e2ee_key frame, both ways.
      await b.context.addInitScript(() => {
        const keep = (data) => typeof data !== 'string' || !data.includes('"e2ee_key"');
        const send = WebSocket.prototype.send;
        WebSocket.prototype.send = function (data) { if (keep(data)) send.call(this, data); };
        const desc = Object.getOwnPropertyDescriptor(WebSocket.prototype, 'onmessage');
        Object.defineProperty(WebSocket.prototype, 'onmessage', {
          set(fn) { desc.set.call(this, fn && ((e) => { if (keep(e.data)) fn.call(this, e); })); },
          get() { return desc.get.call(this); },
        });
      });
    }
    const users = await (await a.page.request.get('/api/v1/users')).json();
    const callee = (users.users ?? users).find((u) => u.username === 'callee');
    const csrf = (await a.context.cookies()).find((c) => c.name === 'ky_csrf')?.value;
    const name = `E6 call ${test.info().project.name} ${dropKeys ? 'withheld' : 'keyed'} ${join}`;
    const created = await a.page.request.post('/api/v1/rooms', { headers: { 'X-CSRF-Token': csrf }, data: { kind: 'channel', name, member_ids: [callee.id] } });
    expect(created.ok(), await created.text()).toBe(true);

    for (const p of [a.page, b.page]) {
      await p.reload();
      await openRoom(p, name);
    }
    await a.page.getByRole('button', { name: 'Video call', exact: true }).click();
    await expect(a.page.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted', { timeout: 15_000 });
    await b.page.getByRole('button', { name: join === 'video' ? /^Join video call/ : /^Join audio call/ }).click();
    await expect(b.page.locator('.ky-call-encryption')).toHaveText('End-to-end encrypted', { timeout: 15_000 });
    return { a, b };
  } catch (e) {
    await a.browser.close();
    await b.browser.close();
    throw e;
  }
}

test.describe('end-to-end encrypted calls', () => {
  test.beforeEach(() => {
    // One Chromium and one Firefox run: each makes two identities and two browsers.
    test.skip(!['light-1280', 'firefox-light-1280'].includes(test.info().project.name));
    test.setTimeout(150_000);
  });

  test('two people see and hear each other through frame encryption', async ({ playwright, browserName }) => {
    const { a, b } = await call(playwright[browserName], browserName, false);
    try {
      await expect.poll(() => remoteVideoDecodes(a.page), { timeout: 30_000 }).toBe(true);
      await expect.poll(() => remoteVideoDecodes(b.page), { timeout: 30_000 }).toBe(true);
      // A shared screen adds a transceiver the callee only meets in a renegotiation offer.
      await a.page.getByRole('button', { name: 'Share', exact: true }).click();
      await expect.poll(() => screenDecodes(b.page), { timeout: 30_000 }).toBe(true);
    } finally {
      await a.browser.close();
      await b.browser.close();
    }
  });

  // Peer IDs are time-ordered, so the callee, who joins second, answers: the caller's video
  // arrives on a transceiver the callee only gets from the offer.
  test('an audio-only answerer sees the caller\'s video', async ({ playwright, browserName }) => {
    const { a, b } = await call(playwright[browserName], browserName, false, 'audio', true);
    try {
      await expect.poll(() => remoteVideoPainted(b.page), { timeout: 30_000 }).toBe(true);
      // The callee really sends no video.
      expect(await remoteVideoDecodes(a.page)).toBe(false);
    } finally {
      await a.browser.close();
      await b.browser.close();
    }
  });

  test('without the Olm call keys no video decodes', async ({ playwright, browserName }) => {
    const { a, b } = await call(playwright[browserName], browserName, true);
    try {
      // The media path is up (the remote track is live), but nothing opens on either side.
      await expect(a.page.locator('.ky-call-tile:not(.is-screen) video.ky-call-video:not(.is-mirrored)')).toHaveCount(1, { timeout: 30_000 });
      await a.page.getByRole('button', { name: 'Share', exact: true }).click();
      await expect(b.page.locator('.ky-call-tile.is-screen video')).toHaveCount(1, { timeout: 30_000 });
      await a.page.waitForTimeout(8_000);
      expect(await remoteVideoDecodes(a.page)).toBe(false);
      expect(await remoteVideoDecodes(b.page)).toBe(false);
      expect(await screenDecodes(b.page)).toBe(false);
    } finally {
      await a.browser.close();
      await b.browser.close();
    }
  });
});
