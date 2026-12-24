package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// callCell is a hosted cell with call servers a and b, a open in generation 2.
type callCell struct {
	*testing.T
	st    store.Store
	a, b  *fakeLiveKit
	room  string
	alice JoinCallRequest // wants the relay
	bob   JoinCallRequest
}

func newCallCell(t *testing.T) *callCell {
	t.Helper()
	c := &callCell{T: t, a: newFakeLiveKit(t), b: newFakeLiveKit(t)}
	var people []JoinCallRequest
	c.st, c.room, people = seedRoutedCall(t)
	c.alice, c.bob = people[0], people[1]
	c.alice.ProtectIP = true
	c.command(store.CallServerCommand{Op: "prepare", Server: "a"})
	c.open("a", 1)
	return c
}

func (c *callCell) replica() (*CallManager, *captureBus) {
	bus := &captureBus{}
	m := NewCallManager(c.st.Chat(), NewHub(bus), nil, nil)
	m.EnableRoomRouting()
	c.serve(m)
	m.SetCleanupLease(func(context.Context) (bool, error) { return true, nil })
	return m, bus
}

func (c *callCell) serve(m *CallManager) {
	m.SetCallServers(map[string]*rtc.Client{"a": c.a.client, "b": c.b.client})
}

func (c *callCell) command(cmd store.CallServerCommand) {
	c.Helper()
	if _, done, err := c.st.Chat().SwitchCallServer(context.Background(), cmd); err != nil || !done {
		c.Fatalf("%s: %v %v", cmd, done, err)
	}
}

func (c *callCell) open(server string, from int64) {
	c.Helper()
	if err := c.st.Chat().RecordCallServerTest(context.Background(), from); err != nil {
		c.Fatal(err)
	}
	c.command(store.CallServerCommand{Op: "open", Server: server, From: from})
}

// on wants a join that got a ticket for server's own open room, and only there.
func (c *callCell) on(server string, j *JoinCallResponse, err error) {
	c.Helper()
	if err != nil {
		c.Fatal(err)
	}
	this, other := c.a, c.b
	if server == "b" {
		this, other = c.b, c.a
	}
	if j.LiveKitURL != this.client.WSURL() || j.LiveKitToken == "" || !this.connect(c.T, j.LiveKitToken) || other.connect(c.T, j.LiveKitToken) {
		c.Fatalf("not a ticket for call server %s: %+v", server, j)
	}
}

func (c *callCell) noTicket(what string, j *JoinCallResponse, err, want error) {
	c.Helper()
	if j != nil || !errors.Is(err, want) {
		c.Fatalf("%s: %+v, %v; want %v", what, j, err, want)
	}
}

func (l *fakeLiveKit) off(down bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fail = nil
	if down {
		l.fail = func(string, string) bool { return true }
	}
}

