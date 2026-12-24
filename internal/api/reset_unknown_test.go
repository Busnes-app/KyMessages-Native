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

// unknownPerson is a person without an account, a server of two replicas, and their KyIdentity.
type unknownPerson struct {
	st            store.Store
	idp           *fakeIdP
	first, second *api.Server
	claims, body  map[string]any
}

func newUnknownPerson(t *testing.T, multi bool) *unknownPerson {
	t.Helper()
	_, st, cfg := setupTestServer(t)
	cfg.SSO.Enabled, cfg.SSO.AutoProvision = true, true
	cfg.SSO.KyIdentityHMACSecret = testMultiTenantHMAC
	p := &unknownPerson{st: st,
		claims: map[string]any{"sub": "reset-sub", "preferred_username": "reset-sub"},
		body:   map[string]any{"id": "reset-sub", "userName": "reset-sub", "active": true, "roles": []any{}},
	}
	if multi {
		cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: testStaffOrg}
		admitOrg(t, st, testStaffOrg)
		p.claims["org_id"], p.body["org_id"] = testStaffOrg, testStaffOrg
	}
	p.idp = makeFakeIdP(t, cfg, true)
	p.first, p.second = api.NewServer(cfg, st), api.NewServer(cfg, st)
	t.Cleanup(p.first.CloseChat)
	t.Cleanup(p.second.CloseChat)
	return p
}

func (p *unknownPerson) deliver(t *testing.T, kind, id string, revision int) int {
	t.Helper()
	p.body["meta"] = map[string]any{"version": fmt.Sprintf(`W/"%d"`, revision)}
	body, _ := json.Marshal(p.body)
	h, err := syncauth.Sign([]byte(testMultiTenantHMAC), time.Now(), kind, id, body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, directoryRoute, bytes.NewReader(body))
	h.Apply(req)
	rec := httptest.NewRecorder()
	p.second.ServeHTTP(rec, req)
	return rec.Code
}

// duringSignIn runs event while the person's sign-in waits for its token, and returns the sign-in's
// answer. The clocks say nothing: the token is even dated after the event.
func (p *unknownPerson) duringSignIn(t *testing.T, event func()) *httptest.ResponseRecorder {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	p.idp.mu.Lock()
	p.idp.onToken = func() { close(entered); <-release }
	p.idp.mu.Unlock()
	p.claims["iat"] = time.Now().Unix() + 30
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- p.idp.signIn(p.first, p.claims) }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("exchange did not start")
	}
	func() { defer close(release); event() }()
	w := <-done
	p.idp.mu.Lock()
	p.idp.onToken = nil
	p.idp.mu.Unlock()
	return w
}

func (p *unknownPerson) expectNoAccount(t *testing.T, after string) {
	t.Helper()
	if u, err := p.st.Users().GetUserBySSO(context.Background(), "kyidentity", "reset-sub"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("account after %s: %+v, %v", after, u, err)
	}
}

