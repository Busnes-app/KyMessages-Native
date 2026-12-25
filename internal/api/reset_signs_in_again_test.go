package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/ky-primitives/totp"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// An MFA reset or another role ends every session, and nothing more: an app that was offline hears
// session_expired and keeps its data, whatever comes twice or beside it. Once the person was signed
// out or lost their access, before, with or after it, the app hears session_revoked.
func TestMFAResetOrAnotherRoleAsksForANewSignIn(t *testing.T) {
	t.Parallel()
	const reset, disabled, deleted = "user.mfa_reset", "disabled", "user.deleted"
	const role, roleAndDisabled = "another role", "another role and disabled"
	const signInAgain, signedOut, otherSignedOut, newSignIn = "sign in again", "signed out", "another session signed out", "new sign-in"
	const expired, revoked = "401 session_expired", "401 session_revoked"
	for envName, env := range map[string]func(*testing.T) *botsEnv{"webhook": webhookBotsEnv, "hosted webhook": hostedBotsEnv, "installer": installerBotsEnv} {
		for name, c := range map[string]struct {
			steps []string
			want  string
		}{
			"alone":                              {[]string{reset}, expired},
			"twice":                              {[]string{reset, reset}, expired},
			"a logout to sign in again before":   {[]string{signInAgain, reset}, expired},
			"a logout to sign in again after":    {[]string{reset, signInAgain}, expired},
			"another session signs out later":    {[]string{reset, newSignIn, otherSignedOut}, expired},
			"the same after a logout":            {[]string{signInAgain, newSignIn, otherSignedOut}, expired},
			"signed out before":                  {[]string{signedOut, reset}, revoked},
			"signed out after":                   {[]string{reset, signedOut}, revoked},
			"disabled before":                    {[]string{disabled, reset}, revoked},
			"disabled after":                     {[]string{reset, disabled}, revoked},
			"disabled after, with a new sign-in": {[]string{reset, newSignIn, disabled}, revoked},
			"deleted before":                     {[]string{deleted, reset}, revoked},
			"deleted after":                      {[]string{reset, deleted}, revoked},
			// The installer's route never changes a role, nor does the hosted webhook.
			"webhook only: another role":                             {[]string{role}, expired},
			"webhook only: another role after a reset":               {[]string{reset, role}, expired},
			"webhook only: another role, another session signs out":  {[]string{role, newSignIn, otherSignedOut}, expired},
			"webhook only: another role after a sign-out":            {[]string{signedOut, role}, revoked},
			"webhook only: signed out after another role":            {[]string{role, signedOut}, revoked},
			"webhook only: another role and disabled at once":        {[]string{roleAndDisabled}, revoked},
			"webhook only: disabled after another role":              {[]string{role, disabled}, revoked},
			"webhook only: active in another role after a disabling": {[]string{disabled, role}, revoked},
			"webhook only: another role and disabled, after a reset": {[]string{reset, roleAndDisabled}, revoked},
		} {
			if envName != "webhook" && strings.HasPrefix(name, "webhook only") {
				continue
			}
			t.Run(envName+", "+name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				e := env(t)
				phone, other, revision := e.tok, "", 1
				browser := newBrowserSession(t, e.st, "", e.user, "", time.Hour)
				send := func(kind string, active bool) {
					t.Helper()
					revision++
					org := ""
					if e.org != "" {
						org = fmt.Sprintf(`"org_id":%q,`, e.org)
					}
					body := fmt.Sprintf(`{"id":%q,"userName":%q,"active":%t,%s"roles":[],"meta":{"version":"W/\"%d\""}}`, e.user.SSOSubject, e.user.Username, active, org, revision)
					h, err := syncauth.Sign([]byte(e.secret), time.Now(), kind, uuid.NewString(), []byte(body))
					if err != nil {
						t.Fatal(err)
					}
					for range 2 { // every delivery may come twice
						req := httptest.NewRequest(http.MethodPost, e.route, strings.NewReader(body))
						h.Apply(req)
						rec := httptest.NewRecorder()
						e.srv.ServeHTTP(rec, req)
						if rec.Code/100 != 2 {
							t.Fatalf("%s = %d %s", kind, rec.Code, rec.Body)
						}
					}
				}
				logout := func(apply func(ctx context.Context, issuer, subject, orgID, sid, jti string, issuedAt int64) (string, []string, error), sid string) {
					t.Helper()
					if _, _, err := apply(ctx, "https://id.example", e.user.SSOSubject, e.org, sid, uuid.NewString(), time.Now().Unix()); err != nil {
						t.Fatal(err)
					}
				}
				for _, step := range c.steps {
					if step == role || step == roleAndDisabled {
						u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
						if err != nil {
							t.Fatal(err)
						}
						u.Role = "admin" // the delivery makes it "user"
						if err := e.st.Users().UpdateUser(ctx, u); err != nil {
							t.Fatal(err)
						}
						send("user.updated", step == role)
					}
					switch step {
					case reset:
						send(reset, true)
					case disabled:
						if e.route == directoryRoute {
							send("user.updated", false)
						} else {
							send("user.deactivated", false)
						}
					case deleted:
						send(deleted, false)
					case signInAgain:
						logout(e.st.Sessions().ApplySSOSignInAgain, "")
					case signedOut:
						logout(e.st.Sessions().ApplySSOLogout, "")
					case newSignIn:
						u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
						if err != nil {
							t.Fatal(err)
						}
						other = newAppSession(t, e.st, &fakeIdP{}, u, "sid-other")
					case otherSignedOut:
						logout(e.st.Sessions().ApplySSOLogout, "sid-other")
					}
				}
				for tok, want := range map[string]string{phone: c.want, other: revoked} {
					if tok == "" {
						continue
					}
					if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil))); got != want {
						t.Errorf("phone %v: %s, want %s", tok == phone, got, want)
					}
				}
				// A browser deletes its data after any of these.
				if got := cookieMe(t, e.srv, browser); got != meEnded {
					t.Errorf("browser: me = %s", got)
				}
				if u, err := e.st.Users().GetUserByID(ctx, e.user.ID); err == nil && c.want == expired && u.Status != "active" {
					t.Errorf("the person is %s", u.Status)
				}
			})
		}
	}
}

