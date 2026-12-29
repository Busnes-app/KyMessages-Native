package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const (
	newOrg    = "00000000-0000-4000-8000-0000000000a1"
	newPerson = "sub-newcomer"
)

// firstMinuteEnv is two replicas that synced before newOrg was made.
type firstMinuteEnv struct {
	keyringEnv
	replica *api.Server
	dir     *fakeDirectory
}

func newFirstMinuteEnv(t *testing.T, opts ...func(*config.Config)) *firstMinuteEnv {
	t.Helper()
	e := &firstMinuteEnv{dir: &fakeDirectory{}}
	e.srv, e.replica, e.st, e.cfg = newReplicas(t, append([]func(*config.Config){func(cfg *config.Config) {
		e.idp = newFakeIdP(t, cfg)
		e.idp.dir = e.dir
		cfg.SSO.Enabled = true
		cfg.SSO.KyIdentitySecret = "client-secret"
		cfg.SSO.AutoProvision = true
	}}, opts...)...)
	e.dir.list(listedOrg{ID: suspendOrg, Status: "active", Enabled: true, Revision: 10})
	if err := e.srv.SyncTenancy(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	e.dir.orgReads.Store(0)
	return e
}

func newOrgListed(status string, enabled bool) listedOrg {
	return listedOrg{ID: newOrg, Status: status, Enabled: enabled, Revision: 11}
}

func (e *firstMinuteEnv) web(t *testing.T, srv *api.Server, claims map[string]any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	login := webSignInRequest(srv, "GET", testSSOStart+"?web=1&retry=1&return_to="+url.QueryEscape("/console#room=r1"))
	for _, c := range cookies {
		login.Result().Header.Add("Set-Cookie", c.String())
	}
	full := map[string]any{"sub": newPerson, "preferred_username": "newcomer", "org_id": newOrg}
	for k, v := range claims {
		full[k] = v
	}
	return e.idp.completeSignIn(srv, login, full)
}

func setCookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	var last *http.Cookie
	for _, c := range w.Result().Cookies() {
		if strings.HasSuffix(c.Name, name) {
			last = c
		}
	}
	return last
}

func assertWaits(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Setting up your organization") || strings.Contains(w.Body.String(), newOrg) ||
		w.Header().Get("Refresh") != "10; url=/console#room=r1" || w.Header().Get("Cache-Control") != "no-store" || sessionCookie(w) != nil {
		t.Fatalf("want the wait page and no session: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	if c := loopCookie(w); c == nil || c.MaxAge >= 0 {
		t.Fatalf("the page's own next try would be stopped as a loop: %v", c)
	}
}

func (e *firstMinuteEnv) assertRefused(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusForbidden || w.Header().Get("Refresh") != "" || strings.Contains(w.Body.String(), "Setting up") || sessionCookie(w) != nil {
		t.Fatalf("want a refusal without a wait: %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	if _, err := e.st.Users().GetUserBySSO(context.Background(), "kyidentity", newPerson); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an account was made: %v", err)
	}
}

// The first person of an organisation made after the last sync signs in at the first try, whether
// this server has heard nothing of it or only a directory event.
func TestFirstSignInOfANewOrganisation(t *testing.T) {
	t.Parallel()
	for name, event := range map[string]bool{"unknown": false, "known by an event": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newFirstMinuteEnv(t)
			if event {
				directoryUpdate(t, e.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, newPerson, "newcomer", newOrg, "", true, "", 1)
			}
			e.dir.list(newOrgListed("active", true))
			if w := e.web(t, e.srv, nil); w.Code != http.StatusFound || w.Header().Get("Location") != "/console#room=r1" || sessionCookie(w) == nil {
				t.Fatalf("browser: %d %s", w.Code, w.Body.String())
			}
			if n := e.dir.orgReads.Load(); n != 1 {
				t.Errorf("%d reads of the org list, want 1", n)
			}
			if w := e.web(t, e.srv, nil); sessionCookie(w) == nil || e.dir.orgReads.Load() != 1 {
				t.Errorf("a known org was read again: %d, %d reads", w.Code, e.dir.orgReads.Load())
			}
		})
	}
	t.Run("app", func(t *testing.T) {
		t.Parallel()
		e := newFirstMinuteEnv(t)
		e.dir.list(newOrgListed("active", true))
		if ex, tok := e.nativeToken(t, "203.0.113.70:1", newPerson, "sid-1", map[string]any{"sub": newPerson, "org_id": newOrg}); tok == "" {
			t.Fatalf("app: %d %s", ex.Code, ex.Body.String())
		}
	})
}

