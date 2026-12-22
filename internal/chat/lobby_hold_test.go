package chat

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// testClock runs the lobby's timers by hand: elapse(d) fires every pending timer of duration d.
type testClock struct {
	t       *testing.T
	mu      sync.Mutex
	pending []testTimer
}

type testTimer struct {
	d time.Duration
	f func()
}

func newTestClock(t *testing.T, l *LobbyManager) *testClock {
	c := &testClock{t: t}
	l.afterFunc = func(d time.Duration, f func()) *time.Timer {
		c.mu.Lock()
		c.pending = append(c.pending, testTimer{d, f})
		c.mu.Unlock()
		timer := time.AfterFunc(24*time.Hour, func() {})
		t.Cleanup(func() { timer.Stop() })
		return timer
	}
	return c
}

func (c *testClock) elapse(d time.Duration) {
	c.mu.Lock()
	var due []func()
	rest := c.pending[:0]
	for _, p := range c.pending {
		if p.d == d {
			due = append(due, p.f)
		} else {
			rest = append(rest, p)
		}
	}
	c.pending = rest
	c.mu.Unlock()
	for _, f := range due {
		f() // may schedule more
	}
}

const holdGrace = 20 * time.Second

// Ten minutes of quarter-grace hold ticks while the server cannot answer.
func (c *testClock) outage() {
	for i := 0; i < int(10*time.Minute/(holdGrace/4)); i++ {
		c.elapse(holdGrace / 4)
	}
}

// One server: guests whose socket closed during an outage, or whose leave grace ran out in it,
// keep their sessions; after recovery each gets a full grace. A revoked guest goes at once.
func TestLobbyKeepsGuestsThroughAnOutage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := NewLobbyManager(NewHub(&captureBus{}), nil)
	l.SetLeaveGrace(holdGrace)
	clock := newTestClock(t, l)
	var answering atomic.Bool
	answering.Store(true)
	l.SetAvailability(func(context.Context) bool { return answering.Load() })

	now := time.Now()
	meeting := &store.Meeting{ID: "mtg_hold", TenantID: store.DefaultTenantID, RoomID: "rm_hold", Title: "Hold"}
	windows := []store.MeetingWindow{{MeetingID: meeting.ID, StartsAt: now.Add(-time.Hour).UnixMilli(), EndsAt: now.Add(time.Hour).UnixMilli()}}
	admit := func(key string) *GuestSession {
		t.Helper()
		s, err := l.Knock(ctx, &store.MeetingGuest{ID: "gst_" + key, TenantID: meeting.TenantID, MeetingID: meeting.ID, GuestKey: key}, meeting, windows, key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Decide(ctx, meeting.RoomID, s.GuestID, "host", true); err != nil {
			t.Fatal(err)
		}
		l.MarkConnected(s.GuestID)
		return s
	}
	back, gone, revoked, early := admit("back"), admit("gone"), admit("revoked"), admit("early")

	answering.Store(false)
	l.HoldDisconnect(back.GuestID, 0)    // closed as unavailable
	l.HandleDisconnect(gone.GuestID, 0)  // left; its grace runs out during the outage
	l.HoldDisconnect(revoked.GuestID, 0) // closed as unavailable, then its link is revoked
	l.HoldDisconnect(early.GuestID, 0)
	l.MarkConnected(early.GuestID) // reconnected while the server answered for a moment
	clock.elapse(holdGrace)
	clock.outage()
	l.RevokeGuestKey(ctx, meeting.TenantID, meeting.ID, "revoked")
	for _, s := range []*GuestSession{back, gone} {
		if _, ok := l.GetBySecret(s.SessionSecret); !ok {
			t.Fatalf("%s lost its session during the outage", s.DisplayName)
		}
	}
	if _, ok := l.GetBySecret(revoked.SessionSecret); ok {
		t.Fatal("a guest revoked during the outage kept its session")
	}

	answering.Store(true)
	clock.elapse(holdGrace / 4) // recovery seen: each held guest's full grace starts now
	if _, ok := l.GetBySecret(gone.SessionSecret); !ok {
		t.Fatal("grace not counted from the recovery")
	}
	l.MarkConnected(back.GuestID)
	clock.elapse(holdGrace)
	for _, s := range []*GuestSession{back, early} {
		if _, ok := l.GetBySecret(s.SessionSecret); !ok {
			t.Fatalf("%s came back and lost its session", s.DisplayName)
		}
	}
	if _, ok := l.GetBySecret(gone.SessionSecret); ok {
		t.Fatal("a guest who did not come back kept its session past the grace")
	}
	if _, ok := l.GetBySecret(revoked.SessionSecret); ok {
		t.Fatal("a revoked guest came back")
	}

	// A short outage, over before the grace would have run out: the grace still starts at the
	// recovery, not at the disconnect.
	answering.Store(false)
	l.HoldDisconnect(back.GuestID, 0)
	answering.Store(true)
	clock.elapse(holdGrace)
	if _, ok := l.GetBySecret(back.SessionSecret); !ok {
		t.Fatal("grace counted from the disconnect, not from the recovery")
	}
	clock.elapse(holdGrace / 4)
	clock.elapse(holdGrace)
	if _, ok := l.GetBySecret(back.SessionSecret); ok {
		t.Fatal("a guest who did not come back kept its session past the grace")
	}
}