// The same over SCIM, and a DELETE ends every session as revoked.
func TestAnotherRoleOverSCIMAsksForANewSignIn(t *testing.T) {
	t.Parallel()
	const admin, member = `{"op":"replace","path":"roles","value":[{"value":"admin","primary":true}]}`, `{"op":"replace","path":"roles","value":[{"value":"user","primary":true}]}`
	const disable, enable = `{"op":"replace","path":"active","value":false}`, `{"op":"replace","path":"active","value":true}`
	const deletion = ""
	for name, c := range map[string]struct {
		patches []string
		want    string
	}{
		"up":                    {[]string{admin}, "401 session_expired"},
		"up and down":           {[]string{admin, member}, "401 session_expired"},
		"disabled at once":      {[]string{admin + "," + disable}, "401 session_revoked"},
		"disabled later":        {[]string{admin, disable}, "401 session_revoked"},
		"after a disabling":     {[]string{disable, admin + "," + enable}, "401 session_revoked"},
		"disabled, not enabled": {[]string{disable, admin}, "401 session_revoked"},
		"deleted":               {[]string{deletion}, "401 session_revoked"},
		"deleted later":         {[]string{admin, deletion}, "401 session_revoked"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := scimBotsEnv(t)
			for _, ops := range c.patches {
				method, body := http.MethodPatch, `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[`+ops+`]}`
				if ops == deletion {
					method, body = http.MethodDelete, ""
				}
				req := httptest.NewRequest(method, "/scim/v2/Users/"+e.user.ID, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+e.secret)
				req.Header.Set("Content-Type", "application/scim+json")
				rec := httptest.NewRecorder()
				e.srv.ServeHTTP(rec, req)
				if rec.Code/100 != 2 {
					t.Fatalf("%s = %d %s", ops, rec.Code, rec.Body)
				}
			}
			if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", e.tok, nil, nil))); got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
		})
	}
}

