package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/scim"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A SCIM group create, replace or patch writes the group and all its members in one
// transaction: when the first or the last member write fails, the answer is 503, nothing is
// written, and the identity provider's retry succeeds.
func TestSCIMGroupWriteIsAllOrNothing(t *testing.T) {
	t.Parallel()
	const token = "scim-group-bearer"
	const groupSchema = "urn:ietf:params:scim:schemas:core:2.0:Group"
	members := func(ids ...string) []map[string]any {
		out := make([]map[string]any, len(ids))
		for i, id := range ids {
			out[i] = map[string]any{"value": id}
		}
		return out
	}
	next := []string{"usr_grp_m1", "usr_grp_m2", "usr_grp_m3"}
	for _, op := range []string{"create", "replace", "patch"} {
		for _, failing := range []string{next[0], next[len(next)-1]} {
			t.Run(op+" failing "+failing, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				srv, st, cfg := setupTestServer(t, func(cfg *config.Config) {
					cfg.SCIM.Enabled = true
					cfg.SCIM.BearerToken = token
				})
				for _, id := range next {
					if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Role: "user", Status: "active", SSOProvider: "scim"}); err != nil {
						t.Fatal(err)
					}
				}
				send := func(method, path string, body any) *httptest.ResponseRecorder {
					b, _ := json.Marshal(body)
					req := httptest.NewRequest(method, "/scim/v2"+path, bytes.NewReader(b))
					req.Header.Set("Authorization", "Bearer "+token)
					req.Header.Set("Content-Type", "application/scim+json")
					rec := httptest.NewRecorder()
					srv.ServeHTTP(rec, req)
					return rec
				}

				var groupID string
				var method, path string
				var body any
				wantOK := http.StatusOK
				switch op {
				case "create":
					method, path, wantOK = http.MethodPost, "/Groups", http.StatusCreated
					body = map[string]any{"schemas": []string{groupSchema}, "displayName": "after", "members": members(next...)}
				default:
					rec := send(http.MethodPost, "/Groups", map[string]any{"schemas": []string{groupSchema}, "displayName": "before", "members": members(next[1])})
					if rec.Code != http.StatusCreated {
						t.Fatalf("seed group = %d %s", rec.Code, rec.Body)
					}
					var created struct{ ID string }
					_ = json.Unmarshal(rec.Body.Bytes(), &created)
					groupID = created.ID
					path = "/Groups/" + groupID
					if op == "replace" {
						method = http.MethodPut
						body = map[string]any{"schemas": []string{groupSchema}, "displayName": "after", "members": members(next...)}
					} else {
						method = http.MethodPatch
						body = map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []map[string]any{
							{"op": "replace", "path": "displayName", "value": "after"},
							{"op": "replace", "path": "members", "value": members(next...)},
						}}
					}
				}

				mend := failMemberWrite(t, cfg, failing)
				if rec := send(method, path, body); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
					t.Fatalf("%s with member %s failing = %d %q %s, want 503 with Retry-After", op, failing, rec.Code, rec.Header().Get("Retry-After"), rec.Body)
				}
				mend()
				groups, total, err := st.Groups().ListGroups(ctx, 0, 10)
				if err != nil {
					t.Fatal(err)
				}
				if op == "create" {
					if total != 0 || len(groups) != 0 {
						t.Fatalf("failed create left %d groups", total)
					}
				} else if g, err := st.Groups().GetGroupByID(ctx, groupID); err != nil || g.DisplayName != "before" || strings.Join(g.Members, ",") != next[1] {
					t.Fatalf("failed %s left %+v %v, want the group unchanged", op, g, err)
				}

				rec := send(method, path, body)
				if rec.Code != wantOK {
					t.Fatalf("retried %s = %d %s", op, rec.Code, rec.Body)
				}
				if groupID == "" {
					var created struct{ ID string }
					_ = json.Unmarshal(rec.Body.Bytes(), &created)
					groupID = created.ID
				}
				g, err := st.Groups().GetGroupByID(ctx, groupID)
				if err != nil {
					t.Fatal(err)
				}
				sort.Strings(g.Members)
				if g.DisplayName != "after" || strings.Join(g.Members, ",") != strings.Join(next, ",") {
					t.Fatalf("after the retry: %+v", g)
				}
			})
		}
	}
}

// failMemberWrite makes every insert of userID into group_members fail until mend.
func failMemberWrite(t *testing.T, cfg *config.Config, userID string) (mend func()) {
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
	stmts := []string{`CREATE TRIGGER fail_member BEFORE INSERT ON group_members WHEN NEW.user_id = '` + userID + `' BEGIN SELECT RAISE(ABORT, 'injected'); END`}
	undo := []string{`DROP TRIGGER fail_member`}
	if driver == "pgx" {
		stmts = []string{
			`CREATE FUNCTION fail_member() RETURNS trigger AS $$ BEGIN IF NEW.user_id = '` + userID + `' THEN RAISE EXCEPTION 'injected'; END IF; RETURN NEW; END $$ LANGUAGE plpgsql`,
			`CREATE TRIGGER fail_member BEFORE INSERT ON group_members FOR EACH ROW EXECUTE FUNCTION fail_member()`,
		}
		undo = []string{`DROP TRIGGER fail_member ON group_members`, `DROP FUNCTION fail_member()`}
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		for _, s := range undo {
			if _, err := db.Exec(s); err != nil {
				t.Fatal(err)
			}
		}
	}
}
