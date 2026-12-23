package api_test

import (
	"context"
	stdcrypto "crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/recoverykey"
	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coreos/go-oidc/v3/oidc"
)

// An IdP may silently reuse an old login, so an SSO session is only as fresh as the signed
// auth_time. Old or missing auth_time must not pass backup step-up; a fresh one must.
func TestSSOStepUpUsesSignedAuthTime(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	if err := st.Users().CreateUser(context.Background(), &store.User{
		ID: "usr_sso_admin", Username: "sso-admin", Role: "admin", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-admin",
	}); err != nil {
		t.Fatal(err)
	}
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)

	ssoLogin := func(authTime int64) *http.Cookie {
		claims := map[string]any{"sub": "sub-admin"}
		if authTime != 0 {
			claims["auth_time"] = authTime
		}
		w := idp.signIn(srv, claims)
		if c := sessionCookie(w); c != nil {
			return c
		}
		t.Fatalf("callback issued no session: %d %s", w.Code, w.Body.String())
		return nil
	}

	priv, _ := recoverykey.Generate()
	routes := []struct{ method, path string }{
		{"POST", "/api/backup/export-capsule"}, {"POST", "/api/backup/pair-remote"}, {"POST", "/api/backup/deposit"},
		{"DELETE", "/api/backup/pairing"}, {"POST", "/api/backup/pin-key"}, {"PUT", "/api/backup/schedule"},
		{"POST", "/api/admin/agents"},
	}
	for name, authTime := range map[string]int64{"old": time.Now().Add(-time.Hour).Unix(), "missing": 0} {
		session := ssoLogin(authTime)
		for _, rt := range routes {
			w := adminDo(t, srv, session, rt.method, rt.path, pinBody(priv.Public(), 2, 3))
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"reauth_url":"/api/sso/kyidentity/login?fresh=1"`) {
				t.Errorf("%s auth_time, %s %s: got %d %s", name, rt.method, rt.path, w.Code, w.Body.String())
			}
		}
	}
	fresh := ssoLogin(time.Now().Unix())
	if w := adminDo(t, srv, fresh, "PUT", "/api/backup/schedule", map[string]int64{"interval_sec": 0}); w.Code != http.StatusOK {
		t.Fatalf("fresh auth_time: schedule got %d %s", w.Code, w.Body.String())
	}
}

func sessionCookie(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == auth.SessionCookieName {
			return c
		}
	}
	return nil
}

// fakeIdP is a KyIdentity issuer for callback tests: discovery, JWKS and a token endpoint that
// returns the ID token signIn minted.
type fakeIdP struct {
	httpClient *http.Client
	issuer     string
	key        *rsa.PrivateKey
	mu         sync.Mutex
	tokens     map[string]string
	onToken    func()
	dir        http.Handler // when set, answers the other suite routes
	down       atomic.Value // path answered 500, "" for none
	kid        atomic.Value // the key's ID, "k" unless set
	noKeys     atomic.Bool  // answer with an empty key set
	onKeys     atomic.Value // func() run by a read of the keys, before it is answered
}

func (f *fakeIdP) keyID() string {
	if kid, _ := f.kid.Load().(string); kid != "" {
		return kid
	}
	return "k"
}

// newFakeIdP starts the issuer and points cfg's KyIdentity settings at it.
func newFakeIdP(t *testing.T, cfg *config.Config) *fakeIdP { return makeFakeIdP(t, cfg, false) }
func makeFakeIdP(t *testing.T, cfg *config.Config, tls bool) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{key: key, tokens: map[string]string{}}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down, _ := f.down.Load().(string); down == r.URL.Path {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": f.issuer, "authorization_endpoint": f.issuer + "/authorize", "token_endpoint": f.issuer + "/token", "jwks_uri": f.issuer + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/api/suite/email-domains":
			client, secret, ok := r.BasicAuth()
			if !ok || client != "client" || secret != "test-secret" || r.URL.RawQuery != "" {
				http.Error(w, "unexpected suite request", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"domains":["suite.test","xn--bcher-kva.test"]}`))
		case "/api/suite/apps": // every member may still open the app
			_, _ = w.Write([]byte(`{"apps":[{"id":"client","name":"Chat","url":"https://chat.example.test/"}]}`))
		case "/keys":
			kid := f.keyID()
			if hook, _ := f.onKeys.Load().(func()); hook != nil {
				hook()
			}
			if f.noKeys.Load() {
				_, _ = w.Write([]byte(`{"keys":[]}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": kid, "alg": "RS256", "use": "sig", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB"}}})
		case "/token":
			_ = r.ParseForm()
			f.mu.Lock()
			token := f.tokens[r.Form.Get("code")]
			hook := f.onToken
			f.mu.Unlock()
			if hook != nil {
				hook()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "unused", "token_type": "Bearer", "id_token": token})
		default:
			if f.dir != nil {
				f.dir.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		}
	})
	var idp *httptest.Server
	if tls {
		idp = httptest.NewTLSServer(handler)
		f.httpClient = idp.Client()
	} else {
		idp = httptest.NewServer(handler)
	}
	t.Cleanup(idp.Close)
	f.issuer = idp.URL
	cfg.SSO.KyIdentityIssuer = f.issuer
	cfg.SSO.KyIdentityClientID = "client"
	return f
}

// signIn runs login and callback against srv with an ID token carrying claims (iss, aud, exp,
// iat and nonce are filled in) and returns the callback's response.
func (f *fakeIdP) signIn(srv *api.Server, claims map[string]any) *httptest.ResponseRecorder {
	login := httptest.NewRecorder()
	loginRequest := httptest.NewRequest("GET", "/api/sso/kyidentity/login", nil)
	if f.httpClient != nil {
		loginRequest = loginRequest.WithContext(oidc.ClientContext(loginRequest.Context(), f.httpClient))
	}
	srv.ServeHTTP(login, loginRequest)
	return f.completeSignIn(srv, login, claims)
}

func (f *fakeIdP) completeSignIn(srv *api.Server, login *httptest.ResponseRecorder, claims map[string]any) *httptest.ResponseRecorder {
	authorize, _ := url.Parse(login.Header().Get("Location"))
	full := map[string]any{"sid": crypto.RandomHex(16), "iss": f.issuer, "aud": "client", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "nonce": authorize.Query().Get("nonce")}
	maps.Copy(full, claims)
	body, _ := json.Marshal(full)
	input := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k"}`)) + "." + base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(input))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, f.key, stdcrypto.SHA256, digest[:])
	code := crypto.RandomHex(16)
	f.mu.Lock()
	f.tokens[code] = input + "." + base64.RawURLEncoding.EncodeToString(sig)
	f.mu.Unlock()
	callback := httptest.NewRequest("GET", "/api/sso/kyidentity/callback?code="+code+"&state="+authorize.Query().Get("state"), nil)
	for _, c := range login.Result().Cookies() {
		callback.AddCookie(c)
	}
	w := httptest.NewRecorder()
	if f.httpClient != nil {
		callback = callback.WithContext(oidc.ClientContext(callback.Context(), f.httpClient))
	}
	srv.ServeHTTP(w, callback)
	return w
}

