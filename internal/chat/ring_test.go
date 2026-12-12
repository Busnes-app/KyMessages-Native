package chat

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// ringFixture is a single-mode CallManager over a real store whose members each have one
// ring.v1 device.
type ringFixture struct {
	t    *testing.T
	st   store.Store
	m    *CallManager
	db   *sql.DB
	pg   bool
	room string
	hash map[string]string // user -> session hash
}

func newRingFixture(t *testing.T, users map[string]string) *ringFixture {
	t.Helper()
	ctx := context.Background()
	db := testdb.Config(t)
	testdb.SeedSQLiteTemplate(t, db, func(dsn string) error {
		s, err := store.Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: dsn})
		if err != nil {
			return err
		}
		return s.Close()
	})
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &ringFixture{t: t, st: st, hash: map[string]string{}, pg: db.Driver == "postgres"}
	f.m = NewCallManager(st.Chat(), nil, fakeLiveKitClient(t), nil) // a guest needs the SFU
	driver := db.Driver
	if f.pg {
		driver = "pgx"
	}
	if f.db, err = sql.Open(driver, db.DSN); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.db.Close() })
	var ids []string
	for id, role := range users {
		if err := f.st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, DisplayName: id, Role: role, Status: "active"}); err != nil {
			t.Fatal(err)
		}
		f.hash[id] = crypto.SHA256Hex([]byte("tok_" + id))
		if err := f.st.Sessions().CreateSession(ctx, &store.Session{TokenHash: f.hash[id], UserID: id, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.Chat().UpsertNativePushTarget(ctx, &store.NativePushTarget{UserID: id, SessionHash: f.hash[id],
			Transport: store.NativeTransportFCM, Token: "fcm-" + id, Capabilities: store.NativeCapabilityRing}, 10); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	room := &store.Room{TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "rings", CreatedBy: ids[0]}
	if err := f.st.Chat().CreateRoom(ctx, room, ids); err != nil {
		t.Fatal(err)
	}
	f.room = room.ID
	return f
}

func (f *ringFixture) join(user, ringID string, guest bool) (*JoinCallResponse, error) {
	return f.m.Join(context.Background(), JoinCallRequest{TenantID: store.DefaultTenantID, RoomID: f.room, UserID: user,
		SessionHash: f.hash[user], DisplayName: user, IsGuest: guest, Audio: true, RingID: ringID})
}

func (f *ringFixture) rings(where string, args ...any) []string {
	f.t.Helper()
	q := `SELECT id FROM call_rings WHERE ` + where
	if f.pg {
		for i := 1; strings.Contains(q, "?"); i++ {
			q = strings.Replace(q, "?", "$"+strconv.Itoa(i), 1)
		}
	}
	rows, err := f.db.Query(q, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	return ids
}

// A ring_id join is bound to its ring's call generation: once that call ended (with or
// without a replacement), the join is refused with no seat and no new call or ring.
func TestRingAnswerRejectsChangedGeneration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newRingFixture(t, map[string]string{"alice": "user", "bob": "user"})
	g1, err := f.join("alice", "", false)
	if err != nil || !g1.Started {
		t.Fatalf("start: %+v %v", g1, err)
	}
	r1 := f.rings(`call_generation = ? AND target_user_id = 'bob'`, g1.CallID)
	if len(r1) != 1 {
		t.Fatalf("rings for generation 1: %v", r1)
	}
	f.m.Leave(ctx, f.room, "alice")
	if _, err := f.join("bob", r1[0], false); !errors.Is(err, store.ErrRingEnded) {
		t.Fatalf("ended generation: %v", err)
	}
	if f.m.GetState(f.room) != nil || len(f.rings(`1 = 1`)) != 1 {
		t.Fatal("a ring_id join started a call or rang")
	}

	g2, err := f.join("alice", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.join("bob", r1[0], false); !errors.Is(err, store.ErrRingEnded) {
		t.Fatalf("replaced generation: %v", err)
	}
	if st := f.m.GetState(f.room); st == nil || st.CallID != g2.CallID || len(st.Peers) != 1 {
		t.Fatalf("generation 2 after the stale answer: %+v", st)
	}
	r2 := f.rings(`call_generation = ? AND target_user_id = 'bob'`, g2.CallID)
	got, err := f.join("bob", r2[0], false)
	if err != nil || got.CallID != g2.CallID || len(f.rings(`state = 'answered'`)) != 1 {
		t.Fatalf("live answer: %+v %v", got, err)
	}
}

// Guests and bots start calls that ring nobody: no rows, so no budget either.
func TestGuestsAndBotsRingNobody(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newRingFixture(t, map[string]string{"bob": "user", "robot": "bot", "carol": "user"})
	if _, _, err := f.st.Chat().SetTenantAllowMeetingGuests(ctx, store.DefaultTenantID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.join("guest_visitor", "", true); err != nil {
		t.Fatal(err)
	}
	f.m.Leave(ctx, f.room, "guest_visitor")
	if _, err := f.join("robot", "", false); err != nil {
		t.Fatal(err)
	}
	if n := len(f.rings(`1 = 1`)); n != 0 {
		t.Fatalf("%d rings", n)
	}
	var charged int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM attempt_counters`).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged != 0 {
		t.Fatalf("%d ring budget rows", charged)
	}
	// The same room rings once a member starts the call.
	f.m.Leave(ctx, f.room, "robot")
	if _, err := f.join("carol", "", false); err != nil {
		t.Fatal(err)
	}
	if n := len(f.rings(`caller_user_id = 'carol'`)); n != 1 {
		t.Fatalf("a member's call rang %d devices", n)
	}
}

// Single mode: a member joining answers their rings; the caller leaving cancels the rest,
// even while others stay in the call.
func TestRingHooksSingleMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newRingFixture(t, map[string]string{"alice": "user", "bob": "user", "carol": "user"})
	call, err := f.join("alice", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.join("carol", "", false); err != nil {
		t.Fatal(err)
	}
	if n := len(f.rings(`target_user_id = 'carol' AND state = 'answered'`)); n != 1 {
		t.Fatalf("carol's join answered %d rings", n)
	}
	f.m.Leave(ctx, f.room, "alice")
	if f.m.GetState(f.room) == nil {
		t.Fatal("the call ended with carol in it")
	}
	if n := len(f.rings(`call_generation = ? AND target_user_id = 'bob' AND state = 'cancelled'`, call.CallID)); n != 1 {
		t.Fatalf("caller left, bob's ring cancelled: %d", n)
	}
}

// A ring_id join that fails admission answers nothing: the other devices keep ringing and
// the same ring can still be answered once admission works.
func TestRingAnswerCommitsOnlyAfterAdmission(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newRingFixture(t, map[string]string{"alice": "user", "bob": "user"})
	f.m = NewCallManager(f.st.Chat(), nil, nil, nil) // no SFU
	g, err := f.join("alice", "", false)
	if err != nil {
		t.Fatal(err)
	}
	ring := f.rings(`call_generation = ? AND target_user_id = 'bob'`, g.CallID)
	if len(ring) != 1 {
		t.Fatalf("rings: %v", ring)
	}
	if _, err := f.st.Chat().UpdateTenantMediaPolicy(ctx, store.DefaultTenantID, store.P2PPolicySFUOnly, 2, 4, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.join("bob", ring[0], false); !errors.Is(err, ErrSFUUnavailable) {
		t.Fatalf("admission should fail without an SFU: %v", err)
	}
	if n := len(f.rings(`id = ? AND state IN ('pending', 'ringing')`, ring[0])); n != 1 {
		t.Fatal("a refused admission answered the ring")
	}
	if _, err := f.st.Chat().UpdateTenantMediaPolicy(ctx, store.DefaultTenantID, store.P2PPolicyHybrid, 2, 4, true); err != nil {
		t.Fatal(err)
	}
	if got, err := f.join("bob", ring[0], false); err != nil || got.CallID != g.CallID || len(f.rings(`state = 'answered'`)) != 1 {
		t.Fatalf("answer after admission works: %+v %v", got, err)
	}
}

// Multi mode answers in one transaction: a ring_id join whose ring is not live is refused
// with the call untouched, even when its media would have escalated the call.
func TestRingMultiRefusedAnswerLeavesCallUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	if _, err := st.Chat().UpsertNativePushTarget(ctx, &store.NativePushTarget{TenantID: routedOrg, UserID: requests[1].UserID, SessionHash: requests[1].SessionHash,
		Transport: store.NativeTransportFCM, Token: "fcm-bob", Capabilities: store.NativeCapabilityRing}, 10); err != nil {
		t.Fatal(err)
	}
	m := NewCallManager(st.Chat(), NewHub(&captureBus{}), fakeLiveKitClient(t), nil)
	m.EnableRoomRouting()
	first, err := m.Join(ctx, requests[0])
	if err != nil || first.Mode != store.CallModeP2PMesh {
		t.Fatalf("start: %+v %v", first, err)
	}
	bob := requests[1]
	bob.ProtectIP, bob.RingID = true, strings.Repeat("0", 32)
	if _, err := m.Join(ctx, bob); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("answer with no such ring: %v", err)
	}
	cs, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room)
	if err != nil || cs.ID != first.CallID || cs.Mode != store.CallModeP2PMesh || cs.Epoch != first.Epoch || cs.LiveKitRoom != "" {
		t.Fatalf("call after the refused answer: %+v %v", cs, err)
	}

	// The real ring: the answer escalates the call in the same transaction as the seat.
	due, err := st.Chat().DueWakes(ctx, 0, 0, 0)
	if err != nil || len(due) != 1 {
		t.Fatalf("bob's ring wake: %v %v", due, err)
	}
	l, err := st.Chat().LeaseWake(ctx, due[0].ID, "worker")
	if err != nil {
		t.Fatal(err)
	}
	d, err := st.Chat().GuardWake(ctx, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	bob.RingID = d.RingID
	got, err := m.Join(ctx, bob)
	if err != nil || got.Mode != store.CallModeSFULiveKit {
		t.Fatalf("answer: %+v %v", got, err)
	}
	if cs, err = st.Chat().GetActiveCallSession(ctx, routedOrg, room); err != nil || cs.Mode != store.CallModeSFULiveKit || cs.Epoch != got.Epoch || cs.LiveKitRoom == "" {
		t.Fatalf("call after the answer: %+v %v", cs, err)
	}
}

// guardDuringAnswer runs the ring send guard inside AnswerRing, after the answering peer is
// registered and before its answer commits.
type guardDuringAnswer struct {
	store.ChatStore
	m     *CallManager
	guard error
}

func (s *guardDuringAnswer) runGuard(ctx context.Context) {
	due, err := s.ChatStore.DueWakes(ctx, 0, 0, 0)
	for _, w := range due {
		l, lerr := s.ChatStore.LeaseWake(ctx, w.ID, "worker")
		if lerr == nil {
			_, lerr = s.ChatStore.GuardWake(ctx, l, s.m.RingSeats())
		}
		err = errors.Join(err, lerr)
	}
	s.guard = err
}

func (s *guardDuringAnswer) AnswerRing(ctx context.Context, a store.RingAnswer, seats store.RingSeats) (store.RingJoin, error) {
	s.runGuard(ctx)
	return s.ChatStore.AnswerRing(ctx, a, seats)
}

func (s *guardDuringAnswer) RingTargetJoined(ctx context.Context, callID, userID string) error {
	s.runGuard(ctx)
	return s.ChatStore.RingTargetJoined(ctx, callID, userID)
}

// A send guard or claim that runs while a ring_id join is between admission and its answer
// does not take the joining peer for a target who joined elsewhere and cancel the ring.
func TestRingAnswerSurvivesGuardDuringAdmission(t *testing.T) {
	t.Parallel()
	f := newRingFixture(t, map[string]string{"alice": "user", "bob": "user"})
	wrapped := &guardDuringAnswer{ChatStore: f.st.Chat()}
	f.m = NewCallManager(wrapped, nil, fakeLiveKitClient(t), nil)
	wrapped.m = f.m
	g, err := f.join("alice", "", false)
	if err != nil {
		t.Fatal(err)
	}
	ring := f.rings(`call_generation = ? AND target_user_id = 'bob'`, g.CallID)
	if len(ring) != 1 {
		t.Fatalf("rings: %v", ring)
	}
	got, err := f.join("bob", ring[0], false)
	if err != nil || wrapped.guard != nil {
		t.Fatalf("answer with a guard in between: %+v %v (guard %v)", got, err, wrapped.guard)
	}
	if len(f.rings(`id = ? AND state = 'answered'`, ring[0])) != 1 {
		t.Fatal("the answered ring is not answered")
	}
	if !f.m.RingSeats()(g.CallID, "bob", f.hash["bob"]) {
		t.Fatal("the committed answer's seat is hidden from ring checks")
	}
}

// The same for a plain join (no ring_id, say from the web): a guard running before its rings
// are marked answered does not cancel them, so the other devices learn "answered".
func TestRingPlainJoinSurvivesGuardBeforeAnswer(t *testing.T) {
	t.Parallel()
	f := newRingFixture(t, map[string]string{"alice": "user", "bob": "user"})
	wrapped := &guardDuringAnswer{ChatStore: f.st.Chat()}
	f.m = NewCallManager(wrapped, nil, fakeLiveKitClient(t), nil)
	wrapped.m = f.m
	g, err := f.join("alice", "", false)
	if err != nil {
		t.Fatal(err)
	}
	ring := f.rings(`call_generation = ? AND target_user_id = 'bob'`, g.CallID)
	if len(ring) != 1 {
		t.Fatalf("rings: %v", ring)
	}
	if _, err := f.join("bob", "", false); err != nil || wrapped.guard != nil {
		t.Fatalf("join with a guard in between: %v (guard %v)", err, wrapped.guard)
	}
	if len(f.rings(`id = ? AND state = 'answered'`, ring[0])) != 1 {
		t.Fatal("a plain join's ring was not answered")
	}
	if !f.m.RingSeats()(g.CallID, "bob", f.hash["bob"]) {
		t.Fatal("the joined peer is hidden from ring checks")
	}
}

// rejoinThenFail joins the same user again (a newer join replaces the answering peer) and
// then fails the answer.
type rejoinThenFail struct {
	store.ChatStore
	rejoin func()
}

var errAnswerInjected = errors.New("injected answer failure")

func (s *rejoinThenFail) AnswerRing(ctx context.Context, a store.RingAnswer, seats store.RingSeats) (store.RingJoin, error) {
	s.rejoin()
	return store.RingJoin{}, errAnswerInjected
}

// A failed answer takes back only its own seat: a newer join of the same user that replaced
// it in the meantime stays in the call.
func TestRingFailedAnswerKeepsNewerJoin(t *testing.T) {
	t.Parallel()
	f := newRingFixture(t, map[string]string{"alice": "user", "bob": "user"})
	wrapped := &rejoinThenFail{ChatStore: f.st.Chat()}
	f.m = NewCallManager(wrapped, nil, fakeLiveKitClient(t), nil)
	g, err := f.join("alice", "", false)
	if err != nil {
		t.Fatal(err)
	}
	ring := f.rings(`call_generation = ? AND target_user_id = 'bob'`, g.CallID)
	if len(ring) != 1 {
		t.Fatalf("rings: %v", ring)
	}
	var newer *JoinCallResponse
	wrapped.rejoin = func() {
		if newer, err = f.join("bob", "", false); err != nil {
			t.Error(err)
		}
	}
	if _, err := f.join("bob", ring[0], false); !errors.Is(err, errAnswerInjected) {
		t.Fatalf("answer: %v", err)
	}
	st := f.m.GetState(f.room)
	if st == nil || newer == nil || len(st.Peers) != 2 {
		t.Fatalf("the newer join was removed: %+v", st)
	}
}