// What the list says stays a refusal, for the browser and the app, and nobody gets an account.
func TestFirstSignInRefusals(t *testing.T) {
	t.Parallel()
	cell := func(cfg *config.Config) { cfg.Tenancy.Cells = []string{"eu"} }
	elsewhere := newOrgListed("active", true)
	elsewhere.HomeRegion = "us"
	for name, tc := range map[string]struct {
		org  *listedOrg
		opts []func(*config.Config)
	}{
		"never listed":  {},
		"suspended":     {org: &[]listedOrg{newOrgListed("suspended", true)}[0]},
		"deleted":       {org: &[]listedOrg{newOrgListed("deleted", false)}[0]},
		"app off":       {org: &[]listedOrg{newOrgListed("active", false)}[0]},
		"another cell":  {org: &elsewhere, opts: []func(*config.Config){cell}},
		"not provision": {org: &[]listedOrg{newOrgListed("active", true)}[0], opts: []func(*config.Config){func(cfg *config.Config) { cfg.SSO.AutoProvision = false }}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newFirstMinuteEnv(t, tc.opts...)
			if tc.org != nil {
				e.dir.list(*tc.org)
			}
			e.assertRefused(t, e.web(t, e.srv, nil))
			ex, tok := e.nativeToken(t, "203.0.113.71:1", newPerson, "sid-1", map[string]any{"sub": newPerson, "org_id": newOrg})
			if ex.Code != http.StatusForbidden || tok != "" {
				t.Fatalf("app: %d %s", ex.Code, ex.Body.String())
			}
		})
	}
}

// While the list cannot be read, the browser waits by itself and the app hears that it may try again;
// once it can, the same page's next try signs in and ends the wait.
func TestFirstSignInWaitsForTheList(t *testing.T) {
	t.Parallel()
	e := newFirstMinuteEnv(t)
	e.dir.mu.Lock()
	e.dir.down = true
	e.dir.mu.Unlock()

	first := e.web(t, e.srv, nil)
	assertWaits(t, first)
	began := setCookie(first, "ky_org_setup")
	if began == nil || !began.HttpOnly {
		t.Fatalf("no note of when the wait began: %v", began)
	}
	ex, tok := e.nativeToken(t, "203.0.113.72:1", newPerson, "sid-1", map[string]any{"sub": newPerson, "org_id": newOrg})
	var body struct{ Code string }
	_ = json.Unmarshal(ex.Body.Bytes(), &body)
	if ex.Code != http.StatusServiceUnavailable || body.Code != "org_setting_up" || ex.Header().Get("Retry-After") != "10" || tok != "" {
		t.Fatalf("app: %d %v %s", ex.Code, ex.Header(), ex.Body.String())
	}
	if _, err := e.st.Users().GetUserBySSO(context.Background(), "kyidentity", newPerson); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an account was made while waiting: %v", err)
	}

	// The wait counts from its first page, on any replica, and ends after three minutes.
	began.Value = strconv.FormatInt(time.Now().Add(-2*time.Minute).Unix(), 10)
	again := e.web(t, e.replica, nil, began)
	assertWaits(t, again)
	if c := setCookie(again, "ky_org_setup"); c == nil || c.Value != began.Value {
		t.Fatalf("the wait began anew: %v", c)
	}
	// A cookie from the future is not a start: the wait would not end.
	began.Value = strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	ahead := e.web(t, e.replica, nil, began)
	assertWaits(t, ahead)
	if c := setCookie(ahead, "ky_org_setup"); c == nil || c.Value >= began.Value {
		t.Fatalf("the wait begins in the future: %v", c)
	}
	began.Value = strconv.FormatInt(time.Now().Add(-3*time.Minute).Unix(), 10)
	late := e.web(t, e.replica, nil, began)
	if late.Code != http.StatusOK || late.Header().Get("Refresh") != "" || sessionCookie(late) != nil ||
		!strings.Contains(late.Body.String(), "administrator") || !strings.Contains(late.Body.String(), `href="/console#room=r1"`) {
		t.Fatalf("after three minutes: %d %v %s", late.Code, late.Header(), late.Body.String())
	}
	if c := setCookie(late, "ky_org_setup"); c == nil || c.MaxAge >= 0 {
		t.Fatalf("Try again would not wait again: %v", c)
	}

	e.dir.mu.Lock()
	e.dir.down = false
	e.dir.mu.Unlock()
	e.dir.list(newOrgListed("active", true))
	done := e.web(t, e.srv, nil, began)
	if done.Code != http.StatusFound || sessionCookie(done) == nil {
		t.Fatalf("the org is listed: %d %s", done.Code, done.Body.String())
	}
	if c := setCookie(done, "ky_org_setup"); c == nil || c.MaxAge >= 0 {
		t.Fatalf("the wait did not end: %v", c)
	}
}

