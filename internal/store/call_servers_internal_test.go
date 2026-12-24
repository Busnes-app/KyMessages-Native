package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type callServerFixture struct {
	*testing.T
	s *SQLStore
}

func (f callServerFixture) state() CallServerState {
	f.Helper()
	st, err := f.s.Chat().CallServer(context.Background())
	if err != nil {
		f.Fatal(err)
	}
	return st
}

// run applies cmd and wants it to have taken effect (or not, with done false).
func (f callServerFixture) run(cmd CallServerCommand, done bool) CallServerState {
	f.Helper()
	st, did, err := f.s.Chat().SwitchCallServer(context.Background(), cmd)
	if err != nil || did != done {
		f.Fatalf("%s: applied %v, %v; want %v", cmd, did, err, done)
	}
	return st
}

func (f callServerFixture) refused(cmd CallServerCommand, why string) {
	f.Helper()
	before := f.state()
	_, did, err := f.s.Chat().SwitchCallServer(context.Background(), cmd)
	var refused *CallServerRefused
	if did || !errors.As(err, &refused) || !strings.Contains(err.Error(), why) {
		f.Errorf("%s: applied %v, %v; want it refused: %s", cmd, did, err, why)
	}
	if now := f.state(); now != before {
		f.Errorf("%s was refused and changed %+v to %+v", cmd, before, now)
	}
}

func (f callServerFixture) passed(generation int64) {
	f.Helper()
	if err := f.s.Chat().RecordCallServerTest(context.Background(), generation); err != nil {
		f.Fatal(err)
	}
}

func (f callServerFixture) count(q string, args ...any) (n int) {
	f.Helper()
	if err := f.s.db.QueryRowContext(context.Background(), f.s.rebind(q), args...).Scan(&n); err != nil {
		f.Fatal(err)
	}
	return n
}

// call seats u-<room> in a call on server.
func (f callServerFixture) call(org, room, server string, generation int64, mode string) *CallSession {
	f.Helper()
	u, cs := seedCallRoom(f.T, f.s, org, room, "u-"+room)
	cs.Mode, cs.SFUServer, cs.SFUGeneration = mode, server, generation
	if _, err := f.s.db.Exec(f.s.rebind(`UPDATE call_sessions SET mode=?,sfu_server=?,sfu_generation=? WHERE id=?`), mode, server, generation, cs.ID); err != nil {
		f.Fatal(err)
	}
	if err := f.s.Chat().PutCallSeat(context.Background(), cs, CallSeat{UserID: u.ID, PeerID: "peer-" + u.ID, SessionHash: "call-session-" + u.ID}); err != nil {
		f.Fatal(err)
	}
	return cs
}

// opened makes server a the open one, in generation 2.
func openedCallServer(t *testing.T) callServerFixture {
	t.Helper()
	s, _ := callRoutingStore(t)
	f := callServerFixture{t, s}
	f.run(CallServerCommand{Op: "prepare", Server: "a", From: 0}, true)
	f.passed(1)
	if st := f.run(CallServerCommand{Op: "open", Server: "a", From: 1}, true); !st.Takes("a", 2) {
		t.Fatalf("%+v", st)
	}
	return f
}

