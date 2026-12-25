package chat

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"testing/synctest"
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
			want := func(calls, pairs int64) {
				t.Helper()
				days, err := st.Chat().BlockedCalls(ctx, time.Now().Add(-24*time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				var got store.BlockedCallsDay
				for _, d := range days {
					got.Calls, got.Pairs = got.Calls+d.Calls, got.Pairs+d.Pairs
				}
				if got.Calls != calls || got.Pairs != pairs {
					t.Fatalf("counted %+v, want %d calls and %d pairs", days, calls, pairs)
				}
			}
			call, peers := join()
			report(0, "call_other", peers[1])
			report(0, call, "peer_unknown")
			report(0, call, peers[0]) // itself
			m.HandleClientFrame(ctx, "somebody", false, ClientFrame{Type: ClientFrameCallLinkFailed, RoomID: room, CallID: call, ToPeerID: peers[1]})
			want(0, 0)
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
			want(0, 0)
			negotiate(m, room, call, requests[0], requests[1], peers[0], peers[1], time.Second)
			report(0, call, peers[1])
			report(1, call, peers[0])
			report(0, call, peers[1])
			want(1, 1)
			// Another call counts again, up to the day's limit.
			for i := int64(2); i <= blockedPerDay+2; i++ {
				for _, req := range requests {
					m.Leave(ctx, room, req.UserID)
				}
				call, peers = join()
				negotiate(m, room, call, requests[1], requests[0], peers[1], peers[0], blockedAfter)
				report(1, call, peers[0])
				want(min(i, blockedPerDay), min(i, blockedPerDay))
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
	days, err := st.Chat().BlockedCalls(ctx, time.Now().Add(-24*time.Hour))
	if err != nil || len(days) == 0 || !slices.ContainsFunc(days, func(d store.BlockedCallsDay) bool { return d.Calls == 1 && d.Pairs == 2 }) {
		t.Fatalf("counted %+v, %v; want one call with two pairs", days, err)
	}
}

// The limit holds for each person and each room, and starts again the next day (UTC).
func TestBlockedPairsPerDay(t *testing.T) {
	t.Parallel()
	var b blockedToday
	day := time.Date(2026, 1, 2, 23, 0, 0, 0, time.UTC)
	for i := range blockedPerDay {
		if !b.take(day, "room", "a", string(rune('b'+i))) {
			t.Fatalf("pair %d was not counted", i+1)
		}
	}
	for _, ids := range [][]string{{"room", "x", "y"}, {"other", "a", "x"}} {
		if b.take(day, ids...) {
			t.Fatalf("%v was counted past the limit", ids)
		}
	}
	if !b.take(day, "other", "x", "y") || !b.take(day.Add(2*time.Hour), "room", "a", "b") {
		t.Fatal("another room and people, or the next day, were not counted")
	}
}

// Nothing of a day stays in memory once it is over, although nobody reports anything any more.
func TestBlockedCountsEndWithTheDay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := &CallManager{}
		take := func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.takeBlockedLocked(time.Now(), "room", "a", "b")
		}
		counted := func() int {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.blocked.n)
		}
		time.Sleep(20 * time.Hour)
		take()
		take()
		time.Sleep(4*time.Hour - time.Second)
		if got := counted(); got != 3 {
			t.Fatalf("%d counts left before the day is over, want 3", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := counted(); got != 0 {
			t.Fatalf("%d counts left after the day", got)
		}
	})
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
