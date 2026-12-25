import React, { useCallback, useEffect, useRef, useState } from 'react';
import { ChatRequestError, fetchRooms } from '../chat/client';
import { saveBlob } from '../chat/files';
import { keyringActive, wrapSecrets } from '../chat/keyring';
import { sortRooms } from '../chat/state';
import { formatBytes, type ChatRoomSummary } from '../chat/types';
import { KeyringLocked, useKeyringStatus } from '../components/chat/EncryptionIdentity';
import { LegalFooter } from '../components/LegalFooter';
import { LicenseFooter } from '../components/LicenseFooter';
import type { SessionUser } from '../dto';
import { roomTitle } from '../export/pages';
import { RoomsJoined, runExport, type Progress } from '../export/run';
import { adoptSignIn, someoneElse } from '../localData';

type State =
  | { kind: 'idle' }
  | { kind: 'running'; progress?: Progress; signedOut?: (again: boolean) => void; saved?: () => void }
  | { kind: 'done'; upTo: Date; problems: number; incomplete: boolean; stopped?: string };

const plural = (n: number, one: string) => `${n} ${one}${n === 1 ? '' : 's'}`;

const ASK_MS = 15_000;

/** Saves the user's own rooms as zip files, made in this browser (export/run.ts). `onAnotherAccount`
 * takes this page away: another person is signed in here now, and nothing that was read may stay. */
