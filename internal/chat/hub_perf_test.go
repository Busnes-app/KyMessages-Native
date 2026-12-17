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
