// The files of an export: one HTML page and one JSON file per room, and index.html. They are read
// from a disk years later, so they load nothing (no script, no remote content, refused by their
// own CSP) and every value is escaped.
import { insertedByServer, plaintextLabel, trustLabel } from '../components/chat/MessageRow';
import type { ChatMessage, ChatRoomDetail, ChatRoomSummary } from '../chat/types';

export interface ExportedFile {
  name: string;
  mime_type: string;
  size: number;
  /** Where the export holds it. */
  path?: string;
  /** Why it does not. */
  problem?: string;
}

export interface Entry {
  msg: ChatMessage;
  files: ExportedFile[];
  /** Why the message, or all of its files, could not be read. */
  problem?: string;
}

/** Something of the user's that the export does not hold. */
export interface Problem {
  /** The message it belongs to, and the page that shows it; absent for the room itself. */
  id?: string;
  page?: string;
  at?: number;
  sender?: string;
  what: string;
  reason: string;
}

export interface RoomExport {
  room: ChatRoomSummary;
  /** Its directory in the export; absent for a room that was not exported. */
  dir?: string;
  detail?: ChatRoomDetail;
  messages: number;
  files: number;
  problems: Problem[];
}

/** The messages of one file of a long room. */
interface Range { page: string; json: string; from: number; to: number; first: number; last: number; messages: number }

export const esc = (s: string) => s.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
const when = (ms: number) => `<time datetime="${new Date(ms).toISOString()}">${esc(new Date(ms).toLocaleString())}</time>`;
/** A path as a link: each segment encoded, so a name with # or % still opens. */
const href = (path: string) => esc(path.split('/').map(encodeURIComponent).join('/'));

export const roomTitle = (r: Pick<ChatRoomSummary, 'name' | 'kind'>) => r.name || (r.kind === 'dm' ? 'Direct message' : 'Room without a name');

export const senderName = (m: ChatMessage) => (insertedByServer(m) ? 'Unknown sender' : m.sender_name || m.sender_id);

const head = (title: string) => `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>${esc(title)}</title>
<style>
:root{color-scheme:light dark}
body{font:15px/1.5 system-ui,sans-serif;max-width:52rem;margin:2rem auto;padding:0 1rem}
article{padding:.5rem 0;border-top:1px solid #8884}
article p{margin:.2rem 0;white-space:pre-wrap;overflow-wrap:anywhere}
time,small{opacity:.75;font-size:.85em}
.problem{border-left:3px solid #c60;padding-left:.6rem}
:target{outline:2px solid #c60}
table{border-collapse:collapse;width:100%}td,th{text-align:left;padding:.3rem .5rem;border-top:1px solid #8884;overflow-wrap:anywhere;vertical-align:top}
</style></head><body>
`;
const TAIL = '</body></html>\n';

const anchor = (id: string) => `m-${id}`;
/** The room's own page: all of a short room, the way in to a long one, and where a reply finds a message of another page. */
const ROOM = 'messages.html';

function fileHTML(f: ExportedFile, dir: string): string {
  if (f.path === undefined) return `<p class="problem">File: ${esc(f.name)} (not in this export: ${esc(f.problem ?? '')})</p>`;
  return `<p>File: <a href="${href(f.path.slice(dir.length + 1))}" download>${esc(f.name)}</a> <small>${f.size} bytes</small></p>`;
}

/** page: what goes before the # of a link to message id. */
function messageHTML(e: Entry, dir: string, names: ReadonlyMap<string, string>, userId: string, page: (id: string) => string): string {
  const m = e.msg;
  const notes = [plaintextLabel(m), trustLabel(m, userId)].filter((n): n is string => n !== null);
  return `<article id="${esc(anchor(m.id))}"><strong>${esc(senderName(m))}</strong> ${when(m.created_at)}${m.edited_at && !m.deleted_at ? ' <small>(edited)</small>' : ''}` +
    (m.reply_to_id && !m.deleted_at ? `<br><small><a href="${page(m.reply_to_id)}#${href(anchor(m.reply_to_id))}">Reply to an earlier message</a></small>` : '') +
    (m.deleted_at ? '<p><em>Message deleted</em></p>' : m.body ? `<p>${esc(m.body)}</p>` : '') +
    (e.problem ? `<p class="problem">${esc(e.problem)}</p>` : '') +
    e.files.map((f) => fileHTML(f, dir)).join('') +
    (m.reactions.length > 0 ? `<p><small>${m.reactions.map((r) => `${esc(r.emoji)} ${esc(r.user_ids.map((u) => names.get(u) ?? u).join(', '))}`).join(' · ')}</small></p>` : '') +
    (notes.length > 0 ? `<p><small>${esc(notes.join(' · '))}</small></p>` : '') +
    '</article>\n';
}

const iso = (ms: number | undefined) => (ms === undefined ? undefined : new Date(ms).toISOString());

