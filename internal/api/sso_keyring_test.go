package api_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const keyringOrg = "00000000-0000-4000-8000-0000000000f1"

func xwingPK(t *testing.T) string {
	t.Helper()
	k, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(k.Public().Bytes())
}

type keyringEnv struct {
	srv *api.Server
	st  store.Store
	idp *fakeIdP
	cfg *config.Config
}

func (e *keyringEnv) srvConfig() *config.Config { return e.cfg }

func newKeyringEnv(t *testing.T) *keyringEnv {
	t.Helper()
	_, st, cfg := setupTestServer(t)
	cfg.Tenancy = config.TenancyConfig{Mode: config.TenancyMulti}
	cfg.SSO.AutoProvision = true
	idp := newFakeIdP(t, cfg)
	admitOrg(t, st, keyringOrg)
	return &keyringEnv{srv: api.NewServer(cfg, st), st: st, idp: idp, cfg: cfg}
}

func (e *keyringEnv) post(path string, body any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	return w
}

// start POSTs a keyring flow start and returns a recorder shaped like a redirect to the
// authorize URL, so the fake IdP can finish it.
func (e *keyringEnv) start(t *testing.T, pk, returnTo string) *httptest.ResponseRecorder {
	t.Helper()
	w := e.post(testSSOStart, map[string]any{"keyring_pk": pk, "return_to": returnTo})
	if w.Code != http.StatusOK {
		t.Fatalf("keyring start: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		URL string `json:"authorization_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.URL == "" {
		t.Fatalf("keyring start body: %s", w.Body.String())
	}
	redirect := httptest.NewRecorder()
	redirect.Header().Set("Location", out.URL)
	for _, c := range w.Result().Cookies() {
		http.SetCookie(redirect, c)
	}
	return redirect
}

func (e *keyringEnv) claim(srv http.Handler, session *http.Cookie, csrf string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/sso/keyring-binding", nil)
	if session != nil {
		r.AddCookie(session)
		r.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: csrf})
		r.Header.Set(auth.HeaderCSRF, csrf)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}

func csrfCookie(w *httptest.ResponseRecorder) string {
	for _, c := range w.Result().Cookies() {
		if c.Name == auth.CSRFCookieName {
			return c.Value
		}
	}
	return ""
}

func keyringClaims(sub string, handoff bool) map[string]any {
	c := map[string]any{"sub": sub, "preferred_username": sub, "org_id": keyringOrg}
	if handoff {
		c["keyring_handoff"] = map[string]any{"org_id": keyringOrg, "keyring_version": "k", "key_version": 1, "delivered": false}
	}
	return c
}

func (e *keyringEnv) me(session *http.Cookie) map[string]any {
	r := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	r.AddCookie(session)
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func TestKeyringStartIsPostOnlyAndValidated(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	pk := xwingPK(t)

	// A GET start never accepts the key: it would reach an access log.
	for _, path := range []string{testSSOStart + "?web=1&keyring_pk=" + pk, testSSOStart + "?keyring_pk=" + pk} {
		w := webSignInRequest(e.srv, http.MethodGet, path)
		if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" || len(w.Result().Cookies()) != 0 {
			t.Fatalf("GET start with keyring_pk: %d %v", w.Code, w.Header())
		}
	}
	// A bad key or a return path that could leave the origin is refused, with no flow cookie.
	p256 := base64.RawURLEncoding.EncodeToString(make([]byte, 65))
	for name, body := range map[string]map[string]any{
		"no key":            {"return_to": "/"},
		"p256 key":          {"keyring_pk": p256, "return_to": "/"},
		"absolute":          {"keyring_pk": pk, "return_to": "https://evil.invalid/"},
		"protocol-relative": {"keyring_pk": pk, "return_to": "//evil.invalid/"},
		"backslash":         {"keyring_pk": pk, "return_to": `/\evil.invalid`},
		"fragment":          {"keyring_pk": pk, "return_to": "/#kh=x"},
		"empty":             {"keyring_pk": pk, "return_to": ""},
	} {
		w := e.post(testSSOStart, body)
		if w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s: %d %v", name, w.Code, w.Result().Cookies())
		}
	}

	w := e.post(testSSOStart, map[string]any{"keyring_pk": pk, "return_to": "/console?view=chat"})
	var out struct {
		URL string `json:"authorization_url"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	u, err := url.Parse(out.URL)
	if err != nil || u.Query()["keyring_pk"][0] != pk || len(u.Query()["keyring_pk"]) != 1 || !strings.HasPrefix(out.URL, e.idp.issuer+"/authorize?") {
		t.Fatalf("authorize URL lacks exactly one keyring_pk: %s", out.URL)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("start response is cacheable")
	}
	// The flow cookies outlive the ten-minute handoff, and none reaches 4 KB.
	byName := map[string]*http.Cookie{}
	for _, c := range w.Result().Cookies() {
		byName[strings.TrimPrefix(c.Name, "__Host-")] = c
		if len(c.Name)+len(c.Value) >= 4096 {
			t.Errorf("cookie %s is %d bytes", c.Name, len(c.Name)+len(c.Value))
		}
	}
	state := u.Query().Get("state")
	for _, name := range []string{"ky_kpk_", "ky_pkce_", "ky_nonce_", "ky_return_"} {
		c := byName[name+state]
		if c == nil || c.MaxAge != 600 || !c.HttpOnly {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

func TestKeyringBindingRoundTrip(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	pk := xwingPK(t)
	login := e.start(t, pk, "/console?view=chat")
	w := e.idp.completeSignIn(e.srv, login, keyringClaims("kr-member", true))
	session := sessionCookie(w)
	// The redirect carries no fragment, so the browser keeps #kh=.
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/console?view=chat" || session == nil {
		t.Fatalf("callback: %d %s", w.Code, w.Header().Get("Location"))
	}
	csrf := csrfCookie(w)
	if m := e.me(session); m["keyring"] != "expected" {
		t.Fatalf("me = %v", m)
	}
	if rec := e.claim(e.srv, nil, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("claim without a session: %d", rec.Code)
	}
	rec := e.claim(e.srv, session, csrf)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("claim: %d %v", rec.Code, rec.Header())
	}
	var b keyringhandoff.Binding
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	authorize, _ := url.Parse(login.Header().Get("Location"))
	if !b.HandoffExpected || b.Issuer != e.idp.issuer || b.OrgID != keyringOrg || b.UserID != "kr-member" || b.ClientID != "client" ||
		b.RedirectURI != e.cfg.Server.AppURL+"/api/sso/kyidentity/callback" || b.KeyringPK != pk ||
		b.Nonce != authorize.Query().Get("nonce") || len(b.Code) != 32 {
		t.Fatalf("binding does not carry the server-verified coordinates: issuer=%q org=%q user=%q client=%q redirect=%q nonceOK=%v codeLen=%d", b.Issuer, b.OrgID, b.UserID, b.ClientID, b.RedirectURI, b.Nonce == authorize.Query().Get("nonce"), len(b.Code))
	}
	// Single use: a replay finds nothing, on this replica or another.
	if rec := e.claim(e.srv, session, csrf); rec.Code != http.StatusNotFound {
		t.Fatalf("replayed claim: %d", rec.Code)
	}
	if rec := e.claim(api.NewServer(e.srvConfig(), e.st), session, csrf); rec.Code != http.StatusNotFound {
		t.Fatalf("replayed claim on a replica: %d", rec.Code)
	}
}

func TestKeyringBindingExpires(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	login := e.start(t, xwingPK(t), "/")
	w := e.idp.completeSignIn(e.srv, login, keyringClaims("kr-expiry", true))
	session, csrf := sessionCookie(w), csrfCookie(w)
	tokenHash := crypto.SHA256Hex([]byte(session.Value))
	// Past 60 seconds the binding is gone.
	if err := e.st.Sessions().SetKeyringBinding(t.Context(), tokenHash, 1, `{"issuer":"x"}`, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if rec := e.claim(e.srv, session, csrf); rec.Code != http.StatusNotFound {
		t.Fatalf("expired claim: %d", rec.Code)
	}
}

func TestKeyringDeclinedAndOrgMismatch(t *testing.T) {
	t.Parallel()
	e := newKeyringEnv(t)
	// No keyring_handoff claim (an administrator or staff session): the app is told not to expect a key.
	login := e.start(t, xwingPK(t), "/")
	w := e.idp.completeSignIn(e.srv, login, keyringClaims("kr-staff", false))
	session, csrf := sessionCookie(w), csrfCookie(w)
	if m := e.me(session); m["keyring"] != "declined" {
		t.Fatalf("me = %v", m)
	}
	rec := e.claim(e.srv, session, csrf)
	var b keyringhandoff.Binding
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &b) != nil || b.HandoffExpected {
		t.Fatalf("declined claim: %d %s", rec.Code, rec.Body.String())
	}

	// A handoff claim for another org than the token's org_id is refused: no session.
	login = e.start(t, xwingPK(t), "/")
	claims := keyringClaims("kr-forged", true)
	claims["keyring_handoff"].(map[string]any)["org_id"] = "00000000-0000-4000-8000-0000000000f2"
	if w := e.idp.completeSignIn(e.srv, login, claims); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
		t.Fatalf("mismatched keyring org: %d", w.Code)
	}

	// A sign-in without keyring_pk has no binding and no keyring state.
	w = e.idp.signIn(e.srv, keyringClaims("kr-plain", true))
	if s := sessionCookie(w); s == nil || e.me(s)["keyring"] != nil || e.claim(e.srv, s, csrfCookie(w)).Code != http.StatusNotFound {
		t.Fatalf("plain sign-in: %d", w.Code)
	}
}

func TestKeyringIsHostedOnly(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	newFakeIdP(t, cfg)
	srv = api.NewServer(cfg, st)
	e := &keyringEnv{srv: srv, st: st}
	if w := e.post(testSSOStart, map[string]any{"keyring_pk": xwingPK(t), "return_to": "/"}); w.Code == http.StatusOK {
		t.Fatalf("single-tenant start accepted keyring_pk: %s", w.Body.String())
	}
	if rec := e.claim(srv, &http.Cookie{Name: auth.SessionCookieName, Value: "x"}, "c"); rec.Code != http.StatusNotFound {
		t.Fatalf("single-tenant binding route: %d", rec.Code)
	}
	// Even a session row that somehow carries keyring state never shows it in a single-tenant /me.
	user := &store.User{ID: "usr_single", Username: "single", Role: "user", Status: "active", PasswordHash: cachedTestPasswordHash(t, "SuperSecretPass123!")}
	if err := st.Users().CreateUser(t.Context(), user); err != nil {
		t.Fatal(err)
	}
	const token = "tok_single_keyring"
	hash := crypto.SHA256Hex([]byte(token))
	if err := st.Sessions().CreateSession(t.Context(), &store.Session{UserID: user.ID, TokenHash: hash, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, user.PasswordHash); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().SetKeyringBinding(t.Context(), hash, 1, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if m := e.me(&http.Cookie{Name: auth.SessionCookieName, Value: token}); m["authenticated"] != true || m["keyring"] != nil {
		t.Fatalf("single-tenant me = %v", m)
	}
}
