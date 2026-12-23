package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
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
	valid, err := sqlSt.BatchValidateActiveSessions(ctx, map[string]string{
		"h_ok":      "u_ok",
		"h_exp":     "u_ok",
		"h_off":     "u_off",
		"h_missing": "u_ok",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, hasOK := valid["h_ok"]
	_, hasExp := valid["h_exp"]
	_, hasOff := valid["h_off"]
	_, hasMissing := valid["h_missing"]
	if !hasOK || hasExp || hasOff || hasMissing {
		t.Fatalf("BatchValidateActiveSessions = %+v, want only h_ok", valid)
	}
}

func TestBatchActiveTenantsEnforcesServingRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sqlSt, ok := st.(*store.SQLStore)
	if !ok {
		t.Skip("not SQLStore")
	}
	driver := "sqlite"
	if cfg.Driver == "postgres" || cfg.Driver == "postgresql" {
		driver = "pgx"
	}
	raw, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })

	const (
		staffOrg   = "00000000-0000-4000-8000-000000000100"
		activeOrg  = "00000000-0000-4000-8000-000000000101"
		suspOrg    = "00000000-0000-4000-8000-000000000102"
		pendingOrg = "00000000-0000-4000-8000-000000000103"
		unreadyOrg = "00000000-0000-4000-8000-000000000104"
		wrongCell  = "00000000-0000-4000-8000-000000000105"
		missingOrg = "00000000-0000-4000-8000-000000000199"
	)
	if err := st.Settings().SetSetting(ctx, store.TenancyModeSettingKey, "multi"); err != nil {
		t.Fatal(err)
	}
	if err := st.Settings().SetSetting(ctx, store.TenancyStaffOrgSettingKey, staffOrg); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().SetServedCells(ctx, []string{"cell-a"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{staffOrg, activeOrg, suspOrg, pendingOrg, unreadyOrg, wrongCell} {
		if _, err := st.Chat().EnsureTenant(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	// Staff org served even with home_region outside served_cells.
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: staffOrg, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: "cell-staff",
	}); err != nil {
		t.Fatal(err)
	}
	// Active org on served cell.
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: activeOrg, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: "cell-a",
	}); err != nil {
		t.Fatal(err)
	}
	// Suspended org.
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: suspOrg, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true, Export: true, HomeRegion: "cell-a",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().SetTenantStatus(ctx, suspOrg, store.TenantStatusSuspended); err != nil {
		t.Fatal(err)
	}
	// Pending revocation org: suspended queues tenant_pending_revocations, then resumed to active without clearing pending revocation.
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: pendingOrg, Revision: 1, Status: store.TenantStatusSuspended, Enabled: true, Valid: true, HomeRegion: "cell-a",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: pendingOrg, Revision: 2, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: "cell-a",
	}); err != nil {
		t.Fatal(err)
	}
	// Directory not ready (disabled).
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: unreadyOrg, Revision: 1, Status: store.TenantStatusActive, Enabled: false, Valid: true, HomeRegion: "cell-a",
	}); err != nil {
		t.Fatal(err)
	}
	// Wrong cell (cell-b not in served_cells).
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{
		TenantID: wrongCell, Revision: 1, Status: store.TenantStatusActive, Enabled: true, Valid: true, HomeRegion: "cell-b",
	}); err != nil {
		t.Fatal(err)
	}

	// A session request reads its org in the session's own statement: the same answer as
	// GetTenant (found, effective status active, directory ready), a missing row never active.
	orgs := []string{staffOrg, activeOrg, suspOrg, pendingOrg, unreadyOrg, wrongCell, missingOrg, ""}
	sameAsGetTenant := func(when string) {
		t.Helper()
		for i, org := range orgs {
			// The session is issued first: only a serving org gets one.
			u := &store.User{ID: fmt.Sprintf("u_rc_%s_%d", when, i), Username: fmt.Sprintf("rc-%s-%d", when, i), Role: "user", Status: "active", SSOProvider: "local"}
			if err := st.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			tok := "tok_rc_" + u.ID
			if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: tok, UserID: u.ID, ExpiresAt: time.Now().UTC().Add(time.Hour)}, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, "UPDATE users SET org_id = '"+org+"' WHERE id = '"+u.ID+"'"); err != nil {
				t.Fatal(err)
			}
			_, _, checks, err := st.Sessions().(interface {
				GetSessionForRequest(context.Context, string, bool) (*store.Session, *store.User, *store.RequestChecks, error)
			}).GetSessionForRequest(ctx, tok, true)
			if err != nil || checks.OrgServing == nil {
				t.Fatalf("%s: GetSessionForRequest for org %q = %+v, %v", when, org, checks, err)
			}
			want, export := false, false
			if tenant, err := st.Chat().GetTenant(ctx, org); err == nil {
				export = tenant.ExportOpen
				want = org != "" && tenant.Status == store.TenantStatusActive && tenant.DirectoryReady
			} else if !errors.Is(err, store.ErrNotFound) {
				t.Fatal(err)
			}
			if *checks.OrgServing != want {
				t.Errorf("%s: org %q serving = %v, GetTenant says %v", when, org, *checks.OrgServing, want)
			}
			if checks.OrgExportOpen != export || export != (org == suspOrg) {
				t.Errorf("%s: org %q open for export = %v, GetTenant says %v", when, org, checks.OrgExportOpen, export)
			}
		}
	}
	sameAsGetTenant("before")

	got, err := sqlSt.BatchActiveTenants(ctx, []string{staffOrg, activeOrg, suspOrg, pendingOrg, unreadyOrg, wrongCell, missingOrg, "", "   "})
	if err != nil {
		t.Fatal(err)
	}
	if !got[staffOrg] || !got[activeOrg] {
		t.Fatalf("BatchActiveTenants = %+v, want staffOrg and activeOrg active", got)
	}
	for _, blocked := range []string{suspOrg, pendingOrg, unreadyOrg, wrongCell, missingOrg} {
		if got[blocked] {
			t.Fatalf("BatchActiveTenants marked blocked org %s active: %+v", blocked, got)
		}
	}
	// Clearing pending revocation makes pendingOrg active again.
	if err := st.Chat().CompleteTenantRevocation(ctx, pendingOrg, true); err != nil {
		t.Fatal(err)
	}
	gotAfter, err := sqlSt.BatchActiveTenants(ctx, []string{pendingOrg})
	if err != nil || !gotAfter[pendingOrg] {
		t.Fatalf("BatchActiveTenants after CompleteTenantRevocation = (%+v, %v), want pendingOrg active", gotAfter, err)
	}
	sameAsGetTenant("after")
	// Out of multi mode the directory no longer gates the effective status.
	if err := st.Settings().SetSetting(ctx, store.TenancyModeSettingKey, "single"); err != nil {
		t.Fatal(err)
	}
	sameAsGetTenant("single")
}

