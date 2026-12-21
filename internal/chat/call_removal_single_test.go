package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Call key rotation v2 (docs/superpowers/specs/2026-12-19-call-key-rotation-v2-design.md),
// owner decision Q4 and §5.1 tests 9 and 11: in single mode a removal retires the SFU room,
// a voluntary leave does not, and the relay never forwards to or from a removed peer.

// orderLog records LiveKit requests and bus events on one sequence.
type orderLog struct {
	mu  sync.Mutex
	seq []string
}

func (l *orderLog) add(s string) {
	l.mu.Lock()
	l.seq = append(l.seq, s)
	l.mu.Unlock()
}

func (l *orderLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.seq...)
}

type orderBus struct {
	captureBus
	log *orderLog
}

func (b *orderBus) PublishRoom(ctx context.Context, roomID string, ev Event) error {
	if ev.Type == EventCallState {
		var p CallStatePayload
		_ = json.Unmarshal(ev.Data, &p)
		b.log.add(fmt.Sprintf("state:%d", len(p.Peers)))
	}
	return b.captureBus.PublishRoom(ctx, roomID, ev)
}

type sfuCall struct {
	m     *CallManager
	st    store.Store
	lk    *fakeLiveKit
	bus   *orderBus
	log   *orderLog
	room  string
	joins map[string]*JoinCallResponse
}

// newSFUCall seats users on one single-mode SFU call (ProtectIP forces the relay) against a
// fake LiveKit with auto_create off, as the operator guide requires.
func newSFUCall(t *testing.T, users ...string) *sfuCall {
	t.Helper()
	ctx := context.Background()
	const org = "org-a"
	st := openChatTestStore(t)
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "standup", CreatedBy: users[0]}
	if err := st.Chat().CreateRoom(ctx, room, users); err != nil {
		t.Fatal(err)
	}
	log := &orderLog{}
	lk := newFakeLiveKit(t)
	lk.onRequest = func(method, room, identity string) { log.add(method + ":" + room + ":" + identity) }
	bus := &orderBus{log: log}
	c := &sfuCall{m: NewCallManager(st.Chat(), NewHub(bus), lk.client, nil), st: st, lk: lk, bus: bus, log: log, room: room.ID, joins: map[string]*JoinCallResponse{}}
	t.Cleanup(func() { stopRetirements(c.m) })
	for _, u := range users {
		resp, err := c.m.Join(ctx, JoinCallRequest{TenantID: org, RoomID: room.ID, UserID: u, DisplayName: u, Audio: true, ProtectIP: true})
		if err != nil {
			t.Fatal(err)
		}
		if resp.Mode != store.CallModeSFULiveKit || resp.LiveKitToken == "" {
			t.Fatalf("join %s: mode %q, want an SFU seat with a token", u, resp.Mode)
		}
		c.joins[u] = resp
	}
	return c
}

func (c *sfuCall) session(t *testing.T) store.CallSession {
	t.Helper()
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	call := c.m.calls[c.room]
	if call == nil {
		t.Fatal("the call ended")
	}
	return call.session
}

func (c *sfuCall) migrations() map[string]CallMigratePayload {
	out := map[string]CallMigratePayload{}
	for _, ev := range c.bus.snapshot() {
		if ev.Type == EventCallMigrate {
			var p CallMigratePayload
			_ = json.Unmarshal(ev.Data, &p)
			out[ev.UserID] = p
		}
	}
	return out
}

