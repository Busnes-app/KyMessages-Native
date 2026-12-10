/// <reference types="vite/client" />

/** The build's brand profile, from KY_BRAND in vite.config.ts. */
declare const __KY_BRAND__: 'ky' | 'krotri';

/** SHA-384 SRI of each Wasm module, fixed in by the hosted build (vite.config.ts); undefined elsewhere. */
declare const __KY_WASM_PINS__: Record<string, string> | undefined;
