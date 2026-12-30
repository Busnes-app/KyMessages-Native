package chat

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// negotiate has two people of a call exchange an offer and its answer, ago before now.
func negotiate(m *CallManager, room, call string, from, to JoinCallRequest, fromPeer, toPeer string, ago time.Duration) {
	for _, s := range []struct {
		who  JoinCallRequest
		to   string
		kind string
	}{{from, toPeer, "offer"}, {to, fromPeer, "answer"}} {
		m.HandleClientFrame(context.Background(), s.who.UserID, false, ClientFrame{Type: ClientFrameCallSignal, RoomID: room, CallID: call, SessionHash: s.who.SessionHash, ToPeerID: s.to, Kind: s.kind, Data: json.RawMessage(`{}`)})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if pair := m.calls[room].pairs[pairOf(from.UserID, to.UserID)]; pair != nil {
		pair.answered = pair.answered.Add(-ago)
	}
}

// A pair of people whose direct link never worked is counted once per call, whoever reports it
// and however often, and only by people in that call.
func TestBlockedPairsAreCountedOncePerCall(t *testing.T) {
	t.Parallel()
	for _, routed := range []bool{false, true} {
		name := "single"
		if routed {
			name = "routed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st, room, requests := seedRoutedCall(t)
			requests = requests[:2]
			m := NewCallManager(st.Chat(), NewHub(&captureBus{}), nil, nil)
			if routed {
				m.EnableRoomRouting()
			}
			join := func() (call string, peers []string) {
				t.Helper()
				for _, req := range requests {
					resp, err := m.Join(ctx, req)
					if err != nil {
						t.Fatal(err)
					}
					call, peers = resp.CallID, append(peers, resp.PeerID)
				}
				return call, peers
			}
			report := func(from int, call, to string) {
				m.HandleClientFrame(ctx, requests[from].UserID, false, ClientFrame{Type: ClientFrameCallLinkFailed, RoomID: room, CallID: call, SessionHash: requests[from].SessionHash, ToPeerID: to})
			}
			want := func(tried, calls, pairs int64) {
				t.Helper()
				if got := counted(t, m, st.Chat()); got != (store.DirectCalls{Tried: tried, Blocked: calls, Pairs: pairs}) {
					t.Fatalf("counted %+v, want %d calls, %d blocked and %d pairs", got, tried, calls, pairs)
				}
			}
			call, peers := join()
			report(0, "call_other", peers[1])
			report(0, call, "peer_unknown")
			report(0, call, peers[0]) // itself
			m.HandleClientFrame(ctx, "somebody", false, ClientFrame{Type: ClientFrameCallLinkFailed, RoomID: room, CallID: call, ToPeerID: peers[1]})
			want(0, 0, 0)
			// Somebody who offers to and answers themselves tries no call.
			negotiate(m, room, call, requests[0], requests[0], peers[0], peers[0], blockedAfter)
			report(0, call, peers[0])
			want(0, 0, 0)
			// Nothing was negotiated, or not by both, or a moment ago.
			report(0, call, peers[1])
			m.HandleClientFrame(ctx, requests[0].UserID, false, ClientFrame{Type: ClientFrameCallSignal, RoomID: room, CallID: call, SessionHash: requests[0].SessionHash, ToPeerID: peers[1], Kind: "answer", Data: json.RawMessage(`{}`)})
			m.HandleClientFrame(ctx, requests[0].UserID, false, ClientFrame{Type: ClientFrameCallSignal, RoomID: room, CallID: call, SessionHash: requests[0].SessionHash, ToPeerID: peers[1], Kind: "offer", Data: json.RawMessage(`{}`)})
			m.HandleClientFrame(ctx, requests[0].UserID, false, ClientFrame{Type: ClientFrameCallSignal, RoomID: room, CallID: call, SessionHash: requests[0].SessionHash, ToPeerID: peers[1], Kind: "answer", Data: json.RawMessage(`{}`)})
			if pair := m.calls[room].pairs[pairOf(requests[0].UserID, requests[1].UserID)]; !pair.answered.IsZero() {
				t.Fatal("somebody answered their own offer")
			}
			report(0, call, peers[1])
			negotiate(m, room, call, requests[0], requests[1], peers[0], peers[1], blockedAfter-time.Second)
			report(0, call, peers[1])
			want(1, 0, 0) // tried, not blocked
			negotiate(m, room, call, requests[0], requests[1], peers[0], peers[1], time.Second)
			report(0, call, peers[1])
			report(1, call, peers[0])
			report(0, call, peers[1])
			want(1, 1, 1)
			// Another call counts again.
			for i := int64(2); i <= 8; i++ {
				for _, req := range requests {
					m.Leave(ctx, room, req.UserID)
				}
				call, peers = join()
				want(i-1, i-1, i-1) // joined only
				negotiate(m, room, call, requests[1], requests[0], peers[1], peers[0], blockedAfter)
				want(i, i-1, i-1)
				report(1, call, peers[0])
				want(i, i, i)
			}
		})
	}
}

func TestBlockedPairsOfOneCallAreOneCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openChatTestStore(t)
	users := []string{"u1", "u2", "u3"}
	room := &store.Room{Kind: store.RoomKindChannel, Name: "three", CreatedBy: "u1"}
	if err := st.Chat().CreateRoom(ctx, room, users); err != nil {
		t.Fatal(err)
	}
	m := NewCallManager(st.Chat(), NewHub(&captureBus{}), nil, nil)
	var peers []string
	var call string
	for _, u := range users {
		resp, err := m.Join(ctx, JoinCallRequest{RoomID: room.ID, UserID: u, DisplayName: u, Audio: true})
		if err != nil {
			t.Fatal(err)
		}
		call, peers = resp.CallID, append(peers, resp.PeerID)
	}
	for i, to := range peers[1:] {
		negotiate(m, room.ID, call, JoinCallRequest{UserID: "u1"}, JoinCallRequest{UserID: users[i+1]}, peers[0], to, blockedAfter)
		m.HandleClientFrame(ctx, "u1", false, ClientFrame{Type: ClientFrameCallLinkFailed, RoomID: room.ID, CallID: call, ToPeerID: to})
	}
	if got, want := counted(t, m, st.Chat()), (store.DirectCalls{Tried: 1, Blocked: 1, Pairs: 2}); got != want {
		t.Fatalf("counted %+v, want %+v", got, want)
	}
}

