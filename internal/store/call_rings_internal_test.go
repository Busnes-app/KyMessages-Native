package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// ringFix is a single-mode room whose first member starts a call; seats are in memory, as
// the single-mode CallManager keeps them.
type ringFix struct {
	t      *testing.T
	s      *SQLStore
	ctx    context.Context
	tenant string
	room   string
	caller string
	call   *CallSession
	seated map[string]bool
	n      int
}

func newRingFix(t *testing.T, members ...string) *ringFix {
	t.Helper()
	s, _ := callRoutingStore(t)
	f := &ringFix{t: t, s: s, ctx: context.Background(), tenant: DefaultTenantID, room: "room-1", caller: members[0], seated: map[string]bool{}}
	for _, m := range members {
		f.user(m)
	}
	f.must(s.Chat().CreateRoom(f.ctx, &Room{ID: f.room, Kind: RoomKindChannel, CreatedBy: f.caller}, members[1:]))
	f.startCall()
	return f
}

func (f *ringFix) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *ringFix) user(id string) {
	f.t.Helper()
	f.must(f.s.Users().CreateUser(f.ctx, &User{ID: id, Username: id, DisplayName: "Name " + id, Role: "user", Status: "active", CreatedAt: time.Now()}))
}

// startCall ends the current call (if any) and starts the next generation, caller seated.
func (f *ringFix) startCall() *CallSession {
	f.t.Helper()
	if f.call != nil {
		f.must(f.s.Chat().EndCallSession(f.ctx, f.tenant, f.call.ID, 0))
	}
	f.call = &CallSession{TenantID: f.tenant, RoomID: f.room, StartedBy: f.caller, StartedAt: nowMilli() + int64(f.n)}
	f.n++
	f.must(f.s.Chat().CreateCallSession(f.ctx, f.call))
	f.seat(f.call.ID, f.caller, "")
	return f.call
}

func (f *ringFix) seat(callID, user, session string) {
	f.seated[callID+"/"+user] = true
	f.seated[callID+"/"+user+"/"+session] = true
}

func (f *ringFix) seats(callID, user, session string) bool {
	if session == "" {
		return f.seated[callID+"/"+user]
	}
	return f.seated[callID+"/"+user+"/"+session]
}

func (f *ringFix) session(user string) string {
	f.t.Helper()
	f.n++
	hash := fmt.Sprintf("s%d-%s", f.n, user)
	f.must(f.s.Sessions().CreateSession(f.ctx, &Session{TokenHash: hash, UserID: user, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}, ""))
	return hash
}

// device registers an FCM target on a new session of user and returns the session hash.
func (f *ringFix) device(user string) string {
	f.t.Helper()
	sess := f.session(user)
	_, err := f.s.Chat().UpsertNativePushTarget(f.ctx, &NativePushTarget{TenantID: f.tenant, UserID: user, SessionHash: sess,
		Transport: NativeTransportFCM, Token: "fcm-token-" + sess, Capabilities: NativeCapabilityRing}, 10)
	f.must(err)
	return sess
}

func (f *ringFix) upDevice(user string) string {
	f.t.Helper()
	sess := f.session(user)
	_, err := f.s.Chat().UpsertNativePushTarget(f.ctx, &NativePushTarget{TenantID: f.tenant, UserID: user, SessionHash: sess,
		Transport: NativeTransportUnifiedPush, Token: "https://up.example/topic-" + sess, P256DH: "BPublicKey-" + sess,
		Auth: "up-auth-secret-" + sess, Capabilities: NativeCapabilityRing}, 10)
	f.must(err)
	return sess
}

func (f *ringFix) ring() {
	f.t.Helper()
	f.must(f.s.Chat().CreateCallRings(f.ctx, f.call, f.caller, true, f.seats))
}

func (f *ringFix) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.s.db.ExecContext(f.ctx, f.s.rebind(q), args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *ringFix) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	f.must(f.s.db.QueryRowContext(f.ctx, f.s.rebind(q), args...).Scan(&n))
	return n
}

// ringOf is the current generation's ring to session: id, state and whether it was sent.
func (f *ringFix) ringOf(session string) (string, string, bool) {
	f.t.Helper()
	var id, state string
	var sent bool
	f.must(f.s.db.QueryRowContext(f.ctx, f.s.rebind(`SELECT id, state, sent_at IS NOT NULL FROM call_rings WHERE call_generation = ? AND target_session_token_hash = ?`),
		f.call.ID, session).Scan(&id, &state, &sent))
	return id, state, sent
}

func (f *ringFix) state(session string) string { _, st, _ := f.ringOf(session); return st }

// expire runs the 1 s expiry and returns the calls it reports as no answer.
func (f *ringFix) expire() []NoAnswerCall {
	f.t.Helper()
	n, err := f.s.Chat().ExpireDueRings(f.ctx)
	f.must(err)
	return n
}

// ends counts session's ring_end wakes for the current generation.
func (f *ringFix) ends(session string) int {
	return f.count(`SELECT COUNT(*) FROM push_wakes w JOIN call_rings r ON r.id = w.ring_id WHERE w.kind = 'ring_end' AND r.call_generation = ? AND w.target_session_token_hash = ?`, f.call.ID, session)
}

// sendAll leases, guards and marks sent every due wake, as one worker pass would.
func (f *ringFix) sendAll() []*WakeDelivery {
	f.t.Helper()
	due, err := f.s.Chat().DueWakes(f.ctx, 0, 0, 0)
	f.must(err)
	var ids []string
	for _, w := range due {
		ids = append(ids, w.ID)
	}
	var out []*WakeDelivery
	for _, id := range ids {
		l, err := f.s.Chat().LeaseWake(f.ctx, id, "worker-1")
		f.must(err)
		d, err := f.s.Chat().GuardWake(f.ctx, l, f.seats)
		if errors.Is(err, ErrWakeDropped) {
			continue
		}
		f.must(err)
		f.must(f.s.Chat().MarkWakeSent(f.ctx, l))
		out = append(out, d)
	}
	return out
}

func deliveredTo(ds []*WakeDelivery, kind string) map[string]*WakeDelivery {
	out := map[string]*WakeDelivery{}
	for _, d := range ds {
		if d.Kind == kind {
			out[d.Token] = d
		}
	}
	return out
}

var wakeShape = regexp.MustCompile(`^\{"w":"[A-Za-z0-9_-]{43}"\}$`)

