package store

import (
	"fmt"
	"testing"
	"time"
)

// limitFix rings from many rooms of one org: each ring() is a fresh call by caller in its
// own room with targets as members.
type limitFix struct {
	*ringFix
	rooms   int
	devices map[string]int
}

func newLimitFix(t *testing.T) *limitFix {
	f := newRingFix(t, "usr_seed")
	return &limitFix{ringFix: f, devices: map[string]int{}}
}

// users creates n users named prefix-i with devs devices each.
func (l *limitFix) users(prefix string, n, devs int) []string {
	var out []string
	for i := range n {
		id := fmt.Sprintf("%s-%d", prefix, i)
		l.user(id)
		for range devs {
			l.device(id)
		}
		l.devices[id] = devs
		out = append(out, id)
	}
	return out
}

// call starts a call by caller in a new room with targets and rings it; it returns the
// wakes created.
func (l *limitFix) call(caller string, targets ...string) int {
	l.t.Helper()
	l.rooms++
	room := fmt.Sprintf("room-l%d", l.rooms)
	l.must(l.s.Chat().CreateRoom(l.ctx, &Room{ID: room, Kind: RoomKindChannel, CreatedBy: caller}, targets))
	cs := &CallSession{TenantID: l.tenant, RoomID: room, StartedBy: caller}
	l.must(l.s.Chat().CreateCallSession(l.ctx, cs))
	l.seat(cs.ID, caller, "")
	before := l.count(`SELECT COUNT(*) FROM call_rings`)
	l.must(l.s.Chat().CreateCallRings(l.ctx, cs, caller, false, l.seats))
	return l.count(`SELECT COUNT(*) FROM call_rings`) - before
}

func (l *limitFix) rungBy(target string) (rings, callers int) {
	return l.count(`SELECT COUNT(DISTINCT call_generation) FROM call_rings WHERE target_user_id = ?`, target),
		l.count(`SELECT COUNT(DISTINCT caller_user_id) FROM call_rings WHERE target_user_id = ?`, target)
}

func TestRingLimitDeviceFanOutAndRoomSize(t *testing.T) {
	t.Parallel()
	l := newLimitFix(t)
	target := l.users("t", 1, 7)[0]
	l.exec(`UPDATE native_push_targets SET last_ok_at = 1 WHERE session_token_hash IN (SELECT session_token_hash FROM native_push_targets WHERE user_id = ? ORDER BY session_token_hash LIMIT 2)`, target)
	if got := l.call("usr_seed", target); got != ringDevicesMax {
		t.Fatalf("fan-out %d", got)
	}
	if n := l.count(`SELECT COUNT(*) FROM call_rings r JOIN native_push_targets t ON t.session_token_hash = r.target_session_token_hash WHERE t.last_ok_at = 1`); n != 0 {
		t.Fatalf("rang %d of the oldest targets", n)
	}
	big := l.users("big", ringRoomMax, 0)
	big[0] = target
	if got := l.call("usr_seed", big...); got != 0 { // 26 members with the caller
		t.Fatalf("a room over 25 rang %d", got)
	}
	if got := l.call("usr_seed", big[:ringRoomMax-1]...); got != ringDevicesMax {
		t.Fatalf("a room of 25 rang %d", got)
	}
}

func TestRingLimitCallerStartsAndPairs(t *testing.T) {
	t.Parallel()
	l := newLimitFix(t)
	targets := l.users("t", 6, 1)
	for i := range ringCallerStarts {
		if got := l.call("usr_seed", targets[i%6]); got != 1 {
			t.Fatalf("call %d rang %d", i, got)
		}
	}
	l.user("t-new")
	l.device("t-new")
	if got := l.call("usr_seed", "t-new"); got != 0 {
		t.Fatal("31st ringing call start rang")
	}
	// Caller → target: 6 an hour.
	l.users("c", 1, 0)
	t7 := l.users("p", 1, 1)[0]
	for i := range ringCallerTarget {
		if got := l.call("c-0", t7); got != 1 {
			t.Fatalf("pair ring %d", i)
		}
	}
	if got := l.call("c-0", t7); got != 0 {
		t.Fatal("7th pair ring")
	}
	// Windows end: an hour later the caller rings again.
	l.exec(`UPDATE attempt_counters SET reset_at = 0`)
	if got := l.call("usr_seed", "t-new"); got != 1 {
		t.Fatal("window did not end")
	}
}

