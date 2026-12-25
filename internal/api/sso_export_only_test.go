package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// exportSignIn signs sub in with an export-only token.
func (e *suspendEnv) exportSignIn(sub string) *httptest.ResponseRecorder {
	return e.idp.signIn(e.srv, map[string]any{"sub": sub, "preferred_username": "exporting", "org_id": suspendOrg, "export_only": true})
}

func (e *suspendEnv) answer(t *testing.T, method, path, tok string, body any) string {
	t.Helper()
	return requestAnswer(doBearerJSON(t, e.srv, method, path, tok, body, nil))
}

// closing is suspendOrg as KyIdentity lists it once its plan ended.
var closing = listedOrg{Status: "deletion_scheduled", Enabled: true, Revision: 11}

// While KyIdentity lets an org's members export, an existing, active member signs in to exactly
// that. Nobody else does, and no account is created. The permission ends with the listing.
func TestExportOnlySignIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	numbered, _, err := e.st.Chat().NextPoolReports(ctx, []string{suspendOrg})
	if err != nil || len(numbered) != 1 {
		t.Fatal(numbered, err)
	}
	if _, busy, err := e.st.Chat().SetPoolGrants(ctx, []store.PoolGrant{{TenantID: suspendOrg, Seq: numbered[0].Seq, CeilingBytes: 1 << 20, ExpiresAtMs: numbered[0].AtMs + 600_000, NumberedAtMs: numbered[0].AtMs}}); err != nil || len(busy) > 0 {
		t.Fatal(busy, err)
	}
	up := doMultipartUpload(t, e.srv, "/api/v1/rooms/"+e.roomID+"/attachments", e.tok, "file", "encrypted.bin", []byte("sealed bytes"))
	var file struct {
		Attachment struct {
			ID string `json:"id"`
		} `json:"attachment"`
	}
	if err := json.Unmarshal(up.Body.Bytes(), &file); err != nil || file.Attachment.ID == "" {
		t.Fatalf("upload = %d %s", up.Code, up.Body.String())
	}

	refused := func(when, sub string) {
		t.Helper()
		if w := e.exportSignIn(sub); w.Code != http.StatusForbidden || sessionCookie(w) != nil || !strings.Contains(w.Body.String(), "Organization is suspended or inactive") {
			t.Fatalf("%s: export-only sign-in = %d %s", when, w.Code, w.Body.String())
		}
	}
	refused("active org", e.user.SSOSubject)
	e.list(t, closing)

	refused("someone without an account", "nobody-here")
	if _, err := e.st.Users().GetUserBySSO(ctx, "kyidentity", "nobody-here"); err == nil {
		t.Fatal("an export-only sign-in created an account")
	}
	recs, _, err := e.st.Audit().ListAuditRecords(ctx, 0, 10, "sso.export_only_refused")
	if err != nil || len(recs) != 2 || recs[0].Resource != "tenant:"+suspendOrg || recs[0].UserID != "" || recs[0].Details != "" {
		t.Fatalf("audit: %v %+v", err, recs)
	}
	if w := e.idp.signIn(e.srv, map[string]any{"sub": e.user.SSOSubject, "preferred_username": e.user.Username, "org_id": suspendOrg}); sessionCookie(w) != nil {
		t.Fatal("an ordinary sign-in passed while only the export is open")
	}

	w := e.exportSignIn(e.user.SSOSubject)
	c := sessionCookie(w)
	if c == nil || c.MaxAge <= 0 || c.MaxAge > 3600+int(auth.EndedCookieTTL/time.Second) {
		t.Fatalf("export-only sign-in = %d %s, cookie %+v, want one for a session of at most an hour", w.Code, w.Body.String(), c)
	}
	tok := c.Value
	var me struct {
		Authenticated bool `json:"authenticated"`
		ExportOnly    bool `json:"export_only"`
	}
	if err := json.Unmarshal(doBearerJSON(t, e.srv, http.MethodGet, "/api/auth/me", tok, nil, nil).Body.Bytes(), &me); err != nil || !me.Authenticated || !me.ExportOnly {
		t.Fatalf("me = %+v %v", me, err)
	}
	reads := []string{"/api/v1/users", "/api/v1/rooms", "/api/v1/rooms/" + e.roomID, "/api/v1/rooms/" + e.roomID + "/messages?before=9&source=primary", "/api/v1/attachments/" + file.Attachment.ID, "/api/v1/keys/master"}
	for _, path := range reads {
		if got := e.answer(t, http.MethodGet, path, tok, nil); got != "200 " {
			t.Errorf("GET %s = %s, want 200", path, got)
		}
	}
	// No backup exists: the route's own answer, not a refusal.
	if got := e.answer(t, http.MethodGet, "/api/v1/keys/backup?version=1", tok, nil); strings.HasPrefix(got, "403") || strings.HasPrefix(got, "5") {
		t.Errorf("key backup = %s", got)
	}
	send := map[string]any{"body": "hello"}
	if got := e.answer(t, http.MethodPost, "/api/v1/rooms/"+e.roomID+"/messages", tok, send); got != "403 export_only" {
		t.Errorf("send = %s, want 403 export_only", got)
	}
	// The member's older, full session stays refused.
	if got := e.answer(t, http.MethodGet, "/api/v1/rooms", e.tok, nil); got != "403 org_not_active" {
		t.Errorf("full session = %s, want 403 org_not_active", got)
	}

	// The org is back: the export is over, and its user signs in as usual.
	e.list(t, listedOrg{Status: "active", Enabled: true, Revision: 12})
	for _, path := range reads {
		if got := e.answer(t, http.MethodGet, path, tok, nil); got != "401 session_expired" {
			t.Errorf("GET %s after the org is back = %s, want 401 session_expired", path, got)
		}
	}
	if got := e.answer(t, http.MethodPost, "/api/v1/rooms/"+e.roomID+"/messages", tok, send); got != "401 session_expired" {
		t.Errorf("send after the org is back = %s, want 401 session_expired", got)
	}
	if w := doBearerJSON(t, e.srv, http.MethodGet, "/api/auth/me", tok, nil, nil); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"authenticated":false}` {
		t.Errorf("me after the org is back = %d %s", w.Code, w.Body.String())
	}
	if w := e.idp.signIn(e.srv, map[string]any{"sub": e.user.SSOSubject, "preferred_username": e.user.Username, "org_id": suspendOrg}); sessionCookie(w) == nil {
		t.Errorf("ordinary sign-in after the org is back = %d %s", w.Code, w.Body.String())
	}

	// Suspended without the permission: running sessions stop with it.
	e.list(t, listedOrg{Status: "suspended", Enabled: true, Revision: 13})
	refused("suspended org", e.user.SSOSubject)
	if got := e.answer(t, http.MethodGet, "/api/v1/rooms", tok, nil); got != "403 org_not_active" {
		t.Errorf("read in a suspended org = %s, want 403 org_not_active", got)
	}

	again := closing
	again.Revision = 14
	e.list(t, again)
	if got := e.answer(t, http.MethodGet, "/api/v1/rooms", tok, nil); got != "200 " {
		t.Errorf("read once the export is open again = %s", got)
	}
	// The plan turned this app off: the export ends too.
	again.Enabled, again.Revision = false, 15
	e.list(t, again)
	refused("app turned off", e.user.SSOSubject)
	if got := e.answer(t, http.MethodGet, "/api/v1/rooms/"+e.roomID+"/messages", tok, nil); got != "403 org_not_active" {
		t.Errorf("read with the app turned off = %s, want 403 org_not_active", got)
	}
	again.Enabled, again.Revision = true, 16
	e.list(t, again)
	if got := e.answer(t, http.MethodPost, "/api/auth/logout", tok, map[string]any{}); got != "200 " {
		t.Errorf("sign-out = %s", got)
	}
	if got := e.answer(t, http.MethodGet, "/api/v1/rooms", tok, nil); got != "401 session_revoked" {
		t.Errorf("after the sign-out = %s, want 401 session_revoked", got)
	}

	// Only an active person: not one the app was turned off for, nor a disabled one.
	for _, status := range []string{store.UserPaused, "inactive"} {
		u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
		if err != nil {
			t.Fatal(err)
		}
		u.Status = status
		if err := e.st.Users().UpdateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		if w := e.exportSignIn(e.user.SSOSubject); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
			t.Errorf("%s person: export-only sign-in = %d %s", status, w.Code, w.Body.String())
		}
	}
}

// KyIdentity's `export` opens the export of a suspended org too, only from an app the org still has.
func TestExportOnlySignInWhenKyIdentitySaysExport(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	for i, tc := range []struct {
		org  listedOrg
		open bool
	}{
		{listedOrg{Status: "suspended", Enabled: true}, false},
		{listedOrg{Status: "suspended", Enabled: true, Export: true}, true},
		{listedOrg{Status: "suspended", Export: true}, false},
		{listedOrg{Status: "active", Export: true}, false}, // this app is off
		{listedOrg{Status: "deletion_scheduled", Enabled: true}, true},
		{listedOrg{Status: "deletion_scheduled", Enabled: true, Export: true}, true},
		{listedOrg{Status: "deletion_scheduled", Export: true}, false},
		{listedOrg{Status: "deleted", Enabled: true, Export: true}, false},
	} {
		tc.org.Revision = int64(11 + i)
		e.list(t, tc.org)
		c := sessionCookie(e.exportSignIn(e.user.SSOSubject))
		if (c != nil) != tc.open {
			t.Errorf("%+v: signed in = %v, want %v", tc.org, c != nil, tc.open)
		}
		if c == nil {
			continue
		}
		if got := e.answer(t, http.MethodGet, "/api/v1/rooms", c.Value, nil); got != "200 " {
			t.Errorf("%+v: read = %s", tc.org, got)
		}
		if got := e.answer(t, http.MethodGet, "/api/v1/rooms", e.tok, nil); got != "403 org_not_active" {
			t.Errorf("%+v: full session = %s, want 403 org_not_active", tc.org, got)
		}
	}
}

// A logout caused by the org ends the export-only sessions it names, as expired, although the org is
// closed here already, and refuses such a sign-in under way. The other sessions stay.
func TestLogoutCausedByTheOrgEndsTheExport(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	app := e.appSession(t, "sid-app")
	e.list(t, closing)
	begin := func() (func(sid string, export bool) string, int64) {
		login := httptest.NewRecorder()
		e.srv.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/api/sso/kyidentity/login", nil))
		issued := time.Now().Unix()
		return func(sid string, export bool) string {
			claims := map[string]any{"sub": e.user.SSOSubject, "preferred_username": e.user.Username, "org_id": suspendOrg, "sid": sid, "iat": issued}
			if export {
				claims["export_only"] = true
			}
			if c := sessionCookie(e.idp.completeSignIn(e.srv, login, claims)); c != nil {
				return c.Value
			}
			return ""
		}, issued
	}
	signIn := func(sid string, export bool) string {
		t.Helper()
		complete, _ := begin()
		tok := complete(sid, export)
		if tok == "" {
			t.Fatalf("sign-in %s (export %t) is refused", sid, export)
		}
		return tok
	}
	logout := func(sub string, sid any, want int) {
		t.Helper()
		if w := e.idp.logout(e.srv, e.idp.logoutToken(t, map[string]any{"sub": sub, "org_id": suspendOrg, "sid": sid, "ky_reason": "org_not_active"}, nil)); w.Code != want {
			t.Fatalf("logout of %v = %d %s, want %d", sid, w.Code, w.Body.String(), want)
		}
	}
	expect := func(when, tok, want string) {
		t.Helper()
		if got := e.answer(t, http.MethodGet, "/api/v1/rooms", tok, nil); got != want {
			t.Errorf("%s: %s, want %s", when, got, want)
		}
	}

	first, second := signIn("sid-1", true), signIn("sid-2", true)
	underWay, _ := begin()
	logout("somebody-else", "sid-1", http.StatusOK)
	expect("another person's logout", first, "200 ")
	logout(e.user.SSOSubject, "sid-1", http.StatusOK)
	logout(e.user.SSOSubject, "sid-1", http.StatusOK) // delivered again
	expect("the named export", first, "401 session_expired")
	expect("the other export", second, "200 ")
	expect("the app", app, "403 org_not_active")
	if underWay("sid-1", true) != "" {
		t.Error("the export sign-in under way got a session")
	}
	third := signIn("sid-3", true)

	underWay, _ = begin()
	logout(e.user.SSOSubject, nil, http.StatusOK)
	expect("every export", second, "401 session_expired")
	expect("every export", third, "401 session_expired")
	if underWay("sid-4", true) != "" {
		t.Error("the export sign-in under way got a session after a logout of the person")
	}

	// The org is back. What was kept works, and nothing above refuses an ordinary sign-in.
	underWay, _ = begin()
	logout(e.user.SSOSubject, "sid-5", http.StatusOK)
	logout(e.user.SSOSubject, nil, http.StatusOK)
	e.list(t, listedOrg{Status: "active", Enabled: true, Revision: 12})
	expect("the app once the org is back", app, "200 ")
	if underWay("sid-5", false) == "" {
		t.Error("an ordinary sign-in is refused by the end of an export")
	}
}

// An export-only session gets the public settings and the version only, also an administrator's.
func TestExportOnlySessionGetsPublicSettings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	u, err := e.st.Users().GetUserByID(ctx, e.user.ID)
	if err != nil {
		t.Fatal(err)
	}
	u.Role = "admin"
	if err := e.st.Users().UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	settings := func(tok string) map[string]any {
		t.Helper()
		var out map[string]any
		w := doBearerJSON(t, e.srv, http.MethodGet, "/api/settings", tok, nil, nil)
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK || out["app_name"] == nil || out["keyring"] == nil {
			t.Fatalf("settings = %d %s", w.Code, w.Body.String())
		}
		return out
	}
	w := e.idp.signIn(e.srv, map[string]any{"sub": e.user.SSOSubject, "preferred_username": e.user.Username, "org_id": suspendOrg, "role": "admin"})
	if full := settings(sessionCookie(w).Value); full["extra_settings"] == nil {
		t.Fatalf("an administrator's full session: %v", full)
	}
	e.list(t, closing)
	tok := sessionCookie(e.idp.signIn(e.srv, map[string]any{"sub": e.user.SSOSubject, "preferred_username": e.user.Username, "org_id": suspendOrg, "role": "admin", "export_only": true})).Value
	if u, err = e.st.Users().GetUserByID(ctx, e.user.ID); err != nil || u.Role != "admin" {
		t.Fatalf("role %v %v", u, err)
	}
	out := settings(tok)
	if out["version"] == nil { // the export page names it in the export
		t.Errorf("settings without the version: %v", out)
	}
	for _, k := range []string{"extra_settings", "db_driver", "scim_enabled"} {
		if _, found := out[k]; found {
			t.Errorf("an export-only session read %s: %v", k, out[k])
		}
	}
}

// An org listed before this version stored the permission gets it at the next full read, which
// every start does, although its revision is unchanged.
func TestExportPermissionIsStoredForAnUnchangedOrg(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	if err := e.st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: suspendOrg, Revision: closing.Revision, Status: store.TenantStatusSuspended, Enabled: true, Valid: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Chat().CompleteTenantRevocation(ctx, suspendOrg, false); err != nil {
		t.Fatal(err)
	}
	o := closing
	o.ID = suspendOrg
	e.dir.list(o)
	if err := e.srv.SyncTenancy(ctx, true); err != nil {
		t.Fatal(err)
	}
	if w := e.exportSignIn(e.user.SSOSubject); sessionCookie(w) == nil {
		t.Fatalf("export-only sign-in = %d %s", w.Code, w.Body.String())
	}
}

// A server version from before export-only sessions looks every session up by the SHA-256 of its
// token and would treat one it finds as a full session. It must find none.
func TestExportOnlySessionIsUnknownToAnOlderVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newSuspendEnv(t)
	e.list(t, closing)
	export := sessionCookie(e.exportSignIn(e.user.SSOSubject)).Value
	for tok, want := range map[string]error{e.tok: nil, export: store.ErrNotFound} {
		if _, err := e.st.Sessions().GetSession(ctx, crypto.SHA256Hex([]byte(tok))); !errors.Is(err, want) {
			t.Errorf("the older lookup of %.4s = %v, want %v", tok, err, want)
		}
	}
	if got, err := e.st.Sessions().GetSession(ctx, auth.SessionTokenHash(export)); err != nil || !got.ExportOnly {
		t.Errorf("this version's lookup = %+v %v", got, err)
	}
}

// An export-only session ends an hour after the sign-in, however much it is used.
func TestExportOnlySessionLastsAnHour(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	e.list(t, closing)
	clk := newTestClock(time.Now())
	e.srv.SetClock(clk.Now)
	tok := sessionCookie(e.exportSignIn(e.user.SSOSubject)).Value
	for range 5 {
		clk.Advance(11 * time.Minute)
		if got := e.answer(t, http.MethodGet, "/api/v1/rooms", tok, nil); got != "200 " {
			t.Fatalf("within the hour = %s", got)
		}
	}
	clk.Advance(6 * time.Minute)
	if got := e.answer(t, http.MethodGet, "/api/v1/rooms", tok, nil); got != "401 session_expired" {
		t.Fatalf("after 61 minutes = %s, want 401 session_expired", got)
	}
}

// noSessionRoutes never act for the session of the request: they are public, or check a credential
// of their own (a signature, a guest token, a pairing secret, an authorization code).
var noSessionRoutes = map[string]bool{
	"GET /api/installer/network": true, "POST /api/installer/directory": true,
	"POST /api/auth/sign-in-route": true, "GET /api/sso/kyidentity/login": true, "POST /api/sso/kyidentity/login": true,
	"POST /api/sso/kyidentity/native/start": true, "POST /api/sso/kyidentity/native/exchange": true,
	"GET /auth/android/callback": true, "GET /.well-known/assetlinks.json": true,
	"/api/sso/kyidentity/callback": true, "/api/sso/kyidentity/sync": true, "POST /api/sso/kyidentity/logout": true,
	"/api/devices/pair/verify": true, "POST /api/devices/pair/poll": true, "GET /api/devices/pair/poll": true,
	"GET /livez": true, "GET /readyz": true, "POST /api/v1/webhooks/in/{id}": true,
	"GET /api/v1/rooms/{id}/calls/guest/{token}/ws": true, "POST /api/v1/rooms/{id}/calls/guest/{token}/join": true, "POST /api/v1/rooms/{id}/calls/guest/{token}/leave": true,
	"PUT /api/meetings/{id}": true, "DELETE /api/meetings/{id}": true, "POST /api/suite/chat": true, "POST /api/suite/presence/lookup": true,
	"POST /api/suite/presence/out-of-office": true, "POST /api/suite/presence/calendar": true, "POST /api/suite/presence/me": true,
	"GET /api/meet/{token}": true, "POST /api/meet/{token}/knock": true, "GET /api/meet/{token}/ws": true, "POST /api/meet/{token}/call/join": true,
	"POST /api/meet/{token}/call/leave": true, "GET /api/meet/{token}/messages": true, "POST /api/meet/{token}/messages": true,
	"/api/": true, "GET /app-icon.png": true, "/": true,
}

// sessionReads counts the lookups of a session by its token.
type sessionReads struct {
	store.Store
	n *atomic.Int64
}

func (s sessionReads) Sessions() store.SessionStore {
	return sessionReadsStore{s.Store.Sessions(), s.n}
}

type sessionReadsStore struct {
	store.SessionStore
	n *atomic.Int64
}

func (s sessionReadsStore) GetSession(ctx context.Context, tokenHash string) (*store.Session, error) {
	s.n.Add(1)
	return s.SessionStore.GetSession(ctx, tokenHash)
}

// Every route the server registers, live connections included, refuses an export-only session,
// unless it is one of auth.ExportRoutes or listed above as never acting for a session. A new route
// has to be refused or listed. Each is tried as a browser calls it (cookies), with a JSON body, as
// a WebSocket upgrade and as a multipart upload.
func TestExportOnlySessionReachesOnlyTheExportRoutes(t *testing.T) {
	t.Parallel()
	e := newSuspendEnv(t)
	e.list(t, closing)
	tok := sessionCookie(e.exportSignIn(e.user.SSOSubject)).Value
	var reads atomic.Int64
	counting := api.NewServer(e.cfg, sessionReads{e.st, &reads})
	t.Cleanup(counting.WaitDetached)
	call := func(srv *api.Server, method, path, shape string) string {
		body, header := "", map[string]string{}
		switch shape {
		case "json":
			body, header["Content-Type"] = "{}", "application/json"
		case "websocket":
			header = map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "AAAAAAAAAAAAAAAAAAAAAA=="}
		case "multipart":
			body = "--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f.bin\"\r\n\r\nx\r\n--b--\r\n"
			header["Content-Type"] = "multipart/form-data; boundary=b"
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		for k, v := range header {
			req.Header.Set(k, v)
		}
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf"})
		req.Header.Set(auth.HeaderCSRF, "csrf")
		req.Header.Set("Origin", e.cfg.Server.AppURL)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return requestAnswer(rec)
	}
	if call(counting, http.MethodGet, "/api/auth/me", "json"); reads.Load() == 0 {
		t.Fatal("the lookup of a session is not counted")
	}
	wild := regexp.MustCompile(`\{[^}]*\}`)
	seen := map[string]bool{}
	for _, pattern := range api.RoutePatternsForTest(e.srv) {
		seen[pattern] = true
		if noSessionRoutes[pattern] && auth.ExportRoutes[pattern] {
			t.Errorf("%s is listed twice", pattern)
		}
		method, path, ok := strings.Cut(pattern, " ")
		methods := []string{method}
		if !ok {
			path, methods = pattern, []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
		}
		path = wild.ReplaceAllString(path, "x")
		if auth.ExportRoutes[pattern] {
			if pattern == "/api/auth/logout" {
				continue // ends the session; TestExportOnlySignIn
			}
			if got := call(e.srv, methods[0], path, "json"); strings.HasPrefix(got, "403") {
				t.Errorf("%s = %s, want it allowed", pattern, got)
			}
			continue
		}
		for _, m := range methods {
			for _, shape := range []string{"json", "websocket", "multipart"} {
				if noSessionRoutes[pattern] {
					before := reads.Load()
					if got := call(counting, m, path, shape); reads.Load() != before {
						t.Errorf("%s %s (%s) = %s and looked the session up", m, path, shape, got)
					}
				} else if got := call(e.srv, m, path, shape); got != "403 export_only" {
					t.Errorf("%s %s (%s) = %s, want 403 export_only", m, path, shape, got)
				}
			}
		}
	}
	for _, list := range []map[string]bool{auth.ExportRoutes, noSessionRoutes} {
		for pattern := range list {
			if !seen[pattern] {
				t.Errorf("%s is listed but not registered", pattern)
			}
		}
	}
}

func TestExportOnlyClaimIsIgnoredInSingleMode(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.SSO.AutoProvision = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)
	w := idp.signIn(srv, map[string]any{"sub": "single-1", "preferred_username": "solo", "export_only": true})
	c := sessionCookie(w)
	if c == nil {
		t.Fatalf("single-mode sign-in = %d %s", w.Code, w.Body.String())
	}
	if got := requestAnswer(doBearerJSON(t, srv, http.MethodGet, "/api/v1/bootstrap", c.Value, nil, nil)); got != "200 " {
		t.Fatalf("single-mode bootstrap = %s", got)
	}
}
