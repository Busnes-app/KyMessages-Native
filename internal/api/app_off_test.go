package api_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// directoryUpdate delivers one signed user.updated for sub. reason is ky_reason, "" for none.
func directoryUpdate(t *testing.T, srv *api.Server, path, secret, sub, name, org, role string, active bool, reason string, revision int) {
	t.Helper()
	if rec := directoryDelivery(t, path, secret, sub, name, org, role, active, reason, revision)(srv); rec.Code/100 != 2 {
		t.Fatalf("user.updated revision %d = %d %s", revision, rec.Code, rec.Body.String())
	}
}

// directoryDelivery is directoryUpdate's event, sent each time the result is called.
func directoryDelivery(t *testing.T, path, secret, sub, name, org, role string, active bool, reason string, revision int) func(*api.Server) *httptest.ResponseRecorder {
	t.Helper()
	fields := ""
	if org != "" {
		fields += fmt.Sprintf(`,"org_id":%q`, org)
	}
	if role != "" {
		fields += fmt.Sprintf(`,"roles":[{"value":%q,"primary":true}]`, role)
	}
	if reason != "" {
		fields += fmt.Sprintf(`,"ky_reason":%q`, reason)
	}
	body := []byte(fmt.Sprintf(`{"id":%q,"userName":%q,"active":%t%s,"meta":{"version":"W/\"%d\""}}`, sub, name, active, fields, revision))
	h, err := syncauth.Sign([]byte(secret), time.Now(), "user.updated", uuid.NewString(), body)
	if err != nil {
		t.Fatal(err)
	}
	return func(srv *api.Server) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		h.Apply(req)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
}

// dialChat opens a chat socket with a bearer token and reads its hello.
func dialChat(t *testing.T, ts *httptest.Server, origin, tok string) *websocket.Conn {
	t.Helper()
	return dialAs(t, ts, http.Header{"Authorization": {"Bearer " + tok}, "Origin": {origin}})
}

// dialBrowser is dialChat by cookie, as browsers do; dialChat is an app.
func dialBrowser(t *testing.T, ts *httptest.Server, origin string, c *http.Cookie) *websocket.Conn {
	t.Helper()
	return dialAs(t, ts, http.Header{"Cookie": {c.Name + "=" + c.Value}, "Origin": {origin}})
}

func dialAs(t *testing.T, ts *httptest.Server, header http.Header) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{
		HTTPHeader: header,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	if ev := readWSEvent(t, ws); ev.Type != chat.EventHello {
		t.Fatalf("first frame = %+v", ev)
	}
	return ws
}

// expectUnavailableClose reads until the server closes the socket, which must be a pause (1013)
// and never auth.revoked.
func expectUnavailableClose(t *testing.T, who string, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, raw, err := ws.Read(ctx)
		if err == nil {
			if strings.Contains(string(raw), chat.EventAuthRevoked) {
				t.Fatalf("%s: a kept sign-in's socket got %s", who, raw)
			}
			continue
		}
		var ce websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != websocket.StatusTryAgainLater || ce.Reason != chat.CloseReasonUnavailable {
			t.Fatalf("%s: socket ended with %v, want close 1013 %q", who, err, chat.CloseReasonUnavailable)
		}
		return
	}
}

