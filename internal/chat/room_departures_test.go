package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

func (s *heldDepartures) EndOwnedCallSession(ctx context.Context, cs *store.CallSession, endedAt int64) error {
	deadline, _ := ctx.Deadline()
	s.entered <- heldDeparture{cs.RoomID, deadline}
	<-s.release
	return s.ChatStore.EndOwnedCallSession(ctx, cs, endedAt)
}

// Many lost connections at once: at most maxRoomDepartures use the database, and one that waits
// keeps its full time, its room usable and its seat's later losses apart.
func TestRoomDeparturesTakeTurns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, first, requests := seedRoutedCall(t)
	alice := requests[0]
	// Rooms on different lock stripes, so that only the turns can hold a departure back.
	stripe := (&roomRouting{}).stripe
	rooms, used := []string{first}, map[*sync.Mutex]bool{stripe(first): true}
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
	d := next()
	if d.room == ownerGone { // ends the call its next owner took over, if its turn comes first
		held.release <- struct{}{}
		d = next()
	}
	if d.room != ordinary {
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
	late := again // the earlier loss's timer fires after the seat was lost once more
	again = lose(lostAgain)
	late()
	if m.GetState(lostAgain) == nil {
		t.Fatal("a stale timer ended the call")
	}
	again()
	if m.GetState(lostAgain) != nil {
		t.Fatal("the later loss did not end its call")
	}
}

// countedDepartures records the seats each transaction removes, and fails the next ends.
type countedDepartures struct {
	store.ChatStore
	removals [][]string
	ends     int
	failEnds int
}

func (s *countedDepartures) QueueOwnedCallSeatRemoval(ctx context.Context, cs *store.CallSession, seats ...store.CallSeat) error {
	var users []string
	for _, seat := range seats {
		users = append(users, seat.UserID)
	}
	slices.Sort(users)
	s.removals = append(s.removals, users)
	return s.ChatStore.QueueOwnedCallSeatRemoval(ctx, cs, seats...)
}

func (s *countedDepartures) EndOwnedCallSession(ctx context.Context, cs *store.CallSession, endedAt int64) error {
	s.ends++
	if s.failEnds > 0 {
		s.failEnds--
		return errors.New("injected storage failure")
	}
	return s.ChatStore.EndOwnedCallSession(ctx, cs, endedAt)
}