func TestE2EEBatchedGetDevicesSharesRoomAndSendToDeviceCapped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for _, u := range []*store.User{
		{ID: "u_e_alice", Username: "ealice", Role: "user", Status: "active"},
		{ID: "u_e_bob", Username: "ebob", Role: "user", Status: "active"},
		{ID: "u_e_carol", Username: "ecarol", Role: "user", Status: "active"},
		{ID: "u_e_outsider", Username: "eoutsider", Role: "user", Status: "active"},
		{ID: "u_e_otherorg", Username: "eotherorg", Role: "user", Status: "active"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Chat().EnsureTenant(ctx, "t_a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().EnsureTenant(ctx, "t_b"); err != nil {
		t.Fatal(err)
	}
	rm := &store.Room{ID: "rm_e2ee_batch", TenantID: "t_a", Kind: store.RoomKindChannel, Name: "E2EE", CreatedBy: "u_e_alice"}
	if err := st.Chat().CreateRoom(ctx, rm, []string{"u_e_alice", "u_e_bob", "u_e_carol"}); err != nil {
		t.Fatal(err)
	}

	e2 := st.E2EE()
	for _, d := range []*store.E2EEDevice{
		{TenantID: "t_a", UserID: "u_e_alice", DeviceID: "A1", Curve25519: "c-A1", Ed25519: "e-A1", Signature: "s-A1"},
		{TenantID: "t_a", UserID: "u_e_bob", DeviceID: "B1", Curve25519: "c-B1", Ed25519: "e-B1", Signature: "s-B1"},
		{TenantID: "t_a", UserID: "u_e_bob", DeviceID: "B2", Curve25519: "c-B2", Ed25519: "e-B2", Signature: "s-B2"},
		{TenantID: "t_a", UserID: "u_e_carol", DeviceID: "C1", Curve25519: "c-C1", Ed25519: "e-C1", Signature: "s-C1"},
		{TenantID: "t_b", UserID: "u_e_otherorg", DeviceID: "O1", Curve25519: "c-O1", Ed25519: "e-O1", Signature: "s-O1"},
	} {
		if err := e2.UpsertDevice(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	// GetDevices returns only requested devices in tenant t_a, omitting unknown & cross-tenant ones.
	gotDevs, err := e2.GetDevices(ctx, "t_a", []store.E2EEDeviceRef{
		{UserID: "u_e_bob", DeviceID: "B1"},
		{UserID: "u_e_bob", DeviceID: "B2"},
		{UserID: "u_e_bob", DeviceID: "B1"}, // duplicate
		{UserID: "u_e_carol", DeviceID: "C1"},
		{UserID: "u_e_carol", DeviceID: "MISSING"},
		{UserID: "u_e_otherorg", DeviceID: "O1"}, // wrong tenant
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotDevs) != 3 || gotDevs[store.E2EEDeviceRef{UserID: "u_e_bob", DeviceID: "B1"}] == nil ||
		gotDevs[store.E2EEDeviceRef{UserID: "u_e_bob", DeviceID: "B2"}] == nil ||
		gotDevs[store.E2EEDeviceRef{UserID: "u_e_carol", DeviceID: "C1"}] == nil {
		t.Fatalf("GetDevices = %+v, want only B1, B2, C1", gotDevs)
	}

	// SharesRoomWithUsers matches SharesRoom semantics in one query.
	shared, err := st.Chat().SharesRoomWithUsers(ctx, "t_a", "u_e_alice", []string{"u_e_bob", "u_e_carol", "u_e_outsider", "u_e_otherorg"})
	if err != nil {
		t.Fatal(err)
	}
	if !shared["u_e_bob"] || !shared["u_e_carol"] || shared["u_e_outsider"] || shared["u_e_otherorg"] {
		t.Fatalf("SharesRoomWithUsers = %+v, want bob+carol only", shared)
	}

	// Batched SendToDeviceCapped inserts across multiple devices preserving exact order.
	mk := func(ru, rd, su, content string) store.E2EEToDevice {
		return store.E2EEToDevice{
			TenantID: "t_a", RecipientUserID: ru, RecipientDeviceID: rd,
			SenderUserID: su, SenderDeviceID: "A1", Type: "olm.v1", Content: content,
		}
	}
	if err := e2.SendToDeviceCapped(ctx, []store.E2EEToDevice{
		mk("u_e_bob", "B1", "u_e_alice", "b1-first"),
		mk("u_e_bob", "B2", "u_e_alice", "b2-first"),
		mk("u_e_carol", "C1", "u_e_alice", "c1-first"),
		mk("u_e_bob", "B1", "u_e_alice", "b1-second"),
	}, 3, 100); err != nil {
		t.Fatalf("initial batch: %v", err)
	}

	// One device (B1) already has 2 messages; adding 2 more to B1 alongside a valid message to C1
	// must refuse the ENTIRE batch atomically (C1 must NOT receive the new message).
	if err := e2.SendToDeviceCapped(ctx, []store.E2EEToDevice{
		mk("u_e_carol", "C1", "u_e_alice", "c1-must-rollback"),
		mk("u_e_bob", "B1", "u_e_alice", "b1-third"),
		mk("u_e_bob", "B1", "u_e_alice", "b1-fourth-over-cap"),
	}, 3, 100); !errors.Is(err, store.ErrMailboxFull) {
		t.Fatalf("count cap overflow = %v, want ErrMailboxFull", err)
	}

	// Multibyte byte cap overflow on one device (B2) also rolls back the entire batch.
	if err := e2.SendToDeviceCapped(ctx, []store.E2EEToDevice{
		mk("u_e_carol", "C1", "u_e_alice", "c1-must-rollback-2"),
		mk("u_e_bob", "B2", "u_e_alice", strings.Repeat("é", 50)), // 100 bytes + len("b2-first") > 100
	}, 10, 100); !errors.Is(err, store.ErrMailboxFull) {
		t.Fatalf("byte cap overflow = %v, want ErrMailboxFull", err)
	}

	// Verify C1 still has only its original 1 message and B1 has its 2 messages in order.
	b1Mail, err := e2.ToDevice(ctx, "u_e_bob", "B1", 0, 10)
	if err != nil || len(b1Mail) != 2 || b1Mail[0].Content != "b1-first" || b1Mail[1].Content != "b1-second" {
		t.Fatalf("B1 mail = %+v (err=%v)", b1Mail, err)
	}
	c1Mail, err := e2.ToDevice(ctx, "u_e_carol", "C1", 0, 10)
	if err != nil || len(c1Mail) != 1 || c1Mail[0].Content != "c1-first" {
		t.Fatalf("C1 mail = %+v (err=%v), want rollback to leave 1 msg", c1Mail, err)
	}
}

func TestListActiveCallRoomIDs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.Users().CreateUser(ctx, &store.User{ID: "u_call_list", Username: "calllist", Role: "user", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	for _, tid := range []string{"t_call_a", "t_call_b"} {
		if _, err := st.Chat().EnsureTenant(ctx, tid); err != nil {
			t.Fatal(err)
		}
	}
	mkRoom := func(id, tid string) {
		t.Helper()
		if err := st.Chat().CreateRoom(ctx, &store.Room{ID: id, TenantID: tid, Kind: store.RoomKindChannel, Name: id, CreatedBy: "u_call_list"}, []string{"u_call_list"}); err != nil {
			t.Fatal(err)
		}
	}
	mkRoom("rm_c_active", "t_call_a")
	mkRoom("rm_c_ended", "t_call_a")
	mkRoom("rm_c_idle", "t_call_a")
	mkRoom("rm_c_other_tenant", "t_call_b")

	if err := st.Chat().CreateCallSession(ctx, &store.CallSession{ID: "cs_active", TenantID: "t_call_a", RoomID: "rm_c_active", StartedBy: "u_call_list"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().CreateCallSession(ctx, &store.CallSession{ID: "cs_ended", TenantID: "t_call_a", RoomID: "rm_c_ended", StartedBy: "u_call_list"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().EndCallSession(ctx, "t_call_a", "cs_ended", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().CreateCallSession(ctx, &store.CallSession{ID: "cs_other", TenantID: "t_call_b", RoomID: "rm_c_other_tenant", StartedBy: "u_call_list"}); err != nil {
		t.Fatal(err)
	}

	got, err := st.Chat().ListActiveCallRoomIDs(ctx, "t_call_a", []string{"rm_c_active", "rm_c_ended", "rm_c_idle", "rm_c_other_tenant"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"rm_c_active"}) {
		t.Fatalf("ListActiveCallRoomIDs = %v, want [rm_c_active]", got)
	}

	empty, err := st.Chat().ListActiveCallRoomIDs(ctx, "t_call_a", nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("ListActiveCallRoomIDs(nil) = (%#v, %v), want non-nil empty slice", empty, err)
	}
}

func TestPushSubscriptionsVisibleAcrossStores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	cfg.EncryptionKey = []byte("0123456789abcdef0123456789abcdef")

	storeA, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeA.Close() })

	storeB, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeB.Close() })

	for _, u := range []*store.User{
		{ID: "u_xrep_sender", Username: "xrepsender", DisplayName: "Sender", Role: "user", Status: "active"},
		{ID: "u_xrep_alice", Username: "xrepalice", DisplayName: "Alice", Role: "user", Status: "active"},
	} {
		if err := storeA.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	rm := &store.Room{ID: "rm_xrep_push", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "CrossReplica", CreatedBy: "u_xrep_sender"}
	if err := storeA.Chat().CreateRoom(ctx, rm, []string{"u_xrep_sender", "u_xrep_alice"}); err != nil {
		t.Fatal(err)
	}
	aliceSess := "sess_xrep_alice"
	if err := storeA.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: aliceSess, UserID: "u_xrep_alice",
		CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour),
	}, ""); err != nil {
		t.Fatal(err)
	}

	// Replica B observes empty push_subscriptions first.
	has, err := storeB.Chat().HasPushSubscriptions(ctx)
	if err != nil || has {
		t.Fatalf("storeB HasPushSubscriptions(before upsert) = (%v, %v), want (false, nil)", has, err)
	}
	targets, err := storeB.Chat().ListRoomPushTargets(ctx, store.DefaultTenantID, rm.ID, "u_xrep_sender")
	if err != nil || (targets != nil && len(targets.Targets) != 0) {
		t.Fatalf("storeB ListRoomPushTargets(before upsert) = (%+v, %v), want empty", targets, err)
	}

	// Replica A registers a push subscription.
	sub, err := storeA.Chat().UpsertPushSubscription(ctx, aliceSess, &store.PushSubscription{
		TenantID: store.DefaultTenantID, UserID: "u_xrep_alice",
		Endpoint:   "https://push.example/xrep-alice",
		P256DH:     "BEl62iUYgUivxIkv69yViEuiBIa-Ib9-SkvMeAtA3LFgDzkrxZJjSgSnfckjBJuBkr3qBUYIHBQFLXYp5Nksh8U",
		AuthSecret: "tBHItJI5svbpez7KI4CCXg",
	}, 20)
	if err != nil {
		t.Fatal(err)
	}

	// Replica B MUST immediately see the newly registered subscription with zero stale cache delay.
	has, err = storeB.Chat().HasPushSubscriptions(ctx)
	if err != nil || !has {
		t.Fatalf("storeB HasPushSubscriptions(after storeA upsert) = (%v, %v), want (true, nil)", has, err)
	}
	targets, err = storeB.Chat().ListRoomPushTargets(ctx, store.DefaultTenantID, rm.ID, "u_xrep_sender")
	if err != nil || targets == nil || len(targets.Targets) != 1 || targets.Targets[0].Subscription.ID != sub.ID {
		t.Fatalf("storeB ListRoomPushTargets(after storeA upsert) = (%+v, %v), want sub %s", targets, err, sub.ID)
	}
}

func TestRoomMembershipGenAndVerifyRoomMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for _, u := range []*store.User{
		{ID: "u_mg_a", Username: "mga", Role: "user", Status: "active"},
		{ID: "u_mg_b", Username: "mgb", Role: "user", Status: "active"},
		{ID: "u_mg_c", Username: "mgc", Role: "user", Status: "active"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	rm := &store.Room{ID: "rm_mgen", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "GenRoom", CreatedBy: "u_mg_a"}
	if err := st.Chat().CreateRoom(ctx, rm, []string{"u_mg_a", "u_mg_b"}); err != nil {
		t.Fatal(err)
	}

	// Initial membership_gen is 1 (never 0 for persisted rooms).
	gens, err := st.Chat().ListUserRoomGens(ctx, store.DefaultTenantID, "u_mg_a")
	if err != nil || gens[rm.ID] != 1 {
		t.Fatalf("initial ListUserRoomGens = (%v, %v), want %s:1", gens, err, rm.ID)
	}
	if liveGen, err := st.Chat().GetRoomMembershipGen(ctx, rm.ID); err != nil || liveGen != 1 {
		t.Fatalf("initial GetRoomMembershipGen = (%d, %v), want 1", liveGen, err)
	}

	// AddRoomMember increments membership_gen atomically to 2.
	addM := &store.RoomMember{TenantID: store.DefaultTenantID, RoomID: rm.ID, UserID: "u_mg_c", Role: store.RoomRoleMember}
	if err := st.Chat().AddRoomMember(ctx, addM, ""); err != nil {
		t.Fatal(err)
	}
	if addM.RoomMembershipGen != 2 {
		t.Fatalf("AddRoomMember RoomMembershipGen = %d, want 2", addM.RoomMembershipGen)
	}

	// RemoveRoomMemberWithBots increments membership_gen atomically to 3.
	changes, err := st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, rm.ID, "u_mg_b")
	if err != nil || len(changes) != 1 || changes[0].MembershipGen != 3 {
		t.Fatalf("RemoveRoomMemberWithBots = (%+v, %v), want MembershipGen=3", changes, err)
	}

	// CreateMessage / EditMessage / DeleteMessage / GetRoomMember all carry membership_gen=3.
	msg, created, err := st.Chat().CreateMessage(ctx, store.CreateMessageParams{
		TenantID: store.DefaultTenantID, RoomID: rm.ID, SenderID: "u_mg_a", SenderName: "A",
		Encoding: store.MessageEncodingPlainV1, Body: "hello",
	})
	if err != nil || !created || msg.RoomMembershipGen != 3 {
		t.Fatalf("CreateMessage = (%+v, %v, %v), want RoomMembershipGen=3", msg, created, err)
	}
	edited, err := st.Chat().EditMessage(ctx, store.DefaultTenantID, rm.ID, msg.ID, "u_mg_a", "edited", store.MessageEncodingPlainV1, nil)
	if err != nil || edited.RoomMembershipGen != 3 {
		t.Fatalf("EditMessage = (%+v, %v), want RoomMembershipGen=3", edited, err)
	}
	deleted, err := st.Chat().DeleteMessage(ctx, store.DefaultTenantID, rm.ID, msg.ID, "u_mg_a", true)
	if err != nil || deleted.RoomMembershipGen != 3 {
		t.Fatalf("DeleteMessage = (%+v, %v), want RoomMembershipGen=3", deleted, err)
	}
	mem, err := st.Chat().GetRoomMember(ctx, store.DefaultTenantID, rm.ID, "u_mg_a")
	if err != nil || mem.RoomMembershipGen != 3 {
		t.Fatalf("GetRoomMember = (%+v, %v), want RoomMembershipGen=3", mem, err)
	}

	// BatchListUserRoomGens and VerifyRoomMembers reflect live membership and gen=3.
	batch, err := st.Chat().BatchListUserRoomGens(ctx, store.DefaultTenantID, []string{"u_mg_a", "u_mg_b", "u_mg_c"})
	if err != nil {
		t.Fatal(err)
	}
	if batch["u_mg_a"][rm.ID] != 3 || batch["u_mg_c"][rm.ID] != 3 || len(batch["u_mg_b"]) != 0 {
		t.Fatalf("BatchListUserRoomGens = %+v, want a=3 c=3 b=empty", batch)
	}
	vgen, active, err := st.Chat().VerifyRoomMembers(ctx, store.DefaultTenantID, rm.ID, []string{"u_mg_a", "u_mg_b", "u_mg_c"})
	if err != nil {
		t.Fatal(err)
	}
	if vgen != 3 || !active["u_mg_a"] || active["u_mg_b"] || !active["u_mg_c"] {
		t.Fatalf("VerifyRoomMembers = (gen=%d, active=%+v), want gen=3 a=true b=false c=true", vgen, active)
	}
	if _, _, err := st.Chat().VerifyRoomMembers(ctx, store.DefaultTenantID, "rm_missing", []string{"u_mg_a"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("VerifyRoomMembers(missing) err = %v, want ErrNotFound", err)
	}
}

// Verify absent installer.config is never cached installer.config locally. Two SQLStore instances sharing
// one primary DB must immediately observe ApplyInstaller commits across replicas in both
// InstallerUserAllowed and BatchValidateActiveSessions, including under concurrent reads.
func TestInstallerOwnershipNoAbsentCacheAcrossReplicas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)

	storeA, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeA.Close() })

	storeB, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = storeB.Close() })
	sqlA := storeA.(*store.SQLStore)

	unowned := &store.User{
		ID:          "u_unowned_f",
		Username:    "unowned-f",
		Email:       "unowned-f@example.com",
		DisplayName: "Unowned",
		Role:        "user",
		Status:      "active",
		SSOProvider: "kyidentity",
		SSOSubject:  "sub-unowned-f",
	}
	if err := storeA.Users().CreateUser(ctx, unowned); err != nil {
		t.Fatal(err)
	}
	tokHash := "tok_hash_unowned_f"
	if err := storeA.Sessions().CreateSession(ctx, &store.Session{
		TokenHash: tokHash,
		UserID:    unowned.ID,
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}, ""); err != nil {
		t.Fatal(err)
	}

	// Step 1: Observe absence on Store A (both HTTP auth helper and WS batch validator).
	allowed, err := storeA.InstallerUserAllowed(ctx, unowned)
	if err != nil || !allowed {
		t.Fatalf("before ApplyInstaller: InstallerUserAllowed = (%v, %v), want (true, nil)", allowed, err)
	}
	batchBefore, err := sqlA.BatchValidateActiveSessions(ctx, map[string]string{tokHash: unowned.ID})
	if _, ok := batchBefore[tokHash]; err != nil || !ok {
		t.Fatalf("before ApplyInstaller: BatchValidateActiveSessions = (%v, %v), want confirmed", batchBefore, err)
	}

	// Step 2: Hammer Store A with concurrent overlapping reads while Store B commits ApplyInstaller.
	// A stale-fill cache bug would allow a pre-commit absent read on A to repopulate the cache after B commits.
	stopRace := make(chan struct{})
	var raceWG sync.WaitGroup
	var raceErr atomic.Value
	for range 4 {
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			for {
				select {
				case <-stopRace:
					return
				default:
					if _, err := storeA.InstallerUserAllowed(ctx, unowned); err != nil && !errors.Is(err, store.ErrNotFound) {
						raceErr.Store(err)
					}
					if _, err := sqlA.BatchValidateActiveSessions(ctx, map[string]string{tokHash: unowned.ID}); err != nil {
						raceErr.Store(err)
					}
				}
			}
		}()
	}

	bundle := applysetup.Common{
		Schema:  applysetup.Schema,
		Service: "kymessage",
		SetupID: "12345678-1234-1234-1234-123456789abd",
		SSO: &applysetup.SSO{
			IssuerURL:           "https://identity.example",
			ClientID:            "message",
			ClientSecretFile:    "/data/installer/client.secret",
			DirectorySecretFile: "/data/installer/directory.secret",
			RedirectURI:         "https://message.example/api/sso/kyidentity/callback",
		},
		Admins:   []applysetup.Identity{{Issuer: "https://identity.example", Subject: "owner-f", Username: "owner-admin-f"}},
		Everyday: []applysetup.Identity{{Issuer: "https://identity.example", Subject: "daily-f", Username: "everyday-f"}},
	}
	if _, err := storeB.ApplyInstaller(ctx, bundle, false); err != nil {
		close(stopRace)
		raceWG.Wait()
		t.Fatalf("storeB.ApplyInstaller: %v", err)
	}
	close(stopRace)
	raceWG.Wait()
	if v := raceErr.Load(); v != nil {
		t.Fatalf("concurrent Store A lookup error: %v", v)
	}

	// Step 3: Store A MUST immediately refuse the unowned identity in BOTH InstallerUserAllowed
	// AND BatchValidateActiveSessions (no stale cache, even after overlapping reads).
	for i := range 5 {
		allowed, err = storeA.InstallerUserAllowed(ctx, unowned)
		if allowed {
			t.Fatalf("check %d after ApplyInstaller: Store A InstallerUserAllowed = (true, %v), want false", i, err)
		}
		batchAfter, err := sqlA.BatchValidateActiveSessions(ctx, map[string]string{tokHash: unowned.ID})
		if err != nil {
			t.Fatalf("check %d after ApplyInstaller: Store A BatchValidateActiveSessions err = %v", i, err)
		}
		if _, ok := batchAfter[tokHash]; ok {
			t.Fatalf("check %d after ApplyInstaller: Store A BatchValidateActiveSessions confirmed unowned session %+v, want empty", i, batchAfter)
		}
	}
}

