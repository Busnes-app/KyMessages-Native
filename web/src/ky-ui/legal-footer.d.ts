/** A brand profile (`brand.json`, `brand-krotri.json`) or its generated build (`brand-build*.json`). */
export interface LegalFooterBrand {
  suite: string;
  legal?: { eula: string; privacy: string };
  strings: { operatorLine: string };
}
export interface LegalFooterOptions {
  /** The "Code not verified" notice under the operator line. Default true: every app page shows it. Only a static site (not an app page) passes false. */
  notice?: boolean;
}
export interface LegalFooterModel {
  links: { label: 'EULA' | 'Privacy Policy'; href: string }[];
  line: string;
  notice: string | null;
}
export const LEGAL_LINKS: readonly { readonly key: 'eula' | 'privacy'; readonly label: 'EULA' | 'Privacy Policy' }[];
/** "Code not verified: you're trusting <suite>'s server for this page." */
export function codeNotice(brand: Pick<LegalFooterBrand, 'suite'>): string;
/** What the footer shows; throws on a missing line or a non-https legal URL. */
export function legalFooterModel(brand: LegalFooterBrand, options?: LegalFooterOptions): LegalFooterModel;
/** Replaces the children of an existing footer element (one a framework owns) and returns it. */
export function fillLegalFooter<T extends HTMLElement>(footer: T, brand: LegalFooterBrand, options?: LegalFooterOptions): T;
/** A new `<footer class="ky-legal-footer">`. */
export function renderLegalFooter(brand: LegalFooterBrand, options?: LegalFooterOptions & { document?: Document }): HTMLElement;
/** The same footer as static HTML, equal to `renderLegalFooter(brand, options).outerHTML`. */
export function legalFooterHTML(brand: LegalFooterBrand, options?: LegalFooterOptions): string;
