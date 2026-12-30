package api_test

import (
	"context"
	"encoding/json"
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

// botsEnv is a server with one person who has a session and a bot, and the directory route that
// speaks about them.
type botsEnv struct {
	srv           *api.Server
	st            store.Store
	user          *store.User
	tok, botTok   string
	bot           string // the agent's ID
	route, secret string
	org           string
}

// signIn is a new session of the person, after everything recorded so far.
func (e *botsEnv) signIn(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	return newAppSession(t, e.st, &fakeIdP{}, u, "sid-"+uuid.NewString())
}

func hostedBotsEnv(t *testing.T) *botsEnv {
	s := newSuspendEnv(t)
	e := &botsEnv{srv: s.srv, st: s.st, user: s.user, bot: "agt_s6", botTok: s.botTok, route: directoryRoute, secret: testMultiTenantHMAC, org: suspendOrg}
	e.tok = e.signIn(t)
	return e
}

func installerBotsEnv(t *testing.T) *botsEnv {
	t.Helper()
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
	t.Cleanup(srv.Close)
	startChatBus(t, srv)
	user, err := st.Users().GetUserBySSO(ctx, "kyidentity", "daily-sub")
	if err != nil {
		t.Fatal(err)
	}
	e := &botsEnv{srv: srv, st: st, user: user, bot: "agt", botTok: auth.AgentTokenPrefix + crypto.RandomHex(32), route: "/api/installer/directory", secret: cfg.SSO.KyIdentityHMACSecret}
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_bot", Username: "agent-bot", Role: "bot", Status: "active", SSOProvider: "bot"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Agents().CreateAgent(ctx, &store.Agent{ID: e.bot, UserID: "usr_bot", Username: "agent-bot", OwnerUserID: user.ID, TokenHash: crypto.SHA256Hex([]byte(e.botTok)), TokenState: store.AgentTokenActive, CreatedBy: "admin", CreatedAt: time.Now(), SignedInAt: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	e.tok = e.signIn(t)
	return e
}

// delivery is one signed event about the person, sent each time the result is called.
func (e *botsEnv) delivery(t *testing.T, kind string, active bool) func() *httptest.ResponseRecorder {
	t.Helper()
	org := ""
	if e.org != "" {
		org = fmt.Sprintf(`"org_id":%q,`, e.org)
	}
	body := fmt.Sprintf(`{"id":%q,"userName":%q,"active":%t,%s"roles":[],"meta":{"version":"W/\"2\""}}`, e.user.SSOSubject, e.user.Username, active, org)
	h, err := syncauth.Sign([]byte(e.secret), time.Now(), kind, uuid.NewString(), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, e.route, strings.NewReader(body))
		h.Apply(req)
		rec := httptest.NewRecorder()
		e.srv.ServeHTTP(rec, req)
		return rec
	}
}

// expectRevokedClose reads until the server closes the socket, which must be the end of its session:
// auth.revoked, then 1008.
func expectRevokedClose(t *testing.T, who string, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	told := false
	for {
		_, raw, err := ws.Read(ctx)
		if err != nil {
			if !told || websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("%s: socket ended with %v, told auth.revoked: %v; want that and close 1008", who, err, told)
			}
			return
		}
		told = told || strings.Contains(string(raw), chat.EventAuthRevoked)
	}
}

// expectOpen fails if the server closes the socket or calls its session revoked.
func expectOpen(t *testing.T, who string, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	for {
		_, raw, err := ws.Read(ctx)
		if errors.Is(err, context.DeadlineExceeded) {
			return
		}
		if err != nil || strings.Contains(string(raw), chat.EventAuthRevoked) {
			t.Fatalf("%s: %s, %v; want an open socket", who, raw, err)
		}
	}
}

