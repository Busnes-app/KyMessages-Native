package store

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A removal by someone else queues the retirement of every room the departing member was handed
// a token for in the membership removal's own transaction: if the record cannot be read the
// removal fails and the membership stays; once it can, both rooms and their blocks are queued.
func TestRemoveRoomMemberRetiringCallsIsAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	// The removing moderator: the room's owner, an active account.
	if err := s.Users().CreateUser(ctx, &User{ID: "host", Username: "host", Role: "user", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	room := &Room{TenantID: DefaultTenantID, Kind: RoomKindChannel, Name: "standup", CreatedBy: "host"}
	if err := chat.CreateRoom(ctx, room, []string{"host", "gone"}); err != nil {
		t.Fatal(err)
	}
	for _, lk := range []string{"ky_call_x_e2", "ky_call_x_e4"} {
		if err := chat.RecordCallIssuedRoom(ctx, CallIssuedRoom{TenantID: DefaultTenantID, LiveKitRoom: lk, RoomID: room.ID, CallID: "call_x"}, []string{"gone"}); err != nil {
			t.Fatal(err)
		}
	}

	// The record cannot be read: nothing is removed.
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE call_issued_rooms RENAME TO call_issued_rooms_off`); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.RemoveRoomMemberRetiringCalls(ctx, DefaultTenantID, room.ID, "host", "gone"); err == nil {
		t.Fatal("a removal that could not read the issued-room record succeeded")
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE call_issued_rooms_off RENAME TO call_issued_rooms`); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.GetRoomMember(ctx, DefaultTenantID, room.ID, "gone"); err != nil {
		t.Fatalf("the failed removal took the membership: %v", err)
	}
	if pending, err := chat.PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("the failed removal queued %+v, %v", pending, err)
	}

	// It can: the membership goes and both rooms are queued with their blocks, in one commit.
	if _, err := chat.RemoveRoomMemberRetiringCalls(ctx, DefaultTenantID, room.ID, "host", "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.GetRoomMember(ctx, DefaultTenantID, room.ID, "gone"); err == nil {
		t.Fatal("the removal kept the membership")
	}
	pending, err := chat.PendingCallEvictions(ctx, "", "", 200)
	if err != nil || len(pending) != 2 {
		t.Fatalf("queued retirements %+v, %v; want both rooms", pending, err)
	}
	if blocked, err := chat.CallRemovalsPending(ctx, DefaultTenantID, room.ID, []string{"gone", "host"}); err != nil || !blocked["gone"] || blocked["host"] {
		t.Fatalf("blocks %v, %v; want only gone blocked", blocked, err)
	}

	// A self-leave queues nothing; a revocation queues every room the user was handed.
	if err := chat.RecordCallIssuedRoom(ctx, CallIssuedRoom{TenantID: DefaultTenantID, LiveKitRoom: "ky_call_x_e6", RoomID: room.ID, CallID: "call_x"}, []string{"host"}); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.RemoveRoomMemberWithBots(ctx, DefaultTenantID, room.ID, "host"); err != nil {
		t.Fatal(err)
	}
	if pending, err := chat.PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 2 {
		t.Fatalf("a self-leave queued work: %+v, %v", pending, err)
	}
	if err := chat.QueueUserCallRemovals(ctx, "host"); err != nil {
		t.Fatal(err)
	}
	if pending, err := chat.PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 3 {
		t.Fatalf("a revocation's queue: %+v, %v; want three rooms", pending, err)
	}
}

