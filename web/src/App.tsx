import { LoginLoader } from './LoginLoader';
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Loader2, Mic, MicOff } from 'lucide-react';
import { AppHeader } from './components/AppHeader';
import { Dashboard } from './pages/Dashboard';
import { HostedSignIn, Login } from './pages/Login';
import { ChangePassword } from './pages/ChangePassword';
import { Backup } from './pages/Backup';
import { SCIMAdmin } from './pages/SCIMAdmin';
import { Agents } from './pages/Agents';
import { Settings } from './pages/Settings';
import { Health } from './pages/Health';
import { Audit } from './pages/Audit';
import { ExportOnly, ExportPanel } from './pages/Export';
import { ConfirmItsYou } from './components/ConfirmItsYou';
import { TwoFactorSetup } from './components/TwoFactorSetup';
import { ThemeSwitcher } from './components/ThemeSwitcher';
import { Chat, type ActiveCallSummary } from './pages/Chat';
import { GuestMeeting } from './pages/GuestMeeting';
import './styles/theme.css';
import './ky-ui/tokens.css';
import './ky-ui/navigation.css';
import './ky-ui/shell.css';
import { errorMessage, secureFetch } from './api';
import { browserPushEndpoint, closeShownNotifications, unsubscribeBrowserPush } from './chat/push';
import { announceSignOut, closeSearchIndex, forgetOtherSearchIndexes, forgetSearchIndex, onSignOutElsewhere } from './chat/searchIndex';
import { abandonDevice, closeDevice, forgetCryptoStore, forgetOtherCryptoStores, retireDevice } from './chat/e2ee';
import { allDone, dataMark, deleteData, mustDelete, startData } from './localData';
import { parseSessionKeyring, parseSettings, parseUser, type SessionUser, type SiteSettings } from './dto';
import { clearKeyring, initKeyring } from './chat/keyring';
import { ErrorBoundary } from './components/ErrorBoundary';
import { DialogLayer } from './components/chat/dialogLayer';
import { AppRail, loadSuiteApps, type SuiteApp } from './components/AppRail';
import { LegalFooter } from './components/LegalFooter';
import { LicenseFooter } from './components/LicenseFooter';
import { names, profile } from './brand';
import { isOrgNotActive, orgRetryMs, type Unavailable } from './orgActive';

/** While the server cannot check the session: not signed out, so nothing is cleared. */
const UNAVAILABLE = `${names.chat} is temporarily unavailable. Trying again…`;

const ENDED = 'Your session ended. Sign in again to continue.';
const NOT_DELETED = `This browser could not delete all of its local message data: close every ${names.chat} tab, then sign in and out again.`;

/** Both local stores go: the search index (readable history) and the device's keys. */
const wipe = (device: () => Promise<void>) => deleteData(() => allDone([forgetSearchIndex(), device()]));

/** Before anything of the person who signed in opens: nothing that others left here stays. */
async function enter(u: SessionUser, res?: Response): Promise<void> {
  const id = u.id;
  if (id === undefined) return;
  await startData(res, () => allDone([forgetSearchIndex(), forgetCryptoStore()]), () => allDone([forgetOtherSearchIndexes(id), forgetOtherCryptoStores(id)]));
}

/** Instead of the app, while the organization is not active: the session and everything kept in
 * this browser stay, and the page goes on by itself once it is active again. */
const OrgNotActive: React.FC<{ appName: string }> = ({ appName }) => (
  <main className="chat-empty-stage" style={{ height: '100dvh' }} role="status">
    <img src="/app-icon.png" width={36} height={36} alt="" />
    <h2>Your organization isn’t active in {appName}</h2>
    <p>Ask your organization’s administrator. You stay signed in, and this page continues by itself once the organization is active again.</p>
  </main>
);

function extractMeetToken(): string | null {
  if (typeof window === 'undefined') return null;
  const match = /^\/meet\/([A-Za-z0-9_-]{8,128})\/?$/.exec(window.location.pathname);
  return match ? match[1] : null;
}