// Taking a person's access ends their bots' tokens with it, also when ending live connections takes
// longer than the delivery has: the event is spent by then, and the owner of a reset or of another
// role stays active, so nothing would end them later. The repeat closes what is left open and leaves
// a sign-in made in between alone.
func TestDirectoryDeliveryEndsBotTokensWithTheAccess(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		env    func(*testing.T) *botsEnv
		kind   string
		active bool
		role   string // stored before; the delivery makes it "user"
		ok     int
	}{
		"webhook, MFA reset":      {env: hostedBotsEnv, kind: "user.mfa_reset", active: true, ok: 200},
		"webhook, another role":   {env: webhookBotsEnv, kind: "user.updated", active: true, role: "admin", ok: 200},
		"webhook, deactivation":   {env: hostedBotsEnv, kind: "user.updated", ok: 200},
		"webhook, deletion":       {env: hostedBotsEnv, kind: "user.deleted", ok: 200},
		"installer, MFA reset":    {env: installerBotsEnv, kind: "user.mfa_reset", active: true, ok: 204},
		"installer, deactivation": {env: installerBotsEnv, kind: "user.deactivated", ok: 204},
		"installer, deletion":     {env: installerBotsEnv, kind: "user.deleted", ok: 204},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := c.env(t)
			if c.role != "" {
				u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
				if err != nil {
					t.Fatal(err)
				}
				u.Role = c.role
				if err := e.st.Users().UpdateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			ts := httptest.NewServer(e.srv)
			defer ts.Close()
			person, bot := dialChat(t, ts, "", e.tok), dialChat(t, ts, "", e.botTok)
			send := e.delivery(t, c.kind, c.active)
			expectEnded := func(step string) {
				t.Helper()
				if rec := botDo(t, e.srv, e.botTok, http.MethodGet, "/api/v1/rooms", nil); rec.Code != http.StatusUnauthorized {
					t.Errorf("%s: the bot token = %d %s, want 401", step, rec.Code, rec.Body)
				}
				if a, err := e.st.Agents().GetAgent(ctx, e.bot); err != nil || a.TokenState != store.AgentTokenRevoked || a.TokenHash != "" {
					t.Errorf("%s: the bot = %+v %v, want a revoked token", step, a, err)
				}
				records, _, err := e.st.Audit().ListAuditRecords(ctx, 0, 50, "agent.owner_inactive")
				if err != nil || len(records) != 1 || records[0].Resource != e.bot || records[0].Details != fmt.Sprintf(`outcome="revoked" owner=%q`, e.user.ID) {
					raw, _ := json.Marshal(records)
					t.Errorf("%s: audit = %s %v, want one record of the ended token", step, raw, err)
				}
			}

			var hang atomic.Bool
			hang.Store(true)
			release := make(chan struct{})
			defer close(release)
			api.OnEndForTest(e.srv, func() error {
				if hang.Load() {
					select {
					case <-release:
					case <-time.After(2 * senderWaits):
					}
				}
				return errors.New("the call server is down") // a repeat does not wait for it
			})
			began := time.Now()
			if rec := send(); !sendAgain(rec) || time.Since(began) >= senderWaits-300*time.Millisecond {
				t.Fatalf("delivery = %d %s after %s, want 503 with Retry-After in time", rec.Code, rec.Body, time.Since(began))
			}
			expectEnded("first attempt")
			hang.Store(false)

			var again *websocket.Conn
			if c.active {
				again = dialChat(t, ts, "", e.signIn(t))
			}
			if rec := send(); rec.Code != c.ok {
				t.Fatalf("repeat = %d %s, want %d", rec.Code, rec.Body, c.ok)
			}
			expectEnded("repeat")
			if c.kind == "user.deleted" && e.org != "" {
				// The account's ID went with it: the regular check closes the sockets.
				api.ChatHubForTest(e.srv).SweepSessionsForTest(ctx)
			}
			if c.active { // the app only signs in again
				expectExpiredClose(t, person)
			} else {
				expectRevokedClose(t, "person", person)
			}
			expectRevokedClose(t, "bot", bot)
			if again != nil {
				expectOpen(t, "signed in again", again)
			}
			if rec := send(); rec.Code != c.ok {
				t.Fatalf("second repeat = %d %s, want %d", rec.Code, rec.Body, c.ok)
			}
			expectEnded("second repeat")
		})
	}
}

// scimBotsEnv is a self-hosted server with a person from SCIM.
func scimBotsEnv(t *testing.T) *botsEnv {
	t.Helper()
	e := selfHostedBotsEnv(t, "scim", func(cfg *config.Config) {
		cfg.SCIM.Enabled = true
		cfg.SCIM.BearerToken = "scim-bots-bearer"
	})
	e.secret = "scim-bots-bearer"
	return e
}

// webhookBotsEnv is hostedBotsEnv on a self-hosted server, where the directory decides the role.
func webhookBotsEnv(t *testing.T) *botsEnv {
	t.Helper()
	e := selfHostedBotsEnv(t, "kyidentity", func(cfg *config.Config) {
		cfg.SSO.Enabled, cfg.SSO.KyIdentityHMACSecret = true, testMultiTenantHMAC
	})
	e.route, e.secret = directoryRoute, testMultiTenantHMAC
	return e
}