// The active server is lost during a call: its call ends, direct calls go on, and once the other
// server is open people get in there, with nothing that worked on the old one.
func TestSwitchToTheOtherCallServer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	m, bus := c.replica()
	second := &store.Room{TenantID: routedOrg, Kind: store.RoomKindChannel, CreatedBy: c.bob.UserID, Name: "Second"}
	if err := c.st.Chat().CreateRoom(ctx, second, nil); err != nil {
		t.Fatal(err)
	}

	first, err := m.Join(ctx, c.bob) // direct
	if err != nil || first.Mode != store.CallModeP2PMesh || !first.SFUAvailable {
		t.Fatalf("%+v %v", first, err)
	}
	old, err := m.Join(ctx, c.alice)
	c.on("a", old, err)
	moved := false
	for _, ev := range bus.events {
		var p CallMigratePayload
		if ev.Type == EventCallMigrate && json.Unmarshal(ev.Data, &p) == nil && ev.UserID == c.bob.UserID {
			moved = p.LiveKitURL == c.a.client.WSURL() && c.a.connect(t, p.LiveKitToken)
		}
	}
	if !moved {
		t.Error("the person already in the call got no ticket for server a")
	}
	if st := m.GetState(c.room); st == nil || st.LiveKitURL != c.a.client.WSURL() {
		t.Errorf("roster: %+v", st)
	}

	c.a.off(true)
	c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
	m.ReconcileTenants(ctx)
	if st := m.GetState(c.room); st != nil {
		t.Fatalf("the call on the closed server goes on: %+v", st)
	}
	last := bus.events[len(bus.events)-1]
	var ended CallStatePayload
	if err := json.Unmarshal(last.Data, &ended); err != nil || last.Type != EventCallState || ended.Active {
		t.Errorf("people were not told that the call ended: %+v", last)
	}
	j, err := m.Join(ctx, c.alice)
	c.noTicket("closed", j, err, ErrSFUUnavailable)
	direct := c.bob
	direct.RoomID = second.ID
	if j, err := m.Join(ctx, direct); err != nil || j.Mode != store.CallModeP2PMesh || j.SFUAvailable {
		t.Fatalf("a direct call while the call server is closed: %+v %v", j, err)
	}
	if err := m.LeaveCall(ctx, second.ID, c.bob.UserID); err != nil {
		t.Errorf("leaving it: %v", err)
	}
	if err := m.DrainAllCleanup(ctx); err != nil {
		t.Errorf("a replica that starts now: %v", err)
	}
	// Whoever needs the old room's end confirmed is not told it is done.
	if err := m.DrainCleanup(ctx, routedOrg, ""); err == nil {
		t.Error("a room on the lost server counts as ended without proof")
	}

	c.command(store.CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3})
	// Also a room that is written down only now, by a replica that opened it before the fence.
	late := store.CallSession{ID: "gone", TenantID: routedOrg, RoomID: c.room, LiveKitRoom: "late", SFUServer: "a", SFUGeneration: 2}
	if stale, err := c.st.Chat().RetireStaleCallMedia(ctx, &late, store.CallSeat{}, false); err != nil || stale == nil {
		t.Fatal(stale, err)
	}
	if err := m.DrainCleanup(ctx, routedOrg, ""); err != nil {
		t.Errorf("the old server is fenced: %v", err)
	}
	j, err = m.Join(ctx, c.alice)
	c.noTicket("prepared", j, err, ErrSFUUnavailable)
	c.open("b", 4)
	c.a.off(false) // even if the old one runs again
	again, err := m.Join(ctx, c.alice)
	c.on("b", again, err)
	if c.b.connect(t, old.LiveKitToken) {
		t.Error("the old ticket's room exists on the new server")
	}
	if j, err := m.Join(ctx, c.bob); err != nil || j.LiveKitURL != c.b.client.WSURL() {
		t.Errorf("%+v %v", j, err)
	}
}

// A call whose replica died during the switch is taken up again on the open server.
func TestCallWithoutAnOwnerMovesToTheOpenServer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	died, _ := c.replica()
	first, err := died.Join(ctx, c.alice)
	c.on("a", first, err)
	died.mu.Lock()
	lease := died.leaseLocked(died.calls[c.room])
	died.mu.Unlock()
	if err := c.st.Chat().ReleaseCallRoom(ctx, lease); err != nil {
		t.Fatal(err)
	}
	m, _ := c.replica()
	c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
	j, err := m.Join(ctx, c.alice)
	c.noTicket("closed", j, err, ErrSFUUnavailable)
	c.command(store.CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3})
	c.open("b", 4)
	again, err := m.Join(ctx, c.alice)
	c.on("b", again, err)
	if again.CallID != first.CallID || again.Epoch <= first.Epoch {
		t.Errorf("joined %s epoch %d, want call %s after epoch %d", again.CallID, again.Epoch, first.CallID, first.Epoch)
	}
}

// close, or close and prepare, while LiveKit opens a room: no ticket, and the room goes, on the
// server that opened it. While that one doesn't answer, nobody is told that it is gone, not even
// after a restart: the room was opened later.
func TestSwitchWhileARoomIsOpened(t *testing.T) {
	t.Parallel()
	for _, prepare := range []*store.CallServerCommand{nil, {Op: "prepare", Server: "b", Fenced: "a", From: 3}, {Op: "prepare", Server: "a", Restarted: true, From: 3}} {
		for _, down := range []bool{false, true} {
			switchWhileARoomIsOpened(t, prepare, down)
		}
	}
}

