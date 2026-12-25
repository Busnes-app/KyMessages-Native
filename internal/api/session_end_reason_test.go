package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

// newBrowserSession is a browser session of the person at KyIdentity, by its cookie.
func newBrowserSession(t *testing.T, st store.Store, issuer string, user *store.User, sid string, ttl time.Duration) *http.Cookie {
	t.Helper()
	ctx := context.Background()
	generation, err := st.Sessions().SSOGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tok := "tok_" + uuid.NewString()
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: crypto.SHA256Hex([]byte(tok)), UserID: user.ID, CreatedAt: now, ExpiresAt: now.Add(ttl), HardExpiresAt: now.Add(ttl),
		SSOSession: store.SSOSession{SID: sid, IssuedAt: now.Unix() + 1, Generation: generation, Issuer: issuer},
	}, user.PasswordHash); err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: auth.SessionCookieName, Value: tok}
}

// cookieMe is the whole answer of /api/auth/me to a browser with that cookie.
func cookieMe(t *testing.T, srv *api.Server, c *http.Cookie) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(c)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("me = %d %s", rec.Code, rec.Body)
	}
	return strings.TrimSpace(rec.Body.String())
}

const (
	meEnded   = `{"authenticated":false,"reason":"ended"}`
	meExpired = `{"authenticated":false,"reason":"expired"}`
	meUnknown = `{"authenticated":false}`
)

// A browser learns whether its session ran out or something ended it. What ends it later counts too;
// nothing takes an earlier "ended" back. An app hears what it always did.
func TestMeTellsABrowserHowItsSessionEnded(t *testing.T) {
	t.Parallel()
	const ranOut, cleaned, orgPause, signInAgain, signedOut, otherSignedOut = "ran out", "cleaned up", "org paused", "sign in again", "signed out", "another session signed out"
	const revoked, chatSignOut, role = "revoked", "signed out in Chat", "another role"
	for name, c := range map[string]struct {
		steps []string
		want  string
		app   string
	}{
		"ran out":                       {[]string{ranOut}, meExpired, "401 session_expired"},
		"ran out, cleaned up":           {[]string{ranOut, cleaned}, meExpired, "401 session_expired"},
		"org paused":                    {[]string{orgPause}, meExpired, "401 session_expired"},
		"sign in again":                 {[]string{signInAgain}, meEnded, "401 session_expired"},
		"another role":                  {[]string{role}, meEnded, "401 session_expired"},
		"signed out":                    {[]string{signedOut}, meEnded, "401 session_revoked"},
		"signed out in Chat":            {[]string{chatSignOut}, meEnded, "401 session_revoked"},
		"revoked":                       {[]string{revoked}, meEnded, "401 session_revoked"},
		"ran out, then sign in again":   {[]string{ranOut, cleaned, signInAgain}, meEnded, "401 session_expired"},
		"not cleaned, sign in again":    {[]string{ranOut, signInAgain}, meEnded, "401 session_expired"},
		"ran out, then another role":    {[]string{ranOut, cleaned, role}, meEnded, "401 session_expired"},
		"ran out, then signed out":      {[]string{ranOut, cleaned, signedOut}, meEnded, "401 session_revoked"},
		"ran out, then revoked":         {[]string{ranOut, cleaned, revoked}, meEnded, "401 session_revoked"},
		"org paused, then another role": {[]string{orgPause, role}, meEnded, "401 session_expired"},
		"ran out, another signed out":   {[]string{ranOut, cleaned, otherSignedOut}, meExpired, "401 session_expired"},
		"sign in again, org paused":     {[]string{signInAgain, orgPause}, meEnded, "401 session_expired"},
		"signed out, then org paused":   {[]string{signedOut, orgPause}, meEnded, "401 session_revoked"},
		"signed out, then another role": {[]string{signedOut, role}, meEnded, "401 session_revoked"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newSuspendEnv(t)
			ttl := time.Hour
			if c.steps[0] == ranOut {
				ttl = -time.Second
			}
			web := newBrowserSession(t, e.st, e.idp.issuer, e.user, "sid-web", ttl)
			phone := newBrowserSession(t, e.st, e.idp.issuer, e.user, "sid-web", ttl).Value // by bearer token
			for _, step := range c.steps {
				claims := map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": nil}
				var err error
				switch step {
				case ranOut:
					continue
				case cleaned:
					_, err = e.st.Sessions().CleanExpiredSessions(ctx)
				case role:
					u, gerr := e.st.Users().GetUserByID(ctx, e.user.ID)
					if gerr != nil {
						t.Fatal(gerr)
					}
					u.Role = "admin" // the delivery makes it "user"
					if err := e.st.Users().UpdateUser(ctx, u); err != nil {
						t.Fatal(err)
					}
					directoryUpdate(t, e.srv, directoryRoute, testMultiTenantHMAC, e.user.SSOSubject, e.user.Username, suspendOrg, "user", true, "", 11)
				case revoked:
					err = e.st.Sessions().DeleteUserSessions(ctx, e.user.ID)
				case chatSignOut:
					for _, tok := range []string{web.Value, phone} {
						if rec := adminDo(t, e.srv, &http.Cookie{Name: auth.SessionCookieName, Value: tok}, http.MethodPost, "/api/auth/logout", nil); rec.Code != http.StatusOK {
							t.Fatalf("sign-out = %d %s", rec.Code, rec.Body)
						}
					}
				default:
					switch step {
					case orgPause:
						claims["ky_reason"] = "org_not_active"
					case signInAgain:
						claims["ky_reason"] = "sign_in_again"
					case otherSignedOut:
						claims["sid"] = "sid-other"
					}
					if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)); rec.Code != http.StatusOK {
						t.Fatalf("%s = %d %s", step, rec.Code, rec.Body)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			for range 2 { // asking changes nothing
				if got := cookieMe(t, e.srv, web); got != c.want {
					t.Errorf("me = %s, want %s", got, c.want)
				}
			}
			if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", phone, nil, nil))); got != c.app {
				t.Errorf("by bearer token: %s, want %s", got, c.app)
			}
			if got := strings.TrimSpace(doBearerJSON(t, e.srv, http.MethodGet, "/api/auth/me", phone, nil, nil).Body.String()); got != meUnknown {
				t.Errorf("me by bearer token = %s, want no reason", got)
			}
		})
	}
}

