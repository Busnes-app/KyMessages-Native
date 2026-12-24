package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func TestChatSessionCheckDoesNotSlideIdleAndExpiresHostedBotAt90d(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbCfg := testdb.Config(t)
	st, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const staffOrg = "00000000-0000-4000-8000-000000000001"
	cfg := &config.Config{
		Tenancy: config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: staffOrg},
		Server:  config.ServerConfig{AppURL: "https://chat.example.com", AppName: "KyMessages"},
		Security: config.SecurityConfig{
			SessionSecret: "0123456789abcdef0123456789abcdef",
			CookieSecure:  true,
			SessionTTL:    config.SingleTenantSessionTTL,
		},
	}
	srv := NewServer(cfg, st)

	t0 := time.Now().UTC().Truncate(time.Second)
	now := t0
	srv.SetClock(func() time.Time { return now })

	if _, err := st.Chat().EnsureTenant(ctx, staffOrg); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: staffOrg, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true,
	}); err != nil {
		t.Fatal(err)
	}

	user := &store.User{
		ID: "usr_ws_1", Username: "wsuser", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-ws-1", OrgID: staffOrg,
	}
	bot := &store.User{
		ID: "bot_ws_1", Username: "agent-ws", Role: "bot", Status: "active",
		SSOProvider: "bot", OrgID: staffOrg,
	}
	for _, u := range []*store.User{user, bot} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Hosted web session: WS ping at +4h must NOT slide expires_at; at +8h WS check returns false.
	sessHash := crypto.SHA256Hex([]byte("ws-web-session-token"))
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash:     sessHash,
		UserID:        user.ID,
		CreatedAt:     t0,
		ExpiresAt:     t0.Add(8 * time.Hour),
		HardExpiresAt: t0.Add(24 * time.Hour),
		IdleTTL:       8 * time.Hour,
	}, ""); err != nil {
		t.Fatal(err)
	}

	now = t0.Add(4 * time.Hour)
	ok, err := srv.chatSessionCheck(ctx, user.ID, sessHash)
	if err != nil || !ok {
		t.Fatalf("chatSessionCheck +4h: ok=%v err=%v", ok, err)
	}
	got, err := st.Sessions().GetSession(ctx, sessHash)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ExpiresAt.UTC().Equal(t0.Add(8 * time.Hour)) {
		t.Fatalf("WS ping slid ExpiresAt to %v, want %v", got.ExpiresAt, t0.Add(8*time.Hour))
	}

	now = t0.Add(8 * time.Hour)
	ok, err = srv.chatSessionCheck(ctx, user.ID, sessHash)
	if !errors.Is(err, chat.ErrSessionExpired) || ok {
		t.Fatalf("chatSessionCheck +8h: ok=%v err=%v, want expired", ok, err)
	}

	// 2. Hosted bot token: live WS check returns true before 90d and false at 90d exact.
	botTokHash := crypto.SHA256Hex([]byte("kybot_ws_test_token"))
	exp := t0.Add(90 * 24 * time.Hour)
	if err := st.Agents().CreateAgent(ctx, &store.Agent{
		ID:          "agt_ws_1",
		UserID:      bot.ID,
		Username:    bot.Username,
		DisplayName: "WS Bot",
		OwnerUserID: user.ID,
		TokenHash:   botTokHash,
		TokenState:  store.AgentTokenActive,
		ExpiresAt:   &exp,
		CreatedBy:   "admin",
		CreatedAt:   t0,
	}); err != nil {
		t.Fatal(err)
	}
	botSessHash := auth.AgentSessionPrefix + "agt_ws_1:" + botTokHash

	now = t0.Add(90*24*time.Hour - time.Second)
	ok, err = srv.chatSessionCheck(ctx, bot.ID, botSessHash)
	if err != nil || !ok {
		t.Fatalf("bot chatSessionCheck at 90d-1s: ok=%v err=%v", ok, err)
	}

	now = t0.Add(90 * 24 * time.Hour)
	ok, err = srv.chatSessionCheck(ctx, bot.ID, botSessHash)
	if err != nil || ok {
		t.Fatalf("bot chatSessionCheck at 90d: ok=%v err=%v, want false", ok, err)
	}
}

