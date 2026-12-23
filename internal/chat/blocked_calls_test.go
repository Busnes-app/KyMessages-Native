package chat

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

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
			report(0, call, peers[1])
			report(1, call, peers[0])
			report(0, call, peers[1])
			want(1, 1)
			// Another call counts again.
			for _, req := range requests {
				m.Leave(ctx, room, req.UserID)
			}
			call, peers = join()
			report(1, call, peers[0])
			want(2, 2)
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
	for _, to := range peers[1:] {
		m.HandleClientFrame(ctx, "u1", false, ClientFrame{Type: ClientFrameCallLinkFailed, RoomID: room.ID, CallID: call, ToPeerID: to})
	}
	days, err := st.Chat().BlockedCalls(ctx, time.Now().Add(-24*time.Hour))
	if err != nil || len(days) == 0 || !slices.ContainsFunc(days, func(d store.BlockedCallsDay) bool { return d.Calls == 1 && d.Pairs == 2 }) {
		t.Fatalf("counted %+v, %v; want one call with two pairs", days, err)
	}
}
