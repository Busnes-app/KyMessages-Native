/// <reference types="vitest/config" />
import { defineConfig, type Plugin } from 'vite';
import react from '@vitejs/plugin-react';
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

export default defineConfig({
  plugins: [react(), staticBrand()],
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
        // Split stable UI dependencies out of the E3 application chunk.
        manualChunks: {
          react: ['react', 'react-dom/client'],
          'chat-controls': ['@base-ui/react'],
          qrcode: ['qrcode'],
        },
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
