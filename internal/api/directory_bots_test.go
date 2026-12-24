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
	if err := st.Agents().CreateAgent(ctx, &store.Agent{ID: e.bot, UserID: "usr_bot", Username: "agent-bot", OwnerUserID: user.ID, TokenHash: crypto.SHA256Hex([]byte(e.botTok)), TokenState: store.AgentTokenActive, CreatedBy: user.ID, CreatedAt: time.Now(), SignedInAt: time.Now().Unix()}); err != nil {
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

// expectRevokedClose reads until the server closes the socket, which must be the end of its session.
func expectRevokedClose(t *testing.T, who string, ws *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("%s: socket ended with %v, want close 1008", who, err)
			}
			return
		}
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
		"webhook, another role":   {env: hostedBotsEnv, kind: "user.updated", active: true, role: "admin", ok: 200},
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
			api.OnRevokeForTest(e.srv, func() error {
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
			expectRevokedClose(t, "person", person)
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

// A delivery in time closes the sockets of the person and of their bots at once. One whose time is
// up closes none: the person may have signed in again since it was answered.
func TestDirectoryDeliveryClosesSocketsOnlyInTime(t *testing.T) {
	t.Parallel()
	for name, env := range map[string]func(*testing.T) *botsEnv{"webhook": hostedBotsEnv, "installer": installerBotsEnv} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := env(t)
			ts := httptest.NewServer(e.srv)
			defer ts.Close()
			late, cancel := context.WithCancel(context.Background())
			cancel()
			open := dialChat(t, ts, "", e.tok)
			if err := api.RevokeLiveForTest(e.srv, late, e.user.ID); !errors.Is(err, context.Canceled) {
				t.Fatalf("late notice = %v, want context.Canceled", err)
			}
			expectOpen(t, "after a late notice", open)

			person, bot := dialChat(t, ts, "", e.tok), dialChat(t, ts, "", e.botTok)
			if rec := e.delivery(t, "user.mfa_reset", true)(); rec.Code/100 != 2 {
				t.Fatalf("delivery = %d %s", rec.Code, rec.Body)
			}
			expectRevokedClose(t, "person", person)
			expectRevokedClose(t, "bot", bot)
		})
	}
}
