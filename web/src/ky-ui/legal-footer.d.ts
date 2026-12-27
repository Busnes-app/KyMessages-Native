/** A brand profile (`brand.json`, `brand-krotri.json`) or its generated build (`brand-build*.json`). */
export interface LegalFooterBrand {
  suite: string;
  legal?: { eula: string; privacy: string };
  strings: { operatorLine: string };
}
export interface LegalFooterModel {
  links: { label: 'EULA' | 'Privacy Policy'; href: string }[];
  line: string;
}
export const LEGAL_LINKS: readonly { readonly key: 'eula' | 'privacy'; readonly label: 'EULA' | 'Privacy Policy' }[];
/** What the footer shows; throws on a missing line or a non-https legal URL. */
export function legalFooterModel(brand: LegalFooterBrand): LegalFooterModel;
/** Replaces the children of an existing footer element (one a framework owns) and returns it. */
export function fillLegalFooter<T extends HTMLElement>(footer: T, brand: LegalFooterBrand): T;
/** A new `<footer class="ky-legal-footer">`. */
export function renderLegalFooter(brand: LegalFooterBrand, options?: { document?: Document }): HTMLElement;
/** The same footer as static HTML, equal to `renderLegalFooter(brand).outerHTML`. */
export function legalFooterHTML(brand: LegalFooterBrand): string;