// A list that was read but could not be applied (here: it calls the staff org deleted) keeps nobody
// waiting whom it does not let in; an org it opens is only not applied yet.
func TestFirstSignInAfterAListThatWasNotApplied(t *testing.T) {
	t.Parallel()
	cell := func(cfg *config.Config) { cfg.Tenancy.Cells = []string{"eu"} }
	elsewhere := newOrgListed("active", true)
	elsewhere.HomeRegion = "us"
	quotas := newOrgListed("active", true)
	quotas.Quotas = map[string]int64{"max_upload_bytes": 1}
	for name, tc := range map[string]struct {
		org   *listedOrg
		event bool
		waits bool
		opts  []func(*config.Config)
	}{
		"opened":                {org: &[]listedOrg{newOrgListed("active", true)}[0], waits: true},
		"opened, event first":   {org: &[]listedOrg{newOrgListed("active", true)}[0], event: true, waits: true},
		"not named":             {},
		"not named, event only": {event: true},
		"suspended":             {org: &[]listedOrg{newOrgListed("suspended", true)}[0]},
		"app off":               {org: &[]listedOrg{newOrgListed("active", false)}[0]},
		"another cell":          {org: &elsewhere, opts: []func(*config.Config){cell}},
		"refused quotas":        {org: &quotas},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newFirstMinuteEnv(t, tc.opts...)
			if tc.event {
				directoryUpdate(t, e.srv, "/api/sso/kyidentity/sync", testMultiTenantHMAC, newPerson, "newcomer", newOrg, "", true, "", 1)
			}
			list := []listedOrg{{ID: e.cfg.Tenancy.StaffOrgID, Status: "deleted", Revision: 11}} // fails
			if tc.org != nil {
				org := *tc.org
				org.Revision = 12
				list = append(list, org)
			}
			e.dir.list(list...)
			w := e.web(t, e.srv, nil)
			ex, tok := e.nativeToken(t, "203.0.113.74:1", newPerson, "sid-1", map[string]any{"sub": newPerson, "org_id": newOrg})
			if n := e.dir.orgReads.Load(); n != 2 || tok != "" {
				t.Fatalf("%d reads of the org list, want 2; app token %q", n, tok)
			}
			if tc.waits {
				assertWaits(t, w)
				if ex.Code != http.StatusServiceUnavailable {
					t.Fatalf("app: %d %s", ex.Code, ex.Body.String())
				}
				return
			}
			if w.Code != http.StatusForbidden || w.Header().Get("Refresh") != "" || sessionCookie(w) != nil {
				t.Fatalf("browser: want a refusal without a wait: %d %s", w.Code, w.Body.String())
			}
			if got := strings.TrimSpace(requestAnswer(ex)); got != "403 org_not_active" {
				t.Fatalf("app = %s", got)
			}
		})
	}
}

