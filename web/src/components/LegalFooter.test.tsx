import { renderToStaticMarkup } from 'react-dom/server';
import { afterEach, describe, expect, it, vi } from 'vitest';
import ky from '../ky-ui/brand-build.json';
import krotri from '../ky-ui/brand-build-krotri.json';

afterEach(() => {
  vi.doUnmock('../ky-ui/brand-build.json');
  vi.resetModules();
});

describe('LegalFooter', () => {
  for (const [profile, build] of [['Ky', ky], ['Krotri', krotri]] as const) {
    it(`renders the ${profile} build's operator line and legal links from its brand profile`, async () => {
      vi.resetModules();
      vi.doMock('../ky-ui/brand-build.json', () => ({ default: build }));
      const { LegalFooter } = await import('./LegalFooter');
      const html = renderToStaticMarkup(<LegalFooter />);
      expect(html).toContain(`<p class="ky-legal-line">${build.strings.operatorLine}</p>`);
      if (profile === 'Krotri') {
        expect(html).toContain(`<a href="${krotri.legal.eula}" target="_blank" rel="noopener noreferrer">EULA</a>`);
        expect(html).toContain(`<a href="${krotri.legal.privacy}" target="_blank" rel="noopener noreferrer">Privacy Policy</a>`);
        expect(html).toContain(`<p class="ky-code-notice" role="note">Code not verified: you&#x27;re trusting Krotri&#x27;s server for this page.</p>`);
        expect(html.indexOf('ky-legal-links')).toBeLessThan(html.indexOf('ky-legal-line'));
        expect(html.indexOf('ky-legal-line')).toBeLessThan(html.indexOf('ky-code-notice'));
      } else {
        expect(html).not.toContain('<a ');
        expect(html).not.toContain('Code not verified');
        expect(html).not.toContain('krotri.com');
      }
    });
  }
});

describe('UnverifiedNotice', () => {
  for (const [profile, build] of [['Ky', ky], ['Krotri', krotri]] as const) {
    it(`is ${profile === 'Krotri' ? 'plain text' : 'absent'} in the ${profile} build`, async () => {
      vi.resetModules();
      vi.doMock('../ky-ui/brand-build.json', () => ({ default: build }));
      const { UnverifiedNotice } = await import('./LegalFooter');
      const html = renderToStaticMarkup(<UnverifiedNotice className="x" />);
      expect(html).toBe(profile === 'Krotri' ? `<p class="x" role="note">Code not verified: you&#x27;re trusting Krotri&#x27;s server for this page.</p>` : '');
    });
  }
});
