import build from '../ky-ui/brand-build.json';

// The operator line and legal links every Ky app shows, from the build's vendored ky-ui brand
// profile (brand-build-krotri.json when vite.config.ts selects Krotri); never typed here. Styles
// are ky-ui shell.css's .ky-legal-* rules. The hosted (Krotri) build, where the server also serves
// the key pages' code, adds the "Code not verified" notice to every page that shows this footer,
// boxed under the operator line (.ky-code-notice in ky-ui's shell.css, the suite's shared look).
const brand: Pick<typeof build, 'strings' | 'suite'> & { legal?: { eula: string; privacy: string } } = build;

/** The hosted (Krotri) build's notice; nothing in the others. */
export function UnverifiedNotice({ className }: { className?: string }) {
  return brand.legal ? <p className={className} role="note">{`Code not verified: you're trusting ${brand.suite}'s server for this page.`}</p> : null;
}

export function LegalFooter() {
  return (
    <footer className="ky-legal-footer">
      {brand.legal && <div className="ky-legal-links">
        <a href={brand.legal.eula} target="_blank" rel="noopener noreferrer">EULA</a>
        <span aria-hidden="true">·</span>
        <a href={brand.legal.privacy} target="_blank" rel="noopener noreferrer">Privacy Policy</a>
      </div>}
      <p className="ky-legal-line">{brand.strings.operatorLine}</p>
      <UnverifiedNotice className="ky-code-notice" />
    </footer>
  );
}
