package store

import (
	"errors"
	"testing"
	"time"
)

// newMultiRingFix is a multi-mode room of org-a with an owner lease and no call yet. Its
// seats live in call_seats, so the guards get nil RingSeats.
func newMultiRingFix(t *testing.T, members ...string) (*ringFix, CallLease) {
	t.Helper()
	s, _ := callRoutingStore(t)
	f := &ringFix{t: t, s: s, ctx: t.Context(), tenant: "org-a", room: "room-m", caller: members[0], seated: map[string]bool{}}
	for _, org := range []string{"org-a", "org-b"} {
		_, err := s.Chat().EnsureTenant(f.ctx, org)
		f.must(err)
		f.must(s.Chat().ApplyTenantDirectory(f.ctx, TenantDirectoryEntry{TenantID: org, Status: TenantStatusActive, Enabled: true, Valid: true, Revision: 1}))
	}
	for _, m := range members {
		f.must(s.Users().CreateUser(f.ctx, &User{ID: m, Username: m, DisplayName: "Name " + m, SSOProvider: "kyidentity", SSOSubject: m, OrgID: f.tenant, Role: "user", Status: "active"}))
	}
	f.must(s.Chat().CreateRoom(f.ctx, &Room{ID: f.room, TenantID: f.tenant, Kind: RoomKindChannel, CreatedBy: f.caller}, members[1:]))
	l, err := s.Chat().AcquireCallRoom(f.ctx, f.tenant, f.room, "owner-a", time.Minute)
	f.must(err)
	return f, l
}

func (f *ringFix) ownedCall(l CallLease) (*CallSession, CallSeat) {
	cs := &CallSession{TenantID: f.tenant, RoomID: f.room, Mode: CallModeP2PMesh, StartedBy: f.caller, OwnerID: l.Holder, OwnerGeneration: l.Generation}
	return cs, CallSeat{UserID: f.caller, PeerID: "peer-" + f.caller, SessionHash: f.session(f.caller)}
}

func (f *ringFix) sendAllDB() []*WakeDelivery {
	f.seated = nil // RingSeats nil: read call_seats
	due, err := f.s.Chat().DueWakes(f.ctx, 0, 0, 0)
	f.must(err)
	var ids []string
	for _, w := range due {
		ids = append(ids, w.ID)
	}
	var out []*WakeDelivery
	for _, id := range ids {
		l, err := f.s.Chat().LeaseWake(f.ctx, id, "pod")
		f.must(err)
		d, err := f.s.Chat().GuardWake(f.ctx, l, nil)
		if errors.Is(err, ErrWakeDropped) {
			continue
		}
		f.must(err)
		f.must(f.s.Chat().MarkWakeSent(f.ctx, l))
		out = append(out, d)
	}
	return out
}

func TestRingMultiCreateWithFirstSeatAndJoinAnswers(t *testing.T) {
	t.Parallel()
	f, l := newMultiRingFix(t, "usr_a", "usr_b", "usr_x")
	a, b := f.device("usr_b"), f.device("usr_b")
	f.exec(`UPDATE users SET org_id = 'org-b' WHERE id = 'usr_x'`) // a cross-org member: fails closed until #112
	f.tenant = "org-b"
	f.device("usr_x")
	f.tenant = "org-a"
	cs, seat := f.ownedCall(l)
	f.must(f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs, seat, false))
	f.call = cs
	if n := f.count(`SELECT COUNT(*) FROM call_rings WHERE room_tenant_id = 'org-a' AND caller_tenant_id = 'org-a' AND target_tenant_id = 'org-a' AND target_user_id = 'usr_b'`); n != 2 ||
		f.count(`SELECT COUNT(*) FROM call_rings`) != 2 {
		t.Fatalf("rings %d", f.count(`SELECT COUNT(*) FROM call_rings`))
	}
	if n, _, _ := f.s.attemptStateTx(f.ctx, f.s.db, ringKeyOrg("org-a")); n != 2 {
		t.Fatalf("caller org charged %d", n)
	}
	if got := f.sendAllDB(); len(got) != 2 {
		t.Fatalf("sent %d", len(got))
	}
	// usr_b joins from a: PutCallSeat answers both rings in its transaction; b gets an end.
	f.must(f.s.Chat().PutCallSeat(f.ctx, cs, CallSeat{UserID: "usr_b", PeerID: "peer-b", SessionHash: a}))
	if f.state(a) != RingAnswered || f.state(b) != RingAnswered || f.ends(a) != 1 || f.ends(b) != 1 {
		t.Fatalf("join: %s %s", f.state(a), f.state(b))
	}
	// A cross-org ring (as #112 would create) is cancelled by the send guard.
	id := newRingID()
	x := mustOne(f, `SELECT session_token_hash FROM native_push_targets WHERE user_id = 'usr_x'`)
	f.exec(`INSERT INTO call_rings (id, room_tenant_id, caller_tenant_id, target_tenant_id, room_id, call_generation, caller_user_id,
		target_user_id, target_session_token_hash, state, expires_at, created_at) VALUES (?, 'org-a', 'org-a', 'org-b', ?, ?, 'usr_a', 'usr_x', ?, 'pending', ?, 1)`,
		id, f.room, cs.ID, x, f.dbNow()+ringTTL)
	tx, err := f.s.db.BeginTx(f.ctx, nil)
	f.must(err)
	now, err := f.s.nowTx(f.ctx, tx)
	f.must(err)
	f.must(f.s.insertWakeTx(f.ctx, tx, now, id, x, WakeKindRing, "", now+ringTTL))
	f.must(tx.Commit())
	if got := f.sendAllDB(); len(got) != 2 || got[0].Kind != WakeKindRingEnd || f.state(x) != RingCancelled {
		t.Fatalf("cross-org: %+v %s", got, f.state(x))
	}
}