// TestLegacyHostedSessionUpgradeAndWS verifies that a pre-migration 7-day browser session in
// hosted multi-tenant mode has 8 h idle and 24 h hard deadlines persisted before acceptance so
// both HTTP requests and already-open WebSockets enforce identical limits.
func TestLegacyHostedSessionUpgradeAndWS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbCfg := testdb.Config(t)
	st, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const staffOrg = "00000000-0000-4000-8000-000000000001"
	cfg := &config.Config{
		Tenancy: config.TenancyConfig{Mode: config.TenancyMulti, StaffOrgID: staffOrg},
		Server:  config.ServerConfig{AppURL: "https://chat.example.com", AppName: "KyMessages"},
		Security: config.SecurityConfig{
			SessionSecret: "0123456789abcdef0123456789abcdef",
			CookieSecure:  true,
			SessionTTL:    config.SingleTenantSessionTTL,
		},
	}
	srv := NewServer(cfg, st)

	t0 := time.Now().UTC().Truncate(time.Second)
	now := t0
	srv.SetClock(func() time.Time { return now })

	if _, err := st.Chat().EnsureTenant(ctx, staffOrg); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: staffOrg, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true,
	}); err != nil {
		t.Fatal(err)
	}
	user := &store.User{
		ID: "usr_legacy_1", Username: "legacyuser", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-legacy-1", OrgID: staffOrg,
	}
	if err := st.Users().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}

	cookieCall := func(rawTok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.AddCookie(&http.Cookie{Name: auth.CookieName(auth.SessionCookieName, cfg.Security), Value: rawTok})
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	bearerCall := func(rawTok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.Header.Set("Authorization", "Bearer "+rawTok)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Case A0: untouched legacy browser session with migration baseline last_active_at=t0 ->
	// fails at +8h on both WS and HTTP without ever having been presented before.
	rawUntouched := crypto.RandomHex(32)
	hashUntouched := crypto.SHA256Hex([]byte(rawUntouched))
	baseline := t0
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash:    hashUntouched,
		UserID:       user.ID,
		CreatedAt:    t0,
		ExpiresAt:    t0.Add(7 * 24 * time.Hour),
		LastActiveAt: &baseline,
	}, ""); err != nil {
		t.Fatal(err)
	}

	// Case A: legacy 7-day browser session presented once at t0, then left idle -> expires at +8h for both HTTP and WS.
	rawIdle := crypto.RandomHex(32)
	hashIdle := crypto.SHA256Hex([]byte(rawIdle))
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash:    hashIdle,
		UserID:       user.ID,
		CreatedAt:    t0,
		ExpiresAt:    t0.Add(7 * 24 * time.Hour),
		LastActiveAt: &baseline,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if rec := cookieCall(rawIdle); rec.Code != http.StatusOK {
		t.Fatalf("legacy idle initial HTTP = %d %s", rec.Code, rec.Body.String())
	}
	persisted, err := st.Sessions().GetSession(ctx, hashIdle)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.SessionKind != store.SessionKindWeb || persisted.IdleTTL != 8*time.Hour || !persisted.HardExpiresAt.UTC().Equal(t0.Add(24*time.Hour)) || !persisted.ExpiresAt.UTC().Equal(t0.Add(8*time.Hour)) {
		t.Fatalf("legacy session ceilings not persisted: kind=%q idle=%v exp=%v hard=%v", persisted.SessionKind, persisted.IdleTTL, persisted.ExpiresAt, persisted.HardExpiresAt)
	}

	// Case B: legacy 7-day browser session with an already-open WebSocket + active HTTP sliding every 4 h -> WS drops at +24h exact (never survives to 7d).
	rawWS := crypto.RandomHex(32)
	hashWS := crypto.SHA256Hex([]byte(rawWS))
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash:    hashWS,
		UserID:       user.ID,
		CreatedAt:    t0,
		ExpiresAt:    t0.Add(7 * 24 * time.Hour),
		LastActiveAt: &baseline,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if rec := cookieCall(rawWS); rec.Code != http.StatusOK {
		t.Fatalf("legacy ws initial HTTP = %d %s", rec.Code, rec.Body.String())
	}

	// Case C: pre-migration native kyn_ session (7-day expiry, migration baseline t0, older
	// OIDC auth_time in CreatedAt = t0 - 5d) -> retains its full 7-day lifetime across
	// migration even if first used after 3 days (never shortened by CreatedAt/auth_time).
	rawNative := auth.NativeTokenPrefix + crypto.RandomHex(32)
	hashNative := crypto.SHA256Hex([]byte(rawNative))
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash:    hashNative,
		UserID:       user.ID,
		CreatedAt:    t0.Add(-5 * 24 * time.Hour),
		ExpiresAt:    t0.Add(7 * 24 * time.Hour),
		LastActiveAt: &baseline,
	}, ""); err != nil {
		t.Fatal(err)
	}

	// Advance +8h: untouched legacy browser session fails on HTTP and WS upgrade (which runs AuthenticateRequest),
	// and presented-once idle browser session fails on both open WS and HTTP.
	now = t0.Add(8 * time.Hour)
	if rec := cookieCall(rawUntouched); rec.Code != http.StatusUnauthorized {
		t.Fatalf("legacy untouched browser HTTP at +8h = %d, want 401", rec.Code)
	}
	if ok, err := srv.chatSessionCheck(ctx, user.ID, hashUntouched); !errors.Is(err, chat.ErrSessionExpired) || ok {
		t.Fatalf("legacy untouched browser WS after +8h expiry: ok=%v err=%v, want expired", ok, err)
	}
	if ok, err := srv.chatSessionCheck(ctx, user.ID, hashIdle); !errors.Is(err, chat.ErrSessionExpired) || ok {
		t.Fatalf("legacy idle WS at +8h: ok=%v err=%v, want expired", ok, err)
	}
	if rec := cookieCall(rawIdle); rec.Code != http.StatusUnauthorized {
		t.Fatalf("legacy idle HTTP at +8h = %d, want 401", rec.Code)
	}

	// Reset clock to slide Case B actively across the day up to +23h59m.
	now = t0
	for _, at := range []time.Duration{4 * time.Hour, 8 * time.Hour, 12 * time.Hour, 16 * time.Hour, 20 * time.Hour, 23*time.Hour + 59*time.Minute} {
		now = t0.Add(at)
		if rec := cookieCall(rawWS); rec.Code != http.StatusOK {
			t.Fatalf("legacy active HTTP at +%v = %d %s", at, rec.Code, rec.Body.String())
		}
		if ok, err := srv.chatSessionCheck(ctx, user.ID, hashWS); err != nil || !ok {
			t.Fatalf("legacy active WS at +%v: ok=%v err=%v, want true", at, ok, err)
		}
	}

	// At +24h exact, the already-open WebSocket is terminated even though HTTP was active 1 minute ago.
	now = t0.Add(24 * time.Hour)
	if ok, err := srv.chatSessionCheck(ctx, user.ID, hashWS); !errors.Is(err, chat.ErrSessionExpired) || ok {
		t.Fatalf("legacy active WS at +24h: ok=%v err=%v, want expired", ok, err)
	}
	if rec := cookieCall(rawWS); rec.Code != http.StatusUnauthorized {
		t.Fatalf("legacy active HTTP at +24h = %d, want 401", rec.Code)
	}

	// Case C: at +3d (well past browser 8h/24h caps), an already-open pre-migration native socket
	// remains valid even BEFORE an HTTP request upgrades the row, and bearerCall then upgrades it
	// to session_kind='native' while preserving its 7-day hard expiry until +7d.
	now = t0.Add(3 * 24 * time.Hour)
	if ok, err := srv.chatSessionCheck(ctx, user.ID, hashNative); err != nil || !ok {
		t.Fatalf("legacy native WS at +3d before HTTP upgrade: ok=%v err=%v, want true", ok, err)
	}
	if rec := bearerCall(rawNative); rec.Code != http.StatusOK {
		t.Fatalf("legacy native HTTP at +3d = %d %s, want 200", rec.Code, rec.Body.String())
	}
	persistedNative, err := st.Sessions().GetSession(ctx, hashNative)
	if err != nil {
		t.Fatal(err)
	}
	if persistedNative.SessionKind != store.SessionKindNative || !persistedNative.HardExpiresAt.UTC().Equal(t0.Add(7*24*time.Hour)) {
		t.Fatalf("legacy native session not preserved: kind=%q exp=%v hard=%v", persistedNative.SessionKind, persistedNative.ExpiresAt, persistedNative.HardExpiresAt)
	}
	now = t0.Add(6 * 24 * time.Hour)
	if ok, err := srv.chatSessionCheck(ctx, user.ID, hashNative); err != nil || !ok {
		t.Fatalf("legacy native WS at +6d: ok=%v err=%v, want true", ok, err)
	}
	now = t0.Add(7 * 24 * time.Hour)
	if ok, err := srv.chatSessionCheck(ctx, user.ID, hashNative); !errors.Is(err, chat.ErrSessionExpired) || ok {
		t.Fatalf("legacy native WS at +7d: ok=%v err=%v, want expired", ok, err)
	}
	if rec := bearerCall(rawNative); rec.Code != http.StatusUnauthorized {
		t.Fatalf("legacy native HTTP at +7d = %d, want 401", rec.Code)
	}
}
