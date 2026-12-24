package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/push"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

const suspendOrg = "00000000-0000-4000-8000-0000000005e6"

type suspendEnv struct {
	cfg    *config.Config
	srv    *api.Server
	st     store.Store
	dir    *fakeDirectory
	idp    *fakeIdP
	user   *store.User
	tok    string
	botID  string
	botTok string
	pushes chan string
	roomID string
	// pushEndpoint is the member's Web Push subscription.
	pushEndpoint string
}

// newSuspendEnv is one multi-mode replica with an active org holding a member (session, push
// subscription) and the member's bot, listed by a fake KyIdentity at revision 10.
func newSuspendEnv(t *testing.T) *suspendEnv {
	t.Helper()
	ctx := context.Background()
	dir := &fakeDirectory{pool: fakePool{headroom: 1 << 20}}
	var idp *fakeIdP
	srv, _, st, cfg := newReplicas(t, func(cfg *config.Config) {
		idp = newFakeIdP(t, cfg)
		idp.dir = dir
		cfg.SSO.Enabled = true
		cfg.SSO.KyIdentitySecret = "client-secret"
		cfg.SSO.AutoProvision = true // so that only the export-only rule keeps an account from being created
		cfg.Security.SessionTTL = 12 * time.Hour
	})
	dir.list(listedOrg{ID: suspendOrg, Status: "active", Enabled: true, Revision: 10})
	if err := srv.SyncTenancy(ctx, true); err != nil {
		t.Fatal(err)
	}
	user, tok := createOrgUser(t, st, "usr_s6", "s6user", "user", suspendOrg)

	botID := "usr_s6_bot"
	if err := st.Users().CreateUser(ctx, &store.User{ID: botID, Username: "s6bot", Role: "bot", Status: "active", SSOProvider: "bot", OrgID: suspendOrg}); err != nil {
		t.Fatal(err)
	}
	botTok := auth.AgentTokenPrefix + crypto.RandomHex(32)
	if err := st.Agents().CreateAgent(ctx, &store.Agent{ID: "agt_s6", UserID: botID, Username: "s6bot", OwnerUserID: user.ID, TokenHash: crypto.SHA256Hex([]byte(botTok)), TokenState: store.AgentTokenActive, CreatedBy: user.ID, SessionHash: crypto.SHA256Hex([]byte(tok)), CreatedAt: time.Now(), SignedInAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}

	// A fake Web Push service and the member's subscription in a room with the bot.
	pushes := make(chan string, 8)
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushes <- r.URL.Path
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(pushSrv.Close)
	key, err := push.GenerateVAPIDKey()
	if err != nil {
		t.Fatal(err)
	}
	srv.SetPushDispatcher(push.NewDispatcher(push.NewSender(push.SenderOptions{
		VAPID: key, Subject: "mailto:ops@example.com", AllowPrivate: true,
		TLSConfig: pushSrv.Client().Transport.(*http.Transport).TLSClientConfig,
	}), nil, nil))
	rm := &store.Room{TenantID: suspendOrg, Kind: store.RoomKindChannel, Name: "s6", CreatedBy: user.ID}
	if err := st.Chat().CreateRoom(ctx, rm, []string{user.ID, botID}); err != nil {
		t.Fatal(err)
	}
	p256dh, authKey := newTestPushKeys(t)
	if _, err := st.Chat().UpsertPushSubscription(ctx, crypto.SHA256Hex([]byte(tok)), &store.PushSubscription{TenantID: suspendOrg, UserID: user.ID, Endpoint: pushSrv.URL + "/s6", P256DH: p256dh, AuthSecret: authKey}, 10); err != nil {
		t.Fatal(err)
	}
	return &suspendEnv{cfg: cfg, srv: srv, st: st, dir: dir, idp: idp, user: user, tok: tok, botID: botID, botTok: botTok, pushes: pushes, roomID: rm.ID, pushEndpoint: pushSrv.URL + "/s6"}
}

// authenticated reports whether a bearer credential (session or bot token) still signs in.
func (e *suspendEnv) authenticated(t *testing.T, tok string) bool {
	t.Helper()
	rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/auth/me", tok, nil, nil)
	var body struct {
		Authenticated bool `json:"authenticated"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("me: %d %s", rec.Code, rec.Body.String())
	}
	return body.Authenticated
}

// socketValid is the check every live socket repeats on each ping. A suspended org's socket is
// refused as unavailable, never as revoked.
func (e *suspendEnv) socketValid(t *testing.T, userID, tokenHash string) bool {
	t.Helper()
	ok, err := api.ChatSessionCheckForTest(e.srv, context.Background(), userID, tokenHash)
	if errors.Is(err, chat.ErrUnavailable) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Error("a suspended org's socket is refused as revoked")
	}
	return ok
}

// pushed reports whether a message from the bot reaches the member's Web Push endpoint.
func (e *suspendEnv) pushed(t *testing.T) bool {
	t.Helper()
	api.DispatchMessagePushForTest(e.srv, context.Background(), suspendOrg, e.roomID, &store.Message{ID: "msg_s6", RoomID: e.roomID, SenderID: e.botID, SenderName: "s6bot", Encoding: store.MessageEncodingE2EERoomV1})
	select {
	case <-e.pushes:
		return true
	case <-time.After(time.Second):
		return false
	}
}

func (e *suspendEnv) botHash() string {
	return auth.AgentSessionPrefix + "agt_s6:" + crypto.SHA256Hex([]byte(e.botTok))
}

// fsn1 S6: once the org's suspension is recorded, every credential is refused at once, even
// before (or without) the revocation sweep: a member session, a bot token, a live socket's
// per-ping check, and push. Resume restores all of them.
func TestSuspendedOrgRefusesEveryCredentialBeforeRevocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	sessHash := crypto.SHA256Hex([]byte(e.tok))
	if !e.authenticated(t, e.tok) || !e.authenticated(t, e.botTok) || !e.socketValid(t, e.user.ID, sessHash) || !e.socketValid(t, e.botID, e.botHash()) || !e.pushed(t) {
		t.Fatal("active org: a credential is refused")
	}

	// Record the suspension as tenancy sync does, without running its revocation sweep.
	if err := e.st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: suspendOrg, Revision: 11, Status: store.TenantStatusSuspended, Enabled: true, Valid: true}); err != nil {
		t.Fatal(err)
	}
	if e.authenticated(t, e.tok) {
		t.Error("session still signs in for a suspended org")
	}
	if e.authenticated(t, e.botTok) {
		t.Error("bot token still signs in for a suspended org")
	}
	for _, tok := range []string{e.tok, e.botTok} {
		if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil); rec.Code != http.StatusForbidden {
			t.Errorf("rooms for a suspended org = %d, want 403", rec.Code)
		}
	}
	if e.socketValid(t, e.user.ID, sessHash) {
		t.Error("member socket survives its ping check for a suspended org")
	}
	if e.socketValid(t, e.botID, e.botHash()) {
		t.Error("bot socket survives its ping check for a suspended org")
	}
	if e.pushed(t) {
		t.Error("a suspended org still gets Web Push")
	}

	// Resume: KyIdentity lists the org active again and the pending sweep is done.
	if err := e.st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: suspendOrg, Revision: 12, Status: store.TenantStatusActive, Enabled: true, Valid: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Chat().CompleteTenantRevocation(ctx, suspendOrg, false); err != nil {
		t.Fatal(err)
	}
	if !e.authenticated(t, e.tok) || !e.authenticated(t, e.botTok) || !e.socketValid(t, e.user.ID, sessHash) || !e.socketValid(t, e.botID, e.botHash()) || !e.pushed(t) {
		t.Fatal("resumed org: a credential is still refused")
	}
}

// appSession signs the member in as the Android app does and returns the bearer token.
func (e *suspendEnv) appSession(t *testing.T, sid string) string {
	t.Helper()
	return newAppSession(t, e.st, e.idp, e.user, sid)
}

func newAppSession(t *testing.T, st store.Store, idp *fakeIdP, user *store.User, sid string) string {
	t.Helper()
	ctx := context.Background()
	generation, err := st.Sessions().SSOGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tok := auth.NativeTokenPrefix + uuid.NewString()
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(tok)), UserID: user.ID, SessionKind: store.SessionKindNative,
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), HardExpiresAt: now.Add(time.Hour),
		SSOSession: store.SSOSession{SID: sid, IssuedAt: now.Unix() + 1, Generation: generation, Issuer: idp.issuer},
	}, user.PasswordHash); err != nil {
		t.Fatal(err)
	}
	return tok
}

// signInAgain gives the member a new browser session.
func (e *suspendEnv) signInAgain(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	generation, err := e.st.Sessions().SSOGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	e.tok = "tok_" + uuid.NewString()
	if err := e.st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(e.tok)), UserID: e.user.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		SSOSession: store.SSOSession{SID: "sid-again", IssuedAt: now.Unix() + 1, Generation: generation, Issuer: e.idp.issuer},
	}, e.user.PasswordHash); err != nil {
		t.Fatal(err)
	}
}

// expectAnswers checks what the member's session gets on two ordinary routes and /api/auth/me, by
// bearer token and by cookie.
func (e *suspendEnv) expectAnswers(t *testing.T, step, want string) {
	t.Helper()
	for _, path := range []string{"/api/v1/rooms", "/api/v1/suite/apps", "/api/auth/me"} {
		if path == "/api/auth/me" && strings.HasPrefix(want, "401") {
			continue // answers a session that is gone with 200, signed out (native tokens apart)
		}
		if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, path, e.tok, nil, nil))); got != want {
			t.Errorf("%s: %s = %s, want %s", step, path, got, want)
		}
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: e.tok})
		rec := httptest.NewRecorder()
		e.srv.ServeHTTP(rec, req)
		if got := strings.TrimSpace(requestAnswer(rec)); got != want {
			t.Errorf("%s: %s by cookie = %s, want %s", step, path, got, want)
		}
	}
}

// list applies one listing of the org through a tenancy-sync tick.
func (e *suspendEnv) list(t *testing.T, o listedOrg) {
	t.Helper()
	o.ID = suspendOrg
	e.dir.list(o)
	if err := e.srv.SyncTenancy(context.Background(), false); err != nil {
		t.Fatal(err)
	}
}

// KyIdentity sends apps no org webhook: one tenancy-sync tick that reads the suspension closes
// the member's open socket as unavailable (never auth.revoked, on which apps delete their local
// data), refuses every request with org_not_active, stops push and ends the bot's token. After
// the resume the same session and push subscription work again; the bot needs a new token.
func TestSuspendThroughSyncClosesSocketAndResumeRestores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	dial := func() (*websocket.Conn, *http.Response, error) {
		wsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + e.tok}, "Origin": []string{"https://chat.example.com"}},
		})
	}
	ws, _, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if ev := readWSEvent(t, ws); ev.Type != chat.EventHello {
		t.Fatalf("first frame = %+v", ev)
	}

	e.list(t, listedOrg{Status: "suspended", Enabled: true, Revision: 11})
	readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
	defer readCancel()
	for {
		_, raw, err := ws.Read(readCtx)
		if err == nil {
			if strings.Contains(string(raw), chat.EventAuthRevoked) {
				t.Fatalf("a kept session's socket got %s", raw)
			}
			continue
		}
		var ce websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != websocket.StatusTryAgainLater || ce.Reason != chat.CloseReasonUnavailable {
			t.Fatalf("socket after the suspension was read: %v, want close 1013 %q", err, chat.CloseReasonUnavailable)
		}
		break
	}
	if _, resp, err := dial(); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("reconnect while suspended: %v %v, want 403", resp, err)
	}
	e.expectAnswers(t, "suspended", "403 org_not_active")
	if e.pushed(t) {
		t.Fatal("a suspended org still gets Web Push")
	}
	if e.authenticated(t, e.botTok) {
		t.Fatal("a bot token survives the suspension")
	}
	if pending, err := e.st.Chat().PendingTenantRevocations(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("revocation left pending: %v %v", pending, err)
	}

	e.list(t, listedOrg{Status: "active", Enabled: true, Revision: 12})
	e.expectAnswers(t, "resumed", "200")
	if !e.pushed(t) {
		t.Fatal("the member's push subscription is gone after the resume")
	}
	if e.authenticated(t, e.botTok) {
		t.Fatal("the bot token ended by the suspension came back")
	}
}

// Every org state but a deletion keeps the sessions and answers org_not_active; a deletion ends
// them, also after a suspension.
func TestOrgStatesKeepOrEndSessions(t *testing.T) {
	t.Parallel()
	for name, o := range map[string]listedOrg{
		"deletion scheduled":     {Status: "deletion_scheduled", Enabled: true, Revision: 11},
		"app turned off":         {Status: "active", Enabled: false, Revision: 11},
		"limits refused":         {Status: "active", Enabled: true, Revision: 11, Quotas: map[string]any{"max_upload_bytes": "lots"}},
		"region not served here": {Status: "active", Enabled: true, Revision: 11, HomeRegion: "elsewhere"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newSuspendEnv(t)
			if o.HomeRegion != "" {
				if err := e.st.Chat().SetServedCells(ctx, []string{"here"}); err != nil {
					t.Fatal(err)
				}
			}
			e.list(t, o)
			e.expectAnswers(t, name, "403 org_not_active")
			if _, err := e.st.Sessions().GetSession(ctx, crypto.SHA256Hex([]byte(e.tok))); err != nil {
				t.Fatalf("session: %v, want kept", err)
			}
			e.list(t, listedOrg{Status: "deleted", Revision: 12, HomeRegion: o.HomeRegion})
			e.expectAnswers(t, "deleted", "401 session_revoked")
		})
	}
}

// A member disabled while the org is suspended loses the account, not only the org: the session
// answers session_revoked at once, and still does after the org is back.
func TestMemberDisabledWhileSuspendedIsRevoked(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	e.list(t, listedOrg{Status: "suspended", Enabled: true, Revision: 11})
	e.expectAnswers(t, "suspended", "403 org_not_active")
	body := []byte(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":"` + e.user.SSOSubject + `","userName":"` + e.user.Username + `","org_id":"` + suspendOrg + `","roles":[],"active":false,"meta":{"resourceType":"User","version":"W/\"2\""}}`)
	h, err := syncauth.Sign([]byte(testMultiTenantHMAC), time.Now(), "user.updated", uuid.NewString(), body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/sso/kyidentity/sync", bytes.NewReader(body))
	h.Apply(req)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("user.updated = %d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/api/v1/rooms", "/api/v1/suite/apps"} {
		if got := requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, path, e.tok, nil, nil)); got != "401 session_revoked" {
			t.Errorf("disabled while suspended: %s = %s, want 401 session_revoked", path, got)
		}
	}
	e.list(t, listedOrg{Status: "active", Enabled: true, Revision: 12})
	if got := requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", e.tok, nil, nil)); got != "401 session_revoked" {
		t.Errorf("disabled, org resumed: %s, want 401 session_revoked", got)
	}
}

