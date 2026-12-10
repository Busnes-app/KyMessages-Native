// The hosted build checks the two Wasm modules against SHA-384 values fixed into the entry script
// (vite.config.ts, ky-sri). Integrity-Policy and SRI cover the script, not fetch(). Other builds
// define no pins and load the bytes unchecked, as before.
export type Pins = Record<string, string> | null;

export const builtPins = (): Pins => (typeof __KY_WASM_PINS__ === 'undefined' ? null : __KY_WASM_PINS__);

async function sri(bytes: ArrayBuffer): Promise<string> {
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-384', bytes));
  return `sha384-${btoa(String.fromCharCode(...digest))}`;
}

/** The bytes only if they hash to the pin for name; a pinned build with no pin for it loads nothing. */
export async function checkedAsset(bytes: ArrayBuffer, name: string, pins: Pins = builtPins()): Promise<ArrayBuffer> {
  if (!pins) return bytes;
  if (!pins[name] || (await sri(bytes)) !== pins[name]) throw new Error(`The ${name} module failed its integrity check`);
  return bytes;
}

export async function fetchChecked(url: URL, name: string): Promise<ArrayBuffer> {
  const res = await fetch(url);
  if (!res.ok) throw new Error(`failed to fetch ${name}: ${res.status}`);
  return checkedAsset(await res.arrayBuffer(), name);
}