func TestCallServerSwitch(t *testing.T) {
	f := openedCallServer(t)
	closeA := CallServerCommand{Op: "close", Server: "a", From: 2}
	prepareB := CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3}
	openB := CallServerCommand{Op: "open", Server: "b", From: 4}

	f.refused(CallServerCommand{Op: "close", Server: "b", From: 2}, "the active call server is")
	f.refused(CallServerCommand{Op: "close", Server: "a", From: 1}, "generation is 2 now")
	f.refused(CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 2}, "close it first")
	f.refused(CallServerCommand{Op: "open", Server: "a", From: 2}, "prepare it first")
	f.run(closeA, true)
	f.run(closeA, false)
	f.refused(CallServerCommand{Op: "close", Server: "a", From: 3}, "closed already")
	f.refused(CallServerCommand{Op: "open", Server: "a", From: 3}, "prepare it first")
	// The open that came too late undoes no newer close.
	f.refused(CallServerCommand{Op: "open", Server: "a", From: 1}, "generation is 3 now")

	// Only what is known to be gone lets another server start.
	f.refused(CallServerCommand{Op: "prepare", Server: "b", From: 3}, "was the active call server")
	f.refused(CallServerCommand{Op: "prepare", Server: "b", Restarted: true, From: 3}, "was the active call server")
	f.refused(CallServerCommand{Op: "prepare", Server: "b", Fenced: "b", From: 3}, "was the active call server")
	f.refused(CallServerCommand{Op: "prepare", Server: "a", Fenced: "a", From: 3}, "use --restarted")
	f.run(prepareB, true)
	f.run(prepareB, false)
	f.run(CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3}, false)

	// open needs a passed test of this generation, not older than ten minutes.
	f.refused(openB, "no test call passed")
	if err := f.s.Chat().RecordCallServerTest(context.Background(), 3); !errors.Is(err, ErrCallServerClosed) {
		t.Errorf("a test of another generation: %v", err)
	}
	f.refused(openB, "no test call passed")
	for _, off := range []string{"- 601000", "+ 60000"} { // too old; from a clock that was set back
		f.passed(4)
		if _, err := f.s.db.Exec(`UPDATE call_server_state SET tested_at=tested_at ` + off); err != nil {
			t.Fatal(err)
		}
		f.refused(openB, "no test call passed")
	}
	f.passed(4)
	f.run(openB, true)
	if st := f.run(openB, false); !st.Takes("b", 5) || st.Takes("a", 5) || st.Takes("b", 4) {
		t.Errorf("%+v", st)
	}

	if n := f.count(`SELECT COUNT(*) FROM audit_records WHERE action LIKE 'call.server_%' AND user_id='system:call-server'`); n != 5 {
		t.Errorf("%d audit entries, want one for each of 5 commands that applied", n)
	}
	for _, bad := range []CallServerCommand{{Op: "close"}, {Op: "reopen", Server: "b", From: 5}, {Op: "close", Server: "b", Fenced: "a", From: 5}, {Op: "prepare", Server: "b", Fenced: "a", Restarted: true, From: 5}} {
		if _, _, err := f.s.Chat().SwitchCallServer(context.Background(), bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

func TestFirstCallServerNeedsNoFence(t *testing.T) {
	s, _ := callRoutingStore(t)
	f := callServerFixture{t, s}
	if st := f.state(); st.Server != "" || st.State != CallServerClosed || st.Generation != 0 {
		t.Fatalf("new database: %+v", st)
	}
	f.refused(CallServerCommand{Op: "prepare", Server: "a", Restarted: true}, "no call server was active yet")
	f.refused(CallServerCommand{Op: "prepare", Server: "a", Fenced: "b"}, "no call server was active yet")
	f.refused(CallServerCommand{Op: "open", Server: "a"}, "the active call server is")
	f.run(CallServerCommand{Op: "prepare", Server: "a"}, true)
}

// Each command at the same moment twice: one effect, one audit entry.
func TestCallServerSwitchTwiceAtOnce(t *testing.T) {
	f := openedCallServer(t)
	for i, cmd := range []CallServerCommand{
		{Op: "close", Server: "a", From: 2},
		{Op: "prepare", Server: "a", Restarted: true, From: 3},
		{Op: "open", Server: "a", From: 4},
	} {
		if cmd.Op == "open" {
			f.passed(4)
		}
		// Both wait for the row, then run at once.
		hold, err := f.s.db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if f.s.driver == "postgres" {
			if _, err := hold.Exec(`SELECT id FROM call_server_state FOR UPDATE`); err != nil {
				t.Fatal(err)
			}
		}
		time.AfterFunc(300*time.Millisecond, func() { _ = hold.Rollback() })
		var wg sync.WaitGroup
		var mu sync.Mutex
		applied := 0
		for range 2 {
			wg.Go(func() {
				_, done, err := f.s.Chat().SwitchCallServer(context.Background(), cmd)
				if err != nil {
					t.Errorf("%s: %v", cmd, err)
				}
				mu.Lock()
				defer mu.Unlock()
				if done {
					applied++
				}
			})
		}
		wg.Wait()
		if applied != 1 || f.state().Generation != int64(i+3) {
			t.Errorf("%s: applied %d times, %+v", cmd, applied, f.state())
		}
		if n := f.count(`SELECT COUNT(*) FROM audit_records WHERE action=?`, "call.server_"+cmd.Op); n != map[string]int{"close": 1, "prepare": 2, "open": 2}[cmd.Op] {
			t.Errorf("%s: %d audit entries", cmd, n)
		}
	}
}

// prepare gives the fenced server's open calls a new place without seats and finishes what was
// queued for it, once. Calls and work of others stay.
func TestPrepareFencesTheOldCallServer(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c1"
	ctx := context.Background()
	f := openedCallServer(t)
	on := func(room, server string, generation int64, mode string) *CallSession {
		t.Helper()
		return f.call(org, room, server, generation, mode)
	}
	moved := on("moved", "a", 2, CallModeSFULiveKit)
	direct := on("direct", "", 0, CallModeP2PMesh)
	left := on("left", "a", 2, CallModeSFULiveKit)
	if err := f.s.Chat().QueueCallSeatRemoval(ctx, "left", "u-left"); err != nil { // queues its old room for a
		t.Fatal(err)
	}
	if n := f.count(`SELECT COUNT(*) FROM pending_call_evictions WHERE sfu_server='a' AND sfu_generation=2`); n != 1 {
		t.Fatalf("a seat's removal queued %d rooms for its server", n)
	}
	load, err := f.s.Chat().CallServerWork(ctx)
	if err != nil || !slices.Equal(load, []CallServerLoad{{Server: "a", Calls: 2, Seats: 1, Retirements: 1}}) {
		t.Errorf("work: %+v %v", load, err)
	}

	f.run(CallServerCommand{Op: "close", Server: "a", From: 2}, true)
	prepare := CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3}
	f.run(prepare, true)
	check := func(when string) {
		t.Helper()
		for _, old := range []*CallSession{moved, left} {
			now, err := f.s.Chat().GetActiveCallSession(ctx, org, old.RoomID)
			if err != nil {
				t.Fatal(err)
			}
			want := old.Epoch + 1
			if old == left {
				want++ // the seat's removal raised it before
			}
			if now.Epoch != want || now.LiveKitRoom == old.LiveKitRoom || now.SFUServer != "b" || now.SFUGeneration != 4 {
				t.Errorf("%s: %s is %+v", when, old.RoomID, now)
			}
		}
		if n := f.count(`SELECT COUNT(*) FROM call_seats WHERE room_id IN ('moved','left')`); n != 0 {
			t.Errorf("%s: %d seats left", when, n)
		}
		if n := f.count(`SELECT COUNT(*) FROM pending_call_evictions`); n != 0 {
			t.Errorf("%s: %d rooms still queued on a powered-off server", when, n)
		}
		if n := f.count(`SELECT COUNT(*) FROM call_seats WHERE room_id='direct'`); n != 1 {
			t.Errorf("%s: the direct call lost its seat", when)
		}
	}
	check("prepared")
	f.run(prepare, false) // its answer was lost
	check("repeated")
	if now, err := f.s.Chat().GetActiveCallSession(ctx, org, "direct"); err != nil || now.Epoch != direct.Epoch || now.SFUServer != "" {
		t.Errorf("direct call: %+v %v", now, err)
	}

	// A room of the fenced generation queued late is known to be gone; one opened there since is not.
	for room, generation := range map[string]int64{"late": 2, "later": 9} {
		if _, err := f.s.db.Exec(f.s.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation) VALUES(?,?,'','','a',?)`), org, room, generation); err != nil {
			t.Fatal(err)
		}
	}
	all, err := f.s.Chat().PendingCallEvictions(ctx, org, "", 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("%+v %v", all, err)
	}
	for _, e := range all {
		if e.Server != "a" || e.Gone != (e.LiveKitRoom == "late") {
			t.Errorf("%+v", e)
		}
	}
	if own, err := f.s.Chat().PendingCallEvictionsOf(ctx, "a", org, 10); err != nil || len(own) != 2 {
		t.Errorf("work for a: %+v %v", own, err)
	}
	for _, server := range []string{"b", ""} {
		if some, err := f.s.Chat().PendingCallEvictionsOf(ctx, server, org, 10); err != nil || len(some) != 1 || some[0].LiveKitRoom != "late" {
			t.Errorf("work for %q: %+v %v", server, some, err)
		}
	}
}

// Only the open server in its generation takes a seat or a room, checked in the same transaction.
func TestSeatsNeedTheOpenCallServer(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c2"
	ctx := context.Background()
	f := openedCallServer(t)
	u, cs := seedCallRoom(t, f.s, org, "room", "seated")
	seat := CallSeat{UserID: u.ID, PeerID: "peer-" + u.ID, SessionHash: "call-session-" + u.ID}
	try := func(what, server string, generation int64, want error) {
		t.Helper()
		next := *cs
		next.SFUServer, next.SFUGeneration = server, generation
		if err := f.s.Chat().PutCallSeat(ctx, &next, seat); !errors.Is(err, want) {
			t.Errorf("seat, %s: %v, want %v", what, err, want)
		}
		if err := f.s.Chat().UpdateCallSession(ctx, &next); !errors.Is(err, want) {
			t.Errorf("room, %s: %v, want %v", what, err, want)
		}
		stale, err := f.s.Chat().RetireStaleCallMedia(ctx, &next, CallSeat{}, false)
		if err != nil || (stale != nil) != (want != nil) {
			t.Errorf("opened room, %s: stale %+v %v", what, stale, err)
		}
		if _, err := f.s.db.Exec(`DELETE FROM pending_call_evictions`); err != nil {
			t.Fatal(err)
		}
	}
	try("open", "a", 2, nil)
	try("another server", "b", 2, ErrCallServerClosed)
	try("an earlier generation", "a", 1, ErrCallServerClosed)
	f.run(CallServerCommand{Op: "close", Server: "a", From: 2}, true)
	try("closed", "a", 2, ErrCallServerClosed)
	try("closed, its generation", "a", 3, ErrCallServerClosed)
	f.run(CallServerCommand{Op: "prepare", Server: "a", Restarted: true, From: 3}, true)
	try("prepared", "a", 4, ErrCallServerClosed)
	// A prepared call has no room on the server yet: the next to join opens one in the open generation.
	prepared, err := f.s.Chat().GetActiveCallSession(ctx, org, "room")
	if err != nil || prepared.SFUGeneration != 4 {
		t.Fatalf("%+v %v", prepared, err)
	}
	cs.Epoch, cs.LiveKitRoom = prepared.Epoch, prepared.LiveKitRoom
	f.passed(4)
	f.run(CallServerCommand{Op: "open", Server: "a", From: 4}, true)
	try("opened after it was prepared", "a", 4, ErrCallServerClosed)
	direct := *cs
	direct.Mode, direct.LiveKitRoom, direct.Epoch = CallModeP2PMesh, "", 9
	if err := f.s.Chat().UpdateCallSession(ctx, &direct); err != nil {
		t.Errorf("a direct call: %v", err)
	}
}

// A seat being taken and a switch never overlap: the switch waits for it.
func TestSwitchWaitsForASeatBeingTaken(t *testing.T) {
	f := openedCallServer(t)
	if f.s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	ctx := context.Background()
	c := f.s.Chat().(*chatStore)
	tx, err := f.s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := c.shareCallServerTx(ctx, tx, &CallSession{Mode: CallModeSFULiveKit, SFUServer: "a", SFUGeneration: 2}); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() {
		_, _, err := c.SwitchCallServer(ctx, CallServerCommand{Op: "close", Server: "a", From: 2})
		closed <- err
	}()
	select {
	case err := <-closed:
		t.Fatalf("the switch did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

// After a restore the backup's word on the active server admits nobody.
func TestRestoreClosesTheCallServer(t *testing.T) {
	f := openedCallServer(t)
	if err := f.s.InvalidateRestoredGrants(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := f.state(); st.State != CallServerClosed || st.Generation != 3 || st.Server != "a" || st.Command != "" {
		t.Errorf("%+v", st)
	}
	f.run(CallServerCommand{Op: "prepare", Server: "a", Restarted: true, From: 3}, true)
}

// Whatever takes a seat, its room is queued for the server the seat's ticket is for, also once the
// call has gone back to a direct one. So the fence clears it.
func TestQueuedRoomsNameTheirCallServer(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c3"
	ctx := context.Background()
	f := openedCallServer(t)
	ways := map[string]func(user string) error{
		"sign-out": func(user string) error { return f.s.Sessions().DeleteSession(ctx, "call-session-"+user) },
		"removal":  func(user string) error { return f.s.Chat().QueueTenantCallSeatRemoval(ctx, org) },
	}
	for _, direct := range []bool{false, true} {
		for way, end := range ways {
			room := strings.ReplaceAll(fmt.Sprintf("%s-%v", way, direct), " ", "")
			cs := f.call(org, room, "a", 2, CallModeSFULiveKit)
			if direct {
				next := *cs
				next.Mode, next.Epoch, next.LiveKitRoom, next.SFUServer, next.SFUGeneration = CallModeP2PMesh, 2, "", "", 0
				if err := f.s.Chat().UpdateCallSession(ctx, &next); err != nil {
					t.Fatal(err)
				}
			}
			if err := end("u-" + room); err != nil {
				t.Fatal(err)
			}
			if n := f.count(`SELECT COUNT(*) FROM call_seats`); n != 0 {
				t.Fatalf("%s: %d seats left", room, n)
			}
			if n := f.count(`SELECT COUNT(*) FROM pending_call_evictions WHERE livekit_room=? AND user_id=? AND sfu_server='a' AND sfu_generation=2`, cs.LiveKitRoom, "u-"+room); n != 1 {
				t.Errorf("%s: %d rooms queued for server a in generation 2, want 1", room, n)
			}
			if _, err := f.s.db.Exec(`UPDATE pending_call_evictions SET tenant_id='x' || livekit_room`); err != nil { // out of the next seat's way
				t.Fatal(err)
			}
		}
	}
	f.run(CallServerCommand{Op: "close", Server: "a", From: 2}, true)
	f.run(CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3}, true)
	if n := f.count(`SELECT COUNT(*) FROM pending_call_evictions`); n != 0 {
		t.Errorf("%d rooms still queued on a powered-off server", n)
	}
}

// What names no server, or one that is not known, can be seen: no fence clears it.
func TestCallServerWorkShowsRoomsWithoutAServer(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c4"
	ctx := context.Background()
	f := openedCallServer(t)
	f.call(org, "older", "", 0, CallModeSFULiveKit)
	for room, server := range map[string]string{"one": "", "two": "", "three": "https://calls.example.test"} {
		if _, err := f.s.db.Exec(f.s.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server) VALUES(?,?,'','',?)`), org, room, server); err != nil {
			t.Fatal(err)
		}
	}
	load, err := f.s.Chat().CallServerWork(ctx)
	if want := []CallServerLoad{{Server: "", Calls: 1, Seats: 1, Retirements: 2}, {Server: "https://calls.example.test", Retirements: 1}}; err != nil || !slices.Equal(load, want) {
		t.Errorf("work: %+v %v", load, err)
	}
}