// A KyIdentity sign-in whose username a local account holds is refused with 409 and audited; it
// never signs in as, links to or alters the local account.
func TestSSOSignInRefusesUsernameHeldByLocalAccount(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, st, cfg := setupTestServer(t)
	local := &store.User{ID: "usr_local_admin", Username: "admin", PasswordHash: "hash", Role: "admin", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, local); err != nil {
		t.Fatal(err)
	}
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)

	w := idp.signIn(srv, map[string]any{"sub": "kid-root", "preferred_username": "admin"})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `\"admin\"`) || sessionCookie(w) != nil {
		t.Fatalf("clash: %d %s (session %v)", w.Code, w.Body.String(), sessionCookie(w))
	}
	if _, err := st.Users().GetUserBySSO(ctx, "kyidentity", "kid-root"); err == nil {
		t.Fatal("an SSO row was created")
	}
	got, err := st.Users().GetUserByID(ctx, local.ID)
	if err != nil || got.SSOProvider != "local" || got.SSOSubject != "" || got.PasswordHash != "hash" {
		t.Fatalf("local admin changed: %v %+v", err, got)
	}
	recs, _, err := st.Audit().ListAuditRecords(ctx, 0, 10, "sso.")
	if err != nil || len(recs) != 1 || recs[0].Action != "sso.login_conflict" || recs[0].Resource != "kid-root" || !strings.Contains(recs[0].Details, `"kid-root"`) {
		t.Fatalf("audit: %v %+v", err, recs)
	}
	if strings.Contains(recs[0].Resource, "admin") || strings.Contains(recs[0].Details, "admin") {
		t.Fatalf("sso.login_conflict audit leaked username: %+v", recs[0])
	}

	// Another username still provisions.
	if w := idp.signIn(srv, map[string]any{"sub": "kid-root", "preferred_username": "root"}); sessionCookie(w) == nil {
		t.Fatalf("non-clashing sign-in: %d %s", w.Code, w.Body.String())
	}
}