func switchWhileARoomIsOpened(t *testing.T, prepare *store.CallServerCommand, down bool) {
	t.Helper()
	ctx := context.Background()
	c := newCallCell(t)
	m, _ := c.replica()
	var room string
	c.a.gate = func(name string) {
		room = name
		c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
		if prepare != nil {
			c.command(*prepare)
		}
	}
	c.a.fail = func(method, _ string) bool { return down && method == "DeleteRoom" }
	j, err := m.Join(ctx, c.alice)
	if j != nil || err == nil {
		t.Fatalf("prepared %v: %+v %v", prepare, j, err)
	}
	if c.a.live(room) != down {
		t.Errorf("prepared %v, server down %v: the room opened during the switch stays %v", prepare, down, c.a.live(room))
	}
	queued, err := c.st.Chat().PendingCallEvictions(ctx, routedOrg, "", 9)
	if waits := slices.ContainsFunc(queued, func(e store.CallEviction) bool { return e.PeerID == "" }); err != nil || waits != down {
		t.Errorf("prepared %v, server down %v: still queued: %+v %v", prepare, down, queued, err)
	}
	if err := m.DrainCleanup(ctx, routedOrg, ""); down && err == nil {
		t.Errorf("prepared %v: the room opened during the switch counts as gone", prepare)
	}
	c.a.off(false)
	if err := m.DrainCleanup(ctx, routedOrg, ""); err != nil {
		t.Errorf("prepared %v: %v", prepare, err)
	}
	if c.a.live(room) {
		t.Errorf("prepared %v: the room opened during the switch stays", prepare)
	}
	if left, err := c.st.Chat().PendingCallEvictions(ctx, routedOrg, "", 9); err != nil || len(left) != 0 {
		t.Errorf("prepared %v: %+v %v", prepare, left, err)
	}
}

// Someone removed before, during or after a switch gets no ticket once a server is open.
func TestRemovedPeopleStayOutAfterASwitch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for when := range 3 {
		cell := &callCell{T: t, a: newFakeLiveKit(t), b: newFakeLiveKit(t)}
		m, st, guest := guestCall(t, cell.a)
		cell.st = st
		cell.serve(m)
		cell.command(store.CallServerCommand{Op: "prepare", Server: "a"})
		cell.open("a", 1)
		member := JoinCallRequest{TenantID: routedOrg, RoomID: guest.RoomID, UserID: "routed-bob", SessionHash: "session-routed-bob", DisplayName: "Bob", Audio: true, ProtectIP: true}
		if err := st.Chat().AddRoomMember(ctx, &store.RoomMember{TenantID: routedOrg, RoomID: guest.RoomID, UserID: member.UserID, Role: "member"}, "routed-alice"); err != nil {
			t.Fatal(err)
		}
		j, err := m.Join(ctx, guest)
		cell.on("a", j, err)
		j, err = m.Join(ctx, member)
		cell.on("a", j, err)
		remove := func(now int) {
			if now != when {
				return
			}
			if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, routedOrg, false); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Chat().RemoveRoomMember(ctx, routedOrg, guest.RoomID, member.UserID); err != nil {
				t.Fatal(err)
			}
		}
		remove(0)
		cell.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
		remove(1)
		cell.command(store.CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3})
		cell.open("b", 4)
		remove(2)
		for who, req := range map[string]JoinCallRequest{"guest": guest, "member": member} {
			if j, err := m.Join(ctx, req); err == nil || j != nil {
				t.Errorf("removed at step %d: the %s got %+v", when, who, j)
			}
		}
	}
}

