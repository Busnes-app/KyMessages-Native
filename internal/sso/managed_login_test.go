package sso

import (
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

	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/ky_server_base/internal/config"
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

func TestLogoutWithAnUnreadableSecretFileIsUnchecked(t *testing.T) {
	t.Parallel()
	client := NewKyIdentityClient(config.SSOConfig{Installer: &applysetup.SSO{
		IssuerURL: "http://127.0.0.1", ClientID: "managed-client", ClientSecretFile: filepath.Join(t.TempDir(), "missing"),
	}}, nil)
	if _, err := client.VerifyLogout(t.Context(), "token"); !errors.Is(err, ErrLogoutUnchecked) {
		t.Fatalf("VerifyLogout = %v, want ErrLogoutUnchecked", err)
	}
}
