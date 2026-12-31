import { createServer } from 'node:http';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawn, spawnSync } from 'node:child_process';
import { generateKeyPairSync, randomUUID, sign } from 'node:crypto';

// Usage: node browser/server.mjs [port] [captcha provider] [suite]. Defaults: 5391, none, no SSO.
const [port = '5391', captcha = 'none', mode] = process.argv.slice(2);

// Always own disposable data. Never reuse a running development/production server.
const dir = await mkdtemp(join(tmpdir(), 'ky-browser-'));
const binary = fileURLToPath(new URL('../../.browser/server', import.meta.url));
const env = {
  PATH: process.env.PATH,
  KY_APP_URL: `http://127.0.0.1:${port}`,
  KY_HOST: '127.0.0.1', KY_PORT: port, KY_DB_DRIVER: 'sqlite',
  KY_DATA_DIR: join(dir, 'data'), KY_BACKUP_DIR: join(dir, 'backups'),
  KY_ADMIN_PASSWORD: 'BrowserInitial123!', KY_CAPTCHA_PROVIDER: captcha,
  // Disposable, like the passwords: chat-pickers.spec.mjs adds teammates through SCIM.
  KY_SCIM_TOKEN: 'browser-regression-scim-token',
  // A throwaway server reaches no push relay, whatever the host shell sets.
  KY_PUSH_ENABLED: 'false', PUSH_RELAY_URL: '', APNS_RELAY_URL: '',
};
// calls.spec.mjs's SFU call: a LiveKit server with the fixture key below (`--keys 'browserkey: …'`), when
// the run has one (CI starts it).
if (process.env.KY_BROWSER_LIVEKIT_URL) {
  Object.assign(env, { KY_LIVEKIT_URL: process.env.KY_BROWSER_LIVEKIT_URL, KY_LIVEKIT_API_KEY: 'browserkey', KY_LIVEKIT_API_SECRET: 'browser-livekit-fixture-secret-0123456789' });
}
// A disposable IdP exposes the same discovery and authenticated domain endpoints as KyIdentity.
const issuerPort = Number(port) + 1;
const issuer = `http://127.0.0.1:${issuerPort}`;
let idp;
if (mode === 'suite') {
  Object.assign(env, { KY_KYIDENTITY_ISSUER: issuer, KY_KYIDENTITY_CLIENT_ID: 'browser', KY_KYIDENTITY_SECRET: 'browser-fixture-secret' });
  let domainMode = 'configured';
  let sid = ''; // of the next sign-in; none given: random
  let person = ''; // who is signed in there; nobody: /authorize only shows its login hint
  const codes = new Map();
  const { privateKey, publicKey } = generateKeyPairSync('rsa', { modulusLength: 2048 });
  const jwt = (typ, claims) => {
    const now = Math.floor(Date.now() / 1000);
    const body = [{ alg: 'RS256', kid: 'browser', typ }, { iss: issuer, aud: 'browser', iat: now, exp: now + 120, ...claims }].map((part) => Buffer.from(JSON.stringify(part)).toString('base64url')).join('.');
    return `${body}.${sign('sha256', Buffer.from(body), privateKey).toString('base64url')}`;
  };
  idp = createServer(async (req, res) => {
    const url = new URL(req.url, issuer);
    if (req.method === 'POST' && url.pathname === '/fixture/domains') {
      domainMode = url.searchParams.get('mode');
      return res.writeHead(204).end();
    }
    if (req.method === 'POST' && url.pathname === '/fixture/person') {
      person = url.searchParams.get('name');
      sid = url.searchParams.get('sid') ?? '';
      return res.writeHead(204).end();
    }
    // Ends every sign-in of a person, as KyIdentity does: ?name=, and the token's other claims as JSON.
    if (req.method === 'POST' && url.pathname === '/fixture/logout') {
      const token = jwt('logout+jwt', { sub: `sub-${url.searchParams.get('name')}`, jti: randomUUID(), events: { 'http://schemas.openid.net/event/backchannel-logout': {} }, ...JSON.parse(url.searchParams.get('claims')) });
      const answer = await fetch(`http://127.0.0.1:${port}/api/sso/kyidentity/logout`, { method: 'POST', body: new URLSearchParams({ logout_token: token }) });
      return res.writeHead(answer.status).end();
    }
    const json = (body) => {
      res.setHeader('Content-Type', 'application/json');
      res.end(JSON.stringify(body));
    };
    if (url.pathname === '/.well-known/openid-configuration') {
      return json({ issuer, authorization_endpoint: `${issuer}/authorize`, token_endpoint: `${issuer}/token`, jwks_uri: `${issuer}/keys`, id_token_signing_alg_values_supported: ['RS256'] });
    }
    if (url.pathname === '/api/suite/email-domains' && !url.search && req.headers.authorization === `Basic ${Buffer.from('browser:browser-fixture-secret').toString('base64')}`) {
      if (domainMode === 'unavailable') return res.writeHead(404).end();
      return json({ domains: domainMode === 'empty' ? [] : ['suite.test'] });
    }
    if (url.pathname === '/keys') return json({ keys: [{ ...publicKey.export({ format: 'jwk' }), kid: 'browser', alg: 'RS256', use: 'sig' }] });
    if (url.pathname === '/token') {
      let form = '';
      for await (const chunk of req) form += chunk;
      const code = new URLSearchParams(form).get('code');
      const claims = codes.get(code);
      codes.delete(code);
      return claims ? json({ access_token: 'unused', token_type: 'Bearer', id_token: jwt('JWT', claims) }) : res.writeHead(400).end();
    }
    if (url.pathname === '/authorize' && person) {
      const code = randomUUID();
      codes.set(code, { sub: `sub-${person}`, preferred_username: person, sid: sid || randomUUID(), auth_time: Math.floor(Date.now() / 1000), nonce: url.searchParams.get('nonce') });
      const back = new URL(url.searchParams.get('redirect_uri'));
      back.searchParams.set('code', code);
      back.searchParams.set('state', url.searchParams.get('state'));
      return res.writeHead(302, { Location: back.href }).end();
    }
    if (url.pathname === '/authorize') {
      res.setHeader('Content-Type', 'text/plain');
      return res.end(`KyIdentity fixture: ${url.searchParams.get('login_hint')}`);
    }
    res.writeHead(404).end();
  });
  await new Promise((resolve, reject) => idp.once('error', reject).listen(issuerPort, '127.0.0.1', resolve));
}
// Seven local accounts (the same rows the empty-database bootstrap makes), so calls.spec.mjs
// can call between two people and have a third join, and the specs that need one have their own:
// export, two-factor, e2ee-device-reset (resetter), e2ee-store-signout and unsent (leaver). Disposable passwords, replaced by globalSetup.
for (const [username, password] of [['admin', 'BrowserInitial123!'], ['callee', 'CalleeInitial123!'], ['third', 'ThirdInitial123!'], ['exporter', 'ExporterInitial123!'], ['twofactor', 'TwofactorInitial123!'], ['resetter', 'ResetterInitial123!'], ['leaver', 'LeaverInitial123!']]) {
  const made = spawnSync(binary, ['init-admin', '-username', username], { cwd: dir, env, input: `${password}\n`, stdio: ['pipe', 'inherit', 'inherit'] });
  if (made.status !== 0) { await rm(dir, { recursive: true, force: true }); process.exit(1); }
}
const server = spawn(binary, [], { cwd: dir, env, stdio: 'inherit' });
for (const signal of ['SIGTERM', 'SIGINT']) process.on(signal, () => server.kill('SIGTERM'));
server.on('error', async error => { idp?.close(); console.error(error.message); await rm(dir, { recursive: true, force: true }); process.exit(1); });
server.on('exit', async code => { idp?.close(); await rm(dir, { recursive: true, force: true }); process.exit(code ?? 1); });