func TestRingWakePayloadGolden(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	sess := f.device("usr_b")
	f.ring()
	ring := f.sendAll()
	f.must(f.s.Chat().RingTargetJoined(f.ctx, f.call.ID, "usr_b"))
	end := f.sendAll()
	if len(ring) != 1 || len(end) != 1 || ring[0].Kind != WakeKindRing || end[0].Kind != WakeKindRingEnd {
		t.Fatalf("deliveries: %+v %+v", ring, end)
	}
	a, b := WakePayload(ring[0].Wake), WakePayload(end[0].Wake)
	if !wakeShape.Match(a) || !wakeShape.Match(b) || len(a) != len(b) || string(a) == string(b) {
		t.Fatalf("payloads %s %s", a, b)
	}
	var keys map[string]any
	if err := json.Unmarshal(a, &keys); err != nil || len(keys) != 1 {
		t.Fatalf("payload keys %v %v", keys, err)
	}
	ringID, _, _ := f.ringOf(sess)
	for _, leak := range []string{f.tenant, f.room, "usr_a", "usr_b", f.call.ID, ringID, sess} {
		if strings.Contains(string(a), leak) || strings.Contains(string(b), leak) {
			t.Fatalf("payload names %q", leak)
		}
	}
}

// rowText reads every push_wakes and call_rings row as one string, as a dump would.
func (f *ringFix) rowText() string {
	f.t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT id || '|' || wake_hash || '|' || COALESCE(wake_sealed,'') || '|' || COALESCE(target_snapshot_sealed,'') || '|' || ring_id || '|' || kind FROM push_wakes`,
		`SELECT id || '|' || room_id || '|' || call_generation || '|' || target_session_token_hash || '|' || state FROM call_rings`,
	} {
		rows, err := f.s.db.QueryContext(f.ctx, q)
		f.must(err)
		vals, err := scanStrings(rows)
		f.must(err)
		b.WriteString(strings.Join(vals, "\n"))
	}
	return b.String()
}

func TestRingWakesAreSealedAndNeedAKey(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	sess := f.upDevice("usr_b")
	f.ring()
	if n := f.count(`SELECT COUNT(*) FROM push_wakes WHERE wake_sealed LIKE 'v1:%' AND kind = 'ring'`); n != 1 {
		t.Fatalf("sealed ring wakes = %d", n)
	}
	l, err := f.s.Chat().LeaseWake(f.ctx, mustOne(f, `SELECT id FROM push_wakes`), "w")
	f.must(err)
	d, err := f.s.Chat().GuardWake(f.ctx, l, f.seats)
	f.must(err)
	f.must(f.s.Chat().DeleteNativePushTarget(f.ctx, sess)) // queues the end with a snapshot
	dump := f.rowText()
	for _, secret := range []string{d.Wake, d.Token, d.Auth} {
		if secret == "" || strings.Contains(dump, secret) {
			t.Fatalf("dump holds %q:\n%s", secret, dump)
		}
	}
	if !strings.Contains(dump, hashWake(d.Wake)) {
		t.Fatal("wake_hash missing")
	}

	// Without a key nothing rings and nothing is written.
	noKey := &SQLStore{db: f.s.db, readDB: f.s.db, driver: f.s.driver, nativeToken: f.s.nativeToken, nativeAuth: f.s.nativeAuth}
	noKey.chat = &chatStore{store: noKey}
	f.startCall()
	before := f.count(`SELECT COUNT(*) FROM call_rings`)
	f.must(noKey.chat.CreateCallRings(f.ctx, f.call, f.caller, false, f.seats))
	f.device("usr_b")
	f.must(noKey.chat.CreateCallRings(f.ctx, f.call, f.caller, false, f.seats))
	if n := f.count(`SELECT COUNT(*) FROM call_rings`); n != before {
		t.Fatalf("rang without a key: %d rows", n-before)
	}
}

func mustOne(f *ringFix, q string, args ...any) string {
	f.t.Helper()
	var v string
	f.must(f.s.db.QueryRowContext(f.ctx, f.s.rebind(q), args...).Scan(&v))
	return v
}

func TestRingCreateTargetsAndTenantFields(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_muted", "usr_bot", "usr_off", "usr_nocap", "usr_old")
	b := f.device("usr_b")
	f.device("usr_a") // the caller's own device never rings
	f.must(f.s.Chat().UpdateRoomNotifyMode(f.ctx, f.tenant, f.room, "usr_muted", NotifyModeMute))
	f.device("usr_muted")
	f.exec(`UPDATE users SET role = 'bot' WHERE id = 'usr_bot'`)
	f.device("usr_bot")
	f.device("usr_off")
	f.exec(`UPDATE users SET status = 'disabled' WHERE id = 'usr_off'`)
	nocap := f.device("usr_nocap")
	f.exec(`UPDATE native_push_targets SET capabilities = 'other.v1' WHERE session_token_hash = ?`, nocap)
	old := f.device("usr_old")
	f.exec(`UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, time.Now().UTC().Add(-time.Minute), old)
	f.ring()
	if n := f.count(`SELECT COUNT(*) FROM call_rings`); n != 1 {
		t.Fatalf("rings = %d, want only usr_b", n)
	}
	var room, caller, target, state string
	var video int
	var expires, created int64
	f.must(f.s.db.QueryRowContext(f.ctx, `SELECT room_tenant_id, caller_tenant_id, target_tenant_id, state, video, expires_at, created_at FROM call_rings`).
		Scan(&room, &caller, &target, &state, &video, &expires, &created))
	if room != f.tenant || caller != f.tenant || target != f.tenant || state != RingPending || video != 1 || expires-created != ringTTL {
		t.Fatalf("ring row %s %s %s %s %d %d", room, caller, target, state, video, expires-created)
	}
	if id, _, _ := f.ringOf(b); len(id) != 32 || f.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring' AND expires_at = ?`, expires) != 1 {
		t.Fatalf("ring id %q or wake", id)
	}
	// A second create for the same generation rings nobody again.
	f.ring()
	if n := f.count(`SELECT COUNT(*) FROM call_rings`); n != 1 {
		t.Fatalf("re-rang within a generation: %d", n)
	}
}

func TestRingGuestsBotsAndOutsidersDontRing(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_bot")
	f.device("usr_b")
	f.exec(`UPDATE users SET role = 'bot' WHERE id = 'usr_bot'`)
	f.user("usr_outsider")
	for _, caller := range []string{"usr_bot", "usr_outsider", "guest-1"} {
		f.seat(f.call.ID, caller, "")
		f.must(f.s.Chat().CreateCallRings(f.ctx, f.call, caller, false, f.seats))
	}
	// A caller without a seat in this call does not ring either.
	delete(f.seated, f.call.ID+"/usr_a")
	f.ring()
	if n := f.count(`SELECT COUNT(*) FROM call_rings`) + f.count(`SELECT COUNT(*) FROM push_wakes`) + f.count(`SELECT COUNT(*) FROM attempt_counters`); n != 0 {
		t.Fatalf("rows = %d", n)
	}
}

