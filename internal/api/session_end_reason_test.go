package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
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
	const restored = "KyIdentity restored"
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
		"restored":                      {[]string{restored}, meExpired, "401 session_expired"},
		"restored, sent again":          {[]string{restored, restored}, meExpired, "401 session_expired"},
		"ran out, then restored":        {[]string{ranOut, cleaned, restored}, meExpired, "401 session_expired"},
		"not cleaned, then restored":    {[]string{ranOut, restored}, meExpired, "401 session_expired"},
		"org paused, then restored":     {[]string{orgPause, restored}, meExpired, "401 session_expired"},
		"restored, then sign in again":  {[]string{restored, signInAgain}, meEnded, "401 session_expired"},
		"restored, then another role":   {[]string{restored, role}, meEnded, "401 session_expired"},
		"restored, then signed out":     {[]string{restored, signedOut}, meEnded, "401 session_revoked"},
		"restored, then revoked":        {[]string{restored, revoked}, meEnded, "401 session_revoked"},
		"restored, another signed out":  {[]string{restored, otherSignedOut}, meExpired, "401 session_expired"},
		"sign in again, then restored":  {[]string{signInAgain, restored}, meEnded, "401 session_expired"},
		"another role, then restored":   {[]string{role, restored}, meEnded, "401 session_expired"},
		"signed out, then restored":     {[]string{signedOut, restored}, meEnded, "401 session_revoked"},
		"signed out in Chat, restored":  {[]string{chatSignOut, restored}, meEnded, "401 session_revoked"},
		"revoked, then restored":        {[]string{revoked, restored}, meEnded, "401 session_revoked"},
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
					e.cfg.Tenancy.StaffOrgID = suspendOrg
					if w := e.idp.signIn(e.srv, map[string]any{"sub": e.user.SSOSubject, "preferred_username": e.user.Username, "org_id": suspendOrg, "iat": time.Now().Unix() + 5, "roles": []string{"kymessage.admin"}}); sessionCookie(w) == nil {
						t.Fatalf("the sign-in with another role = %d %s", w.Code, w.Body)
					}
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
					case restored:
						claims["ky_reason"], claims["ky_restored"] = "sign_in_again", true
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

// Only ky_restored: true beside sign_in_again keeps the browser's data; anything else in its place is
// ignored and spoils nothing. It works for a logout that names the session and for one that names only
// the person, and the same logout without it, which can follow, still makes the browser delete.
func TestOnlyAKyIdentityRestoreKeepsTheBrowsersData(t *testing.T) {
	t.Parallel()
	type claims = map[string]any
	for name, c := range map[string]struct {
		claims claims
		want   string
		app    string
	}{
		"true":                       {claims{"ky_reason": "sign_in_again", "ky_restored": true}, meExpired, "401 session_expired"},
		"false":                      {claims{"ky_reason": "sign_in_again", "ky_restored": false}, meEnded, "401 session_expired"},
		"a string":                   {claims{"ky_reason": "sign_in_again", "ky_restored": "true"}, meEnded, "401 session_expired"},
		"a number":                   {claims{"ky_reason": "sign_in_again", "ky_restored": 1}, meEnded, "401 session_expired"},
		"null":                       {claims{"ky_reason": "sign_in_again", "ky_restored": json.RawMessage("null")}, meEnded, "401 session_expired"},
		"a list":                     {claims{"ky_reason": "sign_in_again", "ky_restored": []bool{true}}, meEnded, "401 session_expired"},
		"an object":                  {claims{"ky_reason": "sign_in_again", "ky_restored": claims{"value": true}}, meEnded, "401 session_expired"},
		"another spelling":           {claims{"ky_reason": "sign_in_again", "KY_RESTORED": true}, meEnded, "401 session_expired"},
		"true, without a reason":     {claims{"ky_restored": true}, meEnded, "401 session_revoked"},
		"true, with another reason":  {claims{"ky_reason": "something_new", "ky_restored": true}, meEnded, "401 session_revoked"},
		"true, caused by the org":    {claims{"ky_reason": "org_not_active", "ky_restored": true}, meExpired, "401 session_expired"},
		"true, in the logout event":  {claims{"ky_reason": "sign_in_again", "events": claims{"http://schemas.openid.net/event/backchannel-logout": claims{"ky_restored": true}}}, meEnded, "401 session_expired"},
		"true, reason in upper case": {claims{"ky_reason": "SIGN_IN_AGAIN", "ky_restored": true}, meEnded, "401 session_revoked"},
	} {
		for _, sid := range []any{"sid-web", nil} {
			t.Run(fmt.Sprintf("%s, sid %v", name, sid), func(t *testing.T) {
				t.Parallel()
				e := newSuspendEnv(t)
				web := newBrowserSession(t, e.st, e.idp.issuer, e.user, "sid-web", time.Hour)
				other := newBrowserSession(t, e.st, e.idp.issuer, e.user, "sid-other", time.Hour)
				phone := newBrowserSession(t, e.st, e.idp.issuer, e.user, "sid-web", time.Hour).Value // by bearer token
				logout := func(more claims) {
					t.Helper()
					all := claims{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": sid}
					maps.Copy(all, more)
					if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, all, nil)); rec.Code != http.StatusOK {
						t.Fatalf("logout = %d %s", rec.Code, rec.Body)
					}
				}
				expect := func(step, me, app string) {
					t.Helper()
					if got := cookieMe(t, e.srv, web); got != me {
						t.Errorf("%s: me = %s, want %s", step, got, me)
					}
					if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", phone, nil, nil))); got != app {
						t.Errorf("%s: by bearer token: %s, want %s", step, got, app)
					}
				}
				logout(c.claims)
				expect("the logout", c.want, c.app)
				if live := strings.Contains(cookieMe(t, e.srv, other), `"authenticated":true`); live != (sid != nil) {
					t.Errorf("the person's other session is live: %v", live)
				}
				logout(claims{"ky_reason": "sign_in_again"})
				expect("sent again without it", meEnded, c.app)
				logout(claims{"ky_reason": "sign_in_again", "ky_restored": true})
				expect("and with it once more", meEnded, c.app)
			})
		}
	}
}