// TestBatchListTenantUserRoomGensAcrossManyTenants verifies that BatchListTenantUserRoomGens
// merges 300 distinct tenants into chunked cross-tenant queries while preserving strict
// per-(tenant, user) isolation and live membership_gen updates.
func TestBatchListTenantUserRoomGensAcrossManyTenants(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	const numTenants = 300
	queryUsers := make([]store.TenantUser, 0, numTenants+2)
	for i := range numTenants {
		tid := fmt.Sprintf("org_mt_%03d", i)
		uid := fmt.Sprintf("u_mt_%03d", i)
		rid := fmt.Sprintf("rm_mt_%03d", i)
		if _, err := st.Chat().EnsureTenant(ctx, tid); err != nil {
			t.Fatalf("EnsureTenant(%s): %v", tid, err)
		}
		if err := st.Users().CreateUser(ctx, &store.User{
			ID:           uid,
			Username:     uid,
			DisplayName:  uid,
			Role:         "user",
			Status:       "active",
			PasswordHash: "$2a$10$placeholder",
			OrgID:        tid,
		}); err != nil {
			t.Fatalf("CreateUser(%s): %v", uid, err)
		}
		if err := st.Chat().CreateRoom(ctx, &store.Room{
			ID:        rid,
			TenantID:  tid,
			Kind:      store.RoomKindChannel,
			Name:      rid,
			CreatedBy: uid,
		}, []string{uid}); err != nil {
			t.Fatalf("CreateRoom(%s): %v", rid, err)
		}
		queryUsers = append(queryUsers, store.TenantUser{TenantID: tid, UserID: uid})
	}
	// Bump gen on org_mt_000 by adding then removing a second user, and query a mismatched
	// (tenant, user) pair to prove cross-tenant isolation.
	if err := st.Users().CreateUser(ctx, &store.User{
		ID:           "u_mt_extra",
		Username:     "u_mt_extra",
		DisplayName:  "Extra",
		Role:         "user",
		Status:       "active",
		PasswordHash: "$2a$10$placeholder",
		OrgID:        "org_mt_000",
	}); err != nil {
		t.Fatalf("CreateUser(extra): %v", err)
	}
	if err := st.Chat().AddRoomMember(ctx, &store.RoomMember{TenantID: "org_mt_000", RoomID: "rm_mt_000", UserID: "u_mt_extra", Role: "member"}, ""); err != nil {
		t.Fatalf("AddRoomMember: %v", err)
	}
	if _, err := st.Chat().RemoveRoomMemberWithBots(ctx, "org_mt_000", "rm_mt_000", "u_mt_extra"); err != nil {
		t.Fatalf("RemoveRoomMemberWithBots: %v", err)
	}
	queryUsers = append(queryUsers,
		store.TenantUser{TenantID: "org_mt_000", UserID: "u_mt_extra"}, // removed
		store.TenantUser{TenantID: "org_mt_001", UserID: "u_mt_000"},   // wrong tenant
	)

	got, err := st.Chat().BatchListTenantUserRoomGens(ctx, queryUsers)
	if err != nil {
		t.Fatalf("BatchListTenantUserRoomGens: %v", err)
	}
	for i := range numTenants {
		tid := fmt.Sprintf("org_mt_%03d", i)
		uid := fmt.Sprintf("u_mt_%03d", i)
		rid := fmt.Sprintf("rm_mt_%03d", i)
		wantGen := int64(1)
		if i == 0 {
			wantGen = 3 // initial 1 + add 2 + remove 3
		}
		rooms := got[store.TenantUser{TenantID: tid, UserID: uid}]
		if len(rooms) != 1 || rooms[rid] != wantGen {
			t.Fatalf("tenant %s user %s rooms = %+v, want {%s:%d}", tid, uid, rooms, rid, wantGen)
		}
	}
	if rooms := got[store.TenantUser{TenantID: "org_mt_000", UserID: "u_mt_extra"}]; len(rooms) != 0 {
		t.Fatalf("removed user still returned: %+v", rooms)
	}
	if rooms := got[store.TenantUser{TenantID: "org_mt_001", UserID: "u_mt_000"}]; len(rooms) != 0 {
		t.Fatalf("cross-tenant pair leaked rooms: %+v", rooms)
	}
}

