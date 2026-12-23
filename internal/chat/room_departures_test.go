package chat

import (
	"context"
	"hash/fnv"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// heldDepartures stops every departure inside its database work until release lets one go on.
type heldDepartures struct {
	store.ChatStore
	entered chan heldDeparture
	release chan struct{}
}

type heldDeparture struct {
	room     string
	deadline time.Time
}

func (s *heldDepartures) QueueOwnedCallSeatRemoval(ctx context.Context, cs *store.CallSession, seat store.CallSeat) error {
	deadline, _ := ctx.Deadline()
	s.entered <- heldDeparture{cs.RoomID, deadline}
	<-s.release
	return s.ChatStore.QueueOwnedCallSeatRemoval(ctx, cs, seat)
}

// Many lost connections at once: at most maxRoomDepartures use the database, and one that waits
// keeps its full time, its room usable and its seat's later losses apart.
func TestRoomDeparturesTakeTurns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, first, requests := seedRoutedCall(t)
	alice := requests[0]
	// Rooms on different lock stripes, so that only the turns can hold a departure back.
	stripe := func(room string) uint64 {
		h := fnv.New64a()
		_, _ = h.Write([]byte(room))
		return h.Sum64() % uint64(len(roomRouting{}.locks))
	}
	rooms, used := []string{first}, map[uint64]bool{stripe(first): true}
	for len(rooms) < maxRoomDepartures+4 {
		r := &store.Room{TenantID: routedOrg, Kind: store.RoomKindChannel, CreatedBy: alice.UserID, Name: "Room"}
		if err := st.Chat().CreateRoom(ctx, r, nil); err != nil {
			t.Fatal(err)
		}
		if s := stripe(r.ID); !used[s] {
			used[s] = true
			rooms = append(rooms, r.ID)
		}
	}
	held := &heldDepartures{ChatStore: st.Chat(), entered: make(chan heldDeparture, len(rooms)), release: make(chan struct{})}
	newManager := func() *CallManager {
		m := NewCallManager(held, NewHub(&captureBus{}), nil, nil)
		m.EnableRoomRouting()
		m.SetCleanupLease(func(context.Context) (bool, error) { return true, nil })
		return m
	}
	m := newManager()
	var expire func()
	m.routing.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		expire = f
		timer := time.NewTimer(time.Hour)
		t.Cleanup(func() { timer.Stop() })
		return timer
	}
	lose := func(room string) func() {
		m.HandleRoomDisconnect(alice.UserID, room, alice.SessionHash)
		return expire
	}
	join := func(room string) {
		t.Helper()
		req := alice
		req.RoomID = room
		if _, err := m.Join(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	for _, room := range rooms {
		join(room)
	}
	next := func() heldDeparture {
		t.Helper()
		select {
		case d := <-held.entered:
			return d
		case <-time.After(20 * time.Second):
			t.Fatal("no departure got its turn")
			return heldDeparture{}
		}
	}

	running, waiting := rooms[:maxRoomDepartures], rooms[maxRoomDepartures:]
	var wg sync.WaitGroup
	for _, room := range running {
		wg.Go(lose(room))
	}
	for range running {
		if d := next(); !slices.Contains(running, d.room) {
			t.Fatalf("departure from %s, want one of %v", d.room, running)
		}
	}
	for _, room := range waiting {
		wg.Go(lose(room))
	}
	select {
	case <-held.entered:
		t.Fatalf("more than %d departures ran at once", maxRoomDepartures)
	case <-time.After(300 * time.Millisecond):
	}

	rejoined, lostAgain, ownerGone, ordinary := waiting[0], waiting[1], waiting[2], waiting[3]
	join(rejoined) // while its departure waits: the room is not locked
	again := lose(lostAgain)
	// The process that owns the room goes away with the departure still waiting: once its owner
	// record has run out, any other replica's sweep takes the seat out.
	m.mu.Lock()
	session := m.calls[ownerGone].session
	m.mu.Unlock()
	if err := st.Chat().ReleaseCallRoom(ctx, store.CallLease{TenantID: routedOrg, RoomID: ownerGone, Holder: session.OwnerID, Generation: session.OwnerGeneration}); err != nil {
		t.Fatal(err)
	}
	newManager().ReconcileTenants(ctx)
	if seats, err := st.Chat().CallSeats(ctx, routedOrg, ownerGone); err != nil || len(seats) != 0 {
		t.Fatalf("seats of a room whose owner is gone: %v, %v", seats, err)
	}

	released := time.Now()
	held.release <- struct{}{}
	if d := next(); d.room != ordinary {
		t.Fatalf("departure from %s, want %s", d.room, ordinary)
	} else if d.deadline.Before(released.Add(roomDepartureTimeout)) {
		t.Fatalf("a departure that waited had %s left at its turn, want %s", d.deadline.Sub(released), roomDepartureTimeout)
	}
	close(held.release)
	wg.Wait()
	for _, room := range append(running, ordinary) {
		if m.GetState(room) != nil {
			t.Fatalf("call in %s survived its departure", room)
		}
	}
	for _, room := range []string{rejoined, lostAgain} {
		if m.GetState(room) == nil {
			t.Fatalf("an earlier loss ended the call in %s", room)
		}
	}
	again()
	if m.GetState(lostAgain) != nil {
		t.Fatal("the later loss did not end its call")
	}
}