// Several replicas: the same, on the shared sessions, including the shared sweep and rows no
// replica could refresh during the outage.
func TestSharedLobbyKeepsGuestsThroughAnOutage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbCfg := testdb.Config(t)
	st, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	res, err := st.Chat().UpsertMeeting(ctx, store.UpsertMeetingParams{ID: "hold", TenantID: store.DefaultTenantID, OrganizerSub: "host", OrganizerID: "host", MemberUserIDs: []string{"host"}, Title: "Hold"})
	if err != nil {
		t.Fatal(err)
	}
	l := NewLobbyManager(NewHub(&captureBus{}), nil)
	l.UseShared(st.GuestSessions())
	l.SetLeaveGrace(holdGrace)
	clock := newTestClock(t, l)
	var answering atomic.Bool
	answering.Store(true)
	l.SetAvailability(func(context.Context) bool { return answering.Load() })
	admit := func(key string) *GuestSession {
		t.Helper()
		s, err := l.Knock(ctx, sharedInviteFixture(t, st, res.Meeting, key), res.Meeting, nil, key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Decide(ctx, res.Meeting.RoomID, s.GuestID, "host", true); err != nil {
			t.Fatal(err)
		}
		return s
	}
	back, gone, revoked, early := admit("back"), admit("gone"), admit("revoked"), admit("early")
	departure := holdGrace + holdGrace/4

	answering.Store(false)
	l.HoldDisconnect(back.GuestID, 0)
	l.HandleDisconnect(gone.GuestID, 0)
	l.HoldDisconnect(revoked.GuestID, 0)
	l.HoldDisconnect(early.GuestID, 0)
	l.MarkConnected(early.GuestID) // reconnected while the server answered for a moment
	ageSharedPresence(t, dbCfg, gone.GuestID)
	clock.elapse(departure)
	clock.outage()
	// Rows nobody could refresh (the database did not answer either) survive the sweep.
	for _, s := range []*GuestSession{back, gone, revoked} {
		ageSharedPresence(t, dbCfg, s.GuestID)
	}
	if err := st.PruneShared(ctx, true); err != nil {
		t.Fatal(err)
	}
	l.RevokeGuestKey(ctx, res.Meeting.TenantID, res.Meeting.ID, "revoked")
	for _, s := range []*GuestSession{back, gone} {
		if ok, _ := st.GuestSessions().Exists(ctx, s.GuestID); !ok {
			t.Fatalf("%s lost its session during the outage", s.DisplayName)
		}
	}

	answering.Store(true)
	clock.elapse(holdGrace / 4) // recovery seen: held sessions refreshed, full grace from now
	if _, ok := l.GetBySecret(back.SessionSecret); !ok {
		t.Fatal("a held guest cannot come back after the outage")
	}
	l.MarkConnected(back.GuestID)
	ageSharedPresence(t, dbCfg, gone.GuestID) // its grace from the recovery has run out
	clock.elapse(departure)
	for _, s := range []*GuestSession{back, early} {
		if _, ok := l.GetBySecret(s.SessionSecret); !ok {
			t.Fatalf("%s came back and lost its session", s.DisplayName)
		}
	}
	if ok, _ := st.GuestSessions().Exists(ctx, gone.GuestID); ok {
		t.Fatal("a guest who did not come back kept its session past the grace")
	}
	if _, ok := l.GetBySecret(revoked.SessionSecret); ok {
		t.Fatal("a revoked guest came back")
	}
	// A short outage, over before the grace would have run out: the grace still starts at the
	// recovery, not at the disconnect.
	answering.Store(false)
	l.HoldDisconnect(early.GuestID, 0)
	answering.Store(true)
	ageSharedPresence(t, dbCfg, early.GuestID)
	clock.elapse(departure)
	if ok, _ := st.GuestSessions().Exists(ctx, early.GuestID); !ok {
		t.Fatal("grace counted from the disconnect, not from the recovery")
	}

	// Once guests are answered again, the sweep removes idle sessions as before.
	l.stopTimer(back.GuestID) // no heartbeat refreshes it from here
	ageSharedPresence(t, dbCfg, back.GuestID)
	if err := st.PruneShared(ctx, true); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.GuestSessions().Exists(ctx, back.GuestID); !ok {
		t.Fatal("the sweep removed an idle session while told to keep it")
	}
	if err := st.PruneShared(ctx, false); err != nil {
		t.Fatal(err)
	}
	if ok, _ := st.GuestSessions().Exists(ctx, back.GuestID); ok {
		t.Fatal("the sweep kept a session idle for ten minutes")
	}
}