// KyIdentity ends every member's sign-in when it suspends an org, and says so in the logout token
// (ky_reason). Such a logout revokes nothing: it applies the org's current status, which may not
// have been synced yet, and asks for redelivery when KyIdentity cannot be read. One that comes
// after the resume finds nothing that refuses the person, so it asks for a new sign-in. Without
// the reason it is a sign-out, as before.
func TestLogoutCausedByTheOrgKeepsTheSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	logout := func(changes map[string]any) int {
		claims := map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg}
		maps.Copy(claims, changes)
		return e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)).Code
	}
	orgReason := map[string]any{"ky_reason": "org_not_active"}
	setDown := func(down bool) {
		e.dir.mu.Lock()
		e.dir.down = down
		e.dir.mu.Unlock()
	}

	// The logout arrives before any sync read the suspension.
	e.dir.list(listedOrg{ID: suspendOrg, Status: "suspended", Enabled: true, Revision: 11})
	setDown(true)
	if code := logout(orgReason); code != http.StatusServiceUnavailable {
		t.Fatalf("logout with KyIdentity down = %d, want 503", code)
	}
	e.expectAnswers(t, "status not readable", "200")
	setDown(false)
	if code := logout(orgReason); code != http.StatusOK {
		t.Fatalf("redelivered logout = %d, want 200", code)
	}
	e.expectAnswers(t, "logout applied the suspension", "403 org_not_active")
	// The other members' deliveries need no further read.
	setDown(true)
	if code := logout(orgReason); code != http.StatusOK {
		t.Fatalf("logout for an org already refused = %d, want 200", code)
	}
	setDown(false)

	e.list(t, listedOrg{Status: "active", Enabled: true, Revision: 12})
	if code := logout(orgReason); code != http.StatusOK {
		t.Fatalf("late logout = %d, want 200", code)
	}
	e.expectAnswers(t, "late logout after the resume", "401 session_expired")

	// A person's own sign-out while the org is suspended, and an unknown reason, still revoke.
	e.signInAgain(t)
	e.expectAnswers(t, "signed in again", "200")
	e.list(t, listedOrg{Status: "suspended", Enabled: true, Revision: 13})
	if code := logout(map[string]any{"ky_reason": "something_else", "sid": nil}); code != http.StatusOK {
		t.Fatalf("logout = %d, want 200", code)
	}
	if _, err := e.st.Sessions().GetSession(ctx, crypto.SHA256Hex([]byte(e.tok))); !errors.Is(err, store.ErrSessionRevoked) {
		t.Fatalf("session after a sign-out: %v, want revoked", err)
	}
	e.expectAnswers(t, "signed out while suspended", "401 session_revoked")
}

