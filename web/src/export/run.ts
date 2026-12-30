// Exports the signed-in user's rooms: messages and files are read page by page, opened in this
// browser and handed over as zip files. It only reads: no device is made and the server gets
// nothing. Whatever cannot be read is named in the export, never left out silently.
import { ChatRequestError, fetchDirectoryUsers, fetchRoomDetail, fetchRooms, fetchSealedMessages } from '../chat/client';
import { KeyServerError, KeyServerUnavailable, openHistory, openMessage } from '../chat/e2ee';
import { DownloadFailed, limiter, openPlain, openSealed } from '../chat/files';
import { isRestoreNumber, RESTORE_GAP } from '../chat/state';
import type { ChatMessage, ChatRoomSummary } from '../chat/types';
import { attachmentView } from '../components/chat/MessageRow';
import { cleanName } from '../crypto/attachments';
import type { KeyringWrapSecrets } from '../crypto/identity';
import { sleep } from '../crypto/records';
import { indexHTML, roomTitle, RoomWriter, senderName, type Entry, type ExportedFile, type RoomExport } from './pages';
import { crc32, ZipWriter } from './zip';

/** A part is closed once the next file would take it past this. */
const PART_BYTES = 200 << 20;
const PART_FILES = 60_000;
const PAGE = 100;
/** The messages of one file of a room; a longer room is several. */
const RANGE = 1_000;
/** At most four pages a second and two files at once, so an export leaves the server room for others. */
const PAGE_GAP_MS = 250;
const FILES_AT_ONCE = 2;
/** How long to wait before each new try while the server is busy or away. */
const WAITS_MS = [2_000, 5_000, 10_000, 20_000, 30_000];

/** The export cannot go on: what it has so far is still handed over, and the message says why. */
class Stopped extends Error {}
const SIGNED_OUT = 'Your sign-in ended before the export was complete. Sign in again and export the rooms that are missing.';
const NO_ACCESS = 'Your access has ended, so the export is not complete.';
const AWAY = 'The server could not be reached, so the export is not complete. Try again later and export the rooms that are missing.';

/** The status of an answer, 0 for no answer at all, undefined for anything that is not about the server. */
function statusOf(e: unknown): number | undefined {
  if (e instanceof ChatRequestError || e instanceof KeyServerError || e instanceof KeyServerUnavailable || e instanceof DownloadFailed) return e.status;
  return e instanceof TypeError ? 0 : undefined; // what fetch throws when the network fails
}
const busy = (status: number | undefined) => status === 0 || status === 429 || (status !== undefined && status >= 500);
const text = (e: unknown) => (e instanceof Error && e.message ? e.message : 'It could not be read.');

export interface Progress { room: string; done: number; rooms: number; messages: number; files: number }

export interface ExportRequest {
  user: { id: string; name: string };
  appName: string;
  /** The rooms chosen from the ones that were shown. */
  rooms: ChatRoomSummary[];
  shown: ChatRoomSummary[];
  /** The secrets from the account's key, which open the key backup. */
  secrets?: KeyringWrapSecrets;
  signal: AbortSignal;
  onProgress: (p: Progress) => void;
  /** The sign-in ended. Answers true once the same person is signed in again, false to stop here (also when cancelled). */
  onSignedOut: () => Promise<boolean>;
  /** Asked before each zip is handed over. Fails with a 401 when nobody is signed in, and cancels
   * the export when it is somebody else. */
  checkPerson: () => Promise<void>;
  /** Takes each finished zip. The export goes on once it answers, and keeps nothing of a part it handed over. */
  onPart: (zip: Blob, name: string, last: boolean) => Promise<void> | void;
  partBytes?: number;
  rangeSize?: number;
}

/** Nothing was started: the user is in rooms now that were not shown when they chose. */
export class RoomsJoined extends Error {
  constructor(readonly rooms: ChatRoomSummary[], readonly joined: ChatRoomSummary[]) {
    super('You joined rooms since this list was loaded.');
  }
}

const two = (n: number) => String(n).padStart(2, '0');