// Admins are human members: they ring and are rung (owner, 11 Dec). Bots never are.
func TestRingAdminsRingAndAreRung(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_admin", "usr_bot")
	f.exec(`UPDATE users SET role = 'admin' WHERE id IN ('usr_a', 'usr_admin')`)
	f.exec(`UPDATE users SET role = 'bot' WHERE id = 'usr_bot'`)
	admin := f.device("usr_admin")
	f.device("usr_bot")
	f.ring()
	if n := f.count(`SELECT COUNT(*) FROM call_rings`); n != 1 || f.state(admin) != RingPending {
		t.Fatalf("rings = %d, admin state %q", n, f.state(admin))
	}
	if sent := f.sendAll(); len(deliveredTo(sent, WakeKindRing)) != 1 || f.state(admin) != RingRinging {
		t.Fatalf("admin was not rung: %d sends, state %q", len(sent), f.state(admin))
	}
}

func TestRingAnswerBeforeSendGuardSendsNothing(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	f.ring()
	// Answered from the web; the in-memory seat lands after the ring row changed.
	f.must(f.s.Chat().RingTargetJoined(f.ctx, f.call.ID, "usr_b"))
	if got := f.sendAll(); len(got) != 0 {
		t.Fatalf("sent %d wakes after the answer", len(got))
	}
	if st := f.state(b); st != RingAnswered || f.ends(b) != 0 {
		t.Fatalf("state %s ends %d", st, f.ends(b))
	}
	if n := f.count(`SELECT COUNT(*) FROM push_wakes WHERE wake_sealed IS NOT NULL`); n != 0 {
		t.Fatalf("unsent wakes keep sealed ids: %d", n)
	}
}

func TestRingEndsReachOtherDevicesAfterAnswer(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	a, b, c := f.device("usr_b"), f.device("usr_b"), f.upDevice("usr_b")
	f.ring()
	rings := deliveredTo(f.sendAll(), WakeKindRing)
	if len(rings) != 3 {
		t.Fatalf("rang %d devices", len(rings))
	}
	ringA, _, _ := f.ringOf(a)
	join, err := f.s.Chat().AnswerRing(f.ctx, RingAnswer{RingID: ringA, SessionHash: a, UserID: "usr_b", RoomID: f.room}, f.seats)
	if err != nil || join.CallID != f.call.ID || join.AlreadySeated {
		t.Fatalf("answer: %+v %v", join, err)
	}
	f.seat(f.call.ID, "usr_b", a)
	ends := deliveredTo(f.sendAll(), WakeKindRingEnd)
	if len(ends) != 2 || ends["fcm-token-"+b] == nil || ends["https://up.example/topic-"+c] == nil || f.ends(a) != 0 {
		t.Fatalf("ends to %v", ends)
	}
	if e := ends["https://up.example/topic-"+c]; e.P256DH == "" || e.Auth == "" || e.TargetID == "" {
		t.Fatalf("unifiedpush end %+v", e)
	}
	// B and C claim the final state, unchanged, with no metadata; A was never sent an end.
	for s, token := range map[string]string{b: "fcm-token-" + b, c: "https://up.example/topic-" + c} {
		claim, err := f.s.Chat().ClaimWake(f.ctx, ends[token].Wake, s, f.seats)
		if err != nil || claim.State != RingAnswered || claim.Live || claim.RoomID != "" || claim.CallerName != "" || claim.Kind != WakeKindRingEnd {
			t.Fatalf("claim %s: %+v %v", s, claim, err)
		}
	}
}

func TestRingNeverSentQueuesNoEndAndCallEndCancelsUnsent(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	f.ring()
	gen := f.call.ID
	f.startCall() // ends gen
	if st := f.count(`SELECT COUNT(*) FROM call_rings WHERE call_generation = ? AND state = 'cancelled' AND sent_at IS NULL`, gen); st != 1 {
		t.Fatalf("cancelled unsent = %d", st)
	}
	if got := f.sendAll(); len(got) != 0 || f.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring_end'`) != 0 {
		t.Fatalf("sent %d, ends %d", len(got), f.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring_end'`))
	}
	_ = b
}

func TestRingStaleWakeClaimReturnsFinalState(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	f.ring()
	l, err := f.s.Chat().LeaseWake(f.ctx, mustOne(f, `SELECT id FROM push_wakes`), "w")
	f.must(err)
	d, err := f.s.Chat().GuardWake(f.ctx, l, f.seats) // the guard commits ...
	f.must(err)
	f.must(f.s.Chat().CancelCallRings(f.ctx, f.call, "")) // ... then the call ends before FCM accepts
	f.must(f.s.Chat().MarkWakeSent(f.ctx, l))
	claim, err := f.s.Chat().ClaimWake(f.ctx, d.Wake, b, f.seats)
	if err != nil || claim.State != RingCancelled || claim.Live || claim.RoomID != "" {
		t.Fatalf("claim %+v %v", claim, err)
	}
	if f.ends(b) != 1 {
		t.Fatal("a sent ring that was cancelled queues its end")
	}
}