// Multi mode admits only role=user members to calls (calls/join and PutCallSeat), so an
// org admin is never rung there, and a ring whose target became one is cancelled unsent.
func TestRingMultiNeverRingsAdmins(t *testing.T) {
	t.Parallel()
	f, l := newMultiRingFix(t, "usr_a", "usr_b", "usr_m")
	f.exec(`UPDATE users SET role = 'admin' WHERE id = 'usr_m'`)
	b := f.device("usr_b")
	f.device("usr_m")
	cs, seat := f.ownedCall(l)
	f.must(f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs, seat, false))
	f.call = cs
	if n := f.count(`SELECT COUNT(*) FROM call_rings`); n != 1 || f.count(`SELECT COUNT(*) FROM call_rings WHERE target_user_id = 'usr_m'`) != 0 {
		t.Fatalf("rings %d, admin rung", n)
	}
	f.exec(`UPDATE users SET role = 'admin' WHERE id = 'usr_b'`)
	if got := f.sendAllDB(); len(deliveredTo(got, WakeKindRing)) != 0 || f.state(b) != RingCancelled {
		t.Fatalf("admin target sent %d, state %s", len(deliveredTo(got, WakeKindRing)), f.state(b))
	}
}

func TestRingMultiAbortedStartLeavesNoRows(t *testing.T) {
	t.Parallel()
	f, l := newMultiRingFix(t, "usr_a", "usr_b")
	f.device("usr_b")
	cs, seat := f.ownedCall(l)
	cs.OwnerGeneration++ // a stale owner: the start aborts
	if err := f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs, seat, false); !errors.Is(err, ErrCallOwnerLost) {
		t.Fatal(err)
	}
	cs, _ = f.ownedCall(l)
	seat.SessionHash = "no-such-session" // the first seat is refused: the start aborts
	if err := f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs, seat, false); err == nil {
		t.Fatal("started")
	}
	if n := f.count(`SELECT COUNT(*) FROM call_rings`) + f.count(`SELECT COUNT(*) FROM push_wakes`) + f.count(`SELECT COUNT(*) FROM attempt_counters`) + f.count(`SELECT COUNT(*) FROM call_sessions`); n != 0 {
		t.Fatalf("rows %d", n)
	}
}

func TestRingMultiCallerLeaveAndCallEndCancel(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"caller leaves", "call ends", "stale owner"} {
		f, l := newMultiRingFix(t, "usr_a", "usr_b")
		b := f.device("usr_b")
		cs, seat := f.ownedCall(l)
		f.must(f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs, seat, false))
		f.call = cs
		f.sendAllDB()
		switch end {
		case "caller leaves":
			// Someone else's seat in the same transaction changes nothing for the caller's rings.
			f.must(f.s.Chat().QueueOwnedCallSeatRemoval(f.ctx, cs, CallSeat{UserID: "usr_b", PeerID: "gone", SessionHash: "gone"}, seat))
		case "call ends":
			f.must(f.s.Chat().EndOwnedCallSession(f.ctx, cs, 0))
		case "stale owner":
			stale := *cs
			stale.OwnerGeneration++
			if err := f.s.Chat().CancelCallRings(f.ctx, &stale, ""); !errors.Is(err, ErrCallOwnerLost) || f.state(b) != RingRinging {
				t.Fatalf("stale owner cancelled: %v", err)
			}
			f.must(f.s.Chat().CancelCallRings(f.ctx, cs, ""))
		}
		if f.state(b) != RingCancelled || f.ends(b) != 1 {
			t.Fatalf("%s: %s ends %d", end, f.state(b), f.ends(b))
		}
	}
}