// KyIdentity announces a changed or reset password like an MFA reset, and ends the bots' tokens
// beside it. The app only signs in again, in either order; "Revoke sessions" still signs it out.
func TestPasswordChangeAtKyIdentityAsksForANewSignIn(t *testing.T) {
	t.Parallel()
	for name, order := range map[string][]string{"sessions first": {"person", "bots"}, "bots first": {"bots", "person"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newSuspendEnv(t)
			ts := httptest.NewServer(e.srv)
			defer ts.Close()
			offline, online := e.appSession(t, "sid-offline"), e.appSession(t, "sid-online")
			ws := dialChat(t, ts, "", online)
			logout := func(claims map[string]any) {
				t.Helper()
				claims["sub"], claims["org_id"] = e.user.SSOSubject, suspendOrg
				if rec := e.idp.logout(e.srv, e.idp.logoutToken(t, claims, nil)); rec.Code != http.StatusOK {
					t.Fatalf("logout %v = %d %s", claims, rec.Code, rec.Body)
				}
			}
			expect := func(step, want string) {
				t.Helper()
				for _, tok := range []string{offline, online} {
					if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, e.srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil))); got != want {
						t.Errorf("%s: %s, want %s", step, got, want)
					}
				}
			}
			for _, what := range order {
				if what == "bots" {
					logout(map[string]any{"sid": agentsSID(time.Now())})
				} else {
					logout(map[string]any{"sid": nil, "ky_reason": "sign_in_again"})
				}
			}
			expectExpiredClose(t, ws)
			expect("password changed", "401 session_expired")
			if e.authenticated(t, e.botTok) {
				t.Error("the bot token survived")
			}
			logout(map[string]any{"sid": nil})
			expect("sessions revoked", "401 session_revoked")
		})
	}
}

// The same for a local account: `kymessages init-admin` and the replacement it asks for.
func TestLocalPasswordChangeAsksForANewSignIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, cfg := setupTestServer(t)
	startChatBus(t, srv)
	hash, err := password.Hash("TemporaryPassword123!")
	if err != nil {
		t.Fatal(err)
	}
	user := &store.User{ID: "usr_admin", Username: "admin", PasswordHash: hash, Role: "admin", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	app := newAppSession(t, st, &fakeIdP{}, user, "")
	ws := dialChat(t, ts, "", app)
	expect := func(step string) {
		t.Helper()
		if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", app, nil, nil))); got != "401 session_expired" {
			t.Errorf("%s: %s, want 401 session_expired", step, got)
		}
	}
	if err := st.Users().ResetAdminPassword(ctx, user.ID, hash); err != nil {
		t.Fatal(err)
	}
	expect("reset")
	if user, err = st.Users().GetUserByID(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	_, tok, err := auth.NewSessionManager(st, cfg.Security).IssueSession(ctx, httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/auth/login", nil), user)
	if err != nil {
		t.Fatal(err)
	}
	if rec := doBearerJSON(t, srv, http.MethodPost, "/api/auth/change-password", tok, map[string]any{"current_password": "TemporaryPassword123!", "new_password": "ReplacementPassword456!"}, nil); rec.Code != http.StatusOK {
		t.Fatalf("change = %d %s", rec.Code, rec.Body)
	}
	expectExpiredClose(t, ws)
	expect("replaced")
}

// Turning on two-factor sign-in ends the other sessions of the account at once, sockets included. A
// phone paired by its code only signs in again, whether it was online or not; the browser that turned
// it on, which now shows the recovery codes, stays signed in with its new session.
func TestTurningOnTwoFactorEndsTheOtherSessionsAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	srv, st, cfg := setupTestServer(t)
	startChatBus(t, srv)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	loginAs(t, srv, st, "root", "admin")
	signIn := func(held *http.Cookie) *http.Cookie {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"root","password":"SuperSecretPass123!"}`))
		req.Header.Set("Content-Type", "application/json")
		if held != nil {
			req.AddCookie(held)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return sessionFrom(t, w)
	}
	own, other := signIn(nil), signIn(nil)
	phone := func() string {
		t.Helper()
		offer := decode[struct {
			Secret string `json:"secret"`
		}](t, adminDo(t, srv, own, http.MethodPost, "/api/devices/pair/init", nil))
		paired := decode[struct {
			SessionToken string `json:"session_token"`
		}](t, postJSON(t, srv, "/api/devices/pair/verify", "192.0.2.6:1", map[string]string{"secret": offer.Secret, "device_name": "phone", "platform": "android"}))
		return paired.SessionToken
	}
	online, offline := phone(), phone()
	browser := func(c *http.Cookie) *websocket.Conn { return dialBrowser(t, ts, cfg.Server.AppURL, c) }
	// end reads until the server closes the socket.
	end := func(ws *websocket.Conn) (told bool, code websocket.StatusCode) {
		t.Helper()
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		for {
			_, raw, err := ws.Read(rctx)
			if err != nil {
				return told, websocket.CloseStatus(err)
			}
			told = told || strings.Contains(string(raw), chat.EventAuthRevoked)
		}
	}
	phoneWS, otherWS := dialChat(t, ts, "", online), browser(other)
	// This browser signs in again ("Confirm it's you"): it has one session all along, so its chat only
	// reconnects, now and when two-factor sign-in is turned on.
	firstWS := browser(own)
	own = signIn(own)
	if told, code := end(firstWS); told || code != websocket.StatusPolicyViolation {
		t.Errorf("signed in again: auth.revoked %v, close %v, want only the close", told, code)
	}
	ownWS := browser(own)

	secret := decode[struct {
		Secret string `json:"secret"`
	}](t, adminDo(t, srv, own, http.MethodPost, "/api/auth/totp/begin", nil)).Secret
	code, _ := totp.Code(secret, time.Now())
	before := cookieMe(t, srv, own)
	w := adminDo(t, srv, own, http.MethodPost, "/api/auth/totp/confirm", map[string]string{"code": code})
	renewed := sessionFrom(t, w)
	// It is the same sign-in to the browser; a tab that asks before the new cookie is there asks again.
	if got := cookieMe(t, srv, renewed); !strings.Contains(before, `"sign_in":"`) || signInOf(got) != signInOf(before) || strings.Contains(got, "prior_ended") {
		t.Errorf("me = %s, before %s", got, before)
	}
	if got := cookieMe(t, srv, own); got != `{"authenticated":false,"reason":"renewed"}` {
		t.Errorf("the cookie before: me = %s", got)
	}

	expectExpiredClose(t, phoneWS)
	// The other browser is told, or asks /api/auth/me and hears the same.
	if _, code := end(otherWS); code != websocket.StatusPolicyViolation {
		t.Errorf("another browser: close %v, want 1008", code)
	}
	if got := cookieMe(t, srv, other); got != `{"authenticated":false,"reason":"ended"}` {
		t.Errorf("another browser: me = %s", got)
	}
	if told, code := end(ownWS); told || code != websocket.StatusPolicyViolation {
		t.Errorf("this browser: auth.revoked %v, close %v, want only the close", told, code)
	}
	browser(renewed) // it reconnects

	phones := func(step, want string) {
		t.Helper()
		for name, tok := range map[string]string{"online": online, "offline": offline} {
			if got := strings.TrimSpace(requestAnswer(doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms", tok, nil, nil))); got != want {
				t.Errorf("%s, the phone that was %s: %s, want %s", step, name, got, want)
			}
		}
	}
	phones("turned on", "401 session_expired")
	if err := st.Sessions().DeleteUserSessions(ctx, "usr_root"); err != nil {
		t.Fatal(err)
	}
	phones("sessions revoked", "401 session_revoked")
}