// A leave timer's callback can run after its timer was stopped or replaced (Stop does not wait
// for one already started), and even before afterFunc has returned. It must act only while its
// own timer is still the session's: never end or hold a guest who came back or left again.
func TestLobbyLateLeaveTimerLeavesTheNewOneAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := NewLobbyManager(NewHub(&captureBus{}), nil)
	l.SetLeaveGrace(holdGrace)
	var fired []func()
	l.afterFunc = func(_ time.Duration, f func()) *time.Timer {
		fired = append(fired, f)
		timer := time.AfterFunc(24*time.Hour, func() {})
		t.Cleanup(func() { timer.Stop() })
		return timer
	}
	var answering atomic.Bool
	answering.Store(true)
	l.SetAvailability(func(context.Context) bool { return answering.Load() })
	now := time.Now()
	meeting := &store.Meeting{ID: "mtg_late", TenantID: store.DefaultTenantID, RoomID: "rm_late", Title: "Late"}
	windows := []store.MeetingWindow{{MeetingID: meeting.ID, StartsAt: now.Add(-time.Hour).UnixMilli(), EndsAt: now.Add(time.Hour).UnixMilli()}}
	s, err := l.Knock(ctx, &store.MeetingGuest{ID: "gst_late", TenantID: meeting.TenantID, MeetingID: meeting.ID, GuestKey: "late"}, meeting, windows, "late")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Decide(ctx, meeting.RoomID, s.GuestID, "host", true); err != nil {
		t.Fatal(err)
	}
	l.MarkConnected(s.GuestID)

	l.HandleDisconnect(s.GuestID, 0)
	l.MarkConnected(s.GuestID) // back in time: the first timer is stopped, its callback runs anyway
	answering.Store(false)
	fired[0]()
	answering.Store(true)
	if l.HeldForTest(s.GuestID) {
		t.Fatal("a stopped timer held a connected guest")
	}
	fired[0]()
	if _, ok := l.GetBySecret(s.SessionSecret); !ok {
		t.Fatal("a stopped timer ended a connected guest")
	}

	l.HandleDisconnect(s.GuestID, 0) // gone again: a new grace, which the first timer must not end
	fired[0]()
	if _, ok := l.GetBySecret(s.SessionSecret); !ok {
		t.Fatal("an earlier timer ended the guest before the new grace ran out")
	}
	fired[len(fired)-1]()
	if _, ok := l.GetBySecret(s.SessionSecret); ok {
		t.Fatal("the guest outlived the new grace")
	}
}