// expectExpiredClose reads until the server closes an app's socket, which must be 1008 for an
// expired session and never auth.revoked, on which apps delete their data.
func expectExpiredClose(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, raw, err := ws.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("the app's socket: %v, want close 1008", err)
			}
			return
		}
		if strings.Contains(string(raw), chat.EventAuthRevoked) {
			t.Fatalf("the app's socket got %s", raw)
		}
	}
}

// After it was restored from a backup, KyIdentity ends every session with ky_reason
// sign_in_again. Nobody was signed out: an app keeps its data only if it hears session_expired
// and never auth.revoked. The same logout can follow without a reason (same sid, new jti), also
// after org_not_active: then the session is revoked.
func TestSignInAgainLogoutExpiresTheSession(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, sid string // the logout names the session, or only the person
	}{{"session", "sid-1"}, {"person", ""}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newSuspendEnv(t)
			ts := httptest.NewServer(e.srv)
			defer ts.Close()
			logout := func(reason string) {
				t.Helper()
				claims := map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": nil}
				if c.sid != "" {
					claims["sid"] = c.sid
				}
				if reason != "" {
					claims["ky_reason"] = reason
				}
				if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)); rec.Code != http.StatusOK {
					t.Fatalf("logout %q = %d %s, want 200", reason, rec.Code, rec.Body)
				}
			}
			answers := func(step, tok, want string) {
				t.Helper()
				for _, path := range []string{"/api/v1/rooms", "/api/auth/me"} {
					if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, path, tok, nil, nil))); got != want {
						t.Errorf("%s: %s = %s, want %s", step, path, got, want)
					}
				}
			}

			app := e.appSession(t, c.sid)
			ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{
				HTTPHeader: http.Header{"Authorization": []string{"Bearer " + app}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer ws.CloseNow()
			logout("sign_in_again")
			expectExpiredClose(t, ws)
			answers("sign in again", app, "401 session_expired")
			logout("")
			answers("then a logout without a reason", app, "401 session_revoked")

			if c.sid != "" {
				return // that sid is spent; a new sign-in brings another
			}
			app = e.appSession(t, c.sid)
			answers("signed in again", app, "200")
			e.list(t, listedOrg{Status: "suspended", Enabled: true, Revision: 11})
			logout("org_not_active")
			answers("suspended", app, "403 org_not_active")
			logout("")
			answers("signed out while suspended", app, "401 session_revoked")
		})
	}
}

