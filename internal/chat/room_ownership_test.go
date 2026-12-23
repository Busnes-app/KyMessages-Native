package chat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// slowCheckStore takes delay for each call it checks, as several round trips to a database one
// network hop away do. The renewal of all calls is one statement and stays fast.
type slowCheckStore struct {
	store.ChatStore
	delay   time.Duration
	mu      sync.Mutex
	checked []string
}

func (s *slowCheckStore) AcquireCallRoom(ctx context.Context, tenant, room, holder string, ttl time.Duration) (store.CallLease, error) {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return store.CallLease{}, ctx.Err()
	}
	lease, err := s.ChatStore.AcquireCallRoom(ctx, tenant, room, holder, ttl)
	if ctx.Err() == nil {
		s.mu.Lock()
		s.checked = append(s.checked, room)
		s.mu.Unlock()
	}
	return lease, err
}

// RenewCallRooms is given all the time it needs: the short passes of these tests cut off the
// checks, and on a busy machine would cut off the renewal too. What it may take in service is
// checked by TestRenewalOfAllCallsFitsItsTime.
func (s *slowCheckStore) RenewCallRooms(ctx context.Context, leases []store.CallLease, ttl time.Duration) ([]string, error) {
	return s.ChatStore.RenewCallRooms(context.WithoutCancel(ctx), leases, ttl)
}

func (s *slowCheckStore) reset(delay time.Duration) (checked []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	checked, s.checked, s.delay = s.checked, nil, delay
	return checked
}

// ownershipFixture is one org with n rooms one person is in, on replicas that share a database.
type ownershipFixture struct {
	st    store.Store
	reqs  []JoinCallRequest
	raw   *sql.DB
	quote string
}

func newOwnershipFixture(t *testing.T, n int) *ownershipFixture {
	t.Helper()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &ownershipFixture{st: st, quote: "?"}
	driver, dsn := "sqlite", cfg.DSN+"?_pragma=busy_timeout(5000)" // a write of the replicas may be going on
	if cfg.Driver == "postgres" {
		driver, dsn, f.quote = "pgx", cfg.DSN, "$1"
	}
	if f.raw, err = sql.Open(driver, dsn); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.raw.Close() })
	_, people := seedRoutedRoom(t, st)
	for i := range n {
		room := &store.Room{TenantID: routedOrg, Kind: store.RoomKindChannel, CreatedBy: people[0].UserID, Name: fmt.Sprintf("Call %d", i)}
		if err := st.Chat().CreateRoom(ctx, room, []string{people[1].UserID}); err != nil {
			t.Fatal(err)
		}
		req := people[0]
		req.RoomID = room.ID
		f.reqs = append(f.reqs, req)
	}
	return f
}

func (f *ownershipFixture) replica() (*CallManager, *slowCheckStore) {
	s := &slowCheckStore{ChatStore: f.st.Chat()}
	m := NewCallManager(s, NewHub(&captureBus{}), nil, nil)
	m.EnableRoomRouting()
	return m, s
}

// age lets d go by for every ownership: they all run out d sooner.
func (f *ownershipFixture) age(t *testing.T, d time.Duration) {
	t.Helper()
	if _, err := f.raw.Exec(`UPDATE call_room_owners SET expires_at=expires_at-`+f.quote, d.Milliseconds()); err != nil {
		t.Fatal(err)
	}
}

// fresh undoes the time a slow machine took to start m's calls: each was joined just now.
func (f *ownershipFixture) fresh(t *testing.T, m *CallManager) {
	t.Helper()
	if _, err := f.raw.Exec(`UPDATE call_room_owners SET expires_at=(SELECT MAX(expires_at) FROM call_room_owners)`); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.calls {
		c.checked = time.Now()
	}
}

// ageChecks lets d go by for m's checks: each was d longer ago.
func ageChecks(m *CallManager, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.calls {
		if !c.checked.IsZero() {
			c.checked = c.checked.Add(-d)
		}
	}
}