// TestResolveDMRoomPeerNamesExcludesDepartedPeer verifies that ResolveDMRoomPeerNames reads
// from the primary with currentMemberSQL("rm") so departed peers (and bots whose owner left)
// are never returned as the DM label.
func TestResolveDMRoomPeerNamesExcludesDepartedPeer(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	for _, u := range []struct{ id, name string }{
		{"u_dm_alice", "Alice"},
		{"u_dm_bob", "Bob"},
		{"u_dm_bot", "BobBot"},
	} {
		if err := st.Users().CreateUser(ctx, &store.User{
			ID:           u.id,
			Username:     u.id,
			DisplayName:  u.name,
			Role:         "user",
			Status:       "active",
			PasswordHash: "$2a$10$placeholder",
			OrgID:        store.DefaultTenantID,
		}); err != nil {
			t.Fatalf("CreateUser(%s): %v", u.id, err)
		}
	}
	rm, _, err := st.Chat().GetOrCreateDM(ctx, store.DefaultTenantID, "u_dm_alice", "u_dm_bob")
	if err != nil {
		t.Fatalf("GetOrCreateDM: %v", err)
	}

	// Before departure: Bob is resolved as Alice's peer.
	names, err := st.Chat().ResolveDMRoomPeerNames(ctx, store.DefaultTenantID, "u_dm_alice", []string{rm.ID})
	if err != nil {
		t.Fatalf("ResolveDMRoomPeerNames before remove: %v", err)
	}
	if names[rm.ID] != "Bob" {
		t.Fatalf("before remove: peer name = %q, want Bob", names[rm.ID])
	}

	// Register u_dm_bot as an agent owned by Bob, add it to the room, then remove Bob directly
	// from room_members to prove currentMemberSQL excludes both departed peers and orphaned bots.
	if err := st.Agents().CreateAgent(ctx, &store.Agent{
		ID:          "agt_dm_bot",
		UserID:      "u_dm_bot",
		Username:    "u_dm_bot",
		DisplayName: "BobBot",
		OwnerUserID: "u_dm_bob",
		TokenHash:   "hash_dm_bot",
		TokenState:  store.AgentTokenActive,
		CreatedBy:   "u_dm_bob",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if err := st.Chat().AddRoomMember(ctx, &store.RoomMember{
		TenantID: store.DefaultTenantID,
		RoomID:   rm.ID,
		UserID:   "u_dm_bot",
		Role:     "member",
	}, ""); err != nil {
		t.Fatalf("AddRoomMember(bot): %v", err)
	}
	if _, err := st.Chat().RemoveRoomMember(ctx, store.DefaultTenantID, rm.ID, "u_dm_bob"); err != nil {
		t.Fatalf("RemoveRoomMember(bob): %v", err)
	}

	namesAfter, err := st.Chat().ResolveDMRoomPeerNames(ctx, store.DefaultTenantID, "u_dm_alice", []string{rm.ID})
	if err != nil {
		t.Fatalf("ResolveDMRoomPeerNames after remove: %v", err)
	}
	if namesAfter[rm.ID] == "Bob" || namesAfter[rm.ID] == "BobBot" {
		t.Fatalf("after departure: peer name = %q, must not name departed peer or orphaned bot", namesAfter[rm.ID])
	}
	if namesAfter[rm.ID] != "Alice" {
		t.Fatalf("after departure: fallback peer name = %q, want Alice", namesAfter[rm.ID])
	}
}