// KyIdentity turning the app off for an org or for everyone sends each member active:false with
// ky_reason org_not_active, while the org itself stays active. The person is refused everywhere
// and nothing is revoked; active:true lifts it. An update for the person's own reasons that
// follows still revokes.
func TestAppTurnedOffKeepsSessionsUntilAccessEnds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	revision := 1
	update := func(active bool, reason string) {
		t.Helper()
		revision++
		directoryUpdate(t, e.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, e.user.SSOSubject, e.user.Username, suspendOrg, "", active, reason, revision)
	}
	bot := func() string {
		return strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", e.botTok, nil, nil)))
	}
	sessHash := crypto.SHA256Hex([]byte(e.tok))

	member, botSocket := dialChat(t, ts, "https://chat.example.com", e.tok), dialChat(t, ts, "https://chat.example.com", e.botTok)
	update(false, "org_not_active")
	expectUnavailableClose(t, "member", member)
	expectUnavailableClose(t, "bot", botSocket)
	e.expectAnswers(t, "app off", "403 org_not_active")
	if got := bot(); got != "403 org_not_active" {
		t.Errorf("bot of a paused owner = %s, want 403 org_not_active", got)
	}
	if e.socketValid(t, e.user.ID, sessHash) || e.socketValid(t, e.botID, e.botHash()) {
		t.Error("a socket passes its ping check while the app is off")
	}
	if e.pushed(t) {
		t.Error("Web Push while the app is off")
	}
	if err := e.srv.ExpireIdleAgents(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}

	update(true, "")
	e.expectAnswers(t, "app on again", "200")
	if got := bot(); got != "200" {
		t.Errorf("bot after the app came back = %s, want 200", got)
	}
	if !e.pushed(t) {
		t.Error("the push subscription is gone after the app came back")
	}

	// The cause changes while the person is already inactive.
	update(false, "org_not_active")
	e.expectAnswers(t, "app off again", "403 org_not_active")
	update(false, "access_ended")
	e.expectAnswers(t, "access ended while the app is off", "401 session_revoked")
	if got := bot(); !strings.HasPrefix(got, "401") {
		t.Errorf("bot of a removed owner = %s, want 401", got)
	}
	update(true, "")
	e.expectAnswers(t, "a new start after access ended", "401 session_revoked")
}

// A delivery that commits but cannot tell the live connections fails, and its repeat tells them
// for as long as the person is paused. Without a repeat the regular session check closes them.
func TestAppTurnedOffRepeatsTheNotice(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	fail, told := errors.New("bus down"), 0
	api.OnPauseForTest(e.srv, func() error { told++; return fail })
	delivery := func(active bool, reason string, revision int) func(*api.Server) *httptest.ResponseRecorder {
		return directoryDelivery(t, "/api/sso/kyidentity/sync", testMultiTenantHMAC, e.user.SSOSubject, e.user.Username, suspendOrg, "", active, reason, revision)
	}
	expect := func(step string, send func(*api.Server) *httptest.ResponseRecorder, code, calls int) {
		t.Helper()
		if rec := send(e.srv); rec.Code != code || told != calls {
			t.Fatalf("%s = %d %s after %d notices, want %d after %d", step, rec.Code, rec.Body.String(), told, code, calls)
		}
	}
	ws := dialChat(t, ts, "https://chat.example.com", e.tok)
	off := delivery(false, "org_not_active", 2)
	expect("app off, notice lost", off, http.StatusServiceUnavailable, 1)
	expect("repeat, notice lost again", off, http.StatusServiceUnavailable, 2)
	fail = nil
	expect("repeat", off, http.StatusOK, 3)
	expectUnavailableClose(t, "member", ws)

	expect("app on", delivery(true, "", 3), http.StatusOK, 3)
	ws = dialChat(t, ts, "https://chat.example.com", e.tok)
	expect("late repeat", off, http.StatusOK, 3)
	// The person came back between a delivery's commit and its notice.
	if err := api.PauseUserForTest(e.srv, t.Context(), e.user.ID); err != nil || told != 3 {
		t.Fatalf("late notice: %v, %d notices, want 3", err, told)
	}
	if err := api.PauseUserForTest(e.srv, t.Context(), "nobody"); err != nil {
		t.Fatalf("notice about an account that is gone: %v", err)
	}
	if !e.authenticated(t, e.tok) {
		t.Fatal("the session ended")
	}

	fail = errors.New("bus down")
	expect("app off, no repeat", delivery(false, "org_not_active", 4), http.StatusServiceUnavailable, 4)
	api.ChatHubForTest(e.srv).SweepSessionsForTest(context.Background())
	expectUnavailableClose(t, "member without a notice", ws)
}

// Any other reason, known or not, ends access as an update without one does.
func TestInactiveUpdateForAnotherReasonRevokes(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"", "access_ended", "something_else"} {
		t.Run("reason="+reason, func(t *testing.T) {
			t.Parallel()
			e := newSuspendEnv(t)
			directoryUpdate(t, e.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, e.user.SSOSubject, e.user.Username, suspendOrg, "", false, reason, 2)
			e.expectAnswers(t, "inactive", "401 session_revoked")
		})
	}
}