export const App: React.FC = () => {
  const meetToken = extractMeetToken();
  const [user, setUser] = useState<SessionUser | null>(null);
  const [notice, setNotice] = useState('');
  const [manualHostedSignIn, setManualHostedSignIn] = useState(false);
  // This sign-in may only export the user's own data: the app is the export page, and no device starts.
  const [exportOnly, setExportOnly] = useState(false);
  const signedInRef = useRef(false);
  signedInRef.current = user !== null;

  // Leaving the signed-in app: unmount it (so nothing reopens the search index), then delete the
  // index and say if that failed, so a shared browser is not left holding readable history.
  // `device` cleans up this browser's encryption device: deleted on sign-out, abandoned (retired
  // after the next sign-in) when the session was revoked and can no longer delete it. Without it the
  // session only ran out: both stay for the next sign-in, closed.
  const leave = useCallback(async (message: string, device?: () => Promise<void>) => {
    setActiveCallSummary(null);
    setSuiteApps([]);
    setManualHostedSignIn(true);
    setUser(null);
    setExportOnly(false);
    void clearKeyring();
    if (!device) {
      closeDevice();
      await closeSearchIndex();
      setNotice(message);
      return;
    }
    await wipe(device).then(() => setNotice(message), () => setNotice(`${message} ${NOT_DELETED}`.trim()));
  }, []);

  // A sign-out in another tab signs this one out too, even if its WebSocket missed the revocation.
  useEffect(() => onSignOutElsewhere(() => {
    if (signedInRef.current) void leave('You signed out in another tab.', forgetCryptoStore);
  }), [leave]);
  const [error, setError] = useState('');
  const [loading, setLoading] = useState<boolean>(!meetToken);
  const [activeTab, setActiveTab] = useState<string>('chat');
  const [settings, setSettings] = useState<SiteSettings | null>(null);
  const [suiteApps, setSuiteApps] = useState<SuiteApp[]>([]);
  const [activeCallSummary, setActiveCallSummary] = useState<ActiveCallSummary | null>(null);
  // The chat socket was closed as unavailable (the server cannot serve this session for now):
  // every signed-in view is hidden, but stays mounted, so drafts and keys stay in memory.
  const [unavailable, setUnavailable] = useState<Unavailable>(false);
  const [orgInactive, setOrgInactive] = useState(false); // found while loading
  const [dialogContainer, setDialogContainer] = useState<HTMLDivElement | null>(null);
  const dialogLayer = useMemo(() => ({ container: dialogContainer, hidden: unavailable !== false }), [dialogContainer, unavailable]);
  useEffect(() => {
    if (unavailable) void closeShownNotifications();
  }, [unavailable]);

  // A notification click names a room: show Chat on it from any page. A mounted Chat also
  // switches rooms itself; one still loading picks the room up from the hash.
  useEffect(() => {
    if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) return;
    const onSwMessage = (ev: MessageEvent) => {
      const data: unknown = ev.data;
      if (!data || typeof data !== 'object' || !('type' in data) || data.type !== 'kymessages.navigate') return;
      if (!('roomId' in data) || typeof data.roomId !== 'string' || !data.roomId) return;
      window.location.hash = `#room=${encodeURIComponent(data.roomId)}`;
      setActiveTab('chat');
    };
    navigator.serviceWorker.addEventListener('message', onSwMessage);
    return () => navigator.serviceWorker.removeEventListener('message', onSwMessage);
  }, []);

  useEffect(() => {
    if (meetToken) {
      void fetch('/api/settings')
        .then((r) => (r.ok ? r.json() : null))
        .then((data) => {
          if (data) setSettings(parseSettings(data));
        })
        .catch(() => undefined);
      return;
    }
    let stopped = false;
    let retry: ReturnType<typeof setTimeout> | undefined;
    let attempt = 0;
    // Asks again: after the server's Retry-After or a doubling delay, at most 30 s, with jitter.
    const askAgain = (retryAfter: number) => {
      const seconds = Math.min(30, Math.max(retryAfter, 2 ** Math.min(attempt, 5)));
      attempt++;
      retry = setTimeout(() => { if (!stopped) void checkAuth(); }, seconds * (0.5 + Math.random() / 2) * 1000);
    };
    const checkAuth = async () => {
      let again = false;
      try {
        // What /api/auth/me said, read only from an answer of the expected shape. Anything else
        // (a 503 while the server cannot reach its database, another body, no answer at all)
        // says nothing about the session: no sign-out, the keyring key stays, and we ask again.
        let me: { authenticated: boolean; body: { user?: unknown; keyring?: unknown; export_only?: unknown; reason?: unknown } } | null = null;
        let loaded: ReturnType<typeof parseSettings> | null = null;
        let retryAfter = 0;
        let inactive = false;
        let meResp: Response | undefined;
        const mark = dataMark();
        try {
          const [authResp, setResp] = useResponses(
            await fetch('/api/auth/me'),
            await fetch('/api/settings')
          );
          meResp = authResp;
          loaded = setResp.ok ? parseSettings(await setResp.json()) : null;
          retryAfter = Math.max(Number(authResp.headers.get('Retry-After')) || 0, Number(setResp.headers.get('Retry-After')) || 0);
          inactive = await isOrgNotActive(authResp);
          if (authResp.ok) {
            const a: unknown = await authResp.json();
            if (typeof a === 'object' && a !== null && 'authenticated' in a && typeof a.authenticated === 'boolean') {
              me = { authenticated: a.authenticated, body: a as { user?: unknown; keyring?: unknown; export_only?: unknown; reason?: unknown } };
            }
          }
        } catch {
          me = null;
        }
        if (loaded) setSettings(loaded);
        setOrgInactive(inactive);
        if (inactive) {
          again = true;
          retry = setTimeout(() => { if (!stopped) void checkAuth(); }, orgRetryMs());
          return;
        }
        if (!me) {
          setError(UNAVAILABLE);
          again = true;
          askAgain(retryAfter);
          return;
        }
        if (!me.authenticated && (!loaded || loaded.keyring)) {
          // An explicit authenticated:false from a server that answered (signed out elsewhere,
          // back-channel logout): the cached key goes too, whatever /api/settings answered.
          await clearKeyring();
        }
        if (!me.authenticated && meResp) {
          if (dataMark() !== mark) {
            again = true; // another tab signed in or out meanwhile
            askAgain(0);
            return;
          }
          if (mustDelete(me.body.reason, meResp)) await wipe(abandonDevice).catch(() => setNotice(NOT_DELETED));
        }
        if (!loaded) {
          // Without the settings neither the sign-in nor the keyring can start: ask again.
          setError(UNAVAILABLE);
          again = true;
          askAgain(retryAfter);
          return;
        }
        attempt = 0;
        setError((e) => (e === UNAVAILABLE ? '' : e));
        if (me.authenticated) {
          const u = parseUser(me.body.user);
          // Hosted: open or fetch the keyring key before Chat mounts, so no screen starts without it.
          if (loaded.keyring && u.org_id && u.sso_subject) {
            await initKeyring(loaded.keyring, { orgId: u.org_id, userId: u.sso_subject }, parseSessionKeyring(me.body.keyring));
          }
          await enter(u, meResp);
          setExportOnly(me.body.export_only === true);
          setUser(u);
        }
      } catch (err) {
        setError(`Could not load the console: ${err instanceof Error ? err.message : 'unknown error'}`);
      } finally {
        if (!again) setLoading(false);
      }
    };

    void checkAuth();
    return () => {
      stopped = true;
      clearTimeout(retry);
    };
  }, []);

  useEffect(() => {
    if (!user || user.must_change_password || exportOnly) {
      setSuiteApps([]);
      return;
    }
    let live = true;
    void loadSuiteApps().then((apps) => {
      if (live) setSuiteApps(apps);
    });
    return () => { live = false; };
  }, [user, exportOnly]);

  // /api/settings returns more fields once authenticated, so re-read it after login.
  const loadSettings = async () => {
    try {
      const resp = await fetch('/api/settings');
      if (resp.ok) setSettings(parseSettings(await resp.json()));
    } catch (err) {
      setError(`Could not load settings: ${err instanceof Error ? err.message : 'unknown error'}`);
    }
  };

  // Only a confirmed sign-out leaves the console; otherwise the session may still be live.
  const handleLogout = async () => {
    setError('');
    let retirement: ReturnType<typeof retireDevice> | undefined;
    try {
      // The server drops this browser's push subscription with the session, so a refused
      // sign-out leaves notifications as they were.
      const pushEndpoint = await browserPushEndpoint();
      // The device's keys go before the session does; its local store goes either way below.
      // An export-only sign-in cannot delete a device: it is retired after the next full sign-in.
      retirement = exportOnly ? undefined : retireDevice();
      const retired = await retirement?.wait;
      const logout = () => secureFetch('/api/auth/logout', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ push_endpoint: pushEndpoint }),
      });
      let res = await logout();
      if (res.status === 403) {
        // A lost CSRF cookie refuses every write. /api/auth/me issues a new one to a live
        // session: retry once. A session already gone means signed out.
        const me = await fetch('/api/auth/me');
        const state: unknown = me.ok ? await me.json() : null;
        if (typeof state === 'object' && state !== null && 'authenticated' in state && state.authenticated === false) {
          signedInRef.current = false;
          announceSignOut();
          await leave('', retired ? forgetCryptoStore : abandonDevice);
          return;
        }
        if (me.ok) res = await logout();
      }
      if (!res.ok) throw new Error(await errorMessage(res, 'Sign-out failed'));
      if (pushEndpoint) void unsubscribeBrowserPush();
      signedInRef.current = false;
      announceSignOut();
      // A device the server still lists is retired after the next sign-in here.
      await leave('', retired ? forgetCryptoStore : abandonDevice);
    } catch (err) {
      // Still signed in, but the old device is gone from the server: start a new one. (If the
      // delete failed, the device and its store are still intact and stay in use.)
      void retirement?.replaceIfRetired().catch(() => undefined);
      setError(`You are still signed in: ${err instanceof Error ? err.message : 'sign-out failed'}`);
    }
  };
  const errorAlert = error && <div className="dr-alert dr-alert-error" role="alert" style={{ margin: 16 }}><span>{error}</span></div>;

  if (meetToken) {
    return <GuestMeeting token={meetToken} appName={settings?.app_name || names.chat} />;
  }

  if (loading && orgInactive) return <OrgNotActive appName={settings?.app_name || names.chat} />;

  if (loading) {
    if (profile !== 'ky') return <>{errorAlert}<LoginLoader /></>;
    return (
      <>{errorAlert}<div
        role="status"
        style={{
          minHeight: '100dvh',
          display: 'flex',
          flexDirection: 'column',
          alignItems: 'center',
          justifyContent: 'center',
          gap: '12px',
          background: 'var(--bg)',
          color: 'var(--ink)',
        }}
      >
        <img src="/app-icon.png" width={40} height={40} alt="" />
        <div style={{ display: 'inline-flex', alignItems: 'center', gap: '8px', fontSize: '14px' }}>
          <Loader2 size={16} className="animate-spin" aria-hidden="true" />
          <span>Loading {settings?.app_name || names.chat}…</span>
        </div>
      </div></>
    );
  }

  if (!user) {
    if (!settings) {
      return <main className="panel" style={{ margin: '2rem auto', maxWidth: 420 }}>
        <h1>Sign-in is unavailable</h1>
        <button type="button" onClick={() => window.location.reload()}>Try again</button>
      </main>;
    }
    return (
      <>
      {notice && <p role="status" style={{ padding: 16 }}>{notice}</p>}
      {errorAlert}
      {settings.sign_in_mode === 'hosted' ? <div className="ky-legal-page"><HostedSignIn manual={manualHostedSignIn} keyring={settings.keyring} /><LegalFooter /></div> : <Login
        appName={settings.app_name || names.chat}
        emailFirst={settings.sign_in_mode === 'email'}
        onSuccess={(u) => {
          setNotice('');
          setError('');
          void enter(u).then(() => {
            setUser(u);
            void loadSettings();
          });
        }}
      />}
      </>
    );
  }

  if (user.must_change_password) {
    return <>{errorAlert}<ChangePassword onLogout={handleLogout} onComplete={() => {
      setUser(null);
      setNotice('Password changed. Sign in with your new password.');
    }} /></>;
  }

  if (exportOnly) {
    return <ExportOnly user={user} appName={settings?.app_name || names.chat} version={settings?.version} error={errorAlert} onLogout={() => void handleLogout()} />;
  }

  const isAdmin = user.role === 'admin';
  const currentTab = isAdmin ? activeTab : activeTab === 'settings' ? 'settings' : 'chat';
  const appName = settings?.app_name || names.chat;
  const isChatView = currentTab === 'chat';

  return (
    <>
      {unavailable === 'org_not_active' && <OrgNotActive appName={appName} />}
      {unavailable === 'unavailable' && (
        <main className="chat-empty-stage" style={{ height: '100dvh' }} role="status">
          <img src="/app-icon.png" width={36} height={36} alt="" />
          <p style={{ display: 'inline-flex', alignItems: 'center', gap: '0.45rem' }}>
            <Loader2 size={15} className="ky-spin" aria-hidden="true" />
            <span>{appName} is temporarily unavailable. Trying again…</span>
          </p>
        </main>
      )}
      <div style={{ display: unavailable ? 'none' : 'contents' }} aria-hidden={unavailable !== false || undefined} data-testid="signed-in-views">
      <DialogLayer.Provider value={dialogLayer}>
      <div
        className="app-shell-chat"
        hidden={!isChatView}
        style={isChatView ? undefined : { display: 'none' }}
      >
        {/* Every signed-in user: encryption setup, reset and backup deletion need a recent sign-in. */}
        {isChatView && !unavailable && <ConfirmItsYou username={user.username} />}
        {isChatView && error && (
          <div className="dr-alert dr-alert-error app-floating-alert" role="alert">
            <span>{error}</span>
          </div>
        )}
        <ErrorBoundary key="chat">
          <Chat
            appName={appName}
            appVersion={settings?.version}
            user={user}
            suiteApps={suiteApps}
            isActive={isChatView}
            onOpenSettings={() => setActiveTab('settings')}
            onLogout={handleLogout}
            onActiveCallChange={setActiveCallSummary}
            onUnavailableChange={setUnavailable}
            onAuthRevoked={(keep) => void leave(ENDED, keep ? undefined : abandonDevice)}
          />
        </ErrorBoundary>
      </div>

      {!isChatView && (
        <div className="ky-app">
            <AppHeader
              appName={appName}
              appVersion={settings?.version}
              activeTab={currentTab}
              onTabChange={(t) => setActiveTab(t)}
              user={user}
              suiteApps={suiteApps}
              onLogout={handleLogout}
            />

            <main className="ky-content">
              {activeCallSummary && (
                <div className="ky-call-mini-bar" role="region" aria-label="Active call controls">
                  <span>
                    In call in <strong>{activeCallSummary.roomName}</strong> ({activeCallSummary.participantCount})
                  </span>
                  <div className="ky-call-mini-actions">
                    <button
                      type="button"
                      className={`ky-lobby-btn ${activeCallSummary.audio ? 'is-neutral' : 'is-deny'}`}
                      aria-pressed={activeCallSummary.audio}
                      aria-label="Microphone"
                      title={activeCallSummary.audio ? 'Mute microphone' : 'Unmute microphone'}
                      onClick={activeCallSummary.onToggleAudio}
                    >
                      {activeCallSummary.audio ? (
                        <Mic size={12} aria-hidden="true" />
                      ) : (
                        <MicOff size={12} aria-hidden="true" />
                      )}
                      <span>{activeCallSummary.audio ? 'Mic' : 'Muted'}</span>
                    </button>
                    <button
                      type="button"
                      className="ky-lobby-btn is-admit"
                      onClick={() => {
                        setActiveTab('chat');
                        activeCallSummary.onReturn();
                      }}
                    >
                      Return to call
                    </button>
                    <button
                      type="button"
                      className="ky-lobby-btn is-deny"
                      onClick={activeCallSummary.onLeave}
                    >
                      Leave
                    </button>
                  </div>
                </div>
              )}

              {isAdmin && !unavailable && <ConfirmItsYou username={user.username} />}
              {errorAlert}
              <ErrorBoundary key={currentTab}>
                {!isAdmin && currentTab === 'settings' && (
                  <div className="ky-settings-page">
                    <h1 style={{ fontSize: '22px', fontWeight: 700, marginBottom: '6px' }}>Preferences</h1>
                    <p style={{ color: 'var(--ink)', fontSize: '14px', marginBottom: '20px' }}>
                      Appearance and account details for {user.display_name || user.username}.
                    </p>
                    <div className="panel" style={{ display: 'flex', flexDirection: 'column', gap: '16px' }}>
                      <div>
                        <h2 style={{ fontSize: '15px', marginBottom: '6px' }}>Color theme</h2>
                        <p style={{ color: 'var(--ink)', fontSize: '13px', marginBottom: '10px' }}>
                          Choose a palette for this browser.
                        </p>
                        <ThemeSwitcher />
                      </div>
                      <div style={{ borderTop: '1px solid var(--line)', paddingTop: '14px', fontSize: '13px', color: 'var(--ink)' }}>
                        Signed in as <strong style={{ color: 'var(--ink-strong)' }}>{user.display_name || user.username}</strong> (@{user.username})
                      </div>
                    </div>
                    <div style={{ marginTop: '20px' }}><ExportPanel user={user} appName={appName} /></div>
                  </div>
                )}
                {isAdmin && activeTab === 'dashboard' && <Dashboard settings={settings} user={user} onNavigate={(t) => setActiveTab(t)} />}
                {isAdmin && activeTab === 'health' && <Health />}
                {isAdmin && activeTab === 'audit' && <Audit />}
                {isAdmin && activeTab === 'scim' && <SCIMAdmin />}
                {isAdmin && activeTab === 'agents' && <Agents />}
                {isAdmin && activeTab === 'backup' && <Backup />}
                {isAdmin && activeTab === 'settings' && <Settings settings={settings} onBrandingChanged={() => void loadSettings()} />}
                {isAdmin && activeTab === 'settings' && <TwoFactorSetup />}
                {isAdmin && activeTab === 'settings' && (
                  <div style={{ boxSizing: 'border-box', width: '100%', maxWidth: '1080px', margin: '0 auto', padding: '0 20px 32px' }}><ExportPanel user={user} appName={appName} /></div>
                )}
              </ErrorBoundary>
              <LicenseFooter version={settings?.version} className="ky-content-foot">
                <AppRail apps={suiteApps} />
              </LicenseFooter>
              <LegalFooter />
            </main>
          </div>
      )}
      {/* Chat dialogs mount here, so they hide with the views. */}
      <div ref={setDialogContainer} />
      </DialogLayer.Provider>
      </div>
    </>
  );
};

function useResponses(r1: Response, r2: Response): [Response, Response] {
  return [r1, r2];
}