/** A name every system can store: cleanName, without what Windows refuses, at most 80 characters with its extension. */
function diskName(name: string): string {
  const s = Array.from(cleanName(name).replace(/[<>:"|?*]/g, '_'));
  const dot = s.lastIndexOf('.');
  const ext = dot > 0 && s.length - dot <= 12 ? s.slice(dot) : [];
  const short = s.length <= 80 ? s : [...s.slice(0, 80 - ext.length), ...ext];
  return short.join('').replace(/[. ]+$/, '_');
}

/** Runs the export; answers up to when it goes, how much is missing, whether anything is or may be,
 * and, when it had to stop early, why. */
export async function runExport(req: ExportRequest): Promise<{ upTo: Date; problems: number; incomplete: boolean; stopped?: string }> {
  const { signal, partBytes = PART_BYTES, rangeSize = RANGE } = req;

  // --- Asking the server ---

  // Waits out a server that is busy or away, and a sign-in that ended (one question for all requests
  // it stopped); one that is not renewed or may not export, or a server that stays away, stops the export.
  let renewing: Promise<boolean> | undefined;
  const patient = async <T>(ask: () => Promise<T>): Promise<T> => {
    for (let i = 0; ;) {
      signal.throwIfAborted();
      try {
        return await ask();
      } catch (e) {
        signal.throwIfAborted();
        const status = statusOf(e);
        if (status === 401) {
          // A "no" stays: the requests still running when the export stops do not ask again.
          renewing ??= req.onSignedOut().then((again) => {
            if (again) renewing = undefined;
            return again;
          });
          if (await renewing) continue;
        }
        if (status === 401 || status === 403) throw new Stopped(status === 403 ? NO_ACCESS : SIGNED_OUT);
        if (!busy(status)) throw e;
        if (i < WAITS_MS.length) await sleep(WAITS_MS[i++], signal);
        // A 500 is about what was asked for; anything else is the server as a whole.
        else throw status === 500 ? e : new Stopped(AWAY);
      }
    }
  };
  let nextPage = 0;
  const paced = async <T>(ask: () => Promise<T>): Promise<T> => patient(async () => {
    const wait = nextPage - Date.now();
    nextPage = Math.max(nextPage, Date.now()) + PAGE_GAP_MS;
    if (wait > 0) await sleep(wait, signal);
    nextPage = Math.max(nextPage, Date.now() + PAGE_GAP_MS); // a late start moves the next one too
    return ask();
  });

  // --- What to export: the rooms as they stand now, not as they were when the list was shown ---

  let at = new Date();
  const now = await patient(() => {
    at = new Date();
    return fetchRooms();
  });
  const joined = now.filter((n) => !req.shown.some((s) => s.id === n.id));
  if (joined.length > 0) throw new RoomsJoined(now, joined);
  // A chosen room that is gone stays in, and is listed as no longer available.
  const rooms = req.rooms.map((r) => now.find((n) => n.id === r.id) ?? r);
  const base = `${diskName(req.appName).replace(/\s+/g, '-').toLowerCase()}-export-${at.getFullYear()}-${two(at.getMonth() + 1)}-${two(at.getDate())}-${two(at.getHours())}${two(at.getMinutes())}`;

  // --- The zip files ---

  let zip = new ZipWriter(at);
  let parts = 0;
  let stopped: Stopped | undefined;
  let incomplete: boolean | undefined; // known once every room was read
  // Nothing is handed over while it is open who is signed in, except once the export has stopped:
  // then one question is enough, because only somebody else's sign-in keeps the person from what was read.
  const checkPerson = async () => {
    let ask = !stopped;
    try {
      while (ask) {
        if (renewing && !(await renewing)) throw new Stopped(SIGNED_OUT);
        await patient(req.checkPerson);
        ask = renewing !== undefined; // another request found the sign-in ended meanwhile
      }
      if (!stopped) return;
    } catch (e) {
      signal.throwIfAborted();
      if (incomplete === undefined) stopped = e instanceof Stopped ? e : new Stopped(AWAY); // else everything was read
    }
    await req.checkPerson().catch(() => undefined);
  };
  const closePart = async (last: boolean) => {
    await checkPerson();
    signal.throwIfAborted();
    parts++;
    const done = zip.finish();
    zip = new ZipWriter(at);
    // The name of the last file says whether everything asked for is in the export.
    await req.onPart(done, `${base}${last && parts === 1 ? '' : `-part-${parts}`}${last && incomplete ? '-incomplete' : ''}.zip`, last);
    signal.throwIfAborted();
  };
  const full = (next: number) => zip.count > 0 && (zip.size + next > partBytes || zip.count >= PART_FILES);
  // One at a time: files that finish together never share a place, and wait while a part is handed over.
  const writing = limiter(1);
  const add = async (path: string, data: Blob) => {
    const crc = await crc32(data);
    await writing(async () => { // refuses once cancelled, so nothing more is handed over
      if (full(data.size)) await closePart(false);
      zip.add(path, data, crc);
    }, signal);
  };

  // --- Reading ---

  const { opener, backupProblem } = await openHistory(req.user.id, req.secrets, signal, paced);
  if (backupProblem instanceof Stopped) throw backupProblem;
  const notes = backupProblem === undefined ? [] : [`Your key backup could not be read, so messages it holds the keys to may be missing: ${text(backupProblem)}`];
  const names = new Map((await patient(fetchDirectoryUsers)).map((u) => [u.id, u.display_name || u.username]));

  const results: RoomExport[] = [];
  const total = { messages: 0, files: 0 };
  const report = (room: string) => req.onProgress({ room, done: results.length, rooms: rooms.length, ...total });
  const slots = limiter(FILES_AT_ONCE);

  const readFile = async (dir: string, m: ChatMessage, n: number, f: { name: string; mime_type: string; size: number }, open: () => Promise<Blob>): Promise<ExportedFile> => {
    const about = { name: f.name, mime_type: f.mime_type, size: f.size };
    const path = `${dir}/files/${m.seq}-${n}-${diskName(f.name)}`;
    try {
      await slots(async () => {
        if (stopped) throw stopped;
        await add(path, await patient(open));
      }, signal);
      total.files++;
      return { ...about, path };
    } catch (e) {
      if (e instanceof Stopped) stopped = e;
      return { ...about, problem: e instanceof Stopped ? 'The export stopped before this file.' : text(e) };
    }
  };

  const readMessage = async (dir: string, sealed: ChatMessage): Promise<Entry> => {
    const m = await openMessage(sealed, opener);
    const view = attachmentView(m.deleted_at ? { ...m, attachments: [] } : m);
    const files = await Promise.all([
      ...view.sealed.map((f) => ({ f, open: () => openSealed(f, 'file', 'application/octet-stream', signal) })),
      ...view.plain.map((a) => ({ f: { name: a.filename, mime_type: a.mime_type, size: a.size_bytes }, open: () => openPlain(a, signal) })),
    ].map(({ f, open }, i) => readFile(dir, m, i + 1, f, open)));
    for (const f of view.missing) files.push({ name: f.name, mime_type: f.mime_type, size: f.size, problem: 'The server no longer has this file.' });
    const problem = m.e2ee?.kind === 'waiting' ? 'This message could not be read: its key is not in this browser or in your key backup.'
      : m.e2ee?.kind === 'failed' ? m.e2ee.reason
        : view.unreadable ? view.unreadable.reason
          : view.unnamed > 0 ? 'The server lists files that this message does not name; they were left out.' : undefined;
    // The file keys and the sealed text are not needed any more; a long room keeps only what is written.
    return { msg: { ...m, envelope: undefined, original: undefined, files: undefined, attachments: [] }, files, problem };
  };

  // Decides whether a room is complete. The server numbers a room's messages 1, 2, 3 … and a deleted
  // message keeps its number, so every number below `before` has to arrive: what does not is a problem
  // of the room, whatever the server says about having more.
  const readRoom = async (r: RoomExport, dir: string): Promise<void> => {
    const out = new RoomWriter(r, dir, names, add, rangeSize, req.user.id);
    r.dir = dir;
    const missing = (from: number, to: number) => {
      const p = isRestoreNumber(to) && to - from + 1 >= RESTORE_GAP // the numbers jump there; two restores may lie close together
        ? { what: 'Messages of this room', reason: `The server was restored from a backup on ${new Date(to).toLocaleString()}. Messages from the time before that may be missing.` }
        : { what: from === to ? `Message number ${from}` : `Messages number ${from} to ${to}`, reason: 'The server did not send them.' };
      r.problems.push(p);
      out.gap(p);
    };
    // The messages below this one are still to be read; 1 when there are none.
    let before = r.room.last_seq + 1;
    try {
      r.detail = await patient(() => fetchRoomDetail(r.room.id, signal));
      // Newest first, from where the room stood when the list was read.
      while (before > 1) {
        if (stopped) throw stopped;
        const page = await paced(() => fetchSealedMessages(r.room.id, { before, limit: PAGE, primary: true, signal }));
        const newest = page.messages.at(-1);
        if (page.messages.some((m, i) => m.room_id !== r.room.id || m.seq < 1 || (i > 0 && m.seq <= page.messages[i - 1].seq)) || (newest && newest.seq >= before)) {
          throw new Error('The server sent other messages than the ones asked for.');
        }
        if (page.has_more && !newest) throw new Error('The server did not list older messages.');
        const read = await Promise.all(page.messages.map((m) => readMessage(dir, m)));
        signal.throwIfAborted();
        for (const e of read.reverse()) {
          if (e.msg.seq < before - 1) missing(e.msg.seq + 1, before - 1);
          note(r, e, await out.add(e));
          before = e.msg.seq;
          r.messages++;
          total.messages++;
        }
        report(roomTitle(r.room));
        if (!page.has_more) {
          if (before > 1) missing(1, before - 1);
          before = 1;
        }
      }
    } catch (e) {
      signal.throwIfAborted();
      if (e instanceof Stopped) stopped = e;
      r.problems.push({
        what: r.messages > 0 ? 'Older messages of this room' : 'The messages of this room',
        reason: e instanceof Stopped ? 'The export stopped before them.' : statusOf(e) === 404 ? 'This room is no longer available to you.' : text(e),
      });
    }
    r.problems.sort((a, b) => (a.at ?? 0) - (b.at ?? 0)); // the room itself, then its messages, oldest first
    await out.finish();
    r.detail = undefined; // written; the index needs only the counts and the problems
  };

  /** Counts a message's files, and lists what could not be read of it. */
  const note = (r: RoomExport, e: Entry, page: string) => {
    const about = { id: e.msg.id, page, at: e.msg.created_at, sender: senderName(e.msg) };
    if (e.problem) r.problems.push({ ...about, what: 'Message', reason: e.problem });
    for (const f of e.files) {
      if (f.problem) r.problems.push({ ...about, what: `File: ${f.name}`, reason: f.problem });
      else r.files++;
    }
  };

  const width = String(rooms.length).length;
  for (const [i, room] of rooms.entries()) {
    const r: RoomExport = { room, messages: 0, files: 0, problems: [] };
    report(roomTitle(room));
    if (stopped) {
      r.problems.push({ what: 'The whole room', reason: 'The export stopped before it.' });
    } else {
      await readRoom(r, `rooms/${String(i + 1).padStart(width, '0')}-${diskName(roomTitle(room))}`);
    }
    results.push(r);
  }
  if (stopped) notes.unshift(stopped.message);
  const problems = results.reduce((n, r) => n + r.problems.length, 0);
  incomplete = notes.length > 0 || problems > 0;
  // Counted before it is added: the index can itself open the last part.
  const index = (n: number) => indexHTML({ title: `${req.appName} export`, account: req.user.name, at, parts: n, rooms: results, notes, incomplete: incomplete === true });
  if (full(index(parts + 1).size)) await closePart(false);
  await add('index.html', index(parts + 1));
  await closePart(true);
  report('');
  return { upTo: at, problems, incomplete, stopped: (stopped as Stopped | undefined)?.message };
}