// A test call gets tickets from the active server while it is prepared or open, for its own room.
func TestCallServerTestCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	m, _ := c.replica()
	good := func(l *fakeLiveKit, server string, generation int64) {
		t.Helper()
		test, err := m.StartCallServerTest(ctx)
		if err != nil || test.Server != server || test.Generation != generation || test.URL != l.client.WSURL() || len(test.Tickets) != 2 {
			t.Fatalf("%+v %v", test, err)
		}
		for _, ticket := range test.Tickets {
			if !l.connect(t, ticket) {
				t.Error("a ticket for a room that does not exist")
			}
		}
	}
	good(c.a, "a", 2)
	c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
	if test, err := m.StartCallServerTest(ctx); !errors.Is(err, store.ErrCallServerClosed) {
		t.Errorf("closed: %+v %v", test, err)
	}
	c.command(store.CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3})
	good(c.b, "b", 4)
	good(c.b, "b", 4)
	if len(c.b.rooms) != 2 {
		t.Errorf("two test calls used the rooms %v, want one each", c.b.rooms)
	}
	c.b.gate = func(string) { c.command(store.CallServerCommand{Op: "close", Server: "b", From: 4}) }
	if test, err := m.StartCallServerTest(ctx); !errors.Is(err, store.ErrCallServerClosed) || len(test.Tickets) != 0 {
		t.Errorf("closed while the room was opened: %+v %v", test, err)
	}
}

// A server that does not answer is asked for one of its rooms, not for each; the other server's
// rooms are ended all the same.
func TestSilentCallServerIsAskedOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	var asked atomic.Int32
	var answer atomic.Pointer[http.HandlerFunc] // a cut-off request may still read it
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		(*answer.Load())(w, r)
	}))
	defer silent.Close()
	m, _ := c.replica()
	m.SetCallServers(map[string]*rtc.Client{"a": c.a.client, "b": rtc.NewServerClient("https://calls.example.test", silent.URL, "k", "s")})
	for _, server := range []string{"a", "b"} {
		for _, room := range []string{"1", "2", "3"} {
			c.a.rooms[server+room] = true
			s := store.CallSession{ID: "gone", TenantID: routedOrg, RoomID: c.room, LiveKitRoom: server + room, SFUServer: server, SFUGeneration: 2}
			if stale, err := c.st.Chat().RetireStaleCallMedia(ctx, &s, store.CallSeat{}, true); err != nil || stale == nil {
				t.Fatal(stale, err)
			}
		}
	}
	for how, handler := range map[string]http.HandlerFunc{
		"no connection": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"an error":      func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad gateway", http.StatusBadGateway) },
		"nothing": func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		},
	} {
		answer.Store(&handler)
		asked.Store(0)
		begun := time.Now()
		if err := m.DrainCleanup(ctx, routedOrg, ""); !errors.Is(err, errSFUNoAnswer) {
			t.Errorf("%s: the silent server's rooms: %v", how, err)
		}
		if n, took := asked.Load(), time.Since(begun); n != 1 || took > 5*time.Second {
			t.Errorf("%s: the silent server was asked %d times in %s", how, n, took)
		}
	}
	left, err := c.st.Chat().PendingCallEvictions(ctx, routedOrg, "", 9)
	if err != nil || len(left) != 3 || c.a.live("a1") || c.a.live("a2") || c.a.live("a3") {
		t.Errorf("left: %+v %v", left, err)
	}
}

// While no call server takes people, a direct call keeps its limit, can't move to a server and
// goes on as it is.
func TestDirectCallWhileTheCallServerIsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLimitedCall(t, nil)
	c := &callCell{T: t, st: l.st, a: newFakeLiveKit(t), b: newFakeLiveKit(t)}
	c.serve(l.CallManager)
	c.command(store.CallServerCommand{Op: "prepare", Server: "a"})
	l.mustJoin(true, 0, 1, 2, 3)
	l.mustBeFull(4, true)
	call := l.GetState(l.room)
	if st, err := l.ForceEscalate(ctx, l.room, l.people[0].UserID, "ice_failed"); !errors.Is(err, ErrSFUUnavailable) {
		t.Errorf("moved to a closed server: %+v %v", st, err)
	}
	if st := l.GetState(l.room); st.Mode != store.CallModeP2PMesh || st.Epoch != call.Epoch || len(st.Peers) != 4 {
		t.Errorf("after it: %+v, before: %+v", st, call)
	}
	c.open("a", 1)
	j, err := l.join(4, true)
	c.on("a", j, err)
	l.ReconcileTenants(ctx) // nothing to end on the open server
	if st := l.GetState(l.room); st == nil || len(st.Peers) != 5 {
		t.Errorf("the call on the open server: %+v", st)
	}
}

