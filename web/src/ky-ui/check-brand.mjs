import { lstat, readFile, readdir } from 'node:fs/promises';
import { execFileSync } from 'node:child_process';
import { dirname, join, relative } from 'node:path';
import { fileURLToPath } from 'node:url';

const krotri = process.env.KY_BRAND === 'krotri';
const brand = JSON.parse(await readFile(new URL(krotri ? './brand-krotri.json' : './brand.json', import.meta.url), 'utf8'));
const paths = process.argv.slice(2);
const built = paths[0] === '--built';
if (built) paths.shift();
if (!paths.length || paths.some(path => path.startsWith('-'))) throw new Error('Usage: check-brand.mjs [--built] <path>...');
const legacy = [...new Set(Object.values(brand.products).flatMap(product => product.legacy))];
const old = legacy.length ? new RegExp(`\\b(?:${legacy.map(name => name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|')})\\b`) : null;
// Any capitalised Zentri, Zentri.me included (renamed Krotri, 2 Dec 2026). Lowercase IDs such as
// `zentri`, slugs (`Zentri-Drive`, `Zentri_Drive`), addresses, URLs and other hostnames
// (`Zentri.example`) pass.
const oldSuite = /(?<![\w@.-])Zentri(?![\w@-]|\.(?!me\b)[a-zA-Z\d])/;
const url = /\b(?:[a-z][\w+.-]*:\/\/|mailto:)[^\s"'`<>]+/gi;

const allow = [];
let text = '';
try { text = await readFile('brand-allow.txt', 'utf8'); } catch (error) { if (error.code !== 'ENOENT') throw error; }
for (const [index, raw] of text.split('\n').entries()) {
  if (!raw.trim() || raw.trimStart().startsWith('#')) continue;
  const match = raw.match(/^([^:]+):(.+?)\s+#\s*(\S.*)$/);
  if (!match) throw new Error(`brand-allow.txt:${index + 1}: needs \`path-regex:line-regex  # reason\``);
  allow.push([new RegExp(`^(?:${match[1]})$`), new RegExp(match[2])]);
}

const self = relative(process.cwd(), dirname(fileURLToPath(import.meta.url)));
const userFacing = /(?:\.(?:html|webmanifest|tsx?|jsx?|mjs|go|hbs|tmpl)|(?:^|\/)manifest\.json)$/;
const skipped = /\.(?:test|spec)\.|_test\.go$|(?:^|\/)(?:tests?|e2e|__tests__|testdata|node_modules|dist|vendor)\//;
// Comments are skipped, code never: a block comment (`/*`, `<!--`) is cut out wherever it
// opens outside a string, across lines until it closes, and the code around it is scanned.
// Of `//` comments only whole lines are skipped, since an inline `//` may be JSX text; nothing
// opens after an unquoted `//`. Strings are tracked per line (delimiter and backslash escapes),
// so an apostrophe in JSX text can mis-pair quotes on its line (usually a block then stays shut).
const lineComment = /^\s*(?:\/\/|\*(?!\/))/;
function opener(line) {
  let quote = null;
  for (let i = 0; i < line.length; i++) {
    const c = line[i];
    if (quote) {
      if (c === '\\') i++;
      else if (c === quote) quote = null;
    } else if (c === "'" || c === '"' || c === '`') quote = c;
    else if (line.startsWith('//', i)) return -1;
    else if (line.startsWith('/*', i) || line.startsWith('<!--', i)) return i;
  }
  return -1;
}
function code(line, state) {
  let out = '';
  for (;;) {
    if (state.close) {
      const end = line.indexOf(state.close);
      if (end < 0) return out;
      line = line.slice(end + state.close.length);
      state.close = null;
    }
    const at = opener(line);
    if (at < 0) return out + line;
    const token = line.startsWith('/*', at) ? '/*' : '<!--';
    out += `${line.slice(0, at)} `;
    state.close = token === '/*' ? '*/' : '-->';
    line = line.slice(at + token.length);
  }
}
const builtText = /\.(?:appxmanifest|css|desktop|json|plist|strings|svg|txt|xml)$/i;
async function artifactFiles(path) {
  const stat = await lstat(path);
  if (stat.isFile()) return [path];
  if (!stat.isDirectory()) throw new Error(`Not a regular artifact file or directory: ${path}`);
  return (await readdir(path, { recursive: true, withFileTypes: true }))
    .filter(entry => entry.isFile() && (userFacing.test(entry.name) || builtText.test(entry.name)))
    .map(entry => join(entry.parentPath, entry.name));
}
const files = built
  ? [...new Set((await Promise.all(paths.map(artifactFiles))).flat().map(file => relative(process.cwd(), file)))].sort()
  : execFileSync('git', ['ls-files', '-z', '--', ...paths], { encoding: 'utf8' }).split('\0')
    .filter(file => file && userFacing.test(file) && !skipped.test(file) && !(self && file.startsWith(`${self}/`)));
if (built && !files.length) throw new Error('check-brand: no built text artifacts to scan');
// A built Krotri sign-in or app-shell page must carry the legal footer exactly as
// legal-footer.js renders it: EULA then Privacy Policy with the brand's URLs, then the
// operator line. An HTML page is checked on its own; script bundles (an SPA renders its shell
// in JS) are checked together, since a bundler may split the shell and the footer.
const shellHtml = /\bclass\s*=\s*(["'])(?:(?!\1)[^>])*?(?<![\w-])ky-(?:auth|app)(?![\w-])/i;
const shellScript = /["'`\s]ky-(?:auth|app)["'`\s]/;
// Text is only compared here, never written as HTML; removal still repeats until nothing
// changes, so a nested `<<b>a>` or `<!<!---->--` leaves no tag or comment behind.
const strip = (value, pattern, by) => {
  for (let last; last !== value;) [last, value] = [value, value.replace(pattern, by)];
  return value;
};
const uncomment = html => strip(html, /<!--[\s\S]*?(?:-->|$)/g, ' ');
const decode = value => value
  .replace(/&(?:#(\d+)|#x([\da-f]+)|(\w+));/gi, (entity, dec, hex, name) => {
    if (!dec && !hex) return ({ nbsp: '\u00a0', amp: '&', lt: '<', gt: '>', quot: '"', apos: "'" })[name.toLowerCase()] ?? entity;
    const point = Number.parseInt(dec ?? hex, dec ? 10 : 16);
    return point <= 0x10ffff ? String.fromCodePoint(point) : entity;
  });
const textOf = html => decode(strip(html, /<[^>]*>/g, '')).replace(/[\t\n\f\r ]+/g, ' ').trim();
const hasClass = name => new RegExp(`\\bclass\\s*=\\s*(["'])(?:(?!\\1)[^>])*?(?<![\\w-])${name}(?![\\w-])(?:(?!\\1)[^>])*\\1`, 'i');
const legalLinks = brand.legal ? [['EULA', brand.legal.eula], ['Privacy Policy', brand.legal.privacy]] : [];
function footerProblems(html) {
  html = uncomment(html);
  const open = [...html.matchAll(/<footer\b[^>]*>/gi)].find(tag => hasClass('ky-legal-footer').test(tag[0]));
  if (!open) return ['no <footer class="ky-legal-footer">'];
  const body = html.slice(open.index + open[0].length).split(/<\/footer\s*>/i)[0];
  const problems = [];
  const links = [...body.matchAll(/<a\b([^>]*)>([\s\S]*?)<\/a\s*>/gi)].map(([, attrs, label]) => {
    const href = attrs.match(/\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))/i);
    return [textOf(label), href ? decode(href[1] ?? href[2] ?? href[3]) : null];
  });
  if (JSON.stringify(links) !== JSON.stringify(legalLinks)) {
    problems.push(`links ${JSON.stringify(links)}, want ${JSON.stringify(legalLinks)}`);
  }
  const line = [...body.matchAll(/<p\b([^>]*)>([\s\S]*?)<\/p\s*>/gi)].find(([, attrs]) => hasClass('ky-legal-line').test(`<p${attrs}>`));
  if (!line) problems.push('no <p class="ky-legal-line">');
  else {
    if (textOf(line[2]) !== brand.strings.operatorLine) problems.push(`line ${JSON.stringify(textOf(line[2]))}, want ${JSON.stringify(brand.strings.operatorLine)}`);
    const lastLink = body.search(/<\/a\s*>(?![\s\S]*<\/a\s*>)/i);
    if (lastLink > line.index) problems.push('links after the operator line');
  }
  return problems;
}
// The operator line as a script literal holds U+00A0 as itself, a JS escape or an entity.
const scriptLine = new RegExp(brand.strings.operatorLine.split('\u00a0')
  .map(part => part.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'))
  .join('(?:\u00a0|\\\\u00[aA]0|\\\\u\\{[aA]0\\}|\\\\x[aA]0|&nbsp;|&#160;|&#x[aA]0;)'));
const scriptNeeds = [
  ['ky-legal-footer class', /ky-legal-footer/],
  ['ky-legal-line class', /ky-legal-line/],
  ...legalLinks.flatMap(([label, href]) => [
    [`${label} label`, new RegExp(`["'\`>]${label}["'\`<]`)],
    [`${label} URL ${href}`, new RegExp(href.replace(/[.*+?^${}()|[\]\\]/g, '\\$&').replaceAll('/', '(?:/|\\\\/)'))],
  ]),
  [`operator line ${JSON.stringify(brand.strings.operatorLine)}`, scriptLine],
];
const scripts = [];

const found = [];
let sawKrotri = false;
for (const file of files) {
  const state = { close: null };
  const content = await readFile(file, 'utf8');
  if (built && krotri) {
    if (/\.html$/i.test(file) && shellHtml.test(uncomment(content))) {
      for (const problem of footerProblems(content)) found.push(`${file}: Krotri sign-in or shell page legal footer: ${problem}`);
    } else if (/\.m?js$/i.test(file)) scripts.push([file, content]);
  }
  for (const [index, raw] of content.split('\n').entries()) {
    const line = code(raw, state);
    if (lineComment.test(line)) continue;
    const copy = line.replace(url, ' ');
    if (allow.some(([path, pattern]) => path.test(file) && pattern.test(line))) continue;
    sawKrotri ||= /\bKrotri\b(?![.-]\w)/.test(copy);
    if (old?.test(line) || oldSuite.test(copy) || (!krotri && /\bKrotri\b/i.test(line))) {
      found.push(`${file}:${index + 1}: ${raw.trim()}`);
    }
  }
}
if (built && krotri && !sawKrotri) found.push('Built artifacts are missing Krotri display branding');
const shells = scripts.filter(([, content]) => shellScript.test(content)).map(([file]) => file);
if (shells.length) {
  const bundle = scripts.map(([, content]) => content).join('\n');
  for (const [what, pattern] of scriptNeeds) {
    if (!pattern.test(bundle)) found.push(`${shells.join(', ')}: Krotri sign-in or shell script legal footer: no ${what}`);
  }
}
if (found.length) {
  console.error(`Wrong brand for the ${krotri ? 'Krotri' : 'Ky'} build (use the selected profile, or allow with a reason in brand-allow.txt):\n${found.join('\n')}`);
  process.exit(1);
}
console.log(`check-brand: ${files.length} files clean`);
