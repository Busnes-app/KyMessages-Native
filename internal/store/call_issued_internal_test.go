package store

import (
	"context"
	"testing"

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
