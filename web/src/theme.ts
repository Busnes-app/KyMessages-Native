import { readChoice, saveChoice, watchChoice } from './ky-ui/theme';
import { applyThemeVariables } from './ky-ui/themes';
import { profile } from './brand';
// Explicit choices are local to this browser. Each build offers its own brand pair first and
// starts on it (ky-launch#11): Busnes following the OS in Ky, Heather following the OS in Krotri.
const BRAND_OPTIONS = profile === 'krotri'
  ? [{ id: 'heather-pair', label: 'System (Heather)' }, { id: 'heather-light', label: 'Heather Light' }, { id: 'heather-dark', label: 'Heather Dark' }]
  : [{ id: 'system', label: 'System (Busnes)' }, { id: 'busnes-light', label: 'Busnes Light' }, { id: 'busnes-dark', label: 'Busnes Dark' }];
export const THEME_OPTIONS = [...BRAND_OPTIONS, { id: 'patina', label: 'Patina Ky' }, { id: 'cyber', label: 'Cyber Dark' }, { id: 'nord', label: 'Nord Dark' }, { id: 'paper', label: 'Nord Light' }, { id: 'oled', label: 'OLED Black' }];
export const DEFAULT_THEME = BRAND_OPTIONS[0].id;
// Suite palettes ky-ui sets inline; the other themes are local CSS.
const SUITE_THEMES = ['nord', 'paper', 'heather-light', 'heather-dark'];
export function storedTheme(): string {
  try { const value = readChoice('ky_theme'); return THEME_OPTIONS.find(t => t.id === value)?.id ?? DEFAULT_THEME; }
  catch { return DEFAULT_THEME; }
}
let current = storedTheme();
const media = window.matchMedia?.('(prefers-color-scheme: dark)');
export function applyTheme(theme: string, persist = false) {
  if (!THEME_OPTIONS.some(t => t.id === theme)) return;
  current = theme;
  const pair = { system: 'busnes', 'heather-pair': 'heather' }[theme];
  const resolved = pair ? `${pair}-${media?.matches ? 'dark' : 'light'}` : theme;
  const root = document.documentElement;
  const suite = applyThemeVariables(SUITE_THEMES.includes(resolved) ? resolved : 'system', root);
  root.dataset.theme = resolved;
  root.style.colorScheme = suite ?? (resolved === 'busnes-light' ? 'light' : 'dark');
  if (persist) try { saveChoice('ky_theme', theme); } catch { /* Storage is optional. */ }
}
applyTheme(current);
watchChoice('ky_theme', () => applyTheme(storedTheme()), () => current !== DEFAULT_THEME);
