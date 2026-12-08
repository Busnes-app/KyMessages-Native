package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

func TestBootstrapNeverExposesRawTenantUUID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, _, st, cfg := newReplicas(t)
	cfg.SSO.Enabled = true
	cfg.SSO.AutoProvision = true
	idp := newFakeIdP(t, cfg)
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.CloseChat)

	orgID := "90c158cc-4789-4227-a4cf-3f87eda5c879"
	// EnsureTenant must not store the UUID as DisplayName.
	ensured, err := st.Chat().EnsureTenant(ctx, orgID)
	if err != nil {
		t.Fatalf("ensure tenant: %v", err)
	}
	if ensured.DisplayName != "" {
		t.Fatalf("EnsureTenant stored DisplayName = %q, want empty", ensured.DisplayName)
	}
	admitOrg(t, st, orgID)

	// Simulate an existing staging row whose display_name was previously seeded to the raw UUID.
	if err := st.Chat().SetTenantDisplayName(ctx, orgID, orgID); err != nil {
		t.Fatalf("seed uuid display_name: %v", err)
	}

	r := idp.signIn(srv, map[string]any{
		"sub":                "sub-uuid-check",
		"preferred_username": "alice",
		"name":               "Alice Vance",
		"org_id":             orgID,
	})
	cookie := sessionCookie(r)
	if cookie == nil {
		t.Fatalf("sign-in failed: %d %s", r.Code, r.Body.String())
	}

	readBootstrapTenantName := func() string {
		t.Helper()
		resp := do(t, srv, http.MethodGet, "/api/v1/bootstrap", cookie)
		if resp.Code != http.StatusOK {
			t.Fatalf("bootstrap: got %d %s", resp.Code, resp.Body.String())
		}
		var body struct {
			Tenant struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
			} `json:"tenant"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode bootstrap: %v", err)
		}
		return body.Tenant.DisplayName
	}

	if got := readBootstrapTenantName(); got != "" {
		t.Fatalf("bootstrap leaked raw UUID as tenant display_name: %q", got)
	}

	// A UUID in org_name is ignored, while a human org_name on a verified ID token is stored and returned.
	r = idp.signIn(srv, map[string]any{
		"sub":                "sub-uuid-check",
		"preferred_username": "alice",
		"name":               "Alice Vance",
		"org_id":             orgID,
		"org_name":           "11111111-2222-3333-4444-555555555555",
	})
	if sessionCookie(r) == nil {
		t.Fatalf("second sign-in failed: %d", r.Code)
	}
	if got := readBootstrapTenantName(); got != "" {
		t.Fatalf("UUID org_name should not be stored, got %q", got)
	}

	r = idp.signIn(srv, map[string]any{
		"sub":                "sub-uuid-check",
		"preferred_username": "alice",
		"name":               "Alice Vance",
		"org_id":             orgID,
		"org_name":           "Acme Studio",
	})
	cookie = sessionCookie(r)
	if cookie == nil {
		t.Fatalf("human org_name sign-in failed: %d", r.Code)
	}
	if got := readBootstrapTenantName(); got != "Acme Studio" {
		t.Fatalf("bootstrap tenant display_name = %q, want %q", got, "Acme Studio")
	}
}

func TestSuiteAppsEndpoint(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/suite/apps" {
			http.NotFound(w, r)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || u != "kymessage" || p != "suite-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		calls.Add(1)
		sub := r.URL.Query().Get("sub")
		w.Header().Set("Content-Type", "application/json")
		switch sub {
		case "sub-alice":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apps": []map[string]string{
					{"id": "kynotes", "name": "Krotri Notes", "url": "https://notes.staging.krotri.app/"},
					{"id": "kymessage", "name": "Krotri Chat", "url": "https://chat.staging.krotri.app/"},
					{"id": "bad", "name": "Bad Scheme", "url": "javascript:alert(1)"},
					{"id": "badhost", "name": "Bad Scheme Host", "url": "javascript://evil.test/%0aalert(1)"},
				},
			})
		case "sub-bob":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apps": []map[string]string{
					{"id": "kymessage", "name": "Krotri Chat", "url": "https://chat.staging.krotri.app/"},
				},
			})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(upstream.Close)

	srv, st, cfg := setupTestServer(t)
	cfg.SSO.Enabled = true
	cfg.SSO.KyIdentityIssuer = upstream.URL
	cfg.SSO.KyIdentityClientID = "kymessage"
	cfg.SSO.KyIdentitySecret = "suite-secret"
	srv = api.NewServer(cfg, st)
	t.Cleanup(srv.CloseChat)

	// Unauthenticated is refused.
	if w := do(t, srv, http.MethodGet, "/api/v1/suite/apps", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anon /api/v1/suite/apps: got %d, want 401", w.Code)
	}

	// Local account gets empty list and never calls upstream.
	localCookie := loginAs(t, srv, st, "localuser", "user")
	w := do(t, srv, http.MethodGet, "/api/v1/suite/apps", localCookie)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("local /api/v1/suite/apps: code=%d cc=%q", w.Code, w.Header().Get("Cache-Control"))
	}
	var body struct {
		Apps []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Apps == nil || len(body.Apps) != 0 {
		t.Fatalf("local apps = %s, want empty array", w.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("local user hit upstream %d times", calls.Load())
	}

	makeSSOUser := func(username, sub string) *http.Cookie {
		t.Helper()
		ctx := context.Background()
		u := &store.User{
			ID:          "usr_" + username,
			Username:    username,
			Role:        "user",
			Status:      "active",
			SSOProvider: "kyidentity",
			SSOSubject:  sub,
		}
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatalf("create sso user: %v", err)
		}
		rawToken := crypto.RandomHex(32)
		now := time.Now().UTC()
		sess := &store.Session{
			TokenHash: crypto.SHA256Hex([]byte(rawToken)),
			UserID:    u.ID,
			IPAddress: "192.0.2.1",
			CreatedAt: now,
			ExpiresAt: now.Add(time.Hour),
		}
		if err := st.Sessions().CreateSession(ctx, sess, ""); err != nil {
			t.Fatalf("create session: %v", err)
		}
		return &http.Cookie{Name: auth.SessionCookieName, Value: rawToken, Path: "/", HttpOnly: true}
	}

	// SSO user gets filtered apps (no javascript: URL), cached across immediate repeats.
	aliceCookie := makeSSOUser("ssoalice", "sub-alice")
	w = do(t, srv, http.MethodGet, "/api/v1/suite/apps", aliceCookie)
	if w.Code != http.StatusOK {
		t.Fatalf("alice /api/v1/suite/apps: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode alice apps: %v", err)
	}
	if len(body.Apps) != 2 || body.Apps[0].ID != "kynotes" || body.Apps[1].ID != "kymessage" {
		t.Fatalf("alice apps = %+v, want [kynotes, kymessage]", body.Apps)
	}
	w = do(t, srv, http.MethodGet, "/api/v1/suite/apps", aliceCookie)
	if w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("expected cached response on second call, code=%d calls=%d", w.Code, calls.Load())
	}

	// Another SSO user gets their own list, never Alice's cached list.
	bobCookie := makeSSOUser("ssobob", "sub-bob")
	w = do(t, srv, http.MethodGet, "/api/v1/suite/apps", bobCookie)
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Apps) != 1 || body.Apps[0].ID != "kymessage" {
		t.Fatalf("bob apps = %s, want [kymessage]", w.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls across 2 users, got %d", calls.Load())
	}

	// Upstream failure degrades gracefully to empty list.
	errCookie := makeSSOUser("ssoerr", "sub-fail")
	w = do(t, srv, http.MethodGet, "/api/v1/suite/apps", errCookie)
	if w.Code != http.StatusOK {
		t.Fatalf("upstream failure: got %d, want 200", w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Apps) != 0 {
		t.Fatalf("upstream failure body = %s, want empty list", w.Body.String())
	}

	// Settings exposes version only to authenticated sessions.
	w = do(t, srv, http.MethodGet, "/api/settings", nil)
	var anonSettings map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &anonSettings); err != nil {
		t.Fatalf("decode anon settings: %v", err)
	}
	if _, found := anonSettings["version"]; found {
		t.Fatalf("anonymous /api/settings leaked version: %v", anonSettings)
	}
	w = do(t, srv, http.MethodGet, "/api/settings", aliceCookie)
	var authedSettings map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &authedSettings); err != nil {
		t.Fatalf("decode authed settings: %v", err)
	}
	if authedSettings["version"] != config.AppVersion {
		t.Fatalf("authenticated /api/settings version = %v, want %q", authedSettings["version"], config.AppVersion)
	}
}
