package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestHubResyncUnchangedRoomsSkipsWriteLock(t *testing.T) {
	t.Parallel()
	hub := NewHub(NewMemoryBus())
	c := &Client{userID: "alice", tenantID: "default", rooms: map[string]struct{}{}}
	hub.register(c, []string{"r1", "r2"})
	hub.SetRoomSource(func(context.Context, string, string) ([]string, error) {
		return []string{"r2", "r1"}, nil
	})

	// Hold hub.mu.RLock concurrently: if resync tried to acquire hub.mu.Lock() for unchanged
	// rooms, it would block until we release the read lock.
	hub.mu.RLock()
	done := make(chan struct{})
	go func() {
		hub.resync(context.Background(), c)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		hub.mu.RUnlock()
		t.Fatal("resync blocked on hub.mu.Lock() even though rooms were unchanged")
	}
	hub.mu.RUnlock()
}

func TestHubBatchSessionCheckEvictsOnlyInvalid(t *testing.T) {
	t.Parallel()
	hub := NewHub(NewMemoryBus())
	defer hub.Close()
	hub.pingInterval = 20 * time.Millisecond

	var batchCalls atomic.Int32
	var fallbackMu sync.Mutex
	var fallbackHashes []string
	var revoked sync.Map

	hub.SetBatchSessionCheck(func(_ context.Context, sessions map[string]string) (map[string]bool, error) {
		batchCalls.Add(1)
		valid := make(map[string]bool, len(sessions))
		for h := range sessions {
			if _, gone := revoked.Load(h); !gone {
				valid[h] = true
			}
		}
		return valid, nil
	})
	hub.SetSessionCheck(func(_ context.Context, _ string, hash string) (bool, error) {
		fallbackMu.Lock()
		fallbackHashes = append(fallbackHashes, hash)
		fallbackMu.Unlock()
		_, gone := revoked.Load(hash)
		return !gone, nil
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		hub.ServeConn(r.Context(), conn, "default", r.URL.Query().Get("u"), r.URL.Query().Get("s"), nil)
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	c1 := dialTestWS(t, wsURL+"?u=u1&s=s1")
	c2 := dialTestWS(t, wsURL+"?u=u2&s=s2")
	for _, c := range []*websocket.Conn{c1, c2} {
		if ev := readEvent(t, c); ev.Type != EventHello {
			t.Fatalf("first frame = %+v, want hello", ev)
		}
	}

	// Let a couple of sweeps run while both are valid: zero individual fallbacks.
	time.Sleep(60 * time.Millisecond)
	if batchCalls.Load() == 0 {
		t.Fatal("expected batched session check to run")
	}
	fallbackMu.Lock()
	nFallback := len(fallbackHashes)
	fallbackMu.Unlock()
	if nFallback != 0 {
		t.Fatalf("fallback SessionCheck called %d times while all sessions valid, want 0", nFallback)
	}

	// Revoke s2: only s2 falls back and gets evicted.
	revoked.Store("s2", true)
	if ev := readEvent(t, c2); ev.Type != EventAuthRevoked {
		t.Fatalf("revoked socket got %+v, want auth.revoked", ev)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := c2.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("revoked close = %v, want policy violation", err)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		clients, _, _ := hub.Stats()
		if clients == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live clients = %d, want 1", clients)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCallNotifyFastPathAndRaisedMaxNotifyBytes(t *testing.T) {
	t.Parallel()
	if MaxNotifyBytes != 7600 {
		t.Fatalf("MaxNotifyBytes = %d, want 7600", MaxNotifyBytes)
	}
	// A 5500-byte encrypted message now fits inline without slim refetch truncation.
	ev := Event{
		Type:   EventMessageNew,
		RoomID: "rm_big",
		Seq:    42,
		Data:   MustMarshalData(map[string]any{"id": "msg_big", "body": strings.Repeat("A", 5500)}),
	}
	encoded, err := encodeNotifyPayload(ev)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(encoded, `"refetch":true`) {
		t.Fatalf("5500-byte payload unexpectedly truncated to refetch: len=%d", len(encoded))
	}
	var dec callNotifyDecoder
	got, err := dec.decode(encoded, time.Now())
	if err != nil || got == nil || got.Type != EventMessageNew || got.Seq != 42 {
		t.Fatalf("fast-path decode = (%+v, %v)", got, err)
	}
}

func BenchmarkHubDispatchNoLocalListeners(b *testing.B) {
	hub := NewHub(NewMemoryBus())
	ev := Event{
		Type:   EventMessageNew,
		RoomID: "rm_on_other_pod",
		Seq:    99,
		Data:   MustMarshalData(map[string]any{"id": "msg_1", "body": strings.Repeat("x", 1024)}),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hub.Dispatch(ev)
	}
}

func BenchmarkCallNotifyDecodeOrdinaryEvent(b *testing.B) {
	ev := Event{
		Type:   EventMessageNew,
		RoomID: "rm_1",
		Seq:    7,
		Data:   MustMarshalData(map[string]any{"id": "msg_7", "body": strings.Repeat("a", 512)}),
	}
	payload, err := encodeNotifyPayload(ev)
	if err != nil {
		b.Fatal(err)
	}
	var dec callNotifyDecoder
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := dec.decode(payload, now); err != nil {
			b.Fatal(err)
		}
	}
}

func TestHubClientSendBufferAbsorbsGroupBurst(t *testing.T) {
	t.Parallel()
	if clientSendBuffer != 512 {
		t.Fatalf("clientSendBuffer = %d, want 512", clientSendBuffer)
	}
	hub := NewHub(NewMemoryBus())
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		hub.ServeConn(r.Context(), conn, "default", "burst_user", "sess_burst", []string{"rm_burst"})
	}))
	defer srv.Close()

	ws := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	if ev := readEvent(t, ws); ev.Type != EventHello {
		t.Fatalf("first frame = %+v, want hello", ev)
	}

	// Publish a 300-message burst without reading in between: would have triggered
	// "slow consumer" disconnect at buffer=128, but must absorb cleanly at 512.
	const burst = 300
	for i := 1; i <= burst; i++ {
		hub.Dispatch(Event{
			Type:   EventMessageNew,
			RoomID: "rm_burst",
			Seq:    int64(i),
			Data:   MustMarshalData(map[string]any{"seq": i}),
		})
	}
	for i := 1; i <= burst; i++ {
		ev := readEvent(t, ws)
		if ev.Type != EventMessageNew || ev.Seq != int64(i) {
			t.Fatalf("burst frame %d = %+v, want seq=%d", i, ev, i)
		}
	}
}

