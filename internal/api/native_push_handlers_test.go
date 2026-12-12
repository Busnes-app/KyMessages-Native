package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const testFCMToken = "dGVzdC1mY20:APA91bHk_test-registration-token"

func fcmBody() map[string]any {
	return map[string]any{"transport": "fcm", "token": testFCMToken, "capabilities": []string{"ring.v1"}}
}

// nativeTargetOf returns the stored target of the raw bearer token, or nil.
func nativeTargetOf(t *testing.T, st store.Store, rawToken string) *store.NativePushTarget {
	t.Helper()
	got, err := st.Chat().GetNativePushTarget(context.Background(), crypto.SHA256Hex([]byte(rawToken)))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestNativePushRegisterAndDelete(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, false)
	_, tok := createChatTestUser(t, st, "usr_np_alice", "npalice", "user")
	_, other := createChatTestUser(t, st, "usr_np_bob", "npbob", "user")

	rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/push/native", tok, fcmBody(), nil)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("PUT fcm: %d %q %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	got := nativeTargetOf(t, st, tok)
	if got == nil || got.Transport != "fcm" || got.Token != testFCMToken || got.UserID != "usr_np_alice" ||
		got.TenantID != store.DefaultTenantID || got.Capabilities != "ring.v1" {
		t.Fatalf("stored %+v", got)
	}

	p256dh, authKey := newTestPushKeys(t)
	endpoint := "https://ntfy.example.com/up/topic-1"
	rec = doBearerJSON(t, srv, http.MethodPut, "/api/v1/push/native", other, map[string]any{
		"transport": "unifiedpush", "token": endpoint, "p256dh": p256dh, "auth": authKey,
		"capabilities": []string{"ring.v1", "future.v9"},
	}, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("PUT unifiedpush: %d %s", rec.Code, rec.Body.String())
	}
	if got := nativeTargetOf(t, st, other); got == nil || got.Token != endpoint || got.P256DH != p256dh || got.Auth != authKey {
		t.Fatalf("stored %+v", got)
	}

	// DELETE removes only this session's target.
	if rec := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/push/native", tok, nil, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE: %d %s", rec.Code, rec.Body.String())
	}
	if nativeTargetOf(t, st, tok) != nil || nativeTargetOf(t, st, other) == nil {
		t.Fatal("DELETE removed the wrong targets")
	}
}

func TestNativePushRefusals(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, false)
	_, tok := createChatTestUser(t, st, "usr_np_ref", "npref", "user")
	_, botTok := createChatTestUser(t, st, "usr_np_bot", "npbot", "bot")
	p256dh, authKey := newTestPushKeys(t)
	up := func(endpoint, key, secret string) map[string]any {
		return map[string]any{"transport": "unifiedpush", "token": endpoint, "p256dh": key, "auth": secret, "capabilities": []string{"ring.v1"}}
	}
	cases := []struct {
		name  string
		token string
		body  map[string]any
		want  int
	}{
		{"no session", "", fcmBody(), http.StatusUnauthorized},
		{"bot", botTok, fcmBody(), http.StatusForbidden},
		{"no ring.v1", tok, map[string]any{"transport": "fcm", "token": testFCMToken, "capabilities": []string{"chat.v1"}}, http.StatusBadRequest},
		{"no capabilities", tok, map[string]any{"transport": "fcm", "token": testFCMToken}, http.StatusBadRequest},
		{"unknown transport", tok, map[string]any{"transport": "apns", "token": testFCMToken, "capabilities": []string{"ring.v1"}}, http.StatusBadRequest},
		{"fcm token alphabet", tok, map[string]any{"transport": "fcm", "token": "https://evil/x", "capabilities": []string{"ring.v1"}}, http.StatusBadRequest},
		{"fcm with keys", tok, map[string]any{"transport": "fcm", "token": testFCMToken, "auth": authKey, "capabilities": []string{"ring.v1"}}, http.StatusBadRequest},
		{"unifiedpush without keys", tok, up("https://ntfy.example.com/up/x", "", ""), http.StatusBadRequest},
		{"unifiedpush bad key", tok, up("https://ntfy.example.com/up/x", "not-a-key", authKey), http.StatusBadRequest},
		{"unifiedpush private", tok, up("https://10.0.0.1/up/x", p256dh, authKey), http.StatusBadRequest},
		{"unifiedpush loopback", tok, up("https://localhost/up/x", p256dh, authKey), http.StatusBadRequest},
		{"unifiedpush http", tok, up("http://ntfy.example.com/up/x", p256dh, authKey), http.StatusBadRequest},
	}
	for _, c := range cases {
		if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/push/native", c.token, c.body, nil); rec.Code != c.want {
			t.Errorf("%s: got %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body.String())
		}
	}
	if nativeTargetOf(t, st, tok) != nil || nativeTargetOf(t, st, botTok) != nil {
		t.Fatal("a refused registration stored a target")
	}

	// A browser cookie session (with a valid CSRF pair) is not a native device.
	req := httptest.NewRequest(http.MethodPut, "/api/v1/push/native", strings.NewReader(`{"transport":"fcm","token":"`+testFCMToken+`","capabilities":["ring.v1"]}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
	req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf-pair"})
	req.Header.Set(auth.HeaderCSRF, "csrf-pair")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || nativeTargetOf(t, st, tok) != nil {
		t.Fatalf("cookie session: %d %s", rec.Code, rec.Body.String())
	}
	// An empty Bearer header makes the middleware fall back to the cookie: still not native.
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		req = httptest.NewRequest(method, "/api/v1/push/native", strings.NewReader(`{"transport":"fcm","token":"`+testFCMToken+`","capabilities":["ring.v1"]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer ")
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: "csrf-pair"})
		req.Header.Set(auth.HeaderCSRF, "csrf-pair")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || nativeTargetOf(t, st, tok) != nil {
			t.Fatalf("%s with an empty Bearer and a cookie: %d %s", method, rec.Code, rec.Body.String())
		}
	}
}

