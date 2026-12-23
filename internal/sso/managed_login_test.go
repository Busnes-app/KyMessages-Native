package sso

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky_server_base/internal/config"
	jose "github.com/go-jose/go-jose/v4"
)

func TestManagedLoginStartReusesDiscoveryButRequiresCredential(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			t.Errorf("unexpected issuer request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		issuer := "http://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
		})
	}))
	defer idp.Close()
	file := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(file, []byte("test-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	client := NewKyIdentityClient(config.SSOConfig{Installer: &applysetup.SSO{
		IssuerURL: idp.URL, ClientID: "managed-client", ClientSecretFile: file,
	}}, nil)
	start := func(state, nonce, verifier string) {
		t.Helper()
		location, err := client.BuildAuthURL(t.Context(), "https://chat.example/callback", state, verifier, nonce, false, "")
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(location)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		digest := sha256.Sum256([]byte(verifier))
		if q.Get("state") != state || q.Get("nonce") != nonce || q.Get("client_id") != "managed-client" ||
			q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(digest[:]) {
			t.Fatalf("wrong login binding: %s", location)
		}
	}
	start("state-a", "nonce-a", "verifier-a")
	start("state-b", "nonce-b", "verifier-b")
	if got := requests.Load(); got != 1 {
		t.Fatalf("fetched discovery %d times for two logins, want 1", got)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if location, err := client.BuildAuthURL(t.Context(), "https://chat.example/callback", "s", "v", "n", false, ""); err == nil || location != "" {
		t.Fatalf("started login without its credential: %q, %v", location, err)
	}
}

// Checking a logout needs no client secret, and keys that were read are used for five minutes.
func TestLogoutKeysAreReadWithoutTheSecretAndExpire(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer := "http://" + r.Host
		if r.URL.Path == "/keys" {
			n := base64.RawURLEncoding.EncodeToString(key.N.Bytes())
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{
				{"kty": "RSA", "kid": "k", "alg": "RS256", "n": n, "e": "AQAB"}, {"kty": "RSA", "kid": "any", "n": n, "e": "AQAB"}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize",
			"token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256", "PS256"},
		})
	}))
	defer idp.Close()
	client := NewKyIdentityClient(config.SSOConfig{Installer: &applysetup.SSO{
		IssuerURL: idp.URL, ClientID: "managed-client", ClientSecretFile: filepath.Join(t.TempDir(), "missing"),
	}}, nil)
	client.ReadLogoutKeys(t.Context(), time.Hour)
	for _, c := range []struct {
		alg, kid string
		want     error
	}{
		{"RS256", "k", nil},
		{"RS256", "any", nil},
		{"PS256", "any", nil},
		{"PS256", "k", ErrLogoutUnchecked},   // the key is for another algorithm
		{"RS512", "any", ErrLogoutUnchecked}, // KyIdentity did not name the algorithm
	} {
		if _, err := client.logoutVerifier(c.alg, c.kid, time.Now()); !errors.Is(err, c.want) {
			t.Errorf("%s with key %q just read = %v, want %v", c.alg, c.kid, err, c.want)
		}
	}
	client.logoutKeys.read = client.logoutKeys.read.Add(-maxJWKSCacheTTL)
	if _, err := client.logoutVerifier("RS256", "k", time.Now()); !errors.Is(err, ErrLogoutUnchecked) {
		t.Fatalf("a key read five minutes ago = %v, want ErrLogoutUnchecked", err)
	}
}

func TestUsableLogoutKeys(t *testing.T) {
	t.Parallel()
	keys := newRemoteJWKSKeySet("", nil, []string{"RS256"})
	for name, c := range map[string]struct {
		key  jose.JSONWebKey
		want bool
	}{
		"signing key":            {jose.JSONWebKey{KeyID: "k", Use: "sig", Algorithm: "RS256"}, true},
		"no use, no algorithm":   {jose.JSONWebKey{KeyID: "k"}, true},
		"no key ID":              {jose.JSONWebKey{Use: "sig", Algorithm: "RS256"}, false},
		"encryption key":         {jose.JSONWebKey{KeyID: "k", Use: "enc", Algorithm: "RS256"}, false},
		"unadvertised algorithm": {jose.JSONWebKey{KeyID: "k", Use: "sig", Algorithm: "ES256"}, false},
	} {
		keys.cachedKeys = []jose.JSONWebKey{c.key}
		if got := keys.usable(); got != c.want {
			t.Errorf("%s: usable = %v, want %v", name, got, c.want)
		}
	}
}
