// Fails when an old product name from brand.json shows in a user-facing file.
// Run from the repository root: node path/to/ky-ui/check-brand.mjs <dir>...
// Exceptions live in brand-allow.txt at the root, one `path-regex:line-regex  # reason` per
// line; both regexes match whole (path) or anywhere (line), and the reason is required.
import { readFile } from 'node:fs/promises';
import { execFileSync } from 'node:child_process';
import { dirname, relative } from 'node:path';
import { fileURLToPath } from 'node:url';

const brand = JSON.parse(await readFile(new URL('./brand.json', import.meta.url), 'utf8'));
const dirs = process.argv.slice(2);
if (!dirs.length || dirs.some(dir => dir.startsWith('-'))) throw new Error('Usage: check-brand.mjs <dir>...');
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
const files = execFileSync('git', ['ls-files', '-z', '--', ...dirs], { encoding: 'utf8' }).split('\0')
  .filter(file => file && userFacing.test(file) && !skipped.test(file) && !(self && file.startsWith(`${self}/`)));
const found = [];
for (const file of files) {
  const state = { close: null };
  for (const [index, raw] of (await readFile(file, 'utf8')).split('\n').entries()) {
    const line = code(raw, state);
    if (lineComment.test(line)) continue;
    if (!old?.test(line) && !oldSuite.test(line.replace(url, ' '))) continue;
    if (allow.some(([path, pattern]) => path.test(file) && pattern.test(line))) continue;
    found.push(`${file}:${index + 1}: ${raw.trim()}`);
  }
}
if (found.length) {
  console.error(`Old product names in user-facing files (use brand.json, or allow with a reason in brand-allow.txt):\n${found.join('\n')}`);
  process.exit(1);
}
console.log(`check-brand: ${files.length} files clean`);