func TestSingleRemovalRetiresSFURoom(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2", "u3")
	before := c.session(t)
	oldRoom := before.LiveKitRoom
	if !c.lk.live(oldRoom) {
		t.Fatalf("room %q not live before the removal", oldRoom)
	}
	kept := c.joins["u3"].LiveKitToken
	// What LiveKit's refresh hands a connected participant: the same grant, a fresh expiry.
	refreshed := c.lk.client.JoinToken(oldRoom, c.joins["u3"].PeerID, "u3", "", rtc.DefaultTokenTTL)

	if err := c.m.Remove(ctx, c.room, "u3"); err != nil {
		t.Fatal(err)
	}

	after := c.session(t)
	if after.Epoch != before.Epoch+1 || after.LiveKitRoom == oldRoom || after.LiveKitRoom == "" {
		t.Fatalf("epoch %d room %q after removal, want epoch %d and a new room", after.Epoch, after.LiveKitRoom, before.Epoch+1)
	}
	if c.lk.live(oldRoom) || !c.lk.live(after.LiveKitRoom) {
		t.Fatalf("old room live=%v, new room live=%v", c.lk.live(oldRoom), c.lk.live(after.LiveKitRoom))
	}
	if c.lk.connect(t, kept) || c.lk.connect(t, refreshed) {
		t.Fatal("a token the removed participant kept still reaches a live room")
	}
	migs := c.migrations()
	if _, ok := migs["u3"]; ok {
		t.Fatal("the removed participant got a migration to the new room")
	}
	for _, u := range []string{"host", "u2"} {
		mig, ok := migs[u]
		if !ok || mig.Reason != "member_removed" || mig.Epoch != after.Epoch || !c.lk.connect(t, mig.LiveKitToken) {
			t.Fatalf("survivor %s migration = %+v (present %v)", u, mig, ok)
		}
	}
	if pending, err := c.st.Chat().PendingCallEvictions(ctx, "", "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("pending evictions after a completed retirement: %+v, %v", pending, err)
	}
}

func TestSingleRemoveUserRetiresEveryCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := newSFUCall(t, "host", "u2")
	oldRoom := c.session(t).LiveKitRoom
	if err := c.m.RemoveUser(ctx, "u2"); err != nil {
		t.Fatal(err)
	}
	if c.lk.live(oldRoom) || c.lk.connect(t, c.joins["u2"].LiveKitToken) {
		t.Fatal("a revoked user's call kept its SFU room")
	}
}

func TestSingleVoluntaryLeaveKeepsSFURoom(t *testing.T) {
	t.Parallel()
	for name, leave := range map[string]func(c *sfuCall) error{
		"leave":      func(c *sfuCall) error { c.m.Leave(context.Background(), c.room, "u3"); return nil },
		"leave_call": func(c *sfuCall) error { return c.m.LeaveCall(context.Background(), c.room, "u3") },
		"disconnect": func(c *sfuCall) error { c.m.HandleDisconnect("u3", 0); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newSFUCall(t, "host", "u2", "u3")
			before := c.session(t)
			if err := leave(c); err != nil {
				t.Fatal(err)
			}
			after := c.session(t)
			if after.Epoch != before.Epoch || after.LiveKitRoom != before.LiveKitRoom || !c.lk.live(before.LiveKitRoom) {
				t.Fatalf("a voluntary leave moved the call: %+v -> %+v", before, after)
			}
			if migs := c.migrations(); len(migs) != 0 {
				t.Fatalf("a voluntary leave migrated survivors: %+v", migs)
			}
		})
	}
}

// §1.9: the departure's call.state goes out after the peer is out of the relay's map and after
// LiveKit's RemoveParticipant, in that order (the removal-to-notification delay Δ_n).
func TestSingleDepartureStateFollowsRemoveParticipant(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(c *sfuCall) error{
		"leave":  func(c *sfuCall) error { return c.m.LeaveCall(context.Background(), c.room, "u3") },
		"remove": func(c *sfuCall) error { return c.m.Remove(context.Background(), c.room, "u3") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newSFUCall(t, "host", "u2", "u3")
			oldRoom := c.session(t).LiveKitRoom
			peer := c.joins["u3"].PeerID
			mark := len(c.log.snapshot())
			if err := remove(c); err != nil {
				t.Fatal(err)
			}
			seq := c.log.snapshot()[mark:]
			evict, state := -1, -1
			for i, s := range seq {
				if s == "RemoveParticipant:"+oldRoom+":"+peer && evict < 0 {
					evict = i
				}
				if s == "state:2" && state < 0 {
					state = i
				}
			}
			if evict < 0 || state < 0 || evict > state {
				t.Fatalf("order %v: want RemoveParticipant before the two-peer call.state", seq)
			}
		})
	}
}