// Single mode has no org status, so the person's status is the only sign of an app that is off.
// The logout KyIdentity sends after it changes nothing, and a role that is only missing while the
// app is off is no role change. A role that really changed still ends the sessions.
func TestAppTurnedOffInSingleMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	idp := newFakeIdP(t, cfg)
	cfg.SSO.KyIdentityHMACSecret = testMultiTenantHMAC
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)
	directoryUpdate(t, srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-admin", "sub-admin", "", "admin", true, "", 1)
	signIn := func(sub string) *httptest.ResponseRecorder { return idp.signIn(srv, map[string]any{"sub": sub}) }
	cookie := sessionCookie(signIn("sub-admin"))
	if cookie == nil {
		t.Fatal("sign-in refused")
	}
	expect := func(step, want string) {
		t.Helper()
		if got := strings.TrimSpace(requestAnswer(do(t, srv, http.MethodGet, "/api/admin/health", cookie))); got != want {
			t.Errorf("%s: %s, want %s", step, got, want)
		}
	}
	expect("signed in", "200")

	directoryUpdate(t, srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-admin", "sub-admin", "", "", false, "org_not_active", 2)
	expect("app off", "403 org_not_active")
	if w := idp.logout(srv, idp.logoutToken(t, map[string]any{"sub": "sub-admin", "org_id": nil, "sid": nil, "ky_reason": "org_not_active"}, nil)); w.Code != http.StatusOK {
		t.Fatalf("logout = %d %s", w.Code, w.Body.String())
	}
	expect("logout after the update", "403 org_not_active")
	if w := signIn("sub-admin"); w.Code != http.StatusForbidden || sessionCookie(w) != nil || !strings.Contains(w.Body.String(), "Organization is suspended or inactive") {
		t.Errorf("sign-in while the app is off = %d %s", w.Code, w.Body.String())
	}
	directoryUpdate(t, srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-admin", "sub-admin", "", "admin", true, "", 3)
	expect("app on again", "200")

	directoryUpdate(t, srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-admin", "sub-admin", "", "", false, "org_not_active", 4)
	directoryUpdate(t, srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-admin", "sub-admin", "", "user", true, "", 5)
	expect("back with another role", "401 session_expired")
	if u, err := st.Users().GetUserBySSO(ctx, "kyidentity", "sub-admin"); err != nil || u.Role != "user" {
		t.Fatalf("role after the app came back: %+v %v", u, err)
	}
}

// In single mode the logout can come before the directory update, or without it. It then ends the
// sessions it names at once, as expired, so that apps keep their data: requests, the live socket
// and the seat in a call, whose LiveKit room is retired. The update still pauses the person. A late
// logout, after the person is active again, costs a new sign-in and nothing else.
func TestSingleModeLogoutBeforeTheAppIsTurnedOff(t *testing.T) {
	t.Parallel()
	f := newRemovalFixture(t, nil, nil)
	idp := newFakeIdP(t, f.cfg)
	users := &failingUsers{UserStore: f.st.Users()}
	f.srv = api.NewServer(f.cfg, &resetDuringReadStore{Store: f.st, users: users})
	t.Cleanup(f.srv.Close)
	startChatBus(t, f.srv)
	t.Cleanup(f.srv.CloseChat)
	ts := httptest.NewServer(f.srv)
	defer ts.Close()
	revision := 0
	update := func(active bool, reason string) {
		t.Helper()
		revision++
		role := ""
		if active {
			role = "user"
		}
		directoryUpdate(t, f.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-dana", "dana", "", role, active, reason, revision)
	}
	deliver := func(sub string, sid any) int {
		t.Helper()
		return idp.logout(f.srv, idp.logoutToken(t, map[string]any{"sub": sub, "org_id": nil, "sid": sid, "ky_reason": "org_not_active"}, nil)).Code
	}
	logout := func(sub string, sid any) {
		t.Helper()
		if code := deliver(sub, sid); code != http.StatusOK {
			t.Fatalf("logout = %d", code)
		}
	}
	expect := func(step, tok, want string) {
		t.Helper()
		for _, path := range []string{"/api/v1/rooms", "/api/auth/me"} {
			if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, f.srv, http.MethodGet, path, tok, nil, nil))); got != want {
				t.Errorf("%s: %s = %s, want %s", step, path, got, want)
			}
		}
	}
	update(true, "")
	dana, err := f.st.Users().GetUserBySSO(t.Context(), "kyidentity", "sub-dana")
	if err != nil {
		t.Fatal(err)
	}
	app, other := newAppSession(t, f.st, idp, dana, "sid-1"), newAppSession(t, f.st, idp, dana, "sid-2")
	expect("signed in", app, "200")
	if rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/members", f.tok["alice"], map[string]any{"user_id": dana.ID}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("add dana = %d (%s)", rec.Code, rec.Body)
	}
	f.join("alice")
	join := func(tok string) {
		t.Helper()
		if rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", tok, map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil); rec.Code != http.StatusOK {
			t.Fatalf("dana's join = %d (%s)", rec.Code, rec.Body)
		}
	}
	inCall := func(step string, want bool) {
		t.Helper()
		if state := doBearerJSON(t, f.srv, http.MethodGet, f.room+"/calls/state", f.tok["alice"], nil, nil); state.Code != http.StatusOK || !strings.Contains(state.Body.String(), f.ids["alice"]) || strings.Contains(state.Body.String(), dana.ID) != want {
			t.Fatalf("%s: call = %d (%s), want alice, and dana: %v", step, state.Code, state.Body, want)
		}
	}
	join(app)
	retired := len(f.lk.deletedRooms())
	ws, otherSocket := dialChat(t, ts, f.cfg.Server.AppURL, app), dialChat(t, ts, f.cfg.Server.AppURL, other)

	users.fail.Store(true)
	code := deliver("sub-dana", "sid-1")
	users.fail.Store(false)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("logout while the status cannot be read = %d, want 503 so that it is sent again", code)
	}
	expect("a logout not applied yet", app, "200")
	inCall("a logout not applied yet", true)
	logout("sub-dana", "sid-1")
	expect("logout before the update", app, "401 session_expired")
	expectExpiredClose(t, ws)
	expect("a session it does not name", other, "200")
	inCall("logout before the update", false)
	if len(f.lk.deletedRooms()) == retired {
		t.Fatal("the LiveKit room dana holds a token for is still in use")
	}
	join(other)
	logout("sub-dana", "sid-1")
	inCall("a logout for a session that is gone", true)

	update(false, "org_not_active")
	expect("the update", other, "403 org_not_active")
	expectUnavailableClose(t, "the session the logout did not name", otherSocket)
	inCall("the update", false)
	if w := idp.signIn(f.srv, map[string]any{"sub": "sub-dana"}); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
		t.Errorf("sign-in while the app is off = %d %s", w.Code, w.Body.String())
	}
	logout("sub-dana", "sid-2")
	expect("a logout after the update", other, "403 org_not_active")

	update(true, "")
	expect("app on again", other, "200")
	logout("sub-dana", "sid-2")
	expect("a late logout", other, "401 session_expired")
	app = newAppSession(t, f.st, idp, dana, "sid-3")
	expect("signed in again", app, "200")
	logout("sub-dana", nil)
	expect("a late logout for the whole person", app, "401 session_expired")
	update(false, "access_ended")
	expect("access ended", app, "401 session_revoked")

	// A first sign-in already under way when the logout comes is refused as well.
	login := httptest.NewRecorder()
	f.srv.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/api/sso/kyidentity/login", nil))
	issued := time.Now().Unix() // the token is older than the logout, however slow the steps are
	logout("sub-first", nil)
	if w := idp.completeSignIn(f.srv, login, map[string]any{"sub": "sub-first", "iat": issued}); sessionCookie(w) != nil {
		t.Errorf("first sign-in started before the logout = %d, want no session", w.Code)
	}
}

