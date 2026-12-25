package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// failDirectoryWrites makes every directory update fail in the database: inside its transaction, or
// only when that commits (a deferred foreign key). It returns the repair.
func failDirectoryWrites(t *testing.T, cfg *config.Config, atCommit bool) (repair func()) {
	t.Helper()
	pg := cfg.Database.Driver == "postgres"
	driver := "sqlite"
	if pg {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(statements ...string) {
		t.Helper()
		for _, q := range statements {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	const orphans = `CREATE TABLE directory_down (user_id TEXT REFERENCES users(id) DEFERRABLE INITIALLY DEFERRED)`
	switch {
	case pg && atCommit:
		exec(orphans, `CREATE FUNCTION directory_down() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO directory_down VALUES ('nobody'); RETURN NEW; END $$`,
			`CREATE TRIGGER directory_down BEFORE INSERT ON audit_records FOR EACH ROW EXECUTE FUNCTION directory_down()`)
	case pg:
		exec(`ALTER TABLE audit_records ADD CONSTRAINT directory_down CHECK (false) NOT VALID`)
	case atCommit:
		exec(orphans, `CREATE TRIGGER directory_down AFTER INSERT ON audit_records BEGIN INSERT INTO directory_down VALUES ('nobody'); END`)
	default:
		exec(`CREATE TRIGGER directory_down BEFORE INSERT ON audit_records BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	}
	return func() {
		t.Helper()
		switch {
		case pg && !atCommit:
			exec(`ALTER TABLE audit_records DROP CONSTRAINT directory_down`)
		case pg:
			exec(`DROP TRIGGER directory_down ON audit_records`, `DROP FUNCTION directory_down()`, `DROP TABLE directory_down`)
		case atCommit:
			exec(`DROP TRIGGER directory_down`, `DROP TABLE directory_down`)
		default:
			exec(`DROP TRIGGER directory_down`)
		}
		_ = db.Close()
	}
}

// A directory delivery the database could not apply is 503 with Retry-After and changes nothing, and
// the same delivery applies once the database works. One that can never apply (an older revision, a
// person who was not assigned) is 422, and a wrong signature 401, whether or not the database works.
func TestInstallerDirectoryAnswersTemporaryFailuresWith503(t *testing.T) {
	const credential = "private-fixture-secret"
	for _, atCommit := range []bool{false, true} {
		t.Run(map[bool]string{false: "inside the transaction", true: "at commit"}[atCommit], func(t *testing.T) {
			ctx := context.Background()
			_, st, cfg := setupTestServer(t, func(c *config.Config) { c.Server.AppURL = "https://message.example.test" })
			dir := t.TempDir()
			client, directory := filepath.Join(dir, "client"), filepath.Join(dir, "directory")
			for _, p := range []string{client, directory} {
				if err := os.WriteFile(p, []byte(credential), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			const issuer = "https://identity.example.test"
			b := applysetup.Common{Schema: applysetup.Schema, Service: "kymessage", SetupID: "271333e2-c221-4601-b249-563b3d828530",
				SSO:      &applysetup.SSO{IssuerURL: issuer, ClientID: "client", ClientSecretFile: client, DirectorySecretFile: directory, RedirectURI: cfg.Server.AppURL + "/api/sso/kyidentity/callback"},
				Admins:   []applysetup.Identity{{Issuer: issuer, Subject: "owner", Username: "owner-admin"}},
				Everyday: []applysetup.Identity{{Issuer: issuer, Subject: "daily", Username: "daily-user"}}}
			if _, err := st.ApplyInstaller(ctx, b, false); err != nil {
				t.Fatal(err)
			}
			if err := config.ApplyInstallerConfiguration(cfg, b); err != nil {
				t.Fatal(err)
			}
			srv := api.NewServer(cfg, st)
			t.Cleanup(srv.Close)
			active, reason, event := false, "", "user.updated"
			deliver := func(secret, subject, revision string) *httptest.ResponseRecorder {
				t.Helper()
				body, err := json.Marshal(map[string]any{"id": subject, "active": active, "ky_reason": reason, "roles": []any{}, "meta": map[string]any{"version": `W/"` + revision + `"`}})
				if err != nil {
					t.Fatal(err)
				}
				headers, err := syncauth.Sign([]byte(secret), time.Now(), event, "delivery-"+subject+revision, body)
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, "/api/installer/directory", strings.NewReader(string(body)))
				headers.Apply(r)
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, r)
				return w
			}
			status := func() string {
				t.Helper()
				u, err := st.Users().GetUserBySSO(ctx, "kyidentity", "daily")
				if err != nil {
					t.Fatal(err)
				}
				return u.Status
			}
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			repair := failDirectoryWrites(t, cfg, atCommit)
			if w := deliver(credential, "daily", "5"); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || status() != "active" {
				t.Errorf("a removal while the database fails: %d %s, Retry-After %q, account %s", w.Code, w.Body, w.Header().Get("Retry-After"), status())
			}
			if got := logs.String(); !strings.Contains(got, "delivery not applied: \"store failed\"\n") {
				t.Errorf("logged %q, want the fixed category alone", got)
			}
			if w := deliver("another-fixture-secret", "daily", "5"); w.Code != http.StatusUnauthorized {
				t.Errorf("a wrong signature while the database fails: %d", w.Code)
			}
			repair()
			if w := deliver(credential, "daily", "5"); w.Code != http.StatusNoContent || status() != "inactive" {
				t.Errorf("the same removal again: %d %s, account %s", w.Code, w.Body, status())
			}
			for what, w := range map[string]*httptest.ResponseRecorder{"an older revision": deliver(credential, "daily", "4"), "an unassigned person": deliver(credential, "stranger", "6")} {
				if w.Code != http.StatusUnprocessableEntity {
					t.Errorf("%s: %d %s, want 422", what, w.Code, w.Body)
				}
			}
			if w := deliver("another-fixture-secret", "daily", "7"); w.Code != http.StatusUnauthorized {
				t.Errorf("a wrong signature: %d", w.Code)
			}
			// This server's own records, missing or unreadable, refuse nothing: the same removal applies
			// once they are repaired. Nor does a credential it cannot use.
			driver := "sqlite"
			if cfg.Database.Driver == "postgres" {
				driver = "pgx"
			}
			raw, err := sql.Open(driver, cfg.Database.DSN)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			exec := func(q string) {
				t.Helper()
				if _, err := raw.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }
			var last string
			if err := raw.QueryRow(`SELECT key FROM server_settings WHERE key LIKE 'installer.directory.%'`).Scan(&last); err != nil {
				t.Fatal(err)
			}
			revision := 10
			again := func(what string, brokenBy, repairedBy func()) {
				t.Helper()
				revision++
				brokenBy()
				if w := deliver(credential, "daily", strconv.Itoa(revision)); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
					t.Errorf("%s: %d %s, Retry-After %q, want 503", what, w.Code, w.Body, w.Header().Get("Retry-After"))
				}
				repairedBy()
				if w := deliver(credential, "daily", strconv.Itoa(revision)); w.Code != http.StatusNoContent {
					t.Errorf("%s, repaired: %d %s, want the same removal applied", what, w.Code, w.Body)
				}
			}
			for _, record := range []string{"installer.config", "installer.user." + strings.TrimPrefix(last, "installer.directory."), last} {
				for _, broken := range []string{"{", "{}"} {
					var kept string
					if err := raw.QueryRow(`SELECT value FROM server_settings WHERE key=` + quote(record)).Scan(&kept); err != nil {
						t.Fatal(record, err)
					}
					set := func(v string) func() {
						return func() { exec(`UPDATE server_settings SET value=` + quote(v) + ` WHERE key=` + quote(record)) }
					}
					again(record+" = "+broken, set(broken), set(kept))
				}
			}
			again("no setup", func() { exec(`UPDATE server_settings SET key='kept' WHERE key='installer.config'`) }, func() { exec(`UPDATE server_settings SET key='installer.config' WHERE key='kept'`) })
			// The record that assigns the person is gone while they still have access. Someone never
			// assigned is refused all the same.
			assigned := quote("installer.user." + strings.TrimPrefix(last, "installer.directory."))
			exec(`UPDATE users SET status='active' WHERE sso_subject='daily'`)
			again("no record of the person", func() {
				exec(`UPDATE server_settings SET key='kept' WHERE key=` + assigned)
				if w := deliver(credential, "stranger", "6"); w.Code != http.StatusUnprocessableEntity {
					t.Errorf("an unassigned person: %d %s, want 422", w.Code, w.Body)
				}
			}, func() { exec(`UPDATE server_settings SET key=` + assigned + ` WHERE key='kept'`) })
			if status() != "inactive" {
				t.Error("the account is active after its record came back and the removal was sent again")
			}
			// Their account, under another ID or no longer the installer's, is this server's record too.
			exec(`UPDATE users SET status='active' WHERE sso_subject='daily'`)
			daily, err := st.Users().GetUserBySSO(ctx, "kyidentity", "daily")
			if err != nil {
				t.Fatal(err)
			}
			names := func(from, to string) func() {
				return func() {
					exec(`UPDATE server_settings SET value=REPLACE(value,` + quote(from) + `,` + quote(to) + `) WHERE key=` + assigned)
				}
			}
			again("an account under another ID", names(daily.ID, "gone"), names("gone", daily.ID))
			exec(`UPDATE users SET status='active' WHERE sso_subject='daily'`)
			again("an account of another provider", func() { exec(`UPDATE users SET sso_provider='other' WHERE sso_subject='daily'`) }, func() { exec(`UPDATE users SET sso_provider='kyidentity' WHERE sso_subject='daily'`) })
			if status() != "inactive" {
				t.Error("the account is active after it was repaired and the removal was sent again")
			}
			// Taking access away needs only the person: whatever was changed on their account here, the
			// removal applies at once and ends their sessions, and a pause applies and keeps them. Giving
			// access back needs the account as assigned.
			for i, c := range []struct{ what, change, repair, reason, want string }{
				{"their role was changed here", `role='admin'`, `role='user'`, "", "inactive"},
				{"paused, their role was changed here", `role='admin'`, `role='user'`, "org_not_active", store.UserPaused},
			} {
				exec(`UPDATE users SET status='active' WHERE sso_subject='daily'`)
				u, err := st.Users().GetUserBySSO(ctx, "kyidentity", "daily")
				if err != nil {
					t.Fatal(err)
				}
				token := "session" + strconv.Itoa(i)
				generation, err := st.Sessions().SSOGeneration(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: token, UserID: u.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
					SSOSession: store.SSOSession{Issuer: issuer, SID: token, IssuedAt: time.Now().Unix() + 1, Generation: generation}}, u.PasswordHash); err != nil {
					t.Fatal(err)
				}
				exec(`UPDATE users SET ` + c.change + ` WHERE sso_subject='daily'`)
				revision++
				reason = c.reason
				if w := deliver(credential, "daily", strconv.Itoa(revision)); w.Code != http.StatusNoContent || status() != c.want {
					t.Errorf("%s: %d %s, account %s, want %s", c.what, w.Code, w.Body, status(), c.want)
				}
				if _, err := st.Sessions().GetSession(ctx, token); errors.Is(err, store.ErrNotFound) != (c.want == "inactive") {
					t.Errorf("%s: the session afterwards: %v", c.what, err)
				}
				active, reason = true, ""
				again(c.what+", access given back", func() {}, func() {
					if status() != c.want {
						t.Errorf("%s: active again while changed", c.what)
					}
					exec(`UPDATE users SET ` + c.repair + ` WHERE sso_subject='daily'`)
				})
				active = false
				exec(`UPDATE users SET ` + c.repair + ` WHERE sso_subject='daily'`)
			}
			write := func(v string) func() {
				return func() {
					if err := os.WriteFile(directory, []byte(v), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			again("a credential too short", write("short"), write(credential))
			again("an empty credential", write(""), write(credential))
			// The account as another sign-in's here is not this person's to switch off: the removal waits.
			held := func() (status string, sessions int) {
				t.Helper()
				if err := raw.QueryRow(`SELECT status,(SELECT COUNT(*) FROM sessions WHERE user_id=users.id) FROM users WHERE username='daily-user'`).Scan(&status, &sessions); err != nil {
					t.Fatal(err)
				}
				return status, sessions
			}
			exec(`UPDATE users SET status='active' WHERE sso_subject='daily'`)
			u, err := st.Users().GetUserBySSO(ctx, "kyidentity", "daily")
			if err != nil {
				t.Fatal(err)
			}
			generation, err := st.Sessions().SSOGeneration(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "theirs", UserID: u.ID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
				SSOSession: store.SSOSession{Issuer: issuer, SID: "theirs", IssuedAt: time.Now().Unix() + 1, Generation: generation}}, u.PasswordHash); err != nil {
				t.Fatal(err)
			}
			again("an account of another sign-in", func() { exec(`UPDATE users SET sso_subject='another' WHERE sso_subject='daily'`) }, func() {
				if status, sessions := held(); status != "active" || sessions != 1 {
					t.Errorf("another sign-in's account after the removal: %s with %d sessions, want it untouched", status, sessions)
				}
				exec(`UPDATE users SET sso_subject='daily' WHERE sso_subject='another'`)
			})
			if status, sessions := held(); status != "inactive" || sessions != 0 {
				t.Errorf("the account after it was repaired and the removal was sent again: %s with %d sessions", status, sessions)
			}
			// A removal takes nothing from an account that is gone: it is recorded as applied, not sent again
			// for ever. Giving access to it is not, nor is a removal while the person has another account.
			expect := func(what string, revision, code int) {
				t.Helper()
				if w := deliver(credential, "daily", strconv.Itoa(revision)); w.Code != code {
					t.Errorf("%s: %d %s, want %d", what, w.Code, w.Body, code)
				}
			}
			exec(`DELETE FROM users WHERE id=` + quote(u.ID))
			active = true
			expect("access given to an account that is gone", revision+1, http.StatusServiceUnavailable)
			active = false
			exec(`INSERT INTO users (id,username,sso_provider,sso_subject,created_at,updated_at) SELECT 'moved','moved','kyidentity','daily',created_at,updated_at FROM users WHERE username='owner-admin'`)
			expect("a removal while the person has another account", revision+1, http.StatusServiceUnavailable)
			exec(`DELETE FROM users WHERE id='moved'`)
			expect("a removal of an account that is gone", revision+2, http.StatusNoContent)
			expect("the same removal again", revision+2, http.StatusNoContent)
			expect("an older removal", revision+1, http.StatusUnprocessableEntity)
			var recorded int
			if err := raw.QueryRow(`SELECT COUNT(*) FROM audit_records WHERE action='installer.directory_applied' AND details LIKE '` + strconv.Itoa(revision+2) + `%'`).Scan(&recorded); err != nil || recorded != 1 {
				t.Errorf("the removal of the gone account is recorded %d times, want once: %v", recorded, err)
			}
			// Nor do a pause or an MFA reset: neither gives access.
			reason = "org_not_active"
			expect("a pause of an account that is gone", revision+3, http.StatusNoContent)
			active, reason, event = true, "", "user.mfa_reset"
			expect("an MFA reset for an account that is gone", revision+4, http.StatusNoContent)
		})
	}
}
