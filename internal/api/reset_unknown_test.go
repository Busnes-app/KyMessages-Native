package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

// A reset for a person without an account is acknowledged, and what KyIdentity sends next applies.
// Their first sign-in, begun before the reset and finished after it, ends without a session, with
// no logout delivered at all; so does one that brings an older ID token later. A new one works.
func TestResetBeforeTheFirstSignInEndsOneUnderWay(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("multi=%t", multi), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			_, st, cfg := setupTestServer(t)
			cfg.SSO.Enabled, cfg.SSO.AutoProvision = true, true
			cfg.SSO.KyIdentityHMACSecret = testMultiTenantHMAC
			claims := map[string]any{"sub": "reset-sub", "preferred_username": "reset-sub"}
			person := map[string]any{"id": "reset-sub", "userName": "reset-sub", "active": true, "roles": []any{}}
			if multi {
				cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
				admitOrg(t, st, testStaffOrg)
				claims["org_id"], person["org_id"] = testStaffOrg, testStaffOrg
			}
			idp := makeFakeIdP(t, cfg, true)
			first, second := api.NewServer(cfg, st), api.NewServer(cfg, st) // two replicas
			defer first.CloseChat()
			defer second.CloseChat()
			resetID := uuid.NewString()
			deliver := func(kind, id string, revision int) int {
				t.Helper()
				person["meta"] = map[string]any{"version": fmt.Sprintf(`W/"%d"`, revision)}
				body, _ := json.Marshal(person)
				h, err := syncauth.Sign([]byte(testMultiTenantHMAC), time.Now(), kind, id, body)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, directoryRoute, bytes.NewReader(body))
				h.Apply(req)
				rec := httptest.NewRecorder()
				second.ServeHTTP(rec, req)
				return rec.Code
			}

			// The clocks say nothing: the token under way is even dated after the reset.
			entered, release := make(chan struct{}), make(chan struct{})
			idp.mu.Lock()
			idp.onToken = func() { close(entered); <-release }
			idp.mu.Unlock()
			claims["iat"] = time.Now().Unix() + 30
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- idp.signIn(first, claims) }()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("exchange did not start")
			}
			code := deliver("user.mfa_reset", resetID, 1)
			close(release)
			if code != http.StatusOK {
				t.Fatalf("reset for a person without an account = %d, want 200", code)
			}
			if w := <-done; sessionCookie(w) != nil {
				t.Fatalf("the sign-in under way got a session: %d", w.Code)
			}
			idp.mu.Lock()
			idp.onToken = nil
			idp.mu.Unlock()

			if code := deliver("user.updated", uuid.NewString(), 2); code != http.StatusOK {
				t.Fatalf("the person's next event = %d, want 200", code)
			}
			if u, err := st.Users().GetUserBySSO(ctx, "kyidentity", "reset-sub"); err != nil || u.Status != "active" {
				t.Fatalf("the person after the next event: %+v, %v", u, err)
			}
			claims["iat"] = time.Now().Unix() - 60
			if w := idp.signIn(first, claims); sessionCookie(w) != nil {
				t.Fatalf("an ID token from before the reset got a session: %d", w.Code)
			}
			claims["iat"] = time.Now().Unix() + 2
			fresh := idp.signIn(first, claims)
			if sessionCookie(fresh) == nil {
				t.Fatalf("a sign-in after the reset = %d %s", fresh.Code, fresh.Body)
			}
			// The reset's repeat is spent: it ends nothing.
			if code := deliver("user.mfa_reset", resetID, 1); code != http.StatusOK {
				t.Fatalf("repeat of the reset = %d", code)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
			req.AddCookie(sessionCookie(fresh))
			rec := httptest.NewRecorder()
			first.ServeHTTP(rec, req)
			var me struct {
				Authenticated bool `json:"authenticated"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || !me.Authenticated {
				t.Fatalf("the new session after the repeat = %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// An account created between the reset's look-up and its write is not taken for a missing one:
// nothing is spent, so the repeat ends that account's sessions.
func TestResetDoesNotMissAnAccountCreatedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, _ := setupTestServer(t)
	u := &store.User{ID: "usr_late", Username: "late", SSOProvider: "kyidentity", SSOSubject: "late-sub", Status: "active", Role: "user"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	ev := store.DirectoryEvent{ID: uuid.NewString(), Revision: 1}
	missing := &store.User{SSOProvider: "kyidentity", SSOSubject: "late-sub"}
	if applied, err := st.Users().ResetDirectoryMFA(ctx, missing, "https://id.example", ev); err == nil || applied || errors.Is(err, store.ErrCommitUnknown) {
		t.Fatalf("reset of a person whose account just appeared: %v, %v, want an error", applied, err)
	}
	if applied, err := st.Users().ResetDirectoryMFA(ctx, u, "https://id.example", ev); err != nil || !applied {
		t.Fatalf("repeat: %v, %v, want applied", applied, err)
	}
}

// A sign-in creates its session under the identity's lock, before the account's row may be visible
// to a reset. The reset waits for it.
func TestResetWaitsForASessionBeingCreated(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	tx, err := rawDB(t, cfg.Database).BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO sso_identities (subject, org_id) VALUES ('busy-sub', '')`); err != nil {
		t.Fatal(err)
	}
	ev := store.DirectoryEvent{ID: uuid.NewString(), Revision: 1}
	missing := &store.User{SSOProvider: "kyidentity", SSOSubject: "busy-sub"}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := st.Users().ResetDirectoryMFA(ctx, missing, "https://id.example", ev); err == nil {
		t.Fatal("the reset did not wait for the identity's lock")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Users().ResetDirectoryMFA(context.Background(), missing, "https://id.example", ev); err != nil {
		t.Fatal(err)
	}
}