// The same with an org: turning the app off for everyone leaves the org active, so only the person's
// own update refuses them. A logout that finds both still active ends the sessions it names as expired
// before it is answered. Once the person is paused it keeps them.
func TestLogoutBeforeThePersonIsPausedExpiresTheSession(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	startChatBus(t, e.srv)
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	app, other := e.appSession(t, "sid-1"), e.appSession(t, "sid-2")
	logout := func(step, sub string, sid any, want int) {
		t.Helper()
		if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, map[string]any{"sub": sub, "org_id": suspendOrg, "sid": sid, "ky_reason": "org_not_active"}, nil)); rec.Code != want {
			t.Fatalf("%s: logout = %d %s, want %d", step, rec.Code, rec.Body, want)
		}
	}
	expect := func(step, tok, want string) {
		t.Helper()
		for _, path := range []string{"/api/v1/rooms", "/api/auth/me"} {
			if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, path, tok, nil, nil))); got != want {
				t.Errorf("%s: %s = %s, want %s", step, path, got, want)
			}
		}
	}
	update := func(active bool, reason string, revision int) {
		t.Helper()
		directoryUpdate(t, e.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, e.user.SSOSubject, e.user.Username, suspendOrg, "", active, reason, revision)
	}
	if rec := doBearerJSON(t, e.srv, http.MethodPost, "/api/v1/rooms/"+e.roomID+"/calls/join", app, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
		t.Fatalf("join = %d (%s)", rec.Code, rec.Body)
	}
	ws, otherSocket := dialChat(t, ts, "https://chat.example.com", app), dialChat(t, ts, "https://chat.example.com", other)
	browser := dialBrowser(t, ts, "https://chat.example.com", newBrowserSession(t, e.st, e.idp.issuer, e.user, "sid-1", time.Hour))

	users := &failingUsers{UserStore: e.st.Users()}
	users.fail.Store(true)
	api.SetStoreForTest(e.srv, &resetDuringReadStore{Store: e.st, users: users})
	logout("status not readable", e.user.SSOSubject, "sid-1", http.StatusServiceUnavailable)
	users.fail.Store(false)
	expect("status not readable", app, "200")

	logout("before the update", e.user.SSOSubject, "sid-1", http.StatusOK)
	expect("before the update", app, "401 session_expired")
	expectExpiredClose(t, ws)
	expectExpiredClose(t, browser)
	if api.CallStateForTest(e.srv, e.roomID) != nil {
		t.Error("the person is still in the call")
	}
	expect("a session it does not name", other, "200")

	update(false, "org_not_active", 2)
	expectUnavailableClose(t, "the session the logout did not name", otherSocket)
	logout("after the update", e.user.SSOSubject, "sid-2", http.StatusOK)
	expect("after the update", other, "403 org_not_active")
	update(true, "", 3)
	expect("app on again", other, "200")
	expect("app on again, ended session", app, "401 session_expired")

	// A first sign-in already under way when the logout comes is refused as well.
	login := httptest.NewRecorder()
	e.srv.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/api/sso/kyidentity/login", nil))
	issued := time.Now().Unix() // the token is older than the logout, however slow the steps are
	logout("first sign-in", "sub-first", nil, http.StatusOK)
	directoryUpdate(t, e.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-first", "first", suspendOrg, "user", true, "", 1)
	if w := e.idp.completeSignIn(e.srv, login, map[string]any{"sub": "sub-first", "org_id": suspendOrg, "iat": issued}); sessionCookie(w) != nil {
		t.Errorf("first sign-in started before the logout = %d, want no session", w.Code)
	}
}