// A camera that needs a call server stays off while the server is closed or does not answer, and
// the call is then on no server.
func TestCameraThatNeedsACallServer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLimitedCall(t, nil)
	c := &callCell{T: t, st: l.st, a: newFakeLiveKit(t), b: newFakeLiveKit(t)}
	c.serve(l.CallManager)
	c.command(store.CallServerCommand{Op: "prepare", Server: "a"})
	if _, _, err := c.st.Chat().UpdateTenantPolicy(ctx, routedOrg, store.P2PPolicyHybrid, 6, 8, false, nil); err != nil {
		t.Fatal(err)
	}
	l.mustJoin(false, 0, 1, 2, 3, 4)
	on := true
	want := func(when, mode, server string) {
		t.Helper()
		l.HandleClientFrame(ctx, l.people[0].UserID, false, ClientFrame{Type: ClientFrameCallMedia, RoomID: l.room, CallID: l.GetState(l.room).CallID, SessionHash: l.people[0].SessionHash, Video: &on})
		s, err := l.st.Chat().GetActiveCallSession(ctx, routedOrg, l.room)
		if err != nil || s.Mode != mode || s.SFUServer != server || (s.LiveKitRoom == "") != (server == "") || (s.SFUGeneration == 0) != (server == "") || l.peer(0).Video != (server != "") {
			t.Fatalf("%s: %+v, %v, camera %v", when, s, err, l.peer(0).Video)
		}
	}
	want("closed", store.CallModeP2PMesh, "")
	c.open("a", 1)
	c.a.off(true)
	want("not answering", store.CallModeP2PMesh, "")
	c.a.off(false)
	want("back", store.CallModeSFULiveKit, "a")
}

// switching is a store on which an operator closes the call server at a chosen moment.
type switching struct {
	store.ChatStore
	beforeSeat, afterUpdate, afterQueue func()
}

func (s *switching) UpdateCallForSeat(ctx context.Context, cs *store.CallSession, seat store.CallSeat) error {
	if s.beforeSeat != nil {
		s.beforeSeat()
	}
	return s.ChatStore.UpdateCallForSeat(ctx, cs, seat)
}

func (s *switching) UpdateCallSession(ctx context.Context, cs *store.CallSession) error {
	err := s.ChatStore.UpdateCallSession(ctx, cs)
	if s.afterUpdate != nil {
		s.afterUpdate()
	}
	return err
}

func (s *switching) QueueCallRoomRemoval(ctx context.Context, tenantID, room string) error {
	err := s.ChatStore.QueueCallRoomRemoval(ctx, tenantID, room)
	if s.afterQueue != nil {
		s.afterQueue()
	}
	return err
}

// The server closes while someone who needs it joins a direct call: they stay out, and the call
// goes on as it was.
func TestCloseWhileSomeoneJoinsADirectCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	m, _ := c.replica()
	first, err := m.Join(ctx, c.bob)
	if err != nil || first.Mode != store.CallModeP2PMesh {
		t.Fatalf("%+v %v", first, err)
	}
	closes := sync.OnceFunc(func() { c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2}) })
	m.chatStore = &switching{ChatStore: m.chatStore, beforeSeat: closes, afterUpdate: closes}
	j, err := m.Join(ctx, c.alice)
	c.noTicket("closed meanwhile", j, err, store.ErrCallServerClosed)
	m.ReconcileTenants(ctx)
	if st := m.GetState(c.room); st == nil || st.Mode != store.CallModeP2PMesh || st.Epoch != first.Epoch || len(st.Peers) != 1 {
		t.Errorf("the direct call: %+v, joined at epoch %d", st, first.Epoch)
	}
}

