// Display names and workspace title fallback, from ky-ui's brand.json (brand-krotri.json when
// vite.config.ts selects Krotri). The server's app_name (an admin's workspace name, else this
// same product name) wins where it is known; KyMessages stays the code name.
import brand from './ky-ui/brand.json';

/** The build's profile: 'krotri' only when vite.config.ts selected it from KY_BRAND. */
export const profile = __KY_BRAND__;

export const names = {
  chat: brand.products.kymessage.name,
  account: brand.products.kyidentity.name,
};

/** The About line from the active brand profile. */
export const brandLine = brand.strings.technologyLine;

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/**
 * Returns the human workspace title for the sidebar header and empty-state title bar.
 * Rejects empty values, "default", raw tenant IDs, and UUIDs, falling back to the
 * configured app name or the build's product name.
 */
export function workspaceTitle(
  tenantName?: string | null,
  tenantId?: string | null,
  appName?: string | null,
): string {
  const fallback = (appName || '').trim() || names.chat;
  const trimmed = (tenantName || '').trim();
  if (!trimmed) return fallback;
  const lower = trimmed.toLowerCase();
  if (lower === 'default' || UUID_RE.test(trimmed)) return fallback;
  const id = (tenantId || '').trim();
  if (id && lower === id.toLowerCase()) return fallback;
  return trimmed;
}

/** What a browser user trusts, said once in Preferences (owner decision 2026-12-27). */
export const TRUST_TEXT = [brand.strings.browserTrustLine, brand.strings.phoneAppsLine, brand.strings.phoneSignInLine].filter(Boolean).join(' ');