// The same for a logout that names the session: org_not_active does not use up its sid. A sign-out
// still revokes the kept session, and sign_in_again, after KyIdentity was restored, expires it.
func TestLogoutAfterOrgNotActiveEndsTheKeptSession(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ reason, want string }{{"", "401 session_revoked"}, {"sign_in_again", "401 session_expired"}} {
		t.Run(c.want, func(t *testing.T) {
			t.Parallel()
			e := newSuspendEnv(t)
			tok := e.appSession(t, "sid-kept")
			e.list(t, listedOrg{Status: "suspended", Enabled: true, Revision: 11})
			expect := func(step, want string) {
				t.Helper()
				if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil))); got != want {
					t.Fatalf("%s: %s, want %s", step, got, want)
				}
			}
			logout := func(reason string) {
				t.Helper()
				claims := map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": "sid-kept"}
				if reason != "" {
					claims["ky_reason"] = reason
				}
				if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)); rec.Code != http.StatusOK {
					t.Fatalf("logout %q = %d %s, want 200", reason, rec.Code, rec.Body)
				}
			}
			logout("org_not_active")
			expect("kept", "403 org_not_active")
			logout(c.reason)
			expect("ended while suspended", c.want)
			e.list(t, listedOrg{Status: "active", Enabled: true, Revision: 12})
			expect("active again", c.want)
		})
	}
}