func TestRingClaimFencing(t *testing.T) {
	t.Parallel()
	cases := map[string]func(f *ringFix, b string){
		"call ended":  func(f *ringFix, _ string) { f.exec(`UPDATE call_sessions SET ended_at = 1 WHERE id = ?`, f.call.ID) },
		"caller left": func(f *ringFix, _ string) { delete(f.seated, f.call.ID+"/usr_a") },
		"removed":     func(f *ringFix, _ string) { f.exec(`DELETE FROM room_members WHERE user_id = 'usr_b'`) },
		"muted": func(f *ringFix, _ string) {
			f.exec(`UPDATE room_members SET notify_mode = 'mute' WHERE user_id = 'usr_b'`)
		},
		"cross-org":    func(f *ringFix, _ string) { f.exec(`UPDATE call_rings SET target_tenant_id = 'org-b'`) },
		"joined":       func(f *ringFix, _ string) { f.seat(f.call.ID, "usr_b", "web") },
		"room closed":  func(f *ringFix, _ string) { f.exec(`UPDATE rooms SET closed_at = 1`) },
		"expired (45)": func(f *ringFix, _ string) { f.exec(`UPDATE call_rings SET expires_at = 1`) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRingFix(t, "usr_a", "usr_b")
			b := f.device("usr_b")
			f.ring()
			d := f.sendAll()[0]
			live, err := f.s.Chat().ClaimWake(f.ctx, d.Wake, b, f.seats)
			if err != nil || !live.Live || live.RoomID != f.room || live.CallerUserID != "usr_a" || live.CallerName != "Name usr_a" || !live.Video {
				t.Fatalf("live claim %+v %v", live, err)
			}
			change(f, b)
			claim, err := f.s.Chat().ClaimWake(f.ctx, d.Wake, b, f.seats)
			want := RingCancelled
			if name == "expired (45)" {
				want = RingExpired
			}
			if err != nil || claim.State != want || claim.Live || claim.RoomID != "" || claim.CallerUserID != "" || f.state(b) != want || f.ends(b) != 1 {
				t.Fatalf("claim %+v %v state %s ends %d", claim, err, f.state(b), f.ends(b))
			}
			// Idempotent; another session or an unknown wake is 404; 60 s after the end too.
			if again, err := f.s.Chat().ClaimWake(f.ctx, d.Wake, b, f.seats); err != nil || again.State != want {
				t.Fatalf("again %+v %v", again, err)
			}
			if _, err := f.s.Chat().ClaimWake(f.ctx, d.Wake, f.device("usr_b"), f.seats); !errors.Is(err, ErrNotFound) {
				t.Fatalf("other session: %v", err)
			}
			if _, err := f.s.Chat().ClaimWake(f.ctx, newWake(), b, f.seats); !errors.Is(err, ErrNotFound) {
				t.Fatalf("unknown wake: %v", err)
			}
			f.exec(`UPDATE call_rings SET ended_at = ended_at - ?`, ringEndTTL)
			if _, err := f.s.Chat().ClaimWake(f.ctx, d.Wake, b, f.seats); !errors.Is(err, ErrNotFound) {
				t.Fatalf("after 60 s: %v", err)
			}
		})
	}
}

func TestRingTargetAuthorizationRaceBeforeSend(t *testing.T) {
	t.Parallel()
	for _, change := range []string{
		`DELETE FROM room_members WHERE user_id = 'usr_b'`,
		`UPDATE room_members SET notify_mode = 'mute' WHERE user_id = 'usr_b'`,
		`UPDATE call_rings SET target_tenant_id = 'org-b'`,           // a cross-org ring: no LiveCrossOrgContact yet
		`UPDATE users SET status = 'disabled' WHERE id = 'usr_b'`,    // the session would not authenticate
		`UPDATE sessions SET expires_at = ? WHERE user_id = 'usr_b'`, // expired, row not yet swept
	} {
		f := newRingFix(t, "usr_a", "usr_b")
		b := f.device("usr_b")
		f.ring()
		if strings.Contains(change, "?") {
			f.exec(change, time.Now().UTC().Add(-time.Minute))
		} else {
			f.exec(change)
		}
		if got := f.sendAll(); len(got) != 0 || f.state(b) != RingCancelled || f.ends(b) != 0 {
			t.Fatalf("%s: sent %d, state %s", change, len(got), f.state(b))
		}
	}
}

func TestRingFinalStatesAreNeverRewritten(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	a, b := f.device("usr_b"), f.device("usr_b")
	f.ring()
	f.sendAll()
	f.seat(f.call.ID, "usr_b", a)
	f.must(f.s.Chat().RingTargetJoined(f.ctx, f.call.ID, "usr_b"))
	end := deliveredTo(f.sendAll(), WakeKindRingEnd)["fcm-token-"+b]
	delete(f.seated, f.call.ID+"/usr_a") // the caller leaves, the call ends, time runs out
	f.must(f.s.Chat().CancelCallRings(f.ctx, f.call, ""))
	f.exec(`UPDATE call_rings SET expires_at = 1`)
	f.expire()
	if _, err := f.s.Chat().SweepRings(f.ctx, f.seats); err != nil {
		f.t.Fatal(err)
	}
	ringB, _, _ := f.ringOf(b)
	if st, err := f.s.Chat().DeclineRing(f.ctx, ringB, b, "usr_b", ""); err != nil || st != RingAnswered {
		t.Fatalf("decline %s %v", st, err)
	}
	claim, err := f.s.Chat().ClaimWake(f.ctx, end.Wake, b, f.seats)
	if err != nil || claim.State != RingAnswered || f.state(a) != RingAnswered || f.ends(b) != 1 {
		t.Fatalf("claim %+v %v", claim, err)
	}
}

func TestRingReconcileEndsRingsWhoseGenerationIsGone(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	b, c := f.device("usr_b"), f.device("usr_c")
	f.ring()
	l, err := f.s.Chat().LeaseWake(f.ctx, mustOne(f, `SELECT w.id FROM push_wakes w JOIN call_rings r ON r.id = w.ring_id WHERE r.target_session_token_hash = ?`, b), "w")
	f.must(err)
	_, err = f.s.Chat().GuardWake(f.ctx, l, f.seats)
	f.must(err)
	// The owner dies: the call row goes with no end function run.
	f.exec(`DELETE FROM call_sessions WHERE id = ?`, f.call.ID)
	if _, err := f.s.Chat().SweepRings(f.ctx, f.seats); err != nil {
		f.t.Fatal(err)
	}
	if f.state(b) != RingCancelled || f.state(c) != RingCancelled || f.ends(b) != 1 || f.ends(c) != 0 {
		t.Fatalf("states %s %s ends %d %d", f.state(b), f.state(c), f.ends(b), f.ends(c))
	}
	if got := f.sendAll(); len(got) != 1 || got[0].Kind != WakeKindRingEnd {
		t.Fatalf("after reconcile: %+v", got)
	}
}

