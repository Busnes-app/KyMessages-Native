package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

// agentsSID is the sid KyIdentity sends for the bot tokens issued up to at.
func agentsSID(at time.Time) string {
	return "agents." + strconv.FormatInt(at.Unix(), 10) + "." + crypto.RandomHex(32)
}

// agentAt gives the member one more bot whose token was issued at at.
func (e *suspendEnv) agentAt(t *testing.T, id string, at time.Time) {
	t.Helper()
	if err := e.st.Agents().CreateAgent(context.Background(), &store.Agent{ID: id, UserID: "bot_" + id, Username: "agent-" + id, OwnerUserID: e.user.ID, TokenHash: "hash-" + id, TokenState: store.AgentTokenActive, CreatedBy: "admin", CreatedAt: at}); err != nil {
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
	api.SetStoreForTest(e.srv, failingAgentStore{e.st})
	if code := deliver(map[string]any{"sid": agentsSID(time.Now())}); code != http.StatusServiceUnavailable {
		t.Fatalf("with a failing store = %d, want 503", code)
	}
	api.SetStoreForTest(e.srv, e.st)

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

	for time.Now().Unix() <= at.Unix() { // a token is newer from the next second on
		time.Sleep(10 * time.Millisecond)
	}
	a, err := e.st.Agents().GetAgent(ctx, "agt_s6")
	if err != nil {
		t.Fatal(err)
	}
	renewed := auth.AgentTokenPrefix + crypto.RandomHex(32)
	if err := e.st.Agents().SetAgentToken(ctx, a.ID, store.AgentTokenExpect{TokenHash: a.TokenHash, State: a.TokenState, Revision: a.TokenRevision}, crypto.SHA256Hex([]byte(renewed)), store.AgentTokenActive, nil, true); err != nil {
		t.Fatal(err)
	}
	bot, closed = connect(renewed)
	signOut("late repeat", first, http.StatusOK)
	open("renewed since", bot)

	lost(func() { signOut("next sign-out, no repeat", agentsSID(time.Now()), http.StatusServiceUnavailable) })
	open("before the regular check", bot)
	api.ChatHubForTest(e.srv).SweepSessionsForTest(ctx)
	closes("regular check", closed)
}

type failingAgentStore struct{ store.Store }

func (f failingAgentStore) Agents() store.AgentStore { return failingAgents{f.Store.Agents()} }

type failingAgents struct{ store.AgentStore }

func (failingAgents) EndOwnerAgentTokens(context.Context, string, string, int64, bool) (string, []*store.Agent, error) {
	return "", nil, errors.New("database down")
}

// Self-hosted: the same, and an admin's create or renewal that the sign-out overtook is refused.
func TestSignOutEverywhereRefusesABotTokenInProgress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var idp *fakeIdP
	srv, st, _ := setupTestServer(t, func(cfg *config.Config) {
		idp = newFakeIdP(t, cfg)
		cfg.SSO.Enabled = true
		cfg.SSO.KyIdentitySecret = "client-secret"
	})
	admin := loginAs(t, srv, st, "root", "admin")
	root, err := st.Users().GetLocalUserByUsername(ctx, "root")
	if err != nil {
		t.Fatal(err)
	}
	owner := &store.User{ID: "usr_owner", Username: "owner", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-owner"}
	if err := st.Users().CreateUser(ctx, owner); err != nil {
		t.Fatal(err)
	}
	create := func(name, ownerID string, want int) agentTokenBody {
		t.Helper()
		w := adminDo(t, srv, admin, "POST", "/api/admin/agents", map[string]string{"name": name, "owner": ownerID})
		if w.Code != want {
			t.Fatalf("create %s = %d %s, want %d", name, w.Code, w.Body.String(), want)
		}
		if want != http.StatusOK {
			return agentTokenBody{}
		}
		return decode[agentTokenBody](t, w)
	}
	bot, local := create("agent-owned", owner.ID, http.StatusOK), create("agent-local", root.ID, http.StatusOK)
	if rec := idp.logout(srv, idp.logoutToken(t, map[string]any{"sub": owner.SSOSubject, "org_id": nil, "sid": agentsSID(time.Now().Add(time.Hour))}, nil)); rec.Code != http.StatusOK {
		t.Fatalf("sign-out = %d %s", rec.Code, rec.Body.String())
	}
	if w := botDo(t, srv, bot.Token, "GET", "/api/v1/rooms", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("the owner's bot = %d, want 401", w.Code)
	}
	if w := botDo(t, srv, local.Token, "GET", "/api/v1/rooms", nil); w.Code != http.StatusOK {
		t.Errorf("a local admin's bot = %d, want 200", w.Code)
	}
	if w := adminDo(t, srv, admin, "GET", "/api/admin/audit?kind=agents", nil); !strings.Contains(w.Body.String(), "agent.owner_signed_out") {
		t.Errorf("audit = %s, want agent.owner_signed_out", w.Body.String())
	}

	// A sign-out from a moment that a token being issued now does not pass.
	if _, _, err := st.Agents().EndOwnerAgentTokens(ctx, owner.SSOSubject, "", time.Now().Add(time.Hour).Unix(), false); err != nil {
		t.Fatal(err)
	}
	if w := adminDo(t, srv, admin, "POST", "/api/admin/agents/"+bot.Agent.ID+"/rotate", nil); w.Code != http.StatusConflict {
		t.Errorf("renewal = %d %s, want 409", w.Code, w.Body.String())
	}
	create("agent-second", owner.ID, http.StatusConflict)
	create("agent-second", root.ID, http.StatusOK) // the refused attempt did not use up the name
}