// A cookie the server has no record of (restored from a backup, made up, a meeting guest's) gives no reason.
func TestMeGivesNoReasonItDoesNotKnow(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	user, _ := createChatTestUser(t, st, "usr_asks", "asks", "user")
	for name, c := range map[string]*http.Cookie{
		"unknown": {Name: auth.SessionCookieName, Value: "tok_unknown"},
		"native":  {Name: auth.SessionCookieName, Value: auth.NativeTokenPrefix + "x"},
		"guest":   {Name: "ky_guest_session", Value: "x"},
	} {
		if got := cookieMe(t, srv, c); got != meUnknown {
			t.Errorf("%s: me = %s", name, got)
		}
	}
	// Nor to whoever sends an Authorization header beside the cookie, or once the end is a month ago.
	ended := newBrowserSession(t, st, "", user, "", time.Hour)
	if err := st.Sessions().DeleteUserSessions(context.Background(), user.ID); err != nil {
		t.Fatal(err)
	}
	if got := cookieMe(t, srv, ended); got != meEnded {
		t.Errorf("ended: me = %s", got)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(ended)
	req.Header.Set("Authorization", "Bearer "+ended.Value)
	rec := httptest.NewRecorder()
	if srv.ServeHTTP(rec, req); strings.TrimSpace(rec.Body.String()) != meUnknown {
		t.Errorf("by bearer token: me = %s", rec.Body)
	}
	st.(*store.SQLStore).SetClock(func() time.Time { return time.Now().Add(31 * 24 * time.Hour) })
	if got := cookieMe(t, srv, ended); got != meUnknown {
		t.Errorf("a month later: me = %s", got)
	}
	st.(*store.SQLStore).SetClock(nil)
	live := newBrowserSession(t, st, "", user, "", time.Hour)
	if got := cookieMe(t, srv, live); !strings.Contains(got, `"authenticated":true`) || strings.Contains(got, "reason") {
		t.Errorf("live session: me = %s", got)
	}
}

// The cookies outlive the session by weeks. On every route the server registers they open nothing
// then, an administrator's as little as a member's.
func TestAnEndedSessionsCookieOpensNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	admin, _ := createOrgUser(t, e.st, "usr_s6_admin", "s6admin", "admin", suspendOrg)
	cookies := map[string]*http.Cookie{}
	for name, u := range map[string]*store.User{"member": e.user, "admin": admin} {
		cookies[name+" ran out"] = newBrowserSession(t, e.st, e.idp.issuer, u, "", -time.Second)
		ended := newBrowserSession(t, e.st, e.idp.issuer, u, "", time.Hour)
		if err := e.st.Sessions().RevokeSessionToken(ctx, crypto.SHA256Hex([]byte(ended.Value))); err != nil {
			t.Fatal(err)
		}
		cookies[name+" ended"] = ended
	}
	wild := regexp.MustCompile(`\{[^}]*\}`)
	refused := 0
	for _, pattern := range api.RoutePatternsForTest(e.srv) {
		if noSessionRoutes[pattern] || pattern == "/api/auth/me" || pattern == "/api/auth/logout" {
			continue // me: the tests above. A sign-out of a session that is gone changes nothing.
		}
		method, path, ok := strings.Cut(pattern, " ")
		methods := []string{method}
		if !ok {
			path, methods = pattern, []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
		}
		path = wild.ReplaceAllString(path, "x")
		for name, c := range cookies {
			for _, m := range methods {
				call := func(cookies ...*http.Cookie) *httptest.ResponseRecorder {
					req := httptest.NewRequest(m, path, strings.NewReader("{}"))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Origin", e.cfg.Server.AppURL)
					req.Header.Set(auth.HeaderCSRF, "csrf")
					for _, c := range cookies {
						req.AddCookie(c)
					}
					rec := httptest.NewRecorder()
					e.srv.ServeHTTP(rec, req)
					return rec
				}
				rec := call(c, &http.Cookie{Name: auth.CSRFCookieName, Value: "csrf"})
				if rec.Code == http.StatusUnauthorized {
					refused++
				} else if without := call(); rec.Code != without.Code || rec.Body.String() != without.Body.String() {
					// A public route answers everybody alike.
					t.Errorf("%s: %s %s = %d %.200s, without a cookie %d %.200s", name, m, path, rec.Code, rec.Body, without.Code, without.Body)
				} else if pattern != "/api/settings" {
					t.Errorf("%s: %s %s = %d %.200s, want 401", name, m, path, rec.Code, rec.Body)
				}
			}
		}
	}
	if refused < 100 {
		t.Errorf("only %d requests were refused with 401", refused)
	}
}