func TestRingOutboxLeaseAndTakeover(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	f.device("usr_b")
	f.ring()
	id := mustOne(f, `SELECT id FROM push_wakes`)
	l1, err1 := f.s.Chat().LeaseWake(f.ctx, id, "pod-1")
	_, err2 := f.s.Chat().LeaseWake(f.ctx, id, "pod-2")
	if err1 != nil || !errors.Is(err2, ErrWakeLeaseLost) {
		t.Fatalf("two workers: %v %v", err1, err2)
	}
	d1, err := f.s.Chat().GuardWake(f.ctx, l1, f.seats)
	f.must(err)
	f.must(f.s.Chat().RenewWakeLease(f.ctx, l1))
	// pod-1 crashes after the provider accepted the wake; its lease runs out.
	f.exec(`UPDATE push_wakes SET lease_until = 1 WHERE id = ?`, id)
	l2, err := f.s.Chat().LeaseWake(f.ctx, id, "pod-2")
	f.must(err)
	if err := f.s.Chat().RenewWakeLease(f.ctx, l1); !errors.Is(err, ErrWakeLeaseLost) {
		t.Fatalf("stale renew: %v", err)
	}
	if err := f.s.Chat().MarkWakeSent(f.ctx, l1); !errors.Is(err, ErrWakeLeaseLost) {
		t.Fatalf("stale mark: %v", err)
	}
	d2, err := f.s.Chat().GuardWake(f.ctx, l2, f.seats)
	if err != nil || d2.Wake != d1.Wake || d2.Token != d1.Token {
		t.Fatalf("takeover rebuilt %+v from wake_sealed: %v", d2, err)
	}
	f.must(f.s.Chat().MarkWakeSent(f.ctx, l2))
	if n := f.count(`SELECT COUNT(*) FROM push_wakes WHERE id = ? AND sent_at IS NOT NULL AND wake_sealed IS NULL AND target_snapshot_sealed IS NULL`, id); n != 1 {
		t.Fatal("wake_sealed kept after send")
	}
	if _, err := f.s.Chat().LeaseWake(f.ctx, id, "pod-3"); !errors.Is(err, ErrWakeLeaseLost) {
		t.Fatalf("sent wake leased again: %v", err)
	}
}

func TestRingOutboxRaceSendsOnce(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	f.device("usr_b")
	f.ring()
	id := mustOne(f, `SELECT id FROM push_wakes`)
	type res struct {
		d   *WakeDelivery
		err error
	}
	out := make(chan res, 2)
	for _, pod := range []string{"pod-1", "pod-2"} {
		go func() {
			l, err := f.s.Chat().LeaseWake(f.ctx, id, pod)
			if err != nil {
				out <- res{err: err}
				return
			}
			d, err := f.s.Chat().GuardWake(f.ctx, l, f.seats)
			if err == nil {
				err = f.s.Chat().MarkWakeSent(f.ctx, l)
			}
			out <- res{d, err}
		}()
	}
	sent := 0
	for range 2 {
		r := <-out
		if r.err == nil && r.d != nil {
			sent++
		} else if !errors.Is(r.err, ErrWakeLeaseLost) {
			t.Fatal(r.err)
		}
	}
	if sent != 1 {
		t.Fatalf("sent %d times", sent)
	}
}

func TestRingRetentionAndExpiry(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	f.ring()
	now := f.dbNow()
	f.exec(`UPDATE call_rings SET expires_at = ?`, now-1)
	f.exec(`UPDATE push_wakes SET expires_at = ?`, now-1)
	f.expire()
	if f.state(b) != RingExpired {
		t.Fatal("not expired")
	}
	if _, err := f.s.Chat().SweepRings(f.ctx, f.seats); err != nil {
		f.t.Fatal(err)
	}
	if n := f.count(`SELECT COUNT(*) FROM push_wakes WHERE wake_sealed IS NOT NULL OR target_snapshot_sealed IS NOT NULL`); n != 0 {
		t.Fatalf("expired wakes keep sealed values: %d", n)
	}
	// A wake 9 minutes past expiry stays; at 10 it goes. A ring 23 h after ending stays; at 24 it goes.
	f.exec(`UPDATE push_wakes SET expires_at = ?`, now-wakeRetention+60_000)
	f.exec(`UPDATE call_rings SET ended_at = ?`, now-ringRetention+60_000)
	if _, err := f.s.Chat().SweepRings(f.ctx, f.seats); err != nil {
		f.t.Fatal(err)
	}
	if f.count(`SELECT COUNT(*) FROM push_wakes`) != 1 || f.count(`SELECT COUNT(*) FROM call_rings`) != 1 {
		t.Fatal("retained rows went early")
	}
	f.exec(`UPDATE push_wakes SET expires_at = ?`, now-wakeRetention-1)
	f.exec(`UPDATE call_rings SET ended_at = ?`, now-ringRetention-1)
	if _, err := f.s.Chat().SweepRings(f.ctx, f.seats); err != nil {
		f.t.Fatal(err)
	}
	if f.count(`SELECT COUNT(*) FROM push_wakes`) != 0 || f.count(`SELECT COUNT(*) FROM call_rings`) != 0 {
		t.Fatal("rows outlived retention")
	}
}

func TestRingDecline(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	a, b := f.device("usr_b"), f.device("usr_b")
	c := f.device("usr_c")
	f.ring()
	f.sendAll()
	ringA, _, _ := f.ringOf(a)
	for _, who := range []struct{ sess, user, org string }{{b, "usr_b", ""}, {c, "usr_b", ""}, {a, "usr_c", ""}, {a, "usr_b", "org-x"}} {
		if _, err := f.s.Chat().DeclineRing(f.ctx, ringA, who.sess, who.user, who.org); !errors.Is(err, ErrNotFound) {
			t.Fatalf("decline as %+v: %v", who, err)
		}
	}
	if _, err := f.s.Chat().DeclineRing(f.ctx, "unknown", a, "usr_b", ""); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	st, err := f.s.Chat().DeclineRing(f.ctx, ringA, a, "usr_b", "")
	if err != nil || st != RingDeclined || f.state(b) != RingDeclined || f.state(c) != RingRinging || f.ends(a) != 1 || f.ends(b) != 1 {
		t.Fatalf("decline %s %v; b %s c %s", st, err, f.state(b), f.state(c))
	}
	if n, _, _ := f.s.attemptStateTx(f.ctx, f.s.db, ringKeyDecline("usr_a", "usr_b")); n != 1 {
		t.Fatalf("cooldown = %d", n)
	}
	if st, err := f.s.Chat().DeclineRing(f.ctx, ringA, a, "usr_b", ""); err != nil || st != RingDeclined {
		t.Fatalf("retry %s %v", st, err)
	}
	// The cooldown refuses the next ring from this caller to this target only.
	f.startCall()
	f.ring()
	if f.count(`SELECT COUNT(*) FROM call_rings WHERE call_generation = ? AND target_user_id = 'usr_b'`, f.call.ID) != 0 ||
		f.count(`SELECT COUNT(*) FROM call_rings WHERE call_generation = ? AND target_user_id = 'usr_c'`, f.call.ID) != 1 {
		t.Fatal("cooldown")
	}
	f.exec(`UPDATE call_rings SET ended_at = ended_at - ?`, ringEndTTL)
	if _, err := f.s.Chat().DeclineRing(f.ctx, ringA, a, "usr_b", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after 60 s: %v", err)
	}
}

