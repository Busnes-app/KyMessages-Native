package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/push"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
)

const suspendOrg = "00000000-0000-4000-8000-0000000005e6"

type suspendEnv struct {
	srv    *api.Server
	st     store.Store
	dir    *fakeDirectory
	user   *store.User
	tok    string
	botID  string
	botTok string
	pushes chan string
	roomID string
}

// newSuspendEnv is one multi-mode replica with an active org holding a member (session, push
// subscription) and the member's bot, listed by a fake KyIdentity at revision 10.
func newSuspendEnv(t *testing.T) *suspendEnv {
	t.Helper()
	ctx := context.Background()
	dir := &fakeDirectory{pool: fakePool{headroom: 1 << 20}}
	idp := httptest.NewServer(dir)
	t.Cleanup(idp.Close)
	srv, _, st, _ := newReplicas(t, func(cfg *config.Config) {
		cfg.SSO.Enabled = true
		cfg.SSO.KyIdentityIssuer = idp.URL
		cfg.SSO.KyIdentityClientID = "kymessages"
		cfg.SSO.KyIdentitySecret = "client-secret"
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
	if err := st.Agents().CreateAgent(ctx, &store.Agent{ID: "agt_s6", UserID: botID, Username: "s6bot", OwnerUserID: user.ID, TokenHash: crypto.SHA256Hex([]byte(botTok)), TokenState: store.AgentTokenActive, CreatedBy: user.ID, CreatedAt: time.Now()}); err != nil {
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
	return &suspendEnv{srv: srv, st: st, dir: dir, user: user, tok: tok, botID: botID, botTok: botTok, pushes: pushes, roomID: rm.ID}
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

// socketValid is the check every live socket repeats on each ping.
func (e *suspendEnv) socketValid(t *testing.T, userID, tokenHash string) bool {
	t.Helper()
	ok, err := api.ChatSessionCheckForTest(e.srv, context.Background(), userID, tokenHash)
	if err != nil {
		t.Fatal(err)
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
	if err := e.st.Chat().CompleteTenantRevocation(ctx, suspendOrg); err != nil {
		t.Fatal(err)
	}
	if !e.authenticated(t, e.tok) || !e.authenticated(t, e.botTok) || !e.socketValid(t, e.user.ID, sessHash) || !e.socketValid(t, e.botID, e.botHash()) || !e.pushed(t) {
		t.Fatal("resumed org: a credential is still refused")
	}
}

// The real path: KyIdentity sends apps no org webhook, so one tenancy-sync tick that reads the
// suspension closes the member's open socket, ends the session and the bot token. After resume
// the member signs in again (a new session) and the org serves; the old session stays ended.
func TestSuspendThroughSyncClosesSocketAndResumeRestores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	wsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + e.tok}, "Origin": []string{"https://chat.example.com"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if ev := readWSEvent(t, ws); ev.Type != chat.EventHello {
		t.Fatalf("first frame = %+v", ev)
	}

	e.dir.list(listedOrg{ID: suspendOrg, Status: "suspended", Enabled: true, Revision: 11})
	if err := e.srv.SyncTenancy(ctx, false); err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	defer readCancel()
	for {
		if _, _, err := ws.Read(readCtx); err != nil {
			if readCtx.Err() != nil {
				t.Fatal("socket still open 2 s after the suspension was read")
			}
			break
		}
	}
	if e.authenticated(t, e.tok) || e.authenticated(t, e.botTok) {
		t.Fatal("a credential survives the sync that read the suspension")
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", e.tok, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("rooms after suspension = %d", rec.Code)
	}

	e.dir.list(listedOrg{ID: suspendOrg, Status: "active", Enabled: true, Revision: 12})
	if err := e.srv.SyncTenancy(ctx, false); err != nil {
		t.Fatal(err)
	}
	fresh := "tok_s6_fresh"
	if err := e.st.Sessions().CreateSession(ctx, &store.Session{UserID: e.user.ID, TokenHash: crypto.SHA256Hex([]byte(fresh)), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, ""); err != nil {
		t.Fatal(err)
	}
	if rec := doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", fresh, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("rooms after resume and a new sign-in = %d %s", rec.Code, rec.Body.String())
	}
	if e.authenticated(t, e.tok) {
		t.Fatal("the session ended by the suspension came back")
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
