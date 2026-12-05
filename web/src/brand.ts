// Display names, from ky-ui's brand.json (brand-krotri.json when vite.config.ts selects Krotri).
// The server's app_name (an admin's workspace name, else this same product name) wins where it
// is known; KyMessages stays the code name.
import brand from './ky-ui/brand.json';

/** The build's profile: 'krotri' only when vite.config.ts selected it from KY_BRAND. */
export const profile = __KY_BRAND__;

export const names = {
  chat: brand.products.kymessage.name,
  account: brand.products.kyidentity.name,
};