// A store that cannot say how the session ended is unavailable, not a sign-out without a reason.
func TestMeIsUnavailableWhenTheReasonCannotBeRead(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	user, _ := createChatTestUser(t, st, "usr_asks", "asks", "user")
	c := newBrowserSession(t, st, "", user, "", -time.Second)
	srv := api.NewServer(cfg, noEndReason{st})
	t.Cleanup(srv.WaitDetached)
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(c)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var body struct{ Code string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusServiceUnavailable || body.Code != "unavailable" {
		t.Fatalf("me = %d %s, want 503 unavailable", rec.Code, rec.Body)
	}
}

// The way in from the suite's overview puts a new cookie over one that had ended before the page asks:
// the sign-in looks at the old one, and /api/auth/me tells every page load of that sign-in.
func TestMeTellsHowTheSessionBeforeEnded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t)
	loginAs(t, srv, st, "root", "admin")
	user, err := st.Users().GetUserByID(ctx, "usr_root")
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		SignIn     string `json:"sign_in"`
		PriorEnded bool   `json:"prior_ended"`
	}
	signIn := func(old *http.Cookie) (*http.Cookie, answer) {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"username": "root", "password": "SuperSecretPass123!"})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		if old != nil {
			req.AddCookie(old)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		c := sessionFrom(t, rec)
		said := decode[answer](t, rec)
		for range 2 {
			var me answer
			if err := json.Unmarshal([]byte(cookieMe(t, srv, c)), &me); err != nil || me != said || len(me.SignIn) != 32 {
				t.Fatalf("me = %+v %v, the sign-in said %+v", me, err, said)
			}
		}
		return c, said
	}
	end := func(c *http.Cookie, how func(context.Context, string) error) *http.Cookie {
		t.Helper()
		if err := how(ctx, crypto.SHA256Hex([]byte(c.Value))); err != nil {
			t.Fatal(err)
		}
		return c
	}
	first, a := signIn(nil)
	second, b := signIn(first)
	if a.SignIn != b.SignIn {
		t.Error("signing in again beside a live session made another sign-in of it")
	}
	if got := cookieMe(t, srv, first); got != `{"authenticated":false,"reason":"renewed"}` {
		t.Errorf("the session before: me = %s", got)
	}
	third, c := signIn(end(second, st.Sessions().RevokeSessionToken))
	if b.SignIn == c.SignIn {
		t.Error("two sign-ins have one name")
	}
	// It stays so for a session that takes this one's place, until the browser says it deleted its data.
	third, again := signIn(third)
	if !again.PriorEnded || again.SignIn != c.SignIn {
		t.Errorf("signed in again before the data went: %+v, before %+v", again, c)
	}
	if rec := adminDo(t, srv, third, http.MethodPost, "/api/auth/data-deleted", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("data-deleted = %d %s", rec.Code, rec.Body)
	}
	if got := cookieMe(t, srv, third); strings.Contains(got, "prior_ended") || signInOf(got) != c.SignIn {
		t.Errorf("after the data went: me = %s", got)
	}
	_, d := signIn(end(third, st.Sessions().ExpireSessionToken))
	_, e := signIn(newBrowserSession(t, st, "", user, "", -time.Second))
	_, f := signIn(&http.Cookie{Name: auth.SessionCookieName, Value: auth.NativeTokenPrefix + "x"})
	for name, got := range map[string]struct{ said, want bool }{
		"no session": {a.PriorEnded, false}, "a live one": {b.PriorEnded, false}, "an ended one": {c.PriorEnded, true},
		"one that ran out": {d.PriorEnded, false}, "one that ran out unseen": {e.PriorEnded, false}, "an app's": {f.PriorEnded, false},
	} {
		if got.said != got.want {
			t.Errorf("before: %s: prior_ended = %v, want %v", name, got.said, got.want)
		}
	}
}

