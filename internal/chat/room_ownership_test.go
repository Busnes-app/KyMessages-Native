package chat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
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
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver, f.quote = "pgx", "$1"
	}
	if f.raw, err = sql.Open(driver, cfg.DSN); err != nil {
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

func shortPass(m *CallManager, budget time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	m.ReconcileTenants(ctx)
}

// 300 quiet calls outlast passes that each have time to check only a few of them: no call loses
// its owner or anyone in it, and every call has its turn before one is checked again.
func TestOwnerKeepsAllCallsWhenPassesAreCutShort(t *testing.T) {
	t.Parallel()
	const calls = 300
	f := newOwnershipFixture(t, calls)
	m, slow := f.replica()
	for _, r := range f.reqs {
		if _, err := m.Join(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	owners := func() map[string]string {
		m.mu.Lock()
		defer m.mu.Unlock()
		out := map[string]string{}
		for room, c := range m.calls {
			out[room] = fmt.Sprintf("generation %d, %d people", c.session.OwnerGeneration, len(c.peers))
		}
		return out
	}
	slow.reset(10 * time.Millisecond)
	seen := map[string]bool{}
	for pass := range 6 { // three minutes: twice as long as an ownership lasts
		f.age(t, 30*time.Second)
		shortPass(m, 300*time.Millisecond)
		checked := slow.reset(10 * time.Millisecond)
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
	holds := func(m *CallManager, room string) bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.calls[room] != nil
	}
	refused := func(when string) {
		t.Helper()
		if _, err := b.Join(ctx, lost); !errors.Is(err, store.ErrCallOwnerLost) {
			t.Fatalf("second owner %s: %v", when, err)
		}
	}
	// Clean-up uses up every pass, so no call is checked at all.
	a.SetCleanupLease(func(ctx context.Context) (bool, error) { <-ctx.Done(); return false, ctx.Err() })
	for range 3 {
		f.age(t, 60*time.Second)
		shortPass(a, time.Second)
		refused("after a pass that renewed and checked nothing")
	}
	// The first replica dies: nothing renews.
	f.age(t, 85*time.Second)
	refused("85 s after the last renewal")
	kept, err := f.st.Chat().RenewCallRooms(ctx, a.routing.holder, []string{f.reqs[0].RoomID, f.reqs[1].RoomID, f.reqs[2].RoomID, f.reqs[4].RoomID, f.reqs[5].RoomID}, roomOwnerTTL)
	if err != nil || len(kept) != 5 {
		t.Fatalf("renewed %d, %v", len(kept), err)
	}
	f.age(t, 6*time.Second)
	if _, err := b.Join(ctx, lost); err != nil {
		t.Fatalf("takeover 91 s after the last renewal: %v", err)
	}
	// It comes back, with time for one check.
	a.SetCleanupLease(nil)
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
