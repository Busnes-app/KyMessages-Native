// The end-to-end encryption core (web/crypto, vodozemac compiled to WebAssembly). Call
// loadCrypto() once before using any export; it is idempotent.
import { fetchChecked } from '../assetPin';
import init, { initSync } from './pkg/kycrypto.js';

export {
  Account,
  Session,
  GroupSession,
  InboundGroupSession,
  verifyEd25519,
} from './pkg/kycrypto.js';

let loading: Promise<unknown> | undefined;

// Idempotent once it succeeds; a failed load (offline start, a swapped asset) is retried by the
// next call instead of being cached until a reload.
export function loadCrypto(): Promise<unknown> {
  loading ??= fetchChecked(new URL('./pkg/kycrypto_bg.wasm', import.meta.url), 'kycrypto').then((bytes) => init({ module_or_path: bytes })).catch((e: unknown) => {
    loading = undefined;
    throw e;
  });
  return loading;
}

// Tests run in Node, where the module is read from disk instead of fetched.
export function loadCryptoSync(bytes: BufferSource): void {
  initSync({ module: bytes });
}