// A logout caused by the org reads KyIdentity only for a member of that org: a subject of another
// org is refused as a sign-out is, and an unknown one only has a sign-in under way refused.
func TestLogoutCausedByTheOrgIsForItsMembersOnly(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	other := uuid.NewString()
	createOrgUser(t, e.st, "usr_other", "otheruser", "user", other)
	e.dir.list(listedOrg{ID: suspendOrg, Status: "suspended", Enabled: true, Revision: 11})
	before := e.dir.orgReads.Load()
	for _, c := range []struct {
		sub, org string
		want     int
	}{{e.user.SSOSubject, other, http.StatusBadRequest}, {"sub-nobody", suspendOrg, http.StatusOK}} {
		claims := map[string]any{"sub": c.sub, "org_id": c.org, "ky_reason": "org_not_active"}
		if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)); rec.Code != c.want {
			t.Errorf("logout of %s in %s = %d, want %d", c.sub, c.org, rec.Code, c.want)
		}
	}
	if n := e.dir.orgReads.Load() - before; n != 0 {
		t.Errorf("%d reads of the org list, want none", n)
	}
	e.expectAnswers(t, "after refused logouts", "200")
}

// Suspending an org sends one logout per member. Those that arrive before its status is applied
// share a read instead of starting one each.
func TestLogoutsCausedByTheOrgShareOneRead(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	claims := map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "ky_reason": "org_not_active"}
	before := e.dir.orgReads.Load()
	if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)); rec.Code != http.StatusOK {
		t.Fatalf("logout = %d, want 200", rec.Code)
	}
	if n := e.dir.orgReads.Load() - before; n != 1 {
		t.Fatalf("%d reads of the org list, want 1", n)
	}
	e.expectAnswers(t, "the read shows the org active", "401 session_expired")
	e.signInAgain(t)

	slow := make(chan struct{})
	e.dir.mu.Lock()
	e.dir.slow = slow
	e.dir.mu.Unlock()
	e.dir.list(listedOrg{ID: suspendOrg, Status: "suspended", Enabled: true, Revision: 11})
	before = e.dir.orgReads.Load()
	const members = 30
	var wg sync.WaitGroup
	for range members {
		token := e.idp.logoutToken(t, claims, nil)
		wg.Go(func() {
			if rec := e.idp.logout(e.srv, token); rec.Code != http.StatusOK {
				t.Errorf("logout = %d, want 200", rec.Code)
			}
		})
	}
	time.Sleep(500 * time.Millisecond) // every delivery is waiting by now
	close(slow)
	wg.Wait()
	// One for the first, one for those that came while it ran; a straggler may add one.
	if n := e.dir.orgReads.Load() - before; n < 1 || n > 3 {
		t.Errorf("%d reads of the org list for %d logouts", n, members)
	}
	e.expectAnswers(t, "suspended", "403 org_not_active")
}