func TestRingMultiAnswerBindsSeatToGeneration(t *testing.T) {
	t.Parallel()
	f, l := newMultiRingFix(t, "usr_a", "usr_b")
	a, b := f.device("usr_b"), f.device("usr_b")
	cs, seat := f.ownedCall(l)
	f.must(f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs, seat, false))
	f.call = cs
	f.sendAllDB()
	ringA, _, _ := f.ringOf(a)
	ringB, _, _ := f.ringOf(b)
	ans := func(ring, sess string) RingAnswer {
		return RingAnswer{RingID: ring, SessionHash: sess, UserID: "usr_b", UserTenantID: "org-a", RoomID: f.room, RoomTenantID: "org-a"}
	}
	join, err := f.s.Chat().PutCallSeatForRing(f.ctx, cs, CallSeat{UserID: "usr_b", PeerID: "peer-b", SessionHash: a}, ans(ringA, a))
	if err != nil || join.CallID != cs.ID || join.AlreadySeated || f.state(a) != RingAnswered || f.state(b) != RingAnswered || f.ends(a) != 0 || f.ends(b) != 1 {
		t.Fatalf("answer %+v %v", join, err)
	}
	if f.count(`SELECT COUNT(*) FROM call_seats WHERE call_id = ? AND session_hash = ?`, cs.ID, a) != 1 {
		t.Fatal("seat not admitted")
	}
	// A retry must name the seat's own peer: another peer is refused and the seat is kept.
	if _, err := f.s.Chat().PutCallSeatForRing(f.ctx, cs, CallSeat{UserID: "usr_b", PeerID: "peer-b2", SessionHash: a}, ans(ringA, a)); !errors.Is(err, ErrCallStateStale) {
		t.Fatalf("retry with a new peer: %v", err)
	}
	if f.count(`SELECT COUNT(*) FROM call_seats WHERE call_id = ? AND session_hash = ? AND peer_id = 'peer-b'`, cs.ID, a) != 1 {
		t.Fatal("a retry with a new peer moved the seat")
	}
	if again, err := f.s.Chat().PutCallSeatForRing(f.ctx, cs, CallSeat{UserID: "usr_b", PeerID: "peer-b", SessionHash: a}, ans(ringA, a)); err != nil || !again.AlreadySeated || f.ends(b) != 1 {
		t.Fatalf("retry %+v %v", again, err)
	}
	if _, err := f.s.Chat().PutCallSeatForRing(f.ctx, cs, CallSeat{UserID: "usr_b", PeerID: "peer-b3", SessionHash: b}, ans(ringB, b)); !errors.Is(err, ErrRingEnded) {
		t.Fatalf("other device: %v", err)
	}

	// Generation 1 ends and generation 2 starts: a delayed answer joins neither.
	f.must(f.s.Chat().EndOwnedCallSession(f.ctx, cs, 0))
	c := f.device("usr_b")
	cs2, seat2 := f.ownedCall(l)
	f.must(f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs2, seat2, false))
	f.call = cs2
	ringC, _, _ := f.ringOf(c)
	f.must(f.s.Chat().EndOwnedCallSession(f.ctx, cs2, 0))
	cs3, seat3 := f.ownedCall(l)
	f.must(f.s.Chat().CreateOwnedCallSession(f.ctx, cs3, seat3))
	rings := f.count(`SELECT COUNT(*) FROM call_rings`)
	if _, err := f.s.Chat().PutCallSeatForRing(f.ctx, cs3, CallSeat{UserID: "usr_b", PeerID: "peer-c", SessionHash: c}, ans(ringC, c)); !errors.Is(err, ErrRingEnded) {
		t.Fatalf("changed generation: %v", err)
	}
	if f.count(`SELECT COUNT(*) FROM call_seats WHERE call_id = ? AND user_id = 'usr_b'`, cs3.ID) != 0 || f.count(`SELECT COUNT(*) FROM call_rings`) != rings {
		t.Fatal("joined the replacement call")
	}
}
