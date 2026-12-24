package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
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