// Signing out while the org is suspended is a complete sign-out: once the org is active again,
// this browser gets no more push and this app's push registration is gone.
func TestSignOutWhileSuspendedEndsPush(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	app := e.appSession(t, "")
	appHash := crypto.SHA256Hex([]byte(app))
	if _, err := e.st.Chat().UpsertNativePushTarget(ctx, &store.NativePushTarget{TenantID: suspendOrg, UserID: e.user.ID, SessionHash: appHash,
		Transport: store.NativeTransportFCM, Token: "fcm-token-s6", Capabilities: store.NativeCapabilityRing}, 5); err != nil {
		t.Fatal(err)
	}
	e.list(t, listedOrg{Status: "suspended", Enabled: true, Revision: 11})
	if _, err := e.st.Chat().GetNativePushTarget(ctx, appHash); err != nil {
		t.Fatalf("app registration while suspended: %v", err)
	}
	for tok, body := range map[string]any{e.tok: map[string]any{"push_endpoint": e.pushEndpoint}, app: map[string]any{}} {
		if rec := doBearerJSON(t, e.srv, http.MethodPost, "/api/auth/logout", tok, body, nil); rec.Code != http.StatusOK {
			t.Fatalf("sign-out while suspended = %d %s", rec.Code, rec.Body)
		}
	}
	e.expectAnswers(t, "signed out while suspended", "401 session_revoked")
	e.list(t, listedOrg{Status: "active", Enabled: true, Revision: 12})
	if e.pushed(t) {
		t.Error("a signed-out browser still gets push")
	}
	if target, err := e.st.Chat().GetNativePushTarget(ctx, appHash); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a signed-out app's registration: %+v %v, want none", target, err)
	}
}