// §1.9 and §5.1 test 11: from the removal on, the relay forwards no signal of any kind to or
// from the removed peer; a user who joins again after removal gets a fresh peer ID, and a user
// still present keeps theirs.
func TestSingleRemovedPeerRelaysNothing(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(c *sfuCall) error{
		"leave":  func(c *sfuCall) error { return c.m.LeaveCall(context.Background(), c.room, "u3") },
		"remove": func(c *sfuCall) error { return c.m.Remove(context.Background(), c.room, "u3") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			c := newSFUCall(t, "host", "u2", "u3")
			gone := c.joins["u3"].PeerID
			if err := remove(c); err != nil {
				t.Fatal(err)
			}
			mark := len(c.bus.snapshot())
			for _, kind := range []string{"offer", "answer", "ice", "e2ee_key"} {
				// To the removed peer, and from it (its user is no longer in the call).
				c.m.HandleClientFrame(ctx, "host", false, ClientFrame{Type: ClientFrameCallSignal, RoomID: c.room, ToPeerID: gone, Kind: kind, Data: json.RawMessage(`{"v":1,"t":"device","device_id":"DEVICE_HOST1"}`)})
				c.m.HandleClientFrame(ctx, "u3", false, ClientFrame{Type: ClientFrameCallSignal, RoomID: c.room, ToPeerID: c.joins["u2"].PeerID, Kind: kind, Data: json.RawMessage(`{"v":1,"t":"ack","generation":17,"device_id":"DEVICE_U3_01"}`)})
			}
			for _, ev := range c.bus.snapshot()[mark:] {
				if ev.Type == EventCallSignal {
					t.Fatalf("relayed after the removal: %+v", ev)
				}
			}

			// A member still present keeps its peer ID on a join; the removed user gets a new one.
			again, err := c.m.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: "u2", DisplayName: "u2", Audio: true, ProtectIP: true})
			if err != nil || again.PeerID != c.joins["u2"].PeerID {
				t.Fatalf("present user rejoined as %q (%v), want %q", again.PeerID, err, c.joins["u2"].PeerID)
			}
			back, err := c.m.Join(ctx, JoinCallRequest{TenantID: "org-a", RoomID: c.room, UserID: "u3", DisplayName: "u3", Audio: true, ProtectIP: true})
			if err != nil || back.PeerID == gone || back.PeerID == "" {
				t.Fatalf("removed user rejoined as %q (%v), want a fresh peer ID", back.PeerID, err)
			}
			// A stale signal naming the old peer ID still reaches no one.
			mark = len(c.bus.snapshot())
			c.m.HandleClientFrame(ctx, "host", false, ClientFrame{Type: ClientFrameCallSignal, RoomID: c.room, ToPeerID: gone, Kind: "e2ee_key", Data: json.RawMessage(`{"v":1}`)})
			for _, ev := range c.bus.snapshot()[mark:] {
				if ev.Type == EventCallSignal {
					t.Fatalf("a signal to the removed peer ID reached its user's new seat: %+v", ev)
				}
			}
		})
	}
}

// A removal from a P2P call has no SFU room to retire and touches no LiveKit room.
func TestSingleRemovalFromP2PCallRetiresNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openChatTestStore(t)
	room := &store.Room{Kind: store.RoomKindChannel, Name: "p2p", CreatedBy: "u1"}
	if err := st.Chat().CreateRoom(ctx, room, []string{"u1", "u2", "u3"}); err != nil {
		t.Fatal(err)
	}
	lk := newFakeLiveKit(t)
	var requests []string
	var mu sync.Mutex
	lk.onRequest = func(method, room, _ string) { mu.Lock(); requests = append(requests, method+":"+room); mu.Unlock() }
	m := NewCallManager(st.Chat(), NewHub(&captureBus{}), lk.client, nil)
	var peer3 string
	for _, u := range []string{"u1", "u2", "u3"} {
		resp, err := m.Join(ctx, JoinCallRequest{RoomID: room.ID, UserID: u, Audio: true})
		if err != nil || resp.Mode != store.CallModeP2PMesh {
			t.Fatalf("join %s: %+v %v", u, resp, err)
		}
		peer3 = resp.PeerID
	}
	if !m.peerRegistered(room.ID, peer3) {
		t.Fatal("u3 is not seated")
	}
	if err := m.Remove(ctx, room.ID, "u3"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 0 {
		t.Fatalf("a P2P removal reached LiveKit: %v", requests)
	}
	if m.peerRegistered(room.ID, peer3) {
		t.Fatal("the removed user is still in the call")
	}
}

// stopRetirements cancels a test's pending retirement retries.
func stopRetirements(m *CallManager) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for lk, p := range m.retiring {
		p.timer.Stop()
		delete(m.retiring, lk)
	}
	for uid, t := range m.revoking {
		t.Stop()
		delete(m.revoking, uid)
	}
}