func TestRingLimitTargetAbsolute(t *testing.T) {
	t.Parallel()
	l := newLimitFix(t)
	target := l.users("t", 1, 1)[0]
	tx, err := l.s.db.BeginTx(l.ctx, nil)
	l.must(err)
	_, err = l.s.bumpAttemptTx(l.ctx, tx, ringKeyTarget(target), time.Hour, ringTargetTotal)
	l.must(err)
	l.must(tx.Commit())
	if got := l.call("usr_seed", target); got != 0 {
		t.Fatal("a 21st ring reached the target")
	}
}

// 30 colluders: the target is rung at most 20 times, by at most 8 callers, 10 of them repeats.
func TestRingLimitThirtyCallersOneTarget(t *testing.T) {
	t.Parallel()
	l := newLimitFix(t)
	target := l.users("t", 1, 1)[0]
	callers := l.users("c", 30, 0)
	for range ringCallerTarget {
		for _, c := range callers {
			l.call(c, target)
		}
	}
	rings, distinct := l.rungBy(target)
	if rings > ringTargetTotal || distinct != ringTargetCallers || rings != ringTargetCallers+ringTargetRepeats {
		t.Fatalf("rung %d times by %d callers", rings, distinct)
	}
}

// One caller stops at 100 wakes; 8 heavy callers stop at 800 and leave the 200 reserve to
// light callers, who get exactly that.
func TestRingLimitOrgBudgetAndReserve(t *testing.T) {
	t.Parallel()
	l := newLimitFix(t)
	targets := l.users("t", 24, 5) // 120 wakes per full room
	heavy := l.users("h", 8, 0)
	for i, h := range heavy {
		if got := l.call(h, targets...); got != ringOrgCallerWakes {
			t.Fatalf("heavy caller %d rang %d wakes", i, got)
		}
		if got := l.call(h, l.users(fmt.Sprintf("more%d-", i), 1, 1)...); got != 0 {
			t.Fatal("a caller went past 100 wakes")
		}
	}
	// A caller already at 20 wakes cannot touch the reserve.
	mid := l.users("m", 1, 0)[0]
	l.exec(`DELETE FROM attempt_counters WHERE key_hash = ?`, hashKey(ringKeyOrg(l.tenant)))
	if got := l.call(mid, l.users("x", 4, 5)...); got != 20 {
		t.Fatalf("mid caller rang %d", got)
	}
	l.exec(`UPDATE attempt_counters SET count = ? WHERE key_hash = ?`, ringOrgWakes-ringOrgReserve, hashKey(ringKeyOrg(l.tenant)))
	light := l.users("lt", 5, 5)
	if got := l.call(mid, light[0]); got != 0 {
		t.Fatal("a 20-wake caller used the reserve")
	}
	// Light callers: 40 one-target rings of 5 devices fill the reserve exactly.
	callers := l.users("l", 41, 0)
	rung := 0
	for i, c := range callers {
		rung += l.call(c, light[i%5])
	}
	if rung != ringOrgReserve {
		t.Fatalf("light callers rang %d of the reserve", rung)
	}
	if n, _, _ := l.s.attemptStateTx(l.ctx, l.s.db, ringKeyOrg(l.tenant)); n != ringOrgWakes {
		t.Fatalf("org charged %d", n)
	}
}

func hashKey(k string) string { return hashWake(k) }