// Erasure deletes the token record of each room the user was handed a token for, but the room
// stays queued on the server that issued it: no other server's answer clears it.
func TestErasedUsersRoomsKeepTheirServer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	if err := s.Users().CreateUser(ctx, &User{ID: "gone", Username: "gone", Role: "user", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	const old, other = "https://old.example", "https://new.example"
	for _, lk := range []string{"ky_call_e_e2", "ky_call_e_e4"} {
		if err := chat.RecordCallIssuedRoom(ctx, CallIssuedRoom{TenantID: DefaultTenantID, LiveKitRoom: lk, RoomID: "room", CallID: "call_e", Server: old}, []string{"gone"}); err != nil {
			t.Fatal(err)
		}
	}
	// One of them was queued already, before the server was known on the queue row.
	if err := chat.QueueCallEviction(ctx, CallEviction{TenantID: DefaultTenantID, LiveKitRoom: "ky_call_e_e2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.EraseUser(ctx, DefaultTenantID, &User{ID: "gone"}); err != nil {
		t.Fatal(err)
	}
	if issued, err := chat.CallIssuedRooms(ctx, "gone"); err != nil || len(issued) != 0 {
		t.Fatalf("records after erasure: %+v %v", issued, err)
	}
	if q, err := chat.PendingCallEvictionsOn(ctx, other, "", "", 200); err != nil || len(q.Work) != 0 || q.Held() != 2 {
		t.Fatalf("on another server: work %+v held %d %v", q.Work, q.Held(), err)
	}
	if q, err := chat.PendingCallEvictionsOn(ctx, old, "", "", 200); err != nil || len(q.Work) != 2 || q.Held() != 0 {
		t.Fatalf("on the issuing server: work %+v held %d %v", q.Work, q.Held(), err)
	}
	if q, err := chat.PendingCallEvictionsOn(ctx, "", "", "", 200); err != nil || len(q.Work) != 0 || q.Held() != 2 {
		t.Fatalf("without LiveKit: work %+v held %d %v", q.Work, q.Held(), err)
	}
}

// Migration 86 only adds columns with defaults: the statements the version before it runs on
// these tables (copied from it) still work, so it can keep running against the new schema, and
// what it writes reads as "no server recorded", which stays unknown.
func TestCallServerColumnsKeepTheOlderVersionWorking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO call_issued_rooms(tenant_id,livekit_room,user_id,room_id,call_id) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, []any{DefaultTenantID, "ky_old_e2", "u1", "room", "call_old"}},
		{`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, []any{DefaultTenantID, "ky_old_e2", "", "u1"}},
		{`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id)
 SELECT DISTINCT tenant_id,livekit_room,'','' FROM call_issued_rooms WHERE livekit_room<>''
 ON CONFLICT DO NOTHING`, nil},
		{`SELECT tenant_id,livekit_room,room_id,call_id FROM call_issued_rooms WHERE user_id=? ORDER BY tenant_id,livekit_room`, []any{"u1"}},
		{`SELECT p.tenant_id,p.livekit_room,p.peer_id,p.user_id FROM pending_call_evictions p WHERE NOT p.peer_id LIKE 'removal:%' ORDER BY random() LIMIT ?`, []any{200}},
		{`DELETE FROM pending_call_evictions WHERE tenant_id=? AND livekit_room=? AND (peer_id='' OR peer_id LIKE 'removal:%')`, []any{DefaultTenantID, "ky_old_e9"}},
	} {
		if _, err := s.db.ExecContext(ctx, s.rebind(q.sql), q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	issued, err := chat.CallIssuedRooms(ctx, "u1")
	if err != nil || len(issued) != 1 || issued[0].Server != "" {
		t.Fatalf("older version's record: %+v %v", issued, err)
	}
	// A start queues it and leaves its server unknown: nothing guesses it.
	if _, err := chat.EndOrphanedCallSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if issued, err := chat.CallIssuedRooms(ctx, "u1"); err != nil || len(issued) != 1 || issued[0].Server != "" {
		t.Fatalf("after a start: %+v %v", issued, err)
	}
}

// forget-call-server drops exactly one set: the rooms on the server it names (a room's block
// row goes with it even when only the room's other rows name the server), or with Unrecorded
// those whose server nobody knows. The other sets stay.
func TestForgetCallRoomsDropsOnlyTheNamedSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	const a, b = "https://a.example", "https://b.example"
	for lk, server := range map[string]string{"ky_a_e2": a, "ky_b_e2": b, "ky_u_e2": ""} {
		if err := chat.RecordCallIssuedRoom(ctx, CallIssuedRoom{TenantID: DefaultTenantID, LiveKitRoom: lk, RoomID: "room", CallID: "c", Server: server}, []string{"u_" + lk[3:4]}); err != nil {
			t.Fatal(err)
		}
		// A removal's room row and block row: written without a server, as QueueCallRemoval does.
		if err := chat.QueueCallRemoval(ctx, CallEviction{TenantID: DefaultTenantID, LiveKitRoom: lk, UserID: "removed_" + lk[3:4]}, "room"); err != nil {
			t.Fatal(err)
		}
	}
	// A room only the queue names, with its server on the room row only (as an erasure leaves it)
	// and a block row without one.
	if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server) VALUES(?,?,?,?,?),(?,?,?,?,?)`),
		DefaultTenantID, "ky_a_e4", "", "", a, DefaultTenantID, "ky_a_e4", CallRemovalMarker("room", "removed_x"), "removed_x", ""); err != nil {
		t.Fatal(err)
	}
	lease := holdLease(t, s, "single_instance", "forget")
	rows := func() map[string]int {
		t.Helper()
		out := map[string]int{}
		for _, q := range []string{`SELECT livekit_room FROM pending_call_evictions`, `SELECT livekit_room FROM call_issued_rooms`} {
			r, err := s.db.QueryContext(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for r.Next() {
				var lk string
				if err := r.Scan(&lk); err != nil {
					t.Fatal(err)
				}
				out[lk]++
			}
			if err := errors.Join(r.Err(), r.Close()); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	before := rows()

	if n, err := chat.ForgetCallRooms(ctx, CallRoomSet{Server: a}, lease, "test", false); err != nil || n.Rooms != 2 || n.People != 3 {
		t.Fatalf("count on A: %+v %v", n, err)
	}
	if got := rows(); !maps.Equal(got, before) {
		t.Fatalf("a count changed rows: %v, was %v", got, before)
	}
	if n, err := chat.ForgetCallRooms(ctx, CallRoomSet{Server: a}, lease, "test", true); err != nil || n.Rooms != 2 {
		t.Fatalf("forget A: %+v %v", n, err)
	}
	got := rows()
	if got["ky_a_e2"] != 0 || got["ky_a_e4"] != 0 || got["ky_b_e2"] != before["ky_b_e2"] || got["ky_u_e2"] != before["ky_u_e2"] {
		t.Fatalf("after forgetting A: %v, was %v", got, before)
	}
	if n, err := chat.ForgetCallRooms(ctx, CallRoomSet{Unrecorded: true}, lease, "test", true); err != nil || n.Rooms != 1 || n.People != 2 {
		t.Fatalf("forget unrecorded: %+v %v", n, err)
	}
	got = rows()
	if got["ky_u_e2"] != 0 || got["ky_b_e2"] != before["ky_b_e2"] {
		t.Fatalf("after forgetting the unrecorded rooms: %v, was %v", got, before)
	}
	if _, err := chat.ForgetCallRooms(ctx, CallRoomSet{Server: b, Unrecorded: true}, lease, "test", true); err != ErrInvalidInput {
		t.Fatalf("both sets: %v", err)
	}
	if _, err := chat.ForgetCallRooms(ctx, CallRoomSet{}, lease, "test", true); err != ErrInvalidInput {
		t.Fatalf("no set: %v", err)
	}
}

// The forget's transaction renews the single_instance lease first and stops if another holder
// has it: an instance that started after the command checked finds nothing dropped under it.
func TestForgetCallRoomsChecksTheLeaseInItsTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	const a = "https://a.example"
	if err := chat.RecordCallIssuedRoom(ctx, CallIssuedRoom{TenantID: DefaultTenantID, LiveKitRoom: "ky_a_e2", RoomID: "room", CallID: "c", Server: a}, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	lease := holdLease(t, s, "single_instance", "forget")
	// The command's lease lapses and an instance takes it.
	if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE job_leases SET expires_at=0 WHERE name=?`), "single_instance"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AcquireLease(ctx, "single_instance", "instance", time.Minute); err != nil || !ok {
		t.Fatalf("instance lease: %v %v", ok, err)
	}
	if _, err := chat.ForgetCallRooms(ctx, CallRoomSet{Server: a}, lease, "test", true); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("forget under another holder: %v", err)
	}
	if issued, err := chat.CallIssuedRooms(ctx, "u1"); err != nil || len(issued) != 1 {
		t.Fatalf("records after the refused forget: %+v %v", issued, err)
	}
	// A lapsed lease nobody took is not held either.
	if _, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM job_leases WHERE name=?`), "single_instance"); err != nil {
		t.Fatal(err)
	}
	if _, err := chat.ForgetCallRooms(ctx, CallRoomSet{Server: a}, lease, "test", true); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("forget without the lease: %v", err)
	}
}