// The server closes while a call goes back to a direct one: its room there has not ended, so the
// call does not go on without it.
func TestCloseWhileACallGoesBackToDirect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	m, _ := c.replica()
	if _, err := m.Join(ctx, c.bob); err != nil {
		t.Fatal(err)
	}
	relayed, err := m.Join(ctx, c.alice)
	c.on("a", relayed, err)
	if err := m.LeaveCall(ctx, c.room, c.alice.UserID); err != nil {
		t.Fatal(err)
	}
	m.chatStore = &switching{ChatStore: m.chatStore, afterQueue: func() {
		c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
	}}
	m.stepDownOwned(c.room, relayed.CallID)
	now, err := c.st.Chat().GetActiveCallSession(ctx, routedOrg, c.room)
	if err != nil || now.Mode != store.CallModeSFULiveKit || !c.a.live(now.LiveKitRoom) {
		t.Fatalf("a direct call although its room was never ended: %+v %v", now, err)
	}
	m.ReconcileTenants(ctx)
	if st := m.GetState(c.room); st != nil {
		t.Errorf("the call on the closed server goes on: %+v", st)
	}
}

// Someone removed from a call on a server that is closed, or does not answer, is not reported as
// removed before their room there has ended, whichever replica is asked.
func TestRemovalWaitsForAClosedCallServer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	owner, _ := c.replica()
	other, _ := c.replica()
	bob := c.bob
	bob.ProtectIP = true
	if _, err := owner.Join(ctx, c.alice); err != nil {
		t.Fatal(err)
	}
	j, err := owner.Join(ctx, bob)
	c.on("a", j, err)
	c.a.off(true)
	c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
	if _, err := c.st.Chat().RemoveRoomMember(ctx, routedOrg, c.room, bob.UserID); err != nil {
		t.Fatal(err)
	}
	for who, m := range map[string]*CallManager{"the call's replica": owner, "another replica": other} {
		if err := m.Remove(ctx, c.room, bob.UserID); err == nil {
			t.Errorf("%s: removed, though the ticket still works", who)
		}
	}
	c.a.off(false)
	if !c.a.connect(t, j.LiveKitToken) {
		t.Fatal("the room is gone already")
	}
	if err := other.Remove(ctx, c.room, bob.UserID); err != nil || c.a.connect(t, j.LiveKitToken) {
		t.Errorf("the server answers again: %v", err)
	}
	if err := owner.Remove(ctx, c.room, bob.UserID); err != nil {
		t.Errorf("once more: %v", err)
	}
}

// watchedChat counts what calls write, and runs beforeClear once before a retirement is cleared.
type watchedChat struct {
	store.ChatStore
	callsWritten, erasuresChecked atomic.Int32
	beforeClear                   func()
}

func watch(m *CallManager) *watchedChat {
	w := &watchedChat{ChatStore: m.chatStore}
	m.chatStore = w
	return w
}

func (w *watchedChat) UpdateCallForSeat(ctx context.Context, cs *store.CallSession, seat store.CallSeat) error {
	w.callsWritten.Add(1)
	return w.ChatStore.UpdateCallForSeat(ctx, cs, seat)
}

func (w *watchedChat) ClearPendingBlobDeletes(ctx context.Context, refs []store.BlobRef) error {
	w.erasuresChecked.Add(1)
	return w.ChatStore.ClearPendingBlobDeletes(ctx, refs)
}

func (w *watchedChat) ClearCallEviction(ctx context.Context, e store.CallEviction) error {
	if run := w.beforeClear; run != nil {
		w.beforeClear = nil
		run()
	}
	return w.ChatStore.ClearCallEviction(ctx, e)
}

// One replica has deleted a room, and before it writes that down another one opens the room again and
// queues it: the reopened room goes too.
func TestRoomReopenedWhileItsRetirementIsCleared(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	m, _ := c.replica()
	gone := store.CallSession{ID: "gone", TenantID: routedOrg, RoomID: c.room, LiveKitRoom: "again", SFUServer: "a", SFUGeneration: 2}
	if e, err := c.st.Chat().RetireStaleCallMedia(ctx, &gone, store.CallSeat{}, false); err != nil || e == nil {
		t.Fatal(e, err)
	}
	c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
	watch(m).beforeClear = func() {
		if err := c.a.client.CreateRoom(ctx, gone.LiveKitRoom, c.room); err != nil {
			t.Error(err)
		}
		if e, err := c.st.Chat().RetireStaleCallMedia(ctx, &gone, store.CallSeat{}, true); err != nil || e == nil || e.Generation != 3 {
			t.Errorf("%+v %v", e, err)
		}
	}
	if err := m.DrainCleanup(ctx, routedOrg, ""); err != nil {
		t.Fatal(err)
	}
	if c.a.live(gone.LiveKitRoom) {
		t.Error("the reopened room stays, and nothing is queued for it")
	}
}

