package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/google/uuid"

	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Audit F-2-05: pairing mints a fresh 7-day session from an existing one, so a member removed
// in KyIdentity could renew forever. pair/verify now asks KyIdentity first.
func TestPairVerifyRefusesAMemberKyIdentityRemoved(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	apps, down, asked := `{"apps":[{"id":"kymessages","name":"Chat","url":"https://chat.example.test/"}]}`, false, ""
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/api/suite/apps" {
			http.Error(w, `{"error":"no_peer"}`, http.StatusNotFound)
			return
		}
		if id, secret, ok := r.BasicAuth(); !ok || id != "kymessages" || secret != "client-secret" {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		if down {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		asked = r.URL.Query().Get("sub")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(apps))
	}))
	t.Cleanup(idp.Close)
	const hmac = "4f1c2a9e8b7d6c5e4f3a2b1c0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e"
	srv, st, _ := setupTestServer(t, func(cfg *config.Config) {
		cfg.SSO.KyIdentityHMACSecret = hmac
		cfg.SSO.Enabled = true
		cfg.SSO.KyIdentityIssuer = idp.URL
		cfg.SSO.KyIdentityClientID = "kymessages"
		cfg.SSO.KyIdentitySecret = "client-secret"
	})
	ctx := context.Background()
	if err := st.Users().CreateUser(ctx, &store.User{
		ID: "usr_pair_bob", Username: "pairbob", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "kid-bob",
	}); err != nil {
		t.Fatal(err)
	}
	pairing := func() string {
		t.Helper()
		secret := crypto.RandomHex(24)
		if err := st.Devices().CreatePairing(ctx, &store.DevicePairing{
			Secret: secret, UserID: "usr_pair_bob", Status: "pending",
			CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(90 * time.Second),
		}, ""); err != nil {
			t.Fatal(err)
		}
		return secret
	}
	verifyWith := func(secret string) (int, string) {
		t.Helper()
		w := postJSON(t, srv, "/api/devices/pair/verify", "192.0.2.30:1000", map[string]string{"secret": secret, "platform": "pwa"})
		return w.Code, w.Body.String()
	}
	verify := func() (int, string) { t.Helper(); return verifyWith(pairing()) }

	code, body := verify()
	mu.Lock()
	sub := asked
	mu.Unlock()
	if code != http.StatusOK || !strings.Contains(body, `"session_token":"`) || sub != "kid-bob" {
		t.Fatalf("member KyIdentity still allows: %d %s (asked for %q)", code, body, sub)
	}
	var paired struct {
		Token string `json:"session_token"`
	}
	_ = json.Unmarshal([]byte(body), &paired)
	signedIn := func() bool {
		req := httptest.NewRequest("GET", "/api/auth/me", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: paired.Token})
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return strings.Contains(w.Body.String(), `"authenticated":true`)
	}
	if !signedIn() {
		t.Fatal("the paired session is not signed in")
	}
	mu.Lock()
	apps = `{"apps":[]}` // removed, disabled or barred from the app
	mu.Unlock()
	if code, body := verify(); code != http.StatusForbidden || strings.Contains(body, "session_token") {
		t.Fatalf("member KyIdentity removed: %d %s, want 403 and no session", code, body)
	}
	mu.Lock()
	down = true
	mu.Unlock()
	retry := pairing()
	if code, body := verifyWith(retry); code != http.StatusServiceUnavailable || strings.Contains(body, "session_token") {
		t.Fatalf("KyIdentity unreachable: %d %s, want 503 and no session", code, body)
	}
	// The check runs before the pairing is consumed, so "try again" works with the same code.
	mu.Lock()
	down, apps = false, `{"apps":[{"id":"kymessages","name":"Chat","url":"https://chat.example.test/"}]}`
	mu.Unlock()
	if code, body := verifyWith(retry); code != http.StatusOK || !strings.Contains(body, `"session_token":"`) {
		t.Fatalf("retry after KyIdentity returned: %d %s, want 200 and a session", code, body)
	}
	// With the directory secret set (render.py's half), KyIdentity's signed deactivation ends the
	// sessions the member already holds.
	ev := []byte(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":"kid-bob","externalId":"kid-bob","userName":"pairbob","roles":[],"active":false,"meta":{"resourceType":"User","version":"W/\"2\""}}`)
	h, err := syncauth.Sign([]byte(hmac), time.Now(), "user.updated", uuid.NewString(), ev)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/sso/kyidentity/sync", bytes.NewReader(ev))
	req.Header.Set("Content-Type", "application/scim+json")
	h.Apply(req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK || signedIn() {
		t.Fatalf("deactivation: delivery %d, and the old session still signed in", w.Code)
	}
}