// A restore ended a sign-in, and its logout comes again without ky_restored. The browser deletes then,
// unless the same person has completed a new sign-in in it since: what ends that one still deletes.
func TestALogoutAfterARestoreAndANewSignIn(t *testing.T) {
	t.Parallel()
	type claims = map[string]any
	type rig struct {
		*suspendEnv
		web *http.Cookie // of the sign-in that the restore ended
	}
	start := func(t *testing.T, e rig) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/sso/kyidentity/login", nil)
		req.AddCookie(e.web)
		rec := httptest.NewRecorder()
		e.srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("login = %d %s", rec.Code, rec.Body)
		}
		with := httptest.NewRecorder() // the browser sends its old cookie with the callback too
		with.Header().Set("Location", rec.Header().Get("Location"))
		for _, c := range append(rec.Result().Cookies(), e.web) {
			http.SetCookie(with, c)
		}
		with.WriteHeader(rec.Code)
		return with
	}
	signIn := func(t *testing.T, e rig, sub, name string) *http.Cookie {
		t.Helper()
		rec := e.idp.completeSignIn(e.srv, start(t, e), claims{"sub": sub, "preferred_username": name, "org_id": suspendOrg, "sid": "sid-new", "iat": time.Now().Unix() + 5})
		c := sessionCookie(rec)
		if c == nil {
			t.Fatalf("the sign-in = %d %s", rec.Code, rec.Body)
		}
		return c
	}
	again := func(t *testing.T, e rig) *http.Cookie { return signIn(t, e, e.user.SSOSubject, e.user.Username) }
	logout := func(t *testing.T, e rig, sid any, more claims) {
		t.Helper()
		all := claims{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": sid}
		maps.Copy(all, more)
		if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, all, nil)); rec.Code != http.StatusOK {
			t.Fatalf("logout = %d %s", rec.Code, rec.Body)
		}
	}
	late := func(t *testing.T, e rig) {
		t.Helper()
		for _, reason := range []string{"sign_in_again", "access_revoked"} {
			logout(t, e, "sid-web", claims{"ky_reason": reason})
		}
	}
	live := func(t *testing.T, e rig, c *http.Cookie, priorEnded bool) {
		t.Helper()
		if got := cookieMe(t, e.srv, c); !strings.Contains(got, `"authenticated":true`) || strings.Contains(got, `"prior_ended":true`) != priorEnded {
			t.Errorf("the new sign-in: me = %s, want prior_ended %v", got, priorEnded)
		}
	}
	ended := func(t *testing.T, e rig, c *http.Cookie) {
		t.Helper()
		if got := cookieMe(t, e.srv, c); got != meEnded {
			t.Errorf("me = %s, want %s", got, meEnded)
		}
	}
	everybodyEnds := map[string]func(*testing.T, rig){
		"a password change, each sign-in named": func(t *testing.T, e rig) {
			late(t, e)
			logout(t, e, "sid-new", claims{"ky_reason": "sign_in_again"})
		},
		"a password change, only the person named": func(t *testing.T, e rig) { logout(t, e, nil, claims{"ky_reason": "sign_in_again"}) },
		"the person's access is over":              func(t *testing.T, e rig) { logout(t, e, nil, claims{"ky_reason": "access_revoked"}) },
		"the directory ends the person": func(t *testing.T, e rig) {
			directoryUpdate(t, e.srv, directoryRoute, testMultiTenantHMAC, e.user.SSOSubject, e.user.Username, suspendOrg, "user", false, "", 1)
		},
		"an administrator here ends the sessions": func(t *testing.T, e rig) {
			if err := e.st.Sessions().DeleteUserSessions(context.Background(), e.user.ID); err != nil {
				t.Fatal(err)
			}
		},
	}
	tests := map[string]func(*testing.T, rig){
		"the same person signed in again": func(t *testing.T, e rig) {
			c := again(t, e)
			late(t, e)
			live(t, e, c, false)
		},
		"the logout came first": func(t *testing.T, e rig) {
			late(t, e)
			ended(t, e, e.web)
			live(t, e, again(t, e), true)
		},
		// The page deletes what another person left (web/browser/sso.spec.mjs).
		"another person signed in": func(t *testing.T, e rig) {
			c := signIn(t, e, "sub-bob", "bob")
			late(t, e)
			live(t, e, c, false)
			if got := cookieMe(t, e.srv, c); !strings.Contains(got, `"username":"bob"`) {
				t.Errorf("me = %s, want bob", got)
			}
			ended(t, e, e.web)
		},
		"a sign-in was only started": func(t *testing.T, e rig) {
			start(t, e)
			late(t, e)
			ended(t, e, e.web)
			live(t, e, again(t, e), true)
		},
		"a sign-in was refused": func(t *testing.T, e rig) {
			rec := start(t, e)
			for _, answer := range []string{"error=access_denied", "code=unknown"} {
				u, err := url.Parse(rec.Header().Get("Location"))
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodGet, "/api/sso/kyidentity/callback?"+answer+"&state="+url.QueryEscape(u.Query().Get("state")), nil)
				for _, c := range rec.Result().Cookies() {
					req.AddCookie(c)
				}
				back := httptest.NewRecorder()
				e.srv.ServeHTTP(back, req)
				if c := sessionCookie(back); c != nil {
					t.Fatalf("%s signed in: %d", answer, back.Code)
				}
			}
			late(t, e)
			ended(t, e, e.web)
		},
	}
	for name, end := range everybodyEnds {
		tests["signed in again, then "+name] = func(t *testing.T, e rig) {
			c := again(t, e)
			live(t, e, c, false)
			end(t, e)
			ended(t, e, c)
		}
	}
	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := rig{suspendEnv: newSuspendEnv(t)}
			e.web = newBrowserSession(t, e.st, e.idp.issuer, e.user, "sid-web", time.Hour)
			logout(t, e, "sid-web", claims{"ky_reason": "sign_in_again", "ky_restored": true})
			if got := cookieMe(t, e.srv, e.web); got != meExpired {
				t.Fatalf("after the restore: me = %s", got)
			}
			run(t, e)
		})
	}
}