func TestRingDeclineFinalOrExpiredSetsNoCooldown(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	f.ring()
	f.sendAll()
	ring, _, _ := f.ringOf(b)
	f.exec(`UPDATE call_rings SET expires_at = 1`)
	if st, err := f.s.Chat().DeclineRing(f.ctx, ring, b, "usr_b", ""); err != nil || st != RingExpired || f.ends(b) != 1 {
		t.Fatalf("expired: %s %v", st, err)
	}
	f.startCall()
	f.ring()
	ring, _, _ = f.ringOf(b)
	f.seat(f.call.ID, "usr_b", "web")
	f.must(f.s.Chat().RingTargetJoined(f.ctx, f.call.ID, "usr_b"))
	if st, err := f.s.Chat().DeclineRing(f.ctx, ring, b, "usr_b", ""); err != nil || st != RingAnswered {
		t.Fatalf("answered: %s %v", st, err)
	}
	if n, _, _ := f.s.attemptStateTx(f.ctx, f.s.db, ringKeyDecline("usr_a", "usr_b")); n != 0 {
		t.Fatalf("cooldown set: %d", n)
	}
	// A revoked session gets nothing (the handler answers 401); other devices keep ringing.
	f.startCall()
	other := f.device("usr_b")
	f.ring()
	f.sendAll()
	ring, _, _ = f.ringOf(b)
	f.exec(`INSERT INTO session_revocations (token_hash, revoked_at, expires_at, expired, user_id, sso_sid) VALUES (?, 1, ?, 0, 'usr_b', '')`, b, time.Now().Add(time.Hour).Unix())
	if _, err := f.s.Chat().DeclineRing(f.ctx, ring, b, "usr_b", ""); !errors.Is(err, ErrNotFound) || f.state(other) != RingRinging {
		t.Fatalf("revoked: %v, other %s", err, f.state(other))
	}
}

func TestRingAnswerRejectsChangedGeneration(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ replace, ownerLost bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		f := newRingFix(t, "usr_a", "usr_b")
		b := f.device("usr_b")
		f.ring()
		f.sendAll()
		ring, _, _ := f.ringOf(b)
		gen := f.call.ID
		if c.ownerLost { // the call ended with its owner: no end ran, the ring is still open
			f.exec(`UPDATE call_sessions SET ended_at = 1 WHERE id = ?`, gen)
			f.call = nil
		} else {
			f.must(f.s.Chat().EndCallSession(f.ctx, f.tenant, gen, 0))
		}
		if c.replace {
			f.call = nil
			f.startCall() // generation 2 in the same room
		}
		rings, wakes, counters := f.count(`SELECT COUNT(*) FROM call_rings`), f.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring'`), f.count(`SELECT COUNT(*) FROM attempt_counters`)
		if _, err := f.s.Chat().AnswerRing(f.ctx, RingAnswer{RingID: ring, SessionHash: b, UserID: "usr_b", RoomID: f.room}, f.seats); !errors.Is(err, ErrRingEnded) {
			t.Fatalf("%+v: %v", c, err)
		}
		if f.count(`SELECT COUNT(*) FROM call_rings`) != rings || f.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring'`) != wakes ||
			f.count(`SELECT COUNT(*) FROM attempt_counters`) != counters || mustOne(f, `SELECT state FROM call_rings WHERE id = ?`, ring) != RingCancelled {
			t.Fatal("a refused answer created rings, wakes or charges")
		}
	}
}

func TestRingAnswerBinding(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	a, b := f.device("usr_b"), f.device("usr_b")
	c := f.device("usr_c")
	f.ring()
	f.sendAll()
	ringA, _, _ := f.ringOf(a)
	ringB, _, _ := f.ringOf(b)
	answer := func(ring, sess, user, org, room string) (RingJoin, error) {
		return f.s.Chat().AnswerRing(f.ctx, RingAnswer{RingID: ring, SessionHash: sess, UserID: user, UserTenantID: org, RoomID: room}, f.seats)
	}
	for _, bad := range [][5]string{{ringA, b, "usr_b", "", f.room}, {ringA, a, "usr_c", "", f.room}, {ringA, a, "usr_b", "org-x", f.room}, {ringA, a, "usr_b", "", "room-2"}, {"nope", a, "usr_b", "", f.room}} {
		if _, err := answer(bad[0], bad[1], bad[2], bad[3], bad[4]); !errors.Is(err, ErrNotFound) {
			t.Fatalf("answer %v: %v", bad, err)
		}
	}
	join, err := answer(ringA, a, "usr_b", "", f.room)
	if err != nil || join.CallID != f.call.ID || f.state(a) != RingAnswered || f.state(b) != RingAnswered || f.state(c) != RingRinging {
		t.Fatalf("answer %+v %v", join, err)
	}
	f.seat(f.call.ID, "usr_b", a)
	if again, err := answer(ringA, a, "usr_b", "", f.room); err != nil || !again.AlreadySeated || again.CallID != f.call.ID {
		t.Fatalf("retry %+v %v", again, err)
	}
	if _, err := answer(ringB, b, "usr_b", "", f.room); !errors.Is(err, ErrRingEnded) {
		t.Fatalf("other device: %v", err)
	}
	delete(f.seated, f.call.ID+"/usr_b/"+a) // after leaving
	if _, err := answer(ringA, a, "usr_b", "", f.room); !errors.Is(err, ErrRingEnded) {
		t.Fatalf("after leaving: %v", err)
	}
}

func TestRingTargetGenerationFence(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	old, err := f.s.Chat().GetNativePushTarget(f.ctx, b)
	f.must(err)
	// The device rotates its token while a send to the old one is in flight.
	_, err = f.s.Chat().UpsertNativePushTarget(f.ctx, &NativePushTarget{TenantID: f.tenant, UserID: "usr_b", SessionHash: b,
		Transport: NativeTransportFCM, Token: "fcm-token-rotated", Capabilities: NativeCapabilityRing}, 10)
	f.must(err)
	f.exec(`UPDATE native_push_targets SET last_ok_at = 7 WHERE id = ?`, old.ID)
	f.must(f.s.Chat().MarkNativePushTargetOK(f.ctx, old.ID, old.Generation))
	f.must(f.s.Chat().DeleteNativePushTargetIfGeneration(f.ctx, old.ID, old.Generation))
	now, err := f.s.Chat().GetNativePushTarget(f.ctx, b)
	if err != nil || now.Token != "fcm-token-rotated" || now.LastOKAt != 7 {
		t.Fatalf("new target touched: %+v %v", now, err)
	}
	f.must(f.s.Chat().MarkNativePushTargetOK(f.ctx, now.ID, now.Generation))
	f.must(f.s.Chat().DeleteNativePushTargetIfGeneration(f.ctx, now.ID, now.Generation))
	if _, err := f.s.Chat().GetNativePushTarget(f.ctx, b); !errors.Is(err, ErrNotFound) {
		t.Fatalf("current generation not removed: %v", err)
	}
}

