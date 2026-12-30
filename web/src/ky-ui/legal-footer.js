// The suite's legal footer, rendered from the selected brand profile or its generated build.
// One source for every consumer: the DOM renderers for browser code (React, Angular, plain
// scripts) and `legalFooterHTML` for the static snippet that Go templates and static sites
// include. Dependency-free and import-free.

/** The links row, in order: label and the key under the brand's `legal`. */
export const LEGAL_LINKS = Object.freeze([
  Object.freeze({ key: 'eula', label: 'EULA' }),
  Object.freeze({ key: 'privacy', label: 'Privacy Policy' }),
]);

const text = (value, name) => {
  if (typeof value !== 'string' || !value.trim()) throw new TypeError(`Legal footer needs ${name}`);
  return value;
};

const https = (value, name) => {
  const url = text(value, name);
  if (!/^https:\/\/[^\s"'<>\\]+$/.test(url)) throw new TypeError(`Legal footer ${name} must be an https URL`);
  return url;
};

/** What the footer shows, checked: the links (only when the brand has `legal`) and the operator line. */
export function legalFooterModel(brand) {
  const line = text(brand?.strings?.operatorLine, 'brand.strings.operatorLine');
  const links = brand?.legal == null ? [] : LEGAL_LINKS.map(({ key, label }) => ({
    label, href: https(brand.legal[key], `brand.legal.${key}`),
  }));
  return { links, line };
}

function children(doc, model) {
  const out = [];
  if (model.links.length) {
    const row = doc.createElement('div');
    row.className = 'ky-legal-links';
    model.links.forEach(({ label, href }, index) => {
      if (index) {
        const dot = doc.createElement('span');
        dot.setAttribute('aria-hidden', 'true');
        dot.textContent = '·';
        row.append(dot);
      }
      const link = doc.createElement('a');
      link.setAttribute('href', href);
      link.setAttribute('target', '_blank');
      link.setAttribute('rel', 'noopener noreferrer');
      link.textContent = label;
      row.append(link);
    });
    out.push(row);
  }
  const line = doc.createElement('p');
  line.className = 'ky-legal-line';
  line.textContent = model.line;
  out.push(line);
  return out;
}

/**
 * Fills an existing `<footer class="ky-legal-footer">` in place, replacing its children. Use it
 * when a framework owns the element, e.g. React `<footer className="ky-legal-footer" ref={…}>`.
 */
export function fillLegalFooter(footer, brand) {
  const model = legalFooterModel(brand);
  footer.classList.add('ky-legal-footer');
  footer.replaceChildren(...children(footer.ownerDocument, model));
  return footer;
}

/** Returns a new `<footer class="ky-legal-footer">` for the brand. */
export function renderLegalFooter(brand, { document: doc = globalThis.document } = {}) {
  const model = legalFooterModel(brand);
  const footer = doc.createElement('footer');
  footer.className = 'ky-legal-footer';
  footer.append(...children(doc, model));
  return footer;
}

// The HTML serialisation of text and attribute values (what `outerHTML` writes), so U+00A0
// in the operator line comes out as `&nbsp;` and still decodes to U+00A0.
const entities = { '&': '&amp;', '\u00a0': '&nbsp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' };
const escapeText = value => value.replace(/[&\u00a0<>]/g, c => entities[c]);
const escapeAttr = value => value.replace(/[&\u00a0<>"]/g, c => entities[c]);

/** The same footer as static HTML, byte for byte what `renderLegalFooter(…).outerHTML` gives. */
export function legalFooterHTML(brand) {
  const model = legalFooterModel(brand);
  let html = '<footer class="ky-legal-footer">';
  if (model.links.length) {
    html += `<div class="ky-legal-links">${model.links.map(({ label, href }) =>
      `<a href="${escapeAttr(href)}" target="_blank" rel="noopener noreferrer">${escapeText(label)}</a>`).join('<span aria-hidden="true">·</span>')}</div>`;
  }
  html += `<p class="ky-legal-line">${escapeText(model.line)}</p>`;
  return `${html}</footer>`;
}