// shortPass is a pass whose clean-up and whose checks each have budget.
func shortPass(m *CallManager, budget time.Duration) {
	m.reconcileTimeout = budget
	m.ReconcileTenants(context.Background())
}

func holds(m *CallManager, room string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[room] != nil
}

// 120 quiet calls outlast passes that each have time to check only a few of them: no call loses
// its owner or anyone in it, and every call has its turn before one is checked again.
func TestOwnerKeepsAllCallsWhenPassesAreCutShort(t *testing.T) {
	t.Parallel()
	const calls = 120
	f := newOwnershipFixture(t, calls)
	m, slow := f.replica()
	for _, r := range f.reqs {
		if _, err := m.Join(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	f.fresh(t, m)
	owners := func() map[string]string {
		m.mu.Lock()
		defer m.mu.Unlock()
		out := map[string]string{}
		for room, c := range m.calls {
			out[room] = fmt.Sprintf("generation %d, %d people", c.session.OwnerGeneration, len(c.peers))
		}
		return out
	}
	slow.reset(25 * time.Millisecond)
	// Clean-up uses up all its time in every pass.
	m.SetCleanupLease(func(ctx context.Context) (bool, error) { <-ctx.Done(); return false, ctx.Err() })
	seen := map[string]bool{}
	for pass := range 6 { // three minutes: twice as long as an ownership lasts
		f.age(t, 30*time.Second)
		ageChecks(m, 30*time.Second)
		shortPass(m, 300*time.Millisecond)
		checked := slow.reset(25 * time.Millisecond)
		if len(checked) >= calls/6 {
			t.Fatalf("pass %d checked %d calls, want fewer than %d", pass, len(checked), calls/6)
		}
		for _, room := range checked {
			if seen[room] {
				t.Fatalf("pass %d checked a call again before the others had a turn", pass)
			}
			seen[room] = true
		}
		got := owners()
		if len(got) != calls {
			t.Fatalf("pass %d: %d calls left of %d", pass, len(got), calls)
		}
		for room, o := range got {
			if o != "generation 1, 1 people" {
				t.Fatalf("pass %d: call %s has %s", pass, room, o)
			}
		}
	}
	if len(seen) == 0 {
		t.Fatal("no pass checked any call")
	}
}

// timedRenewalStore delays each renewal by hop, as a database that far away does, and notes how
// much time it had and how many calls it renewed.
type timedRenewalStore struct {
	store.ChatStore
	hop    time.Duration
	budget time.Duration
	err    error
	kept   int
}

func (s *timedRenewalStore) RenewCallRooms(ctx context.Context, leases []store.CallLease, ttl time.Duration) ([]string, error) {
	if end, ok := ctx.Deadline(); ok {
		s.budget = time.Until(end)
	}
	select {
	case <-time.After(s.hop):
	case <-ctx.Done():
		s.err = ctx.Err()
		return nil, s.err
	}
	kept, err := s.ChatStore.RenewCallRooms(ctx, leases, ttl)
	s.err, s.kept = err, len(kept)
	return kept, err
}

// All calls of a busy replica are renewed within the time a pass gives it: the 10 seconds it has
// in service, and also a tenth of them.
func TestRenewalOfAllCallsFitsItsTime(t *testing.T) {
	t.Parallel()
	const calls = 120
	f := newOwnershipFixture(t, calls)
	s := &timedRenewalStore{ChatStore: f.st.Chat(), hop: 25 * time.Millisecond}
	m := NewCallManager(s, NewHub(&captureBus{}), nil, nil)
	m.EnableRoomRouting()
	for _, r := range f.reqs {
		if _, err := m.Join(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	f.fresh(t, m)
	for _, budget := range []time.Duration{m.reconcileTimeout, m.reconcileTimeout / 10} {
		m.reconcileTimeout = budget
		s.budget, s.kept = 0, 0
		m.ReconcileTenants(context.Background())
		if s.err != nil || s.kept != calls {
			t.Fatalf("with %s, %d of %d calls renewed: %v", budget, s.kept, calls, s.err)
		}
		if s.budget > budget || s.budget < budget/2 {
			t.Fatalf("the renewal had %s of the pass's %s", s.budget, budget)
		}
	}
	if m.reconcileTimeout*10 != 10*time.Second {
		t.Fatalf("a pass has %s in service, want 10 s", m.reconcileTimeout*10)
	}
}

// A call has one owner at a time: another replica is refused while the first renews, also when
// that one's checks are far behind, takes over within 90 seconds of its last renewal, and then
// keeps the call although the first comes back. The first lets go of that call before it checks
// anything else, and of no other.
func TestOwnershipPassesOnOnlyWhenItRanOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newOwnershipFixture(t, 6)
	a, slow := f.replica()
	b, _ := f.replica()
	for _, r := range f.reqs {
		if _, err := a.Join(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	lost := f.reqs[3]
	refused := func(when string) {
		t.Helper()
		if _, err := b.Join(ctx, lost); !errors.Is(err, store.ErrCallOwnerLost) {
			t.Fatalf("second owner %s: %v", when, err)
		}
	}
	// Clean-up uses up all its time in every pass; the checks have their own.
	a.SetCleanupLease(func(ctx context.Context) (bool, error) { <-ctx.Done(); return false, ctx.Err() })
	for range 3 {
		f.age(t, 60*time.Second)
		slow.reset(0)
		shortPass(a, time.Second)
		if got := slow.reset(0); len(got) != len(f.reqs) {
			t.Fatalf("%d calls checked beside a clean-up that never ends, want %d", len(got), len(f.reqs))
		}
		refused("after a pass")
	}
	// The first replica dies: nothing renews.
	f.age(t, 85*time.Second)
	refused("85 s after the last renewal")
	var others []store.CallLease
	for i, r := range f.reqs {
		if i != 3 {
			others = append(others, store.CallLease{TenantID: routedOrg, RoomID: r.RoomID, Holder: a.routing.holder, Generation: 1})
		}
	}
	kept, err := f.st.Chat().RenewCallRooms(ctx, others, roomOwnerTTL)
	if err != nil || len(kept) != 5 {
		t.Fatalf("renewed %d, %v", len(kept), err)
	}
	f.age(t, 6*time.Second)
	if _, err := b.Join(ctx, lost); err != nil {
		t.Fatalf("takeover 91 s after the last renewal: %v", err)
	}
	// It comes back, with time for one check.
	a.SetCleanupLease(nil)
	a.mu.Lock()
	a.calls[lost.RoomID].reconciled = 1 << 40 // checked last of all: by age it would come last
	a.mu.Unlock()
	slow.reset(1500 * time.Millisecond)
	shortPass(a, 2500*time.Millisecond)
	if holds(a, lost.RoomID) {
		t.Fatal("the first replica still holds the call another one owns")
	}
	if got := slow.reset(0); len(got) != 1 || got[0] != lost.RoomID {
		t.Fatalf("checked %v first, want the call that was not renewed", got)
	}
	for i, r := range f.reqs {
		if i != 3 && !holds(a, r.RoomID) {
			t.Fatalf("call %d let go although this replica owns it", i)
		}
	}
	b.ReconcileTenants(ctx)
	if state := b.GetState(lost.RoomID); state == nil || len(state.Peers) != 1 {
		t.Fatalf("the new owner lost the call: %+v", state)
	}
}

// A replica whose SFU connection is broken while its database works still notices a removal, and
// keeps the calls that need no SFU. A call that does is not held forever: its ownership runs out
// after callCheckLimit, and a replica that can look after it takes over.
func TestBrokenMediaPassesTheCallOn(t *testing.T) {
	t.Parallel()
	for _, answers := range []bool{true, false} {
		t.Run(map[bool]string{true: "SFU refuses", false: "SFU does not answer"}[answers], func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newOwnershipFixture(t, 9)
			broken, working := newFakeLiveKit(t), newFakeLiveKit(t)
			a, _ := f.replica()
			b, _ := f.replica()
			a.livekit, b.livekit = broken.client, working.client
			sfu, direct := f.reqs[0], f.reqs[1]
			sfu.ProtectIP = true
			f.reqs[2].ProtectIP = true
			for _, r := range append([]JoinCallRequest{sfu, direct}, f.reqs[2:]...) {
				if _, err := a.Join(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			gone := make(chan struct{})
			t.Cleanup(func() { close(gone) })
			broken.mu.Lock()
			broken.fail = func(string, string) bool {
				if !answers {
					<-gone
				}
				return true
			}
			broken.mu.Unlock()
			// Media of the org waits to be retired, and seven removals went unnoticed here.
			if err := f.st.Chat().QueueCallEviction(ctx, store.CallEviction{TenantID: routedOrg, LiveKitRoom: "ky_old"}); err != nil {
				t.Fatal(err)
			}
			for _, r := range f.reqs[2:] {
				if err := f.st.Chat().QueueCallSeatRemoval(ctx, r.RoomID, r.UserID); err != nil {
					t.Fatal(err)
				}
			}
			took := time.Duration(0)
			pass := func() {
				f.age(t, 30*time.Second)
				ageChecks(a, 30*time.Second)
				budget := 400 * time.Millisecond
				if took == 0 { // all nine calls have to fit in this one, also on a slow machine
					budget = 3 * time.Second
				}
				shortPass(a, budget)
			}
			for ; took < 10*time.Minute; took += 30 * time.Second {
				pass()
				if took == 0 {
					for i, r := range f.reqs[2:] {
						if state := a.GetState(r.RoomID); state != nil && len(state.Peers) != 0 {
							t.Fatalf("removal %d not noticed: %+v", i, state)
						}
					}
				}
				if err := b.ClaimRoom(ctx, routedOrg, sfu.RoomID); err == nil {
					break
				} else if !errors.Is(err, store.ErrCallOwnerLost) {
					t.Fatal(err)
				}
				if took < callCheckLimit-time.Minute && !holds(a, sfu.RoomID) {
					t.Fatalf("call let go after %v", took)
				}
			}
			if took < callCheckLimit-time.Minute || took > callCheckLimit+roomOwnerTTL+time.Minute {
				t.Fatalf("taken over after %v, want about %v", took, callCheckLimit+roomOwnerTTL)
			}
			pass()
			if holds(a, sfu.RoomID) {
				t.Fatal("still held here after the takeover")
			}
			if err := b.ClaimRoom(ctx, routedOrg, direct.RoomID); !errors.Is(err, store.ErrCallOwnerLost) {
				t.Fatalf("a call that needs no SFU changed hands: %v", err)
			}
			if state := a.GetState(direct.RoomID); state == nil || len(state.Peers) != 1 {
				t.Fatalf("a call that needs no SFU lost people: %+v", state)
			}
		})
	}
}

// A call whose checks succeed stays for good, however long it lasts. One that was out of reach
// for longer than callCheckLimit stays too when its next check succeeds in time, and is renewed
// with the others again.
func TestCheckedCallStaysWithItsOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newOwnershipFixture(t, 1)
	a, _ := f.replica()
	b, _ := f.replica()
	call := f.reqs[0]
	if _, err := a.Join(ctx, call); err != nil {
		t.Fatal(err)
	}
	pass := func(when string, lease, check time.Duration) {
		t.Helper()
		f.age(t, lease)
		ageChecks(a, check)
		a.ReconcileTenants(ctx)
		if err := b.ClaimRoom(ctx, routedOrg, call.RoomID); !errors.Is(err, store.ErrCallOwnerLost) {
			t.Fatalf("%s: the call changed hands: %v", when, err)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if c := a.calls[call.RoomID]; c == nil || time.Since(c.checked) > time.Minute {
			t.Fatalf("%s: the check was not recorded", when)
		}
	}
	for i := range 15 {
		pass(fmt.Sprintf("pass %d", i), 60*time.Second, 60*time.Second)
	}
	pass("checked again after the limit", 60*time.Second, callCheckLimit+time.Minute)
	pass("a pass later", 60*time.Second, 60*time.Second)
	if state := a.GetState(call.RoomID); state == nil || len(state.Peers) != 1 {
		t.Fatalf("the call lost people: %+v", state)
	}
}

// failRecovery cannot rebuild a call.
type failRecovery struct{ store.ChatStore }

func (failRecovery) RecoverCallSession(context.Context, store.CallLease) (*store.CallSession, error) {
	return nil, errors.New("injected recovery failure")
}

// A replica that comes back after its ownership ran out, takes it again and then cannot rebuild
// the call does not hold the new ownership: it runs out and another replica takes over.
func TestFailedRecoveryLetsTheOwnershipRunOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newOwnershipFixture(t, 2)
	a, _ := f.replica()
	b, _ := f.replica()
	for _, r := range f.reqs {
		if _, err := a.Join(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	lost, kept := f.reqs[0], f.reqs[1]
	if _, err := f.raw.Exec(`UPDATE call_room_owners SET expires_at=1 WHERE room_id=`+f.quote, lost.RoomID); err != nil {
		t.Fatal(err)
	}
	a.chatStore = failRecovery{a.chatStore}
	a.ReconcileTenants(ctx)
	if err := b.ClaimRoom(ctx, routedOrg, lost.RoomID); !errors.Is(err, store.ErrCallOwnerLost) {
		t.Fatalf("claim after the failed recovery: %v, want the first replica to have taken it again", err)
	}
	for range 3 {
		f.age(t, 30*time.Second)
		ageChecks(a, 30*time.Second)
		a.ReconcileTenants(ctx)
	}
	if err := b.ClaimRoom(ctx, routedOrg, lost.RoomID); err != nil {
		t.Fatalf("takeover 90 s after the failed recovery: %v", err)
	}
	if holds(a, lost.RoomID) || !holds(a, kept.RoomID) {
		t.Fatal("want the first replica to let go of the lost call only")
	}
}

// checkHookStore runs onCheck while a call is checked. With skip set the renewal finds the lease
// locked by another transaction, which PostgreSQL skips.
type checkHookStore struct {
	store.ChatStore
	onCheck func()
	skip    bool
}

func (s *checkHookStore) CallSeats(ctx context.Context, tenant, room string) ([]store.CallSeat, error) {
	seats, err := s.ChatStore.CallSeats(ctx, tenant, room)
	if s.onCheck != nil {
		s.onCheck()
	}
	return seats, err
}

func (s *checkHookStore) RenewCallRooms(ctx context.Context, leases []store.CallLease, ttl time.Duration) ([]string, error) {
	if s.skip {
		return nil, nil
	}
	return s.ChatStore.RenewCallRooms(ctx, leases, ttl)
}

// The late check of a call past callCheckLimit succeeds, but its renewal finds nothing: when the
// ownership ran out meanwhile, the call is let go; when its row was only locked, it stays.
func TestLateCheckKeepsOnlyACallStillOwned(t *testing.T) {
	t.Parallel()
	for _, taken := range []bool{true, false} {
		t.Run(map[bool]string{true: "taken over during the check", false: "row locked"}[taken], func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newOwnershipFixture(t, 1)
			a, _ := f.replica()
			b, _ := f.replica()
			call := f.reqs[0]
			if _, err := a.Join(ctx, call); err != nil {
				t.Fatal(err)
			}
			hook := &checkHookStore{ChatStore: a.chatStore, skip: !taken}
			a.chatStore = hook
			if taken {
				hook.onCheck = func() {
					hook.onCheck = nil
					f.age(t, roomOwnerTTL+time.Second)
					if err := b.ClaimRoom(ctx, routedOrg, call.RoomID); err != nil {
						t.Errorf("takeover: %v", err)
					}
				}
			}
			ageChecks(a, callCheckLimit+time.Minute)
			if err := a.ClaimRoom(ctx, routedOrg, call.RoomID); errors.Is(err, store.ErrCallOwnerLost) != taken || (!taken && err != nil) {
				t.Fatalf("late check: %v", err)
			}
			a.ReconcileTenants(ctx)
			if holds(a, call.RoomID) == taken {
				t.Fatalf("still held here: %v", !taken)
			}
		})
	}
}

// slowCleanupStore never answers for the clean-up queue of org.
type slowCleanupStore struct {
	store.ChatStore
	org string
}

func (s slowCleanupStore) PendingCallEvictions(ctx context.Context, tenant, user string, limit int) ([]store.CallEviction, error) {
	if tenant == s.org {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.ChatStore.PendingCallEvictions(ctx, tenant, user, limit)
}

// One org's clean-up takes too long, because its queue is long or the database is slow for it.
// Its other calls don't wait for that again in the pass, and the calls of another org get their own
// clean-up and check.
func TestOneOrgsCleanupHoldsUpNoOtherOrg(t *testing.T) {
	t.Parallel()
	for _, queue := range []bool{true, false} {
		t.Run(map[bool]string{true: "long queue", false: "slow database"}[queue], func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			const otherOrg = "00000000-0000-4000-8000-0000000000f2"
			f := newOwnershipFixture(t, 6)
			_, others := seedOrgRoom(t, f.st, otherOrg, "other-carol", "other-dave")
			lk := newFakeLiveKit(t)
			a, _ := f.replica()
			a.livekit = lk.client
			other := others[0]
			other.ProtectIP = true
			for _, r := range append(f.reqs, other) {
				r.ProtectIP = true
				if _, err := a.Join(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			evictions := 1
			if queue {
				evictions = 150
				lk.mu.Lock()
				lk.onRequest = func(string, string, string) { time.Sleep(20 * time.Millisecond) }
				lk.mu.Unlock()
			} else {
				a.chatStore = slowCleanupStore{a.chatStore, routedOrg}
			}
			for i := range evictions {
				if err := f.st.Chat().QueueCallEviction(ctx, store.CallEviction{TenantID: routedOrg, LiveKitRoom: fmt.Sprintf("ky_old_%d", i)}); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.st.Chat().QueueCallEviction(ctx, store.CallEviction{TenantID: otherOrg, LiveKitRoom: "ky_other"}); err != nil {
				t.Fatal(err)
			}
			ageChecks(a, time.Minute)
			a.mu.Lock()
			a.calls[other.RoomID].reconciled = 1 // the other org's call comes last
			a.mu.Unlock()
			shortPass(a, 2*time.Second)
			a.mu.Lock()
			defer a.mu.Unlock()
			if age := time.Since(a.calls[other.RoomID].checked); age > 30*time.Second {
				t.Fatalf("the other org's call was last checked %v ago", age)
			}
			if age := time.Since(a.calls[f.reqs[0].RoomID].checked); age < 30*time.Second {
				t.Fatal("the clean-up of the first org was not too long: nothing tested")
			}
		})
	}
}

// An SFU that doesn't answer is waited for once in a pass, not once for each org.
func TestSilentSFUIsWaitedForOnceInAPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newOwnershipFixture(t, 1)
	lk := newFakeLiveKit(t)
	a, _ := f.replica()
	a.livekit = lk.client
	calls := f.reqs
	for i := range 3 {
		_, more := seedOrgRoom(t, f.st, fmt.Sprintf("00000000-0000-4000-8000-0000000000e%d", i), fmt.Sprintf("one-%d", i), fmt.Sprintf("two-%d", i))
		calls = append(calls, more[0])
	}
	for _, r := range calls {
		r.ProtectIP = true
		if _, err := a.Join(ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := f.st.Chat().QueueCallEviction(ctx, store.CallEviction{TenantID: r.TenantID, LiveKitRoom: "ky_old_" + r.RoomID}); err != nil {
			t.Fatal(err)
		}
	}
	gone := make(chan struct{})
	t.Cleanup(func() { close(gone) })
	var asked atomic.Int32
	lk.mu.Lock()
	lk.fail = func(string, string) bool {
		asked.Add(1)
		<-gone
		return true
	}
	lk.mu.Unlock()
	shortPass(a, 4*time.Second)
	if n := asked.Load(); n != 1 {
		t.Fatalf("the SFU was waited for %d times, want once", n)
	}
}