// A room that a server opened after its fence, for a call of before it, is not taken as gone.
func TestRoomOpenedAfterTheFenceIsNotGone(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c5"
	ctx := context.Background()
	f := openedCallServer(t)
	cs := f.call(org, "late", "a", 2, CallModeSFULiveKit)
	f.run(CallServerCommand{Op: "close", Server: "a", From: 2}, true)
	f.run(CallServerCommand{Op: "prepare", Server: "a", Restarted: true, From: 3}, true)
	for _, opened := range []bool{false, true} { // the later word counts, also over a row that is there
		if stale, err := f.s.Chat().RetireStaleCallMedia(ctx, cs, CallSeat{}, opened); err != nil || stale == nil {
			t.Fatal(stale, err)
		}
		queued, err := f.s.Chat().PendingCallEvictions(ctx, org, "", 9)
		if err != nil || len(queued) != 1 || queued[0].Server != "a" || queued[0].Gone == opened {
			t.Errorf("opened %v: %+v %v", opened, queued, err)
		}
	}
	if stale, err := f.s.Chat().RetireStaleCallMedia(ctx, cs, CallSeat{}, false); err != nil || stale == nil {
		t.Fatal(stale, err)
	}
	if n := f.count(`SELECT COUNT(*) FROM pending_call_evictions WHERE sfu_generation=4`); n != 1 {
		t.Errorf("%d rows of generation 4", n)
	}
	// The next restart of a does end it.
	f.run(CallServerCommand{Op: "close", Server: "a", From: 4}, true)
	f.run(CallServerCommand{Op: "prepare", Server: "a", Restarted: true, From: 5}, true)
	if n := f.count(`SELECT COUNT(*) FROM pending_call_evictions`); n != 0 {
		t.Errorf("%d rooms still queued after a's restart", n)
	}
}

