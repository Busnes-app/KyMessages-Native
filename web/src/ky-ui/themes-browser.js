// Generated from ky-ui themes.js; refresh with sync-consumers.mjs.
window.kyThemes = (() => {
'use strict';
// Suite theme catalog: fourteen halves in seven light/dark pairs (six pairs per brand build:
// Busnes for Ky builds, Heather for Krotri builds, plus five shared pairs). IDs and names
// are saved by products; never rename one. A renamed half keeps its old name as an alias.
// Busnes values live only in tokens.css. Nord keeps its base CSS colours: sidebar = panel,
// glow = transparent, the base button text fallback and its own status colours. Forest's
// success is teal, because the shared green sits too close to its green accent. Damson's
// danger is vermilion, because the shared crimson sits too close to its berry accent.
const SYSTEM_THEME = Object.freeze({ id: 'system', name: 'Match system', scheme: 'system', aliases: Object.freeze([]) });

const entry = (id, name, scheme, pair, aliases = [], brand = null) =>
  Object.freeze({ id, name, scheme, pair, aliases: Object.freeze(aliases), brand });

// Removed IDs (tropics, tropic-night, coffee, cyber-punk, neon-purple, space, sky, sun, cyber,
// oled, white-cliffs, ocean, ocean-pair, polished-ky, patina-ky, ky-pair) resolve to nothing,
// so products fall back to the build's default pair following the OS.
const THEME_CATALOG = Object.freeze([
  entry('busnes-light', 'Busnes Light', 'light', 'busnes-pair', [], 'ky'),
  entry('busnes-dark', 'Busnes Dark', 'dark', 'busnes-pair', [], 'ky'),
  entry('heather-light', 'Heather Light', 'light', 'heather-pair', [], 'krotri'),
  entry('heather-dark', 'Heather Dark', 'dark', 'heather-pair', [], 'krotri'),
  entry('light-matter', 'Matter Light', 'light', 'matter-pair', ['Light Matter']),
  entry('dark-matter', 'Matter Dark', 'dark', 'matter-pair', ['Dark Matter', 'Current']),
  entry('keystone-light', 'Keystone Light', 'light', 'keystone-pair'),
  entry('keystone-dark', 'Keystone Dark', 'dark', 'keystone-pair'),
  entry('forest-light', 'Forest Light', 'light', 'forest-pair'),
  entry('forest', 'Forest Dark', 'dark', 'forest-pair', ['Forest']),
  entry('damson-light', 'Damson Light', 'light', 'damson-pair'),
  entry('damson-dark', 'Damson Dark', 'dark', 'damson-pair'),
  entry('paper', 'Nord Light', 'light', 'nord-pair', ['Paper Clean']),
  entry('nord', 'Nord Dark', 'dark', 'nord-pair', ['Nord', 'Nord Slate']),
]);

// A saved pair ID follows the OS scheme. Pair IDs end in `-pair`, which no half ID does.
const pair = (id, name, light, dark, brand = null) => Object.freeze({ id, name, light, dark, brand });
const THEME_PAIRS = Object.freeze([
  pair('busnes-pair', 'Busnes', 'busnes-light', 'busnes-dark', 'ky'),
  pair('heather-pair', 'Heather', 'heather-light', 'heather-dark', 'krotri'),
  pair('matter-pair', 'Matter', 'light-matter', 'dark-matter'),
  pair('keystone-pair', 'Keystone', 'keystone-light', 'keystone-dark'),
  pair('forest-pair', 'Forest', 'forest-light', 'forest'),
  pair('damson-pair', 'Damson', 'damson-light', 'damson-dark'),
  pair('nord-pair', 'Nord', 'paper', 'nord'),
]);

// Suite palettes never defined hover, strong lines or muted text; derive them as Busnes does
// (panel a step toward ink, line strengthened). Muted text is ink a step toward panel, kept
// at 4.5:1 on bg, panel, hover and sidebar by check-status-colours.mjs. Base themes pass their actual values,
// plus status colours. Palettes without a status colour use the shared semantic
// default for their own scheme, including when it differs from the OS scheme.
const p = (bg, panel, ink, inkStrong, accent, accentSoft, line, glow, sidebarStart, sidebarEnd, buttonText,
  panelHover = `color-mix(in srgb, ${panel} 93%, ${inkStrong})`, lineStrong = `color-mix(in srgb, ${line} 60%, ${inkStrong})`, danger, success) =>
  Object.freeze({ bg, panel, ink, inkStrong, accent, accentSoft, line, glow, sidebarStart, sidebarEnd, buttonText, panelHover, lineStrong,
    inkMuted: `color-mix(in srgb, ${ink} 90%, ${panel})`, ...(danger && { danger }), ...(success && { success }) });

// Every named theme except Busnes Light/Dark.
const THEME_PALETTES = Object.freeze({
  'heather-light': p('#f3f4f7', '#ffffff', '#4c5061', '#1b1e2b', '#5b4482', '#ece8f5', '#c8cbd6', 'transparent', '#e9ebf0', '#e9ebf0', '#ffffff'),
  'heather-dark': p('#1e212b', '#282c38', '#bcc1d4', '#eff1f7', '#baa6e3', '#35314a', '#43485c', 'transparent', '#232632', '#232632', '#1e212b'),
  'light-matter': p('#f5efe5', '#fff8ee', '#4c3d32', '#2d1f15', '#805a39', '#e2d0b8', '#d4c7b5', 'transparent', '#ede2d2', '#ede2d2', '#ffffff'),
  'dark-matter': p('#1d1b19', '#292725', '#cfc6bb', '#f0e9df', '#c29a72', '#49392c', '#45403a', 'transparent', '#25221f', '#25221f', '#24170f'),
  'keystone-light': p('#f4f4f9', '#ffffff', '#4b4d63', '#181926', '#4c42b3', '#eae8fa', '#cacad9', 'transparent', '#ececf4', '#ececf4', '#ffffff'),
  'keystone-dark': p('#13141f', '#1c1e2e', '#b5b8cf', '#eff0fa', '#a59eff', '#28284a', '#383a54', 'transparent', '#171927', '#171927', '#13141f'),
  'forest-light': p('#f3f6ef', '#fcfdf9', '#435342', '#203322', '#4b6b37', '#e2ebda', '#c5d0bc', 'transparent', '#e8eee1', '#e8eee1', '#ffffff', undefined, undefined, undefined, '#00737a'),
  forest: p('#142018', '#1f2f24', '#c7dbc7', '#e3f0df', '#8faa74', '#3a5837', '#4f694f', 'rgba(118, 148, 95, 0.24)', '#18261c', '#223629', '#12200f', undefined, undefined, undefined, '#6ee0d0'),
  'damson-light': p('#f5f4f6', '#ffffff', '#504b57', '#1f1b24', '#882c5b', '#f6e5ee', '#cfc9d4', 'transparent', '#eceaef', '#eceaef', '#ffffff', undefined, undefined, '#bd2315'),
  'damson-dark': p('#1d1d26', '#272733', '#c2bfd0', '#f2f0f7', '#e391c2', '#412a3b', '#454457', 'transparent', '#22222c', '#22222c', '#1d1d26', undefined, undefined, '#ff9173'),
  paper: p('#eceff4', '#ffffff', '#4c566a', '#2e3440', '#4a6a94', '#dbe4ef', '#c5cdd9', 'transparent', '#e5e9f0', '#e5e9f0', '#ffffff'),
  nord: p('#2e3440', '#3b4252', '#d8dee9', '#eceff4', '#88c0d0', 'rgba(136, 192, 208, 0.2)', '#4c566a', 'transparent', '#3b4252', '#3b4252', '#0d0f14', '#434c5e', '#5e81ac', '#ecc4c8', '#bcd4aa'),
});

/** Returns the theme pairs offered by a brand build ('ky' keeps Busnes; 'krotri' replaces it with Heather). */
function pairsForBrand(brand = 'ky') {
  return THEME_PAIRS.filter(item => !item.brand || item.brand === brand);
}

/** Returns the catalog halves offered by a brand build ('ky' keeps Busnes; 'krotri' replaces it with Heather). */
function catalogForBrand(brand = 'ky') {
  return THEME_CATALOG.filter(item => !item.brand || item.brand === brand);
}

// Product properties managed by palette application, including scheme-bound warning.
const THEME_VARIABLES = Object.freeze(Object.fromEntries(
  [...Object.keys(THEME_PALETTES.nord), 'warning'].map(key => [key, '--' + key.replace(/[A-Z]/g, c => '-' + c.toLowerCase())]),
));

const prefersDark = () => globalThis.matchMedia?.('(prefers-color-scheme: dark)').matches ?? false;

/** Returns the pair for a saved pair ID, or undefined. */
function findPair(value) {
  return THEME_PAIRS.find(pair => pair.id === value);
}

/**
 * Returns the catalog entry for a saved ID, name or alias, or undefined. A pair ID
 * resolves to its half for the given scheme, by default the OS's.
 */
function findTheme(value, dark = prefersDark()) {
  if (value === SYSTEM_THEME.id) return SYSTEM_THEME;
  const pair = findPair(value);
  if (pair) value = dark ? pair.dark : pair.light;
  return THEME_CATALOG.find(theme => theme.id === value || theme.name === value || theme.aliases.includes(value));
}

/**
 * Sets a named palette's custom properties and color-scheme on root, or clears both
 * for system and Busnes so tokens.css applies. A pair ID applies its half for the OS
 * scheme. Returns the scheme, or null when cleared. Uses the CSSOM, which `style-src 'self'` permits.
 */
function applyThemeVariables(value, root = globalThis.document?.documentElement) {
  const theme = findTheme(value);
  const palette = THEME_PALETTES[theme?.id];
  for (const name of Object.values(THEME_VARIABLES)) root.style.removeProperty(name);
  root.style.colorScheme = '';
  if (!palette) return null;
  for (const [key, name] of Object.entries(THEME_VARIABLES)) if (palette[key]) root.style.setProperty(name, palette[key]);
  root.style.setProperty('--danger', palette.danger ?? `var(--ky-danger-${theme.scheme})`);
  root.style.setProperty('--success', palette.success ?? `var(--ky-success-${theme.scheme})`);
  root.style.setProperty('--warning', `var(--ky-warning-${theme.scheme})`);
  root.style.colorScheme = theme.scheme;
  return theme.scheme;
}

// Server default: the platform-wide default theme a host app supplies, for example the
// `defaultTheme` of KyIdentity's public `GET /api/appearance`, fetched by the app's own
// backend and handed to the page. It sits between the user's saved choice and Match system,
// so the user's choice always wins. ky-ui never fetches it. Kept per page, never persisted.
let serverDefault = null;

/** Returns the canonical ID for a saved pair ID, half ID, name or alias, or undefined. */
function canonicalChoice(value) {
  return findPair(value)?.id ?? findTheme(value)?.id;
}

/**
 * Records the server default and returns its canonical ID, or null when the value is
 * missing or not in the catalog (the default is then cleared, so Match system applies).
 */
function setServerDefaultTheme(value) {
  serverDefault = canonicalChoice(value) ?? null;
  return serverDefault;
}

/** The server default set on this page, or null. */
function serverDefaultTheme() {
  return serverDefault;
}

/**
 * The choice to apply: the saved choice when the catalog knows it, else the server default,
 * else Match system. Pass the product's raw stored value (null when nothing is saved).
 */
function chooseTheme(saved) {
  return canonicalChoice(saved) ?? serverDefault ?? SYSTEM_THEME.id;
}

return Object.freeze({ SYSTEM_THEME, THEME_CATALOG, THEME_PAIRS, THEME_PALETTES, pairsForBrand, catalogForBrand, THEME_VARIABLES, findPair, findTheme, applyThemeVariables, canonicalChoice, setServerDefaultTheme, serverDefaultTheme, chooseTheme });
})();
