package chat

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// slowChat answers QueueCallEviction slowly, and for the hang users only once its context ends.
type slowChat struct {
	store.ChatStore
	delay time.Duration
	hang  map[string]bool
}

func (s *slowChat) QueueCallEviction(ctx context.Context, e store.CallEviction) error {
	wait := s.delay
	if s.hang[e.UserID] {
		wait = time.Hour
	}
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.ChatStore.QueueCallEviction(ctx, e)
}

// While the server cannot decide who may be served, reconciliation ends every call within a
// bounded number of passes, LiveKit guests included, even with a slow store; rooms whose
// eviction never finishes, more of them than a pass has workers, hold up none of the others.
func TestUnavailableEndsEveryCallWithinBoundedPasses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const org, rooms, stuckRooms = "org-a", 40, unavailableWorkers + 2
	st := openChatTestStore(t)
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, org, true); err != nil {
		t.Fatal(err)
	}
	lk := newFakeLiveKit(t)
	m := NewCallManager(st.Chat(), NewHub(&captureBus{}), lk.client, nil)
	t.Cleanup(func() { stopRetirements(m) })
	stuck := map[string]bool{}
	hang := map[string]bool{}
	for i := 0; i < rooms; i++ {
		member, guest := fmt.Sprintf("usr_%d", i), fmt.Sprintf("guest_%d", i)
		room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: fmt.Sprintf("r%d", i), CreatedBy: member}
		if err := st.Chat().CreateRoom(ctx, room, []string{member}); err != nil {
			t.Fatal(err)
		}
		for _, req := range []JoinCallRequest{
			{TenantID: org, RoomID: room.ID, UserID: member, DisplayName: member, Audio: true, ProtectIP: true},
			{TenantID: org, RoomID: room.ID, UserID: guest, DisplayName: guest, IsGuest: true, Audio: true, ProtectIP: true},
		} {
			resp, err := m.Join(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Mode != store.CallModeSFULiveKit {
				t.Fatalf("join %s: mode %q, want a LiveKit seat", req.UserID, resp.Mode)
			}
		}
		if i < stuckRooms {
			stuck[room.ID] = true
			hang[member] = true
		}
	}
	m.chatStore = &slowChat{ChatStore: st.Chat(), delay: 20 * time.Millisecond, hang: hang}
	m.SetUnavailableCheck(func(context.Context) bool { return true })

	// Rooms other than the stuck ones that still hold seats.
	left := func() int {
		m.mu.Lock()
		defer m.mu.Unlock()
		n := 0
		for roomID, c := range m.calls {
			if len(c.peers) > 0 && !stuck[roomID] {
				n++
			}
		}
		return n
	}
	// Each pass gets far less time than clearing every room one seat at a time would take
	// (40 rooms x 2 seats x 20 ms), and the stuck rooms can fill every worker of a pass.
	const passes = 4
	for pass := 1; pass <= passes; pass++ {
		pctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		m.ReconcileTenants(pctx)
		cancel()
		if left() == 0 {
			return
		}
	}
	t.Fatalf("after %d passes %d calls besides the stuck ones still hold seats", passes, left())
}