// Rooms known to be gone and those of the open server come before those of any other.
func TestQueuedRoomsOfTheOpenCallServerGoFirst(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c6"
	f := openedCallServer(t)
	f.run(CallServerCommand{Op: "close", Server: "a", From: 2}, true)
	f.run(CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3}, true)
	f.passed(4)
	f.run(CallServerCommand{Op: "open", Server: "b", From: 4}, true)
	queue := func(server string, generation, n int) {
		t.Helper()
		for i := range n {
			if _, err := f.s.db.Exec(f.s.rebind(`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id,sfu_server,sfu_generation) VALUES(?,?,'','',?,?)`), org, fmt.Sprint(server, generation, "-", i), server, generation); err != nil {
				t.Fatal(err)
			}
		}
	}
	queue("a", 9, 60) // on a server that is not the open one
	queue("a", 2, 3)  // gone
	queue("b", 5, 3)
	first, err := f.s.Chat().PendingCallEvictions(context.Background(), "", "", 6)
	if err != nil || len(first) != 6 {
		t.Fatalf("%+v %v", first, err)
	}
	for _, e := range first {
		if !e.Gone && e.Server != "b" {
			t.Errorf("among the first: %+v", e)
		}
	}
}

// People who join one after another, so that there is always a seat being taken, do not keep a
// switch waiting.
func TestSwitchGetsThroughWhilePeopleKeepJoining(t *testing.T) {
	f := openedCallServer(t)
	if f.s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	c := f.s.Chat().(*chatStore)
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	var seats sync.WaitGroup
	for i := range 4 {
		seats.Go(func() {
			time.Sleep(time.Duration(i) * 25 * time.Millisecond)
			for ctx.Err() == nil {
				tx, err := f.s.db.BeginTx(ctx, nil)
				if err != nil {
					return
				}
				cs := &CallSession{Mode: CallModeSFULiveKit, SFUServer: "a", SFUGeneration: 2}
				if err = c.shareCallServerTx(ctx, tx, cs); err == nil {
					err = c.callServerOpenTx(ctx, tx, cs)
				}
				time.Sleep(100 * time.Millisecond)
				_ = tx.Rollback()
				if errors.Is(err, ErrCallServerClosed) {
					return
				}
			}
		})
	}
	time.Sleep(300 * time.Millisecond)
	begun := time.Now()
	if _, done, err := c.SwitchCallServer(ctx, CallServerCommand{Op: "close", Server: "a", From: 2}); err != nil || !done {
		t.Errorf("after %s: %v %v", time.Since(begun), done, err)
	}
	seats.Wait()
}