export const ExportPanel: React.FC<{ user: SessionUser; appName: string; onAnotherAccount: () => void }> = ({ user, appName, onAnotherAccount }) => {
  const keyring = useKeyringStatus();
  const [rooms, setRooms] = useState<ChatRoomSummary[] | null>(null);
  const [left, setLeft] = useState<ReadonlySet<string>>(new Set());
  const [state, setState] = useState<State>({ kind: 'idle' });
  // Only the newest part still has its zip: a large export would fill the memory otherwise.
  const [parts, setParts] = useState<{ zip?: Blob; name: string; size: number }[]>([]);
  const [error, setError] = useState('');
  const [joined, setJoined] = useState<ChatRoomSummary[]>([]);
  const run = useRef<AbortController | null>(null);

  const load = useCallback(async () => {
    setError('');
    try {
      setRooms(sortRooms(await fetchRooms()));
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Could not load rooms');
    }
  }, []);
  useEffect(() => {
    void load();
    return () => run.current?.abort();
  }, [load]);

  const running = state.kind === 'running';
  useEffect(() => {
    if (!running) return;
    const stay = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener('beforeunload', stay);
    return () => window.removeEventListener('beforeunload', stay);
  }, [running]);

  /** Ends the export when another person is signed in here now. Asked before anything is handed over. */
  const takenOver = (): boolean => {
    if (!someoneElse()) return false;
    end();
    return true;
  };
  const end = () => {
    run.current?.abort();
    onAnotherAccount();
  };

  /** Fails unless the server says that this person is still signed in: with a 401 when nobody is. */
  const checkPerson = async (signal: AbortSignal): Promise<void> => {
    let me: { authenticated?: boolean; reason?: string; user?: { id?: string; org_id?: string } };
    try {
      const res = await fetch('/api/auth/me', { signal: AbortSignal.any([signal, AbortSignal.timeout(ASK_MS)]) });
      if (!res.ok) throw new ChatRequestError(res.status, 'The server could not say who is signed in');
      me = await res.json() as typeof me;
    } catch (e) {
      signal.throwIfAborted();
      throw e instanceof ChatRequestError ? e : new ChatRequestError(0, 'The server could not be reached');
    }
    signal.throwIfAborted();
    // While this browser's new cookie is on its way the server is only asked again.
    if (!me.authenticated) throw new ChatRequestError(me.reason === 'renewed' ? 503 : 401, 'Nobody is signed in');
    if (me.user?.id !== user.id || me.user?.org_id !== user.org_id) end();
    else if (!takenOver()) adoptSignIn(user.id!); // it may be a later sign-in by now, whose end this tab has to hear of
    signal.throwIfAborted();
  };

  const chosen = rooms?.filter((r) => !left.has(r.id)) ?? [];

  const start = async () => {
    if (!user.id || !rooms) return;
    const mine = new AbortController();
    run.current = mine;
    // Whatever the run still says once it was cancelled changes nothing here.
    const show = (next: (s: State) => State) => { if (!mine.signal.aborted) setState(next); };
    setError('');
    setJoined([]);
    setParts([]);
    setState({ kind: 'running' });
    try {
      const result = await runExport({
        user: { id: user.id, name: user.display_name || user.username },
        appName,
        rooms: chosen,
        shown: rooms,
        secrets: keyringActive() ? await wrapSecrets() : undefined,
        signal: mine.signal,
        onProgress: (progress) => show((s) => ({ ...s, kind: 'running', progress })),
        onSignedOut: () => new Promise<boolean>((resolve) => {
          setNotYet('');
          show((s) => ({ ...s, kind: 'running', signedOut: (again) => {
            setState((now) => ({ ...now, signedOut: undefined }));
            resolve(again);
          } }));
          mine.signal.addEventListener('abort', () => resolve(false), { once: true });
        }),
        checkPerson: () => checkPerson(mine.signal),
        onPart: (zip, name, last) => {
          if (takenOver()) return;
          saveBlob(zip, name);
          setParts((p) => [...p, { zip, name, size: zip.size }]);
          if (last) return;
          // A browser may refuse a download without a word, so the person says when it is there.
          return new Promise<void>((resolve) => {
            show((s) => ({ ...s, kind: 'running', saved: () => {
              setParts((p) => p.map(({ name: n, size }) => ({ name: n, size })));
              setState((now) => ({ ...now, saved: undefined }));
              resolve();
            } }));
            mine.signal.addEventListener('abort', () => resolve(), { once: true });
          });
        },
      });
      show(() => ({ kind: 'done', ...result }));
    } catch (e) {
      if (mine.signal.aborted) return;
      setState({ kind: 'idle' });
      if (e instanceof RoomsJoined) {
        setRooms(sortRooms(e.rooms));
        setJoined(e.joined);
        return;
      }
      setError(e instanceof Error ? e.message : 'The export failed');
    }
  };

  // Signing in again happens in another tab, because this one holds what was read so far.
  const [notYet, setNotYet] = useState('');
  const [asking, setAsking] = useState(false);
  const goOn = async (resume: (again: boolean) => void) => {
    const signal = run.current!.signal;
    setNotYet('');
    setAsking(true);
    try {
      await checkPerson(signal);
      resume(true);
    } catch (e) {
      if (!signal.aborted) setNotYet(e instanceof ChatRequestError && e.status === 401 ? 'You are not signed in yet.' : 'The server could not be reached. Try again.');
    } finally {
      setAsking(false);
    }
  };

  const cancel = () => {
    run.current?.abort();
    setState({ kind: 'idle' });
  };

  const { progress, signedOut, saved } = state.kind === 'running' ? state : {};
  return (
    <section className="panel" aria-labelledby="export-title" style={{ display: 'flex', flexDirection: 'column', gap: '12px', fontSize: '14px', overflowWrap: 'anywhere' }}>
      <h2 id="export-title" style={{ fontSize: '15px' }}>Export your messages</h2>
      <p style={{ color: 'var(--ink)', fontSize: '13px' }}>
        Saves the messages and files of the rooms you are in as zip files you can read without {appName}. They are opened in
        this browser and saved unencrypted, so keep them somewhere safe. Rooms you have left are not included.
      </p>
      {keyring.kind === 'locked' && (
        <>
          <KeyringLocked code={keyring.code} />
          <p>Unlock first. Without it, messages whose keys are not in this browser cannot be read and are only listed.</p>
        </>
      )}
      {error && (
        <div className="dr-alert dr-alert-error" role="alert">
          <span>{error}</span>
          {!rooms && <button type="button" className="btn-secondary" onClick={() => void load()}>Try again</button>}
        </div>
      )}
      {joined.length > 0 && (
        <div className="dr-alert dr-alert-warn" role="alert">
          <span>
            Nothing was exported yet. Since this page was opened you joined {joined.map(roomTitle).join(', ')}. The list below is up to
            date now, and new rooms are selected: change it if you like, then press Export again.
          </span>
        </div>
      )}
      {rooms?.length === 0 && <p>You are in no rooms, so there is nothing to export.</p>}
      {rooms && rooms.length > 0 && (
        <fieldset disabled={running} style={{ border: '1px solid var(--line)', borderRadius: '6px', padding: '8px 12px', maxHeight: '16rem', overflowY: 'auto', minWidth: 0 }}>
          <legend style={{ padding: '0 4px' }}>Rooms ({chosen.length} of {rooms.length})</legend>
          <label style={{ display: 'flex', gap: '8px', alignItems: 'center' }}>
            <input type="checkbox" checked={left.size === 0} onChange={(e) => setLeft(e.target.checked ? new Set() : new Set(rooms.map((r) => r.id)))} />
            <strong>All rooms</strong>
          </label>
          {rooms.map((r) => (
            <label key={r.id} style={{ display: 'flex', gap: '8px', alignItems: 'center', overflowWrap: 'anywhere' }}>
              <input
                type="checkbox"
                checked={!left.has(r.id)}
                onChange={(e) => {
                  const next = new Set(left);
                  if (e.target.checked) next.delete(r.id);
                  else next.add(r.id);
                  setLeft(next);
                }}
              />
              {roomTitle(r)}
            </label>
          ))}
        </fieldset>
      )}
      {rooms && rooms.length > 0 && (
        <div style={{ display: 'flex', gap: '8px' }}>
          {running
            ? <button type="button" className="btn-secondary" onClick={cancel}>Cancel</button>
            : <button type="button" disabled={chosen.length === 0 || keyring.kind === 'loading'} onClick={() => void start()}>Export</button>}
        </div>
      )}
      <div role="status">
        {running && !signedOut && !saved && (
          <p>
            {progress
              ? `${progress.done} of ${plural(progress.rooms, 'room')} done: ${plural(progress.messages, 'message')}, ${plural(progress.files, 'file')}.${progress.room ? ` Reading ${progress.room}…` : ''}`
              : 'Opening your keys…'}
            {' '}Keep this page open. A large export comes in parts, and after each part you are asked whether it was saved.
          </p>
        )}
        {state.kind === 'done' && (
          <p>
            {state.stopped ?? (state.incomplete ? 'The export is not complete.' : 'The export is complete.')} It goes up to {state.upTo.toLocaleString()}: messages sent after that are not included.
            {state.problems > 0 && ` ${plural(state.problems, 'item')} could not be exported: index.html in the ${parts.length > 1 ? 'last part' : 'zip'} lists what and why.`}
            {state.problems === 0 && state.incomplete && ` index.html in the ${parts.length > 1 ? 'last part' : 'zip'} says why.`}
            {parts.length > 1 && ` It has ${parts.length} parts: unpack them all and put their contents together in one folder.`}
          </p>
        )}
      </div>
      {signedOut && (
        <div className="dr-alert dr-alert-warn" role="alert" style={{ flexWrap: 'wrap' }}>
          <span>Your sign-in ended, so the export is waiting. Sign in again in a new tab, then come back here and go on. {notYet}</span>
          <a href="/" target="_blank" rel="noopener">Sign in again</a>
          <button type="button" disabled={asking} onClick={() => void goOn(signedOut)}>Go on</button>
          <button type="button" className="btn-secondary" onClick={() => { if (!takenOver()) signedOut(false); }}>Stop here and save what was read</button>
        </div>
      )}
      {saved && !signedOut && (
        <div className="dr-alert dr-alert-warn" role="alert" style={{ flexWrap: 'wrap' }}>
          <span>
            Part {parts.length} is finished, and the export is waiting. This page keeps only the newest part: check that the
            file is in your downloads and save it again if it is not. Then go on.
          </span>
          <button type="button" onClick={saved}>It is saved, go on</button>
        </div>
      )}
      {parts.length > 0 && (
        <ul style={{ margin: 0, paddingLeft: '18px' }}>
          {parts.map((p) => (
            <li key={p.name} style={{ overflowWrap: 'anywhere' }}>
              {p.name} ({formatBytes(p.size)}){' '}
              {p.zip && <button type="button" className="btn-secondary" onClick={() => { if (p.zip && !takenOver()) saveBlob(p.zip, p.name); }}>Save again</button>}
            </li>
          ))}
        </ul>
      )}
    </section>
  );
};

