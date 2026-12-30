const SWITCH = 'const HOSTED = false;';

/** public/sw.js as the hosted build ships it. The worker is a plain file no bundler touches, so its one switch is set here. */
export function hostedWorker(source: string): string {
  if (source.split(SWITCH).length !== 2) throw new Error(`sw.js needs exactly one "${SWITCH}"`);
  return source.replace(SWITCH, 'const HOSTED = true;');
}
