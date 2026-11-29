// KM-2 H3: a safety number two people read to each other to check, out of band, that each holds
// the other's real master key. Both sides compute the same 60 digits from both pinned master
// fingerprints, whoever looks; a substituted key on either side changes them.

export interface Party {
  userId: string;
  fingerprint: string;
}

export async function safetyNumber(a: Party, b: Party): Promise<string> {
  const [x, y] = [a, b].sort((p, q) => (p.userId < q.userId ? -1 : p.userId > q.userId ? 1 : 0));
  const text = ['kymessages.safety-number.v1', x.userId, x.fingerprint, y.userId, y.fingerprint].join('\n');
  const h = new DataView(await crypto.subtle.digest('SHA-512', new TextEncoder().encode(text)));
  const groups: string[] = [];
  for (let i = 0; i < 12; i++) groups.push(String(h.getUint32(i * 4) % 100000).padStart(5, '0'));
  return groups.join(' ');
}