/** The whole app for a sign-in that may only export (`export_only` from /api/auth/me). */
export const ExportOnly: React.FC<{ user: SessionUser; appName: string; version?: string; error?: React.ReactNode; onLogout: () => void; onAnotherAccount: () => void }> = ({ user, appName, version, error, onLogout, onAnotherAccount }) => (
  <main className="ky-content" style={{ maxWidth: '760px', margin: '0 auto', padding: '32px 20px', display: 'flex', flexDirection: 'column', gap: '16px' }}>
    <header style={{ display: 'flex', alignItems: 'center', gap: '10px', flexWrap: 'wrap' }}>
      <img src="/app-icon.png" width={32} height={32} alt="" />
      <h1 style={{ fontSize: '20px', flex: 1, minWidth: 0, overflowWrap: 'anywhere' }}>{appName}</h1>
      <button type="button" className="btn-secondary" onClick={onLogout}>Sign out</button>
    </header>
    <p>
      {appName} is not available to your organization at the moment, but you can still save your own messages and files.
      This sign-in lasts one hour. An export that takes longer waits until you have signed in again.
    </p>
    {error}
    <ExportPanel user={user} appName={appName} onAnotherAccount={onAnotherAccount} />
    <LicenseFooter version={version} className="ky-content-foot" />
    <LegalFooter />
  </main>
);