// Everyone lost from one room by its turn goes in one transaction; who stays, or is back, stays.
func TestLostConnectionsOfOneRoomGoTogether(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, _ := seedRoutedCall(t)
	bus := &captureBus{}
	hub := NewHub(bus)
	counted := &countedDepartures{ChatStore: st.Chat()}
	m := NewCallManager(counted, hub, nil, nil)
	m.EnableRoomRouting()
	var expire []func()
	m.routing.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		expire = append(expire, f)
		timer := time.NewTimer(time.Hour)
		t.Cleanup(func() { timer.Stop() })
		return timer
	}
	for _, id := range []string{"lost-1", "lost-2", "back", "stays"} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, SSOProvider: "kyidentity", SSOSubject: id, OrgID: routedOrg, Role: "user", Status: "active"}); err != nil {
			t.Fatal(err)
		}
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "s-" + id, UserID: id, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}, ""); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().AddRoomMember(ctx, &store.RoomMember{TenantID: routedOrg, RoomID: room, UserID: id, Role: store.RoomRoleMember}, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Join(ctx, JoinCallRequest{TenantID: routedOrg, RoomID: room, UserID: id, SessionHash: "s-" + id, DisplayName: id, Audio: true}); err != nil {
			t.Fatal(err)
		}
	}
	// lose ends the grace of every user while all turns are taken, then lets the turns go.
	lose := func(users ...string) {
		t.Helper()
		if len(users) > 0 {
			expire = nil
			for _, id := range users {
				m.HandleRoomDisconnect(id, room, "s-"+id)
			}
		}
		for range maxRoomDepartures {
			m.routing.turns <- struct{}{}
		}
		callbacks := expire
		expire = nil
		var wg sync.WaitGroup
		for _, f := range callbacks {
			wg.Go(f)
		}
		over := func() (n int) {
			m.mu.Lock()
			defer m.mu.Unlock()
			for _, p := range m.calls[room].peers {
				if p.graceOver {
					n++
				}
			}
			return
		}
		for end := time.Now().Add(20 * time.Second); over() < len(callbacks); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d of %d losses wait for a turn", over(), len(callbacks))
			}
		}
		if id := "back"; slices.Contains(users, id) && len(users) > 2 {
			socket := &Client{hub: hub, userID: id, tenantID: routedOrg, sessionHash: "s-" + id, callRoomID: room, rooms: map[string]struct{}{}, stop: make(chan struct{})}
			if !hub.register(socket, []string{room}) {
				t.Fatal("socket refused")
			}
			defer hub.unregister(socket)
		}
		for range maxRoomDepartures {
			<-m.routing.turns
		}
		wg.Wait()
	}
	seated := func() (users []string) {
		t.Helper()
		seats, err := st.Chat().CallSeats(ctx, routedOrg, room)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range seats {
			users = append(users, s.UserID)
		}
		slices.Sort(users)
		return
	}

	lose("lost-1", "lost-2", "back")
	if len(counted.removals) != 1 || !slices.Equal(counted.removals[0], []string{"lost-1", "lost-2"}) || counted.ends != 0 {
		t.Fatalf("removals %v, ends %d; want both lost people in one removal", counted.removals, counted.ends)
	}
	if got := seated(); !slices.Equal(got, []string{"back", "stays"}) {
		t.Fatalf("seats left: %v", got)
	}

	// Nobody stays: one transaction ends the call with its seats. If it fails, the call goes on
	// and everyone gets another grace.
	counted.removals, counted.failEnds = nil, 1
	lose("back", "stays")
	if m.GetState(room) == nil || len(seated()) != 2 || len(expire) != 2 {
		t.Fatalf("after a failed end: seats %v, %d new graces", seated(), len(expire))
	}
	lose()
	if m.GetState(room) != nil || len(seated()) != 0 || len(counted.removals) != 0 || counted.ends != 2 {
		t.Fatalf("call %v, seats %v, removals %v, ends %d", m.GetState(room), seated(), counted.removals, counted.ends)
	}
	if _, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the call was not ended: %v", err)
	}
	var last CallStatePayload
	for _, ev := range bus.events {
		if ev.Type == EventCallState {
			last = CallStatePayload{}
			if err := json.Unmarshal(ev.Data, &last); err != nil {
				t.Fatal(err)
			}
		}
	}
	if last.Active || last.Peers == nil || len(last.Peers) != 0 {
		t.Fatalf("the room was told: active %v, people %v; want an ended call without people", last.Active, last.Peers)
	}
}

// A departure that fails again and again says so once, with IDs only. Not parallel: it reads the log.
func TestFailingDepartureIsLoggedOnce(t *testing.T) {
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	m := NewCallManager(&countedDepartures{ChatStore: st.Chat(), failEnds: 3}, NewHub(&captureBus{}), nil, nil)
	m.EnableRoomRouting()
	var expire func()
	m.routing.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		expire = f
		timer := time.NewTimer(time.Hour)
		t.Cleanup(func() { timer.Stop() })
		return timer
	}
	req := requests[0]
	req.DisplayName = "Alice Example"
	joined, err := m.Join(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	before := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(before)
	m.HandleRoomDisconnect(req.UserID, room, req.SessionHash)
	for range 3 {
		expire()
		if m.GetState(room) == nil {
			t.Fatal("the call ended although its end failed")
		}
	}
	expire()
	log.SetOutput(before)
	if m.GetState(room) != nil {
		t.Fatal("the call went on")
	}
	got := out.String()
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, room) || !strings.Contains(got, joined.CallID) || !strings.Contains(got, "injected storage failure") ||
		strings.Contains(got, req.DisplayName) || strings.Contains(got, req.UserID) {
		t.Fatalf("logged %q, want one line with the room, the call and the error", got)
	}
}

