export type ThemeBrand = 'ky' | 'krotri';
export type ThemeId =
  | 'busnes-light' | 'busnes-dark' | 'heather-light' | 'heather-dark'
  | 'light-matter' | 'dark-matter' | 'keystone-light' | 'keystone-dark'
  | 'forest-light' | 'forest' | 'damson-light' | 'damson-dark' | 'paper' | 'nord';
export type PairId =
  | 'busnes-pair' | 'heather-pair' | 'matter-pair' | 'keystone-pair'
  | 'forest-pair' | 'damson-pair' | 'nord-pair';
export type NamedThemeId = Exclude<ThemeId, 'busnes-light' | 'busnes-dark'>;
export interface CatalogTheme {
  readonly id: ThemeId;
  readonly name: string;
  readonly scheme: 'light' | 'dark';
  readonly pair: PairId;
  readonly aliases: readonly string[];
  readonly brand: ThemeBrand | null;
}
export interface ThemePair {
  readonly id: PairId;
  readonly name: string;
  readonly light: ThemeId;
  readonly dark: ThemeId;
  readonly brand: ThemeBrand | null;
}
export interface SystemTheme {
  readonly id: 'system';
  readonly name: 'Match system';
  readonly scheme: 'system';
  readonly aliases: readonly string[];
}
export interface ThemePalette {
  readonly bg: string;
  readonly panel: string;
  readonly ink: string;
  readonly inkStrong: string;
  readonly accent: string;
  readonly accentSoft: string;
  readonly line: string;
  readonly glow: string;
  readonly sidebarStart: string;
  readonly sidebarEnd: string;
  readonly buttonText: string;
  readonly panelHover: string;
  readonly lineStrong: string;
  /** Ink a step toward panel, 4.5:1 on bg, panel, hover and sidebar. */
  readonly inkMuted: string;
  /** Base-family themes only. */
  readonly danger?: string;
  readonly success?: string;
}
export const SYSTEM_THEME: SystemTheme;
export const THEME_CATALOG: readonly CatalogTheme[];
export const THEME_PAIRS: readonly ThemePair[];
export const THEME_PALETTES: Readonly<Record<NamedThemeId, ThemePalette>>;
export const THEME_VARIABLES: Readonly<Record<keyof ThemePalette | 'warning', string>>;
export function pairsForBrand(brand?: ThemeBrand): ThemePair[];
export function catalogForBrand(brand?: ThemeBrand): CatalogTheme[];
export function findPair(value: unknown): ThemePair | undefined;
/** A pair ID resolves to its half for `dark`, by default the OS scheme. */
export function findTheme(value: unknown, dark?: boolean): CatalogTheme | SystemTheme | undefined;
export function applyThemeVariables(value: unknown, root?: HTMLElement): 'light' | 'dark' | null;
export type ThemeChoiceId = ThemeId | PairId | 'system';
/** Canonical ID for a saved pair ID, half ID, name or alias. */
export function canonicalChoice(value: unknown): ThemeChoiceId | undefined;
/** Records the platform default the host app supplies; null clears it. Never persisted. */
export function setServerDefaultTheme(value: unknown): ThemeChoiceId | null;
export function serverDefaultTheme(): ThemeChoiceId | null;
/** Saved choice (if the catalog knows it), else the server default, else `system`. */
export function chooseTheme(saved: unknown): ThemeChoiceId;
