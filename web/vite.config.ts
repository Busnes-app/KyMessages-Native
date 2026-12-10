/// <reference types="vitest/config" />
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';
import { createHash } from 'node:crypto';
import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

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
  },
});

// The hosted build is served with `Integrity-Policy: blocked-destinations=(script)` (web/embed_hosted.go),
// so every script the page loads needs SRI. The hash is of the file as written, after minifying;
// dynamic imports are inlined below, so the one entry script is the only one fetched.
const hostedSRI = (): Plugin => ({
  name: 'ky-sri',
  apply: 'build',
  writeBundle({ dir = 'dist' }) {
    const path = join(dir, 'index.html');
    const html = readFileSync(path, 'utf8').replace(/<script\b[^>]*>/gi, (tag) => {
      const src = /\ssrc="\/([^"]+)"/.exec(tag)?.[1];
      if (!src || tag.includes(' integrity=')) throw new Error(`SRI: unexpected ${tag}`);
      return tag.replace(/>$/, ` integrity="sha384-${createHash('sha384').update(readFileSync(join(dir, src))).digest('base64')}">`);
    });
    if (/<link\b[^>]*modulepreload/i.test(html) || !html.includes(' integrity="')) throw new Error('SRI: hosted index.html has a preload or no script hash');
    writeFileSync(path, html);
  },
});

export default defineConfig({
  plugins: [react(), staticBrand(), ...(suffix ? [hostedSRI()] : [])],
  define: { __KY_BRAND__: JSON.stringify(profile) },
  resolve: { alias: suffix ? [{ find: /^(.*\/ky-ui\/brand(?:-build)?)\.json$/, replacement: `$1${suffix}.json` }] : [] },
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
