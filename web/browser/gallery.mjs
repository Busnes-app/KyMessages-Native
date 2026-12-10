// The brand gallery (ky-launch#11): serves one built web app as static files, then captures the
// sign-in page at light and dark, 390 and 1280 wide, and checks the title, heading and starting
// theme of that build, and its legal footer (operator line from the brand profile on one line at
// the bottom, EULA and Privacy links in Krotri only, no server address field). It also captures
// a signed-in member's Preferences page (the "About" view) with the same footer checks. Only build-time branding shows: the public reads the page makes answer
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
  // The hosted binary's header (web/embed.go): the page runs only if its script's SRI is right.
  const headers = profile === 'krotri' ? { 'Integrity-Policy': 'blocked-destinations=(script)' } : {};
  res.writeHead(200, { 'Content-Type': types[extname(file)] ?? 'text/html', ...headers }).end(body);
});
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
const origin = `http://127.0.0.1:${server.address().port}`;
mkdirSync(shots, { recursive: true });

// The footer as checkFooter finds it on the page; null when it passes.
async function footerProblem(page) {
  const f = await page.evaluate(() => {
    const footer = document.querySelector('.ky-legal-footer');
    const line = footer?.querySelector('.ky-legal-line');
    if (!footer || !line) return { missing: true };
    const range = document.createRange();
    range.selectNodeContents(line);
    const box = footer.getBoundingClientRect();
    return {
      text: line.textContent,
      lines: range.getClientRects().length,
      clipped: line.scrollWidth > line.clientWidth || line.scrollHeight > line.clientHeight,
      links: [...footer.querySelectorAll('a')].map((a) => [a.textContent, a.getAttribute('href'), a.target, a.rel]),
      // In an app shell the footer is the last child of the main column, never under the sidebar.
      shellOk: !document.querySelector('.ky-app') || (() => {
        const side = document.querySelector('.ky-sidebar').getBoundingClientRect();
        return footer.matches('.ky-content > .ky-legal-footer:last-child')
          && (innerWidth > 720 ? box.left >= side.right - 1 : box.top >= side.bottom - 1);
      })(),
      notice: footer.querySelector('[role="note"]')?.textContent ?? null,
      gapBelow: document.documentElement.scrollHeight - (box.bottom + scrollY),
      atBottom: box.bottom + scrollY >= innerHeight - 24,
      serverField: [...document.querySelectorAll('input, label')].some((n) => /server|address/i.test(`${n.getAttribute('placeholder') ?? ''} ${n.textContent} ${n.getAttribute('name') ?? ''}`) && !/email/i.test(`${n.textContent} ${n.getAttribute('type') ?? ''}`)),
    };
  });
  const links = build.legal ? [['EULA', build.legal.eula, '_blank', 'noopener noreferrer'], ['Privacy Policy', build.legal.privacy, '_blank', 'noopener noreferrer']] : [];
  if (f.missing) return 'no footer';
  if (f.text !== build.strings.operatorLine) return `line ${JSON.stringify(f.text)}`;
  if (f.lines !== 1 || f.clipped) return `line wraps or clips (${f.lines} lines)`;
  if (JSON.stringify(f.links) !== JSON.stringify(links)) return `links ${JSON.stringify(f.links)}`;
  if (!f.atBottom || f.gapBelow > 24) return `not at the bottom (gap ${f.gapBelow})`;
  if (!f.shellOk) return 'footer is not the last child of the main column';
  // Krotri's pages that handle keys say the code is not verified; the Ky build says nothing.
  const notice = build.legal ? `Code not verified: you're trusting ${build.suite}'s server for this page.` : null;
  if (f.notice !== notice) return `notice ${JSON.stringify(f.notice)}`;
  if (f.serverField) return 'a server address field shows';
  return null;
}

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
      const footer = await footerProblem(page);
      const ok = seen.title === want.title && seen.h1 === want.h1 && seen.theme === want.theme && !seen.text.includes(other.products.kymessage.title) && !footer;
      failed ||= !ok;
      console.log(`${ok ? 'ok  ' : 'FAIL'} ${profile} ${colorScheme}-${width}: ${JSON.stringify({ title: seen.title, h1: seen.h1, theme: seen.theme, footer: footer ?? 'ok' })}`);
      await page.screenshot({ path: join(shots, `brand-${profile}-signin-${colorScheme}-${width}.png`), fullPage: true });
      await page.close();

      // Signed in as a member: Settings opens Preferences, the "About" view.
      const about = await browser.newPage({ colorScheme, viewport: { width, height: 900 } });
      const member = { id: 'u_gallery', username: 'gallery', display_name: 'Gallery Member', role: 'member', must_change_password: false };
      await about.route('**/api/auth/me', (r) => r.fulfill({ json: { authenticated: true, user: member } }));
      await about.route('**/api/v1/bootstrap', (r) => r.fulfill({ json: { user: member, tenant: { id: 't_gallery' }, rooms: [] } }));
      await about.goto(origin + '/');
      const settings = about.getByRole('button', { name: 'Settings', exact: true }).first();
      const menu = about.getByRole('button', { name: 'Open room list' }).first();
      await settings.or(menu).first().waitFor();
      if (!(await settings.isVisible())) await menu.click();
      await settings.click();
      await about.getByRole('heading', { name: 'Preferences' }).waitFor();
      const aboutFooter = await footerProblem(about);
      failed ||= !!aboutFooter;
      console.log(`${aboutFooter ? 'FAIL' : 'ok  '} ${profile} about ${colorScheme}-${width}: ${aboutFooter ?? 'footer ok'}`);
      await about.screenshot({ path: join(shots, `brand-${profile}-about-${colorScheme}-${width}.png`), fullPage: true });
      await about.close();
    }
  }
} finally {
  await browser.close();
  server.close();
}
process.exit(failed ? 1 : 0);