func selfHostedBotsEnv(t *testing.T, provider string, configure func(*config.Config)) *botsEnv {
	t.Helper()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t, configure)
	startChatBus(t, srv)
	e := &botsEnv{srv: srv, st: st, bot: "agt", botTok: auth.AgentTokenPrefix + crypto.RandomHex(32),
		user: &store.User{ID: "usr_person", Username: "some-person", Role: "user", Status: "active", SSOProvider: provider, SSOSubject: "person-sub"}}
	for _, u := range []*store.User{e.user, {ID: "usr_bot", Username: "agent-bot", Role: "bot", Status: "active", SSOProvider: "bot"}} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Agents().CreateAgent(ctx, &store.Agent{ID: e.bot, UserID: "usr_bot", Username: "agent-bot", OwnerUserID: e.user.ID, TokenHash: crypto.SHA256Hex([]byte(e.botTok)), TokenState: store.AgentTokenActive, CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	e.tok = e.signIn(t)
	return e
}

// newBotToken is a token the person issues for their bot from the session tok.
func (e *botsEnv) newBotToken(t *testing.T, tok string) string {
	t.Helper()
	return e.botTokenAt(t, tok, time.Now().Unix())
}

// botTokenAt is newBotToken for a session whose ID token was issued at iat.
func (e *botsEnv) botTokenAt(t *testing.T, tok string, iat int64) string {
	t.Helper()
	ctx := context.Background()
	a, err := e.st.Agents().GetAgent(ctx, e.bot)
	if err != nil {
		t.Fatal(err)
	}
	expires, renewed := time.Now().Add(time.Hour), auth.AgentTokenPrefix+crypto.RandomHex(32)
	if err := e.st.Agents().SetAgentToken(ctx, a.ID, store.AgentTokenExpect{TokenHash: a.TokenHash, State: a.TokenState, Revision: a.TokenRevision}, crypto.SHA256Hex([]byte(renewed)),
		store.AgentTokenActive, &expires, true, store.AgentIssuer{UserID: e.user.ID, SessionHash: crypto.SHA256Hex([]byte(tok)), SignedInAt: iat}); err != nil {
		t.Fatal(err)
	}
	return renewed
}

// Between the commit that takes a person's access and the notice to their live connections they may
// sign in again and give their bot a new token. The notice ends the old ones at once and
// leaves the new ones alone: an app deletes its data on auth.revoked. The person's call ends with the
// session that was in it. Other replicas do the same
// (chat's TestHubCheckUserReachesOtherPods).
func TestTakingAccessLeavesANewerSignInAlone(t *testing.T) {
	t.Parallel()
	signed := func(kind string) func(*testing.T, *botsEnv) int {
		return func(t *testing.T, e *botsEnv) int { return e.delivery(t, kind, true)().Code }
	}
	for name, c := range map[string]struct {
		env  func(*testing.T) *botsEnv
		role string // stored before
		send func(*testing.T, *botsEnv) int
	}{
		"webhook, MFA reset":    {hostedBotsEnv, "user", signed("user.mfa_reset")},
		"webhook, another role": {webhookBotsEnv, "admin", signed("user.updated")},
		"installer, MFA reset":  {installerBotsEnv, "user", signed("user.mfa_reset")},
		"SCIM, another role": {scimBotsEnv, "user", func(t *testing.T, e *botsEnv) int {
			req := httptest.NewRequest(http.MethodPatch, "/scim/v2/Users/"+e.user.ID, strings.NewReader(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"replace","path":"roles","value":[{"value":"admin","primary":true}]}]}`))
			req.Header.Set("Authorization", "Bearer "+e.secret)
			req.Header.Set("Content-Type", "application/scim+json")
			rec := httptest.NewRecorder()
			e.srv.ServeHTTP(rec, req)
			return rec.Code
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := c.env(t)
			u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
			if err != nil {
				t.Fatal(err)
			}
			if u.Role = c.role; c.role == "admin" {
				if err := e.st.Users().UpdateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			ts := httptest.NewServer(e.srv)
			defer ts.Close()
			old := map[string]*websocket.Conn{"person": dialChat(t, ts, "", e.tok), "bot": dialChat(t, ts, "", e.botTok)}
			room := roomOf(t, doBearerJSON(t, e.srv, http.MethodPost, "/api/v1/rooms", e.tok, map[string]any{"kind": "channel", "name": "call"}, nil))
			if rec := doBearerJSON(t, e.srv, http.MethodPost, "/api/v1/rooms/"+room+"/calls/join", e.tok, map[string]any{"direct_rules": 1, "audio": true}, nil); rec.Code != http.StatusOK {
				t.Fatalf("join = %d %s", rec.Code, rec.Body)
			}
			var newer map[string]*websocket.Conn
			api.OnEndForTest(e.srv, func() error {
				tok := e.signIn(t)
				newer = map[string]*websocket.Conn{"person, signed in again": dialChat(t, ts, "", tok), "bot, new token": dialChat(t, ts, "", e.newBotToken(t, tok))}
				return nil
			})
			if code := c.send(t, e); code/100 != 2 || newer == nil {
				t.Fatalf("change = %d, notice sent: %v", code, newer != nil)
			}
			for who, ws := range old {
				if who == "person" {
					expectExpiredClose(t, ws)
				} else {
					expectRevokedClose(t, who, ws)
				}
			}
			for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if state := api.CallStateForTest(e.srv, room); state == nil || len(state.Peers) == 0 {
					break
				} else if time.Now().After(end) {
					t.Fatalf("the ended session is still in the call: %+v", state.Peers)
				}
			}
			for who, ws := range newer {
				expectOpen(t, who, ws)
			}
			if a, err := e.st.Agents().GetAgent(ctx, e.bot); err != nil || a.TokenState != store.AgentTokenActive {
				t.Fatalf("the bot's new token: %+v %v, want it active", a, err)
			}
		})
	}
}
