// The frame worker's send barrier (rotation v2 §1.3, §5.2 test 1): the real frameWorker.ts, loaded
// into this test's global scope, with its messages and transforms driven by hand.
import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { frameKey, openFrame, type WorkerMessage } from './frameCrypto';

type Scope = {
  onmessage: ((e: { data: WorkerMessage; origin?: string }) => void) | null;
  onrtctransform: ((e: { transformer: unknown }) => void) | null;
};
const scope = self as unknown as Scope;

beforeAll(async () => {
  await import('./frameWorker');
});
afterEach(() => vi.restoreAllMocks());

/** One sender transform on the worker: frames written to `push` come out in `out`, or not at all. */
function sender() {
  let push!: (f: { data: ArrayBuffer }) => void;
  const readable = new ReadableStream<{ data: ArrayBuffer }>({ start: (c) => { push = (f) => c.enqueue(f); } });
  const out: ArrayBuffer[] = [];
  const writable = new WritableStream<{ data: ArrayBuffer }>({ write: (f) => { out.push(f.data); } });
  scope.onrtctransform!({ transformer: { readable, writable, options: { side: 'send', peer: 'p', kind: 'audio' } } });
  return { push: (n: number) => push({ data: new Uint8Array([0xf8, n, 1, 2, 3]).buffer }), out };
}

/** Lets the worker's stream run until nothing more happens. */
const drain = async () => { for (let i = 0; i < 20; i++) await new Promise((r) => setTimeout(r, 0)); };

/** Holds the next encryption between the key lookup and its end, until released. */
function holdNextEncrypt() {
  const real = crypto.subtle.encrypt.bind(crypto.subtle);
  let release!: () => void;
  let held!: () => void;
  const started = new Promise<void>((r) => (held = r));
  let once = true;
  vi.spyOn(crypto.subtle, 'encrypt').mockImplementation(async (...args: Parameters<SubtleCrypto['encrypt']>) => {
    if (once) {
      once = false;
      held();
      await new Promise<void>((r) => (release = r));
    }
    return real(...args);
  });
  return { started, release: () => release() };
}

async function opensUnder(raw: Uint8Array, data: ArrayBuffer): Promise<boolean> {
  const key = await frameKey(raw);
  return (await openFrame(() => key, data, 1)) !== undefined;
}

describe('frame worker send barrier (§1.3)', () => {
  const oldRaw = new Uint8Array(32).fill(1);
  const newRaw = new Uint8Array(32).fill(2);

  it('drops a frame still being encrypted when suspend arrives, so nothing under the old key leaves after the cut', async () => {
    scope.onmessage!({ data: { op: 'send', index: 1, key: await frameKey(oldRaw) } });
    const s = sender();
    // Control: with no cut, a held frame goes out under the key it looked up.
    let gate = holdNextEncrypt();
    s.push(0);
    await gate.started;
    gate.release();
    await drain();
    expect(s.out).toHaveLength(1);
    expect(await opensUnder(oldRaw, s.out[0])).toBe(true);
    vi.restoreAllMocks();

    // The departure: a frame has looked up the old key and is mid-encryption when suspend lands.
    gate = holdNextEncrypt();
    s.push(1);
    await gate.started;
    const atA = performance.now();
    scope.onmessage!({ data: { op: 'suspend' } }); // the page's post, handled by the worker (B)
    const bMinusA = performance.now() - atA;
    gate.release();
    s.push(2);
    await drain();
    // Neither the in-flight frame nor any later one left the worker.
    expect(s.out).toHaveLength(1);
    expect(bMinusA).toBeLessThanOrEqual(50);

    // Only the replacement key starts sending again.
    scope.onmessage!({ data: { op: 'send', index: 17, key: await frameKey(newRaw) } });
    s.push(3);
    await drain();
    expect(s.out).toHaveLength(2);
    expect(await opensUnder(newRaw, s.out[1])).toBe(true);
    expect(await opensUnder(oldRaw, s.out[1])).toBe(false);
  });

  it('drops a frame still being encrypted under a key that was replaced meanwhile', async () => {
    scope.onmessage!({ data: { op: 'send', index: 1, key: await frameKey(oldRaw) } });
    const s = sender();
    const gate = holdNextEncrypt();
    s.push(0);
    await gate.started;
    scope.onmessage!({ data: { op: 'send', index: 17, key: await frameKey(newRaw) } });
    gate.release();
    s.push(1);
    await drain();
    expect(s.out).toHaveLength(1);
    expect(await opensUnder(newRaw, s.out[0])).toBe(true);
  });
});

describe('frame worker pipes', () => {
  // The worker cannot see the link, so every pipe that breaks is reported with its link: the
  // page decides (CallFrames.pipeBroke). Here the cipher itself throws, which breaks the pipe.
  it('reports a broken pipe once, with its peer, kind, side and link', async () => {
    const posted: unknown[] = [];
    vi.spyOn(self as unknown as { postMessage: (m: unknown) => void }, 'postMessage').mockImplementation((m) => { posted.push(m); });
    scope.onmessage!({ data: { op: 'send', index: 1, key: await frameKey(new Uint8Array(32).fill(1)) } });
    vi.spyOn(crypto.subtle, 'encrypt').mockRejectedValue(new Error('key unusable'));
    let push!: (f: { data: ArrayBuffer }) => void;
    const readable = new ReadableStream<{ data: ArrayBuffer }>({ start: (c) => { push = (f) => c.enqueue(f); } });
    scope.onrtctransform!({ transformer: { readable, writable: new WritableStream(), options: { side: 'send', peer: 'p', kind: 'video', link: 7 } } });
    push({ data: new Uint8Array([0xf8, 1, 1, 2, 3]).buffer });
    push({ data: new Uint8Array([0xf8, 2, 1, 2, 3]).buffer });
    await drain();
    expect(posted).toEqual([{ pipe: { peer: 'p', kind: 'video', side: 'send', link: 7 } }]);
  });
});
