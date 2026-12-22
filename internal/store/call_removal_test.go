package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Single-mode call removal blocks (call key rotation v2, Q4): one per removed user next to the
// room's retirement, never handed to the drain, cleared with the retirement.
func TestCallRemovalBlocks(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := context.Background()
	chat := st.Chat()
	ev := func(user string) store.CallEviction {
		return store.CallEviction{TenantID: store.DefaultTenantID, LiveKitRoom: "ky_call_a", UserID: user}
	}
	// Two users removed from one room at once: both are blocked, one retirement is queued.
	for _, u := range []string{"u1", "u2"} {
		if err := chat.QueueCallRemoval(ctx, ev(u), "room-1"); err != nil {
			t.Fatal(err)
		}
	}
	blocked, err := chat.CallRemovalsPending(ctx, store.DefaultTenantID, "room-1", []string{"u1", "u2", "u3"})
	if err != nil || !blocked["u1"] || !blocked["u2"] || blocked["u3"] {
		t.Fatalf("blocked %v, %v; want u1 and u2", blocked, err)
	}
	if other, err := chat.CallRemovalsPending(ctx, store.DefaultTenantID, "room-2", []string{"u1"}); err != nil || other["u1"] {
		t.Fatalf("a block for room-1 applies to room-2: %v, %v", other, err)
	}
	pending, err := chat.PendingCallEvictions(ctx, "", "", 200)
	if err != nil || len(pending) != 1 || pending[0].PeerID != "" || pending[0].LiveKitRoom != "ky_call_a" {
		t.Fatalf("drain work %+v, %v; want only the room's retirement", pending, err)
	}
	if err := chat.ClearCallEviction(ctx, store.CallEviction{TenantID: store.DefaultTenantID, LiveKitRoom: "ky_call_a"}); err != nil {
		t.Fatal(err)
	}
	if blocked, err := chat.CallRemovalsPending(ctx, store.DefaultTenantID, "room-1", []string{"u1", "u2"}); err != nil || len(blocked) != 0 {
		t.Fatalf("blocks outlived their retirement: %v, %v", blocked, err)
	}
	if store.IsCallRemovalMarker("peer_x") || !store.IsCallRemovalMarker(store.CallRemovalMarker("room-1", "u1")) || len(store.CallRemovalMarker("room-1", "u1")) > 64 {
		t.Fatal("marker format")
	}
}

// EndOrphanedCallSessions ends every open call session and queues each one's LiveKit room.
func TestEndOrphanedCallSessions(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := context.Background()
	chat := st.Chat()
	room := &store.Room{Kind: store.RoomKindChannel, Name: "standup", CreatedBy: "u1"}
	if err := chat.CreateRoom(ctx, room, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	sfu := &store.CallSession{RoomID: room.ID, Mode: store.CallModeSFULiveKit, LiveKitRoom: "ky_orphan_e3", Epoch: 3, StartedBy: "u1"}
	if err := chat.CreateCallSession(ctx, sfu); err != nil {
		t.Fatal(err)
	}
	n, err := chat.EndOrphanedCallSessions(ctx, "http://lk.test")
	if err != nil || n != 1 {
		t.Fatalf("ended %d, %v; want 1", n, err)
	}
	if _, err := chat.GetActiveCallSession(ctx, store.DefaultTenantID, room.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("orphaned call still active: %v", err)
	}
	pending, err := chat.PendingCallEvictions(ctx, "", "", 200)
	if err != nil || len(pending) != 1 || pending[0].LiveKitRoom != "ky_orphan_e3" {
		t.Fatalf("queued %+v, %v; want the orphan's room", pending, err)
	}
	if n, err := chat.EndOrphanedCallSessions(ctx, "http://lk.test"); err != nil || n != 0 {
		t.Fatalf("second run ended %d, %v", n, err)
	}
}
