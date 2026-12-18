package chat

import (
	"context"
	"errors"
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

func TestHubResyncIntervalBoundedConcurrentAndFailClosed(t *testing.T) {
	t.Parallel()

	if defaultResyncInterval > 30*time.Second {
		t.Fatalf("defaultResyncInterval = %s, want <= 30s", defaultResyncInterval)
	}

	t.Run("concurrent_batched_resync_and_fail_closed_on_error", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.resyncInterval = time.Hour // trigger resyncAll manually for determinism

		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		bothEntered := make(chan struct{})
		var failLookup atomic.Bool

		hub.SetBatchRoomGenSource(func(_ context.Context, tenantID string, userIDs []string) (map[string]map[string]int64, error) {
			if failLookup.Load() {
				return nil, errors.New("db timeout")
			}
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

		// On store lookup failure, resyncAll fails closed by disconnecting uncertain sockets with 1013.
		failLookup.Store(true)
		hub.resyncAll(context.Background())
		for i, c := range []*websocket.Conn{c1, c2} {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, data, err := c.Read(ctx)
			cancel()
			if err == nil {
				t.Fatalf("client %d expected fail-closed disconnect, got frame: %s", i, data)
			}
			if got := websocket.CloseStatus(err); got != websocket.StatusTryAgainLater {
				t.Fatalf("client %d close status = %v, want StatusTryAgainLater (1013)", i, got)
			}
		}
	})
}

func TestHubAsyncQueueOverflowDisconnectsAndRecovers(t *testing.T) {
	t.Parallel()

	t.Run("call_control_queue_overflow_disconnects_and_recovers", func(t *testing.T) {
		t.Parallel()
		hub := NewHub(NewMemoryBus())
		defer hub.Close()
		hub.EnableRoomCalls(nil)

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