// A reset for a person without an account is acknowledged, and what KyIdentity sends next applies.
// Their first sign-in, begun before the reset and finished after it, ends without a session, with
// no logout delivered at all; so does one that brings an older ID token later. A new one works.
func TestResetBeforeTheFirstSignInEndsOneUnderWay(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("multi=%t", multi), func(t *testing.T) {
			t.Parallel()
			p := newUnknownPerson(t, multi)
			resetID := uuid.NewString()
			w := p.duringSignIn(t, func() {
				if code := p.deliver(t, "user.mfa_reset", resetID, 1); code != http.StatusOK {
					t.Errorf("reset for a person without an account = %d, want 200", code)
				}
			})
			if sessionCookie(w) != nil || w.Code != http.StatusUnauthorized {
				t.Fatalf("the sign-in under way = %d, want 401 without a session", w.Code)
			}
			p.expectNoAccount(t, "the reset")

			if code := p.deliver(t, "user.updated", uuid.NewString(), 2); code != http.StatusOK {
				t.Fatalf("the person's next event = %d, want 200", code)
			}
			if u, err := p.st.Users().GetUserBySSO(context.Background(), "kyidentity", "reset-sub"); err != nil || u.Status != "active" {
				t.Fatalf("the person after the next event: %+v, %v", u, err)
			}
			p.claims["iat"] = time.Now().Unix() - 60
			if w := p.idp.signIn(p.first, p.claims); sessionCookie(w) != nil {
				t.Fatalf("an ID token from before the reset got a session: %d", w.Code)
			}
			p.claims["iat"] = time.Now().Unix() + 2
			fresh := p.idp.signIn(p.first, p.claims)
			if sessionCookie(fresh) == nil {
				t.Fatalf("a sign-in after the reset = %d %s", fresh.Code, fresh.Body)
			}
			// The reset's repeat is spent: it ends nothing.
			if code := p.deliver(t, "user.mfa_reset", resetID, 1); code != http.StatusOK {
				t.Fatalf("repeat of the reset = %d", code)
			}
			req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
			req.AddCookie(sessionCookie(fresh))
			rec := httptest.NewRecorder()
			p.first.ServeHTTP(rec, req)
			var me struct {
				Authenticated bool `json:"authenticated"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || !me.Authenticated {
				t.Fatalf("the new session after the repeat = %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// An event that takes access from a person without an account is accepted, also when somebody else
// has their name here, and leaves no account: not by itself, not through a sign-in under way, an
// older ID token or an older creation delivered late. Active again, the person gets one.
func TestRemovalOfAPersonWithoutAnAccountCreatesNone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		kind, reason string
		multi, taken bool
		orgNamed     bool
	}{
		"inactive":             {kind: "user.updated"},
		"inactive, name taken": {kind: "user.updated", taken: true},
		"created inactive":     {kind: "user.created", taken: true},
		"app off, name taken":  {kind: "user.updated", reason: "org_not_active", taken: true},
		"deleted":              {kind: "user.deleted", taken: true},
		"org named":            {kind: "user.updated", orgNamed: true}, // single mode ignores it
		"multi, inactive":      {kind: "user.updated", multi: true},
		"multi, name taken":    {kind: "user.updated", multi: true, taken: true},
		"multi, deleted":       {kind: "user.deleted", multi: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newUnknownPerson(t, c.multi)
			other := &store.User{ID: "usr_other", Username: "reset-sub", Role: "user", Status: "active", SSOProvider: "local"}
			if c.taken {
				if err := p.st.Users().CreateUser(context.Background(), other); err != nil {
					t.Fatal(err)
				}
				p.claims["preferred_username"] = "free-name"
			}
			if c.orgNamed { // single-mode accounts carry none
				p.body["org_id"] = testStaffOrg
			}
			p.body["active"], p.body["ky_reason"] = false, c.reason
			w := p.duringSignIn(t, func() {
				if code := p.deliver(t, c.kind, uuid.NewString(), 5); code != http.StatusOK {
					t.Errorf("removal = %d, want 200", code)
				}
				p.expectNoAccount(t, "the removal")
			})
			if sessionCookie(w) != nil || w.Code != http.StatusUnauthorized {
				t.Fatalf("the sign-in under way = %d, want 401 without a session", w.Code)
			}
			p.expectNoAccount(t, "the sign-in under way")
			p.claims["iat"] = time.Now().Unix() - 60
			if w := p.idp.signIn(p.first, p.claims); sessionCookie(w) != nil {
				t.Fatalf("an older ID token got a session: %d", w.Code)
			}
			p.expectNoAccount(t, "an older ID token")

			p.body["active"], p.body["userName"] = true, "free-name"
			delete(p.body, "ky_reason")
			if code := p.deliver(t, "user.created", uuid.NewString(), 4); code != http.StatusOK {
				t.Fatalf("older creation = %d, want 200", code)
			}
			p.expectNoAccount(t, "an older creation")
			if u, err := p.st.Users().GetUserByID(context.Background(), other.ID); c.taken && (err != nil || u.Status != "active") {
				t.Fatalf("the account that has the name: %+v, %v", u, err)
			}

			if code := p.deliver(t, "user.updated", uuid.NewString(), 6); code != http.StatusOK {
				t.Fatalf("active again = %d, want 200", code)
			}
			p.claims["iat"] = time.Now().Unix() + 2
			if w := p.idp.signIn(p.first, p.claims); sessionCookie(w) == nil {
				t.Fatalf("a sign-in after that = %d %s", w.Code, w.Body)
			}
		})
	}
}

// A sign-in that is under way when the account is removed is refused. Somebody new with that name gets
// in afterwards.
func TestDeletionRefusesASignInUnderWay(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		t.Run(fmt.Sprintf("multi=%t", multi), func(t *testing.T) {
			t.Parallel()
			p := newUnknownPerson(t, multi)
			if code := p.deliver(t, "user.created", uuid.NewString(), 1); code != http.StatusOK {
				t.Fatalf("creation = %d", code)
			}
			w := p.duringSignIn(t, func() {
				if code := p.deliver(t, "user.deleted", uuid.NewString(), 2); code != http.StatusOK {
					t.Errorf("deletion = %d, want 200", code)
				}
			})
			if sessionCookie(w) != nil || w.Code != http.StatusUnauthorized {
				t.Fatalf("the sign-in under way = %d, want 401 without a session", w.Code)
			}
			p.expectNoAccount(t, "the deletion")

			p.claims["sub"], p.claims["iat"] = "new-sub", time.Now().Unix()+2
			if w := p.idp.signIn(p.first, p.claims); sessionCookie(w) == nil {
				t.Fatalf("somebody new with that name = %d %s", w.Code, w.Body)
			}
		})
	}
}

// The same for the apps' sign-in, and after an erasure or a reset, which leaves the account.
func TestRemovalRefusesAnAppSignInUnderWay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	event := store.DirectoryEvent{ID: "event", Revision: 5}
	for name, c := range map[string]struct {
		account bool
		stays   bool
		want    int
		remove  func(e *keyringEnv, u *store.User) error
	}{
		"deletion": {account: true, want: http.StatusUnauthorized, remove: func(e *keyringEnv, u *store.User) error {
			_, err := e.st.Users().DeleteDirectoryUser(ctx, u, e.idp.issuer, event)
			return err
		}},
		"reset": {account: true, stays: true, want: http.StatusUnauthorized, remove: func(e *keyringEnv, u *store.User) error {
			_, err := e.st.Users().ResetDirectoryMFA(ctx, u, e.idp.issuer, event)
			return err
		}},
		"deletion before the first sign-in": {want: http.StatusUnauthorized, remove: func(e *keyringEnv, u *store.User) error {
			_, err := e.st.Users().FenceDirectorySubject(ctx, u, e.idp.issuer, event)
			return err
		}},
		"erasure before the first sign-in": {want: http.StatusForbidden, remove: func(e *keyringEnv, u *store.User) error {
			return e.st.Chat().RememberErasedSubject(ctx, u.SSOSubject, u.OrgID)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newKeyringEnv(t)
			u := &store.User{SSOProvider: "kyidentity", SSOSubject: "app-sub", OrgID: keyringOrg}
			if c.account {
				u.ID, u.Username, u.Role, u.Status = "usr_app", "app-sub", "user", "active"
				if err := e.st.Users().CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			e.idp.mu.Lock()
			e.idp.onToken = func() {
				if err := c.remove(e, u); err != nil {
					t.Error(err)
				}
			}
			e.idp.mu.Unlock()
			claims := keyringClaims("app-sub", true)
			claims["iat"] = time.Now().Unix() + 30
			w, token := e.nativeToken(t, "203.0.113.9:1", "app-sub", "sid", claims)
			if w.Code != c.want || token != "" {
				t.Fatalf("the sign-in under way = %d %s, want %d", w.Code, w.Body, c.want)
			}
			if u, err := e.st.Users().GetUserBySSO(ctx, "kyidentity", "app-sub"); c.stays && err != nil || !c.stays && !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("account after it: %+v, %v", u, err)
			}

			e.idp.mu.Lock()
			e.idp.onToken = nil
			e.idp.mu.Unlock()
			claims = keyringClaims("new-sub", true)
			if !c.stays {
				claims["preferred_username"] = "app-sub"
			}
			if w, token := e.nativeToken(t, "203.0.113.9:1", "new-sub", "sid2", claims); token == "" {
				t.Fatalf("somebody new with that name = %d %s", w.Code, w.Body)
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
	if applied, err := st.Users().FenceDirectorySubject(ctx, missing, "https://id.example", ev); err == nil || applied || errors.Is(err, store.ErrCommitUnknown) {
		t.Fatalf("removal of a person whose account just appeared: %v, %v, want an error", applied, err)
	}
	if applied, err := st.Users().ResetDirectoryMFA(ctx, missing, "https://id.example", ev); err == nil || applied || errors.Is(err, store.ErrCommitUnknown) {
		t.Fatalf("reset of a person whose account just appeared: %v, %v, want an error", applied, err)
	}
	if applied, err := st.Users().ResetDirectoryMFA(ctx, u, "https://id.example", ev); err != nil || !applied {
		t.Fatalf("repeat: %v, %v, want applied", applied, err)
	}
}

// A sign-in creates its account and its session under the identity's lock, and may commit after an
// event looked for the account. The event waits for it, and a sign-in for the event.
func TestDirectoryEventAndFirstSignInWaitForEachOther(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	db := rawDB(t, cfg.Database)
	missing := store.User{SSOProvider: "kyidentity", SSOSubject: "busy-sub"}
	steps := []struct {
		name string
		run  func(context.Context) error
	}{
		{"reset", func(ctx context.Context) error {
			_, err := st.Users().ResetDirectoryMFA(ctx, &missing, "https://id.example", store.DirectoryEvent{ID: uuid.NewString(), Revision: 1})
			return err
		}},
		{"removal", func(ctx context.Context) error {
			_, err := st.Users().FenceDirectorySubject(ctx, &missing, "https://id.example", store.DirectoryEvent{ID: uuid.NewString(), Revision: 2})
			return err
		}},
		{"first sign-in", func(ctx context.Context) error {
			u := missing
			u.ID, u.Username, u.Role, u.Status = "usr_busy", "busy", "user", "active"
			return st.Users().CreateSSOUser(ctx, &u, store.SSOSession{Issuer: "https://id.example", IssuedAt: time.Now().Unix() + 60, Generation: 1 << 40})
		}},
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO sso_identities (subject, org_id) VALUES ('busy-sub', '')`); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		if err := step.run(ctx); err == nil {
			t.Errorf("%s did not wait for the identity's lock", step.name)
		}
		cancel()
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		if err := step.run(context.Background()); err != nil {
			t.Fatalf("%s afterwards: %v", step.name, err)
		}
	}
}