function messageJSON({ msg: m, files, problem }: Entry, userId: string): string {
  return JSON.stringify({
    id: m.id, seq: m.seq, sent_at: iso(m.created_at), edited_at: iso(m.edited_at), deleted_at: iso(m.deleted_at),
    sender_id: m.sender_id, sender: senderName(m), reply_to_id: m.reply_to_id, text: m.body, encrypted: m.encoding === 'e2ee_room_v1',
    problem, notes: [plaintextLabel(m), trustLabel(m, userId)].filter((n) => n !== null),
    files, reactions: m.reactions.map((x) => ({ emoji: x.emoji, user_ids: x.user_ids })),
  });
}

const problemHTML = (p: Problem) => `<p class="problem">${esc(p.what)}: ${esc(p.reason)}</p>\n`;

/**
 * Writes a room as pages for people and the same as JSON for other programs, newest message first
 * as they are read. A room of up to `size` messages is messages.html and messages.json; a longer
 * one has a pair for each `size` message numbers, handed over (`put`) as soon as it is complete, so
 * only one of them is ever held. Then messages.html leads to them, and messages.json names them.
 */
export class RoomWriter {
  /** What the file being written holds, newest first: messages, and where some are missing. */
  private items: ({ entry: Entry } | { gap: Problem })[] = [];
  /** Which of the room's files that is; undefined until its first message. */
  private range: number | undefined;
  private readonly ranges: Range[] = [];
  private readonly long: boolean;
  /** Messages of pages written before that were replied to there, and where they turned out to be. */
  private readonly targets = new Map<string, { page: string; at: number; sender: string } | undefined>();

  constructor(
    private readonly r: RoomExport,
    private readonly dir: string,
    private readonly names: ReadonlyMap<string, string>,
    private readonly put: (path: string, data: Blob) => Promise<void>,
    private readonly size: number,
    /** Whose export it is. */
    private readonly userId: string,
  ) {
    this.long = r.room.last_seq > size;
  }

  private name(range: number, ext: string): string {
    return this.long ? `messages-${range * this.size + 1}-${(range + 1) * this.size}.${ext}` : `messages.${ext}`;
  }

  /** Adds a message older than all before; answers the page that will show it. */
  async add(entry: Entry): Promise<string> {
    const range = Math.floor((entry.msg.seq - 1) / this.size);
    if (this.range !== undefined && this.range !== range) await this.flush(range);
    this.range = range;
    this.items.push({ entry });
    return this.name(range, 'html');
  }

  /** Marks where messages are missing: older than those added before, newer than the next ones. */
  gap(gap: Problem): void {
    this.items.push({ gap });
  }

  /** The messages held, as HTML and JSON, oldest first. */
  private render(): { html: string[]; json: string } {
    const items = this.items.reverse();
    const entries = items.flatMap((i) => ('entry' in i ? [i.entry] : []));
    const here = new Set(entries.map((e) => e.msg.id));
    const page = this.name(this.range ?? 0, 'html');
    for (const { msg } of entries) {
      if (this.targets.has(msg.id)) this.targets.set(msg.id, { page, at: msg.created_at, sender: senderName(msg) });
      if (msg.reply_to_id && !msg.deleted_at && !here.has(msg.reply_to_id)) this.targets.set(msg.reply_to_id, undefined);
    }
    const to = (id: string) => (here.has(id) ? '' : ROOM);
    return {
      html: items.map((i) => ('gap' in i ? problemHTML(i.gap) : messageHTML(i.entry, this.dir, this.names, this.userId, to))),
      json: entries.map((e) => messageJSON(e, this.userId)).join(',\n'),
    };
  }

  /** Hands over the file being written; older: the one that comes before it, if there is one. */
  private async flush(older?: number): Promise<void> {
    const range = this.range!;
    const entries = this.items.flatMap((i) => ('entry' in i ? [i.entry.msg] : []));
    const [last, first] = [entries[0], entries.at(-1)!];
    const newer = this.ranges.at(-1)?.page;
    const about: Range = { page: this.name(range, 'html'), json: this.name(range, 'json'), from: first.seq, to: last.seq, first: first.created_at, last: last.created_at, messages: entries.length };
    const { html, json } = this.render();
    this.items = [];
    const title = roomTitle(this.r.room);
    const nav = `<p>${[
      older === undefined ? '' : `<a href="${href(this.name(older, 'html'))}">Older messages</a>`,
      newer === undefined ? '' : `<a href="${href(newer)}">Newer messages</a>`,
    ].filter(Boolean).join(' · ')}</p>`;
    this.ranges.push(about);
    await this.put(`${this.dir}/${about.page}`, new Blob([
      head(title), `<p><a href="../../index.html">All rooms</a> · <a href="${ROOM}">${esc(title)}</a></p><h1>${esc(title)}</h1>`, nav, ...html, nav, TAIL,
    ], { type: 'text/html' }));
    await this.put(`${this.dir}/${about.json}`, new Blob([`{"room_id":${JSON.stringify(this.r.room.id)},"messages":[\n`, json, '\n]}\n'], { type: 'application/json' }));
  }

