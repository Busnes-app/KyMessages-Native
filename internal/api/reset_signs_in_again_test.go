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

// An MFA reset ends every session, and nothing more: an app that was offline hears session_expired
// and keeps its data, whatever comes twice or beside the reset. Once the person was signed out or lost
// their access, before or after it, the app hears session_revoked.
func TestMFAResetAsksForANewSignIn(t *testing.T) {
	t.Parallel()
	const reset, disabled, deleted = "user.mfa_reset", "disabled", "user.deleted"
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
		} {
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
