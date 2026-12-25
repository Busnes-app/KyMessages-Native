package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
)

// agentsSID is the sid KyIdentity sends for the bot tokens issued with a sign-in up to at.
func agentsSID(at time.Time) string {
	return "agents." + strconv.FormatInt(at.Unix(), 10) + "." + crypto.RandomHex(32)
}

// agentAt gives the member one more bot whose token was issued with a sign-in at at.
func (e *suspendEnv) agentAt(t *testing.T, id string, at time.Time) {
	t.Helper()
	if err := e.st.Agents().CreateAgent(context.Background(), &store.Agent{ID: id, UserID: "bot_" + id, Username: "agent-" + id, OwnerUserID: e.user.ID, TokenHash: "hash-" + id, TokenState: store.AgentTokenActive, CreatedBy: e.user.ID, SessionHash: crypto.SHA256Hex([]byte(e.tok)), CreatedAt: time.Now(), SignedInAt: at.Unix()}); err != nil {
		t.Fatal(err)
	}
}

func (e *suspendEnv) agentState(t *testing.T, id string) string {
	t.Helper()
	a, err := e.st.Agents().GetAgent(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a.TokenState
}

// A person who signs out everywhere at KyIdentity ends the tokens of their bots, and nothing else.
func TestSignOutEverywhereEndsBotTokensOnly(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	app := e.appSession(t, "sid-app")
	var down atomic.Bool
	api.SetStoreForTest(e.srv, failingAgentStore{e.st, &down}) // before any connection reads it
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	bot, person := dialChat(t, ts, "", e.botTok), dialChat(t, ts, "", app)
	defer bot.CloseNow()
	defer person.CloseNow()
	deliver := func(changes map[string]any) int {
		t.Helper()
		claims := map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg}
		for k, v := range changes {
			claims[k] = v
		}
		return e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)).Code
	}
	now := time.Now()
	unchanged := func(step string) {
		t.Helper()
		if !e.authenticated(t, e.tok) || !e.authenticated(t, app) || !e.pushed(t) {
			t.Fatalf("%s: a session or the push registration of the person ended", step)
		}
	}

	hex := strings.Repeat("a", 64)
	for _, sid := range []string{"agents.", "agents.1.", "agents." + hex, "agents.0." + hex, "agents.-5." + hex, "agents.+5." + hex, "agents.5x." + hex,
		"agents.5." + strings.Repeat("A", 64), "agents.5." + hex + "a", "agents.5." + hex + ".5", "agents.1234567890123456789." + hex} {
		if code := deliver(map[string]any{"sid": sid}); code != http.StatusBadRequest {
			t.Errorf("malformed %q = %d, want 400", sid, code)
		}
	}
	if code := deliver(map[string]any{"sid": "phones.1800000000." + hex}); code != http.StatusOK {
		t.Errorf("unknown marker = %d, want 200", code)
	}
	if code := deliver(map[string]any{"sid": agentsSID(now), "org_id": testStaffOrg}); code != http.StatusBadRequest {
		t.Errorf("another org's token = %d, want 400", code)
	}
	if code := deliver(map[string]any{"sid": agentsSID(now), "sub": "nobody"}); code != http.StatusOK {
		t.Errorf("no account = %d, want 200", code)
	}
	if !e.authenticated(t, e.botTok) {
		t.Fatal("the bot token ended before its owner signed out")
	}
	unchanged("before the sign-out")

	// The smaller of the marker and the token's own time counts.
	e.agentAt(t, "newer", now.Add(-10*time.Second))
	if code := deliver(map[string]any{"sid": agentsSID(now.Add(time.Hour)), "iat": now.Add(-30 * time.Second).Unix(), "exp": now.Add(30 * time.Second).Unix()}); code != http.StatusOK || e.agentState(t, "newer") != store.AgentTokenActive || !e.authenticated(t, e.botTok) {
		t.Fatalf("a marker after its token's time = %d, or it ended a token newer than the logout token", code)
	}

	// A failed write is asked for again, and has ended nothing yet.
	down.Store(true)
	if code := deliver(map[string]any{"sid": agentsSID(time.Now())}); code != http.StatusServiceUnavailable {
		t.Fatalf("with a failing store = %d, want 503", code)
	}
	down.Store(false)

	// A reason on it has no meaning.
	sid := agentsSID(time.Now())
	token := e.idp.logoutToken(t, map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": sid, "ky_reason": "org_not_active"}, nil)
	if rec := e.idp.logout(e.srv, token); rec.Code != http.StatusOK {
		t.Fatalf("sign-out = %d %s", rec.Code, rec.Body.String())
	}
	if e.authenticated(t, e.botTok) || e.agentState(t, "newer") != store.AgentTokenRevoked {
		t.Fatal("a bot token survived its owner's sign-out everywhere")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := bot.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("the bot's connection stayed open")
			}
			break
		}
	}
	if err := person.Ping(person.CloseRead(ctx)); err != nil {
		t.Fatalf("the person's connection ended too: %v", err)
	}
	unchanged("after the sign-out")

	// A newer token stays, whenever the same sign-out arrives again.
	e.agentAt(t, "reissued", time.Now().Add(2*time.Second))
	for _, again := range []string{token, e.idp.logoutToken(t, map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": sid}, nil)} {
		if rec := e.idp.logout(e.srv, again); rec.Code != http.StatusOK || e.agentState(t, "reissued") != store.AgentTokenActive {
			t.Fatalf("the same sign-out again = %d, or it ended a newer token", rec.Code)
		}
	}
}

