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
  seq?: number;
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

// Built a few hundred messages at a time, so a long room never needs one huge string.
const CHUNK = 500;
function chunked(entries: Entry[], one: (e: Entry, i: number) => string): string[] {
  const out: string[] = [];
  for (let i = 0; i < entries.length; i += CHUNK) out.push(entries.slice(i, i + CHUNK).map((e, k) => one(e, i + k)).join(''));
  return out;
}

function fileHTML(f: ExportedFile, dir: string): string {
  if (f.path === undefined) return `<p class="problem">File: ${esc(f.name)} (not in this export: ${esc(f.problem ?? '')})</p>`;
  return `<p>File: <a href="${href(f.path.slice(dir.length + 1))}" download>${esc(f.name)}</a> <small>${f.size} bytes</small></p>`;
}

function messageHTML(e: Entry, dir: string, names: ReadonlyMap<string, string>, seqs: ReadonlyMap<string, number>): string {
  const m = e.msg;
  const notes = [plaintextLabel(m), trustLabel(m)].filter((n): n is string => n !== null);
  const replied = m.reply_to_id && !m.deleted_at ? seqs.get(m.reply_to_id) : undefined;
  return `<article id="m-${m.seq}"><strong>${esc(senderName(m))}</strong> ${when(m.created_at)}${m.edited_at && !m.deleted_at ? ' <small>(edited)</small>' : ''}` +
    (m.reply_to_id && !m.deleted_at ? `<br><small>${replied === undefined ? 'Reply to a message that is not in this export' : `<a href="#m-${replied}">Reply to an earlier message</a>`}</small>` : '') +
    (m.deleted_at ? '<p><em>Message deleted</em></p>' : m.body ? `<p>${esc(m.body)}</p>` : '') +
    (e.problem ? `<p class="problem">${esc(e.problem)}</p>` : '') +
    e.files.map((f) => fileHTML(f, dir)).join('') +
    (m.reactions.length > 0 ? `<p><small>${m.reactions.map((r) => `${esc(r.emoji)} ${esc(r.user_ids.map((u) => names.get(u) ?? u).join(', '))}`).join(' · ')}</small></p>` : '') +
    (notes.length > 0 ? `<p><small>${esc(notes.join(' · '))}</small></p>` : '') +
    '</article>\n';
}

/** messages.html of a room; entries oldest first. */
export function roomHTML(r: RoomExport, dir: string, entries: Entry[], names: ReadonlyMap<string, string>): Blob {
  const seqs = new Map(entries.map((e) => [e.msg.id, e.msg.seq]));
  const members = r.detail?.members.map((m) => names.get(m.user_id) ?? m.user_id) ?? [];
  const whole = r.problems.filter((p) => p.seq === undefined);
  return new Blob([
    head(roomTitle(r.room)),
    `<p><a href="../../index.html">All rooms</a></p><h1>${esc(roomTitle(r.room))}</h1>`,
    r.room.topic ? `<p>${esc(r.room.topic)}</p>` : '',
    members.length > 0 ? `<p><small>Members: ${esc(members.join(', '))}</small></p>` : '',
    ...whole.map((p) => `<p class="problem">${esc(p.what)}: ${esc(p.reason)}</p>`),
    ...chunked(entries, (e) => messageHTML(e, dir, names, seqs)),
    TAIL,
  ], { type: 'text/html' });
}

const iso = (ms: number | undefined) => (ms === undefined ? undefined : new Date(ms).toISOString());

/** messages.json of a room: the same, for another program to read. */
export function roomJSON(r: RoomExport, entries: Entry[], names: ReadonlyMap<string, string>): Blob {
  const { room } = r;
  const about = {
    id: room.id, kind: room.kind, name: room.name, topic: room.topic, created_at: iso(room.created_at), closed_at: iso(room.closed_at),
    members: r.detail?.members.map((m) => ({ id: m.user_id, name: names.get(m.user_id), role: m.role, joined_at: iso(m.joined_at) })),
    problems: r.problems.filter((p) => p.seq === undefined).map((p) => ({ what: p.what, reason: p.reason })),
  };
  const message = ({ msg: m, files, problem }: Entry) => JSON.stringify({
    id: m.id, seq: m.seq, sent_at: iso(m.created_at), edited_at: iso(m.edited_at), deleted_at: iso(m.deleted_at),
    sender_id: m.sender_id, sender: senderName(m), reply_to_id: m.reply_to_id, text: m.body, encrypted: m.encoding === 'e2ee_room_v1',
    problem, notes: [plaintextLabel(m), trustLabel(m)].filter((n) => n !== null),
    files, reactions: m.reactions.map((x) => ({ emoji: x.emoji, user_ids: x.user_ids })),
  });
  return new Blob([
    `{"room":${JSON.stringify(about)},"messages":[\n`,
    ...chunked(entries, (e, i) => `${i > 0 ? ',\n' : ''}${message(e)}`),
    '\n]}\n',
  ], { type: 'application/json' });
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
    ...problems.map(({ r, p }) => `<tr><td>${esc(roomTitle(r.room))}</td><td>${p.at === undefined ? '' : when(p.at)}${p.sender === undefined ? '' : ` ${esc(p.sender)}`}</td><td>${r.dir !== undefined && p.seq !== undefined ? `<a href="${href(`${r.dir}/messages.html`)}#m-${p.seq}">${esc(p.what)}</a>` : esc(p.what)}</td><td>${esc(p.reason)}</td></tr>`),
    problems.length === 0 ? '' : '</table>',
    TAIL,
  ], { type: 'text/html' });
}