// KyIdentity sends every member's logout from one address, very many at once. Valid deliveries
// never count against it, also when they are answered 503; only invalid tokens are limited.
func TestLogoutLimitCountsInvalidTokensOnly(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	// deliver sends n deliveries at once and counts the answers.
	deliver := func(n int, token func() string) map[int]int {
		t.Helper()
		tokens := make([]string, n)
		for i := range tokens {
			tokens[i] = token()
		}
		codes := make(chan int, n)
		for _, tok := range tokens {
			go func() { codes <- e.idp.logout(e.srv, tok).Code }()
		}
		got := map[int]int{}
		for range n {
			got[<-codes]++
		}
		return got
	}
	valid := func(reason any) func() string {
		return func() string {
			return e.idp.logoutToken(t, map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": uuid.NewString(), "ky_reason": reason}, nil)
		}
	}
	e.dir.mu.Lock()
	e.dir.down = true
	e.dir.mu.Unlock()
	if got := deliver(80, valid("org_not_active")); got[http.StatusServiceUnavailable] != 80 {
		t.Fatalf("80 deliveries with KyIdentity's list unreadable = %v, want 503 for each", got)
	}
	if got := deliver(200, valid(nil)); got[http.StatusOK] != 200 {
		t.Fatalf("200 deliveries at once = %v, want 200 for each", got)
	}
	// Named like KyIdentity's key, but signed with another.
	foreign, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	invalid := func() string { return e.idp.logoutToken(t, map[string]any{"org_id": suspendOrg}, foreign) }
	if got := deliver(200, invalid); got[http.StatusBadRequest] != 60 || got[http.StatusTooManyRequests] != 140 {
		t.Fatalf("200 invalid tokens at once = %v, want 400 for 60 and 429 for the rest", got)
	}
	// The same address may be a proxy's: what others send through it holds up no valid delivery.
	if got := deliver(20, valid(nil)); got[http.StatusOK] != 20 {
		t.Fatalf("valid deliveries over the limit of invalid ones = %v, want 200 for each", got)
	}
}

func TestLogoutTokensAreCheckedEightAtATime(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	slots := api.LogoutSlotsForTest(e.srv)
	if cap(slots) != 8 {
		t.Fatalf("%d places, want 8", cap(slots))
	}
	for range cap(slots) {
		slots <- struct{}{}
	}
	code := make(chan int, 1)
	go func() { code <- e.logout(t, "k") }()
	select {
	case got := <-code:
		t.Fatalf("a ninth token was answered %d while eight were being checked", got)
	case <-time.After(200 * time.Millisecond):
	}
	<-slots
	if got := <-code; got != http.StatusOK {
		t.Fatalf("delivery once a place was free = %d, want 200", got)
	}
}

// An answer without a usable key is no key set: deliveries wait for a good one, and the last good
// one stays in use.
func TestLogoutKeepsTheLastUsableKeys(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	api.SetLogoutKeysIntervalForTest(e.srv, 0)
	want := func(when, kid string, want int) {
		t.Helper()
		if code := e.logout(t, kid); code != want {
			t.Fatalf("%s = %d, want %d", when, code, want)
		}
	}
	e.idp.noKeys.Store(true)
	want("no keys at first", "k", http.StatusServiceUnavailable)
	e.idp.noKeys.Store(false)
	want("the keys", "k", http.StatusOK)
	e.idp.noKeys.Store(true)
	want("another key, read as no keys", uuid.NewString(), http.StatusServiceUnavailable)
	want("the key of the last good read", "k", http.StatusOK)
}

// While KyIdentity's discovery or keys can't be read no token can be checked: that is an outage, so
// deliveries are asked for again and none counts as invalid.
func TestLogoutDuringAKeyOutageIsNotAnInvalidToken(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	api.SetLogoutKeysIntervalForTest(e.srv, 0)
	for _, path := range []string{"/.well-known/openid-configuration", "/keys"} {
		e.idp.down.Store(path)
		for i := range 40 {
			if code := e.logout(t, e.idp.keyID()); code != http.StatusServiceUnavailable {
				t.Fatalf("delivery %d with %s down = %d, want 503", i, path, code)
			}
		}
		if rec := e.idp.logout(e.srv, "junk"); rec.Code != http.StatusBadRequest {
			t.Fatalf("a token that is no JWT with %s down = %d, want 400", path, rec.Code)
		}
	}
	e.idp.down.Store("")
	if code := e.logout(t, e.idp.keyID()); code != http.StatusOK {
		t.Fatalf("delivery after the outage = %d, want 200", code)
	}
}

// logout delivers a valid sign-out of a session nobody has, signed as the key kid.
func (e *suspendEnv) logout(t *testing.T, kid string) int {
	t.Helper()
	return e.idp.logout(e.srv, e.idp.logoutTokenKeyID(t, map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": uuid.NewString()}, nil, kid)).Code
}

// Tokens that name unknown keys wait for one shared read of a slow KyIdentity, and hold up no
// delivery signed with a key already read.
func TestLogoutsWithUnknownKeysHoldUpNoOther(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	api.SetLogoutKeysIntervalForTest(e.srv, 0)
	if code := e.logout(t, "k"); code != http.StatusOK {
		t.Fatalf("setup: delivery = %d", code)
	}
	reading, release := make(chan struct{}, 100), make(chan struct{})
	e.idp.onKeys.Store(func() { reading <- struct{}{}; <-release })
	const stuck = 20 // more than are checked at a time
	tokens := make([]string, stuck)
	for i := range tokens {
		tokens[i] = e.idp.logoutTokenKeyID(t, map[string]any{"org_id": suspendOrg}, nil, uuid.NewString())
	}
	codes := make(chan int, stuck)
	for _, token := range tokens {
		go func() { codes <- e.idp.logout(e.srv, token).Code }()
	}
	<-reading
	time.Sleep(200 * time.Millisecond) // the others join it
	valid := make(chan int, 1)
	go func() { valid <- e.logout(t, "k") }()
	select {
	case code := <-valid:
		if code != http.StatusOK {
			t.Errorf("valid delivery beside %d stuck ones = %d, want 200", stuck, code)
		}
	case <-time.After(5 * time.Second):
		t.Errorf("a valid delivery waited for the stuck ones")
	}
	if n := len(reading); n != 0 {
		t.Errorf("%d more reads of the keys ran at the same time, want one shared", n)
	}
	select {
	case code := <-codes:
		t.Errorf("a token with an unknown key was answered %d before the keys were read", code)
	default:
	}
	close(release)
	for range stuck {
		if code := <-codes; code != http.StatusBadRequest && code != http.StatusServiceUnavailable {
			t.Errorf("a token with an unknown key = %d, want 400 or 503", code)
		}
	}
}

// A key newer than the last read is no invalid token: the delivery is asked for again and accepted
// once the keys may be read again. Invented key IDs cause no read in between.
func TestLogoutAfterAKeyRotationIsAcceptedOnRetry(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	var reads atomic.Int32
	e.idp.onKeys.Store(func() { reads.Add(1) })
	api.SetLogoutKeysIntervalForTest(e.srv, time.Hour)
	want := func(when, kid string, code int, read int32) {
		t.Helper()
		if got := e.logout(t, kid); got != code || reads.Load() != read {
			t.Fatalf("%s: %d after %d reads of the keys, want %d after %d", when, got, reads.Load(), code, read)
		}
	}
	want("first delivery", "k", http.StatusOK, 1)
	foreign, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if code := e.idp.logout(e.srv, e.idp.logoutToken(t, map[string]any{"org_id": suspendOrg}, foreign)).Code; code != http.StatusBadRequest || reads.Load() != 1 {
		t.Fatalf("wrong signature for a known key = %d after %d reads of the keys, want 400 after 1", code, reads.Load())
	}
	e.idp.kid.Store("k2")
	for range 70 { // over the limit of invalid tokens
		want("invented key within the interval", uuid.NewString(), http.StatusServiceUnavailable, 1)
	}
	want("new key within the interval", "k2", http.StatusServiceUnavailable, 1)
	want("old key within the interval", "k", http.StatusOK, 1)
	api.SetLogoutKeysIntervalForTest(e.srv, 0)
	want("new key on retry", "k2", http.StatusOK, 2)
	want("invented key just looked for", uuid.NewString(), http.StatusBadRequest, 3)

	// A read that began before the token arrived may have missed its key.
	reading, release := make(chan struct{}), make(chan struct{})
	e.idp.onKeys.Store(func() { reading <- struct{}{}; <-release })
	codes := make(chan int, 2)
	go func() { codes <- e.logout(t, uuid.NewString()) }()
	<-reading
	e.idp.kid.Store("k3")
	joined := make(chan int, 1)
	go func() { joined <- e.logout(t, "k3") }()
	time.Sleep(200 * time.Millisecond)
	close(release)
	if code := <-joined; code != http.StatusServiceUnavailable {
		t.Fatalf("new key during a read that began earlier = %d, want 503", code)
	}
	e.idp.onKeys.Store(func() {})
	if code := e.logout(t, "k3"); code != http.StatusOK {
		t.Fatalf("new key on retry = %d, want 200", code)
	}
}

// The sign-out is the only caller that gets the person of a refused session. e2eeFresh, for one,
// takes any session it is given for a signed-in one.
func TestSuspendedSessionNamesItsPersonToSignOutOnly(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	e.list(t, listedOrg{Status: "suspended", Enabled: true, Revision: 11})
	manager := auth.NewSessionManager(e.st, config.SecurityConfig{})
	manager.SetOrgCheck(func(context.Context, string) (bool, error) { return false, nil })
	req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	req.Header.Set("Authorization", "Bearer "+e.tok)
	if user, sess, err := manager.AuthenticateRequest(req); !errors.Is(err, auth.ErrOrgInactive) || user != nil || sess != nil {
		t.Errorf("AuthenticateRequest = %v %v %v, want only ErrOrgInactive", user, sess, err)
	}
	if user, sess, err := manager.AuthenticateSignOut(req); !errors.Is(err, auth.ErrOrgInactive) || user == nil || sess == nil || user.ID != e.user.ID {
		t.Errorf("AuthenticateSignOut = %v %v %v, want the member with ErrOrgInactive", user, sess, err)
	}
}

// KM-3 M11: an org whose revocation is still pending pushes nothing, even if a resume wrote its
// status back to active before the cleanup finished.
func TestPushSkipsAnOrgWithPendingRevocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	if !e.pushed(t) {
		t.Fatal("setup: active org does not push")
	}
	if err := e.st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: suspendOrg, Status: store.TenantStatusSuspended, Enabled: true, Valid: true, Revision: 11}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Chat().SetTenantStatus(ctx, suspendOrg, store.TenantStatusActive); err != nil {
		t.Fatal(err)
	}
	if pending, err := e.st.Chat().PendingTenantRevocations(ctx); err != nil || len(pending) != 1 {
		t.Fatalf("setup: pending = %v %v", pending, err)
	}
	if e.pushed(t) {
		t.Fatal("an org with a pending revocation pushed a notification")
	}
}