// deafBus loses every notice.
type deafBus struct{ *chat.MemoryBus }

func (deafBus) PublishUser(context.Context, string, chat.Event) error { return errors.New("bus down") }

// A sign-out that ends the tokens but cannot tell the live connections fails, and its repeat
// closes them, except a bot whose token was renewed since. Without a repeat the regular session
// check closes them.
func TestSignOutEverywhereRepeatsTheNotice(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	signOut := func(step, sid string, want int) {
		t.Helper()
		if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": sid}, nil)); rec.Code != want {
			t.Fatalf("%s = %d %s, want %d", step, rec.Code, rec.Body.String(), want)
		}
	}
	lost := func(notices func()) {
		hub := api.SetChatHubForTest(e.srv, chat.NewHub(deafBus{chat.NewMemoryBus()}))
		notices()
		api.SetChatHubForTest(e.srv, hub)
	}
	// connect returns a live bot connection and a channel that closes with it.
	connect := func(tok string) (*websocket.Conn, chan struct{}) {
		t.Helper()
		ws, closed := dialChat(t, ts, "", tok), make(chan struct{})
		go func() {
			defer close(closed)
			for {
				if _, _, err := ws.Read(ctx); err != nil {
					return
				}
			}
		}()
		return ws, closed
	}
	open := func(step string, ws *websocket.Conn) {
		t.Helper()
		if err := ws.Ping(ctx); err != nil {
			t.Fatalf("%s: the bot's connection closed: %v", step, err)
		}
	}
	closes := func(step string, closed chan struct{}) {
		t.Helper()
		if <-closed; ctx.Err() != nil {
			t.Fatalf("%s: the bot's connection stayed open", step)
		}
	}

	a, err := e.st.Agents().GetAgent(ctx, "agt_s6")
	if err != nil {
		t.Fatal(err)
	}
	// The hub checks the bot's connections after the sign-out has answered.
	ran := make(chan struct{}, 8)
	api.ChatHubForTest(e.srv).SetUserCheckHandler(func(_ context.Context, userID string) {
		if userID == a.UserID {
			ran <- struct{}{}
		}
	})
	checked := func(step string) {
		t.Helper()
		select {
		case <-ran:
		case <-ctx.Done():
			t.Fatalf("%s: the bot's connections were not checked", step)
		}
	}

	at := time.Now()
	first := agentsSID(at)
	bot, closed := connect(e.botTok)
	lost(func() {
		signOut("sign-out, notice lost", first, http.StatusServiceUnavailable)
		signOut("repeat, notice lost again", first, http.StatusServiceUnavailable)
	})
	open("before the notice", bot)
	if e.authenticated(t, e.botTok) {
		t.Fatal("the ended token still signs in")
	}
	signOut("repeat", first, http.StatusOK)
	closes("repeat", closed)
	checked("repeat")

	for time.Now().Unix() <= at.Unix() { // a sign-in is newer from the next second on
		time.Sleep(10 * time.Millisecond)
	}
	if a, err = e.st.Agents().GetAgent(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	renewed := auth.AgentTokenPrefix + crypto.RandomHex(32)
	if err := e.st.Agents().SetAgentToken(ctx, a.ID, store.AgentTokenExpect{TokenHash: a.TokenHash, State: a.TokenState, Revision: a.TokenRevision}, crypto.SHA256Hex([]byte(renewed)), store.AgentTokenActive, nil, true, store.AgentIssuer{UserID: e.user.ID, SessionHash: crypto.SHA256Hex([]byte(e.tok)), SignedInAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	bot, closed = connect(renewed)
	signOut("late repeat", first, http.StatusOK)
	checked("late repeat")
	open("renewed since", bot)

	lost(func() { signOut("next sign-out, no repeat", agentsSID(time.Now()), http.StatusServiceUnavailable) })
	open("before the regular check", bot)
	api.ChatHubForTest(e.srv).SweepSessionsForTest(ctx)
	closes("regular check", closed)
}

type failingAgentStore struct {
	store.Store
	down *atomic.Bool
}

func (f failingAgentStore) Agents() store.AgentStore {
	return failingAgents{f.Store.Agents(), f.down}
}

type failingAgents struct {
	store.AgentStore
	down *atomic.Bool
}

func (f failingAgents) EndOwnerAgentTokens(ctx context.Context, subject, orgID string, before int64, invalidateDevices bool) (string, []*store.Agent, error) {
	if !f.down.Load() {
		return f.AgentStore.EndOwnerAgentTokens(ctx, subject, orgID, before, invalidateDevices)
	}
	return "", nil, errors.New("database down")
}

// Self-hosted, on a server whose clock runs fast: only KyIdentity's clock counts. A token issued
// before the sign-out ends, and an owner who signs their own bot in again needs a newer sign-in.
func TestSignOutEverywhereGoesByTheSignIn(t *testing.T) {
	t.Parallel()
	var idp *fakeIdP
	srv, st, _ := setupTestServer(t, func(cfg *config.Config) {
		idp = newFakeIdP(t, cfg)
		cfg.SSO.Enabled = true
		cfg.SSO.KyIdentitySecret = "client-secret"
	})
	srv.SetClock(func() time.Time { return time.Now().Add(2 * time.Minute) })
	local := loginAs(t, srv, st, "root", "admin")
	owner := &store.User{ID: "usr_owner", Username: "owner", Role: "admin", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-owner"}
	if err := st.Users().CreateUser(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	signIn := func(at time.Time) *http.Cookie {
		t.Helper()
		w := idp.signIn(srv, map[string]any{"sub": owner.SSOSubject, "preferred_username": "owner", "role": "admin", "iat": at.Unix(), "auth_time": at.Unix()})
		c := sessionCookie(w)
		if c == nil {
			t.Fatalf("sign-in = %d %s", w.Code, w.Body.String())
		}
		return c
	}
	create := func(by *http.Cookie, name, ownerID string, want int) agentTokenBody {
		t.Helper()
		w := adminDo(t, srv, by, "POST", "/api/admin/agents", map[string]string{"name": name, "owner": ownerID})
		if w.Code != want {
			t.Fatalf("create %s = %d %s, want %d", name, w.Code, w.Body.String(), want)
		}
		if want != http.StatusOK {
			return agentTokenBody{}
		}
		return decode[agentTokenBody](t, w)
	}
	rotate := func(by *http.Cookie, bot agentTokenBody, want int) agentTokenBody {
		t.Helper()
		w := adminDo(t, srv, by, "POST", "/api/admin/agents/"+bot.Agent.ID+"/rotate", nil)
		if w.Code != want {
			t.Fatalf("renewal = %d %s, want %d", w.Code, w.Body.String(), want)
		}
		if want != http.StatusOK {
			return agentTokenBody{}
		}
		return decode[agentTokenBody](t, w)
	}
	deliver := func(sid string) {
		t.Helper()
		if rec := idp.logout(srv, idp.logoutToken(t, map[string]any{"sub": owner.SSOSubject, "org_id": nil, "sid": sid}, nil)); rec.Code != http.StatusOK {
			t.Fatalf("sign-out = %d %s", rec.Code, rec.Body.String())
		}
	}
	signOut := func(at time.Time) { t.Helper(); deliver(agentsSID(at)) }
	works := func(step string, bot agentTokenBody, want int) {
		t.Helper()
		if w := botDo(t, srv, bot.Token, "GET", "/api/v1/rooms", nil); w.Code != want {
			t.Fatalf("%s: the bot = %d, want %d", step, w.Code, want)
		}
	}

	now := time.Now()
	old := signIn(now.Add(-20 * time.Second))
	bot, renewed := create(old, "agent-owned", owner.ID, http.StatusOK), create(old, "agent-renewed", owner.ID, http.StatusOK)
	renewed = rotate(old, renewed, http.StatusOK)
	other := create(local, "agent-local", "usr_root", http.StatusOK)
	signOut(now.Add(-30 * time.Second)) // before the sign-in
	works("created after an earlier sign-out", bot, http.StatusOK)
	works("renewed after an earlier sign-out", renewed, http.StatusOK)

	signOut(now.Add(-10 * time.Second))
	works("created before the sign-out", bot, http.StatusUnauthorized)
	works("renewed before the sign-out", renewed, http.StatusUnauthorized)
	works("another person's", other, http.StatusOK)
	if w := adminDo(t, srv, local, "GET", "/api/admin/audit?kind=agents", nil); !strings.Contains(w.Body.String(), "agent.owner_signed_out") {
		t.Errorf("audit = %s, want agent.owner_signed_out", w.Body.String())
	}

	// The owner's old sign-in, where it was kept, issues no token for their bots any more.
	rotate(old, bot, http.StatusConflict)
	create(old, "agent-second", owner.ID, http.StatusConflict)
	second := create(old, "agent-second", "usr_root", http.StatusOK) // the refused attempt did not use up the name
	works("for another owner", second, http.StatusOK)

	again := signIn(now)
	bot = rotate(again, bot, http.StatusOK)
	renewed = rotate(local, renewed, http.StatusOK) // another admin did not sign out
	third := create(local, "agent-third", owner.ID, http.StatusOK)
	works("renewed by another admin", renewed, http.StatusOK)
	works("created by another admin", third, http.StatusOK)

	// Another sign-out in the same second can't be told from the first one delivered again. Both end
	// what another admin issued since; that admin can issue once more.
	same := agentsSID(now.Add(-10 * time.Second))
	for _, step := range []string{"another sign-out in the same second", "the same sign-out again"} {
		deliver(same)
		works("renewed by another admin, then "+step, renewed, http.StatusUnauthorized)
		works("created by another admin, then "+step, third, http.StatusUnauthorized)
		works("renewed after signing in again, then "+step, bot, http.StatusOK)
		renewed, third = rotate(local, renewed, http.StatusOK), rotate(local, third, http.StatusOK)
		works("renewed once more after "+step, renewed, http.StatusOK)
	}
	signOut(now)
	works("renewed before the next sign-out", bot, http.StatusUnauthorized)
	works("renewed by another admin before it", renewed, http.StatusUnauthorized)
	works("created by another admin before it", third, http.StatusUnauthorized)
}
