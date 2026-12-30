/// <reference types="vitest/config" />
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';
import { createHash } from 'node:crypto';
import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { hostedWorker } from './hostedWorker';

// Only KY_BRAND=krotri (our private hosted build) selects Krotri; anything else is Ky (ky-ui
// README "Brand"). The alias swaps every import of ky-ui's brand.json and brand-build.json for
// the Krotri pair, so a build ships one profile only. The page title and the install names come
// from the generated brand-build JSON, so a white-label sync (--brand-config) rebrands them too.
const profile = process.env.KY_BRAND === 'krotri' ? 'krotri' : 'ky';
const suffix = profile === 'krotri' ? '-krotri' : '';
const brand = JSON.parse(readFileSync(new URL(`./src/ky-ui/brand-build${suffix}.json`, import.meta.url), 'utf8')).products.kymessage;
const staticBrand = (): Plugin => ({
  name: 'ky-brand',
  transformIndexHtml: html => html.replace(/<title>[^<]*<\/title>/, `<title>${brand.title}</title>`),
  writeBundle({ dir = 'dist' }) {
    const path = join(dir, 'manifest.json');
    writeFileSync(path, JSON.stringify({ ...JSON.parse(readFileSync(path, 'utf8')), ...brand.manifest }, null, 2) + '\n');
    if (suffix) {
      const worker = join(dir, 'sw.js');
      writeFileSync(worker, hostedWorker(readFileSync(worker, 'utf8')));
    }
  },
});

// The hosted build is served with `Integrity-Policy: blocked-destinations=(script)` (web/embed_hosted.go),
// so every script the page loads needs SRI. The hash is of the file as written, after minifying.
// Dynamic imports and the two call workers (src/rtc/workers.inline.ts) are inlined, so
// the one entry script is the only script fetched. The two Wasm modules are fetched, which SRI does
// not cover, so their SHA-384 values are written into the entry script (src/assetPin.ts) first.
const wasmPins = { pqc: '__KY_PIN_PQC__', kycrypto: '__KY_PIN_KYCRYPTO__' };
const hostedSRI = (): Plugin => ({
  name: 'ky-sri',
  apply: 'build',
  generateBundle(_, bundle) {
    const entry = Object.values(bundle).filter((f) => f.type === 'chunk' && f.isEntry);
    if (entry.length !== 1 || entry[0].type !== 'chunk') throw new Error('SRI: expected one entry chunk');
    for (const [name, prefix] of [['PQC', 'pqc-'], ['KYCRYPTO', 'kycrypto_bg-']]) {
      const wasm = Object.values(bundle).filter((f) => f.type === 'asset' && f.fileName.startsWith(`assets/${prefix}`) && f.fileName.endsWith('.wasm'));
      if (wasm.length !== 1 || wasm[0].type !== 'asset') throw new Error(`SRI: expected one ${prefix} wasm`);
      const pin = `sha384-${createHash('sha384').update(wasm[0].source).digest('base64')}`;
      if (!entry[0].code.includes(`__KY_PIN_${name}__`)) throw new Error(`SRI: no pin slot for ${name}`);
      entry[0].code = entry[0].code.replaceAll(`__KY_PIN_${name}__`, pin);
    }
    if (Object.values(bundle).some((f) => f.type === 'chunk' && !f.isEntry)) throw new Error('SRI: hosted build has more than one script');
  },
  writeBundle({ dir = 'dist' }) {
    const path = join(dir, 'index.html');
    const sri = (file: string) => `integrity="sha384-${createHash('sha384').update(readFileSync(join(dir, file))).digest('base64')}"`;
    const html = readFileSync(path, 'utf8')
      .replace(/<script\b[^>]*>/gi, (tag) => {
        const src = /\ssrc="\/([^"]+)"/.exec(tag)?.[1];
        if (!src || tag.includes(' integrity=')) throw new Error(`SRI: unexpected ${tag}`);
        return tag.replace(/>$/, ` ${sri(src)}>`);
      })
      .replace(/<link\b[^>]*rel="stylesheet"[^>]*>/gi, (tag) => {
        const href = /\shref="\/([^"]+)"/.exec(tag)?.[1];
        if (!href || tag.includes(' integrity=')) throw new Error(`SRI: unexpected ${tag}`);
        return tag.replace(/>$/, ` ${sri(href)}>`);
      });
    if (/<link\b[^>]*modulepreload/i.test(html) || (html.match(/ integrity="/g) ?? []).length !== 2) throw new Error('SRI: hosted index.html needs a hash on its script and stylesheet and no preload');
    writeFileSync(path, html);
  },
});

export default defineConfig({
  plugins: [react(), staticBrand(), ...(suffix ? [hostedSRI()] : [])],
  define: { __KY_BRAND__: JSON.stringify(profile), ...(suffix ? { __KY_WASM_PINS__: JSON.stringify(wasmPins) } : {}) },
  resolve: { alias: suffix ? [
      { find: /^(.*\/ky-ui\/brand(?:-build)?)\.json$/, replacement: `$1${suffix}.json` },
      { find: /^\.\/workers$/, replacement: fileURLToPath(new URL('./src/rtc/workers.inline.ts', import.meta.url)) },
    ] : [] },
  server: {
    port: 5173,
    proxy: {
      '/api': { target: 'http://localhost:8080', ws: true },
      '/scim': 'http://localhost:8080',
    },
  },
  // The Krotri build is the hosted binary's web app (web/embed_hosted.go); `npm run build` makes both.
  build: {
    outDir: suffix ? 'hosted/dist' : 'dist',
    emptyOutDir: true,
    // The optional upstream LiveKit chunk is ~617 kB and loads only for SFU calls. The
    // application itself stays below 500 kB; use a 650 kB ceiling for that lazy dependency.
    chunkSizeWarningLimit: 650,
    rollupOptions: {
      output: {
        // Split stable UI dependencies out of the E3 application chunk. The hosted build keeps one
        // entry chunk instead: a dynamic import cannot carry SRI under its Integrity-Policy.
        ...(suffix ? { inlineDynamicImports: true } : {
          manualChunks: {
            react: ['react', 'react-dom/client'],
            'chat-controls': ['@base-ui/react'],
            qrcode: ['qrcode'],
          },
        }),
      },
    },
  },
  test: {
    // Each jsdom worker loads the real crypto cores; bound memory on shared hosts and CI.
    maxWorkers: 2,
    include: ['src/**/*.test.{ts,tsx}'],
    environment: 'jsdom',
    setupFiles: ['src/test-setup.ts'],
  },
});