func TestHubOffloadedDispatchDoesNotStallFanout(t *testing.T) {
	t.Parallel()

	t.Run("guest_eventSeq_offload_preserves_order_and_never_blocks_members", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()

		seqEntered := make(chan struct{}, 1)
		seqRelease := make(chan struct{})
		hub.SetGuestHistory(
			func(id string) (int64, bool) { return 5, id == "gst_slow" },
			func(ctx context.Context, _, _, msgID string) (int64, error) {
				select {
				case seqEntered <- struct{}{}:
				default:
				}
				select {
				case <-seqRelease:
					return 10, nil
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			},
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			if r.URL.Query().Get("role") == "guest" {
				hub.ServeGuestConn(r.Context(), conn, "org-1", "gst_slow", []string{"rm_guest"})
				return
			}
			hub.ServeConn(r.Context(), conn, "org-1", "usr_fast", "sess_fast", []string{"rm_guest", "rm_other"})
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		guest := dialTestWS(t, wsURL+"?role=guest")
		member := dialTestWS(t, wsURL+"?role=member")
		for _, c := range []*websocket.Conn{guest, member} {
			if ev := readEvent(t, c); ev.Type != EventHello {
				t.Fatalf("first frame = %+v, want hello", ev)
			}
		}

		// Dispatch a reaction (Seq=0 -> triggers slow eventSeq DB lookup) followed by a message.
		dispatchDone := make(chan struct{})
		go func() {
			hub.Dispatch(Event{Type: EventReactionSet, RoomID: "rm_guest", Data: MustMarshalData(map[string]string{"message_id": "m10"})})
			hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_guest", Seq: 11})
			hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_other", Seq: 1})
			close(dispatchDone)
		}()

		// Dispatch must finish immediately without waiting on seqRelease.
		select {
		case <-dispatchDone:
		case <-time.After(time.Second):
			close(seqRelease)
			t.Fatal("Hub.Dispatch stalled waiting on guest eventSeq DB lookup")
		}
		select {
		case <-seqEntered:
		case <-time.After(time.Second):
			close(seqRelease)
			t.Fatal("eventSeq worker never invoked messageSeq")
		}

		// Regular member receives all 3 events immediately while messageSeq is still blocked!
		if ev := readEvent(t, member); ev.Type != EventReactionSet || ev.RoomID != "rm_guest" {
			t.Fatalf("member frame 1 = %+v, want reaction.set", ev)
		}
		if ev := readEvent(t, member); ev.Type != EventMessageNew || ev.RoomID != "rm_guest" || ev.Seq != 11 {
			t.Fatalf("member frame 2 = %+v, want rm_guest seq 11", ev)
		}
		if ev := readEvent(t, member); ev.Type != EventMessageNew || ev.RoomID != "rm_other" || ev.Seq != 1 {
			t.Fatalf("member frame 3 = %+v, want rm_other seq 1", ev)
		}

		// Release messageSeq: guest must receive reaction.set BEFORE message.new/11 (strict order).
		close(seqRelease)
		if ev := readEvent(t, guest); ev.Type != EventReactionSet {
			t.Fatalf("guest frame 1 = %+v, want reaction.set first", ev)
		}
		if ev := readEvent(t, guest); ev.Type != EventMessageNew || ev.Seq != 11 {
			t.Fatalf("guest frame 2 = %+v, want message.new/11 second", ev)
		}
	})

	t.Run("dispatchRoomCall_offload_preserves_order_and_cancels_on_close", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		hub.EnableRoomCalls(nil)
		hub.SetRoomMemberVerifier(func(_ context.Context, _, _ string, userIDs []string) (int64, map[string]bool, error) {
			active := make(map[string]bool, len(userIDs))
			for _, uid := range userIDs {
				active[uid] = true
			}
			return 1, active, nil
		})

		checkEntered := make(chan struct{}, 2)
		checkRelease := make(chan struct{})
		hub.SetSessionCheck(func(ctx context.Context, _ string, _ string) (bool, error) {
			select {
			case checkEntered <- struct{}{}:
			default:
			}
			select {
			case <-checkRelease:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			if r.URL.Query().Get("kind") == "call" {
				hub.ServeRoomCallConn(r.Context(), conn, "org-1", "alice", "sess_a", "rm_call")
				return
			}
			hub.ServeConn(r.Context(), conn, "org-1", "bob", "sess_b", []string{"rm_chat"})
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		aliceCall := dialTestWS(t, wsURL+"?kind=call")
		bobChat := dialTestWS(t, wsURL+"?kind=chat")
		for _, c := range []*websocket.Conn{aliceCall, bobChat} {
			if ev := readEvent(t, c); ev.Type != EventHello {
				t.Fatalf("first frame = %+v, want hello", ev)
			}
		}

		dispatchDone := make(chan struct{})
		go func() {
			hub.Dispatch(Event{Type: EventCallSignal, RoomID: "rm_call", UserID: "alice", SessionHash: "sess_a", Data: MustMarshalData(map[string]int{"step": 1})})
			hub.Dispatch(Event{Type: EventCallSignal, RoomID: "rm_call", UserID: "alice", SessionHash: "sess_a", Data: MustMarshalData(map[string]int{"step": 2})})
			hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_chat", Seq: 42})
			close(dispatchDone)
		}()

		select {
		case <-dispatchDone:
		case <-time.After(time.Second):
			close(checkRelease)
			hub.Close()
			t.Fatal("Hub.Dispatch stalled waiting on dispatchRoomCall sessionValid")
		}
		select {
		case <-checkEntered:
		case <-time.After(time.Second):
			close(checkRelease)
			hub.Close()
			t.Fatal("dispatchRoomCall worker never called sessionValid")
		}

		// Bob receives chat immediately while Alice's call sessionValid is still blocked!
		if ev := readEvent(t, bobChat); ev.Type != EventMessageNew || ev.Seq != 42 {
			close(checkRelease)
			hub.Close()
			t.Fatalf("bob frame = %+v, want rm_chat seq 42", ev)
		}

		close(checkRelease)
		if ev := readEvent(t, aliceCall); ev.Type != EventCallSignal || !strings.Contains(string(ev.Data), `"step":1`) {
			hub.Close()
			t.Fatalf("alice call signal 1 = %+v, want step 1", ev)
		}
		if ev := readEvent(t, aliceCall); ev.Type != EventCallSignal || !strings.Contains(string(ev.Data), `"step":2`) {
			hub.Close()
			t.Fatalf("alice call signal 2 = %+v, want step 2", ev)
		}

		// Hub.Close() drains and exits cleanly.
		closeDone := make(chan struct{})
		go func() {
			hub.Close()
			close(closeDone)
		}()
		select {
		case <-closeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Hub.Close() did not drain async dispatch workers promptly")
		}
	})
}

func TestHubDroppedRemovalNotificationBlocksLaterMessageAndEvicts(t *testing.T) {
	t.Parallel()

	t.Run("evicts_former_member_and_delivers_to_remaining_member", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()

		var mu sync.Mutex
		gen := int64(1)
		members := map[string]bool{"alice": true, "bob": true}
		var verifyCalls atomic.Int32

		hub.SetRoomGenSource(func(_ context.Context, _ string, userID string) (map[string]int64, error) {
			mu.Lock()
			defer mu.Unlock()
			out := map[string]int64{"rm_other": 1}
			if members[userID] {
				out["rm_secret"] = gen
			}
			return out, nil
		})
		hub.SetRoomMemberVerifier(func(_ context.Context, _ string, roomID string, userIDs []string) (int64, map[string]bool, error) {
			verifyCalls.Add(1)
			mu.Lock()
			defer mu.Unlock()
			active := make(map[string]bool, len(userIDs))
			for _, uid := range userIDs {
				if roomID == "rm_secret" && members[uid] {
					active[uid] = true
				}
			}
			return gen, active, nil
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			uid := r.URL.Query().Get("u")
			hub.ServeConn(r.Context(), conn, "default", uid, "sess_"+uid, []string{"rm_secret", "rm_other"})
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		alice := dialTestWS(t, wsURL+"?u=alice")
		bob := dialTestWS(t, wsURL+"?u=bob")
		for _, c := range []*websocket.Conn{alice, bob} {
			if ev := readEvent(t, c); ev.Type != EventHello {
				t.Fatalf("first frame = %+v, want hello", ev)
			}
		}

		// Both are members at gen=1: fast-path delivery without calling verifier.
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_secret", Seq: 1, MembershipGen: 1})
		if ev := readEvent(t, alice); ev.Type != EventMessageNew || ev.RoomID != "rm_secret" || ev.Seq != 1 {
			t.Fatalf("alice seq 1 = %+v", ev)
		}
		if ev := readEvent(t, bob); ev.Type != EventMessageNew || ev.RoomID != "rm_secret" || ev.Seq != 1 {
			t.Fatalf("bob seq 1 = %+v", ev)
		}
		if got := verifyCalls.Load(); got != 0 {
			t.Fatalf("verifyCalls before removal = %d, want 0", got)
		}

		// Remove alice in the store and bump gen=2, while EXPLICITLY DROPPING the
		// EventRoomMember Action:"removed" notification (never dispatched to hub).
		mu.Lock()
		delete(members, "alice")
		gen = 2
		mu.Unlock()

		// Subsequent messages at gen=2 must NEVER reach alice, must evict alice from
		// byRoom["rm_secret"], and must reach bob in strict order.
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_secret", Seq: 2, MembershipGen: 2})
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_secret", Seq: 3, MembershipGen: 2})

		if ev := readEvent(t, bob); ev.Type != EventMessageNew || ev.RoomID != "rm_secret" || ev.Seq != 2 {
			t.Fatalf("bob seq 2 = %+v", ev)
		}
		if ev := readEvent(t, bob); ev.Type != EventMessageNew || ev.RoomID != "rm_secret" || ev.Seq != 3 {
			t.Fatalf("bob seq 3 = %+v", ev)
		}

		// Send a sentinel message to rm_other: alice must receive ONLY the sentinel,
		// proving seq 2 and seq 3 from rm_secret were never delivered to alice.
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_other", Seq: 99, MembershipGen: 1})
		if ev := readEvent(t, alice); ev.RoomID != "rm_other" || ev.Seq != 99 {
			t.Fatalf("alice received %+v after removal, want only rm_other sentinel (never rm_secret)", ev)
		}

		// Confirm alice was evicted from byRoom["rm_secret"] and bob remains subscribed.
		hub.mu.RLock()
		roomSubs := len(hub.byRoom["rm_secret"])
		aliceStillSub := false
		for c := range hub.byRoom["rm_secret"] {
			if c.userID == "alice" {
				aliceStillSub = true
			}
		}
		hub.mu.RUnlock()
		if aliceStillSub || roomSubs != 1 {
			t.Fatalf("byRoom[rm_secret]: count=%d aliceStillSub=%v, want count=1 aliceStillSub=false", roomSubs, aliceStillSub)
		}
	})

	t.Run("verification_db_error_fails_closed", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()

		hub.SetRoomGenSource(func(_ context.Context, _ string, _ string) (map[string]int64, error) {
			return map[string]int64{"rm_err": 1}, nil
		})
		hub.SetRoomMemberVerifier(func(_ context.Context, _, _ string, _ []string) (int64, map[string]bool, error) {
			return 0, nil, errors.New("primary unavailable")
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			hub.ServeConn(r.Context(), conn, "default", "alice", "sess_a", []string{"rm_err"})
		}))
		defer srv.Close()

		alice := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
		if ev := readEvent(t, alice); ev.Type != EventHello {
			t.Fatalf("first frame = %+v, want hello", ev)
		}

		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_err", Seq: 2, MembershipGen: 2})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, data, err := alice.Read(ctx)
		if err == nil {
			t.Fatalf("expected fail-closed disconnect on verifier error, got frame: %s", data)
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
			t.Fatalf("close status = %v, want StatusTryAgainLater (1013)", got)
		}
	})
}

func TestHubResyncIntervalBoundedAndConcurrent(t *testing.T) {
	t.Parallel()

	if defaultResyncInterval > 30*time.Second {
		t.Fatalf("defaultResyncInterval = %s, want <= 30s", defaultResyncInterval)
	}

	t.Run("concurrent_batched_resync", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.resyncInterval = time.Hour // trigger resyncAll manually for determinism

		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		bothEntered := make(chan struct{})

		hub.SetBatchRoomGenSource(func(_ context.Context, tenantID string, userIDs []string) (map[string]map[string]int64, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur >= 2 {
				select {
				case <-bothEntered:
				default:
					close(bothEntered)
				}
			} else {
				select {
				case <-bothEntered:
				case <-time.After(500 * time.Millisecond):
				}
			}
			out := make(map[string]map[string]int64, len(userIDs))
			for _, uid := range userIDs {
				out[uid] = map[string]int64{"rm_" + tenantID: 2}
			}
			return out, nil
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			tid := r.URL.Query().Get("t")
			uid := r.URL.Query().Get("u")
			hub.ServeConn(r.Context(), conn, tid, uid, "sess_"+uid, []string{"rm_" + tid})
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		c1 := dialTestWS(t, wsURL+"?t=org1&u=u1")
		c2 := dialTestWS(t, wsURL+"?t=org2&u=u2")
		for _, c := range []*websocket.Conn{c1, c2} {
			if ev := readEvent(t, c); ev.Type != EventHello {
				t.Fatalf("first frame = %+v, want hello", ev)
			}
		}

		// Two tenants produce two batch jobs that must run concurrently in the worker pool.
		hub.resyncAll(context.Background())
		if got := maxInFlight.Load(); got < 2 {
			t.Fatalf("max concurrent batch resync workers = %d, want >= 2", got)
		}
	})
}

// A room lookup the store doesn't answer, at connect or in any sweep, is no answer about
// membership: the socket stays and works, a later answer applies, and only a socket without a
// completed check for the whole time limit is closed, with 1013.
func TestHubKeepsSocketsWhenTheRoomLookupIsNotAnswered(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"single", "tenant batch", "multi-tenant batch"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			hub := NewHub(NewMemoryBus())
			defer hub.Close()
			hub.resyncInterval, hub.pingInterval = time.Hour, time.Hour // the test runs the sweeps
			hub.maxResyncAge = time.Hour

			var rooms atomic.Pointer[map[string]int64] // nil: the store does not answer
			var asked atomic.Int32
			lookup := func() (map[string]int64, error) {
				asked.Add(1)
				if r := rooms.Load(); r != nil {
					return *r, nil
				}
				return nil, context.DeadlineExceeded
			}
			hub.SetRoomGenSource(func(context.Context, string, string) (map[string]int64, error) { return lookup() })
			hub.SetRoomMemberVerifier(func(_ context.Context, _, _ string, users []string) (int64, map[string]bool, error) {
				return 1, map[string]bool{users[0]: true}, nil // each event is checked by itself before it is sent
			})
			switch kind {
			case "tenant batch":
				hub.SetBatchRoomGenSource(func(_ context.Context, _ string, users []string) (map[string]map[string]int64, error) {
					r, err := lookup()
					return map[string]map[string]int64{users[0]: r}, err
				})
			case "multi-tenant batch":
				hub.SetMultiTenantBatchRoomGenSource(func(_ context.Context, users []store.TenantUser) (map[store.TenantUser]map[string]int64, error) {
					r, err := lookup()
					return map[store.TenantUser]map[string]int64{users[0]: r}, err
				})
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if conn, err := websocket.Accept(w, r, nil); err == nil {
					hub.ServeConn(r.Context(), conn, "org", "alice", "sess", []string{"rm_a", "rm_b"})
				}
			}))
			defer srv.Close()
			conn := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
			if ev := readEvent(t, conn); ev.Type != EventHello {
				t.Fatalf("first frame = %+v, want hello", ev)
			}
			gets := func(room, when string) {
				t.Helper()
				hub.Dispatch(Event{Type: EventRoomUpdated, RoomID: room, MembershipGen: 1})
				if ev := readEvent(t, conn); ev.Type != EventRoomUpdated || ev.RoomID != room {
					t.Fatalf("%s: got %+v, want the update of %s", when, ev, room)
				}
			}

			for deadline := time.Now().Add(3 * time.Second); asked.Load() == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("no check at connect")
				}
			}
			for range 2 {
				hub.resyncAll(context.Background())
			}
			if asked.Load() < 3 {
				t.Fatalf("%d lookups, want the one at connect and two sweeps", asked.Load())
			}
			gets("rm_a", "after unanswered lookups")
			gets("rm_b", "after unanswered lookups")

			rooms.Store(&map[string]int64{"rm_b": 1})
			hub.resyncAll(context.Background())
			hub.Dispatch(Event{Type: EventRoomUpdated, RoomID: "rm_a", MembershipGen: 1})
			gets("rm_b", "after an answer without rm_a")

			rooms.Store(nil)
			hub.mu.RLock()
			for c := range hub.clients {
				c.lastRoomSyncAt.Store(time.Now().Add(-hub.maxResyncAge).UnixNano())
			}
			hub.mu.RUnlock()
			hub.resyncAll(context.Background())
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, frame, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
				t.Fatalf("past the time limit: frame %s, error %v, want close 1013", frame, err)
			}
		})
	}
}

// The time limit also closes, and stops counting, a new socket whose first lookup never returns,
// not even after its deadline, on a server that has no other sockets yet.
func TestSocketWithAStuckFirstRoomLookupIsClosed(t *testing.T) {
	t.Parallel()
	hub := NewHub(NewMemoryBus())
	defer hub.Close()
	hub.maxResyncAge = 250 * time.Millisecond
	stuck := make(chan struct{})
	defer close(stuck)
	hub.SetRoomGenSource(func(context.Context, string, string) (map[string]int64, error) {
		<-stuck // whatever its context says
		return nil, context.DeadlineExceeded
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := websocket.Accept(w, r, nil); err == nil {
			hub.ServeConn(r.Context(), conn, "org", "alice", "sess", []string{"rm_a"})
		}
	}))
	defer srv.Close()
	conn := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, frame, err := conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
		t.Fatalf("frame %s, error %v, want close 1013", frame, err)
	}
	for {
		clients, users, rooms := hub.Stats()
		if clients+users+rooms == 0 {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("still counted: %d sockets, %d users, %d rooms", clients, users, rooms)
		}
		time.Sleep(time.Millisecond)
	}
}

// While no room check is answered, a socket still lists a room its person was removed from. It
// gets nothing of that room and puts nothing into it: the database is asked first, and without
// an answer the socket closes. checked says whether the socket's rooms were ever confirmed.
func TestRemovedPersonGetsNothingWhileTheRoomCheckIsNotAnswered(t *testing.T) {
	t.Parallel()
	events := map[string]Event{
		"message":       {Type: EventMessageNew, RoomID: "rm_secret", Seq: 2},
		"edit":          {Type: EventMessageEdit, RoomID: "rm_secret", Seq: 2},
		"deletion":      {Type: EventMessageDelete, RoomID: "rm_secret", Seq: 2},
		"reaction":      {Type: EventReactionSet, RoomID: "rm_secret", Seq: 2},
		"typing":        {Type: EventTyping, RoomID: "rm_secret"},
		"room update":   {Type: EventRoomUpdated, RoomID: "rm_secret"},
		"new member":    {Type: EventRoomMember, RoomID: "rm_secret", Data: MustMarshalData(RoomMemberDelta{UserID: "carol", Action: "added"})},
		"call state":    {Type: EventCallState, RoomID: "rm_secret"},
		"call signal":   {Type: EventCallSignal, RoomID: "rm_secret", UserID: "alice"},
		"call transfer": {Type: EventCallMigrate, RoomID: "rm_secret", UserID: "alice"},
		"own typing":    {},
	}
	for name, ev := range events {
		for _, checked := range []bool{true, false} {
			for _, answers := range []bool{true, false} {
				for _, gen := range []int64{2, 0} { // 0: the sender could not read the room's generation
					t.Run(fmt.Sprintf("%s/checked=%v/answers=%v/gen=%d", name, checked, answers, gen), func(t *testing.T) {
						t.Parallel()
						hub := NewHub(NewMemoryBus())
						defer hub.Close()
						hub.resyncInterval, hub.pingInterval = time.Hour, time.Hour
						var roomsAnswer, removed atomic.Bool
						roomsAnswer.Store(checked)
						hub.SetRoomGenSource(func(context.Context, string, string) (map[string]int64, error) {
							if !roomsAnswer.Load() {
								return nil, context.DeadlineExceeded
							}
							return map[string]int64{"rm_secret": 1, "rm_other": 1}, nil
						})
						hub.SetRoomGenLookup(func(_ context.Context, room string) (int64, error) {
							if room == "rm_secret" && gen == 0 {
								return 0, context.DeadlineExceeded
							}
							return 1 + min(gen, 1), nil
						})
						hub.SetRoomMemberVerifier(func(_ context.Context, _, room string, users []string) (int64, map[string]bool, error) {
							if room == "rm_secret" && !answers {
								return 0, nil, context.DeadlineExceeded
							}
							in := map[string]bool{}
							for _, u := range users {
								in[u] = room == "rm_other" || u != "alice" || !removed.Load()
							}
							return 2, in, nil
						})
						srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							if conn, err := websocket.Accept(w, r, nil); err == nil {
								u := r.URL.Query().Get("u")
								hub.ServeConn(r.Context(), conn, "org", u, "sess_"+u, []string{"rm_secret", "rm_other"})
							}
						}))
						defer srv.Close()
						dial := func(user string) *websocket.Conn {
							c := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http")+"?u="+user)
							if ev := readEvent(t, c); ev.Type != EventHello {
								t.Fatalf("first frame = %+v, want hello", ev)
							}
							pingPong(t, c) // its check at connect is over
							return c
						}
						alice, bob := dial("alice"), dial("bob")

						removed.Store(true) // the notice about it is lost
						roomsAnswer.Store(false)
						hub.resyncAll(context.Background())

						watch := alice
						if name == "own typing" {
							watch = bob // nobody in the room may see it
							if err := alice.Write(context.Background(), websocket.MessageText, []byte(`{"t":"typing","room":"rm_secret","active":true}`)); err != nil {
								t.Fatal(err)
							}
							pingPong(t, alice)
						} else {
							sent := ev
							sent.MembershipGen = gen
							hub.Dispatch(sent)
						}
						waitAsyncDrained(t, hub)
						hub.Dispatch(Event{Type: EventRoomUpdated, RoomID: "rm_other", MembershipGen: 2})
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						_, frame, err := watch.Read(ctx)
						if err != nil {
							if websocket.CloseStatus(err) == -1 || watch == bob {
								t.Fatalf("read: %v, want the other room's event or a close by the server", err)
							}
							return
						}
						var got Event
						if err := json.Unmarshal(frame, &got); err != nil || got.RoomID != "rm_other" {
							t.Fatalf("after the removal: %s, want nothing of that room", frame)
						}
					})
				}
			}
		}
	}
}