// An erasure with nothing left to wait for is complete although another org's room can't be ended.
func TestErasureCompletesBesideAFailingRetirement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	m, _ := c.replica()
	const other = "00000000-0000-4000-8000-0000000000d1"
	seedOrgRoom(t, c.st, other, "other-one", "other-two")
	stuck := store.CallSession{ID: "gone", TenantID: other, RoomID: "gone", LiveKitRoom: "stuck", SFUServer: "a", SFUGeneration: 2}
	if e, err := c.st.Chat().RetireStaleCallMedia(ctx, &stuck, store.CallSeat{}, false); err != nil || e == nil {
		t.Fatal(e, err)
	}
	bob, err := c.st.Users().GetUserByID(ctx, c.bob.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.st.Chat().EraseUser(ctx, routedOrg, bob); err != nil {
		t.Fatal(err)
	}
	c.a.off(true)
	if err := m.DrainCleanup(ctx, "", ""); !errors.Is(err, errSFUNoAnswer) {
		t.Fatalf("%v, want the failure of the other org's room", err)
	}
	if _, n, err := c.st.Audit().ListAuditRecords(ctx, 0, 9, "sso.user_erased"); err != nil || n != 1 {
		t.Errorf("%d erasures recorded complete, want 1: %v", n, err)
	}
}

// Taking someone out of a call asks a LiveKit that doesn't answer once, with one configured LiveKit
// and with several, and of someone who was in no call it writes nothing about erasures.
func TestRemovalAsksASilentLiveKitOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, several := range []bool{false, true} {
		for _, last := range []bool{false, true} {
			c := newCallCell(t)
			m, _ := c.replica()
			if !several {
				m = NewCallManager(c.st.Chat(), NewHub(&captureBus{}), c.a.client, nil)
				m.EnableRoomRouting()
			}
			w := watch(m)
			if err := m.Remove(ctx, c.room, c.bob.UserID); err != nil || w.erasuresChecked.Load() != 0 {
				t.Errorf("several %v: a removal without a call: %d writes, %v", several, w.erasuresChecked.Load(), err)
			}
			people := []JoinCallRequest{c.alice, c.bob}
			if last {
				people = people[:1]
			}
			for _, who := range people {
				if j, err := m.Join(ctx, who); err != nil || j.Mode != store.CallModeSFULiveKit {
					t.Fatalf("%+v %v", j, err)
				}
			}
			var asked atomic.Int32
			c.a.mu.Lock()
			c.a.fail = func(method, _ string) bool {
				if method == "DeleteRoom" {
					asked.Add(1)
				}
				return true
			}
			c.a.mu.Unlock()
			if err := m.Remove(ctx, c.room, c.alice.UserID); err == nil {
				t.Errorf("several %v, last %v: the room counts as gone", several, last)
			}
			if n := asked.Load(); n != 1 {
				t.Errorf("several %v, last %v: asked %d times", several, last, n)
			}
		}
	}
}

// Joining writes the call only when it changes it.
func TestJoinWritesTheCallOnlyWhenItChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newCallCell(t)
	m, _ := c.replica()
	w := watch(m)
	for i, step := range []struct {
		who     JoinCallRequest
		mode    string
		written int32
	}{
		{c.bob, store.CallModeP2PMesh, 0}, // starts it
		{c.bob, store.CallModeP2PMesh, 0},
		{c.alice, store.CallModeSFULiveKit, 1}, // wants the relay
		{c.alice, store.CallModeSFULiveKit, 1},
		{c.bob, store.CallModeSFULiveKit, 1},
	} {
		if j, err := m.Join(ctx, step.who); err != nil || string(j.Mode) != string(step.mode) || w.callsWritten.Load() != step.written {
			t.Errorf("join %d: %+v %v, the call written %d times, want %d", i, j, err, w.callsWritten.Load(), step.written)
		}
	}
}