// A room whose server nobody knows is tried on the configured server; a "not found" defers it
// by a pause that doubles (1 min, 2 min, …, at most a day) and never clears it.
func TestUnrecordedCallRoomRetriesWithAGrowingPause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	const server = "https://b.example"
	e := CallEviction{TenantID: DefaultTenantID, LiveKitRoom: "ky_u_e2"}
	if err := chat.QueueCallEviction(ctx, e); err != nil {
		t.Fatal(err)
	}
	pause := func() time.Duration {
		t.Helper()
		var retryAt, now int64
		if err := s.db.QueryRowContext(ctx, `SELECT retry_at, `+s.dbNowMillis()+` FROM pending_call_evictions`).Scan(&retryAt, &now); err != nil {
			t.Fatal(err)
		}
		return time.Duration(retryAt-now) * time.Millisecond
	}
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		q, err := chat.PendingCallEvictionsOn(ctx, server, "", "", 200)
		if err != nil || len(q.Work) != 1 || q.Work[0].Server != "" || q.Unrecorded != 0 {
			t.Fatalf("try %d: %+v %v", i, q, err)
		}
		if err := chat.DeferUnrecordedCallRoom(ctx, q.Work[0]); err != nil {
			t.Fatal(err)
		}
		if q, err := chat.PendingCallEvictionsOn(ctx, server, "", "", 200); err != nil || len(q.Work) != 0 || q.Unrecorded != 1 {
			t.Fatalf("deferred %d: %+v %v", i, q, err)
		}
		if got := pause(); got < want-5*time.Second || got > want {
			t.Fatalf("pause %d = %s, want %s", i, got, want)
		}
		// The pause passes.
		if _, err := s.db.ExecContext(ctx, `UPDATE pending_call_evictions SET retry_at=0`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE pending_call_evictions SET retries=30`); err != nil {
		t.Fatal(err)
	}
	if err := chat.DeferUnrecordedCallRoom(ctx, e); err != nil {
		t.Fatal(err)
	}
	if got := pause(); got < 24*time.Hour-5*time.Second || got > 24*time.Hour {
		t.Fatalf("longest pause = %s, want a day", got)
	}
	// Without LiveKit every one waits.
	if q, err := chat.PendingCallEvictionsOn(ctx, "", "", "", 200); err != nil || len(q.Work) != 0 || q.Unrecorded != 1 {
		t.Fatalf("without LiveKit: %+v %v", q, err)
	}
}

// holdLease takes a job lease for the test and names it for ForgetCallRooms.
func holdLease(t *testing.T, s *SQLStore, name, holder string) LeaseHold {
	t.Helper()
	if ok, err := s.AcquireLease(context.Background(), name, holder, time.Minute); err != nil || !ok {
		t.Fatalf("lease: %v %v", ok, err)
	}
	return LeaseHold{Name: name, Holder: holder, TTL: time.Minute}
}

// A drain for some chat rooms sees only the queued rooms of their calls: rooms recorded for
// them, and rooms named for one of their call sessions, of any epoch (or none), never a room
// whose name only starts like one, nor another chat room's.
func TestPendingCallEvictionsOfChatRooms(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	if err := s.Users().CreateUser(ctx, &User{ID: "host", Username: "host", Role: "user", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	rooms := map[string]*Room{}
	for _, name := range []string{"a", "b"} {
		rooms[name] = &Room{TenantID: DefaultTenantID, Kind: RoomKindChannel, Name: name, CreatedBy: "host"}
		if err := chat.CreateRoom(ctx, rooms[name], []string{"host"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO call_sessions(id,tenant_id,room_id,mode,epoch,started_by,started_at) VALUES(?,?,?,'sfu_livekit',3,'host',1)`), "call_"+name, DefaultTenantID, rooms[name].ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := chat.RecordCallIssuedRoom(ctx, CallIssuedRoom{TenantID: DefaultTenantID, LiveKitRoom: "ky_recorded", RoomID: rooms["a"].ID, CallID: "call_r"}, []string{"host"}); err != nil {
		t.Fatal(err)
	}
	for _, lk := range []string{"ky_call_a", "ky_call_a_e1", "ky_call_a_e3", "ky_recorded", "ky_call_ab_e1", "ky_call_b_e2", "ky_unknown"} {
		if err := chat.QueueCallEviction(ctx, CallEviction{TenantID: DefaultTenantID, LiveKitRoom: lk}); err != nil {
			t.Fatal(err)
		}
	}
	const server = "https://lk.example"
	for _, tc := range []struct {
		rooms []string
		want  []string
	}{
		{[]string{rooms["a"].ID}, []string{"ky_call_a", "ky_call_a_e1", "ky_call_a_e3", "ky_recorded"}},
		{[]string{rooms["b"].ID}, []string{"ky_call_b_e2"}},
		{[]string{rooms["a"].ID, rooms["b"].ID}, []string{"ky_call_a", "ky_call_a_e1", "ky_call_a_e3", "ky_recorded", "ky_call_b_e2"}},
	} {
		q, err := chat.PendingCallEvictionsOn(ctx, server, DefaultTenantID, "", 200, tc.rooms...)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, e := range q.Work {
			got[e.LiveKitRoom] = true
		}
		want := map[string]bool{}
		for _, lk := range tc.want {
			want[lk] = true
		}
		if !maps.Equal(got, want) {
			t.Fatalf("rooms %v: work %v, want %v", tc.rooms, got, want)
		}
		// Not yet tried, so none waits; deferred, the same rows count as held, and only those.
		db := s.db
		if _, err := db.ExecContext(ctx, `UPDATE pending_call_evictions SET retry_at=`+s.dbNowMillis()+`+600000`); err != nil {
			t.Fatal(err)
		}
		if q, err := chat.PendingCallEvictionsOn(ctx, server, DefaultTenantID, "", 200, tc.rooms...); err != nil || len(q.Work) != 0 || q.Held() != len(tc.want) {
			t.Fatalf("rooms %v deferred: work %+v held %d %v, want %d held", tc.rooms, q.Work, q.Held(), err, len(tc.want))
		}
		if _, err := db.ExecContext(ctx, `UPDATE pending_call_evictions SET retry_at=0`); err != nil {
			t.Fatal(err)
		}
	}
}
