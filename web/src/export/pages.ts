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
  /** The message it belongs to; absent for the room itself. */
  id?: string;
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
table{border-collapse:collapse;width:100%}td,th{text-align:left;padding:.3rem .5rem;border-top:1px solid #8884;overflow-wrap:anywhere;vertical-align:top}
</style></head><body>
`;
const TAIL = '</body></html>\n';

const anchor = (id: string) => `m-${id}`;

function fileHTML(f: ExportedFile, dir: string): string {
  if (f.path === undefined) return `<p class="problem">File: ${esc(f.name)} (not in this export: ${esc(f.problem ?? '')})</p>`;
  return `<p>File: <a href="${href(f.path.slice(dir.length + 1))}" download>${esc(f.name)}</a> <small>${f.size} bytes</small></p>`;
}

function messageHTML(e: Entry, dir: string, names: ReadonlyMap<string, string>): string {
  const m = e.msg;
  const notes = [plaintextLabel(m), trustLabel(m)].filter((n): n is string => n !== null);
  return `<article id="${esc(anchor(m.id))}"><strong>${esc(senderName(m))}</strong> ${when(m.created_at)}${m.edited_at && !m.deleted_at ? ' <small>(edited)</small>' : ''}` +
    (m.reply_to_id && !m.deleted_at ? `<br><small><a href="#${href(anchor(m.reply_to_id))}">Reply to an earlier message</a></small>` : '') +
    (m.deleted_at ? '<p><em>Message deleted</em></p>' : m.body ? `<p>${esc(m.body)}</p>` : '') +
    (e.problem ? `<p class="problem">${esc(e.problem)}</p>` : '') +
    e.files.map((f) => fileHTML(f, dir)).join('') +
    (m.reactions.length > 0 ? `<p><small>${m.reactions.map((r) => `${esc(r.emoji)} ${esc(r.user_ids.map((u) => names.get(u) ?? u).join(', '))}`).join(' · ')}</small></p>` : '') +
    (notes.length > 0 ? `<p><small>${esc(notes.join(' · '))}</small></p>` : '') +
    '</article>\n';
}

const iso = (ms: number | undefined) => (ms === undefined ? undefined : new Date(ms).toISOString());

function messageJSON({ msg: m, files, problem }: Entry): string {
  return JSON.stringify({
    id: m.id, seq: m.seq, sent_at: iso(m.created_at), edited_at: iso(m.edited_at), deleted_at: iso(m.deleted_at),
    sender_id: m.sender_id, sender: senderName(m), reply_to_id: m.reply_to_id, text: m.body, encrypted: m.encoding === 'e2ee_room_v1',
    problem, notes: [plaintextLabel(m), trustLabel(m)].filter((n) => n !== null),
    files, reactions: m.reactions.map((x) => ({ emoji: x.emoji, user_ids: x.user_ids })),
  });
}

/**
 * messages.html and messages.json of a room (the same, for another program to read), written as its
 * pages arrive, newest page first. Each page becomes two Blobs at once, so of a long room only these
 * are held and none of its messages.
 */
export class RoomWriter {
  private readonly html: Blob[] = [];
  private readonly json: Blob[] = [];
  /** Messages that were replied to and not written yet. */
  private readonly awaited = new Set<string>();

  constructor(private readonly dir: string, private readonly names: ReadonlyMap<string, string>) {}

  /** Adds messages, oldest first, that are all older than those added before. */
  add(entries: Entry[]): void {
    if (entries.length === 0) return;
    for (const { msg } of entries) if (msg.reply_to_id && !msg.deleted_at) this.awaited.add(msg.reply_to_id);
    for (const { msg } of entries) this.awaited.delete(msg.id);
    this.html.push(new Blob([entries.map((e) => messageHTML(e, this.dir, this.names)).join('')]));
    this.json.push(new Blob([(this.json.length > 0 ? [...entries.map(messageJSON), ''] : entries.map(messageJSON)).join(',\n')]));
  }

  /** Marks where messages are missing: older than those added before, newer than the next ones. */
  gap(problem: Problem): void {
    this.html.push(new Blob([`<p class="problem">${esc(problem.what)}: ${esc(problem.reason)}</p>`]));
  }

  finish(r: RoomExport): { html: Blob; json: Blob } {
    const { room } = r;
    const members = r.detail?.members.map((m) => this.names.get(m.user_id) ?? m.user_id) ?? [];
    const whole = r.problems.filter((p) => p.id === undefined);
    const about = {
      id: room.id, kind: room.kind, name: room.name, topic: room.topic, created_at: iso(room.created_at), closed_at: iso(room.closed_at),
      members: r.detail?.members.map((m) => ({ id: m.user_id, name: this.names.get(m.user_id), role: m.role, joined_at: iso(m.joined_at) })),
      problems: whole.map((p) => ({ what: p.what, reason: p.reason })),
    };
    return {
      html: new Blob([
        head(roomTitle(room)),
        `<p><a href="../../index.html">All rooms</a></p><h1>${esc(roomTitle(room))}</h1>`,
        room.topic ? `<p>${esc(room.topic)}</p>` : '',
        members.length > 0 ? `<p><small>Members: ${esc(members.join(', '))}</small></p>` : '',
        ...whole.map((p) => `<p class="problem">${esc(p.what)}: ${esc(p.reason)}</p>`),
        // Where the links of replies to messages that are missing lead.
        this.awaited.size > 0 ? `<p class="problem">${[...this.awaited].map((id) => `<span id="${esc(anchor(id))}"></span>`).join('')}Some messages here are replies to messages that are not in this export.</p>` : '',
        ...this.html.reverse(),
        TAIL,
      ], { type: 'text/html' }),
      json: new Blob([`{"room":${JSON.stringify(about)},"messages":[\n`, ...this.json.reverse(), '\n]}\n'], { type: 'application/json' }),
    };
  }
}

/** index.html: the rooms, and everything of the user's that is not in the export. */
export function indexHTML(x: { title: string; account: string; at: Date; parts: number; rooms: RoomExport[]; notes: string[] }): Blob {
  const problems = x.rooms.flatMap((r) => r.problems.map((p) => ({ r, p })));
  const count = (n: number, one: string) => `${n} ${one}${n === 1 ? '' : 's'}`;
  return new Blob([
    head(x.title),
    `<h1>${esc(x.title)}</h1><p>Exported for ${esc(x.account)} on ${when(x.at.getTime())}.</p>`,
    x.parts > 1 ? `<p>This export has ${x.parts} parts. Unpack them all and put their contents together in one folder, or links to files in other parts will not open.</p>` : '',
    ...x.notes.map((n) => `<p class="problem">${esc(n)}</p>`),
    '<p>Rooms you have left are not included.</p><h2>Rooms</h2><table>',
    ...x.rooms.map((r) => `<tr><td>${r.dir === undefined ? esc(roomTitle(r.room)) : `<a href="${href(`${r.dir}/messages.html`)}">${esc(roomTitle(r.room))}</a>`}</td><td>${r.dir === undefined ? 'Not exported' : `${count(r.messages, 'message')}, ${count(r.files, 'file')}`}</td></tr>`),
    `</table><h2>Not in this export</h2>`,
    problems.length === 0 ? '<p>Everything in these rooms was exported.</p>' : '<table><tr><th>Room</th><th>Sent</th><th>What</th><th>Why</th></tr>',
    ...problems.map(({ r, p }) => `<tr><td>${esc(roomTitle(r.room))}</td><td>${p.at === undefined ? '' : when(p.at)}${p.sender === undefined ? '' : ` ${esc(p.sender)}`}</td><td>${r.dir !== undefined && p.id !== undefined ? `<a href="${href(`${r.dir}/messages.html`)}#${href(anchor(p.id))}">${esc(p.what)}</a>` : esc(p.what)}</td><td>${esc(p.reason)}</td></tr>`),
    problems.length === 0 ? '' : '</table>',
    TAIL,
  ], { type: 'text/html' });
}
