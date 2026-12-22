package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/scim"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A SCIM change of role or status ends the user's sessions in the same transaction. When ending
// them fails, the answer is 503 and nothing changed: the old session keeps its old rights. The
// identity provider's retry makes the whole change, and the old session is then signed out
// (401 from an admin route).
func TestSCIMPrivilegeChangeRetryEndsTheOldSession(t *testing.T) {
	t.Parallel()
	const token = "scim-revoke-bearer"
	role := func(v string) []map[string]any { return []map[string]any{{"value": v, "primary": true}} }
	patch := func(path string, value any) map[string]any {
		return map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []map[string]any{{"op": "replace", "path": path, "value": value}}}
	}
	cases := []struct {
		name, startRole, method string
		body                    func(id string) any
		wantRole, wantStatus    string
	}{
		{"PATCH role up", "user", http.MethodPatch, func(string) any { return patch("roles", role("admin")) }, "admin", "active"},
		{"PUT role up", "user", http.MethodPut, func(id string) any {
			return map[string]any{"schemas": []string{scim.SchemaUser}, "userName": id, "active": true, "roles": role("admin")}
		}, "admin", "active"},
		{"PATCH role down", "admin", http.MethodPatch, func(string) any { return patch("roles", role("user")) }, "user", "active"},
		{"PATCH disable", "admin", http.MethodPatch, func(string) any { return patch("active", false) }, "admin", "inactive"},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			srv, st, cfg := setupTestServer(t, func(cfg *config.Config) {
				cfg.SCIM.Enabled = true
				cfg.SCIM.BearerToken = token
			})
			id := "usr_scim_rev" + string(rune('a'+i))
			if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Role: c.startRole, Status: "active", SSOProvider: "scim"}); err != nil {
				t.Fatal(err)
			}
			raw := "tok_" + crypto.RandomHex(24)
			if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: crypto.SHA256Hex([]byte(raw)), UserID: id, ExpiresAt: time.Now().Add(time.Hour)}, ""); err != nil {
				t.Fatal(err)
			}
			admin := func() int {
				return doBearerJSON(t, srv, http.MethodGet, "/api/admin/scim/users", raw, nil, nil).Code
			}
			startAdmin := http.StatusForbidden
			if c.startRole == "admin" {
				startAdmin = http.StatusOK
			}
			if got := admin(); got != startAdmin {
				t.Fatalf("admin route before the change = %d, want %d", got, startAdmin)
			}
			send := func() *httptest.ResponseRecorder {
				b, _ := json.Marshal(c.body(id))
				req := httptest.NewRequest(c.method, "/scim/v2/Users/"+id, bytes.NewReader(b))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/scim+json")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				return rec
			}

			mend := breakGrantDeletion(t, cfg)
			if rec := send(); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("change with the session delete failing = %d %s, want 503", rec.Code, rec.Body)
			}
			mend()
			if u, err := st.Users().GetUserByID(ctx, id); err != nil || u.Role != c.startRole || u.Status != "active" {
				t.Fatalf("after the failed change: %+v %v, want nothing written", u, err)
			}
			if got := admin(); got != startAdmin {
				t.Fatalf("old session after the failed change = %d, want %d (unchanged rights)", got, startAdmin)
			}

			if rec := send(); rec.Code != http.StatusOK {
				t.Fatalf("retried change = %d %s", rec.Code, rec.Body)
			}
			if u, err := st.Users().GetUserByID(ctx, id); err != nil || u.Role != c.wantRole || u.Status != c.wantStatus {
				t.Fatalf("after the retry: %+v %v", u, err)
			}
			if got := admin(); got != http.StatusUnauthorized {
				t.Fatalf("old session after the retried change = %d, want 401", got)
			}
		})
	}
}

// breakGrantDeletion renames the last table the grant deletion clears, so it fails after the
// sessions are deleted in the same transaction; mend renames it back.
func breakGrantDeletion(t *testing.T, cfg *config.Config) (mend func()) {
	t.Helper()
	driver := cfg.Database.Driver
	if driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`ALTER TABLE e2ee_pairings RENAME TO e2ee_pairings_off`); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := db.Exec(`ALTER TABLE e2ee_pairings_off RENAME TO e2ee_pairings`); err != nil {
			t.Fatal(err)
		}
	}
}