// A removal that holds a call the fence wants, and wants a seat the fence holds: both get done.
func TestFenceAndRemovalAtOnce(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c7"
	f := openedCallServer(t)
	if f.s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	ctx := context.Background()
	cs := f.call(org, "both", "a", 2, CallModeSFULiveKit)
	f.run(CallServerCommand{Op: "close", Server: "a", From: 2}, true)
	tx, err := f.s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE call_sessions SET epoch=epoch WHERE id=$1`, cs.ID); err != nil {
		t.Fatal(err)
	}
	fenced := make(chan error, 1)
	go func() {
		_, _, err := f.s.Chat().SwitchCallServer(ctx, CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3})
		fenced <- err
	}()
	for i := 0; f.count(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) == 0; i++ {
		if i > 200 {
			t.Fatal("the fence does not wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // the fence has waited longest, so PostgreSQL ends that one
	if err := queueCallSeatsTx(ctx, f.s, tx, `call_seats.user_id=$1`, "u-both"); err != nil {
		t.Fatalf("the removal: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-fenced; err != nil {
		t.Fatalf("the fence: %v", err)
	}
	if st, n := f.state(), f.count(`SELECT COUNT(*) FROM call_seats`)+f.count(`SELECT COUNT(*) FROM pending_call_evictions`); st.Server != "b" || st.Generation != 4 || n != 0 {
		t.Errorf("%+v, %d seats and rooms left", st, n)
	}
}

// Clearing a retirement leaves one queued for a later generation of the room meanwhile, with the
// removals and tickets that wait for it.
func TestClearingARetirementLeavesALaterOne(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c8"
	ctx := context.Background()
	f := openedCallServer(t)
	cs := f.call(org, "again", "a", 2, CallModeSFULiveKit)
	cs.LiveKitRoom = "reopened"
	first, err := f.s.Chat().RetireStaleCallMedia(ctx, cs, CallSeat{}, true)
	if err != nil || first == nil || first.Generation != 2 {
		t.Fatalf("%+v %v", first, err)
	}
	for _, q := range []string{
		`INSERT INTO pending_call_evictions(tenant_id,livekit_room,peer_id,user_id) VALUES('` + org + `','reopened','removal:x','u-again')`,
		`INSERT INTO call_issued_rooms(tenant_id,livekit_room,user_id,room_id,call_id) VALUES('` + org + `','reopened','u-again','again','call-again')`,
	} {
		if _, err := f.s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	f.run(CallServerCommand{Op: "close", Server: "a", From: 2}, true)
	later, err := f.s.Chat().RetireStaleCallMedia(ctx, cs, CallSeat{}, true)
	if err != nil || later == nil || later.Generation != 3 {
		t.Fatalf("%+v %v", later, err)
	}
	rows := func() int {
		return f.count(`SELECT (SELECT COUNT(*) FROM pending_call_evictions WHERE livekit_room='reopened')+(SELECT COUNT(*) FROM call_issued_rooms WHERE livekit_room='reopened')`)
	}
	if err := f.s.Chat().ClearCallEviction(ctx, *first); err != nil || rows() != 3 {
		t.Errorf("after the first room went: %d of 3 rows left, %v", rows(), err)
	}
	queued, err := f.s.Chat().PendingCallEvictions(ctx, org, "", 9)
	if err != nil || len(queued) != 1 || queued[0].Generation != 3 {
		t.Fatalf("%+v %v", queued, err)
	}
	if err := f.s.Chat().ClearCallEviction(ctx, queued[0]); err != nil || rows() != 0 {
		t.Errorf("after the reopened room went: %d rows left, %v", rows(), err)
	}
}

// An erasure that waited only for rooms on a server that a switch fences is complete with the switch.
func TestFenceCompletesAnErasure(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000c9"
	ctx := context.Background()
	f := openedCallServer(t)
	f.call(org, "erased", "a", 2, CallModeSFULiveKit)
	u, err := f.s.Users().GetUserByID(ctx, "u-erased")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Chat().EraseUser(ctx, org, u); err != nil {
		t.Fatal(err)
	}
	complete := func() int {
		return f.count(`SELECT COUNT(*) FROM user_erasure_state WHERE user_id='u-erased' AND completed_at IS NOT NULL`)
	}
	f.run(CallServerCommand{Op: "close", Server: "a", From: 2}, true)
	if err := f.s.Chat().ClearPendingBlobDeletes(ctx, nil); err != nil || complete() != 0 {
		t.Fatalf("complete with a room left: %v", err)
	}
	f.run(CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 3}, true)
	if complete() != 1 {
		t.Error("the erasure waits although its room is gone")
	}
}

// A seat or a call that waits for a switch holds nothing that a removal wants, for which the switch
// may be waiting.
func TestJoinWaitingForASwitchHoldsNothing(t *testing.T) {
	const org = "00000000-0000-4000-8000-0000000000ca"
	f := openedCallServer(t)
	if f.s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	ctx := context.Background()
	c := f.s.Chat().(*chatStore)
	from := int64(2)
	for _, way := range []string{"seat", "call"} {
		cs := f.call(org, way, "a", from, CallModeSFULiveKit)
		f.run(CallServerCommand{Op: "close", Server: "a", From: from}, true)
		removal, err := f.s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer removal.Rollback()
		if _, err := removal.Exec(`UPDATE call_seats SET peer_id=peer_id WHERE call_id=$1`, cs.ID); err != nil {
			t.Fatal(err)
		}
		waiting := func(n int) {
			t.Helper()
			for i := 0; f.count(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) < n; i++ {
				if i > 200 {
					t.Fatalf("%s: fewer than %d wait", way, n)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		fenced, joined := make(chan error, 1), make(chan error, 1)
		go func() {
			_, _, err := c.SwitchCallServer(ctx, CallServerCommand{Op: "prepare", Server: "a", Restarted: true, From: from + 1})
			fenced <- err
		}()
		waiting(1)
		go func() {
			if way == "seat" {
				joined <- c.PutCallSeat(ctx, cs, CallSeat{UserID: "u-" + way, PeerID: "peer-u-" + way, SessionHash: "call-session-u-" + way})
			} else {
				joined <- c.UpdateCallSession(ctx, cs)
			}
		}()
		waiting(2)
		if _, err := removal.Exec(`SET LOCAL lock_timeout='300ms'`); err != nil {
			t.Fatal(err)
		}
		if _, err := removal.Exec(`UPDATE users SET id=id WHERE id=$1`, "u-"+way); err != nil {
			t.Errorf("%s: the removal waits for the person: %v", way, err)
		} else if err := c.lockAttachmentQuotaTx(ctx, removal, org); err != nil {
			t.Errorf("%s: the removal waits for the org: %v", way, err)
		}
		if err := removal.Commit(); err != nil && !t.Failed() {
			t.Fatal(err)
		}
		if err := <-fenced; err != nil {
			t.Errorf("%s: the switch: %v", way, err)
		}
		if err := <-joined; !errors.Is(err, ErrCallServerClosed) {
			t.Errorf("%s: %v, want it refused after the switch", way, err)
		}
		from += 2
		f.passed(from)
		f.run(CallServerCommand{Op: "open", Server: "a", From: from}, true)
		from++
	}
}
