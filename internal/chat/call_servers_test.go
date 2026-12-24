package chat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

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
	if stale, err := c.st.Chat().RetireStaleCallMedia(ctx, &late, store.CallSeat{}); err != nil || !stale {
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

// close, or close and prepare, while LiveKit opens a room: no ticket, and the room goes.
func TestSwitchWhileARoomIsOpened(t *testing.T) {
	t.Parallel()
	for _, prepare := range []bool{false, true} {
		ctx := context.Background()
		c := newCallCell(t)
		m, _ := c.replica()
		var room string
		c.a.gate = func(name string) {
			room = name
			c.command(store.CallServerCommand{Op: "close", Server: "a", From: 2})
			if prepare {
				c.command(store.CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3})
			}
		}
		j, err := m.Join(ctx, c.alice)
		if j != nil || err == nil {
			t.Fatalf("prepared %v: %+v %v", prepare, j, err)
		}
		if err := m.DrainCleanup(ctx, routedOrg, ""); err != nil {
			t.Errorf("prepared %v: %v", prepare, err)
		}
		if !prepare && c.a.live(room) {
			t.Error("the room opened during the switch stays")
		}
		if left, err := c.st.Chat().PendingCallEvictions(ctx, routedOrg, "", 9); err != nil || len(left) != 0 {
			t.Errorf("prepared %v: %+v %v", prepare, left, err)
		}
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
	silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		asked.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer silent.Close()
	m, _ := c.replica()
	m.SetCallServers(map[string]*rtc.Client{"a": c.a.client, "b": rtc.NewClient(silent.URL, "k", "s")})
	for _, server := range []string{"a", "b"} {
		for _, room := range []string{"1", "2", "3"} {
			c.a.rooms[server+room] = true
			s := store.CallSession{ID: "gone", TenantID: routedOrg, RoomID: c.room, LiveKitRoom: server + room, SFUServer: server, SFUGeneration: 2}
			if stale, err := c.st.Chat().RetireStaleCallMedia(ctx, &s, store.CallSeat{}); err != nil || !stale {
				t.Fatal(stale, err)
			}
		}
	}
	if err := m.DrainCleanup(ctx, routedOrg, ""); err == nil {
		t.Error("the silent server's rooms count as ended")
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("the silent server was asked %d times", n)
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