  /** Writes the rest and the room's own page, once all of its problems are known. */
  async finish(): Promise<void> {
    const { r, long } = this;
    if (long && this.range !== undefined) await this.flush();
    // A long room without any message holds only gaps here; the problems name them.
    const { html, json } = long ? { html: [], json: '' } : this.render();
    const { room } = r;
    const members = r.detail?.members.map((m) => this.names.get(m.user_id) ?? m.user_id) ?? [];
    const whole = r.problems.filter((p) => p.id === undefined);
    const ranges = this.ranges.reverse();
    const found = [...this.targets].flatMap(([id, t]) => (t ? [{ id, ...t }] : []));
    const lost = [...this.targets].flatMap(([id, t]) => (t ? [] : [id]));
    await this.put(`${this.dir}/${ROOM}`, new Blob([
      head(roomTitle(room)),
      `<p><a href="../../index.html">All rooms</a></p><h1>${esc(roomTitle(room))}</h1>`,
      room.topic ? `<p>${esc(room.topic)}</p>` : '',
      members.length > 0 ? `<p><small>Members: ${esc(members.join(', '))}</small></p>` : '',
      ...whole.map(problemHTML),
      // Where the links of replies to messages that are missing lead.
      lost.length > 0 ? `<p class="problem">${lost.map((id) => `<span id="${esc(anchor(id))}"></span>`).join('')}Some messages here are replies to messages that are not in this export.</p>` : '',
      ranges.length > 0 ? '<h2>Messages</h2><ul>' : '',
      ...ranges.map((x) => `<li><a href="${href(x.page)}">${when(x.first)} to ${when(x.last)}</a> <small>${x.messages} message${x.messages === 1 ? '' : 's'}</small></li>\n`),
      ranges.length > 0 ? '</ul>' : '',
      found.length > 0 ? '<h2>Messages replied to from another page</h2>' : '',
      ...found.map((t) => `<p id="${esc(anchor(t.id))}"><a href="${href(t.page)}#${href(anchor(t.id))}">Message by ${esc(t.sender)}, ${when(t.at)}</a></p>\n`),
      ...html,
      TAIL,
    ], { type: 'text/html' }));
    await this.put(`${this.dir}/messages.json`, new Blob([
      `{"room":${JSON.stringify({
        id: room.id, kind: room.kind, name: room.name, topic: room.topic, created_at: iso(room.created_at), closed_at: iso(room.closed_at),
        members: r.detail?.members.map((m) => ({ id: m.user_id, name: this.names.get(m.user_id), role: m.role, joined_at: iso(m.joined_at) })),
        problems: whole.map((p) => ({ what: p.what, reason: p.reason })),
      })},`,
      long ? `"message_files":${JSON.stringify(ranges.map((x) => ({ file: x.json, from_seq: x.from, to_seq: x.to })))}}\n` : `"messages":[\n${json}\n]}\n`,
    ], { type: 'application/json' }));
  }
}

/** index.html: the rooms, and everything of the user's that is not in the export. */
export function indexHTML(x: { title: string; account: string; at: Date; parts: number; rooms: RoomExport[]; notes: string[]; incomplete: boolean }): Blob {
  const problems = x.rooms.flatMap((r) => r.problems.map((p) => ({ r, p })));
  const count = (n: number, one: string) => `${n} ${one}${n === 1 ? '' : 's'}`;
  return new Blob([
    head(x.title),
    `<h1>${esc(x.title)}</h1><p>Exported for ${esc(x.account)}. It goes up to ${when(x.at.getTime())}: messages sent after that are not included.</p>`,
    x.parts > 1 ? `<p>This export has ${x.parts} parts. Unpack them all and put their contents together in one folder, or links to files in other parts will not open.</p>` : '',
    ...x.notes.map((n) => `<p class="problem">${esc(n)}</p>`),
    '<p>Rooms you have left are not included.</p><h2>Rooms</h2><table>',
    ...x.rooms.map((r) => `<tr><td>${r.dir === undefined ? esc(roomTitle(r.room)) : `<a href="${href(`${r.dir}/${ROOM}`)}">${esc(roomTitle(r.room))}</a>`}</td><td>${r.dir === undefined ? 'Not exported' : `${count(r.messages, 'message')}, ${count(r.files, 'file')}`}</td></tr>`),
    `</table><h2>Not in this export</h2>`,
    problems.length === 0 ? `<p>${x.incomplete ? 'This export is not complete: the note above says why.' : 'Everything in these rooms was exported.'}</p>` : '<table><tr><th>Room</th><th>Sent</th><th>What</th><th>Why</th></tr>',
    ...problems.map(({ r, p }) => `<tr><td>${esc(roomTitle(r.room))}</td><td>${p.at === undefined ? '' : when(p.at)}${p.sender === undefined ? '' : ` ${esc(p.sender)}`}</td><td>${r.dir !== undefined && p.id !== undefined ? `<a href="${href(`${r.dir}/${p.page ?? ROOM}`)}#${href(anchor(p.id))}">${esc(p.what)}</a>` : esc(p.what)}</td><td>${esc(p.reason)}</td></tr>`),
    problems.length === 0 ? '' : '</table>',
    TAIL,
  ], { type: 'text/html' });
}