// After a restore a browser's socket just closes, like an app's: on auth.revoked it would delete its
// data without asking how the session ended.
func TestARestoreClosesSocketsWithoutARevocation(t *testing.T) {
	t.Parallel()
	for _, sid := range []any{"sid-1", nil} {
		t.Run(fmt.Sprint("sid ", sid), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := newSuspendEnv(t)
			ts := httptest.NewServer(e.srv)
			defer ts.Close()
			web := newBrowserSession(t, e.st, e.idp.issuer, e.user, "sid-1", time.Hour)
			var sockets []*websocket.Conn
			for _, h := range []http.Header{
				{"Cookie": {web.String()}, "Origin": {e.cfg.Server.AppURL}},
				{"Authorization": {"Bearer " + e.appSession(t, "sid-1")}},
			} {
				ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: h})
				if err != nil {
					t.Fatal(err)
				}
				defer ws.CloseNow()
				sockets = append(sockets, ws)
			}
			claims := map[string]any{"sub": e.user.SSOSubject, "org_id": suspendOrg, "sid": sid, "ky_reason": "sign_in_again", "ky_restored": true}
			if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)); rec.Code != http.StatusOK {
				t.Fatalf("logout = %d %s", rec.Code, rec.Body)
			}
			for _, ws := range sockets {
				expectExpiredClose(t, ws)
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