// The Android app's sign-in is refused with the code it keeps its data on.
func TestNativeSignInWhileAppIsOff(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	if err := e.st.Users().CreateUser(context.Background(), &store.User{ID: "usr_off", Username: "off", Role: "user", Status: store.UserPaused, SSOProvider: "kyidentity", SSOSubject: "kr-off", OrgID: keyringOrg}); err != nil {
		t.Fatal(err)
	}
	ex, tok := e.nativeToken(t, "203.0.113.61:1", "kr-off", "sid-off", nil)
	if got := strings.TrimSpace(requestAnswer(ex)); got != "403 org_not_active" || tok != "" {
		t.Fatalf("native sign-in = %s, want 403 org_not_active", got)
	}
}

// pausedUsers reports id as paused, as a read does once the pause has committed.
type pausedUsers struct {
	store.UserStore
	id string
}

func (u *pausedUsers) GetUserByID(ctx context.Context, id string) (*store.User, error) {
	got, err := u.UserStore.GetUserByID(ctx, id)
	if err == nil && id == u.id {
		got.Status = store.UserPaused
	}
	return got, err
}

// A pause that lands while a call join is in flight gets no seat, and says why.
func TestCallJoinWhileTheAppIsTurnedOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newKeyringEnv(t)
	user, tok := createOrgUser(t, e.st, "usr_join_off", "joinoff", "user", keyringOrg)
	rm := &store.Room{TenantID: keyringOrg, Kind: store.RoomKindChannel, Name: "off", CreatedBy: user.ID}
	if err := e.st.Chat().CreateRoom(ctx, rm, []string{user.ID}); err != nil {
		t.Fatal(err)
	}
	// The request's own sign-in check reads the session and the user together, not this store.
	srv := api.NewServer(e.cfg, &resetDuringReadStore{Store: e.st, users: &pausedUsers{UserStore: e.st.Users(), id: user.ID}})
	t.Cleanup(srv.Close)
	startChatBus(t, srv)
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+rm.ID+"/calls/join", tok, map[string]any{"direct_rules": 1, "audio": true}, nil)
	if got := strings.TrimSpace(requestAnswer(rec)); got != "403 org_not_active" {
		t.Fatalf("join = %s (%s), want 403 org_not_active", got, rec.Body.String())
	}
}

