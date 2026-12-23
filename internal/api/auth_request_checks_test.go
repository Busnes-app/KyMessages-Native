package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// perCheckStore hides GetSessionForRequest and InstallerUserAllowedWith: authentication then
// takes the path with a statement of its own for the installer and the org check.
type perCheckStore struct{ store.Store }

func (p perCheckStore) Sessions() store.SessionStore { return perCheckSessions{p.Store.Sessions()} }

type perCheckSessions struct{ store.SessionStore }

func (s perCheckSessions) GetSessionWithUser(ctx context.Context, tokenHash string) (*store.Session, *store.User, error) {
	return s.SessionStore.(interface {
		GetSessionWithUser(context.Context, string) (*store.Session, *store.User, error)
	}).GetSessionWithUser(ctx, tokenHash)
}

func hostedConfig(db config.DatabaseConfig) *config.Config {
	return &config.Config{
		Server:   config.ServerConfig{AppName: "KyMessages", AppURL: "https://chat.example.com"},
		Database: db,
		Security: config.SecurityConfig{SessionTTL: time.Hour, SessionSecret: "request-checks-session-secret-0123456789"},
		SSO:      config.SSOConfig{KyIdentityHMACSecret: testMultiTenantHMAC},
		Tenancy:  config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg},
	}
}

