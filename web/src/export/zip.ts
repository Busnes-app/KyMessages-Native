// A stored (uncompressed) zip with UTF-8 names, written entry by entry; as in Krotri Notes.
// ponytail: no zip64, so 65 535 entries and 4 GiB at most; run.ts starts a new part long before.

const CRC_TABLE = Array.from({ length: 256 }, (_, n) => {
  let c = n;
  for (let k = 0; k < 8; k += 1) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
  return c >>> 0;
});
const SLICE = 1 << 20;

/** The CRC-32 of data, read a slice at a time so a large file does not freeze the page. */
export async function crc32(data: Blob): Promise<number> {
  let crc = 0xffffffff;
  for (let at = 0; at < data.size; at += SLICE) {
    for (const byte of new Uint8Array(await data.slice(at, at + SLICE).arrayBuffer())) crc = CRC_TABLE[(crc ^ byte) & 0xff] ^ (crc >>> 8);
  }
  return (crc ^ 0xffffffff) >>> 0;
}

export class ZipWriter {
  private readonly parts: BlobPart[] = [];
  private readonly central: Uint8Array<ArrayBuffer>[] = [];
  private readonly time: number;
  private readonly date: number;
  /** Bytes of the entries so far. */
  size = 0;

  constructor(when: Date) {
    this.time = (when.getHours() << 11) | (when.getMinutes() << 5) | (when.getSeconds() >> 1);
    this.date = (Math.max(0, when.getFullYear() - 1980) << 9) | ((when.getMonth() + 1) << 5) | when.getDate();
  }

  get count(): number {
    return this.central.length;
  }

  add(path: string, data: Blob, crc: number): void {
    const name = new TextEncoder().encode(path);
    if (this.count >= 0xffff || this.size + 30 + name.length + data.size > 0xffffffff) throw new Error('Too much for one zip');
    const local = new Uint8Array(30 + name.length);
    const l = new DataView(local.buffer);
    l.setUint32(0, 0x04034b50, true);
    l.setUint16(4, 20, true);
    l.setUint16(6, 0x0800, true); // names are UTF-8
    l.setUint16(10, this.time, true);
    l.setUint16(12, this.date, true);
    l.setUint32(14, crc, true);
    l.setUint32(18, data.size, true);
    l.setUint32(22, data.size, true);
    l.setUint16(26, name.length, true);
    local.set(name, 30);
    const header = new Uint8Array(46 + name.length);
    const c = new DataView(header.buffer);
    c.setUint32(0, 0x02014b50, true);
    // Made on Unix, with plain file rights: unzip would otherwise read the names as an old DOS code page.
    c.setUint16(4, 0x0314, true);
    c.setUint16(6, 20, true);
    c.setUint16(8, 0x0800, true);
    c.setUint16(12, this.time, true);
    c.setUint16(14, this.date, true);
    c.setUint32(16, crc, true);
    c.setUint32(20, data.size, true);
    c.setUint32(24, data.size, true);
    c.setUint16(28, name.length, true);
    c.setUint32(38, (0o100644 << 16) >>> 0, true);
    c.setUint32(42, this.size, true);
    header.set(name, 46);
    this.central.push(header);
    this.parts.push(local, data);
    this.size += local.length + data.size;
  }

  finish(): Blob {
    const end = new Uint8Array(22);
    const e = new DataView(end.buffer);
    e.setUint32(0, 0x06054b50, true);
    e.setUint16(8, this.count, true);
    e.setUint16(10, this.count, true);
    e.setUint32(12, this.central.reduce((sum, h) => sum + h.length, 0), true);
    e.setUint32(16, this.size, true);
    return new Blob([...this.parts, ...this.central, end], { type: 'application/zip' });
  }
}
