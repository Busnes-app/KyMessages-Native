package store

import (
	"context"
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
	if q, err := chat.PendingCallEvictionsOn(ctx, other, "", "", 200, time.Hour); err != nil || len(q.Work) != 0 || q.Held != 2 {
		t.Fatalf("on another server: work %+v held %d %v", q.Work, q.Held, err)
	}
	if q, err := chat.PendingCallEvictionsOn(ctx, old, "", "", 200, time.Hour); err != nil || len(q.Work) != 2 || q.Held != 0 {
		t.Fatalf("on the issuing server: work %+v held %d %v", q.Work, q.Held, err)
	}
	if q, err := chat.PendingCallEvictionsOn(ctx, "", "", "", 200, time.Hour); err != nil || len(q.Work) != 0 || q.Held != 2 {
		t.Fatalf("without LiveKit: work %+v held %d %v", q.Work, q.Held, err)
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

// With LiveKit off no start stamps the rooms an older version recorded without a server: the
// operator's forget names the server they were on, and only with unrecorded do they count.
func TestForgetCallServerTakesUnrecordedRoomsOnlyWhenAsked(t *testing.T) {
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
	if err := chat.RecordCallIssuedRoom(ctx, CallIssuedRoom{TenantID: DefaultTenantID, LiveKitRoom: "ky_old_e2", RoomID: "room", CallID: "c"}, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	if err := chat.QueueCallEviction(ctx, CallEviction{TenantID: DefaultTenantID, LiveKitRoom: "ky_never_e2"}); err != nil {
		t.Fatal(err)
	}
	const old = "https://old.example"
	if n, err := chat.ForgetCallServer(ctx, old, "test", true, false); err != nil || n.Rooms != 0 {
		t.Fatalf("without unrecorded: %+v %v", n, err)
	}
	if n, err := chat.ForgetCallServer(ctx, old, "test", true, true); err != nil || n.Rooms != 2 || n.People != 1 {
		t.Fatalf("with unrecorded: %+v %v", n, err)
	}
	if q, err := chat.PendingCallEvictionsOn(ctx, "", "", "", 200, time.Hour); err != nil || len(q.Work) != 0 || q.Held != 0 {
		t.Fatalf("left: %+v %d %v", q.Work, q.Held, err)
	}
}
