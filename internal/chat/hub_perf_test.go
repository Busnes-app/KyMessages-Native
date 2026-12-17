package chat

import (
	"context"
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
