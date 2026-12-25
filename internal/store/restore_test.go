package store_test

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"strconv"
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
	inRoom := room.ID // the room the IDs are said to be from
	states := func(userID string, ids ...string) map[string]store.MessageState {
		t.Helper()
		out := map[string]store.MessageState{}
		var rooms []string
		for range ids {
			if inRoom != "" {
				rooms = append(rooms, inRoom)
			}
		}
		list, err := chat.MessageStates(ctx, store.DefaultTenantID, userID, ids, rooms)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			out[s.ID] = s
		}
		return out
	}
	// Messages of a room u is not in, one of them in another organization.
	const otherOrg = "00000000-0000-4000-8000-0000000000e6"
	if _, err := chat.EnsureTenant(ctx, otherOrg); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().CreateUser(ctx, &store.User{ID: "x", Username: "x", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-x", OrgID: otherOrg}); err != nil {
		t.Fatal(err)
	}
	var foreign []string
	for _, r := range []*store.Room{{TenantID: otherOrg, Kind: store.RoomKindChannel, Name: "theirs", CreatedBy: "x"}, {Kind: store.RoomKindChannel, Name: "hidden", CreatedBy: "v"}} {
		if err := chat.CreateRoom(ctx, r, []string{r.CreatedBy}); err != nil {
			t.Fatal(err)
		}
		m, _, err := chat.CreateMessage(ctx, store.CreateMessageParams{TenantID: r.TenantID, RoomID: r.ID, SenderID: r.CreatedBy, SenderName: "x", Body: "foreign", Encoding: store.MessageEncodingPlainV1})
		if err != nil {
			t.Fatal(err)
		}
		foreign = append(foreign, m.ID)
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
	if len(got) != 4 || got[lost] != (store.MessageState{ID: lost, RoomID: room.ID, Lost: true}) || !got[deleted.ID].Deleted || got[deleted.ID].Lost || got[kept.ID].Lost || got[next.ID].Lost {
		t.Errorf("states = %+v; want only %s lost", got, lost)
	}
	// One that is stored in a room u is not in reads as one that is stored nowhere, and each ID counts once.
	for _, f := range foreign {
		if got := states("u", f, f, lost); len(got) != 2 || got[f] != (store.MessageState{ID: f, RoomID: room.ID, Lost: true}) {
			t.Errorf("states of a foreign message = %+v; want the same as of one stored nowhere", got)
		}
	}
	if list, err := chat.MessageStates(ctx, store.DefaultTenantID, "u", []string{lost, lost}, []string{room.ID, room.ID}); err != nil || len(list) != 1 {
		t.Errorf("one ID asked twice = %+v, %v; want one answer", list, err)
	}
	// Whoever is not in the room learns nothing, and whoever names none hears of no lost one.
	if got := states("v", kept.ID, next.ID, lost); len(got) != 0 {
		t.Errorf("another person's states = %+v", got)
	}
	inRoom = ""
	if got := states("u", kept.ID, lost); len(got) != 1 {
		t.Errorf("states without rooms = %+v", got)
	}
	inRoom = room.ID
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

// After a restore the next device list of a person, and of a bot, gets a number that no lost list can
// have. The person's list stays; the bot's goes.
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
	if r, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 0, "d1", now, time.Minute, okProof); err != nil || r.Epoch != 1 {
		t.Fatalf("first reservation = %+v, %v", r, err)
	}
	if err := k.PutDeviceList(ctx, org, "usr_rl", 1, 0, 1, `["D1"]`, "d1", "list-sig", at(now), okProof); err != nil {
		t.Fatal(err)
	}
	// Held by a device when the backup was made.
	if _, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 1, "held", now, time.Minute, okProof); err != nil {
		t.Fatal(err)
	}
	if n, err := k.LastRestore(ctx); err != nil || n != 0 {
		t.Fatalf("last restore %d, %v; want none", n, err)
	}

	before, restore := int64(0), int64(0)
	botBefore := map[string]int64{}
	for i := range 10 { // without a signature in between, the numbers go on only a little
		if err := st.InvalidateRestoredGrants(ctx); err != nil {
			t.Fatal(err)
		}
		if n, err := k.LastRestore(ctx); err != nil || n <= restore {
			t.Fatalf("restore %d after %d, %v", n, restore, err)
		} else {
			restore = n
		}
		m, err := k.GetMasterKey(ctx, "usr_rl")
		if err != nil || m.DeviceList != `["D1"]` || m.DeviceListEpoch != 1 || m.DeviceListSignature != "list-sig" {
			t.Fatalf("the restored list = %+v, %v; want it unchanged", m, err)
		}
		r, err := k.ReserveDeviceList(ctx, org, "usr_rl", 1, 1, "d2"+strconv.Itoa(i), now, time.Minute, okProof)
		if err != nil || r.Epoch <= before+1000 || i == 0 && r.Epoch < 1002 || r.Epoch > 1_000_002 {
			t.Fatalf("next list = %+v, %v; want well above %d and below a million", r, err, before)
		}
		before = r.Epoch
		bots, err := k.ListBotDevices(ctx, org, []string{"bot_rl_a", "bot_rl_b"})
		if err != nil || len(bots) != 2 {
			t.Fatalf("bot lists = %+v, %v; want one each", bots, err)
		}
		for _, b := range bots {
			if b.Epoch < botBefore[b.BotUserID]+1000 || b.Epoch > 1_000_000 || b.Devices != "[]" || b.Signature != "" || b.OwnerUserID != "usr_rl" || b.OwnerVersion != 1 {
				t.Errorf("bot list = %+v; want an empty one at a new number", b)
			}
			botBefore[b.BotUserID] = b.Epoch
			if err := k.PutBotDevices(ctx, bot(b.BotUserID, 1), 0, okProof); !errors.Is(err, store.ErrE2EEVersion) {
				t.Errorf("a first list for %s = %v; want refused", b.BotUserID, err)
			}
		}
	}

	// A list that an earlier identity of the owner signed is none for the present one.
	if err := k.PutBotDevices(ctx, bot("bot_rl_a", botBefore["bot_rl_a"]+1), botBefore["bot_rl_a"], okProof); err != nil {
		t.Fatal(err)
	}
	if err := k.PutMasterKey(ctx, master("usr_rl", org, "3"), 1); err != nil {
		t.Fatal(err)
	}
	if err := st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	bots, err := k.ListBotDevices(ctx, org, []string{"bot_rl_a", "bot_rl_b"})
	if err != nil || len(bots) != 2 || bots[0].OwnerVersion != 2 || bots[1].OwnerVersion != 2 {
		t.Fatalf("bot lists after the owner's reset = %+v, %v", bots, err)
	}
}