// pingPong returns once the server has handled everything conn sent before.
func pingPong(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	if err := conn.Write(context.Background(), websocket.MessageText, []byte(`{"t":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	if ev := readEvent(t, conn); ev.Type != EventPong {
		t.Fatalf("got %+v, want pong", ev)
	}
}

// waitAsyncDrained waits until the hub has finished every queued dispatch task, so a test's
// next event cannot overflow a budget the previous step filled.
func waitAsyncDrained(t *testing.T, h *Hub) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		h.asyncMu.Lock()
		keys := len(h.asyncKeyQueued)
		h.asyncMu.Unlock()
		if keys == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("dispatch tasks for %d keys never finished", keys)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHubAsyncQueueOverflowDisconnectsAndRecovers(t *testing.T) {
	t.Parallel()

	t.Run("call_control_queue_overflow_disconnects_and_recovers", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.EnableRoomCalls(nil)
		hub.SetRoomMemberVerifier(func(_ context.Context, _, _ string, userIDs []string) (int64, map[string]bool, error) {
			active := make(map[string]bool, len(userIDs))
			for _, uid := range userIDs {
				active[uid] = true
			}
			return 1, active, nil
		})

		var blockFirst atomic.Bool
		blockFirst.Store(true)
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		hub.SetSessionCheck(func(ctx context.Context, _, _ string) (bool, error) {
			if blockFirst.CompareAndSwap(true, false) {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return true, nil
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			return true, nil
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			hub.ServeRoomCallConn(r.Context(), conn, "org-1", "alice", "sess_a", "rm_call_ovf")
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		alice1 := dialTestWS(t, wsURL)
		if ev := readEvent(t, alice1); ev.Type != EventHello {
			t.Fatalf("first frame = %+v, want hello", ev)
		}

		// 1st event enters the shard worker and blocks in sessionValid.
		hub.Dispatch(Event{Type: EventCallSignal, RoomID: "rm_call_ovf", UserID: "alice", SessionHash: "sess_a", Data: MustMarshalData(map[string]int{"step": 0})})
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("call shard worker never entered sessionValid")
		}

		// Fill the shard queue to exact capacity, then overflow with EventCallMigrate.
		for i := 1; i <= asyncDispatchQueuePerWorker; i++ {
			hub.Dispatch(Event{Type: EventCallSignal, RoomID: "rm_call_ovf", UserID: "alice", SessionHash: "sess_a", Data: MustMarshalData(map[string]int{"step": i})})
		}
		hub.Dispatch(Event{Type: EventCallMigrate, RoomID: "rm_call_ovf", UserID: "alice", SessionHash: "sess_a", Data: MustMarshalData(map[string]string{"target_mode": "sfu_livekit"})})

		// Socket MUST close with retryable StatusTryAgainLater (1013), never silently drop.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, data, err := alice1.Read(ctx)
		if err == nil {
			close(release)
			t.Fatalf("expected 1013 close on call queue overflow, got frame: %s", data)
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
			close(release)
			t.Fatalf("call overflow close status = %v, want StatusTryAgainLater (1013)", got)
		}

		// Wait for alice1 to unregister, unblock worker, reconnect, and confirm clean recovery.
		deadline := time.Now().Add(2 * time.Second)
		for {
			if clients, _, _ := hub.Stats(); clients == 0 {
				break
			}
			if time.Now().After(deadline) {
				close(release)
				t.Fatal("alice1 never unregistered after 1013 close")
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
		// The overflow filled the per-key budget: the recovery event must not race its drain.
		waitAsyncDrained(t, hub)
		alice2 := dialTestWS(t, wsURL)
		if ev := readEvent(t, alice2); ev.Type != EventHello {
			t.Fatalf("reconnected first frame = %+v, want hello", ev)
		}
		hub.Dispatch(Event{Type: EventCallMigrate, RoomID: "rm_call_ovf", UserID: "alice", SessionHash: "sess_a", Data: MustMarshalData(map[string]string{"recovered": "yes"})})
		for {
			ev := readEvent(t, alice2)
			if ev.Type == EventCallMigrate && strings.Contains(string(ev.Data), `"recovered":"yes"`) {
				break
			}
			if ev.Type != EventCallSignal {
				t.Fatalf("unexpected event during recovery: %+v", ev)
			}
		}
	})

	t.Run("guest_room_queue_overflow_disconnects_and_recovers", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()

		var blockFirst atomic.Bool
		blockFirst.Store(true)
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		hub.SetGuestHistory(
			func(id string) (int64, bool) { return 5, id == "gst_ovf" },
			func(ctx context.Context, _, _, _ string) (int64, error) {
				if blockFirst.CompareAndSwap(true, false) {
					select {
					case entered <- struct{}{}:
					default:
					}
					select {
					case <-release:
						return 10, nil
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				}
				return 10, nil
			},
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			hub.ServeGuestConn(r.Context(), conn, "org-1", "gst_ovf", []string{"rm_guest_ovf"})
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		guest1 := dialTestWS(t, wsURL)
		if ev := readEvent(t, guest1); ev.Type != EventHello {
			t.Fatalf("first frame = %+v, want hello", ev)
		}

		// 1st event enters the room shard worker and blocks in messageSeq.
		hub.Dispatch(Event{Type: EventReactionSet, RoomID: "rm_guest_ovf", Data: MustMarshalData(map[string]string{"message_id": "m10"})})
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("guest room shard worker never entered messageSeq")
		}

		// Fill the room shard queue to exact capacity, then overflow with one more message.
		for i := 1; i <= asyncDispatchQueuePerWorker; i++ {
			hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_guest_ovf", Seq: int64(10 + i)})
		}
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_guest_ovf", Seq: int64(10 + asyncDispatchQueuePerWorker + 1)})

		// Guest socket MUST close with retryable StatusTryAgainLater (1013).
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, data, err := guest1.Read(ctx)
		if err == nil {
			close(release)
			t.Fatalf("expected 1013 close on guest queue overflow, got frame: %s", data)
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
			close(release)
			t.Fatalf("guest overflow close status = %v, want StatusTryAgainLater (1013)", got)
		}

		// Unblock worker, reconnect, and verify subsequent room events deliver cleanly.
		close(release)
		waitAsyncDrained(t, hub)
		guest2 := dialTestWS(t, wsURL)
		if ev := readEvent(t, guest2); ev.Type != EventHello {
			t.Fatalf("reconnected guest first frame = %+v, want hello", ev)
		}
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_guest_ovf", Seq: 9999})
		if ev := readEvent(t, guest2); ev.Type != EventMessageNew || ev.Seq != 9999 {
			t.Fatalf("recovered guest event = %+v, want message.new seq 9999", ev)
		}
	})
}

// Verify the membership generation fence must cover ALL room-scoped member events (chat message,
// zero-gen unstamped event, CallManager.broadcastState, LobbyManager knock, typing)
// AND guest revocation (both chat and room-call guest sockets), before any periodic sweep.
func TestHubGenerationFenceCoversAllRoomEventsAndGuestRevocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openChatTestStore(t)

	for _, u := range []*store.User{
		{ID: "u_fa_alice", Username: "fa_alice", Role: "user", Status: "active"},
		{ID: "u_fa_bob", Username: "fa_bob", Role: "user", Status: "active"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	res, err := st.Chat().UpsertMeeting(ctx, store.UpsertMeetingParams{
		ID:            "mtg_fa",
		TenantID:      store.DefaultTenantID,
		OrganizerSub:  "fa_bob",
		OrganizerID:   "u_fa_bob",
		MemberUserIDs: []string{"u_fa_bob", "u_fa_alice"},
		Title:         "Fence Meeting",
	})
	if err != nil {
		t.Fatal(err)
	}
	roomID := res.Room.ID
	otherRoom := &store.Room{ID: "rm_fa_other", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Other", CreatedBy: "u_fa_bob"}
	if err := st.Chat().CreateRoom(ctx, otherRoom, []string{"u_fa_bob", "u_fa_alice"}); err != nil {
		t.Fatal(err)
	}

	// Pod A (receives remote events; removal/revocation bus notifications to Pod A are DROPPED).
	hubA := NewHub(NewMemoryBus())
	defer hubA.Close()
	hubA.resyncInterval = time.Hour // prove enforcement happens BEFORE any periodic sweep
	hubA.pingInterval = time.Hour
	hubA.EnableRoomCalls(nil)
	hubA.SetRoomSource(st.Chat().ListUserRoomIDs)
	hubA.SetRoomGenSource(st.Chat().ListUserRoomGens)
	hubA.SetBatchRoomGenSource(st.Chat().BatchListUserRoomGens)
	hubA.SetRoomMemberVerifier(st.Chat().VerifyRoomMembers)
	hubA.SetRoomGenLookup(st.Chat().GetRoomMembershipGen)

	// Shared guest revocation state checked live by Pod A's guestValid.
	var guestRevoked atomic.Bool
	hubA.SetGuestCheck(func(guestID string) (bool, error) {
		return guestID == "gst_fa_1" && !guestRevoked.Load(), nil
	})
	hubA.SetGuestHistory(
		func(guestID string) (int64, bool) { return 0, guestID == "gst_fa_1" },
		func(context.Context, string, string, string) (int64, error) { return 1, nil },
	)

	// Pod B emits room events and forwards them to Pod A via a controlled relay bus.
	var dropRelay atomic.Bool
	busB := &relayTestBus{onRoom: func(ev Event) {
		if dropRelay.Load() {
			return
		}
		hubA.Dispatch(ev)
	}}
	hubB := NewHub(busB)
	defer hubB.Close()
	hubB.resyncInterval = time.Hour
	hubB.pingInterval = time.Hour
	hubB.SetRoomSource(st.Chat().ListUserRoomIDs)
	hubB.SetRoomGenSource(st.Chat().ListUserRoomGens)
	hubB.SetRoomMemberVerifier(st.Chat().VerifyRoomMembers)
	hubB.SetRoomGenLookup(st.Chat().GetRoomMembershipGen)

	callMgrB := NewCallManager(st.Chat(), hubB, nil, nil)
	lobbyB := NewLobbyManager(hubB, callMgrB)

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		q := r.URL.Query()
		switch q.Get("kind") {
		case "member":
			hubA.ServeConn(r.Context(), conn, store.DefaultTenantID, q.Get("u"), "sess_"+q.Get("u"), []string{roomID, otherRoom.ID})
		case "member_call":
			hubA.ServeRoomCallConn(r.Context(), conn, store.DefaultTenantID, q.Get("u"), "sess_"+q.Get("u"), roomID)
		case "guest":
			hubA.ServeGuestConn(r.Context(), conn, store.DefaultTenantID, q.Get("u"), []string{roomID})
		case "guest_call":
			hubA.ServeGuestRoomCallConn(r.Context(), conn, store.DefaultTenantID, q.Get("u"), roomID)
		}
	}))
	defer srvA.Close()
	wsA := "ws" + strings.TrimPrefix(srvA.URL, "http")

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		uid := r.URL.Query().Get("u")
		hubB.ServeConn(r.Context(), conn, store.DefaultTenantID, uid, "sess_b_"+uid, []string{roomID})
	}))
	defer srvB.Close()
	wsB := "ws" + strings.TrimPrefix(srvB.URL, "http")

	aliceChat := dialTestWS(t, wsA+"?kind=member&u=u_fa_alice")
	aliceCall := dialTestWS(t, wsA+"?kind=member_call&u=u_fa_alice")
	bobChat := dialTestWS(t, wsA+"?kind=member&u=u_fa_bob")
	guestChat := dialTestWS(t, wsA+"?kind=guest&u=gst_fa_1")
	guestCall := dialTestWS(t, wsA+"?kind=guest_call&u=gst_fa_1")
	bobPodB := dialTestWS(t, wsB+"?u=u_fa_bob")
	for _, c := range []*websocket.Conn{aliceChat, aliceCall, bobChat, guestChat, guestCall, bobPodB} {
		if ev := readEvent(t, c); ev.Type != EventHello {
			t.Fatalf("first frame = %+v, want hello", ev)
		}
	}

	// Remove alice on primary DB and revoke guest — DROP all bus notifications to Pod A.
	dropRelay.Store(true)
	changes, err := st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, roomID, "u_fa_alice")
	if err != nil || len(changes) != 1 {
		t.Fatalf("RemoveRoomMemberWithBots = (%+v, %v)", changes, err)
	}
	guestRevoked.Store(true)
	dropRelay.Store(false)

	// 1. Emit CallManager.broadcastState from Pod B (must carry live gen and never reach alice or guest).
	callMgrB.broadcastState(ctx, roomID, CallStatePayload{CallID: "call_fa", RoomID: roomID, Active: true, Mode: store.CallModeP2PMesh, Epoch: 1})
	if ev := readEvent(t, bobChat); ev.Type != EventCallState || ev.RoomID != roomID {
		t.Fatalf("bob got %+v, want call.state", ev)
	}

	// Both aliceCall (removed member call socket) and guestChat + guestCall (revoked guest)
	// MUST be closed with 1008 Policy Violation immediately without receiving call.state.
	for name, c := range map[string]*websocket.Conn{"aliceCall": aliceCall, "guestChat": guestChat, "guestCall": guestCall} {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, frame, err := c.Read(rctx)
		cancel()
		if err == nil {
			t.Fatalf("%s received frame %s after removal/revocation, want 1008 close", name, frame)
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusPolicyViolation {
			t.Fatalf("%s close status = %v, want StatusPolicyViolation (1008)", name, got)
		}
	}

	// 2. Emit LobbyManager knock from Pod B.
	lobbyB.publishKnock(ctx, res.Meeting, "gst_new_visitor", "Secret Visitor", time.Now().UnixMilli())
	if ev := readEvent(t, bobChat); ev.Type != EventLobbyKnock || ev.RoomID != roomID {
		t.Fatalf("bob got %+v, want lobby.knock", ev)
	}

	// 3. Emit socket ClientFrameTyping from Bob on Pod B (must stamp live primary gen, never stale cache).
	wctx, wcancel := context.WithTimeout(ctx, 2*time.Second)
	if err := bobPodB.Write(wctx, websocket.MessageText, []byte(`{"t":"typing","room":"`+roomID+`","active":true}`)); err != nil {
		wcancel()
		t.Fatalf("bobPodB typing write: %v", err)
	}
	wcancel()
	if ev := readEvent(t, bobChat); ev.Type != EventTyping || ev.RoomID != roomID {
		t.Fatalf("bob got %+v, want typing", ev)
	}

	// 4. Emit a normal chat message from Pod B.
	msg, created, err := st.Chat().CreateMessage(ctx, store.CreateMessageParams{
		TenantID: store.DefaultTenantID, RoomID: roomID, SenderID: "u_fa_bob", SenderName: "Bob",
		Encoding: store.MessageEncodingPlainV1, Body: "after-removal-secret",
	})
	if err != nil || !created {
		t.Fatalf("CreateMessage = (%+v, %v, %v)", msg, created, err)
	}
	if err := hubB.PublishRoom(ctx, roomID, Event{
		MembershipGen: msg.RoomMembershipGen, Type: EventMessageNew, RoomID: roomID, Seq: msg.Seq,
		Data: MustMarshalData(msg),
	}); err != nil {
		t.Fatal(err)
	}
	if ev := readEvent(t, bobChat); ev.Type != EventMessageNew || ev.Seq != msg.Seq {
		t.Fatalf("bob got %+v, want message.new seq %d", ev, msg.Seq)
	}

	// 5. Force an unstamped zero-generation event directly into Pod A's Dispatch — must STILL fail closed!
	// Re-subscribe alice artificially in memory at stale gen to prove MembershipGen==0 NEVER bypasses verification.
	hubA.subscribeUserToRoom("u_fa_alice", roomID, 1)
	hubA.Dispatch(Event{Type: EventMessageNew, RoomID: roomID, Seq: msg.Seq + 1, MembershipGen: 0})
	if ev := readEvent(t, bobChat); ev.Type != EventMessageNew || ev.Seq != msg.Seq+1 {
		t.Fatalf("bob got %+v, want zero-gen verified message.new", ev)
	}

	// 6. Verify aliceChat received NONE of the above roomID events by sending a sentinel on otherRoom.
	if err := hubA.PublishRoom(ctx, otherRoom.ID, Event{Type: EventMessageNew, RoomID: otherRoom.ID, Seq: 777}); err != nil {
		t.Fatal(err)
	}
	if ev := readEvent(t, aliceChat); ev.RoomID != otherRoom.ID || ev.Seq != 777 {
		t.Fatalf("aliceChat received %+v after removal, want ONLY otherRoom sentinel", ev)
	}

	// 7. Verify an admitted guest revoked AFTER connect receives NO chat message and is kicked with 1008.
	var guest3Revoked atomic.Bool
	hubA.SetGuestCheck(func(guestID string) (bool, error) {
		return guestID == "gst_fa_3" && !guest3Revoked.Load(), nil
	})
	hubA.SetGuestHistory(
		func(guestID string) (int64, bool) { return 0, guestID == "gst_fa_3" },
		func(context.Context, string, string, string) (int64, error) { return 1, nil },
	)
	guestChat3 := dialTestWS(t, wsA+"?kind=guest&u=gst_fa_3")
	if ev := readEvent(t, guestChat3); ev.Type != EventHello {
		t.Fatalf("guestChat3 hello = %+v", ev)
	}
	guest3Revoked.Store(true)
	if err := hubB.PublishRoom(ctx, roomID, Event{
		MembershipGen: msg.RoomMembershipGen, Type: EventMessageNew, RoomID: roomID, Seq: msg.Seq + 2,
		Data: MustMarshalData(map[string]string{"body": "secret-after-guest-revoke"}),
	}); err != nil {
		t.Fatal(err)
	}
	rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
	_, frame, err := guestChat3.Read(rctx)
	rcancel()
	if err == nil {
		t.Fatalf("revoked guestChat3 received message %s, want 1008 close", frame)
	}
	if got := websocket.CloseStatus(err); got != websocket.StatusPolicyViolation {
		t.Fatalf("revoked guestChat3 close status = %v, want StatusPolicyViolation (1008)", got)
	}
}

type relayTestBus struct {
	onRoom func(Event)
}

func (b *relayTestBus) PublishRoom(_ context.Context, roomID string, ev Event) error {
	ev.RoomID = roomID
	if b.onRoom != nil {
		b.onRoom(ev)
	}
	return nil
}
func (b *relayTestBus) PublishUser(context.Context, string, Event) error { return nil }
func (b *relayTestBus) Run(ctx context.Context, _ func(Event)) error     { <-ctx.Done(); return ctx.Err() }

// Verify a delayed older `added` event (gen N) arriving after `removed` (gen N+1)
// — or arriving after a dropped removal — must NEVER resurrect a removed subscription.
func TestHubDelayedAddNeverResurrectsRemovedSubscription(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, dispatchRemovalFirst bool) {
		t.Helper()
		st := openChatTestStore(t)
		for _, u := range []*store.User{
			{ID: "u_fb_alice", Username: "fb_alice", Role: "user", Status: "active"},
			{ID: "u_fb_bob", Username: "fb_bob", Role: "user", Status: "active"},
		} {
			if err := st.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		targetRoom := &store.Room{ID: "rm_fb_target", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Target", CreatedBy: "u_fb_bob"}
		if err := st.Chat().CreateRoom(ctx, targetRoom, []string{"u_fb_bob"}); err != nil {
			t.Fatal(err)
		}
		otherRoom := &store.Room{ID: "rm_fb_other", TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Other", CreatedBy: "u_fb_bob"}
		if err := st.Chat().CreateRoom(ctx, otherRoom, []string{"u_fb_bob", "u_fb_alice"}); err != nil {
			t.Fatal(err)
		}

		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.resyncInterval = time.Hour
		hub.SetRoomSource(st.Chat().ListUserRoomIDs)
		hub.SetRoomGenSource(st.Chat().ListUserRoomGens)
		hub.SetRoomMemberVerifier(st.Chat().VerifyRoomMembers)
		hub.SetRoomGenLookup(st.Chat().GetRoomMembershipGen)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			uid := r.URL.Query().Get("u")
			rooms := []string{otherRoom.ID}
			if uid == "u_fb_bob" {
				rooms = append(rooms, targetRoom.ID)
			}
			hub.ServeConn(r.Context(), conn, store.DefaultTenantID, uid, "sess_"+uid, rooms)
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		alice := dialTestWS(t, wsURL+"?u=u_fb_alice")
		bob := dialTestWS(t, wsURL+"?u=u_fb_bob")
		for _, c := range []*websocket.Conn{alice, bob} {
			if ev := readEvent(t, c); ev.Type != EventHello {
				t.Fatalf("hello = %+v", ev)
			}
		}

		// Commit add at generation N, then remove at generation N+1 on primary DB.
		addM := &store.RoomMember{TenantID: store.DefaultTenantID, RoomID: targetRoom.ID, UserID: "u_fb_alice", Role: store.RoomRoleMember}
		if err := st.Chat().AddRoomMember(ctx, addM, ""); err != nil {
			t.Fatal(err)
		}
		genAdd := addM.RoomMembershipGen
		changes, err := st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, targetRoom.ID, "u_fb_alice")
		if err != nil || len(changes) != 1 {
			t.Fatalf("RemoveRoomMemberWithBots = (%+v, %v)", changes, err)
		}
		genRemove := changes[0].MembershipGen
		if genRemove <= genAdd {
			t.Fatalf("expected genRemove (%d) > genAdd (%d)", genRemove, genAdd)
		}

		// Optionally dispatch remove(N+1) FIRST, then delayed add(N) SECOND.
		if dispatchRemovalFirst {
			hub.Dispatch(Event{
				MembershipGen: genRemove,
				Type:          EventRoomMember,
				RoomID:        targetRoom.ID,
				Data:          MustMarshalData(RoomMemberDelta{Action: "removed", UserID: "u_fb_alice"}),
			})
			_ = readEvent(t, bob) // bob receives removal notice
		}
		hub.Dispatch(Event{
			MembershipGen: genAdd,
			Type:          EventRoomMember,
			RoomID:        targetRoom.ID,
			Data:          MustMarshalData(RoomMemberDelta{Action: "added", UserID: "u_fb_alice", Role: store.RoomRoleMember}),
		})

		// Dispatch subsequent messages (both stamped at genRemove and unstamped gen=0).
		hub.Dispatch(Event{MembershipGen: genRemove, Type: EventMessageNew, RoomID: targetRoom.ID, Seq: 10})
		hub.Dispatch(Event{MembershipGen: 0, Type: EventMessageNew, RoomID: targetRoom.ID, Seq: 11})

		// Wait until bob receives seq 11 so all room shard work has drained.
		for {
			ev := readEvent(t, bob)
			if ev.Type == EventMessageNew && ev.Seq == 11 {
				break
			}
		}

		// Verify alice is NOT in byRoom[targetRoom.ID].
		hub.mu.RLock()
		for c := range hub.byRoom[targetRoom.ID] {
			if c.userID == "u_fb_alice" {
				hub.mu.RUnlock()
				t.Fatalf("alice was resurrected in byRoom[%s] by delayed add(gen=%d) after remove(gen=%d)", targetRoom.ID, genAdd, genRemove)
			}
		}
		hub.mu.RUnlock()

		// Sentinel on otherRoom proves alice received ZERO targetRoom events.
		hub.Dispatch(Event{MembershipGen: 1, Type: EventMessageNew, RoomID: otherRoom.ID, Seq: 999})
		if ev := readEvent(t, alice); ev.RoomID != otherRoom.ID || ev.Seq != 999 {
			t.Fatalf("alice received %+v, want ONLY otherRoom sentinel", ev)
		}
	}

	t.Run("remove_dispatched_before_delayed_add", func(t *testing.T) {
		t.Parallel()
		runCase(t, true)
	})
	t.Run("removal_dropped_delayed_add_rejected_by_primary", func(t *testing.T) {
		t.Parallel()
		runCase(t, false)
	})
}

// Verify the hub enforces a real end-to-end reconciliation deadline even with more jobs
// than workers, slow primary queries, and a stalled session sweep.
func TestHubResyncEnforcesEndToEndDeadlineAndIsolatesSessionSweep(t *testing.T) {
	t.Parallel()
	hub := NewHub(NewMemoryBus())
	defer hub.Close()

	// Short deterministic bounds for the test.
	hub.pingInterval = 40 * time.Millisecond
	hub.resyncInterval = 100 * time.Millisecond
	hub.resyncSweepTimeout = 120 * time.Millisecond
	hub.maxResyncAge = 250 * time.Millisecond

	// Deliberately block sweepSessions to prove room resync & deadline watchdog are isolated.
	hub.SetSessionCheck(func(ctx context.Context, _, _ string) (bool, error) {
		select {
		case <-time.After(5 * time.Second):
			return true, nil
		case <-ctx.Done():
			return true, ctx.Err()
		}
	})

	// Initial registration sync succeeds fast; subsequent batch sweeps are slow across 16 tenants (> 8 workers).
	hub.SetRoomGenSource(func(_ context.Context, tenantID, _ string) (map[string]int64, error) {
		return map[string]int64{"rm_" + tenantID: 1}, nil
	})
	hub.SetBatchRoomGenSource(func(ctx context.Context, tenantID string, userIDs []string) (map[string]map[string]int64, error) {
		// Every tenant query takes longer than resyncSweepTimeout so late jobs miss the deadline.
		select {
		case <-time.After(400 * time.Millisecond):
			out := make(map[string]map[string]int64, len(userIDs))
			for _, uid := range userIDs {
				out[uid] = map[string]int64{"rm_" + tenantID: 1}
			}
			return out, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		tid := r.URL.Query().Get("t")
		uid := r.URL.Query().Get("u")
		hub.ServeConn(r.Context(), conn, tid, uid, "sess_"+uid, []string{"rm_" + tid})
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Connect 16 clients in 16 distinct tenants (> resyncSweepWorkers=8).
	const numTenants = 16
	conns := make([]*websocket.Conn, numTenants)
	for i := range numTenants {
		c := dialTestWS(t, fmt.Sprintf("%s?t=org_%02d&u=u_%02d", wsURL, i, i))
		if ev := readEvent(t, c); ev.Type != EventHello {
			t.Fatalf("tenant %d hello = %+v", i, ev)
		}
		conns[i] = c
	}

	// Late client (org_15) had its removal dropped and primary reads are stalled:
	// MUST be closed with 1013 Try Again Later shortly after maxResyncAge (250ms),
	// well before the stalled 5s session sweep or 400ms*2 job drain!
	start := time.Now()
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, frame, err := conns[numTenants-1].Read(rctx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected 1013 close after resync deadline, got frame: %s", frame)
	}
	if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
		t.Fatalf("late client close status = %v, want StatusTryAgainLater (1013)", got)
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("late client took %v to close, want bounded close near maxResyncAge (250ms)", elapsed)
	}
}

// Verify per-key async shard caps isolate noisy rooms from unrelated rooms hashing
// to the same shard, and WebSocket call.* frames are rate-limited at the frame boundary.
func TestHubAsyncShardIsolationAndCallFrameRateLimit(t *testing.T) {
	t.Parallel()

	t.Run("noisy_room_does_not_disconnect_colliding_room_on_same_shard", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.resyncInterval = time.Hour

		// Deterministically pick two distinct rooms that hash to the exact same async shard.
		roomA := "rm_noisy_0"
		targetShard := shardIndex("room:"+roomA, asyncDispatchWorkers)
		var roomB string
		for i := 1; i < 1000; i++ {
			cand := fmt.Sprintf("rm_healthy_%d", i)
			if shardIndex("room:"+cand, asyncDispatchWorkers) == targetShard {
				roomB = cand
				break
			}
		}
		if roomB == "" {
			t.Fatal("failed to find colliding room on same shard")
		}

		var blockA atomic.Bool
		blockA.Store(true)
		enteredA := make(chan struct{}, 1)
		releaseA := make(chan struct{})
		hub.SetRoomGenSource(func(_ context.Context, _, userID string) (map[string]int64, error) {
			if userID == "alice" {
				return map[string]int64{roomA: 1}, nil
			}
			return map[string]int64{roomB: 1}, nil
		})
		hub.SetRoomMemberVerifier(func(ctx context.Context, _, roomID string, userIDs []string) (int64, map[string]bool, error) {
			if roomID == roomA && blockA.CompareAndSwap(true, false) {
				enteredA <- struct{}{}
				select {
				case <-releaseA:
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				}
			}
			active := make(map[string]bool, len(userIDs))
			for _, u := range userIDs {
				active[u] = true
			}
			return 2, active, nil
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			uid := r.URL.Query().Get("u")
			rid := roomA
			if uid == "bob" {
				rid = roomB
			}
			hub.ServeConn(r.Context(), conn, "default", uid, "sess_"+uid, []string{rid})
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		alice := dialTestWS(t, wsURL+"?u=alice")
		bob := dialTestWS(t, wsURL+"?u=bob")
		for _, c := range []*websocket.Conn{alice, bob} {
			if ev := readEvent(t, c); ev.Type != EventHello {
				t.Fatalf("hello = %+v", ev)
			}
		}

		// Stall roomA's first verification task on the shared shard worker.
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: roomA, Seq: 1, MembershipGen: 2})
		select {
		case <-enteredA:
		case <-time.After(2 * time.Second):
			close(releaseA)
			t.Fatal("roomA worker never entered verifier")
		}

		// Flood roomA far past its per-key cap (asyncDispatchMaxPerKey=32) AND well past
		// what would have filled a single unisolated shard if uncapped.
		for i := 2; i <= asyncDispatchMaxPerKey+40; i++ {
			hub.Dispatch(Event{Type: EventMessageNew, RoomID: roomA, Seq: int64(i), MembershipGen: 2})
		}

		// Simultaneously dispatch 10 events to colliding roomB (requiring async verification too!).
		for i := 1; i <= 10; i++ {
			hub.Dispatch(Event{Type: EventMessageNew, RoomID: roomB, Seq: int64(i), MembershipGen: 2})
		}

		// roomA MUST fail closed with 1013 due to its per-key budget.
		rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, frame, err := alice.Read(rctx)
		rcancel()
		if err == nil {
			close(releaseA)
			t.Fatalf("expected roomA socket to close with 1013, got frame: %s", frame)
		}
		if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
			close(releaseA)
			t.Fatalf("roomA close status = %v, want StatusTryAgainLater (1013)", got)
		}

		// Unblock roomA's stalled task; roomB MUST suffer ZERO disconnects and receive all 10 messages in order.
		close(releaseA)
		for wantSeq := int64(1); wantSeq <= 10; wantSeq++ {
			ev := readEvent(t, bob)
			if ev.Type != EventMessageNew || ev.RoomID != roomB || ev.Seq != wantSeq {
				t.Fatalf("bob got %+v, want roomB seq %d", ev, wantSeq)
			}
		}
	})

	t.Run("websocket_call_signal_frame_rate_limit", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.callFrameBurst = 5
		hub.callFrameRate = 0.5 // slow refill so a tight burst cannot refill during test

		var handled atomic.Int32
		hub.SetCallFrameHandler(func(_ context.Context, _ string, _ bool, _ ClientFrame) {
			handled.Add(1)
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			hub.ServeConn(r.Context(), conn, "default", "alice", "sess_a", []string{"rm_rl"})
		}))
		defer srv.Close()

		alice := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
		if ev := readEvent(t, alice); ev.Type != EventHello {
			t.Fatalf("hello = %+v", ev)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for i := range 25 {
			frame := fmt.Sprintf(`{"t":"call.signal","room":"rm_rl","kind":"ice","to_peer_id":"p2","data":{"i":%d}}`, i)
			if err := alice.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Fatalf("write call.signal %d: %v", i, err)
			}
		}
		// Send a ping after the burst to synchronize readLoop completion.
		if err := alice.Write(ctx, websocket.MessageText, []byte(`{"t":"ping"}`)); err != nil {
			t.Fatalf("write ping: %v", err)
		}
		if ev := readEvent(t, alice); ev.Type != EventPong {
			t.Fatalf("expected pong after burst, got %+v", ev)
		}
		if got := handled.Load(); got != 5 {
			t.Fatalf("callFrameHook invocations = %d, want exactly 5 (burst cap)", got)
		}
	})
}

// Verify direct call.signal and call.migrate delivery enforces the primary membership
// generation fence (including unstamped zero-generation events) and live guestValid check.
func TestHubDirectCallSignalAndMigrateEnforceFenceAndGuestRevocation(t *testing.T) {
	t.Parallel()

	for _, evType := range []string{EventCallSignal, EventCallMigrate} {
		t.Run("room_calls_"+evType, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st := openChatTestStore(t)

			for _, u := range []*store.User{
				{ID: "u_dc_alice", Username: "dc_alice", Role: "user", Status: "active"},
				{ID: "u_dc_bob", Username: "dc_bob", Role: "user", Status: "active"},
			} {
				if err := st.Users().CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			rm := &store.Room{ID: "rm_dc_" + evType, TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "DirectCall", CreatedBy: "u_dc_bob"}
			if err := st.Chat().CreateRoom(ctx, rm, []string{"u_dc_bob", "u_dc_alice"}); err != nil {
				t.Fatal(err)
			}

			hub := NewHub(NewMemoryBus())
			defer hub.Close()
			hub.resyncInterval = time.Hour
			hub.pingInterval = time.Hour
			hub.EnableRoomCalls(nil)
			hub.SetRoomSource(st.Chat().ListUserRoomIDs)
			hub.SetRoomGenSource(st.Chat().ListUserRoomGens)
			hub.SetRoomMemberVerifier(st.Chat().VerifyRoomMembers)
			hub.SetRoomGenLookup(st.Chat().GetRoomMembershipGen)

			var guestRevoked atomic.Bool
			hub.SetGuestCheck(func(guestID string) (bool, error) {
				return guestID == "gst_dc_1" && !guestRevoked.Load(), nil
			})

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				q := r.URL.Query()
				if q.Get("guest") == "1" {
					hub.ServeGuestRoomCallConn(r.Context(), conn, store.DefaultTenantID, q.Get("u"), rm.ID)
					return
				}
				hub.ServeRoomCallConn(r.Context(), conn, store.DefaultTenantID, q.Get("u"), "sess_"+q.Get("u"), rm.ID)
			}))
			defer srv.Close()
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

			// Case 1: Removed member with stale generation -> delivers nothing and evicts with 1008.
			aliceStale := dialTestWS(t, wsURL+"?u=u_dc_alice")
			bob := dialTestWS(t, wsURL+"?u=u_dc_bob")
			guest := dialTestWS(t, wsURL+"?u=gst_dc_1&guest=1")
			for _, c := range []*websocket.Conn{aliceStale, bob, guest} {
				if ev := readEvent(t, c); ev.Type != EventHello {
					t.Fatalf("hello = %+v", ev)
				}
			}

			// Remove alice on primary DB (bumping membership_gen to 2) WITHOUT bus removal event.
			changes, err := st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, rm.ID, "u_dc_alice")
			if err != nil || len(changes) != 1 {
				t.Fatalf("RemoveRoomMemberWithBots = (%+v, %v)", changes, err)
			}
			liveGen := changes[0].MembershipGen

			hub.Dispatch(Event{
				MembershipGen: liveGen,
				Type:          evType,
				RoomID:        rm.ID,
				UserID:        "u_dc_alice",
				SessionHash:   "sess_u_dc_alice",
				Data:          MustMarshalData(map[string]string{"secret": "stale-gen"}),
			})
			rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
			_, frame, err := aliceStale.Read(rctx)
			rcancel()
			if err == nil {
				t.Fatalf("removed member received %s at stale gen: %s", evType, frame)
			}
			if got := websocket.CloseStatus(err); got != websocket.StatusPolicyViolation {
				t.Fatalf("removed member stale-gen close = %v, want 1008", got)
			}

			// Case 2: Removed member with unstamped MembershipGen == 0 -> STILL fails closed & evicts.
			// Connect a second socket for bob while still active, then remove bob on primary DB (bumping gen)
			// and dispatch MembershipGen == 0 to prove zero-gen NEVER bypasses verification.
			aliceZeroConn := dialTestWS(t, wsURL+"?u=u_dc_bob")
			if ev := readEvent(t, aliceZeroConn); ev.Type != EventHello {
				t.Fatalf("hello = %+v", ev)
			}
			if _, err := st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, rm.ID, "u_dc_bob"); err != nil {
				t.Fatal(err)
			}
			hub.Dispatch(Event{
				MembershipGen: 0,
				Type:          evType,
				RoomID:        rm.ID,
				UserID:        "u_dc_bob",
				SessionHash:   "sess_u_dc_bob",
				Data:          MustMarshalData(map[string]string{"secret": "zero-gen"}),
			})
			for name, c := range map[string]*websocket.Conn{"bob": bob, "bob2": aliceZeroConn} {
				zctx, zcancel := context.WithTimeout(ctx, 2*time.Second)
				_, zframe, zerr := c.Read(zctx)
				zcancel()
				if zerr == nil {
					t.Fatalf("%s received %s at MembershipGen==0 after removal: %s", name, evType, zframe)
				}
				if got := websocket.CloseStatus(zerr); got != websocket.StatusPolicyViolation {
					t.Fatalf("%s zero-gen close = %v, want 1008", name, got)
				}
			}

			// Case 3: Revoked guest -> delivers nothing and closes/evicts guest socket with 1008.
			guestRevoked.Store(true)
			hub.Dispatch(Event{
				MembershipGen: liveGen,
				Type:          evType,
				RoomID:        rm.ID,
				UserID:        "gst_dc_1",
				Data:          MustMarshalData(map[string]string{"secret": "after-guest-revoke"}),
			})
			gctx, gcancel := context.WithTimeout(ctx, 2*time.Second)
			_, gframe, gerr := guest.Read(gctx)
			gcancel()
			if gerr == nil {
				t.Fatalf("revoked guest received %s: %s", evType, gframe)
			}
			if got := websocket.CloseStatus(gerr); got != websocket.StatusPolicyViolation {
				t.Fatalf("revoked guest close = %v, want 1008", got)
			}
		})

		t.Run("direct_chat_"+evType, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st := openChatTestStore(t)

			for _, u := range []*store.User{
				{ID: "u_sc_alice", Username: "sc_alice", Role: "user", Status: "active"},
				{ID: "u_sc_bob", Username: "sc_bob", Role: "user", Status: "active"},
			} {
				if err := st.Users().CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}
			rm := &store.Room{ID: "rm_sc_" + evType, TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "DirectChat", CreatedBy: "u_sc_bob"}
			if err := st.Chat().CreateRoom(ctx, rm, []string{"u_sc_bob", "u_sc_alice"}); err != nil {
				t.Fatal(err)
			}
			other := &store.Room{ID: "rm_sc_other_" + evType, TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "Other", CreatedBy: "u_sc_bob"}
			if err := st.Chat().CreateRoom(ctx, other, []string{"u_sc_bob", "u_sc_alice"}); err != nil {
				t.Fatal(err)
			}

			hub := NewHub(NewMemoryBus())
			defer hub.Close()
			hub.resyncInterval = time.Hour
			hub.pingInterval = time.Hour
			hub.SetRoomSource(st.Chat().ListUserRoomIDs)
			hub.SetRoomGenSource(st.Chat().ListUserRoomGens)
			hub.SetRoomMemberVerifier(st.Chat().VerifyRoomMembers)
			hub.SetRoomGenLookup(st.Chat().GetRoomMembershipGen)

			var guestRevoked atomic.Bool
			hub.SetGuestCheck(func(guestID string) (bool, error) {
				return guestID == "gst_sc_1" && !guestRevoked.Load(), nil
			})

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				q := r.URL.Query()
				if q.Get("guest") == "1" {
					hub.ServeGuestConn(r.Context(), conn, store.DefaultTenantID, q.Get("u"), []string{rm.ID})
					return
				}
				hub.ServeConn(r.Context(), conn, store.DefaultTenantID, q.Get("u"), "sess_"+q.Get("u"), []string{rm.ID, other.ID})
			}))
			defer srv.Close()
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

			alice := dialTestWS(t, wsURL+"?u=u_sc_alice")
			guest := dialTestWS(t, wsURL+"?u=gst_sc_1&guest=1")
			for _, c := range []*websocket.Conn{alice, guest} {
				if ev := readEvent(t, c); ev.Type != EventHello {
					t.Fatalf("hello = %+v", ev)
				}
			}

			// Remove alice on primary DB and revoke guest without bus notifications.
			changes, err := st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, rm.ID, "u_sc_alice")
			if err != nil || len(changes) != 1 {
				t.Fatalf("RemoveRoomMemberWithBots = (%+v, %v)", changes, err)
			}
			guestRevoked.Store(true)

			// Case 1: Stale-gen direct call event -> delivers nothing and closes alice's socket with 1008.
			hub.Dispatch(Event{MembershipGen: changes[0].MembershipGen, Type: evType, RoomID: rm.ID, UserID: "u_sc_alice", Data: MustMarshalData(map[string]string{"secret": "stale"})})
			actx, acancel := context.WithTimeout(ctx, 2*time.Second)
			_, aframe, aerr := alice.Read(actx)
			acancel()
			if aerr == nil {
				t.Fatalf("removed member received direct %s at stale gen: %s", evType, aframe)
			}
			if got := websocket.CloseStatus(aerr); got != websocket.StatusPolicyViolation {
				t.Fatalf("removed member direct stale-gen close = %v, want 1008", got)
			}

			// Case 2: Zero-gen direct call event (via SendToUserLocal) -> delivers nothing and closes bob's socket with 1008.
			bob := dialTestWS(t, wsURL+"?u=u_sc_bob")
			if ev := readEvent(t, bob); ev.Type != EventHello {
				t.Fatalf("bob hello = %+v", ev)
			}
			if _, err := st.Chat().RemoveRoomMemberWithBots(ctx, store.DefaultTenantID, rm.ID, "u_sc_bob"); err != nil {
				t.Fatal(err)
			}
			hub.SendToUserLocal("u_sc_bob", Event{MembershipGen: 0, Type: evType, RoomID: rm.ID, UserID: "u_sc_bob", Data: MustMarshalData(map[string]string{"secret": "zero-local"})})
			bctx, bcancel := context.WithTimeout(ctx, 2*time.Second)
			_, bframe, berr := bob.Read(bctx)
			bcancel()
			if berr == nil {
				t.Fatalf("removed member received direct %s at MembershipGen==0: %s", evType, bframe)
			}
			if got := websocket.CloseStatus(berr); got != websocket.StatusPolicyViolation {
				t.Fatalf("removed member direct zero-gen close = %v, want 1008", got)
			}

			// Revoked guest receives nothing and closes with 1008.
			hub.Dispatch(Event{MembershipGen: changes[0].MembershipGen, Type: evType, RoomID: rm.ID, UserID: "gst_sc_1", Data: MustMarshalData(map[string]string{"secret": "guest"})})
			gctx, gcancel := context.WithTimeout(ctx, 2*time.Second)
			_, gframe, gerr := guest.Read(gctx)
			gcancel()
			if gerr == nil {
				t.Fatalf("revoked guest received %s: %s", evType, gframe)
			}
			if got := websocket.CloseStatus(gerr); got != websocket.StatusPolicyViolation {
				t.Fatalf("revoked guest close = %v, want 1008", got)
			}
		})
	}
}

// Verify that when no room verifier is configured on a Hub, dispatching EventRoomMember
// Action:"added" fails closed and NEVER subscribes the user to byRoom.
func TestHubUnverifiedAddedHintFailsClosedWithoutVerifier(t *testing.T) {
	t.Parallel()
	hub := NewHub(NewMemoryBus())
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		uid := r.URL.Query().Get("u")
		rooms := []string{"rm_other"}
		if uid == "alice" {
			rooms = append(rooms, "rm_target")
		}
		hub.ServeConn(r.Context(), conn, "default", uid, "sess_"+uid, rooms)
	}))
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	alice := dialTestWS(t, wsURL+"?u=alice")
	bob := dialTestWS(t, wsURL+"?u=bob")
	for _, c := range []*websocket.Conn{alice, bob} {
		if ev := readEvent(t, c); ev.Type != EventHello {
			t.Fatalf("hello = %+v", ev)
		}
	}

	// Dispatch an unverified 'added' hint for bob on rm_target without any verifier configured.
	hub.Dispatch(Event{
		MembershipGen: 2,
		Type:          EventRoomMember,
		RoomID:        "rm_target",
		Data:          MustMarshalData(RoomMemberDelta{Action: "added", UserID: "bob", Role: "member"}),
	})
	if ev := readEvent(t, alice); ev.Type != EventRoomMember || ev.RoomID != "rm_target" {
		t.Fatalf("alice got %+v, want room.member", ev)
	}

	// Verify bob was NEVER subscribed to byRoom["rm_target"].
	hub.mu.RLock()
	for c := range hub.byRoom["rm_target"] {
		if c.userID == "bob" {
			hub.mu.RUnlock()
			t.Fatal("bob was subscribed to byRoom[rm_target] without a room verifier configured")
		}
	}
	hub.mu.RUnlock()

	// Send a message to rm_target and a sentinel to rm_other; bob must receive ONLY the sentinel.
	hub.Dispatch(Event{MembershipGen: 2, Type: EventMessageNew, RoomID: "rm_target", Seq: 1})
	if ev := readEvent(t, alice); ev.Type != EventMessageNew || ev.RoomID != "rm_target" || ev.Seq != 1 {
		t.Fatalf("alice got %+v, want rm_target seq 1", ev)
	}
	hub.Dispatch(Event{MembershipGen: 1, Type: EventMessageNew, RoomID: "rm_other", Seq: 42})
	if ev := readEvent(t, bob); ev.RoomID != "rm_other" || ev.Seq != 42 {
		t.Fatalf("bob received %+v, want ONLY rm_other sentinel", ev)
	}
}

// Verify both call.signal and call.migrate fail closed for member sockets when no room
// verifier is configured (across both room_calls and direct_chat delivery paths).
func TestHubDirectCallFailsClosedWithoutRoomVerifier(t *testing.T) {
	t.Parallel()

	for _, evType := range []string{EventCallSignal, EventCallMigrate} {
		t.Run("room_calls_"+evType, func(t *testing.T) {
			t.Parallel()
			hub := NewHub(NewMemoryBus())
			defer hub.Close()
			hub.EnableRoomCalls(nil)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				hub.ServeRoomCallConn(r.Context(), conn, "default", "alice", "sess_a", "rm_noverify")
			}))
			defer srv.Close()

			alice := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
			if ev := readEvent(t, alice); ev.Type != EventHello {
				t.Fatalf("hello = %+v", ev)
			}

			hub.Dispatch(Event{MembershipGen: 1, Type: evType, RoomID: "rm_noverify", UserID: "alice", SessionHash: "sess_a", Data: MustMarshalData(map[string]string{"secret": "blocked"})})
			hub.Dispatch(Event{MembershipGen: 0, Type: evType, RoomID: "rm_noverify", UserID: "alice", SessionHash: "sess_a", Data: MustMarshalData(map[string]string{"secret": "blocked0"})})

			// Synchronize via ping/pong after the room call shard has drained: alice must see ONLY pong.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			// Wait briefly for the async shard task to run before writing ping.
			time.Sleep(30 * time.Millisecond)
			if err := alice.Write(ctx, websocket.MessageText, []byte(`{"t":"ping"}`)); err != nil {
				t.Fatalf("ping write: %v", err)
			}
			if ev := readEvent(t, alice); ev.Type != EventPong {
				t.Fatalf("expected pong (no unverified %s), got %+v", evType, ev)
			}
		})

		t.Run("direct_chat_"+evType, func(t *testing.T) {
			t.Parallel()
			hub := NewHub(NewMemoryBus())
			defer hub.Close()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				hub.ServeConn(r.Context(), conn, "default", "alice", "sess_a", []string{"rm_noverify"})
			}))
			defer srv.Close()

			alice := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
			if ev := readEvent(t, alice); ev.Type != EventHello {
				t.Fatalf("hello = %+v", ev)
			}

			hub.Dispatch(Event{MembershipGen: 1, Type: evType, RoomID: "rm_noverify", UserID: "alice", Data: MustMarshalData(map[string]string{"secret": "blocked"})})
			hub.SendToUserLocal("alice", Event{MembershipGen: 1, Type: evType, RoomID: "rm_noverify", UserID: "alice", Data: MustMarshalData(map[string]string{"secret": "blocked-local"})})

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			time.Sleep(30 * time.Millisecond)
			if err := alice.Write(ctx, websocket.MessageText, []byte(`{"t":"ping"}`)); err != nil {
				t.Fatalf("ping write: %v", err)
			}
			if ev := readEvent(t, alice); ev.Type != EventPong {
				t.Fatalf("expected pong (no unverified %s), got %+v", evType, ev)
			}
		})
	}
}

// Verify inbound WebSocket call.* frames require room membership in EVERY mode (both
// roomCalls == false and roomCalls == true) and cannot bypass the burst cap or grow
// hub.callRates unboundedly by rotating frame.RoomID across 50 distinct room IDs.
func TestHubCallFrameRateLimitCannotBypassByRotatingRoomID(t *testing.T) {
	t.Parallel()

	callRatesLen := func(h *Hub) int {
		h.callRateMu.Lock()
		defer h.callRateMu.Unlock()
		return len(h.callRates)
	}

	waitCallRatesZero := func(t *testing.T, h *Hub) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if callRatesLen(h) == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("callRates did not drain to 0 after disconnect, got %d", callRatesLen(h))
	}

	syncPing := func(t *testing.T, c *websocket.Conn) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := c.Write(ctx, websocket.MessageText, []byte(`{"t":"ping"}`)); err != nil {
			t.Fatalf("write ping: %v", err)
		}
		if ev := readEvent(t, c); ev.Type != EventPong {
			t.Fatalf("expected pong, got %+v", ev)
		}
	}

	t.Run("roomCalls_false", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.callFrameBurst = 5
		hub.callFrameRate = 0.5 // slow refill so a tight burst cannot refill during test

		var handled atomic.Int32
		hub.SetCallFrameHandler(func(_ context.Context, _ string, _ bool, _ ClientFrame) {
			handled.Add(1)
		})

		subscribed := make([]string, 50)
		for i := range 50 {
			subscribed[i] = fmt.Sprintf("rm_rot_sub_%d", i)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			hub.ServeConn(r.Context(), conn, "default", "alice", "sess_rot_a", subscribed)
		}))
		defer srv.Close()

		alice := dialTestWS(t, "ws"+strings.TrimPrefix(srv.URL, "http"))
		if ev := readEvent(t, alice); ev.Type != EventHello {
			t.Fatalf("hello = %+v", ev)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		// 1. Rotate across 50 unsubscribed room IDs -> 0 handled, 0 callRates entries.
		for i := range 50 {
			frame := fmt.Sprintf(`{"t":"call.signal","room":"rm_rot_unsub_%d","kind":"ice","to_peer_id":"p2","data":{"i":%d}}`, i, i)
			if err := alice.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Fatalf("write unsubscribed call.signal %d: %v", i, err)
			}
		}
		syncPing(t, alice)
		if got := handled.Load(); got != 0 {
			t.Fatalf("unsubscribed call.signal handled = %d, want 0", got)
		}
		if got := callRatesLen(hub); got != 0 {
			t.Fatalf("callRates len after unsubscribed frames = %d, want 0", got)
		}

		// 2. Rotate across 50 subscribed room IDs -> capped strictly at burst=5, callRates len <= 1.
		for i := range 50 {
			frame := fmt.Sprintf(`{"t":"call.signal","room":"%s","kind":"ice","to_peer_id":"p2","data":{"i":%d}}`, subscribed[i], i)
			if err := alice.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Fatalf("write subscribed call.signal %d: %v", i, err)
			}
		}
		syncPing(t, alice)
		if got := handled.Load(); got != 5 {
			t.Fatalf("rotating subscribed room IDs handled = %d, want exactly 5 (burst cap)", got)
		}
		if got := callRatesLen(hub); got != 1 {
			t.Fatalf("callRates len after 50 distinct subscribed rooms = %d, want 1", got)
		}

		_ = alice.Close(websocket.StatusNormalClosure, "done")
		waitCallRatesZero(t, hub)
	})

	t.Run("roomCalls_true", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.EnableRoomCalls(nil)
		hub.callFrameBurst = 5
		hub.callFrameRate = 0.5

		var handled atomic.Int32
		hub.SetCallFrameHandler(func(_ context.Context, _ string, _ bool, _ ClientFrame) {
			handled.Add(1)
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			switch r.URL.Query().Get("mode") {
			case "global":
				hub.ServeConn(r.Context(), conn, "default", "alice", "sess_rot_rc", []string{"rm_rc_0"})
			default:
				hub.ServeRoomCallConn(r.Context(), conn, "default", "alice", "sess_rot_rc", "rm_rc_0")
			}
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		globalSock := dialTestWS(t, wsURL+"?mode=global")
		callSock := dialTestWS(t, wsURL+"?mode=call")
		for _, c := range []*websocket.Conn{globalSock, callSock} {
			if ev := readEvent(t, c); ev.Type != EventHello {
				t.Fatalf("hello = %+v", ev)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		// 1. Global chat socket sending call.signal on subscribed room must be dropped before rate limiter.
		for i := range 10 {
			frame := fmt.Sprintf(`{"t":"call.signal","room":"rm_rc_0","kind":"ice","to_peer_id":"p2","data":{"i":%d}}`, i)
			if err := globalSock.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Fatalf("write global call.signal %d: %v", i, err)
			}
		}
		syncPing(t, globalSock)
		if got := handled.Load(); got != 0 {
			t.Fatalf("global socket call.signal handled = %d, want 0", got)
		}
		if got := callRatesLen(hub); got != 0 {
			t.Fatalf("callRates len after global socket frames = %d, want 0", got)
		}

		// 2. Call socket rotating across 50 distinct unsubscribed room IDs -> 0 handled, 0 callRates entries.
		for i := range 50 {
			frame := fmt.Sprintf(`{"t":"call.signal","room":"rm_rc_other_%d","kind":"ice","to_peer_id":"p2","data":{"i":%d}}`, i, i)
			if err := callSock.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Fatalf("write unsubscribed room call.signal %d: %v", i, err)
			}
		}
		syncPing(t, callSock)
		if got := handled.Load(); got != 0 {
			t.Fatalf("call socket unsubscribed handled = %d, want 0", got)
		}
		if got := callRatesLen(hub); got != 0 {
			t.Fatalf("callRates len after unsubscribed room frames = %d, want 0", got)
		}

		// 3. Call socket mixing valid rm_rc_0 and 49 other room IDs -> capped at burst=5, callRates len == 1.
		for i := range 50 {
			rid := "rm_rc_0"
			if i%2 == 1 {
				rid = fmt.Sprintf("rm_rc_other_%d", i)
			}
			frame := fmt.Sprintf(`{"t":"call.signal","room":"%s","kind":"ice","to_peer_id":"p2","data":{"i":%d}}`, rid, i)
			if err := callSock.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
				t.Fatalf("write mixed call.signal %d: %v", i, err)
			}
		}
		syncPing(t, callSock)
		if got := handled.Load(); got != 5 {
			t.Fatalf("roomCalls_true mixed handled = %d, want 5", got)
		}
		if got := callRatesLen(hub); got != 1 {
			t.Fatalf("callRates len in roomCalls_true = %d, want 1", got)
		}

		_ = callSock.Close(websocket.StatusNormalClosure, "done")
		_ = globalSock.Close(websocket.StatusNormalClosure, "done")
		waitCallRatesZero(t, hub)
	})
}

// TestHubBroadcastRoomPreservesStrictOrderAcrossFreshnessTransition verifies that a client
// transitioning from stale to fresh on a room's shard worker keeps strict per-room FIFO order
// while earlier shard tasks are still queued (M1, M2, M3, M4), skips redundant DB queries for
// queued tasks once verified, and cleanly returns to the direct fast path once drained (M5).
func TestHubBroadcastRoomPreservesStrictOrderAcrossFreshnessTransition(t *testing.T) {
	t.Parallel()

	t.Run("strict_M1_M2_M3_M4_order_and_M5_direct_fast_path", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		st := openChatTestStore(t)

		for _, u := range []*store.User{
			{ID: "u_ord_alice", Username: "ord_alice", Role: "user", Status: "active"},
			{ID: "u_ord_bob", Username: "ord_bob", Role: "user", Status: "active"},
			{ID: "u_ord_charlie", Username: "ord_charlie", Role: "user", Status: "active"},
		} {
			if err := st.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
		}
		rm := &store.Room{
			ID:        "rm_ord_fifo",
			TenantID:  store.DefaultTenantID,
			Kind:      store.RoomKindChannel,
			Name:      "FIFO Order",
			CreatedBy: "u_ord_bob",
		}
		if err := st.Chat().CreateRoom(ctx, rm, []string{"u_ord_alice", "u_ord_bob"}); err != nil {
			t.Fatal(err)
		}

		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.resyncInterval = time.Hour
		hub.pingInterval = time.Hour
		hub.SetRoomSource(st.Chat().ListUserRoomIDs)
		hub.SetRoomGenSource(st.Chat().ListUserRoomGens)
		hub.SetBatchRoomGenSource(st.Chat().BatchListUserRoomGens)
		hub.SetRoomGenLookup(st.Chat().GetRoomMembershipGen)

		var verifyCount atomic.Int32
		verifyEntered := make(chan struct{}, 1)
		verifyRelease := make(chan struct{})
		hub.SetRoomMemberVerifier(func(vctx context.Context, tenantID, roomID string, userIDs []string) (int64, map[string]bool, error) {
			n := verifyCount.Add(1)
			if n == 1 {
				select {
				case verifyEntered <- struct{}{}:
				default:
				}
				select {
				case <-verifyRelease:
				case <-vctx.Done():
					return 0, nil, vctx.Err()
				}
			}
			return st.Chat().VerifyRoomMembers(vctx, tenantID, roomID, userIDs)
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			hub.ServeConn(r.Context(), conn, store.DefaultTenantID, "u_ord_alice", "sess_ord_alice", []string{rm.ID})
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		alice := dialTestWS(t, wsURL)
		if ev := readEvent(t, alice); ev.Type != EventHello {
			t.Fatalf("hello = %+v, want hello", ev)
		}

		var aliceClient *Client
		hub.mu.RLock()
		for c := range hub.byUser["u_ord_alice"] {
			aliceClient = c
		}
		hub.mu.RUnlock()
		if aliceClient == nil {
			t.Fatal("alice client not registered")
		}
		gen1 := aliceClient.getRoomGen(rm.ID)
		if gen1 < 1 {
			t.Fatalf("initial roomGen = %d, want >= 1", gen1)
		}
		if got := aliceClient.getRoomPending(rm.ID); got != 0 {
			t.Fatalf("initial roomPending = %d, want 0", got)
		}

		// Bump membership generation on the real DB store (SQLite / PostgreSQL).
		addM := &store.RoomMember{
			TenantID: store.DefaultTenantID,
			RoomID:   rm.ID,
			UserID:   "u_ord_charlie",
			Role:     store.RoomRoleMember,
		}
		if err := st.Chat().AddRoomMember(ctx, addM, ""); err != nil {
			t.Fatal(err)
		}
		gen2 := addM.RoomMembershipGen
		if gen2 <= gen1 {
			t.Fatalf("expected gen2 (%d) > gen1 (%d)", gen2, gen1)
		}

		// 1. Dispatch M1 (gen2): alice is stale (gen1 < gen2), so T1 runs on the room shard worker
		// and pauses inside verifyRoomMembership.
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: rm.ID, Seq: 1, MembershipGen: gen2})
		select {
		case <-verifyEntered:
		case <-time.After(2 * time.Second):
			close(verifyRelease)
			t.Fatal("T1 did not enter roomMemberVerifier")
		}

		// 2. While T1 is blocked in verification, queue a shard-worker barrier immediately after T1,
		// followed by M2 (T2) and M3 (T3).
		barrierEntered := make(chan struct{})
		barrierRelease := make(chan struct{})
		if !hub.enqueueAsync("room:"+rm.ID, func(bctx context.Context) {
			close(barrierEntered)
			select {
			case <-barrierRelease:
			case <-bctx.Done():
			}
		}) {
			close(verifyRelease)
			t.Fatal("failed to enqueue shard barrier")
		}
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: rm.ID, Seq: 2, MembershipGen: gen2})
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: rm.ID, Seq: 3, MembershipGen: gen2})
		if got := aliceClient.getRoomPending(rm.ID); got != 3 {
			close(verifyRelease)
			close(barrierRelease)
			t.Fatalf("roomPending with T1..T3 queued = %d, want 3", got)
		}

		// 3. Release T1: it finishes DB verification, delivers M1, advances roomGen to gen2,
		// and releases its pending slot; the shard worker then pauses at the barrier BEFORE T2 & T3.
		close(verifyRelease)
		select {
		case <-barrierEntered:
		case <-time.After(2 * time.Second):
			close(barrierRelease)
			t.Fatal("shard worker did not reach post-T1 barrier")
		}

		if ev := readEvent(t, alice); ev.Type != EventMessageNew || ev.Seq != 1 {
			close(barrierRelease)
			t.Fatalf("frame 1 = %+v, want seq 1", ev)
		}
		if got := aliceClient.getRoomGen(rm.ID); got != gen2 {
			close(barrierRelease)
			t.Fatalf("roomGen after T1 = %d, want %d", got, gen2)
		}
		if got := aliceClient.getRoomPending(rm.ID); got != 2 {
			close(barrierRelease)
			t.Fatalf("roomPending after T1 while T2..T3 wait = %d, want 2", got)
		}

		// 4. While alice is now fresh (roomGen == gen2) AND T2, T3 are still waiting on the shard worker,
		// dispatch M4 (gen2). M4 MUST queue behind T2 and T3 rather than overtaking them synchronously.
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: rm.ID, Seq: 4, MembershipGen: gen2})
		if got := aliceClient.getRoomPending(rm.ID); got != 3 {
			close(barrierRelease)
			t.Fatalf("roomPending after M4 = %d, want 3 (M4 must queue behind T2 and T3)", got)
		}

		// 5. Unpause the shard worker and assert strict M2, M3, M4 delivery order without re-querying DB.
		close(barrierRelease)
		for _, wantSeq := range []int64{2, 3, 4} {
			ev := readEvent(t, alice)
			if ev.Type != EventMessageNew || ev.RoomID != rm.ID || ev.Seq != wantSeq {
				t.Fatalf("received frame %+v, want seq %d in strict order", ev, wantSeq)
			}
		}
		if got := verifyCount.Load(); got != 1 {
			t.Fatalf("roomMemberVerifier calls = %d, want 1 (T2..T4 must reuse verified roomGen)", got)
		}

		// Wait for T4's deferred releaseRoomPending to clear roomPending[rm.ID] to 0.
		deadline := time.Now().Add(2 * time.Second)
		for aliceClient.getRoomPending(rm.ID) != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := aliceClient.getRoomPending(rm.ID); got != 0 {
			t.Fatalf("roomPending after drain = %d, want 0", got)
		}

		// 6. Prove M5 now takes the direct synchronous path (bypassing the shard worker completely)
		// by blocking the room shard worker and verifying M5 still arrives immediately.
		b2Entered := make(chan struct{})
		b2Release := make(chan struct{})
		if !hub.enqueueAsync("room:"+rm.ID, func(bctx context.Context) {
			close(b2Entered)
			select {
			case <-b2Release:
			case <-bctx.Done():
			}
		}) {
			t.Fatal("failed to enqueue post-drain barrier")
		}
		defer close(b2Release)
		select {
		case <-b2Entered:
		case <-time.After(2 * time.Second):
			t.Fatal("shard worker did not enter post-drain barrier")
		}

		hub.Dispatch(Event{Type: EventMessageNew, RoomID: rm.ID, Seq: 5, MembershipGen: gen2})
		if ev := readEvent(t, alice); ev.Type != EventMessageNew || ev.RoomID != rm.ID || ev.Seq != 5 {
			t.Fatalf("M5 frame = %+v, want seq 5 delivered directly while shard worker is blocked", ev)
		}
		if got := aliceClient.getRoomPending(rm.ID); got != 0 {
			t.Fatalf("roomPending after direct M5 = %d, want 0", got)
		}
		if got := verifyCount.Load(); got != 1 {
			t.Fatalf("roomMemberVerifier calls after M5 = %d, want 1", got)
		}
	})

	t.Run("enqueueAsync_overflow_rolls_back_roomPending", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.resyncInterval = time.Hour
		hub.pingInterval = time.Hour
		hub.asyncMaxPerKey = 2

		verifyEntered := make(chan struct{}, 1)
		verifyRelease := make(chan struct{})
		hub.SetRoomGenSource(func(context.Context, string, string) (map[string]int64, error) {
			return map[string]int64{"rm_ovf_pend": 1}, nil
		})
		hub.SetRoomMemberVerifier(func(vctx context.Context, _, _ string, userIDs []string) (int64, map[string]bool, error) {
			select {
			case verifyEntered <- struct{}{}:
			default:
			}
			select {
			case <-verifyRelease:
			case <-vctx.Done():
				return 0, nil, vctx.Err()
			}
			active := make(map[string]bool, len(userIDs))
			for _, u := range userIDs {
				active[u] = true
			}
			return 2, active, nil
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			hub.ServeConn(r.Context(), conn, "default", "u_ovf_p", "sess_ovf_p", []string{"rm_ovf_pend"})
		}))
		defer srv.Close()
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

		conn := dialTestWS(t, wsURL)
		if ev := readEvent(t, conn); ev.Type != EventHello {
			t.Fatalf("hello = %+v, want hello", ev)
		}
		var client *Client
		hub.mu.RLock()
		for c := range hub.byUser["u_ovf_p"] {
			client = c
		}
		hub.mu.RUnlock()
		if client == nil {
			t.Fatal("client not registered")
		}

		// Fill the per-key cap (2): T1 blocks in verifier, T2 sits in queue.
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_ovf_pend", Seq: 1, MembershipGen: 2})
		select {
		case <-verifyEntered:
		case <-time.After(2 * time.Second):
			close(verifyRelease)
			t.Fatal("T1 did not enter verifier")
		}
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_ovf_pend", Seq: 2, MembershipGen: 2})
		if got := client.getRoomPending("rm_ovf_pend"); got != 2 {
			close(verifyRelease)
			t.Fatalf("roomPending before overflow = %d, want 2", got)
		}

		// T3 hits asyncMaxPerKey=2 -> enqueueAsync fails -> must roll back roomPending to 2 and close 1013.
		hub.Dispatch(Event{Type: EventMessageNew, RoomID: "rm_ovf_pend", Seq: 3, MembershipGen: 2})
		if got := client.getRoomPending("rm_ovf_pend"); got != 2 {
			close(verifyRelease)
			t.Fatalf("roomPending immediately after failed enqueueAsync = %d, want 2 (rolled back)", got)
		}

		close(verifyRelease)
		// Socket must close with 1013 Try Again Later and pending count must drain cleanly to 0.
		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for {
			_, _, err := conn.Read(readCtx)
			if err != nil {
				if code := websocket.CloseStatus(err); code != websocket.StatusTryAgainLater {
					t.Fatalf("close status = %v (err=%v), want 1013 Try Again Later", code, err)
				}
				break
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for client.getRoomPending("rm_ovf_pend") != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := client.getRoomPending("rm_ovf_pend"); got != 0 {
			t.Fatalf("roomPending after overflow drain = %d, want 0", got)
		}
	})
}

// TestHubResync300SmallTenantsNoHealthyWatchdogClose proves that a pod serving 300 small
// tenants reconciles every healthy socket well inside maxResyncAge with zero 1013 closes:
// both with cross-tenant merged batching (1 query per tick for 300 tenants) and with the
// per-tenant batch fallback (no artificial 64-job drop cap).
func TestHubResync300SmallTenantsNoHealthyWatchdogClose(t *testing.T) {
	t.Parallel()

	const numTenants = 300

	runCase := func(t *testing.T, merged bool) {
		hub := NewHub(NewMemoryBus())
		defer hub.Close()

		hub.pingInterval = time.Hour
		hub.resyncInterval = 80 * time.Millisecond
		hub.resyncSweepTimeout = 200 * time.Millisecond
		hub.maxResyncAge = 260 * time.Millisecond

		var multiCalls atomic.Int64
		var perTenantCalls atomic.Int64

		hub.SetRoomGenSource(func(_ context.Context, tenantID, _ string) (map[string]int64, error) {
			return map[string]int64{"rm_" + tenantID: 1}, nil
		})
		if merged {
			hub.SetMultiTenantBatchRoomGenSource(func(_ context.Context, users []store.TenantUser) (map[store.TenantUser]map[string]int64, error) {
				multiCalls.Add(1)
				out := make(map[store.TenantUser]map[string]int64, len(users))
				for _, u := range users {
					out[u] = map[string]int64{"rm_" + u.TenantID: 1}
				}
				return out, nil
			})
		} else {
			hub.SetBatchRoomGenSource(func(_ context.Context, tenantID string, userIDs []string) (map[string]map[string]int64, error) {
				perTenantCalls.Add(1)
				out := make(map[string]map[string]int64, len(userIDs))
				for _, uid := range userIDs {
					out[uid] = map[string]int64{"rm_" + tenantID: 1}
				}
				return out, nil
			})
		}

		// Register 300 healthy clients across 300 distinct tenants directly on the Hub
		// (avoids opening 300 local TCP sockets while exercising the exact resyncAll +
		// resyncAgeWatchdog + client kick path).
		clients := make([]*Client, numTenants)
		initialSync := make([]int64, numTenants)
		for i := range numTenants {
			tid := fmt.Sprintf("org_300_%03d", i)
			uid := fmt.Sprintf("u_300_%03d", i)
			rid := "rm_" + tid
			c := &Client{
				hub:      hub,
				tenantID: tid,
				userID:   uid,
				send:     make(chan []byte, clientSendBuffer),
				stop:     make(chan struct{}),
				rooms:    map[string]struct{}{rid: {}},
				roomGen:  map[string]int64{rid: 1},
			}
			nowNano := time.Now().UnixNano()
			c.lastRoomSyncAt.Store(nowNano)
			initialSync[i] = nowNano
			hub.register(c, []string{rid})
			clients[i] = c
		}
		hub.ensureSweep()

		// Run well past 2x maxResyncAge (260ms -> 600ms, ~7 ticks of 80ms).
		time.Sleep(600 * time.Millisecond)

		closedCount := 0
		unreconciledCount := 0
		for i, c := range clients {
			select {
			case <-c.stop:
				closedCount++
			default:
			}
			if c.lastRoomSyncAt.Load() <= initialSync[i] {
				unreconciledCount++
			}
		}
		if closedCount != 0 {
			t.Fatalf("merged=%v: %d/%d healthy sockets were closed by resyncAgeWatchdog, want 0", merged, closedCount, numTenants)
		}
		if unreconciledCount != 0 {
			t.Fatalf("merged=%v: %d/%d healthy sockets were never refreshed by resyncAll, want 0", merged, unreconciledCount, numTenants)
		}
		if merged {
			// 300 users across 300 tenants fit in 1 merged query per tick (< 500 batch size),
			// so ~7 ticks produce ~7 calls, NOT 7*300 = 2100 calls.
			calls := multiCalls.Load()
			if calls < 3 || calls > 30 {
				t.Fatalf("merged batch calls = %d over 600ms, want ~5-10 (1 merged query per tick)", calls)
			}
		} else {
			calls := perTenantCalls.Load()
			if calls < numTenants*3 {
				t.Fatalf("per-tenant fallback calls = %d over 600ms, want >= %d (all 300 tenants per tick)", calls, numTenants*3)
			}
		}

		for _, c := range clients {
			hub.unregister(c)
		}
	}

	t.Run("merged_multi_tenant_batch_source", func(t *testing.T) { runCase(t, true) })
	t.Run("per_tenant_batch_fallback_300_tenants", func(t *testing.T) { runCase(t, false) })
}

type recordingBus struct {
	mu     sync.Mutex
	events []Event
}

func (b *recordingBus) PublishRoom(_ context.Context, _ string, ev Event) error {
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
	return nil
}

func (b *recordingBus) PublishUser(_ context.Context, _ string, ev Event) error {
	b.mu.Lock()
	b.events = append(b.events, ev)
	b.mu.Unlock()
	return nil
}

func (b *recordingBus) Run(ctx context.Context, _ func(Event)) error {
	<-ctx.Done()
	return ctx.Err()
}

func (b *recordingBus) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.events)
}

// TestSendToUserLocalReturnsFalseAndTriggersFallbackWhenDropped proves that SendToUserLocal
// returns true for call.signal / call.migrate ONLY when a frame is actually enqueued for a
// verified, subscribed local socket. Whenever local delivery is dropped (unsubscribed room,
// roomCalls mismatch/empty SessionHash, missing room verifier, or failed verification),
// SendToUserLocal returns false so CallManager.deliverToUser falls back to PublishUser.
func TestSendToUserLocalReturnsFalseAndTriggersFallbackWhenDropped(t *testing.T) {
	t.Parallel()

	makeClient := func(hub *Hub, uid, roomID, callRoomID, sessionHash string, gen int64) *Client {
		c := &Client{
			hub:         hub,
			tenantID:    store.DefaultTenantID,
			userID:      uid,
			sessionHash: sessionHash,
			callRoomID:  callRoomID,
			send:        make(chan []byte, 4),
			stop:        make(chan struct{}),
			rooms:       map[string]struct{}{},
			roomGen:     map[string]int64{},
		}
		var initial []string
		if roomID != "" {
			c.rooms[roomID] = struct{}{}
			c.roomGen[roomID] = gen
			initial = []string{roomID}
		}
		hub.register(c, initial)
		return c
	}

	t.Run("not_subscribed_to_room_falls_back_to_bus", func(t *testing.T) {
		bus := &recordingBus{}
		hub := NewHub(bus)
		defer hub.Close()
		hub.SetRoomMemberVerifier(func(_ context.Context, _, _ string, ids []string) (int64, map[string]bool, error) {
			out := map[string]bool{}
			for _, id := range ids {
				out[id] = true
			}
			return 2, out, nil
		})
		c := makeClient(hub, "u_other_room", "rm_other", "", "sess_1", 2)
		defer hub.unregister(c)

		cm := &CallManager{hub: hub}
		ev := Event{Type: EventCallSignal, RoomID: "rm_target", UserID: "u_other_room", MembershipGen: 2, Data: MustMarshalData(map[string]string{"k": "v"})}
		if hub.SendToUserLocal("u_other_room", ev) {
			t.Fatal("SendToUserLocal returned true for unsubscribed room")
		}
		cm.deliverToUser(context.Background(), "u_other_room", ev)
		if bus.count() != 1 {
			t.Fatalf("deliverToUser bus fallback count = %d, want 1", bus.count())
		}
		if len(c.send) != 0 {
			t.Fatalf("unsubscribed socket received %d frames, want 0", len(c.send))
		}
	})

	t.Run("room_calls_chat_socket_or_empty_session_falls_back_to_bus", func(t *testing.T) {
		bus := &recordingBus{}
		hub := NewHub(bus)
		defer hub.Close()
		hub.EnableRoomCalls(nil)
		hub.SetRoomMemberVerifier(func(_ context.Context, _, _ string, ids []string) (int64, map[string]bool, error) {
			out := map[string]bool{}
			for _, id := range ids {
				out[id] = true
			}
			return 2, out, nil
		})
		// User has an ordinary chat socket on this pod (callRoomID == ""), while their call socket is on another pod.
		chatSock := makeClient(hub, "u_rc", "rm_rc", "", "sess_rc", 2)
		defer hub.unregister(chatSock)

		cm := &CallManager{hub: hub}
		ev := Event{Type: EventCallMigrate, RoomID: "rm_rc", UserID: "u_rc", SessionHash: "sess_rc", MembershipGen: 2, Data: MustMarshalData(map[string]string{"m": "1"})}
		if hub.SendToUserLocal("u_rc", ev) {
			t.Fatal("SendToUserLocal returned true when roomCalls had only a chat socket")
		}
		cm.deliverToUser(context.Background(), "u_rc", ev)
		if bus.count() != 1 {
			t.Fatalf("deliverToUser bus fallback count = %d, want 1", bus.count())
		}

		// Even with a call socket on this pod, empty SessionHash on a member event must drop and trigger fallback.
		callSock := makeClient(hub, "u_rc", "rm_rc", "rm_rc", "sess_rc", 2)
		defer hub.unregister(callSock)
		evNoSess := Event{Type: EventCallSignal, RoomID: "rm_rc", UserID: "u_rc", SessionHash: "", MembershipGen: 2, Data: MustMarshalData(map[string]string{"m": "2"})}
		if hub.SendToUserLocal("u_rc", evNoSess) {
			t.Fatal("SendToUserLocal returned true with empty SessionHash under roomCalls")
		}
		cm.deliverToUser(context.Background(), "u_rc", evNoSess)
		if bus.count() != 2 {
			t.Fatalf("deliverToUser bus fallback count after empty SessionHash = %d, want 2", bus.count())
		}
	})

	t.Run("no_verifier_fails_closed_and_triggers_fallback", func(t *testing.T) {
		bus := &recordingBus{}
		hub := NewHub(bus)
		defer hub.Close()
		c := makeClient(hub, "u_nv", "rm_nv", "", "sess_nv", 1)
		defer hub.unregister(c)

		cm := &CallManager{hub: hub}
		ev := Event{Type: EventCallSignal, RoomID: "rm_nv", UserID: "u_nv", MembershipGen: 1, Data: MustMarshalData(map[string]string{"k": "v"})}
		if hub.SendToUserLocal("u_nv", ev) {
			t.Fatal("SendToUserLocal returned true with no room verifier configured")
		}
		cm.deliverToUser(context.Background(), "u_nv", ev)
		if bus.count() != 1 {
			t.Fatalf("deliverToUser bus fallback count = %d, want 1", bus.count())
		}
		if len(c.send) != 0 {
			t.Fatalf("unverified socket received %d frames, want 0", len(c.send))
		}
	})

	t.Run("failed_verify_returns_false_and_verified_delivery_returns_true", func(t *testing.T) {
		bus := &recordingBus{}
		hub := NewHub(bus)
		defer hub.Close()
		allow := false
		hub.SetRoomMemberVerifier(func(_ context.Context, _, _ string, ids []string) (int64, map[string]bool, error) {
			out := map[string]bool{}
			for _, id := range ids {
				out[id] = allow
			}
			return 3, out, nil
		})
		removed := makeClient(hub, "u_fv", "rm_fv", "", "sess_fv", 1)
		defer hub.unregister(removed)

		cm := &CallManager{hub: hub}
		ev := Event{Type: EventCallSignal, RoomID: "rm_fv", UserID: "u_fv", MembershipGen: 3, Data: MustMarshalData(map[string]string{"k": "v"})}
		cm.deliverToUser(context.Background(), "u_fv", ev)
		deadline := time.Now().Add(2 * time.Second)
		for bus.count() < 1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if bus.count() != 1 {
			t.Fatalf("failed verify fallback bus count = %d, want 1", bus.count())
		}
		if len(removed.send) != 0 {
			t.Fatalf("removed socket received %d frames, want 0", len(removed.send))
		}

		// Verified, subscribed local socket with matching roomGen delivers inline with zero DB calls
		// and skips bus publish.
		allow = true
		live := makeClient(hub, "u_ok", "rm_fv", "", "sess_ok", 3)
		defer hub.unregister(live)
		evOK := Event{Type: EventCallSignal, RoomID: "rm_fv", UserID: "u_ok", MembershipGen: 3, Data: MustMarshalData(map[string]string{"k": "ok"})}
		cm.deliverToUser(context.Background(), "u_ok", evOK)
		if bus.count() != 1 {
			t.Fatalf("verified local delivery should not publish to bus: count = %d, want 1", bus.count())
		}
		if len(live.send) != 1 {
			t.Fatalf("verified local socket received %d frames, want 1", len(live.send))
		}
	})

	t.Run("unstamped_signal_does_not_block_caller_and_stamped_skips_db", func(t *testing.T) {
		bus := &recordingBus{}
		hub := NewHub(bus)
		defer hub.Close()
		var dbCalls atomic.Int32
		releaseVerify := make(chan struct{})
		hub.SetRoomMemberVerifier(func(ctx context.Context, _, _ string, ids []string) (int64, map[string]bool, error) {
			dbCalls.Add(1)
			select {
			case <-releaseVerify:
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
			out := map[string]bool{}
			for _, id := range ids {
				out[id] = true
			}
			return 2, out, nil
		})
		c := makeClient(hub, "u_nb", "rm_nb", "", "sess_nb", 2)
		defer hub.unregister(c)

		// 1) Stamped ICE trickle matching client's verified gen=2 hits zero DB calls and delivers immediately.
		for range 3 {
			evStamped := Event{Type: EventCallSignal, RoomID: "rm_nb", UserID: "u_nb", MembershipGen: 2, Data: MustMarshalData(map[string]string{"ice": "1"})}
			if !hub.SendToUserLocal("u_nb", evStamped) {
				t.Fatal("stamped verified signal returned false")
			}
		}
		if got := dbCalls.Load(); got != 0 {
			t.Fatalf("stamped verified signals made %d DB calls, want 0", got)
		}
		if len(c.send) != 3 {
			t.Fatalf("stamped signals delivered %d frames, want 3", len(c.send))
		}

		// 2) Unstamped signal (MembershipGen == 0) routes asynchronously through the shard worker
		// and MUST return immediately without blocking on the paused verifier.
		start := time.Now()
		evUnstamped := Event{Type: EventCallSignal, RoomID: "rm_nb", UserID: "u_nb", MembershipGen: 0, Data: MustMarshalData(map[string]string{"ice": "unstamped"})}
		if !hub.SendToUserLocal("u_nb", evUnstamped) {
			close(releaseVerify)
			t.Fatal("unstamped signal on eligible socket returned false")
		}
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			close(releaseVerify)
			t.Fatalf("unstamped SendToUserLocal blocked caller for %v", elapsed)
		}
		close(releaseVerify)
		deadline := time.Now().Add(2 * time.Second)
		for len(c.send) < 4 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if len(c.send) != 4 {
			t.Fatalf("unstamped async signal delivered %d total frames, want 4", len(c.send))
		}
	})
}