// What another replica read meanwhile counts, also when this one's own read hangs: a suspended org
// is refused then, not kept waiting.
func TestFirstSignInUsesWhatAnotherReplicaRead(t *testing.T) {
	t.Parallel()
	e := newFirstMinuteEnv(t)
	hang := make(chan struct{})
	defer close(hang)
	e.dir.mu.Lock()
	e.dir.slow = hang
	e.dir.mu.Unlock()
	got := make(chan *httptest.ResponseRecorder, 1)
	go func() { got <- e.web(t, e.srv, nil) }()
	for end := time.Now().Add(4 * time.Second); e.dir.orgReads.Load() == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	e.dir.mu.Lock()
	e.dir.slow = nil
	e.dir.mu.Unlock()
	e.dir.list(newOrgListed("suspended", true))
	if err := e.replica.SyncTenancy(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	e.assertRefused(t, <-got)
}

// Nobody whom the sign-in would refuse anyway gets the wait page or starts a read of the list, and
// neither does an export-only sign-in.
func TestNoWaitForPeopleWhoAreRefused(t *testing.T) {
	t.Parallel()
	// refused has the list unreadable, so whoever is let through would wait.
	refused := func(t *testing.T, claims map[string]any, setUp func(e *firstMinuteEnv), opts ...func(*config.Config)) {
		t.Parallel()
		e := newFirstMinuteEnv(t, opts...)
		setUp(e)
		e.dir.mu.Lock()
		e.dir.down = true
		e.dir.mu.Unlock()
		full := map[string]any{"sub": "sub-old", "org_id": newOrg, "sid": "sid-1"}
		for k, v := range claims {
			full[k] = v
		}
		e.assertRefused(t, e.idp.completeSignIn(e.srv, e.start(t, xwingPK(t), "/console"), full))
		ex, tok := e.nativeToken(t, "203.0.113.73:1", "sub-old", "sid-1", full)
		if got := strings.TrimSpace(requestAnswer(ex)); got != "403 org_not_active" || tok != "" {
			t.Fatalf("app = %s", got)
		}
		if n := e.dir.orgReads.Load(); n != 0 {
			t.Errorf("%d reads of the org list, want none", n)
		}
	}
	ctx := context.Background()
	account := func(status, org string) func(*firstMinuteEnv) {
		return func(e *firstMinuteEnv) {
			u := &store.User{ID: "usr_old", Username: "old", Role: "user", SSOProvider: "kyidentity", SSOSubject: "sub-old", Status: status, OrgID: org}
			if err := e.st.Users().CreateUser(ctx, u); err != nil {
				t.Error(err)
			}
		}
	}
	later := time.Now().Add(time.Hour).Unix()
	logout := func(sid string) func(*firstMinuteEnv) {
		return func(e *firstMinuteEnv) {
			if _, _, err := e.st.Sessions().ApplySSOLogout(ctx, e.idp.issuer, "sub-old", newOrg, sid, "jti-1", later); err != nil && !errors.Is(err, store.ErrNotFound) {
				t.Error(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		claims map[string]any
		setUp  func(*firstMinuteEnv)
		opts   []func(*config.Config)
	}{
		"disabled":             {setUp: account("disabled", newOrg)},
		"deleted":              {setUp: account("deleted", newOrg)},
		"paused":               {setUp: account(store.UserPaused, newOrg)},
		"another organisation": {setUp: account("active", suspendOrg)},
		"erased": {setUp: func(e *firstMinuteEnv) {
			if err := e.st.Chat().RememberErasedSubject(ctx, "sub-old", newOrg); err != nil {
				t.Error(err)
			}
		}},
		"signed out meanwhile":              {setUp: logout("sid-1")},
		"signed out meanwhile, has account": {setUp: func(e *firstMinuteEnv) { account("active", newOrg)(e); logout("sid-1")(e) }},
		"key for another organisation": {setUp: func(*firstMinuteEnv) {}, claims: map[string]any{
			"keyring_handoff": map[string]any{"org_id": suspendOrg, "keyring_version": "k", "key_version": 1, "delivered": false},
		}},
		"not provisioned here": {setUp: func(*firstMinuteEnv) {}, opts: []func(*config.Config){func(cfg *config.Config) { cfg.SSO.AutoProvision = false }}},
	} {
		t.Run(name, func(t *testing.T) { refused(t, tc.claims, tc.setUp, tc.opts...) })
	}
	t.Run("nobody else", func(t *testing.T) { // the same sign-ins without a reason to refuse
		t.Parallel()
		e := newFirstMinuteEnv(t)
		e.dir.mu.Lock()
		e.dir.down = true
		e.dir.mu.Unlock()
		claims := map[string]any{"sub": "sub-old", "org_id": newOrg, "sid": "sid-1",
			"keyring_handoff": map[string]any{"org_id": newOrg, "keyring_version": "k", "key_version": 1, "delivered": false}}
		for _, who := range []string{"new", "has account"} {
			if w := e.idp.completeSignIn(e.srv, e.start(t, xwingPK(t), "/console"), claims); w.Code != http.StatusOK || w.Header().Get("Refresh") == "" {
				t.Fatalf("%s: %d %s", who, w.Code, w.Body.String())
			}
			if ex, _ := e.nativeToken(t, "203.0.113.73:1", "sub-old", "sid-1", claims); ex.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s, app: %d %s", who, ex.Code, ex.Body.String())
			}
			if who == "new" {
				account("active", newOrg)(e)
			}
		}
	})
	t.Run("signed out during the read", func(t *testing.T) {
		t.Parallel()
		e := newFirstMinuteEnv(t)
		slow := make(chan struct{})
		e.dir.mu.Lock()
		e.dir.slow = slow
		e.dir.mu.Unlock()
		got := make(chan *httptest.ResponseRecorder, 1)
		go func() { got <- e.web(t, e.srv, map[string]any{"sub": "sub-old", "sid": "sid-1"}) }()
		for end := time.Now().Add(4 * time.Second); e.dir.orgReads.Load() == 0 && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond)
		}
		logout("sid-1")(e)
		e.dir.mu.Lock()
		e.dir.down = true
		e.dir.mu.Unlock()
		close(slow)
		e.assertRefused(t, <-got)
	})
	t.Run("export only", func(t *testing.T) {
		t.Parallel()
		e := newFirstMinuteEnv(t)
		e.dir.list(newOrgListed("active", true))
		e.assertRefused(t, e.web(t, e.srv, map[string]any{"export_only": true}))
		if n := e.dir.orgReads.Load(); n != 0 {
			t.Errorf("%d reads of the org list, want none", n)
		}
	})
}

// Sign-ins cannot drive KyIdentity: those that wait share a read, and all servers share a budget.
func TestFirstSignInReadsAreLimited(t *testing.T) {
	t.Parallel()
	e := newFirstMinuteEnv(t)
	e.dir.mu.Lock()
	e.dir.slow = make(chan struct{})
	e.dir.mu.Unlock()
	pages := make([]*httptest.ResponseRecorder, 5)
	var wg sync.WaitGroup
	for i := range pages {
		wg.Go(func() { pages[i] = e.web(t, e.srv, nil) })
	}
	for end := time.Now().Add(4 * time.Second); e.dir.orgReads.Load() == 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	e.dir.list(newOrgListed("active", true))
	time.Sleep(200 * time.Millisecond) // the others have asked by now
	e.dir.mu.Lock()
	close(e.dir.slow)
	e.dir.slow = nil
	e.dir.mu.Unlock()
	wg.Wait()
	for i, w := range pages {
		if sessionCookie(w) == nil && w.Code != http.StatusUnauthorized && w.Code != http.StatusConflict {
			t.Errorf("sign-in %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	if n := e.dir.orgReads.Load(); n > 2 {
		t.Errorf("%d reads for 5 sign-ins at once, want at most 2", n)
	}

	unlisted := map[string]any{"sub": "sub-other", "preferred_username": "other", "org_id": "00000000-0000-4000-8000-0000000000a2"}
	before := e.dir.orgReads.Load()
	var last *httptest.ResponseRecorder
	for i := range 14 {
		last = e.web(t, []*api.Server{e.srv, e.replica}[i%2], unlisted)
	}
	if n := e.dir.orgReads.Load() - before; n > 12 {
		t.Errorf("%d reads for 14 sign-ins in one minute, want at most 12", n)
	}
	assertWaits(t, last)
}