// tryBlocked has two people join, exchange an offer and its answer, and report their link as blocked.
func tryBlocked(t *testing.T, m *CallManager, room string, people []JoinCallRequest) (call string) {
	t.Helper()
	var peers []string
	for _, req := range people {
		resp, err := m.Join(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		call, peers = resp.CallID, append(peers, resp.PeerID)
	}
	negotiate(m, room, call, people[0], people[1], peers[0], peers[1], blockedAfter)
	m.HandleClientFrame(context.Background(), people[0].UserID, false, ClientFrame{Type: ClientFrameCallLinkFailed, RoomID: room, CallID: call, SessionHash: people[0].SessionHash, ToPeerID: peers[1]})
	return call
}

// counted waits until m has stored its counts, and adds up the days.
func counted(t *testing.T, m *CallManager, st store.ChatStore) (sum store.DirectCalls) {
	t.Helper()
	m.counting.Wait()
	days, err := st.BlockedCalls(context.Background(), time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range days {
		if !d.Whole {
			t.Errorf("no share for %+v", d)
		}
		sum.Tried, sum.Blocked, sum.Pairs = sum.Tried+d.Tried, sum.Blocked+d.Blocked, sum.Pairs+d.Pairs
	}
	return sum
}

// A call that people join again, or that another replica takes over, stays one call and one pair.
func TestATakenOverCallIsCountedOnce(t *testing.T) {
	t.Parallel()
	c := newLimitedCall(t, nil)
	people := c.people[:2]
	first := tryBlocked(t, c.CallManager, c.room, people)
	c.CallManager.Leave(context.Background(), c.room, people[1].UserID)
	if again := tryBlocked(t, c.CallManager, c.room, people); again != first {
		t.Fatalf("joining again made call %s of %s", again, first)
	}
	want := store.DirectCalls{Tried: 1, Blocked: 1, Pairs: 1}
	if got := counted(t, c.CallManager, c.st.Chat()); got != want {
		t.Fatalf("counted %+v after joining again, want %+v", got, want)
	}
	// The next owner knows nothing of what this one counted.
	c.mu.Lock()
	delete(c.calls, c.room)
	c.mu.Unlock()
	if next := tryBlocked(t, c.CallManager, c.room, people); next != first {
		t.Fatalf("the next owner has call %s, want %s", next, first)
	}
	if got := counted(t, c.CallManager, c.st.Chat()); got != want {
		t.Fatalf("counted %+v after another owner, want %+v", got, want)
	}
}

// failingCounts is a store whose counts fail as told, and wait for hold when it is set.
type failingCounts struct {
	store.ChatStore
	hold chan struct{}
	mu   sync.Mutex
	errs []error
}

func (f *failingCounts) CountDirectCalls(ctx context.Context, day string, n store.DirectCalls) error {
	if f.hold != nil {
		<-f.hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return err
	}
	return f.ChatStore.CountDirectCalls(ctx, day, n)
}

// A count that fails is stored once the database is back, also after its call has ended.
func TestACountThatFailsIsStoredLater(t *testing.T) {
	t.Parallel()
	c := newLimitedCall(t, nil)
	down := errors.New("database down")
	f := &failingCounts{ChatStore: c.st.Chat(), hold: make(chan struct{}), errs: []error{down, down, down, down, down}}
	c.CallManager.chatStore = f
	c.countRetry = time.Millisecond
	tryBlocked(t, c.CallManager, c.room, c.people[:2])
	for _, req := range c.people[:2] {
		c.CallManager.Leave(context.Background(), c.room, req.UserID)
	}
	close(f.hold)
	if got, want := counted(t, c.CallManager, f), (store.DirectCalls{Tried: 1, Blocked: 1, Pairs: 1}); got != want {
		t.Errorf("counted %+v, want %+v", got, want)
	}
}

// After a count that may or may not be stored, its calls never count as blocked: their try may be
// missing. A new call counts as usual.
func TestACountThatMayBeStored(t *testing.T) {
	t.Parallel()
	c := newLimitedCall(t, nil)
	people := c.people[:2]
	f := &failingCounts{ChatStore: c.st.Chat(), hold: make(chan struct{}), errs: []error{store.ErrCountUnknown}}
	c.CallManager.chatStore = f
	day := time.Now().UTC().Format(time.DateOnly)
	due := func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.countsDue)
	}
	c.mu.Lock()
	c.addCountLocked(day, store.DirectCalls{Tried: 1})
	c.mu.Unlock()
	for due() > 0 { // until it is being stored
		time.Sleep(time.Millisecond)
	}
	tryBlocked(t, c.CallManager, c.room, people)
	if due() != 1 {
		t.Fatal("nothing came while the first count was being stored")
	}
	close(f.hold)
	c.counting.Wait()
	c.mu.Lock()
	c.calls[c.room].direct.blocked = nil // as if its link turned out blocked only now
	c.mu.Unlock()
	tryBlocked(t, c.CallManager, c.room, people) // the same call
	if got := counted(t, c.CallManager, f); got != (store.DirectCalls{}) {
		t.Fatalf("counted %+v after an unknown count, want nothing", got)
	}
	for _, req := range people {
		c.CallManager.Leave(context.Background(), c.room, req.UserID)
	}
	tryBlocked(t, c.CallManager, c.room, people)
	if got, want := counted(t, c.CallManager, f), (store.DirectCalls{Tried: 1, Blocked: 1, Pairs: 1}); got != want {
		t.Errorf("counted %+v for a new call, want %+v", got, want)
	}
}

// At shutdown a count that waits for its next try is stored at once, and nothing is counted after.
func TestCountsAreStoredAtShutdown(t *testing.T) {
	t.Parallel()
	c := newLimitedCall(t, nil)
	f := &failingCounts{ChatStore: c.st.Chat(), errs: []error{errors.New("database down")}}
	c.CallManager.chatStore = f
	c.countRetry = time.Hour
	tryBlocked(t, c.CallManager, c.room, c.people[:2])
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c.FinishCounts(ctx)
	if ctx.Err() != nil {
		t.Fatal("the count was not tried again at once")
	}
	c.FinishCounts(ctx) // again does nothing
	for _, req := range c.people[:2] {
		c.CallManager.Leave(context.Background(), c.room, req.UserID)
	}
	tryBlocked(t, c.CallManager, c.room, c.people[:2])
	if got, want := counted(t, c.CallManager, f), (store.DirectCalls{Tried: 1, Blocked: 1, Pairs: 1}); got != want {
		t.Errorf("counted %+v, want %+v", got, want)
	}
}

// hangingCounts is a store whose database never answers.
type hangingCounts struct{ store.ChatStore }

func (hangingCounts) CountDirectCalls(ctx context.Context, _ string, _ store.DirectCalls) error {
	<-ctx.Done()
	return ctx.Err()
}

