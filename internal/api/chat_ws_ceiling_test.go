package api

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/auth"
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
	if err != nil || ok {
		t.Fatalf("chatSessionCheck +8h: ok=%v err=%v, want false", ok, err)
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
		CreatedBy:   user.ID,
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
