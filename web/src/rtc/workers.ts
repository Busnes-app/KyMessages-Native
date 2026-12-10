// The call-encryption workers, loaded as files. The hosted build swaps in workers.inline.ts.
export const frameWorker = (): Worker => new Worker(new URL('./frameWorker.ts', import.meta.url), { type: 'module' });
export const sfuWorker = (): Worker => new Worker(new URL('./sfuWorker.ts', import.meta.url), { type: 'module' });
