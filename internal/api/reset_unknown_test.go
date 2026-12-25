package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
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
	db            *sql.DB
	idp           *fakeIdP
	first, second *api.Server
	// What the servers' look-ups of a person find: first signs in, second takes the events.
	signInLooks, eventLooks *lookups
	claims, body            map[string]any
}

// lookups answers the next blind look-ups of a person as if they had no account, and runs missed once
// after a look-up that found none.
type lookups struct {
	store.Store
	mu     sync.Mutex
	blind  int
	missed func()
}

func (l *lookups) Users() store.UserStore { return lookupUsers{l.Store.Users(), l} }

type lookupUsers struct {
	store.UserStore
	l *lookups
}

func (u lookupUsers) GetUserBySSO(ctx context.Context, provider, subject string) (*store.User, error) {
	found, err := u.UserStore.GetUserBySSO(ctx, provider, subject)
	u.l.mu.Lock()
	if u.l.blind > 0 {
		u.l.blind--
		found, err = nil, store.ErrNotFound
	}
	var missed func()
	if errors.Is(err, store.ErrNotFound) {
		missed, u.l.missed = u.l.missed, nil
	}
	u.l.mu.Unlock()
	if missed != nil {
		missed()
	}
	return found, err
}

// afterMiss runs do between a look-up that finds no account and what its caller does next.
func (l *lookups) afterMiss(do func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.missed = do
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
	p.signInLooks, p.eventLooks = &lookups{Store: st}, &lookups{Store: st}
	p.first, p.second = api.NewServer(cfg, p.signInLooks), api.NewServer(cfg, p.eventLooks)
	p.db = rawDB(t, cfg.Database)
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

// onlyAccount is the person's one account.
func (p *unknownPerson) onlyAccount(t *testing.T) *store.User {
	t.Helper()
	var n int
	if err := p.db.QueryRow(`SELECT COUNT(*) FROM users WHERE sso_subject = 'reset-sub'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the person has %d accounts, %v, want 1", n, err)
	}
	u, err := p.st.Users().GetUserBySSO(context.Background(), "kyidentity", "reset-sub")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func (p *unknownPerson) signedIn(t *testing.T, w *httptest.ResponseRecorder) bool {
	t.Helper()
	c := sessionCookie(w)
	if c == nil {
		return false
	}
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(c)
	rec := httptest.NewRecorder()
	p.first.ServeHTTP(rec, req)
	var me struct {
		Authenticated bool `json:"authenticated"`
	}
	return rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &me) == nil && me.Authenticated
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
			if !p.signedIn(t, fresh) {
				t.Fatal("the repeat of the reset ended the new session")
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

// A creation and the first sign-in at the same moment leave one account, with what the creation says,
// whichever wrote first and whatever the names. Its later events reach it.
func TestCreationBesideTheFirstSignInLeavesOneAccount(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		for _, name := range []string{"reset-sub", "other-name"} {
			for _, eventFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("multi=%t/%s/eventFirst=%t", multi, name, eventFirst), func(t *testing.T) {
					t.Parallel()
					p := newUnknownPerson(t, multi)
					p.body["userName"], p.body["roles"] = name, []any{map[string]any{"value": "admin", "primary": true}}
					create := func() {
						if code := p.deliver(t, "user.created", uuid.NewString(), 1); code != http.StatusOK {
							t.Errorf("creation = %d, want 200", code)
						}
					}
					if eventFirst { // the sign-in has looked already
						p.signInLooks.afterMiss(create)
						if w := p.idp.signIn(p.first, p.claims); !p.signedIn(t, w) {
							t.Fatalf("the sign-in = %d %s", w.Code, w.Body)
						}
					} else {
						p.eventLooks.afterMiss(func() {
							if w := p.idp.signIn(p.first, p.claims); !p.signedIn(t, w) {
								t.Errorf("the sign-in = %d %s", w.Code, w.Body)
							}
						})
						create()
					}
					if u := p.onlyAccount(t); u.Role != "admin" || u.Username != name || u.Status != "active" {
						t.Fatalf("the account: %+v", u)
					}

					p.claims["iat"] = time.Now().Unix() + 2
					w := p.idp.signIn(p.first, p.claims)
					if !p.signedIn(t, w) {
						t.Fatalf("a sign-in afterwards = %d %s", w.Code, w.Body)
					}
					if code := p.deliver(t, "user.deleted", uuid.NewString(), 2); code != http.StatusOK || p.signedIn(t, w) {
						t.Fatalf("deletion = %d, or it left the session", code)
					}
					p.expectNoAccount(t, "the deletion")
				})
			}
		}
	}
}

// The admin role KyIdentity sends for a customer's person is recorded as ignored once, also when the
// event is applied again, and not for one that failed.
func TestCustomerAdminIsRecordedOnce(t *testing.T) {
	t.Parallel()
	p := newUnknownPerson(t, true)
	org := uuid.NewString()
	admitOrg(t, p.st, org)
	p.body["org_id"], p.body["roles"] = org, []any{map[string]any{"value": "accounts", "primary": true}, map[string]any{"value": "admin"}}
	recorded := func() int {
		t.Helper()
		_, n, err := p.st.Audit().ListAuditRecords(context.Background(), 0, 10, "sso.customer_admin_ignored")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := p.st.Users().CreateUser(context.Background(), &store.User{ID: "usr_first", Username: "reset-sub", Role: "user", Status: "active", OrgID: org, SSOProvider: "kyidentity", SSOSubject: "reset-sub"}); err != nil {
		t.Fatal(err)
	}
	p.eventLooks.blind = 2
	if code := p.deliver(t, "user.created", "twice", 1); code != http.StatusServiceUnavailable || recorded() != 0 {
		t.Fatalf("missed twice = %d, %d records, want 503 and none", code, recorded())
	}
	p.eventLooks.blind = 1
	if code := p.deliver(t, "user.created", "twice", 1); code != http.StatusOK || recorded() != 1 {
		t.Fatalf("missed once = %d, %d records, want 200 and one", code, recorded())
	}
	if code := p.deliver(t, "user.created", "twice", 1); code != http.StatusOK || recorded() != 1 {
		t.Fatalf("sent again = %d, %d records, want 200 and one", code, recorded())
	}
	if u := p.onlyAccount(t); u.Role != "user" {
		t.Fatalf("the account: %+v", u)
	}
}

// An account that appears while its person's first sign-in is under way is checked like any other.
func TestFirstSignInChecksAnAccountThatAppeared(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		account store.User
		want    int
	}{
		"active":      {store.User{Status: "active", OrgID: testStaffOrg}, http.StatusFound},
		"inactive":    {store.User{Status: "inactive", OrgID: testStaffOrg}, http.StatusForbidden},
		"app off":     {store.User{Status: store.UserPaused, OrgID: testStaffOrg}, http.StatusForbidden},
		"another org": {store.User{Status: "active", OrgID: uuid.NewString()}, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newUnknownPerson(t, true)
			p.signInLooks.afterMiss(func() {
				u := c.account
				u.ID, u.Username, u.Role, u.SSOProvider, u.SSOSubject = "usr_first", "reset-sub", "user", "kyidentity", "reset-sub"
				if err := p.st.Users().CreateUser(context.Background(), &u); err != nil {
					t.Error(err)
				}
			})
			w := p.idp.signIn(p.first, p.claims)
			if w.Code != c.want || p.signedIn(t, w) != (c.want == http.StatusFound) {
				t.Fatalf("the sign-in = %d %s, want %d", w.Code, w.Body, c.want)
			}
			if u := p.onlyAccount(t); u.ID != "usr_first" {
				t.Fatalf("the account: %+v", u)
			}
		})
	}
}

// The same for the apps' sign-in.
func TestFirstAppSignInChecksAnAccountThatAppeared(t *testing.T) {
	t.Parallel()
	for status, want := range map[string]int{"active": http.StatusOK, "inactive": http.StatusForbidden} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			e := newKeyringEnv(t)
			looks := &lookups{Store: e.st}
			e.srv = api.NewServer(e.cfg, looks)
			t.Cleanup(e.srv.CloseChat)
			looks.afterMiss(func() {
				if err := e.st.Users().CreateUser(context.Background(), &store.User{ID: "usr_first", Username: "app-sub", Role: "user", Status: status, OrgID: keyringOrg, SSOProvider: "kyidentity", SSOSubject: "app-sub"}); err != nil {
					t.Error(err)
				}
			})
			w, token := e.nativeToken(t, "203.0.113.9:1", "app-sub", "sid", keyringClaims("app-sub", true))
			if w.Code != want || (token != "") != (want == http.StatusOK) {
				t.Fatalf("the sign-in = %d %s, want %d", w.Code, w.Body, want)
			}
		})
	}
}

// Whatever takes access from a person ends the session of a first sign-in that finished between the
// event's look-up and its write, in the same delivery.
func TestEventEndsAFirstSignInThatFinishedMeanwhile(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ kind, reason string }{
		"reset":    {kind: "user.mfa_reset"},
		"deleted":  {kind: "user.deleted"},
		"inactive": {kind: "user.updated"},
		"app off":  {kind: "user.updated", reason: "org_not_active"},
	} {
		for _, multi := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/multi=%t", name, multi), func(t *testing.T) {
				t.Parallel()
				p := newUnknownPerson(t, multi)
				p.body["active"], p.body["ky_reason"] = c.kind == "user.mfa_reset", c.reason
				var w *httptest.ResponseRecorder
				p.eventLooks.afterMiss(func() {
					if w = p.idp.signIn(p.first, p.claims); !p.signedIn(t, w) {
						t.Errorf("the sign-in = %d %s", w.Code, w.Body)
					}
				})
				if code := p.deliver(t, c.kind, uuid.NewString(), 1); code != http.StatusOK {
					t.Fatalf("event = %d, want 200", code)
				}
				if w == nil || p.signedIn(t, w) {
					t.Fatal("the session outlived the event")
				}
				if c.kind == "user.deleted" {
					p.expectNoAccount(t, "the deletion")
				}
			})
		}
	}
}

// If the account is missed twice, nothing is spent and KyIdentity repeats the event.
func TestEventThatMissesTheAccountTwiceIsRepeated(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"user.mfa_reset", "user.deleted", "user.created"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			p := newUnknownPerson(t, false)
			w := p.idp.signIn(p.first, p.claims)
			p.body["roles"] = []any{map[string]any{"value": "admin", "primary": true}}
			id := uuid.NewString()
			p.eventLooks.blind = 2
			if code := p.deliver(t, kind, id, 1); code != http.StatusServiceUnavailable || !p.signedIn(t, w) {
				t.Fatalf("missed twice = %d, want 503 and nothing changed", code)
			}
			if code := p.deliver(t, kind, id, 1); code != http.StatusOK || p.signedIn(t, w) {
				t.Fatalf("repeat = %d, want 200 and the session ended", code)
			}
		})
	}
}

// A first sign-in whose organization ends while it is under way creates no account, whose name would
// stay taken.
func TestFirstSignInCreatesNoAccountInAnEndedOrg(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TenantStatusSuspended, store.TenantStatusDeleted} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			p := newUnknownPerson(t, true)
			p.signInLooks.afterMiss(func() {
				if _, err := p.st.Chat().ApplyTenantLifecycle(context.Background(), testStaffOrg, status, 99); err != nil {
					t.Error(err)
				}
			})
			if w := p.idp.signIn(p.first, p.claims); w.Code != http.StatusUnauthorized || sessionCookie(w) != nil {
				t.Fatalf("the sign-in = %d %s, want 401", w.Code, w.Body)
			}
			p.expectNoAccount(t, "the sign-in")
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
	if applied, err := st.Users().FenceDirectorySubject(ctx, missing, "https://id.example", ev); !errors.Is(err, store.ErrSubjectHasAccount) || applied {
		t.Fatalf("removal of a person whose account just appeared: %v, %v, want ErrSubjectHasAccount", applied, err)
	}
	if applied, err := st.Users().ResetDirectoryMFA(ctx, missing, "https://id.example", ev); !errors.Is(err, store.ErrSubjectHasAccount) || applied {
		t.Fatalf("reset of a person whose account just appeared: %v, %v, want ErrSubjectHasAccount", applied, err)
	}
	if applied, err := st.Users().ResetDirectoryMFA(ctx, u, "https://id.example", ev); err != nil || !applied {
		t.Fatalf("repeat: %v, %v, want applied", applied, err)
	}
}

// Whatever creates, resets or removes a person holds the identity's lock for it. On SQLite every
// write waits for the one before.
func TestDirectoryEventAndFirstSignInWaitForEachOther(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	if cfg.Database.Driver != "postgres" {
		t.Skip("row locks need PostgreSQL")
	}
	db := rawDB(t, cfg.Database)
	const issuer = "https://id.example"
	missing := store.User{SSOProvider: "kyidentity", SSOSubject: "busy-sub"}
	account := missing
	account.ID, account.Username, account.Role, account.Status = "usr_busy", "busy", "user", "active"
	event := func(revision int64) store.DirectoryEvent {
		return store.DirectoryEvent{ID: uuid.NewString(), Revision: revision}
	}
	steps := []struct {
		name string
		run  func(context.Context) error
	}{
		{"reset", func(ctx context.Context) error {
			_, err := st.Users().ResetDirectoryMFA(ctx, &missing, issuer, event(1))
			return err
		}},
		{"removal", func(ctx context.Context) error {
			_, err := st.Users().FenceDirectorySubject(ctx, &missing, issuer, event(2))
			return err
		}},
		{"first sign-in", func(ctx context.Context) error {
			u := account
			return st.Users().CreateSSOUser(ctx, &u, store.SSOSession{Issuer: issuer, IssuedAt: time.Now().Unix() + 60, Generation: 1 << 40})
		}},
		{"deletion", func(ctx context.Context) error {
			_, err := st.Users().DeleteDirectoryUser(ctx, &account, issuer, event(3))
			return err
		}},
		{"creation", func(ctx context.Context) error {
			u := account
			_, err := st.Users().CreateDirectoryUser(ctx, &u, event(4))
			return err
		}},
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO sso_identities (subject, org_id) VALUES ('busy-sub', '')`); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		if err := step.run(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s while the identity is locked: %v, want it to wait", step.name, err)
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