func (f *ringFix) dbNow() int64 {
	f.t.Helper()
	now, err := f.s.nowTx(f.ctx, f.s.db)
	f.must(err)
	return now
}

// DueWakes caps each target org's share of a batch, so one org's backlog never fills it.
func TestRingDueWakesFairAcrossOrgs(t *testing.T) {
	f := newRingFix(t, "alice", "bob")
	for range 3 {
		f.device("bob")
	}
	f.ring()
	f.exec(`UPDATE call_rings SET target_tenant_id = 'org-b' WHERE id = (SELECT MAX(id) FROM call_rings)`)
	tenants := func(perTenant int) map[string]int {
		due, err := f.s.Chat().DueWakes(f.ctx, 0, perTenant, 0)
		f.must(err)
		got := map[string]int{}
		for _, w := range due {
			got[w.Tenant]++
		}
		return got
	}
	if got := tenants(0); got[f.tenant] != 2 || got["org-b"] != 1 {
		t.Fatalf("uncapped: %v", got)
	}
	if got := tenants(1); got[f.tenant] != 1 || got["org-b"] != 1 || len(got) != 2 {
		t.Fatalf("one per org: %v", got)
	}
}

// Two devices of one user declining (or one declining while the other answers) at the same
// moment both get a final state: neither transaction deadlocks on the other's ring.
func TestRingConcurrentDevicesNeverDeadlock(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	a, b := f.device("usr_b"), f.device("usr_b")
	for i := range 12 {
		if i > 0 {
			f.exec(`DELETE FROM attempt_counters`) // the decline cooldown and hourly caps
			f.startCall()
		}
		f.ring()
		ringA, _, _ := f.ringOf(a)
		ringB, _, _ := f.ringOf(b)
		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for j, act := range []func() error{
			func() error { _, err := f.s.Chat().DeclineRing(f.ctx, ringA, a, "usr_b", ""); return err },
			func() error {
				if i%2 == 0 {
					_, err := f.s.Chat().DeclineRing(f.ctx, ringB, b, "usr_b", "")
					return err
				}
				f.seat(f.call.ID, "usr_b", b)
				_, err := f.s.Chat().AnswerRing(f.ctx, RingAnswer{RingID: ringB, SessionHash: b, UserID: "usr_b", RoomID: f.room}, f.seats)
				if errors.Is(err, ErrRingEnded) {
					err = nil // declined first: a final state, not a failure
				}
				return err
			},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[j] = act()
			}()
		}
		close(start)
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		if f.state(a) == RingRinging || f.state(a) == RingPending || f.state(b) == RingRinging || f.state(b) == RingPending {
			t.Fatalf("round %d left a ring open: %s %s", i, f.state(a), f.state(b))
		}
	}
}