// A device puts back the newest signed list that a restore lost: only above the stored one, only
// with a valid signature, and past another device's reservation.
func TestKeptDeviceListIsPutBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	k, now := st.E2EE(), time.Now()
	const org = "00000000-0000-4000-8000-0000000000e8"
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_kl", Username: "kl", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "sub-kl", OrgID: org}); err != nil {
		t.Fatal(err)
	}
	if err := k.PutMasterKey(ctx, master("usr_kl", org, "1"), 0); err != nil {
		t.Fatal(err)
	}
	if err := st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	held, err := k.ReserveDeviceList(ctx, org, "usr_kl", 1, 0, "held", now, time.Minute, okProof)
	if err != nil {
		t.Fatal(err)
	}
	put := func(epoch int64, list string, proof store.Proof) error {
		return k.PutKeptDeviceList(ctx, org, "usr_kl", 1, epoch, list, "sig-"+strconv.FormatInt(epoch, 10), proof)
	}
	bad := errors.New("bad signature")
	if err := put(12, `["D1","D2"]`, func(string) error { return bad }); !errors.Is(err, bad) {
		t.Fatalf("a list that is not signed = %v", err)
	}
	if err := put(12, `["D1","D2"]`, okProof); err != nil {
		t.Fatal(err)
	}
	for _, epoch := range []int64{11, 12} {
		if err := put(epoch, `["D1"]`, okProof); !errors.Is(err, store.ErrE2EEVersion) {
			t.Fatalf("a list at %d over 12 = %v; want refused", epoch, err)
		}
	}
	if m, err := k.GetMasterKey(ctx, "usr_kl"); err != nil || m.DeviceList != `["D1","D2"]` || m.DeviceListEpoch != 12 || m.DeviceListSignature != "sig-12" {
		t.Fatalf("stored = %+v, %v", m, err)
	}
	if err := k.PutDeviceList(ctx, org, "usr_kl", 1, 0, held.Epoch, `["D9"]`, "held", "sig", at(now), okProof); !errors.Is(err, store.ErrE2EEVersion) {
		t.Fatalf("the list reserved over the older one = %v; want refused", err)
	}
	// The next one still gets a number above every one granted.
	if r, err := k.ReserveDeviceList(ctx, org, "usr_kl", 1, 12, "next", now, time.Minute, okProof); err != nil || r.Epoch <= held.Epoch {
		t.Fatalf("next = %+v, %v; want above %d", r, err, held.Epoch)
	}
	if err := k.PutKeptDeviceList(ctx, org, "usr_kl", 2, 99, `["D1"]`, "sig", okProof); !errors.Is(err, store.ErrE2EEVersion) {
		t.Fatalf("a list of another identity = %v; want refused", err)
	}
}