// A database that is down, or never answers, holds a shutdown up only for the time given, and
// nothing uses the store afterwards.
func TestShutdownGivesUpOnCounts(t *testing.T) {
	t.Parallel()
	for name, wrap := range map[string]func(store.ChatStore) store.ChatStore{
		"never answers": func(st store.ChatStore) store.ChatStore { return hangingCounts{st} },
		"fails": func(st store.ChatStore) store.ChatStore {
			errs := make([]error, 100_000)
			for i := range errs {
				errs[i] = errors.New("database down")
			}
			return &failingCounts{ChatStore: st, errs: errs}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newLimitedCall(t, nil)
			c.CallManager.chatStore = wrap(c.st.Chat())
			tryBlocked(t, c.CallManager, c.room, c.people[:2])
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			began := time.Now()
			c.FinishCounts(ctx)
			if took := time.Since(began); took < 200*time.Millisecond || took > 8*time.Second {
				t.Errorf("gave up after %v", took)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.countsStoring || len(c.countsDue) != 0 {
				t.Error("still storing after the shutdown")
			}
		})
	}
}

// Signals and other calls go on while the database takes its time with a count.
func TestCallsDoNotWaitForTheirCount(t *testing.T) {
	t.Parallel()
	c := newLimitedCall(t, nil)
	f := &failingCounts{ChatStore: c.st.Chat(), hold: make(chan struct{})}
	c.CallManager.chatStore = f
	done := make(chan struct{})
	go func() {
		defer close(done)
		tryBlocked(t, c.CallManager, c.room, c.people[:2])
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Error("the call waited for its count")
	}
	close(f.hold)
	<-done
	if got, want := counted(t, c.CallManager, f), (store.DirectCalls{Tried: 1, Blocked: 1, Pairs: 1}); got != want {
		t.Errorf("counted %+v, want %+v", got, want)
	}
}

// The daily limit takes a whole call out of both numbers, and ends with the day.
func TestCountedCallsPerDay(t *testing.T) {
	t.Parallel()
	c := newLimitedCall(t, nil)
	people := c.people[:2]
	for range countedPerDay + 2 {
		tryBlocked(t, c.CallManager, c.room, people)
		for _, req := range people {
			c.CallManager.Leave(context.Background(), c.room, req.UserID)
		}
	}
	if got, want := counted(t, c.CallManager, c.st.Chat()), (store.DirectCalls{Tried: countedPerDay, Blocked: countedPerDay, Pairs: countedPerDay}); got != want {
		t.Fatalf("counted %+v, want %+v", got, want)
	}
	m := NewCallManager(c.st.Chat(), nil, nil, nil)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for range countedPerDay {
		if !m.takeCountedLocked(now, "room", "a", "b") {
			t.Fatal("refused under the limit")
		}
	}
	if m.takeCountedLocked(now, "other", "c", "a") || m.takeCountedLocked(now, "room", "c", "d") {
		t.Error("a person or a room counts over the limit")
	}
	if !m.takeCountedLocked(now, "other", "c", "d") {
		t.Error("a refused call used up somebody's count")
	}
	if !m.takeCountedLocked(now.Add(24*time.Hour), "room", "a", "b") {
		t.Error("the limit outlasts the day")
	}
}

// The links of someone who left are forgotten, however they left; the others' stay.
func TestPairsOfPeopleWhoLeft(t *testing.T) {
	t.Parallel()
	for name, leave := range map[string]func(*CallManager, string, string){
		"left":         func(m *CallManager, room, user string) { m.Leave(context.Background(), room, user) },
		"left, routed": func(m *CallManager, room, user string) { m.Leave(context.Background(), room, user) },
		"removed":      func(m *CallManager, room, user string) { m.dropPeerSingle(context.Background(), room, user) },
		"guests revoked": func(m *CallManager, room, user string) {
			m.mu.Lock()
			for _, p := range m.calls[room].peers {
				p.IsGuest = p.UserID == user
			}
			m.mu.Unlock()
			if err := m.revokeRoomGuestsSingle(context.Background(), room, "", "guest_revoked"); err != nil {
				t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newLimitedCall(t, nil)
			m := c.CallManager
			if name != "left, routed" {
				m = NewCallManager(c.st.Chat(), NewHub(c.bus), nil, nil)
			}
			var call string
			var peers []string
			for _, req := range c.people[:3] {
				resp, err := m.Join(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				call, peers = resp.CallID, append(peers, resp.PeerID)
			}
			for _, p := range [][2]int{{0, 1}, {1, 2}, {2, 0}} {
				negotiate(m, c.room, call, c.people[p[0]], c.people[p[1]], peers[p[0]], peers[p[1]], 0)
			}
			leave(m, c.room, c.people[1].UserID)
			m.mu.Lock()
			defer m.mu.Unlock()
			pairs := m.calls[c.room].pairs
			if len(pairs) != 1 || pairs[pairOf(c.people[0].UserID, c.people[2].UserID)] == nil {
				t.Fatalf("links kept = %v, want only the one between the two who stay", pairs)
			}
		})
	}
}
