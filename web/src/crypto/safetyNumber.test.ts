import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { beforeAll, describe, expect, it } from 'vitest';
import { loadPQCFrom, pqcCall } from '../pqc';
import { safetyNumber } from './safetyNumber';

// The frozen vectors of the pinned ky-primitives module (kt/testdata/safety-number.json),
// through the same WebAssembly build the browser loads.
interface Case { note: string; app: string; a: string; b: string; digits?: string }
const shared = execFileSync('go', ['list', '-m', '-f', '{{.Dir}}', 'github.com/Busnes-app/ky-primitives'], { cwd: '..', encoding: 'utf8' }).trim();
const vectors = JSON.parse(readFileSync(join(shared, 'kt/testdata/safety-number.json'), 'utf8')) as { numbers: Case[]; invalid: Case[] };

beforeAll(async () => {
  await loadPQCFrom(readFileSync('src/pqc/pqc.wasm'));
});

describe('safetyNumber (KM-2 H3, ky-primitives kt v1)', () => {
  it('gives every shared vector, from either side', () => {
    expect(vectors.numbers.length).toBeGreaterThanOrEqual(6);
    for (const c of vectors.numbers) {
      expect(pqcCall('safetyNumber', c.app, c.a, c.b), c.note).toBe(c.digits);
      expect(pqcCall('safetyNumber', c.app, c.b, c.a), c.note).toBe(c.digits);
    }
  });

  it('refuses every invalid vector', () => {
    expect(vectors.invalid.length).toBeGreaterThanOrEqual(8);
    for (const c of vectors.invalid) expect(() => pqcCall('safetyNumber', c.app, c.a, c.b), c.note).toThrow(/safety number needs/);
  });

  it('is the kymessages number', async () => {
    for (const c of vectors.numbers.filter((v) => v.app === 'kymessages')) {
      expect(await safetyNumber(c.a, c.b), c.note).toBe(c.digits);
      expect(await safetyNumber(c.b, c.a), c.note).toBe(c.digits);
    }
  });
});