func rawDB(t *testing.T, db config.DatabaseConfig) *sql.DB {
	t.Helper()
	driver := db.Driver
	if driver == "postgres" {
		driver = "pgx"
	}
	raw, err := sql.Open(driver, db.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return raw
}

// requestAnswer is what a client acts on: the status and any error code.
func requestAnswer(rec *httptest.ResponseRecorder) string {
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return fmt.Sprintf("%d %s", rec.Code, body.Code)
}

// A signed-in request reads its installer and org inputs in the session's own statement. Each
// case answers exactly as with a statement per check: an org that is active, suspended, not
// directory-ready, missing, or not named, a padded org ID, a disabled user and a local user, with
// installer.config absent, malformed, or present without the user's identity.
func TestSessionRequestAnswersAsItsSeparateChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testdb.Config(t)
	cfg := hostedConfig(db)
	cfg.Database.DataDir = t.TempDir()
	st := openTestStore(t, db)
	if err := api.EnsureTenancyMode(ctx, st, cfg.Tenancy); err != nil {
		t.Fatal(err)
	}
	fast := api.NewServer(cfg, st)
	t.Cleanup(fast.WaitDetached)
	slow := api.NewServer(cfg, perCheckStore{st})
	t.Cleanup(slow.WaitDetached)
	raw := rawDB(t, db)

	const activeOrg, suspendedOrg, unreadyOrg = "org-rc-active", "org-rc-suspended", "org-rc-unready"
	n := 0
	user := func(provider string) *store.User {
		n++
		u := &store.User{ID: fmt.Sprintf("usr_rc_%d", n), Username: fmt.Sprintf("rc%d", n), DisplayName: "RC", Email: fmt.Sprintf("rc%d@example.com", n),
			Role: "user", Status: "active", SSOProvider: provider, OrgID: activeOrg}
		if provider == "kyidentity" {
			u.SSOSubject = "sub-" + u.ID
		}
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	for _, org := range []string{activeOrg, suspendedOrg, unreadyOrg} {
		if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Status: store.TenantStatusActive, Enabled: org != unreadyOrg, Valid: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Chat().SetTenantStatus(ctx, suspendedOrg, store.TenantStatusSuspended); err != nil {
		t.Fatal(err)
	}
	type requestCase struct {
		name, org, status string
		u                 *store.User
	}
	cases := []requestCase{
		{name: "active org", org: activeOrg, status: "active", u: user("kyidentity")},
		{name: "suspended org", org: suspendedOrg, status: "active", u: user("kyidentity")},
		{name: "org directory not ready", org: unreadyOrg, status: "active", u: user("kyidentity")},
		{name: "org row missing", org: "org-rc-missing", status: "active", u: user("kyidentity")},
		{name: "no org", org: "", status: "active", u: user("kyidentity")},
		{name: "padded org ID", org: " " + activeOrg, status: "active", u: user("kyidentity")},
		{name: "disabled user", org: activeOrg, status: "disabled", u: user("kyidentity")},
		{name: "local user", org: activeOrg, status: "active", u: user("local")},
	}
	set := func(u *store.User, org, status string) {
		if _, err := raw.ExecContext(ctx, "UPDATE users SET org_id = '"+org+"', status = '"+status+"' WHERE id = '"+u.ID+"'"); err != nil {
			t.Fatal(err)
		}
	}
	// A session is issued to an active user of an existing org; the user's org and status
	// change after it (a disabled user, an org row that went away).
	session := func(c requestCase) string {
		tok := "tok_" + crypto.RandomHex(24)
		set(c.u, activeOrg, "active")
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: crypto.SHA256Hex([]byte(tok)), UserID: c.u.ID, IPAddress: "127.0.0.1", UserAgent: "test", ExpiresAt: time.Now().Add(time.Hour)}, c.u.PasswordHash); err != nil {
			t.Fatal(err)
		}
		set(c.u, c.org, c.status)
		return tok
	}
	setInstaller := func(value string) {
		if _, err := raw.ExecContext(ctx, "DELETE FROM server_settings WHERE key = 'installer.config'"); err != nil {
			t.Fatal(err)
		}
		if value == "" {
			return
		}
		if _, err := raw.ExecContext(ctx, "INSERT INTO server_settings (key, value, updated_at) VALUES ('installer.config', '"+value+"', CURRENT_TIMESTAMP)"); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{ // with installer.config absent, so the test cannot pass vacuously
		"active org": "200 ", "suspended org": "403 org_not_active", "org directory not ready": "403 org_not_active", "org row missing": "403 org_not_active", "disabled user": "401 session_revoked", "local user": "200 ",
	}
	for _, phase := range []struct{ name, installer string }{
		{"installer.config absent", ""},
		{"installer.config malformed", "{"},
		{"installer.config without these identities", `{"sso":{"issuerUrl":"https://identity.example"}}`},
	} {
		setInstaller(phase.installer)
		for _, c := range cases {
			got := requestAnswer(doBearerJSON(t, fast, http.MethodGet, "/api/v1/rooms", session(c), nil, nil))
			was := requestAnswer(doBearerJSON(t, slow, http.MethodGet, "/api/v1/rooms", session(c), nil, nil))
			if got != was {
				t.Errorf("%s, %s: %q, with a statement per check %q", phase.name, c.name, got, was)
			}
			if w, ok := want[c.name]; ok && phase.installer == "" && got != w {
				t.Errorf("%s, %s: %q, want %q", phase.name, c.name, got, w)
			}
		}
	}
}

// A signed-in request of a KyIdentity user in an org takes two statements fewer than with a
// statement per check (installer.config, then the org), and one fewer in single mode.
func TestSignedInRequestReadsItsChecksWithTheSession(t *testing.T) {
	db := testdb.Config(t)
	if db.Driver != "sqlite" {
		t.Skip("statements are counted by the SQLite test driver")
	}
	registerFaultyDriver()
	ctx := context.Background()
	for _, mode := range []struct {
		name  string
		multi bool
		fewer int
	}{{"multi", true, 2}, {"single", false, 1}} {
		db := testdb.Config(t)
		db.SQLiteDriver = faultyDriver
		cfg := hostedConfig(db)
		cfg.Database.DataDir = t.TempDir()
		if !mode.multi {
			cfg.Tenancy = config.TenancyConfig{}
		}
		st := openTestStore(t, db)
		if err := api.EnsureTenancyMode(ctx, st, cfg.Tenancy); err != nil {
			t.Fatal(err)
		}
		fast := api.NewServer(cfg, st)
		slow := api.NewServer(cfg, perCheckStore{st})
		_, tok := createOrgUser(t, st, "usr_rc_count_"+mode.name, "rccount"+mode.name, "user", "org-rc-count")
		// The fewest statements of a few requests: background work only ever adds some.
		count := func(srv *api.Server) int {
			least := -1
			for range 5 {
				faults.arm(0)
				rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil)
				got := faults.disarm()
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: GET /api/v1/rooms = %d %s", mode.name, rec.Code, rec.Body)
				}
				if least < 0 || got < least {
					least = got
				}
			}
			return least
		}
		got, was := count(fast), count(slow)
		t.Logf("%s: GET /api/v1/rooms takes %d statements, %d with a statement per check", mode.name, got, was)
		if was-got != mode.fewer {
			t.Errorf("%s: %d statements, %d with a statement per check: want %d fewer", mode.name, got, was, mode.fewer)
		}
		fast.Close()
		slow.Close()
	}
}