// The same in single mode, with a real directory update or logout between the join's sign-in check and its
// seat: the pause finds no seat to end, so the join takes its own back out and sends no token. A
// status that cannot be read refuses the join as unavailable, never as signed out.
func TestSingleModeCallJoinWhileTheAppIsTurnedOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name, want string
		during     func(t *testing.T, f *removalFixture, users *failingUsers)
	}{
		{"app off", "403 org_not_active", func(t *testing.T, f *removalFixture, _ *failingUsers) {
			directoryUpdate(t, f.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-dana", "dana", "", "", false, "org_not_active", 2)
		}},
		{"access ended", "401", func(t *testing.T, f *removalFixture, _ *failingUsers) {
			directoryUpdate(t, f.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-dana", "dana", "", "", false, "access_ended", 2)
		}},
		{"session ended by a logout", "401 session_expired", func(t *testing.T, f *removalFixture, _ *failingUsers) {
			if _, ended, err := f.st.Sessions().ApplySSOSignInAgain(ctx, "https://id.example.test", "sub-dana", "", "", uuid.NewString(), time.Now().Unix()); err != nil || len(ended) != 1 {
				t.Errorf("logout ended %v, %v", ended, err)
			}
		}},
		{"status unknown", "503 unavailable", func(_ *testing.T, _ *removalFixture, users *failingUsers) { users.fail.Store(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rc, users := &raceChat{}, &failingUsers{}
			f := newRemovalFixtureWith(t, nil, nil, func(st store.Store) store.Store {
				rc.ChatStore, users.UserStore = st.Chat(), st.Users()
				return &raceStore{Store: &resetDuringReadStore{Store: st, users: users}, chat: rc}
			})
			directoryUpdate(t, f.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, "sub-dana", "dana", "", "user", true, "", 1)
			dana, err := f.st.Users().GetUserBySSO(ctx, "kyidentity", "sub-dana")
			if err != nil {
				t.Fatal(err)
			}
			_, tok, err := auth.NewSessionManager(f.st, f.cfg.Security).IssueSession(ctx, httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), dana)
			if err != nil {
				t.Fatal(err)
			}
			if rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/members", f.tok["alice"], map[string]any{"user_id": dana.ID}, nil); rec.Code != http.StatusCreated {
				t.Fatalf("add dana = %d (%s)", rec.Code, rec.Body)
			}
			f.join("alice")
			rc.target = dana.ID
			rc.hook = func() { tc.during(t, f, users) }
			rc.armed.Store(true)
			rec := doBearerJSON(t, f.srv, http.MethodPost, f.room+"/calls/join", tok, map[string]any{"direct_rules": 1, "audio": true, "protect_ip": true}, nil)
			users.fail.Store(false)
			if rc.armed.Load() {
				t.Fatal("test setup: nothing happened during the join")
			}
			if got := strings.TrimSpace(requestAnswer(rec)); got != tc.want || strings.Contains(rec.Body.String(), "livekit_token") {
				t.Fatalf("join = %s (%s), want %s without a token", got, rec.Body, tc.want)
			}
			state := doBearerJSON(t, f.srv, http.MethodGet, f.room+"/calls/state", f.tok["alice"], nil, nil)
			if state.Code != http.StatusOK || !strings.Contains(state.Body.String(), f.ids["alice"]) || strings.Contains(state.Body.String(), dana.ID) {
				t.Fatalf("call state after the refused join = %d (%s), want alice only", state.Code, state.Body)
			}
			if left, err := f.st.Chat().PendingCallEvictions(ctx, "", "", 10); err != nil || len(left) != 0 {
				t.Fatalf("media rooms still to be ended after the refused join: %+v, %v", left, err)
			}
		})
	}
}

