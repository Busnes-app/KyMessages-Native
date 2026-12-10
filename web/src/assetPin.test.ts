import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { checkedAsset } from './assetPin';
import { loadCrypto } from './crypto';
import { loadPQC, PQCUnavailable, pqcRunning } from './pqc';

afterEach(() => vi.unstubAllGlobals());

const pin = (b: Uint8Array) => `sha384-${createHash('sha384').update(b).digest('base64')}`;
const pqcWasm = readFileSync('src/pqc/pqc.wasm');
const cryptoWasm = readFileSync('src/crypto/pkg/kycrypto_bg.wasm');
const tamper = (b: Uint8Array) => { const t = new Uint8Array(b); t[t.length - 1] ^= 1; return t; };
const serve = (bytes: Uint8Array) => vi.stubGlobal('fetch', async () => new Response(bytes, { headers: { 'Content-Type': 'application/wasm' } }));
const pins = () => vi.stubGlobal('__KY_WASM_PINS__', { pqc: pin(pqcWasm), kycrypto: pin(cryptoWasm) });

describe('pinned Wasm (hosted build)', () => {
  it('checkedAsset passes matching bytes and refuses tampered, unpinned or any bytes without a pin', async () => {
    const b = new Uint8Array([1, 2, 3]);
    const p = { x: pin(b) };
    await expect(checkedAsset(b.buffer, 'x', p)).resolves.toBe(b.buffer);
    await expect(checkedAsset(tamper(b).buffer, 'x', p)).rejects.toThrow('integrity');
    await expect(checkedAsset(b.buffer, 'y', p)).rejects.toThrow('integrity');
    await expect(checkedAsset(b.buffer, 'x', null)).resolves.toBe(b.buffer); // builds without pins
  });

  it('a tampered pqc.wasm leaves the module unavailable (locked); the real one loads', async () => {
    pins();
    serve(tamper(pqcWasm));
    await expect(loadPQC()).rejects.toBeInstanceOf(PQCUnavailable);
    expect(pqcRunning()).toBe(false);
    serve(pqcWasm);
    await loadPQC();
    expect(pqcRunning()).toBe(true);
  });

  it('a tampered kycrypto_bg.wasm is refused, then the real one loads', async () => {
    pins();
    serve(tamper(cryptoWasm));
    await expect(loadCrypto()).rejects.toThrow('integrity');
    serve(cryptoWasm);
    await loadCrypto();
  });
});
