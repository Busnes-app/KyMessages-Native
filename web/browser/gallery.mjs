// The brand gallery (ky-launch#11): serves one built web app as static files, then captures the
// sign-in page at light and dark, 390 and 1280 wide, and checks the title, heading and starting
// theme of that build. Only build-time branding shows: the public reads the page makes answer
// "signed out", "no workspace name" and a one-step proof of work; every other /api call is a 503. The real-server
// suite (*.spec.mjs) covers sign-in itself; a hosted binary cannot run outside multi-tenant mode.
//
//   node browser/gallery.mjs ky|krotri <screenshot directory>
//
// Run from web/ after `npm run build` (web/dist is Ky, web/hosted/dist is Krotri).
import { createServer } from 'node:http';
import { createHash } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { extname, join, normalize } from 'node:path';
import { mkdirSync } from 'node:fs';
import { chromium } from '@playwright/test';
import ky from '../src/ky-ui/brand-build.json' with { type: 'json' };
import krotri from '../src/ky-ui/brand-build-krotri.json' with { type: 'json' };

const [profile, shots] = process.argv.slice(2);
if (!['ky', 'krotri'].includes(profile) || !shots) throw new Error('usage: gallery.mjs ky|krotri <dir>');
const build = profile === 'krotri' ? krotri : ky;
const other = profile === 'krotri' ? ky : krotri;
const root = profile === 'krotri' ? 'hosted/dist' : 'dist';
const types = { '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.json': 'application/json', '.png': 'image/png', '.svg': 'image/svg+xml', '.wasm': 'application/wasm', '.woff2': 'font/woff2' };

const server = createServer(async (req, res) => {
  const path = new URL(req.url, 'http://x').pathname;
  const api = {
    '/api/auth/me': { authenticated: false },
    '/api/settings': { app_name: '', chat_url: '' },
    '/api/auth/pow-challenge': { algorithm: 'SHA-256', salt: 'gallery', challenge: createHash('sha256').update('gallery1').digest('hex'), maxnumber: 1, expires_at: 4102444800, signature: 'gallery' },
  }[path];
  if (api) { res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify(api)); return; }
  if (path.startsWith('/api/')) { res.writeHead(503).end(); return; }
  const file = normalize(join(root, path === '/' ? 'index.html' : path));
  const body = await readFile(file.startsWith(root) ? file : '').catch(() => readFile(join(root, 'index.html')));
  res.writeHead(200, { 'Content-Type': types[extname(file)] ?? 'text/html' }).end(body);
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
const origin = `http://127.0.0.1:${server.address().port}`;
mkdirSync(shots, { recursive: true });

let failed = false;
// CI installs Playwright's Chromium; $CHROME picks a local Chrome instead.
const browser = await chromium.launch(process.env.CHROME ? { executablePath: process.env.CHROME } : {});
try {
  for (const colorScheme of ['light', 'dark']) {
    for (const width of [390, 1280]) {
      const page = await browser.newPage({ colorScheme, viewport: { width, height: 900 } });
      await page.goto(origin + '/login');
      await page.locator('h1').first().waitFor();
      const seen = await page.evaluate(() => ({ title: document.title, h1: document.querySelector('h1')?.textContent, theme: document.documentElement.dataset.theme, text: document.body.innerText }));
      const want = { title: build.products.kymessage.title, h1: build.products.kymessage.title, theme: `${profile === 'krotri' ? 'heather' : 'busnes'}-${colorScheme}` };
      const ok = seen.title === want.title && seen.h1 === want.h1 && seen.theme === want.theme && !seen.text.includes(other.products.kymessage.title);
      failed ||= !ok;
      console.log(`${ok ? 'ok  ' : 'FAIL'} ${profile} ${colorScheme}-${width}: ${JSON.stringify({ title: seen.title, h1: seen.h1, theme: seen.theme })}`);
      await page.screenshot({ path: join(shots, `brand-${profile}-signin-${colorScheme}-${width}.png`), fullPage: true });
      await page.close();
    }
  }
} finally {
  await browser.close();
  server.close();
}
process.exit(failed ? 1 : 0);