func TestNativePushIsRateLimitedPerUser(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, false)
	_, tok := createChatTestUser(t, st, "usr_np_rl", "nprl", "user")
	limited := false
	for i := 0; i < 40 && !limited; i++ {
		limited = doBearerJSON(t, srv, http.MethodPut, "/api/v1/push/native", tok, fcmBody(), nil).Code == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("40 registrations in a minute were never limited")
	}
	if rec := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/push/native", tok, nil, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("DELETE shares the limit: got %d", rec.Code)
	}
}

// Whatever 401 the bearer middleware answers (revoked, expired or plain), the session's
// target is gone after that request, so it can never ring.
func TestNativePushTargetDeletedOnEvery401(t *testing.T) {
	t.Parallel()
	srv, st := newPushTestServer(t, false)
	ctx := context.Background()
	user, _ := createChatTestUser(t, st, "usr_np_401", "np401", "user")
	newSession := func(expires time.Time) string {
		raw := "tok_" + crypto.RandomHex(24)
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: crypto.SHA256Hex([]byte(raw)), UserID: "usr_np_401",
			CreatedAt: time.Now(), ExpiresAt: expires}, user.PasswordHash); err != nil {
			t.Fatal(err)
		}
		// Registered directly: the API would refuse an expired session.
		if _, err := st.Chat().UpsertNativePushTarget(ctx, &store.NativePushTarget{UserID: "usr_np_401",
			SessionHash: crypto.SHA256Hex([]byte(raw)), Transport: "fcm", Token: testFCMToken, Capabilities: "ring.v1"}, 10); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	cases := []struct {
		name string
		end  func(raw string)
		code string
	}{
		{"session_revoked", func(raw string) {
			if err := st.Sessions().RevokeSessionToken(ctx, crypto.SHA256Hex([]byte(raw))); err != nil {
				t.Fatal(err)
			}
		}, "session_revoked"},
		{"session_expired", func(string) {}, "session_expired"},
		{"plain 401", func(raw string) {
			if err := st.Sessions().DeleteSession(ctx, crypto.SHA256Hex([]byte(raw))); err != nil {
				t.Fatal(err)
			}
		}, ""},
	}
	for _, c := range cases {
		expires := time.Now().Add(time.Hour)
		if c.code == "session_expired" {
			expires = time.Now().Add(-time.Second)
		}
		raw := newSession(expires)
		if nativeTargetOf(t, st, raw) == nil {
			t.Fatalf("%s: setup stored no target", c.name)
		}
		c.end(raw)
		rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/bootstrap", raw, nil, nil)
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), c.code) {
			t.Fatalf("%s: got %d %s", c.name, rec.Code, rec.Body.String())
		}
		if nativeTargetOf(t, st, raw) != nil {
			t.Fatalf("%s: the target outlived the 401", c.name)
		}
		if rec := doBearerJSON(t, srv, http.MethodPut, "/api/v1/push/native", raw, fcmBody(), nil); rec.Code != http.StatusUnauthorized || nativeTargetOf(t, st, raw) != nil {
			t.Fatalf("%s: re-registration on a dead session: %d", c.name, rec.Code)
		}
	}

	// A deactivated account's session is revoked and its target goes with it.
	raw := newSession(time.Now().Add(time.Hour))
	u, err := st.Users().GetUserByID(ctx, "usr_np_401")
	if err != nil {
		t.Fatal(err)
	}
	u.Status = "disabled"
	if err := st.Users().UpdateProfile(ctx, u); err != nil {
		t.Fatal(err)
	}
	if rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/bootstrap", raw, nil, nil); rec.Code != http.StatusUnauthorized || nativeTargetOf(t, st, raw) != nil {
		t.Fatalf("deactivated: %d, target kept", rec.Code)
	}
}