func signInOf(me string) string {
	_, rest, _ := strings.Cut(me, `"sign_in":"`)
	id, _, _ := strings.Cut(rest, `"`)
	return id
}

// pausedMeanwhile lets a directory update pause the person after a request read their account and
// before it checks who owns it.
type pausedMeanwhile struct {
	store.Store
	pause func()
}

func (p pausedMeanwhile) InstallerUserAllowedWith(ctx context.Context, u *store.User, raw string, set bool) (bool, error) {
	p.pause()
	return p.Store.(interface {
		InstallerUserAllowedWith(context.Context, *store.User, string, bool) (bool, error)
	}).InstallerUserAllowedWith(ctx, u, raw, set)
}

// A pause keeps the session, also when it lands in the middle of a request.
func TestPauseDuringARequestKeepsTheSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := installerBotsEnv(t)
	st := pausedMeanwhile{e.st, func() {
		if _, _, err := e.st.ApplyInstallerDirectory(ctx, "https://identity.example.test", e.user.SSOSubject, "user.updated", "2", "digest", false, true, false, "", 0); err != nil {
			t.Error(err)
		}
	}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
	req.Header.Set("Authorization", "Bearer "+e.tok)
	if _, _, err := auth.NewSessionManager(st, config.SecurityConfig{}).AuthenticateRequest(req); err != nil {
		t.Errorf("the request: %v, want it served", err)
	}
	if u, err := e.st.Users().GetUserByID(ctx, e.user.ID); err != nil || u.Status != store.UserPaused {
		t.Fatalf("the person: %+v %v, want them paused", u, err)
	}
	if _, err := e.st.Sessions().GetSession(ctx, auth.SessionTokenHash(e.tok)); err != nil {
		t.Errorf("the session: %v, want it kept", err)
	}
}
