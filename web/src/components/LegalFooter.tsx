import build from '../ky-ui/brand-build.json';

// The operator line and legal links every Ky app shows, from the build's vendored ky-ui brand
// profile (brand-build-krotri.json when vite.config.ts selects Krotri); never typed here. Styles
// are ky-ui shell.css's .ky-legal-* rules.
const brand: Pick<typeof build, 'strings'> & { legal?: { eula: string; privacy: string } } = build;

export function LegalFooter() {
  return (
    <footer className="ky-legal-footer">
      {brand.legal && <div className="ky-legal-links">
        <a href={brand.legal.eula} target="_blank" rel="noopener noreferrer">EULA</a>
        <span aria-hidden="true">·</span>
        <a href={brand.legal.privacy} target="_blank" rel="noopener noreferrer">Privacy Policy</a>
      </div>}
      <p className="ky-legal-line">{brand.strings.operatorLine}</p>
    </footer>
  );
}
