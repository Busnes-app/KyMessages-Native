package chat

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// gatedChat controls each eviction: a failing user's eviction blocks until release is closed
// (or its context ends) and then fails; a held user's eviction lasts until its context ends.
type gatedChat struct {
	store.ChatStore
	mu      sync.Mutex
	failing map[string]bool
	held    map[string]bool
	release chan struct{}
	holding int
	onFail  func()
}

var errEvictionFailed = errors.New("eviction failed")

func (g *gatedChat) QueueCallEviction(ctx context.Context, e store.CallEviction) error {
	g.mu.Lock()
	switch {
	case g.failing[e.UserID]:
		release, onFail := g.release, g.onFail
		g.mu.Unlock()
		if onFail != nil {
			onFail()
		}
		select {
		case <-release:
			return errEvictionFailed
		case <-ctx.Done():
			return ctx.Err()
		}
	case g.held[e.UserID]:
		g.holding++
		g.mu.Unlock()
		<-ctx.Done()
		g.mu.Lock()
		g.holding--
		g.mu.Unlock()
		return ctx.Err()
	}
	g.mu.Unlock()
	return g.ChatStore.QueueCallEviction(ctx, e)
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// While the server cannot decide who may be served, reconciliation ends every call, LiveKit
// guests included. Rooms whose eviction failed on their own are tried only after every other
// room, even after rooms that a later pass cut off, and a pass that leaves other rooms behind
// asks for the next pass at once. Every step waits on a condition, never on a time window.
func TestUnavailableEndsEveryCallWithinBoundedPasses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const org = "org-a"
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
	m.unavailableRoomTimeout = time.Hour
	gate := &gatedChat{ChatStore: st.Chat(), failing: map[string]bool{}, held: map[string]bool{}}
	failingLK := map[string]bool{}
	lk.mu.Lock()
	lk.fail = func(method, room string) bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return method == "RemoveParticipant" && failingLK[room]
	}
	lk.mu.Unlock()

	// call opens an SFU call with a member and a guest and returns its room.
	n := 0
	call := func() (roomID, member string) {
		n++
		member, guest := fmt.Sprintf("usr_%d", n), fmt.Sprintf("guest_%d", n)
		room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: fmt.Sprintf("r%d", n), CreatedBy: member}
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
		return room.ID, member
	}
	// Rooms whose eviction fails, more of them than a pass has workers, and the others.
	failing := map[string]bool{}
	var others []string
	for i := 0; i < unavailableWorkers+2; i++ {
		roomID, member := call()
		failing[roomID] = true
		m.mu.Lock()
		lkRoom := m.calls[roomID].session.LiveKitRoom
		m.mu.Unlock()
		gate.mu.Lock()
		gate.failing[member] = true
		failingLK[lkRoom] = true
		gate.mu.Unlock()
	}
	for i := 0; i < 30; i++ {
		roomID, _ := call()
		others = append(others, roomID)
	}
	m.chatStore = gate
	m.SetUnavailableCheck(func(context.Context) bool { return true })

	othersLeft := func() int {
		m.mu.Lock()
		defer m.mu.Unlock()
		left := 0
		for _, roomID := range others {
			if c := m.calls[roomID]; c != nil && len(c.peers) > 0 {
				left++
			}
		}
		return left
	}

	// Pass 1: the failing rooms fail at once; every other call ends.
	gate.mu.Lock()
	gate.release = make(chan struct{})
	close(gate.release)
	gate.mu.Unlock()
	if more := m.ReconcileTenants(ctx); more {
		t.Fatal("pass 1 asked for another pass with nothing left but failing rooms")
	}
	if left := othersLeft(); left != 0 {
		t.Fatalf("after pass 1, %d calls still hold seats", left)
	}

	// Pass 2: as many new calls as a pass has workers, each held until the pass ends, so the
	// pass is cut off with the failing rooms not started.
	others = others[:0]
	for i := 0; i < unavailableWorkers; i++ {
		roomID, member := call()
		others = append(others, roomID)
		gate.mu.Lock()
		gate.held[member] = true
		gate.mu.Unlock()
	}
	gate.mu.Lock()
	gate.release = make(chan struct{})
	gate.mu.Unlock()
	pctx, cancel := context.WithCancel(ctx)
	more := make(chan bool, 1)
	go func() { more <- m.ReconcileTenants(pctx) }()
	waitUntil(t, "every worker holds a new call", func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.holding == unavailableWorkers
	})
	cancel()
	if !<-more {
		t.Fatal("pass 2 was cut off with calls left, but did not ask for the next pass")
	}

	// Pass 3: the calls cut off in pass 2 are tried before any room that failed on its own,
	// although those were last tried in an earlier pass.
	var (
		orderMu     sync.Mutex
		outOfOrder  = map[string]bool{}
		failedTries int
	)
	gate.mu.Lock()
	gate.held = map[string]bool{}
	gate.onFail = func() {
		m.mu.Lock()
		var notTaken []string
		for _, roomID := range others {
			if m.calls[roomID] != nil && m.unavailableTried[roomID] != m.unavailablePass {
				notTaken = append(notTaken, roomID)
			}
		}
		m.mu.Unlock()
		orderMu.Lock()
		failedTries++
		for _, roomID := range notTaken {
			outOfOrder[roomID] = true
		}
		orderMu.Unlock()
	}
	release := gate.release
	gate.mu.Unlock()
	go func() { more <- m.ReconcileTenants(ctx) }()
	waitUntil(t, "the calls cut off in pass 2 end, or a failing room is tried first", func() bool {
		orderMu.Lock()
		defer orderMu.Unlock()
		return len(outOfOrder) > 0 || othersLeft() == 0
	})
	close(release)
	if <-more {
		t.Fatal("pass 3 asked for another pass with nothing left but failing rooms")
	}
	orderMu.Lock()
	defer orderMu.Unlock()
	if len(outOfOrder) > 0 {
		t.Fatalf("a room that failed on its own was tried before %d calls cut off in the previous pass", len(outOfOrder))
	}
	if failedTries != len(failing) {
		t.Fatalf("pass 3 tried %d failing rooms, want all %d", failedTries, len(failing))
	}
}
