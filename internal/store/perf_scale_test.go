package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func TestMigration84ScaleIndexes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var db *sql.DB
	if cfg.Driver == "postgres" || cfg.Driver == "postgresql" {
		db, err = sql.Open("pgx", cfg.DSN)
	} else {
		db, err = sql.Open("sqlite", cfg.DSN)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	indexExists := func(name string) bool {
		t.Helper()
		var n int
		var q string
		if cfg.Driver == "postgres" || cfg.Driver == "postgresql" {
			q = `SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1`
		} else {
			q = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`
		}
		if err := db.QueryRowContext(ctx, q, name).Scan(&n); err != nil {
			t.Fatalf("check index %s: %v", name, err)
		}
		return n > 0
	}

	if indexExists("idx_messages_room_seq") {
		t.Fatal("redundant idx_messages_room_seq still exists after migration 84")
	}
	if indexExists("idx_messages_tenant_created") {
		t.Fatal("unused idx_messages_tenant_created still exists after migration 84")
	}
	if !indexExists("idx_e2ee_otk_available") {
		t.Fatal("partial idx_e2ee_otk_available missing after migration 84")
	}
}

func TestResolveDMRoomPeerNamesBatched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for _, u := range []*store.User{
		{ID: "u_self", Username: "self", DisplayName: "Self User", Role: "user", Status: "active"},
		{ID: "u_bob", Username: "bob", DisplayName: "Bob Builder", Role: "user", Status: "active"},
		{ID: "u_carol", Username: "carol", DisplayName: "", Role: "user", Status: "active"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	dmBob, _, err := st.Chat().GetOrCreateDM(ctx, store.DefaultTenantID, "u_self", "u_bob")
	if err != nil {
		t.Fatal(err)
	}
	dmCarol, _, err := st.Chat().GetOrCreateDM(ctx, store.DefaultTenantID, "u_self", "u_carol")
	if err != nil {
		t.Fatal(err)
	}
	dmSelf, _, err := st.Chat().GetOrCreateDM(ctx, store.DefaultTenantID, "u_self", "u_self")
	if err != nil {
		t.Fatal(err)
	}

	names, err := st.Chat().ResolveDMRoomPeerNames(ctx, store.DefaultTenantID, "u_self", []string{dmBob.ID, dmCarol.ID, dmSelf.ID})
	if err != nil {
		t.Fatal(err)
	}
	if names[dmBob.ID] != "Bob Builder" {
		t.Fatalf("dmBob name = %q, want Bob Builder", names[dmBob.ID])
	}
	if names[dmCarol.ID] != "carol" {
		t.Fatalf("dmCarol name = %q, want carol", names[dmCarol.ID])
	}
	if names[dmSelf.ID] != "Self User" {
		t.Fatalf("dmSelf name = %q, want Self User", names[dmSelf.ID])
	}
}

func TestPushTargetsSingleQueryAndFastPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	cfg.EncryptionKey = []byte("0123456789abcdef0123456789abcdef")
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 0 subscriptions initially: HasPushSubscriptions returns false.
	has, err := st.Chat().HasPushSubscriptions(ctx)
	if err != nil || has {
		t.Fatalf("HasPushSubscriptions(empty) = (%v, %v), want (false, nil)", has, err)
	}

	for _, u := range []*store.User{
		{ID: "u_sender", Username: "sender", DisplayName: "Sender", Role: "user", Status: "active"},
		{ID: "u_alice", Username: "alice", DisplayName: "Alice", Role: "user", Status: "active"},
		{ID: "u_muted", Username: "muted", DisplayName: "Muted", Role: "user", Status: "active"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	rm := &store.Room{ID: "rm_push_1", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "General", CreatedBy: "u_sender"}
	if err := st.Chat().CreateRoom(ctx, rm, []string{"u_sender", "u_alice", "u_muted"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().UpdateRoomNotifyMode(ctx, store.DefaultTenantID, rm.ID, "u_muted", store.NotifyModeMute); err != nil {
		t.Fatal(err)
	}

	aliceSess := "sess_alice_push"
	mutedSess := "sess_muted_push"
	for _, s := range []*store.Session{
		{TokenHash: aliceSess, UserID: "u_alice", CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)},
		{TokenHash: mutedSess, UserID: "u_muted", CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)},
	} {
		if err := st.Sessions().CreateSession(ctx, s, ""); err != nil {
			t.Fatal(err)
		}
	}
	subAlice, err := st.Chat().UpsertPushSubscription(ctx, aliceSess, &store.PushSubscription{
		TenantID: store.DefaultTenantID, UserID: "u_alice",
		Endpoint: "https://push.example/alice", P256DH: "BEl62iUYgUivxIkv69yViEuiBIa-Ib9-SkvMeAtA3LFgDzkrxZJjSgSnfckjBJuBkr3qBUYIHBQFLXYp5Nksh8U",
		AuthSecret: "tBHItJI5svbpez7KI4CCXg",
	}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().UpsertPushSubscription(ctx, mutedSess, &store.PushSubscription{
		TenantID: store.DefaultTenantID, UserID: "u_muted",
		Endpoint: "https://push.example/muted", P256DH: "BEl62iUYgUivxIkv69yViEuiBIa-Ib9-SkvMeAtA3LFgDzkrxZJjSgSnfckjBJuBkr3qBUYIHBQFLXYp5Nksh8U",
		AuthSecret: "tBHItJI5svbpez7KI4CCXg",
	}, 20); err != nil {
		t.Fatal(err)
	}

	// Upsert immediately flips HasPushSubscriptions to true.
	has, err = st.Chat().HasPushSubscriptions(ctx)
	if err != nil || !has {
		t.Fatalf("HasPushSubscriptions(after upsert) = (%v, %v), want (true, nil)", has, err)
	}

	targets, err := st.Chat().ListRoomPushTargets(ctx, store.DefaultTenantID, rm.ID, "u_sender")
	if err != nil || targets == nil {
		t.Fatalf("ListRoomPushTargets = (%+v, %v)", targets, err)
	}
	if targets.Room.Name != "General" || len(targets.Targets) != 1 || targets.Targets[0].Subscription.ID != subAlice.ID || targets.Targets[0].Username != "alice" {
		t.Fatalf("unexpected targets: %+v", targets)
	}

	// TouchPushSubscription throttles within 1 hour.
	t1 := time.Now().UTC().UnixMilli()
	if err := st.Chat().TouchPushSubscription(ctx, subAlice.ID, t1); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().TouchPushSubscription(ctx, subAlice.ID, t1+60_000); err != nil {
		t.Fatal(err)
	}
	subs, err := st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, "u_alice")
	if err != nil || len(subs) != 1 || subs[0].LastUsedAt != t1 {
		t.Fatalf("TouchPushSubscription within 1h overwrote last_used_at: got %d, want %d", subs[0].LastUsedAt, t1)
	}
	t2 := t1 + int64(time.Hour/time.Millisecond)
	if err := st.Chat().TouchPushSubscription(ctx, subAlice.ID, t2); err != nil {
		t.Fatal(err)
	}
	subs, err = st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, "u_alice")
	if err != nil || len(subs) != 1 || subs[0].LastUsedAt != t2 {
		t.Fatalf("TouchPushSubscription after 1h did not update: got %d, want %d", subs[0].LastUsedAt, t2)
	}
}

func TestBatchValidateActiveSessionsAndExpireDueRingsEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Empty ExpireDueRings fast path returns nil, nil without error.
	if calls, err := st.Chat().ExpireDueRings(ctx); err != nil || len(calls) != 0 {
		t.Fatalf("ExpireDueRings(empty) = (%v, %v), want (nil, nil)", calls, err)
	}

	uOK := &store.User{ID: "u_ok", Username: "uok", Role: "user", Status: "active"}
	uOff := &store.User{ID: "u_off", Username: "uoff", Role: "user", Status: "active"}
	for _, u := range []*store.User{uOK, uOff} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: "h_ok", UserID: "u_ok", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: "h_exp", UserID: "u_ok", CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute),
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: "h_off", UserID: "u_off", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}, ""); err != nil {
		t.Fatal(err)
	}
	uOff.Status = "inactive"
	if err := st.Users().UpdateProfile(ctx, uOff); err != nil {
		t.Fatal(err)
	}

	sqlSt, ok := st.(*store.SQLStore)
	if !ok {
		t.Skip("not SQLStore")
	}
	valid, err := sqlSt.BatchValidateActiveSessions(ctx, false, map[string]string{
		"h_ok":      "u_ok",
		"h_exp":     "u_ok",
		"h_off":     "u_off",
		"h_missing": "u_ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !valid["h_ok"] || valid["h_exp"] || valid["h_off"] || valid["h_missing"] {
		t.Fatalf("BatchValidateActiveSessions = %+v, want only h_ok=true", valid)
	}
}