// A list at the highest number stops nobody's restore, and no number goes above it.
func TestRestoreWithAListAtTheHighestNumber(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	k, now := st.E2EE(), time.Now()
	const highest = 1<<53 - 2 // the API takes less than 2^53-1
	bots := map[string]int64{"bot_top": math.MaxInt64, "bot_high": highest, "bot_near": highest - 5, "bot_low": 7}
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_top", Username: "top", PasswordHash: "h", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := k.PutMasterKey(ctx, master("usr_top", store.DefaultTenantID, "1"), 0); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for id, epoch := range bots {
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Role: "bot", Status: "active", SSOProvider: "bot"}); err != nil {
			t.Fatal(err)
		}
		if err := k.PutBotDevices(ctx, &store.E2EEBotDevices{TenantID: store.DefaultTenantID, BotUserID: id, OwnerUserID: "usr_top", OwnerVersion: 1, Epoch: epoch, Devices: `[]`, Signature: "sig"}, 0, okProof); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := k.PutKeptDeviceList(ctx, store.DefaultTenantID, "usr_top", 1, highest-3, `["D1"]`, "sig", okProof); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := st.InvalidateRestoredGrants(ctx); err != nil {
			t.Fatal(err)
		}
	}
	lists, err := k.ListBotDevices(ctx, store.DefaultTenantID, ids)
	if err != nil || len(lists) != len(bots) {
		t.Fatalf("bot lists = %+v, %v", lists, err)
	}
	for _, l := range lists {
		was := bots[l.BotUserID]
		if l.Signature != "" || l.Epoch < was || l.Epoch > max(was, highest) || l.BotUserID == "bot_low" && l.Epoch < 1007 {
			t.Errorf("%s = %+v; was at %d", l.BotUserID, l, was)
		}
	}
	if r, err := k.ReserveDeviceList(ctx, store.DefaultTenantID, "usr_top", 1, highest-3, "d", now, time.Minute, okProof); err != nil || r.Epoch != highest+1 {
		t.Errorf("the person's next number = %+v, %v; want the one after the highest, which the API refuses", r, err)
	}
}

// Whatever a device puts back, the next number is one that no colleague can have seen: lists between
// the kept one and the newest may be lost, and so are those of an identity the backup did not have.
func TestNoNumberIsGivenOutTwiceAfterARestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	k, now := st.E2EE(), time.Now()
	const user, bot, tenant = "usr_nt", "bot_nt", store.DefaultTenantID
	for _, u := range []*store.User{
		{ID: user, Username: "nt", PasswordHash: "h", Role: "user", Status: "active", SSOProvider: "local"},
		{ID: bot, Username: "bot-nt", Role: "bot", Status: "active", SSOProvider: "bot"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Agents().CreateAgent(ctx, &store.Agent{ID: "agt_nt", UserID: bot, Username: "bot-nt", DisplayName: "nt", OwnerUserID: user, TokenHash: "h", TokenState: store.AgentTokenActive, CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	next := func(version, expected int64, digest string) int64 {
		t.Helper()
		r, err := k.ReserveDeviceList(ctx, tenant, user, version, expected, digest, now, time.Minute, okProof)
		if err != nil {
			t.Fatal(err)
		}
		return r.Epoch
	}
	botEpoch := func(version int64) int64 {
		t.Helper()
		l, err := k.ListBotDevices(ctx, tenant, []string{bot})
		if err != nil || len(l) != 1 || l[0].OwnerVersion != version || l[0].Devices != "[]" || l[0].Signature != "" {
			t.Fatalf("the bot's list = %+v, %v; want an empty one of version %d", l, err, version)
		}
		return l[0].Epoch
	}

	// Without a restore an identity starts at the first number, and its bots with none.
	if err := k.PutMasterKey(ctx, master(user, tenant, "1"), 0); err != nil {
		t.Fatal(err)
	}
	if n := next(1, 0, "a"); n != 1 {
		t.Fatalf("a first list gets number %d; want 1", n)
	}
	if l, err := k.ListBotDevices(ctx, tenant, []string{bot}); err != nil || len(l) != 0 {
		t.Fatalf("bot lists = %+v, %v; want none", l, err)
	}

	// Version 2 was made after the backup, and its device puts it back.
	if err := st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	before := botEpoch(1)
	if err := k.PutMasterKey(ctx, master(user, tenant, "2"), 1); err != nil {
		t.Fatal(err)
	}
	if n := next(2, 0, "b"); n <= 1000 || n > 100_001 {
		t.Errorf("the first list of an identity put back gets number %d; want a jump", n)
	}
	if n := botEpoch(2); n < before+1000 {
		t.Errorf("its bot's number %d; want a jump above %d", n, before)
	}
	// Its list is put back too, and lies above anything granted here. The next lies well above that.
	const kept = 500_000
	if err := k.PutKeptDeviceList(ctx, tenant, user, 2, kept, `["D1"]`, "sig", okProof); err != nil {
		t.Fatal(err)
	}
	first := next(2, kept, "c")
	if first < kept+1000 || first > kept+100_001 {
		t.Errorf("the list after a kept one at %d gets number %d; want a jump", kept, first)
	}

	// The same backup once more: the device puts back an older list than colleagues have seen since.
	if err := st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	granted := next(2, kept, "d")
	older := granted + 10
	if err := k.PutKeptDeviceList(ctx, tenant, user, 2, older, `["D1"]`, "sig", okProof); err != nil {
		t.Fatal(err)
	}
	if n := next(2, older, "e"); n < older+1000 {
		t.Errorf("the list after a kept one at %d gets number %d; want a jump", older, n)
	}
}