// failingUsers fails every read of one user while fail is set.
type failingUsers struct {
	store.UserStore
	fail atomic.Bool
}

func (u *failingUsers) GetUserByID(ctx context.Context, id string) (*store.User, error) {
	if u.fail.Load() {
		return nil, errors.New("database is down")
	}
	return u.UserStore.GetUserByID(ctx, id)
}

// A setup managed by the installer follows the same rules on its own directory route.
func TestInstallerAppTurnedOffKeepsSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	cfg.Server.AppURL = "https://message.example.test"
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("private-fixture-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	const issuer = "https://identity.example.test"
	b := applysetup.Common{Schema: applysetup.Schema, Service: "kymessage", SetupID: "271333e2-c221-4601-b249-563b3d828530",
		SSO:      &applysetup.SSO{IssuerURL: issuer, ClientID: "message", ClientSecretFile: secret, DirectorySecretFile: secret, RedirectURI: cfg.Server.AppURL + "/api/sso/kyidentity/callback"},
		Admins:   []applysetup.Identity{{Issuer: issuer, Subject: "owner-sub", Username: "owner-admin"}},
		Everyday: []applysetup.Identity{{Issuer: issuer, Subject: "daily-sub", Username: "everyday"}}}
	if _, err := st.ApplyInstaller(ctx, b, false); err != nil {
		t.Fatal(err)
	}
	if err := config.ApplyInstallerConfiguration(cfg, b); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(cfg, st)
	defer srv.CloseChat()
	startChatBus(t, srv)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	user, err := st.Users().GetUserBySSO(ctx, "kyidentity", "daily-sub")
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := auth.NewSessionManager(st, cfg.Security).IssueSession(ctx, httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), user)
	if err != nil {
		t.Fatal(err)
	}
	update := func(active bool, reason string, revision int) {
		t.Helper()
		directoryUpdate(t, srv, "/api/installer/directory", cfg.SSO.KyIdentityHMACSecret, "daily-sub", "everyday", "", "", active, reason, revision)
	}
	expect := func(step, want string) {
		t.Helper()
		if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil))); got != want {
			t.Errorf("%s: %s, want %s", step, got, want)
		}
	}
	ws := dialChat(t, ts, cfg.Server.AppURL, tok)
	fail := errors.New("bus down")
	var hang atomic.Bool
	api.OnPauseForTest(srv, func() error {
		if hang.Load() {
			time.Sleep(2 * senderWaits)
			return nil
		}
		return fail
	})
	off := directoryDelivery(t, "/api/installer/directory", cfg.SSO.KyIdentityHMACSecret, "daily-sub", "everyday", "", "", false, "org_not_active", 2)
	if rec := off(srv); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("app off, notice lost = %d %s", rec.Code, rec.Body.String())
	}
	hang.Store(true)
	began := time.Now()
	if rec := off(srv); !sendAgain(rec) || time.Since(began) >= senderWaits-300*time.Millisecond {
		t.Fatalf("app off, notice stuck = %d %s after %s", rec.Code, rec.Body.String(), time.Since(began))
	}
	hang.Store(false)
	fail = nil
	if rec := off(srv); rec.Code != http.StatusNoContent {
		t.Fatalf("repeat = %d %s", rec.Code, rec.Body.String())
	}
	expectUnavailableClose(t, "installer member", ws)
	expect("app off", "403 org_not_active")
	update(true, "", 3)
	expect("app on again", "200")
	update(false, "org_not_active", 4)
	update(false, "access_ended", 5)
	expect("access ended while the app is off", "401 session_revoked")
}
