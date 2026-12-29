package api

import (
	"context"
	"errors"
	"html/template"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const (
	// firstOrgReadWait is how long one sign-in waits for the read; the read goes on for the others.
	firstOrgReadWait = 5 * time.Second
	// firstOrgReads a minute, all servers together, whoever signs in. Above it a sign-in waits for
	// the next tenancy sync like anybody.
	// ponytail: one budget for all orgs; one per org if a single org ever uses it up.
	firstOrgReads = 12
	// The page tries again every orgSetUpRetry seconds and stops by itself after orgSetUpWait.
	orgSetUpWait   = 3 * time.Minute
	orgSetUpRetry  = 10
	orgSetUpCookie = "ky_org_setup"
)

var errFirstOrgReads = errors.New("too many early reads of the org list")

func neverListed(t *store.Tenant, err error) bool {
	return errors.Is(err, store.ErrNotFound) || err == nil && t.Unlisted
}

// signInTenant is GetTenant for a sign-in. KyIdentity signs in the first person of a new org
// seconds after it was made, often before the next tenancy sync: an org that KyIdentity's list has
// never named here is looked up in it at once. settingUp reports that the list could not be read:
// the org is still unknown, and such a sign-in may wait, never pass. An org the list just read does
// not name for this server is refused as ever.
func (s *Server) signInTenant(ctx context.Context, orgID string) (tenant *store.Tenant, settingUp bool, err error) {
	tenant, err = s.store.Chat().GetTenant(ctx, orgID)
	if !neverListed(tenant, err) {
		return tenant, false, err
	}
	wait, cancel := context.WithTimeout(ctx, firstOrgReadWait)
	defer cancel()
	readErr := s.firstOrgRead.do(wait, orgStatusReadTimeout, func(ctx context.Context) error {
		if !s.clientAttempts.allow("first-org-read", firstOrgReads, time.Minute) {
			return errFirstOrgReads
		}
		return s.SyncTenancy(ctx, false)
	})
	if readErr != nil {
		log.Printf("[SSO] org list not read for a first sign-in: %s", store.LogError(readErr))
	}
	tenant, err = s.store.Chat().GetTenant(ctx, orgID)
	return tenant, readErr != nil && neverListed(tenant, err), err
}

// maySignInLater reports whether nothing but the missing org stands in the person's way: somebody
// an ordinary sign-in refuses is refused at once, not after a wait. user and err are GetUserBySSO's.
func (s *Server) maySignInLater(user *store.User, err error, orgID string) bool {
	if errors.Is(err, store.ErrNotFound) {
		return s.config.SSO.AutoProvision
	}
	return err == nil && user.OrgID == orgID && user.Status == "active"
}

// writeOrgSettingUp answers an app: its sign-in can be tried again in a moment.
func (s *Server) writeOrgSettingUp(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(orgSetUpRetry))
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Your organization is still being set up. Try again in a moment.", "code": "org_setting_up"})
}

const ssoPageStyle = `<style>:root{color-scheme:light dark}body{margin:0;min-height:100vh;display:grid;place-items:center;font:1rem/1.5 system-ui,sans-serif}main{max-width:26rem;padding:1.5rem;text-align:center}h1{font-size:1.4rem}a{display:inline-block;padding:.5em .75em;border:1px solid currentColor;border-radius:.25em;color:inherit}</style>`

var orgSetUpPage = template.Must(template.New("org-set-up").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
{{- if .Late}}<title>Not ready yet</title>{{else}}<title>Setting up</title>{{end}}` + ssoPageStyle + `</head>
<body><main>
{{- if .Late}}<h1>Not ready yet</h1><p>Setting up your organization is taking longer than usual. Try again in a few minutes. If that doesn’t help, ask your organization’s administrator. If that is you, contact support.</p>
<a href="{{.ReturnTo}}">Try again</a>
{{- else}}<h1>Setting up your organization</h1><p role="status">This usually takes a few seconds. You don’t have to do anything: this page goes on by itself.</p>{{end}}
</main></body></html>`))

// writeOrgSetUpPage is the browser's wait: it goes back to the page the person wanted, which starts
// the whole sign-in again with every check. It keeps nothing of this one but when the wait began.
func (s *Server) writeOrgSetUpPage(w http.ResponseWriter, r *http.Request, returnTo string) {
	now := time.Now()
	began := now
	if c, err := r.Cookie(auth.CookieName(orgSetUpCookie, s.config.Security)); err == nil {
		if at, err := strconv.ParseInt(c.Value, 10, 64); err == nil && at <= now.Unix() {
			began = time.Unix(at, 0)
		}
	}
	late := now.Sub(began) >= orgSetUpWait
	if late {
		s.ssoCookie(w, orgSetUpCookie, "", -1) // the next try may wait again
	} else {
		w.Header().Set("Refresh", strconv.Itoa(orgSetUpRetry)+"; url="+returnTo)
		s.ssoCookie(w, orgSetUpCookie, strconv.FormatInt(began.Unix(), 10), int((orgSetUpWait+time.Minute)/time.Second))
	}
	writeSSOLoopCookie(w, "", -1) // the wait has its own end
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = orgSetUpPage.Execute(w, struct {
		Late     bool
		ReturnTo string
	}{late, returnTo})
}