// On PostgreSQL a decline or answer locks all the target's rings of the call before its own,
// so a second device's writer waits for the first instead of taking its ring and then
// waiting in a cycle.
func TestRingGroupLockOrdersDevices(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	if f.s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	a, b := f.device("usr_b"), f.device("usr_b")
	f.ring()
	ringA, _, _ := f.ringOf(a)
	ringB, _, _ := f.ringOf(b)
	tx1, err := f.s.db.BeginTx(f.ctx, nil)
	f.must(err)
	defer func() { _ = tx1.Rollback() }()
	if _, err := f.s.lockRingGroupTx(f.ctx, tx1, `id = ?`, ringA); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		tx2, err := f.s.db.BeginTx(f.ctx, nil)
		if err != nil {
			got <- err
			return
		}
		defer func() { _ = tx2.Rollback() }()
		_, err = f.s.lockRingGroupTx(f.ctx, tx2, `id = ?`, ringB)
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("the second device locked its ring while the first held the group: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	f.must(tx1.Commit())
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

// An answer after the caller left (while others keep the call going) ends the ring cancelled.
func TestRingAnswerNeedsSeatedCaller(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	b := f.device("usr_b")
	f.ring()
	ring, _, _ := f.ringOf(b)
	f.seat(f.call.ID, "usr_c", "web")
	delete(f.seated, f.call.ID+"/usr_a")
	delete(f.seated, f.call.ID+"/usr_a/")
	if _, err := f.s.Chat().AnswerRing(f.ctx, RingAnswer{RingID: ring, SessionHash: b, UserID: "usr_b", RoomID: f.room}, f.seats); !errors.Is(err, ErrRingEnded) {
		t.Fatalf("answer after the caller left: %v", err)
	}
	if st := f.state(b); st != RingCancelled {
		t.Fatalf("state %s, want cancelled", st)
	}
}

// A member already in the call is neither rung nor charged against their ring limits.
func TestRingSkipsSeatedTarget(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	f.device("usr_b")
	f.device("usr_c")
	f.seat(f.call.ID, "usr_b", "web")
	f.ring()
	if n := f.count(`SELECT COUNT(*) FROM call_rings WHERE target_user_id = 'usr_b'`); n != 0 {
		t.Fatalf("a seated target was rung %d times", n)
	}
	for _, key := range []string{ringKeyTarget("usr_b"), ringKeyPair("usr_a", "usr_b")} {
		if n, _, err := f.s.attemptStateTx(f.ctx, f.s.db, key); err != nil || n != 0 {
			t.Fatalf("a seated target was charged on %s: %d %v", key, n, err)
		}
	}
	if n, _, err := f.s.attemptStateTx(f.ctx, f.s.db, ringKeyTarget("usr_c")); err != nil || n != 1 {
		t.Fatalf("the other target's charge: %d %v", n, err)
	}
	if n := f.count(`SELECT COUNT(*) FROM call_rings WHERE target_user_id = 'usr_c'`); n != 1 {
		t.Fatalf("the other target: %d rings", n)
	}
}

// DueWakes caps each target member's share before the org's, so one member's devices never
// take all of their org's picks.
func TestRingDueWakesFairAcrossMembers(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	for range 4 {
		f.device("usr_b")
	}
	f.device("usr_c")
	f.ring()
	due, err := f.s.Chat().DueWakes(f.ctx, 0, 3, 2)
	f.must(err)
	got := map[string]int{}
	for _, w := range due {
		got[w.User]++
	}
	if got["usr_b"] != 2 || got["usr_c"] != 1 || len(due) != 3 {
		t.Fatalf("per member: %v", got)
	}
}

// ExpireDueRings reports a call as no answer once its last open ring expires and none was
// answered; declined rings do not prevent it, an answered one or a still open one does.
func TestRingExpiryReportsNoAnswer(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	b, c := f.device("usr_b"), f.device("usr_c")
	expireRing := func(session string) {
		id, _, _ := f.ringOf(session)
		f.exec(`UPDATE call_rings SET expires_at = ? WHERE id = ?`, f.dbNow()-1, id)
	}
	want := []NoAnswerCall{{TenantID: f.tenant, RoomID: f.room, CallID: ""}}

	// Both expire: no answer, reported once.
	f.ring()
	expireRing(b)
	expireRing(c)
	want[0].CallID = f.call.ID
	if got := f.expire(); !reflect.DeepEqual(got, want) {
		t.Fatalf("both expired: %+v", got)
	}
	if got := f.expire(); len(got) != 0 {
		t.Fatalf("reported twice: %+v", got)
	}

	// One expires while the other still rings: nothing; then the other expires: no answer.
	f.startCall()
	f.ring()
	expireRing(b)
	if got := f.expire(); len(got) != 0 {
		t.Fatalf("one still ringing: %+v", got)
	}
	expireRing(c)
	want[0].CallID = f.call.ID
	if got := f.expire(); !reflect.DeepEqual(got, want) {
		t.Fatalf("last expired: %+v", got)
	}

	// One answers, the other expires: answered.
	f.startCall()
	f.ring()
	f.seat(f.call.ID, "usr_b", b)
	f.must(f.s.Chat().RingTargetJoined(f.ctx, f.call.ID, "usr_b"))
	expireRing(c)
	if got := f.expire(); len(got) != 0 || f.state(c) != RingExpired {
		t.Fatalf("one answered: %+v", got)
	}

	// The call ends: its rings are cancelled, nothing expires.
	f.startCall()
	f.ring()
	f.must(f.s.Chat().CancelCallRings(f.ctx, f.call, ""))
	f.exec(`UPDATE call_rings SET expires_at = ? WHERE call_generation = ?`, f.dbNow()-1, f.call.ID)
	if got := f.expire(); len(got) != 0 {
		t.Fatalf("ended call: %+v", got)
	}

	// One declines, the other expires: no answer (last, as a decline holds off the next ring).
	f.startCall()
	f.ring()
	ringB, _, _ := f.ringOf(b)
	if st, err := f.s.Chat().DeclineRing(f.ctx, ringB, b, "usr_b", ""); err != nil || st != RingDeclined {
		t.Fatalf("decline %s %v", st, err)
	}
	expireRing(c)
	want[0].CallID = f.call.ID
	if got := f.expire(); !reflect.DeepEqual(got, want) {
		t.Fatalf("declined and expired: %+v", got)
	}
}

// CallNoAnswer rebuilds a call's "No answer" from its rings for a new owner: at least one
// expired, none open or answered, in that org.
func TestRingCallNoAnswerRecovers(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	b, c := f.device("usr_b"), f.device("usr_c")
	noAnswer := func(tenant string) bool {
		t.Helper()
		got, err := f.s.Chat().CallNoAnswer(f.ctx, tenant, f.call.ID)
		f.must(err)
		return got
	}
	if noAnswer(f.tenant) {
		t.Fatal("a call that never rang")
	}
	f.ring()
	if noAnswer(f.tenant) {
		t.Fatal("still ringing")
	}
	f.exec(`UPDATE call_rings SET expires_at = ? WHERE call_generation = ?`, f.dbNow()-1, f.call.ID)
	f.expire()
	if !noAnswer(f.tenant) || noAnswer("org-other") {
		t.Fatal("expired unanswered")
	}

	f.startCall()
	f.ring()
	f.seat(f.call.ID, "usr_b", b)
	f.must(f.s.Chat().RingTargetJoined(f.ctx, f.call.ID, "usr_b"))
	f.exec(`UPDATE call_rings SET expires_at = ? WHERE call_generation = ?`, f.dbNow()-1, f.call.ID)
	f.expire()
	if f.state(c) != RingExpired || noAnswer(f.tenant) {
		t.Fatal("answered by one")
	}

	f.startCall()
	f.ring()
	f.must(f.s.Chat().CancelCallRings(f.ctx, f.call, ""))
	if noAnswer(f.tenant) {
		t.Fatal("cancelled only")
	}
}

// A decline, claim or send guard that finds the last ring past its expiry ends it itself;
// the next timer pass still reports the call as "No answer", once.
func TestRingExpiryByDeclineReportsNoAnswer(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	f.ring()
	id, _, _ := f.ringOf(b)
	f.exec(`UPDATE call_rings SET expires_at = ? WHERE id = ?`, f.dbNow()-1, id)
	if st, err := f.s.Chat().DeclineRing(f.ctx, id, b, "usr_b", ""); err != nil || st != RingExpired {
		t.Fatalf("decline %s %v", st, err)
	}
	want := []NoAnswerCall{{TenantID: f.tenant, RoomID: f.room, CallID: f.call.ID}}
	if got := f.expire(); !reflect.DeepEqual(got, want) {
		t.Fatalf("expired by the decline: %+v", got)
	}
	if got := f.expire(); len(got) != 0 {
		t.Fatalf("reported twice: %+v", got)
	}
}

// Two writers expiring different rings of one call at once each see the other's ring
// still open; the timer rechecks the call after both commit, so it is still reported.
func TestRingConcurrentExpiriesStillReportNoAnswer(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b", "usr_c")
	b, c := f.device("usr_b"), f.device("usr_c")
	f.ring()
	idB, _, _ := f.ringOf(b)
	idC, _, _ := f.ringOf(c)
	f.exec(`UPDATE call_rings SET expires_at = ? WHERE id = ?`, f.dbNow()-1, idB)
	if st, err := f.s.Chat().DeclineRing(f.ctx, idB, b, "usr_b", ""); err != nil || st != RingExpired {
		t.Fatalf("decline %s %v", st, err)
	}
	// The other writer's result, as it commits having seen b still open: c expired, unreported.
	f.exec(`UPDATE call_rings SET state = 'expired', ended_at = ?, expires_at = ? WHERE id = ?`, f.dbNow(), f.dbNow()-1, idC)
	want := []NoAnswerCall{{TenantID: f.tenant, RoomID: f.room, CallID: f.call.ID}}
	if got := f.expire(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after both committed: %+v", got)
	}
}