// Somebody else's live session in the same browser is theirs: it is neither ended nor taken over.
func TestSigningInOverSomebodyElsesSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, _ := setupTestServer(t)
	loginAs(t, srv, st, "root", "admin")
	bob, _ := createChatTestUser(t, st, "usr_bob", "bob", "user")
	theirs := newBrowserSession(t, st, "", bob, "", time.Hour)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"root","password":"SuperSecretPass123!"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(theirs)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if got := cookieMe(t, srv, sessionFrom(t, rec)); !strings.Contains(got, "usr_root") || strings.Contains(got, "prior_ended") {
		t.Errorf("me = %s", got)
	}
	if _, err := st.Sessions().GetSession(ctx, crypto.SHA256Hex([]byte(theirs.Value))); err != nil {
		t.Errorf("their session: %v", err)
	}
}

func TestMeWithoutASessionIsLimited(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	user, _ := createChatTestUser(t, st, "usr_asks", "asks", "user")
	ask := func(c *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	gone := &http.Cookie{Name: auth.SessionCookieName, Value: "tok_unknown"}
	for i := range 600 {
		if rec := ask(gone); rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d", i, rec.Code)
		}
	}
	if rec := ask(gone); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("over the limit = %d %v", rec.Code, rec.Header())
	}
	if rec := ask(newBrowserSession(t, st, "", user, "", time.Hour)); rec.Code != http.StatusOK {
		t.Errorf("with a session = %d", rec.Code)
	}
}

type noEndReason struct{ store.Store }

func (s noEndReason) Sessions() store.SessionStore { return noEndReasonSessions{s.Store.Sessions()} }

type noEndReasonSessions struct{ store.SessionStore }

func (noEndReasonSessions) SessionEndReason(context.Context, string) (string, error) {
	return "", context.DeadlineExceeded
}