// A room that is busy for long, as in a join or a clean-up that hangs, takes no turn from the
// others. Its people go once it is free, and so does one whose grace ends while they are going.
func TestBusyRoomHoldsUpNoOtherDeparture(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, busy, requests := seedRoutedCall(t)
	alice := requests[0]
	other := &store.Room{TenantID: routedOrg, Kind: store.RoomKindChannel, CreatedBy: alice.UserID, Name: "Other"}
	stripe := (&roomRouting{}).stripe // of one routing: two rooms on one lock do hold each other up
	for other.ID == "" || stripe(other.ID) == stripe(busy) {
		other.ID = ""
		if err := st.Chat().CreateRoom(ctx, other, nil); err != nil {
			t.Fatal(err)
		}
	}
	held := &heldDepartures{ChatStore: st.Chat(), entered: make(chan heldDeparture, 4), release: make(chan struct{})}
	removing := &pausedRemoval{ChatStore: held, entered: make(chan struct{}), release: make(chan struct{})}
	m := NewCallManager(removing, NewHub(&captureBus{}), nil, nil)
	m.EnableRoomRouting()
	var expire func()
	var wg sync.WaitGroup
	var again atomic.Bool // a departure the database failed gets another grace, which ends at once
	m.routing.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		if again.Load() {
			wg.Go(f)
		} else {
			expire = f
		}
		timer := time.NewTimer(time.Hour)
		t.Cleanup(func() { timer.Stop() })
		return timer
	}
	lose := func(room, user, hash string) func() {
		m.HandleRoomDisconnect(user, room, hash)
		return expire
	}
	req := alice
	req.RoomID = other.ID
	if _, err := m.Join(ctx, req); err != nil {
		t.Fatal(err)
	}
	var graceEnds []func()
	for i := range maxRoomDepartures + 2 {
		id := "busy-" + strconv.Itoa(i)
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, SSOProvider: "kyidentity", SSOSubject: id, OrgID: routedOrg, Role: "user", Status: "active"}); err != nil {
			t.Fatal(err)
		}
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "s-" + id, UserID: id, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}, ""); err != nil {
			t.Fatal(err)
		}
		if err := st.Chat().AddRoomMember(ctx, &store.RoomMember{TenantID: routedOrg, RoomID: busy, UserID: id, Role: store.RoomRoleMember}, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Join(ctx, JoinCallRequest{TenantID: routedOrg, RoomID: busy, UserID: id, SessionHash: "s-" + id, DisplayName: id, Audio: true}); err != nil {
			t.Fatal(err)
		}
		graceEnds = append(graceEnds, lose(busy, id, "s-"+id))
	}
	otherEnds := lose(other.ID, alice.UserID, alice.SessionHash)
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	graces := func() (n int) {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, p := range m.calls[busy].peers {
			if p.graceOver {
				n++
			}
		}
		return
	}

	// The grace of all but one in the busy room ends while its lock is taken.
	free := m.lockRoom(busy)
	last := len(graceEnds) - 1
	for _, end := range graceEnds[:last] {
		wg.Go(end)
	}
	until("the busy room's graces did not end", func() bool { return graces() == last })
	time.Sleep(50 * time.Millisecond) // for its departures to find the room busy
	again.Store(true)
	wg.Go(otherEnds)
	select {
	case d := <-held.entered:
		if d.room != other.ID {
			t.Fatalf("departure from %s, want %s", d.room, other.ID)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a busy room held up another room's departure")
	}
	again.Store(false)
	held.release <- struct{}{}
	until("the other room's call went on", func() bool { return m.GetState(other.ID) == nil })

	// The departure's time starts once the room is free.
	freed := time.Now()
	free()
	select {
	case <-removing.entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the freed room's people did not go")
	}
	if removing.deadline.Before(freed.Add(roomDepartureTimeout)) {
		t.Fatalf("the departure had %s left when the room was free, want %s", removing.deadline.Sub(freed), roomDepartureTimeout)
	}
	// Its people are collected and going; the last one's grace ends now.
	wg.Go(graceEnds[last])
	until("the last grace did not end", func() bool { return graces() == 1 })
	close(removing.release)
	close(held.release)
	wg.Wait()
	if m.GetState(busy) != nil {
		t.Fatal("someone whose grace ended during a departure stayed")
	}
	if n := len(m.routing.turns); n != 0 {
		t.Fatalf("%d turns never given back", n)
	}
}

// pausedRemoval stops the first removal of seats inside its database work.
type pausedRemoval struct {
	store.ChatStore
	once     sync.Once
	entered  chan struct{}
	release  chan struct{}
	deadline time.Time
}

func (s *pausedRemoval) QueueOwnedCallSeatRemoval(ctx context.Context, cs *store.CallSession, seats ...store.CallSeat) error {
	s.once.Do(func() {
		s.deadline, _ = ctx.Deadline()
		close(s.entered)
		<-s.release
	})
	return s.ChatStore.QueueOwnedCallSeatRemoval(ctx, cs, seats...)
}
