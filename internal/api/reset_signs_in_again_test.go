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
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/store"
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
	for envName, env := range map[string]func(*testing.T) *botsEnv{"webhook": hostedBotsEnv, "installer": installerBotsEnv} {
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
			// The installer's route never changes a role.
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
			if envName == "installer" && strings.HasPrefix(name, "webhook only") {
				continue
			}
			t.Run(envName+", "+name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				e := env(t)
				phone, other, revision := e.tok, "", 1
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
						if e.org != "" {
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
				if u, err := e.st.Users().GetUserByID(ctx, e.user.ID); err == nil && c.want == expired && u.Status != "active" {
					t.Errorf("the person is %s", u.Status)
				}
			})
		}
	}
}

// The same over SCIM.
func TestAnotherRoleOverSCIMAsksForANewSignIn(t *testing.T) {
	t.Parallel()
	const admin, member = `{"op":"replace","path":"roles","value":[{"value":"admin","primary":true}]}`, `{"op":"replace","path":"roles","value":[{"value":"user","primary":true}]}`
	const disable, enable = `{"op":"replace","path":"active","value":false}`, `{"op":"replace","path":"active","value":true}`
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
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := scimBotsEnv(t)
			for _, ops := range c.patches {
				req := httptest.NewRequest(http.MethodPatch, "/scim/v2/Users/"+e.user.ID, strings.NewReader(`{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[`+ops+`]}`))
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
