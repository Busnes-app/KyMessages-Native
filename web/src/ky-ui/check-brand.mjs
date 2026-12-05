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
const found = [];
let sawKrotri = false;
for (const file of files) {
  const state = { close: null };
  for (const [index, raw] of (await readFile(file, 'utf8')).split('\n').entries()) {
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
if (found.length) {
  console.error(`Wrong brand for the ${krotri ? 'Krotri' : 'Ky'} build (use the selected profile, or allow with a reason in brand-allow.txt):\n${found.join('\n')}`);
  process.exit(1);
}
console.log(`check-brand: ${files.length} files clean`);
