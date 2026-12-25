package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// seedGrants gives one user a session, an MFA challenge, a device pairing, an
// active call session, and an active bot agent.
func seedGrants(t *testing.T, st store.Store) (roomID, callID, agentID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	room := &store.Room{Kind: store.RoomKindChannel, Name: "restore-call-room", CreatedBy: "u"}
	for _, err := range []error{
		st.Users().CreateUser(ctx, &store.User{ID: "u", Username: "u", PasswordHash: "h", Role: "user", Status: "active", SSOProvider: "local"}),
		st.Users().CreateUser(ctx, &store.User{ID: "bot-u", Username: "bot_u", DisplayName: "Bot U", PasswordHash: "", Role: "bot", Status: "active", SSOProvider: "bot"}),
		st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "session", UserID: "u", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, "h"),
		st.Sessions().CreateMFAChallenge(ctx, &store.MFAChallenge{TokenHash: "challenge", UserID: "u", ExpiresAt: now.Add(time.Hour)}, "h"),
		st.Devices().CreatePairing(ctx, &store.DevicePairing{Secret: "pair", UserID: "u", Status: "pending", CreatedAt: now, ExpiresAt: now.Add(time.Minute)}, "h"),
		st.Chat().CreateRoom(ctx, room, []string{"u"}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	cs := &store.CallSession{RoomID: room.ID, Mode: store.CallModeP2PMesh, Epoch: 1, StartedBy: "u"}
	if err := st.Chat().CreateCallSession(ctx, cs); err != nil {
		t.Fatal(err)
	}
	agent := &store.Agent{
		ID:          "agent-1",
		UserID:      "bot-u",
		Username:    "bot_u",
		DisplayName: "Bot U",
		OwnerUserID: "u",
		TokenHash:   "agent-token-hash",
		TokenState:  store.AgentTokenActive,
		CreatedBy:   "admin",
		CreatedAt:   now,
	}
	if err := st.Agents().CreateAgent(ctx, agent); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().UpsertPushSubscription(ctx, "session", &store.PushSubscription{
		TenantID: store.DefaultTenantID, UserID: "u", Endpoint: "https://fcm.googleapis.com/fcm/send/restored", P256DH: "k", AuthSecret: "a",
	}, 20); err != nil {
		t.Fatal(err)
	}
	dev := &store.E2EEDevice{TenantID: store.DefaultTenantID, UserID: "u", DeviceID: "D1", Curve25519: "c", Ed25519: "e", Signature: "s"}
	if err := st.E2EE().UpsertDevice(ctx, dev); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().AddOneTimeKeys(ctx, "u", "D1", []store.E2EEOneTimeKey{
		{KeyID: "k1", Key: "spent-after-backup", Signature: "s"}, {KeyID: "fb", Key: "fallback", Signature: "s", Fallback: true},
	}, 100); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().SendToDevice(ctx, []store.E2EEToDevice{{TenantID: store.DefaultTenantID, RecipientUserID: "u", RecipientDeviceID: "D1", SenderUserID: "u", SenderDeviceID: "D1", Type: "olm.v1", Content: "already read"}}); err != nil {
		t.Fatal(err)
	}
	return room.ID, cs.ID, agent.ID
}

func TestRestoreInvalidatesGrants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	roomID, _, agentID := seedGrants(t, st)
	// E3: the identity and key backup are the point of a restore; a QR pairing is a grant.
	if err := st.E2EE().PutMasterKey(ctx, &store.E2EEMasterKey{TenantID: store.DefaultTenantID, UserID: "u", MasterKey: "mk", SelfSignature: "ss", BackupKey: "bk", BackupSignature: "bs", RecoveryMaster: "rm", RecoveryBackup: "rb"}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.E2EE().PutBackupSessions(ctx, store.DefaultTenantID, "u", 1, 0, []store.E2EEBackupSession{{RoomID: "r", SenderKey: "k", SessionID: "s", Sealed: "x"}}, 10, 1<<20, func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().SignDevice(ctx, store.DefaultTenantID, "u", "D1", 1, "sig", "", func(string, *store.E2EEDevice) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().CreatePairing(ctx, &store.E2EEPairing{ID: "qr", TenantID: store.DefaultTenantID, UserID: "u", InitiatorDevice: "D1", MasterVersion: 1, ExpiresAt: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	for range 2 { // Repeating offline preparation is harmless.
		if err := st.InvalidateRestoredGrants(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Sessions().GetSession(ctx, "session"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("session survived", err)
	}
	if n, _ := st.E2EE().CountOneTimeKeys(ctx, "u", "D1"); n != 0 {
		t.Fatalf("%d restored one-time keys survived", n)
	}
	// A device retrying its pre-backup upload must not revive the key either.
	if err := st.E2EE().AddOneTimeKeys(ctx, "u", "D1", []store.E2EEOneTimeKey{{KeyID: "k1", Key: "spent-after-backup", Signature: "s"}}, 100); err != nil {
		t.Fatal(err)
	}
	// The fallback key may have been rotated away after the backup, so it is retired too, and
	// retrying its upload cannot revive it: claims find nothing until the device uploads anew.
	if err := st.E2EE().AddOneTimeKeys(ctx, "u", "D1", []store.E2EEOneTimeKey{{KeyID: "fb", Key: "fallback", Signature: "s", Fallback: true}}, 100); err != nil {
		t.Fatal(err)
	}
	if has, err := st.E2EE().HasFallbackKey(ctx, "u", "D1"); err != nil || has {
		t.Fatalf("after restore has fallback = %v %v, want false", has, err)
	}
	if k, err := st.E2EE().ClaimOneTimeKey(ctx, "u", "D1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("after restore the claim = %+v %v, want none", k, err)
	}
	if err := st.E2EE().AddOneTimeKeys(ctx, "u", "D1", []store.E2EEOneTimeKey{{KeyID: "fb2", Key: "fresh", Signature: "s", Fallback: true}}, 100); err != nil {
		t.Fatal(err)
	}
	if k, err := st.E2EE().ClaimOneTimeKey(ctx, "u", "D1"); err != nil || k.KeyID != "fb2" {
		t.Fatalf("claim after a new fallback = %+v %v", k, err)
	}
	if mail, _ := st.E2EE().ToDevice(ctx, "u", "D1", 0, 10); len(mail) != 0 {
		t.Fatalf("restored to-device mail survived: %+v", mail)
	}
	if _, _, err := st.Sessions().ConsumeMFAChallenge(ctx, "challenge"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("challenge survived", err)
	}
	if _, err := st.Devices().GetPairingBySecret(ctx, "pair"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("pairing survived", err)
	}
	if _, err := st.Chat().GetActiveCallSession(ctx, store.DefaultTenantID, roomID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("active call survived", err)
	}
	if subs, err := st.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, "u"); err != nil || len(subs) != 0 {
		t.Fatalf("push subscriptions survived restore: %d (err %v)", len(subs), err)
	}
	agent, err := st.Agents().GetAgent(ctx, agentID)
	if err != nil {
		t.Fatal("agent lookup failed", err)
	}
	if agent.TokenState != store.AgentTokenRevoked || agent.TokenHash != "" {
		t.Fatalf("agent token survived restore: state=%q hashLen=%d", agent.TokenState, len(agent.TokenHash))
	}
	if _, err := st.Audit().LatestAuditRecord(ctx, "restore.grants_invalidated"); err != nil {
		t.Fatal("no audit row", err)
	}
	if _, err := st.E2EE().GetPairing(ctx, store.DefaultTenantID, "u", "qr", time.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("QR pairing survived restore", err)
	}
	if m, err := st.E2EE().GetMasterKey(ctx, "u"); err != nil || m.MasterKey != "mk" {
		t.Fatalf("master key lost in restore: %+v %v", m, err)
	}
	if rows, err := st.E2EE().ListBackupSessions(ctx, store.DefaultTenantID, "u", 1, store.E2EEBackupCursor{}, 10); err != nil || len(rows) != 1 {
		t.Fatalf("key backup lost in restore: %+v %v", rows, err)
	}
}

// After a restore every room goes on above any number an app can have seen, everything restored
// counts as read, a message that was lost is told from one that was deleted, and no guest link
// from the backup works.
func TestRestoreGoesOnPastLostMessages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	chat := st.Chat()
	for _, id := range []string{"u", "v", "w"} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, PasswordHash: "h", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
			t.Fatal(err)
		}
	}
	room, empty := &store.Room{Kind: store.RoomKindChannel, Name: "used", CreatedBy: "u"}, &store.Room{Kind: store.RoomKindChannel, Name: "empty", CreatedBy: "u"}
	for _, r := range []*store.Room{room, empty} {
		if err := chat.CreateRoom(ctx, r, []string{"u"}); err != nil {
			t.Fatal(err)
		}
	}
	send := func(text string) *store.Message {
		t.Helper()
		m, _, err := chat.CreateMessage(ctx, store.CreateMessageParams{RoomID: room.ID, SenderID: "u", SenderName: "u", Body: text, Encoding: store.MessageEncodingPlainV1})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	id := func(at time.Time) string {
		raw := uuid.Must(uuid.NewV7())
		ms := at.UnixMilli()
		for i := range 6 {
			raw[i] = byte(ms >> (40 - 8*i))
		}
		return "msg_" + raw.String()
	}
	kept, deleted := send("kept"), send("deleted")
	if _, err := chat.DeleteMessage(ctx, store.DefaultTenantID, room.ID, deleted.ID, "u", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := chat.SetTenantAllowMeetingGuests(ctx, store.DefaultTenantID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.UpsertMeeting(ctx, store.UpsertMeetingParams{ID: "m", TenantID: store.DefaultTenantID, OrganizerID: "v", OrganizerSub: "v", Title: "m",
		NewGuestTokens: map[string]store.MeetingGuest{"g": {ID: "g", GuestKey: "g", TokenHash: "restored-link"}}}); err != nil {
		t.Fatal(err)
	}
	if g, _, _, err := chat.GetMeetingGuestByTokenHash(ctx, "restored-link"); err != nil || g.RevokedAt != nil {
		t.Fatalf("the link before the restore = %+v, %v", g, err)
	}
	states := func(userID string, ids ...string) map[string]store.MessageState {
		t.Helper()
		out := map[string]store.MessageState{}
		list, err := chat.MessageStates(ctx, store.DefaultTenantID, userID, ids)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			out[s.ID] = s
		}
		return out
	}
	lost := id(time.Now())
	if got := states("u", kept.ID, lost); len(got) != 1 {
		t.Fatalf("before a restore = %+v", got)
	}

	begun := time.Now().UnixMilli()
	time.Sleep(5 * time.Millisecond)
	for range 2 { // run again before anything was written
		if err := st.InvalidateRestoredGrants(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rooms, err := chat.ListUserRooms(ctx, store.DefaultTenantID, "u")
	if err != nil || len(rooms) != 2 {
		t.Fatalf("rooms = %d, %v", len(rooms), err)
	}
	for _, r := range rooms {
		if r.LastSeq < begun || r.LastReadSeq != r.LastSeq {
			t.Errorf("%s goes on after %d, read up to %d; want at least %d, all read", r.Name, r.LastSeq, r.LastReadSeq, begun)
		}
	}
	after := time.Now()
	next := send("after")
	if page, _, err := chat.ListMessages(ctx, store.MessagePageQuery{TenantID: store.DefaultTenantID, RoomID: room.ID, AfterSeq: 500, Limit: 10}); err != nil || len(page) != 1 || page[0].ID != next.ID {
		t.Errorf("an app that has seen number 500 reads %+v, %v; want the new message", page, err)
	}
	old, later, other := id(time.Now().Add(-time.Hour)), id(after.Add(time.Hour)), "msg_"+uuid.NewString()
	got := states("u", kept.ID, deleted.ID, lost, old, later, other, next.ID, "msg_x")
	if len(got) != 4 || got[lost] != (store.MessageState{ID: lost, Lost: true}) || !got[deleted.ID].Deleted || got[deleted.ID].Lost || got[kept.ID].Lost || got[next.ID].Lost {
		t.Errorf("states = %+v; want only %s lost", got, lost)
	}
	// Not lost, but in a room this one is not in: they learn nothing, as before.
	if got := states("v", kept.ID, next.ID); len(got) != 0 {
		t.Errorf("another person's states = %+v", got)
	}
	if g, _, _, err := chat.GetMeetingGuestByTokenHash(ctx, "restored-link"); err == nil && g.RevokedAt == nil {
		t.Error("a guest link from the backup still works")
	}

	// Whoever joins now has nothing unread but what comes after: the difference of the numbers would be
	// far above any count.
	if err := chat.AddRoomMember(ctx, &store.RoomMember{RoomID: room.ID, UserID: "w", Role: store.RoomRoleMember}, "u"); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.UpsertMeeting(ctx, store.UpsertMeetingParams{ID: "m", TenantID: store.DefaultTenantID, OrganizerID: "v", OrganizerSub: "v", Title: "m", MemberUserIDs: []string{"w"}}); err != nil {
		t.Fatal(err)
	}
	// The third way in: a member who lets a guest into a channel's call joins its meeting room.
	window := store.MeetingWindow{StartsAt: time.Now().UnixMilli(), EndsAt: time.Now().Add(time.Hour).UnixMilli()}
	for _, organizer := range []string{"u", "w"} {
		if _, err := chat.EnsureChannelMeetingGuest(ctx, store.ChannelMeetingGuestParams{SourceRoomID: room.ID, TenantID: store.DefaultTenantID, MeetingID: "adhoc", OrganizerID: organizer, Title: "adhoc",
			Guest: store.MeetingGuest{ID: "g-" + organizer, GuestKey: organizer, TokenHash: "h-" + organizer}, Window: window, NowMs: window.StartsAt}); err != nil {
			t.Fatal(err)
		}
		if organizer == "u" {
			if err := st.InvalidateRestoredGrants(ctx); err != nil { // so the room w joins has a high number
				t.Fatal(err)
			}
		}
	}
	send("after w joined")
	if rooms, err = chat.ListUserRooms(ctx, store.DefaultTenantID, "w"); err != nil || len(rooms) != 3 {
		t.Fatalf("rooms of the new member = %d, %v; want 3", len(rooms), err)
	}
	for _, r := range rooms {
		if want := r.LastSeq - r.LastReadSeq; r.UnreadCount != want || want > 1 || (r.ID == room.ID) != (want == 1) {
			t.Errorf("%s has %d unread for a new member; want 1 in the room with a new message and 0 in the others", r.Name, r.UnreadCount)
		}
	}

	// A second restore keeps the first one's period.
	if err := st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	if got := states("u", lost); !got[lost].Lost {
		t.Error("the first restore's lost message is forgotten after the second")
	}
}

func TestRestoreGrantInvalidationRollsBackWhenAuditFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "restore.db")
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: path, EncryptionKey: testdb.Key})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	roomID, callID, agentID := seedGrants(t, st)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER refuse_restore_audit BEFORE INSERT ON audit_records WHEN NEW.action = 'restore.grants_invalidated' BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := st.InvalidateRestoredGrants(ctx); err == nil {
		t.Fatal("failed audit was ignored")
	}
	if _, err := st.Sessions().GetSession(ctx, "session"); err != nil {
		t.Fatal("partial session deletion", err)
	}
	if _, err := st.Chat().GetActiveCallSession(ctx, store.DefaultTenantID, roomID); err != nil {
		t.Fatal("partial call invalidation", err)
	}
	if agent, err := st.Agents().GetAgent(ctx, agentID); err != nil || agent.TokenState != store.AgentTokenActive {
		t.Fatalf("partial agent invalidation: err=%v state=%v", err, agent)
	}
	if _, err := db.Exec(`DROP TRIGGER refuse_restore_audit`); err != nil {
		t.Fatal(err)
	}
	if err := st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	var endedType string
	var endedAt int64
	if err := db.QueryRow(`SELECT typeof(ended_at), ended_at FROM call_sessions WHERE id = ?`, callID).Scan(&endedType, &endedAt); err != nil {
		t.Fatal("ended_at query failed", err)
	}
	if endedType != "integer" || endedAt <= 0 {
		t.Fatalf("call_sessions.ended_at stored as %s (%d), want positive integer", endedType, endedAt)
	}
}

// A restored admitted guest session would let a guest removed after the backup back in.
func TestRestoreInvalidatesGuestSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	res, err := st.Chat().UpsertMeeting(ctx, store.UpsertMeetingParams{ID: "m", TenantID: store.DefaultTenantID, OrganizerSub: "s", OrganizerID: "host", MemberUserIDs: []string{"host"}, Title: "T"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	gs := st.GuestSessions()
	if _, err := gs.Create(ctx, "restored-secret", store.GuestSession{GuestID: "g1", TenantID: store.DefaultTenantID, MeetingID: "m",
		RoomID: res.Meeting.RoomID, GuestKey: "k", InviteHash: storeInviteFixture(t, st, res.Meeting, "k"), DisplayName: "V", Status: "waiting", KnockedAt: now, SeenAt: now, ExpiresAt: now + 3600000}); err != nil {
		t.Fatal(err)
	}
	if _, err := gs.Admit(ctx, res.Meeting.RoomID, "g1", "host", now, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := gs.BySecret(ctx, "restored-secret", now, time.Hour); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("BySecret after restore: %v", err)
	}
	if _, err := gs.ByID(ctx, "g1", now, time.Hour); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ByID after restore: %v", err)
	}
}

// Restoring a <24h backup must not trust its pre-restore KyIdentity sync timestamp,
// active customer org admission, or cached storage pool grant, while preserving
// tenancy.mode, tenancy.staff_org_id, the default/staff/deleted org states, pool_seq
// fences, and permanent erased_subjects tombstones.
func TestRestoreInvalidatesTenancySyncAndPoolGrants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "restore-tenancy.db")
	st, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		staffOrg    = "00000000-0000-4000-8000-000000000001"
		customerOrg = "00000000-0000-4000-8000-000000000002"
		deletedOrg  = "00000000-0000-4000-8000-000000000003"
	)
	nowSec := strconv.FormatInt(time.Now().Unix(), 10)
	for k, v := range map[string]string{
		store.TenancyModeSettingKey:     "multi",
		store.TenancyStaffOrgSettingKey: staffOrg,
		"tenancy.kyidentity_synced_at":  nowSec,
		"tenancy.full_sync_at":          nowSec,
		"tenancy.orgs_revision":         "42",
		"tenancy.erased_revision":       "7",
		"tenancy.full_orgs_revision":    "35",
		"tenancy.full_erased_revision":  "4",
	} {
		if err := st.Settings().SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []store.TenantDirectoryEntry{
		{TenantID: staffOrg, Revision: 5, Status: store.TenantStatusActive, Enabled: true, Valid: true},
		{TenantID: customerOrg, Revision: 10, Status: store.TenantStatusActive, Enabled: true, Valid: true, Export: true,
			Quotas: store.TenantQuotas{MaxUploadBytes: 4096, MaxPendingUserBytes: 8192}},
		{TenantID: deletedOrg, Revision: 12, Status: store.TenantStatusDeleted, Enabled: false, Valid: true},
	} {
		if _, err := st.Chat().EnsureTenant(ctx, entry.TenantID); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().ApplyTenantDirectory(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	numbered, _, err := st.Chat().NextPoolReports(ctx, []string{customerOrg})
	if err != nil || len(numbered) != 1 {
		t.Fatal(numbered, err)
	}
	seq, at := numbered[0].Seq, numbered[0].AtMs
	if _, busy, err := st.Chat().SetPoolGrants(ctx, []store.PoolGrant{{TenantID: customerOrg, Seq: seq, ReportedBytes: 128, CeilingBytes: 1 << 20, ExpiresAtMs: at + (10 * time.Minute).Milliseconds(), NumberedAtMs: at}}); err != nil || len(busy) > 0 {
		t.Fatal(busy, err)
	}
	if err := st.Chat().RememberErasedSubject(ctx, "sub-erased-before-backup", customerOrg); err != nil {
		t.Fatal(err)
	}

	// Idempotent across repeated offline runs.
	for range 2 {
		if err := st.InvalidateRestoredGrants(ctx); err != nil {
			t.Fatal(err)
		}
	}

	for _, key := range []string{
		"tenancy.kyidentity_synced_at",
		"tenancy.full_sync_at",
		"tenancy.orgs_revision",
		"tenancy.erased_revision",
		"tenancy.full_orgs_revision",
		"tenancy.full_erased_revision",
	} {
		if v, err := st.Settings().GetSetting(ctx, key); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("setting %s survived restore: %q %v", key, v, err)
		}
	}
	if mode, err := st.Settings().GetSetting(ctx, store.TenancyModeSettingKey); err != nil || mode != "multi" {
		t.Fatalf("tenancy.mode = %q %v, want multi", mode, err)
	}
	if staff, err := st.Settings().GetSetting(ctx, store.TenancyStaffOrgSettingKey); err != nil || staff != staffOrg {
		t.Fatalf("tenancy.staff_org_id = %q %v, want %s", staff, err, staffOrg)
	}

	for _, tc := range []struct {
		id   string
		want string
	}{
		{staffOrg, store.TenantStatusActive},
		{customerOrg, store.TenantStatusSuspended},
		{deletedOrg, store.TenantStatusDeleted},
	} {
		got, err := st.Chat().GetTenant(ctx, tc.id)
		if err != nil {
			t.Fatalf("GetTenant(%s): %v", tc.id, err)
		}
		if got.Status != tc.want {
			t.Fatalf("tenant %s status = %q, want %q", tc.id, got.Status, tc.want)
		}
		if got.ExportOpen {
			t.Fatalf("tenant %s is open for export on the backup's word", tc.id)
		}
	}

	// Stale customer org cannot reserve attachment quota before fresh sync, and its cached
	// pool grant is cleared independently of tenant status.
	if _, err := st.Chat().ReserveAttachmentQuota(ctx, customerOrg, "u1", 64, store.AttachmentQuotaLimits{Pool: true, ActiveUploader: true}, time.Minute); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("ReserveAttachmentQuota(ActiveUploader) on stale org = %v, want ErrForbidden", err)
	}
	if _, err := st.Chat().ReserveAttachmentQuota(ctx, customerOrg, "u1", 64, store.AttachmentQuotaLimits{Pool: true}, time.Minute); !errors.Is(err, store.ErrPoolUnavailable) {
		t.Fatalf("ReserveAttachmentQuota(Pool) on stale org = %v, want ErrPoolUnavailable", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var defaultStatus string
	if err := db.QueryRow(`SELECT status FROM tenants WHERE id = ?`, store.DefaultTenantID).Scan(&defaultStatus); err != nil {
		t.Fatal(err)
	}
	if defaultStatus != store.TenantStatusActive {
		t.Fatalf("default tenant stored status = %q, want active", defaultStatus)
	}
	var poolSeq int64
	var ceiling, expires, answered, reported sql.NullInt64
	if err := db.QueryRow(`SELECT pool_seq, pool_ceiling_bytes, pool_expires_at, pool_answered_at, pool_reported_bytes FROM tenants WHERE id = ?`, customerOrg).
		Scan(&poolSeq, &ceiling, &expires, &answered, &reported); err != nil {
		t.Fatal(err)
	}
	if poolSeq != seq {
		t.Fatalf("pool_seq = %d, want preserved %d", poolSeq, seq)
	}
	if ceiling.Valid || expires.Valid || answered.Valid || reported.Valid {
		t.Fatalf("cached pool grant survived restore: ceiling=%v expires=%v answered=%v reported=%v", ceiling, expires, answered, reported)
	}

	// Permanent erasure tombstone must remain intact and continue blocking re-provisioning.
	var erased int
	if err := db.QueryRow(`SELECT COUNT(*) FROM erased_subjects WHERE subject = ? AND org_id = ?`, "sub-erased-before-backup", customerOrg).Scan(&erased); err != nil {
		t.Fatal(err)
	}
	if erased != 1 {
		t.Fatalf("erased_subjects count = %d, want 1", erased)
	}
	if err := st.Users().CreateUser(ctx, &store.User{
		ID: "usr_revive", Username: "revive", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-erased-before-backup", OrgID: customerOrg,
	}); !errors.Is(err, store.ErrSubjectErased) {
		t.Fatalf("CreateUser for erased subject after restore = %v, want ErrSubjectErased", err)
	}
}

// After a restore the next device list of a person, and of a bot, gets a number above every one the
// lost lists can have had. The person's list stays, for their devices to sign again; the bot's goes.
func TestRestoreNumbersDeviceListsPastLostOnes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	k, now := st.E2EE(), time.Now()
	const org = "00000000-0000-4000-8000-0000000000e7"
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	for _, u := range []*store.User{
		{ID: "usr_rl", Username: "rl", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-rl", OrgID: org},
		{ID: "bot_rl_a", Username: "bot-rl-a", Role: "bot", Status: "active", SSOProvider: "bot", OrgID: org},
		{ID: "bot_rl_b", Username: "bot-rl-b", Role: "bot", Status: "active", SSOProvider: "bot", OrgID: org},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.PutMasterKey(ctx, master("usr_rl", org, "1"), 0); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"a", "b"} {
		if err := st.Agents().CreateAgent(ctx, &store.Agent{ID: "agt_rl_" + b, UserID: "bot_rl_" + b, Username: "bot-rl-" + b, DisplayName: b,
			OwnerUserID: "usr_rl", TokenHash: "h" + b, TokenState: store.AgentTokenActive, CreatedBy: "admin"}); err != nil {
			t.Fatal(err)
		}
	}
	bot := func(id string, epoch int64) *store.E2EEBotDevices {
		return &store.E2EEBotDevices{TenantID: org, BotUserID: id, OwnerUserID: "usr_rl", OwnerVersion: 1, Epoch: epoch, Devices: `[{"device_id":"DEV1"}]`, Signature: "sig"}
	}
	if err := k.PutBotDevices(ctx, bot("bot_rl_a", 1), 0, okProof); err != nil {
		t.Fatal(err)
	}
	if r, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 0, 0, "d1", now, time.Minute, okProof); err != nil || r.Epoch != 1 {
		t.Fatalf("first reservation = %+v, %v", r, err)
	}
	if err := k.PutDeviceList(ctx, org, "usr_rl", 1, 0, 1, `["D1"]`, "d1", "list-sig", at(now), okProof); err != nil {
		t.Fatal(err)
	}
	// Held by a device when the backup was made.
	if _, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 1, 0, "held", now, time.Minute, okProof); err != nil {
		t.Fatal(err)
	}
	if at, err := k.RestoredAt(ctx); err != nil || at != 0 {
		t.Fatalf("restored at %d, %v; want never", at, err)
	}
	if _, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 1, 5, "held", now, time.Minute, okProof); !errors.Is(err, store.ErrE2EENumber) {
		t.Fatalf("a number seen without a restore = %v; want refused", err)
	}

	var before int64
	for range 2 { // a second restore goes on above the first
		if err := st.InvalidateRestoredGrants(ctx); err != nil {
			t.Fatal(err)
		}
		if at, err := k.RestoredAt(ctx); err != nil || at < now.UnixMilli() {
			t.Fatalf("restored at %d, %v", at, err)
		}
		m, err := k.GetMasterKey(ctx, "usr_rl")
		if err != nil || m.DeviceList != `["D1"]` {
			t.Fatalf("the restored list = %+v, %v; want it kept", m, err)
		}
		r, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, m.DeviceListEpoch, 0, "d2"+strconv.FormatInt(before, 10), now, time.Minute, okProof)
		restored, _ := k.RestoredAt(ctx)
		if err != nil || r.Epoch <= restored/1000 || r.Epoch <= before {
			t.Fatalf("next list = %+v, %v; want above %d and %d", r, err, restored/1000, before)
		}
		before = r.Epoch
		bots, err := k.ListBotDevices(ctx, org, []string{"bot_rl_a", "bot_rl_b"})
		if err != nil || len(bots) != 2 {
			t.Fatalf("bot lists = %+v, %v; want one each", bots, err)
		}
		for _, b := range bots {
			if b.Epoch < now.Unix() || b.Devices != "[]" || b.Signature != "" || b.OwnerUserID != "usr_rl" || b.OwnerVersion != 1 {
				t.Errorf("bot list = %+v; want an empty one at a new number", b)
			}
			if err := k.PutBotDevices(ctx, bot(b.BotUserID, 1), 0, okProof); !errors.Is(err, store.ErrE2EEVersion) {
				t.Errorf("a first list for %s = %v; want refused", b.BotUserID, err)
			}
		}
	}
	// The first list of an identity made after a restore lies above it too, also at a second one.
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_rl2", Username: "rl2", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-rl2", OrgID: org}); err != nil {
		t.Fatal(err)
	}
	if err := k.PutMasterKey(ctx, master("usr_rl2", org, "2"), 0); err != nil {
		t.Fatal(err)
	}
	restored, _ := k.RestoredAt(ctx)
	if r, err := k.ReserveDeviceList(ctx, org, "usr_rl2", 1, 0, 0, "n1", now, time.Minute, okProof); err != nil || r.Epoch <= restored/1000 {
		t.Fatalf("first list after a restore = %+v, %v; want above %d", r, err, restored/1000)
	}
	// Two devices sign a new list at the same moment, through whichever server: one gets the number,
	// the other hears that the list is held, and gets a higher one when the first never signs.
	grants := make([]store.E2EEReservation, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	late := now.Add(2 * time.Minute)
	for i := range grants {
		wg.Go(func() {
			grants[i], errs[i] = k.ReserveDeviceList(ctx, org, "usr_rl", 1, 1, 0, "device-"+strconv.Itoa(i), late, time.Minute, okProof)
		})
	}
	wg.Wait()
	won := 0
	if errs[0] != nil {
		won = 1
	}
	if errs[won] != nil || grants[won].Epoch <= before || !errors.Is(errs[1-won], store.ErrE2EEVersion) || grants[1-won].Epoch != 0 {
		t.Fatalf("two devices at once = %+v, %v; want one grant", grants, errs)
	}
	if r, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 1, 0, "device-"+strconv.Itoa(1-won), late.Add(2*time.Minute), time.Minute, okProof); err != nil || r.Epoch <= grants[won].Epoch {
		t.Fatalf("after the first lapsed = %+v, %v; want above %d", r, err, grants[won].Epoch)
	}
	// A device that has seen a higher number than this database knows gets the next after that one, and
	// the same one again for the same list, up to a limit past the restore.
	restored, _ = k.RestoredAt(ctx)
	seen := restored/1000 + store.E2EEMaxAheadOfRestore
	if _, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 1, seen+1, "above", late.Add(4*time.Minute), time.Minute, okProof); !errors.Is(err, store.ErrE2EENumber) {
		t.Fatalf("too far above = %v", err)
	}
	at4 := late.Add(4 * time.Minute)
	for _, above := range []int64{seen - 5, seen - 5, seen, seen} { // a higher one counts for the same list too
		if r, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 1, above, "above", at4, time.Minute, okProof); err != nil || r.Epoch != above+1 {
			t.Fatalf("above %d = %+v, %v", above, r, err)
		}
	}
	if err := k.PutDeviceList(ctx, org, "usr_rl", 1, 1, seen+1, `["D1","D2"]`, "above", "list-sig", at(at4), okProof); err != nil {
		t.Fatal(err)
	}
	if m, err := k.GetMasterKey(ctx, "usr_rl"); err != nil || m.DeviceListEpoch != seen+1 {
		t.Fatalf("stored list = %+v, %v", m, err)
	}
	if err := k.PutBotDevices(ctx, bot("bot_rl_b", before+10), 0, okProof); !errors.Is(err, store.ErrE2EEVersion) {
		t.Fatalf("a list that ignores the number = %v", err)
	}
	// A list that an earlier identity of the owner signed is none for the present one.
	if err := k.PutMasterKey(ctx, master("usr_rl", org, "3"), 1); err != nil {
		t.Fatal(err)
	}
	if err := st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	restored, _ = k.RestoredAt(ctx)
	bots, err := k.ListBotDevices(ctx, org, []string{"bot_rl_a", "bot_rl_b"})
	if err != nil || len(bots) != 2 || bots[0].OwnerVersion != 2 || bots[1].OwnerVersion != 2 || bots[0].Epoch != restored/1000 {
		t.Fatalf("bot lists after the owner's reset = %+v, %v", bots, err)
	}
}
