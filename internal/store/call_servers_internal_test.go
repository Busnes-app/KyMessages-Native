package store

import (
	"context"
	"errors"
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
		_, cs := seedCallRoom(t, f.s, org, room, "u-"+room)
		cs.Mode, cs.SFUServer, cs.SFUGeneration = mode, server, generation
		if _, err := f.s.db.Exec(f.s.rebind(`UPDATE call_sessions SET mode=?,sfu_server=?,sfu_generation=? WHERE id=?`), mode, server, generation, cs.ID); err != nil {
			t.Fatal(err)
		}
		return cs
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
		stale, err := f.s.Chat().RetireStaleCallMedia(ctx, &next, CallSeat{})
		if err != nil || stale != (want != nil) {
			t.Errorf("opened room, %s: stale %v %v", what, stale, err)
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
	if err := c.callServerOpenTx(ctx, tx, &CallSession{Mode: CallModeSFULiveKit, SFUServer: "a", SFUGeneration: 2}); err != nil {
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
