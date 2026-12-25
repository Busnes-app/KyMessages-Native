package chat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const routedOrg = "00000000-0000-4000-8000-000000000081"

func seedRoutedCall(t *testing.T) (store.Store, string, []JoinCallRequest) {
	t.Helper()
	st := openChatTestStore(t)
	room, requests := seedRoutedRoom(t, st)
	return st, room, requests
}

func seedRoutedRoom(t *testing.T, st store.Store) (string, []JoinCallRequest) {
	t.Helper()
	return seedOrgRoom(t, st, routedOrg, "routed-alice", "routed-bob")
}

// seedOrgRoom adds an active org with a chat room of the two people.
func seedOrgRoom(t *testing.T, st store.Store, org string, people ...string) (string, []JoinCallRequest) {
	t.Helper()
	ctx := context.Background()
	if err := st.Settings().SetSetting(ctx, "tenancy.mode", "multi"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().ApplyTenantDirectory(ctx, store.TenantDirectoryEntry{TenantID: org, Status: store.TenantStatusActive, Enabled: true, Valid: true, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	var requests []JoinCallRequest
	for _, id := range people {
		u := &store.User{ID: id, Username: id, SSOProvider: "kyidentity", SSOSubject: id, OrgID: org, Role: "user", Status: "active"}
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
		hash := "session-" + id
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: id, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}, u.PasswordHash); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, JoinCallRequest{TenantID: org, UserID: id, SessionHash: hash, DisplayName: id, Audio: true})
	}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, CreatedBy: requests[0].UserID, Name: "Room routed"}
	if err := st.Chat().CreateRoom(ctx, room, []string{requests[1].UserID}); err != nil {
		t.Fatal(err)
	}
	for i := range requests {
		requests[i].RoomID = room.ID
	}
	return room.ID, requests
}

func TestRoomOwnerRecoveryRetiresOldMediaBeforeFreshCredentials(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	var fail atomic.Bool
	var mu sync.Mutex
	var deleted []string
	sfu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
			var request struct {
				Room string `json:"room"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			mu.Lock()
			deleted = append(deleted, request.Room)
			mu.Unlock()
			if fail.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer sfu.Close()
	makeManager := func() *CallManager {
		m := NewCallManager(st.Chat(), NewHub(&captureBus{}), rtc.NewClient(sfu.URL, "test", "test-secret"), nil)
		m.EnableRoomRouting()
		return m
	}
	a, b := makeManager(), makeManager()
	requests[0].ProtectIP = true
	first, err := a.Join(ctx, requests[0])
	if err != nil {
		t.Fatal(err)
	}
	if first.LiveKitToken == "" {
		t.Fatal("missing SFU bearer")
	}
	old, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.ClaimRoom(ctx, routedOrg, room); !errors.Is(err, store.ErrCallOwnerLost) {
		t.Fatalf("competing owner admitted: %v", err)
	}
	a.mu.Lock()
	session := a.calls[room].session
	a.mu.Unlock()
	// Expiring the exact lease is deterministic; no wall-clock delay is involved.
	if err := st.Chat().ReleaseCallRoom(ctx, store.CallLease{TenantID: routedOrg, RoomID: room, Holder: session.OwnerID, Generation: session.OwnerGeneration}); err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	if err := b.ClaimRoom(ctx, routedOrg, room); err == nil {
		t.Fatal("failed old-media deletion acknowledged")
	}
	if _, err := b.Join(ctx, requests[0]); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	recovered := b.GetState(room)
	if recovered == nil || recovered.CallID != first.CallID || recovered.Epoch <= first.Epoch {
		t.Fatalf("call record not reconstructed: %+v", recovered)
	}
	if len(recovered.Peers) != 1 || recovered.Peers[0].PeerID == first.PeerID {
		t.Fatalf("old peer revived: %+v", recovered)
	}
	if _, err := a.Join(ctx, requests[1]); !errors.Is(err, store.ErrCallOwnerLost) {
		t.Fatalf("stale process issued a competing call: %v", err)
	}
	current, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room)
	if err != nil {
		t.Fatal(err)
	}
	if current.LiveKitRoom == old.LiveKitRoom {
		t.Fatal("old bearer target reused")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deleted) < 2 {
		t.Fatalf("old room was not retried: %v", deleted)
	}
	for _, target := range deleted {
		if target != old.LiveKitRoom {
			t.Fatalf("cleanup touched replacement: %v", deleted)
		}
	}
}

func TestRoomOwnerConcurrentJoinsAndSessionConfinement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	bus := &captureBus{}
	m := NewCallManager(st.Chat(), NewHub(bus), fakeLiveKitClient(t), nil)
	m.EnableRoomRouting()
	start := make(chan struct{})
	results := make(chan *JoinCallResponse, 2)
	errs := make(chan error, 2)
	for _, request := range requests {
		go func(req JoinCallRequest) {
			<-start
			response, err := m.Join(ctx, req)
			results <- response
			errs <- err
		}(request)
	}
	close(start)
	one, two := <-results, <-results
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if one.CallID != two.CallID || len(m.GetState(room).Peers) != 2 {
		t.Fatalf("concurrent call split: %+v %+v", one, two)
	}
	state := m.GetState(room)
	frame := ClientFrame{Type: ClientFrameCallSignal, RoomID: room, CallID: state.CallID, Kind: "offer", Data: MustMarshalData(map[string]string{"sdp": "private"})}
	var target string
	for _, p := range state.Peers {
		if p.UserID == requests[1].UserID {
			target = p.PeerID
		}
	}
	frame.ToPeerID = target
	before := len(bus.snapshot())
	frame.SessionHash = "another-session"
	m.HandleClientFrame(ctx, requests[0].UserID, false, frame)
	if len(bus.snapshot()) != before {
		t.Fatal("another session controlled the call")
	}
	frame.SessionHash = requests[0].SessionHash
	m.HandleClientFrame(ctx, requests[0].UserID, false, frame)
	events := bus.snapshot()
	if len(events) != before+1 || events[len(events)-1].UserID != requests[1].UserID || events[len(events)-1].SessionHash != requests[1].SessionHash {
		t.Fatalf("signal recipient fence missing: %+v", events)
	}
	relaysKinds(t, m, bus, requests[0].UserID, frame)
	events = bus.snapshot()
	if err := st.Sessions().DeleteSession(ctx, requests[0].SessionHash); err != nil {
		t.Fatal(err)
	}
	before = len(events)
	m.HandleClientFrame(ctx, requests[0].UserID, false, frame)
	events = bus.snapshot()[before:]
	if len(events) != 1 || events[0].Type != EventCallState {
		t.Fatalf("revoked session produced more than its roster revocation: %+v", events)
	}
	var roster CallStatePayload
	if err := json.Unmarshal(events[0].Data, &roster); err != nil {
		t.Fatal(err)
	}
	if len(roster.Peers) != 1 || roster.Peers[0].UserID != requests[1].UserID {
		t.Fatalf("revoked session remained in roster: %+v", roster)
	}
	if len(m.GetState(room).Peers) != 1 {
		t.Fatal("primary revocation did not remove cached peer")
	}
}

func TestRoomCallDelayedDisconnectCannotEvictReconnectedSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	hub := NewHub(&captureBus{})
	m := NewCallManager(st.Chat(), hub, nil, nil)
	m.EnableRoomRouting()
	response, err := m.Join(ctx, requests[0])
	if err != nil {
		t.Fatal(err)
	}
	// A callback captured zero sockets, but has to wait behind an in-flight room operation.
	unlock := m.lockRoom(room)
	completed := make(chan struct{})
	go func() {
		defer close(completed)
		m.HandleRoomDisconnect(requests[0].UserID, room, requests[0].SessionHash)
	}()
	replacement := &Client{hub: hub, userID: requests[0].UserID, tenantID: routedOrg, sessionHash: requests[0].SessionHash, callRoomID: room, rooms: map[string]struct{}{}, stop: make(chan struct{})}
	if !hub.register(replacement, []string{room}) {
		t.Fatal("replacement refused")
	}
	unlock()
	<-completed
	state := m.GetState(room)
	if state == nil || len(state.Peers) != 1 || state.Peers[0].PeerID != response.PeerID {
		t.Fatalf("late disconnect removed current seat:%+v", state)
	}
	seats, err := st.Chat().CallSeats(ctx, routedOrg, room)
	if err != nil || len(seats) != 1 {
		t.Fatalf("reconnected durable seat lost:%+v %v", seats, err)
	}
}

func TestRoomCallHybridEpochsPersistAcrossEscalationAndStepDown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	bus := &captureBus{}
	m := NewCallManager(st.Chat(), NewHub(bus), fakeLiveKitClient(t), nil)
	m.EnableRoomRouting()
	m.SetStepDownDelay(time.Hour)
	first, err := m.Join(ctx, requests[0])
	if err != nil {
		t.Fatal(err)
	}
	if first.Mode != store.CallModeP2PMesh {
		t.Fatal(first.Mode)
	}
	requests[1].ProtectIP = true
	second, err := m.Join(ctx, requests[1])
	if err != nil {
		t.Fatal(err)
	}
	if second.Mode != store.CallModeSFULiveKit || second.Epoch <= first.Epoch || second.LiveKitToken == "" {
		t.Fatalf("privacy did not escalate:%+v", second)
	}
	sent := false
	for _, ev := range bus.snapshot() {
		if ev.Type == EventCallMigrate && ev.UserID == requests[0].UserID {
			sent = ev.SessionHash == requests[0].SessionHash
		}
	}
	if !sent {
		t.Fatal("existing peer did not get a session-confined migration")
	}
	no := false
	m.HandleClientFrame(ctx, requests[1].UserID, false, ClientFrame{Type: ClientFrameCallMedia, RoomID: room, CallID: second.CallID, SessionHash: requests[1].SessionHash, ProtectIP: &no})
	m.mu.Lock()
	scheduled := m.calls[room].stepDownTimer
	m.mu.Unlock()
	requests[1].ProtectIP = false
	rejoined, err := m.Join(ctx, requests[1])
	if err != nil {
		t.Fatal(err)
	}
	if rejoined.Mode != store.CallModeSFULiveKit || rejoined.Epoch != second.Epoch {
		t.Fatal("rejoin bypassed SFU retirement and step-down delay")
	}
	m.mu.Lock()
	unchangedTimer := m.calls[room].stepDownTimer == scheduled
	m.mu.Unlock()
	if scheduled == nil || !unchangedTimer {
		t.Fatal("rejoin replaced scheduled step-down")
	}
	// Invoke the scheduled action directly; the production delay stays an hour in this test.
	m.executeStepDown(room, second.CallID)
	state := m.GetState(room)
	if state == nil || state.Mode != store.CallModeP2PMesh || state.Epoch <= second.Epoch || len(state.Peers) != 2 {
		t.Fatalf("step down:%+v", state)
	}
	durable, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room)
	if err != nil || durable.Epoch != state.Epoch || durable.Mode != state.Mode {
		t.Fatalf("durable epoch drift:%+v %v", durable, err)
	}
	// Hosted with a guest (KM-1): neither a member's escalate nor an ICE failure moves media to
	// the relay, which could read everyone's.
	markGuest := func(guest bool) {
		m.mu.Lock()
		for _, p := range m.calls[room].peers {
			if p.UserID == requests[1].UserID {
				p.IsGuest = guest
			}
		}
		m.mu.Unlock()
	}
	markGuest(true)
	if _, err := m.ForceEscalate(ctx, room, requests[0].UserID, "ice_failed"); !errors.Is(err, ErrEscalationRefused) {
		t.Fatalf("escalate = %v, want refused", err)
	}
	m.HandleClientFrame(ctx, requests[0].UserID, false, ClientFrame{Type: ClientFrameCallICEFailed, RoomID: room, CallID: state.CallID, SessionHash: requests[0].SessionHash})
	if after := m.GetState(room); after.Mode != store.CallModeP2PMesh || after.SFUSticky || after.Epoch != state.Epoch {
		t.Fatalf("hosted call left P2P on request: %+v", after)
	}
	// Members alone (E6 PR 2: their SFU calls are end-to-end encrypted): an ICE failure moves the
	// call to the relay and pins it there, and an escalate request is answered.
	markGuest(false)
	m.HandleClientFrame(ctx, requests[0].UserID, false, ClientFrame{Type: ClientFrameCallICEFailed, RoomID: room, CallID: state.CallID, SessionHash: requests[0].SessionHash})
	after := m.GetState(room)
	if after.Mode != store.CallModeSFULiveKit || !after.SFUSticky || after.Epoch <= state.Epoch {
		t.Fatalf("members' ICE failure did not escalate: %+v", after)
	}
	if _, err := m.ForceEscalate(ctx, room, requests[0].UserID, "manual"); err != nil {
		t.Fatalf("members' escalate = %v", err)
	}
	m.mu.Lock()
	m.calls[room].stopStepDownLocked()
	m.mu.Unlock()
}

func TestRoomCallStaleJoinRollbackCannotRetireReplacementOwnerSeat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	requests[0].ProtectIP = true
	entered, release := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	sfu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/CreateRoom") && held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer sfu.Close()
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	makeManager := func() *CallManager {
		m := NewCallManager(st.Chat(), NewHub(&captureBus{}), rtc.NewClient(sfu.URL, "test", "test-secret"), nil)
		m.EnableRoomRouting()
		return m
	}
	a, b := makeManager(), makeManager()
	done := make(chan error, 1)
	go func() { _, err := a.Join(ctx, requests[0]); done <- err }()
	<-entered
	lease, err := st.Chat().AcquireCallRoom(ctx, routedOrg, room, a.routing.holder, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().ReleaseCallRoom(ctx, lease); err != nil {
		t.Fatal(err)
	}
	replacement, err := b.Join(ctx, requests[0])
	if err != nil {
		t.Fatal(err)
	}
	releaseOnce.Do(func() { close(release) })
	if err := <-done; !errors.Is(err, store.ErrCallOwnerLost) {
		t.Fatalf("old owner issued a grant:%v", err)
	}
	seats, err := st.Chat().CallSeats(ctx, routedOrg, room)
	if err != nil || len(seats) != 1 || seats[0].PeerID != replacement.PeerID {
		t.Fatalf("late rollback retired the replacement:%+v %v", seats, err)
	}
	state := b.GetState(room)
	current, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room)
	if err != nil || current.Epoch != state.Epoch {
		t.Fatalf("late rollback advanced current media:%+v %+v %v", current, state, err)
	}
	if pending, err := st.Chat().PendingCallEvictions(ctx, routedOrg, "", 200); err != nil || len(pending) != 0 {
		t.Fatalf("late rollback queued current media:%+v %v", pending, err)
	}
}

func TestRoomCallMissedGuestInviteRevocationCannotRefreshMedia(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, _, requests := seedRoutedCall(t)
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, routedOrg, true); err != nil {
		t.Fatal(err)
	}
	oldHash := strings.Repeat("a", 64)
	params := store.UpsertMeetingParams{ID: "invite-fence", TenantID: routedOrg, OrganizerID: requests[0].UserID, OrganizerSub: requests[0].UserID, Title: "T", KeepGuestKeys: map[string]struct{}{"key": {}}, NewGuestTokens: map[string]store.MeetingGuest{"key": {TokenHash: oldHash}}}
	meeting, err := st.Chat().UpsertMeeting(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	bus := &captureBus{}
	m := NewCallManager(st.Chat(), NewHub(bus), fakeLiveKitClient(t), nil)
	m.EnableRoomRouting()
	m.SetCleanupLease(func(context.Context) (bool, error) { return true, nil })
	lobby := NewLobbyManager(m.hub, m)
	lobby.UseShared(st.GuestSessions())
	link := &store.MeetingGuest{TenantID: routedOrg, MeetingID: params.ID, GuestKey: "key", TokenHash: oldHash}
	guest, err := lobby.Knock(ctx, link, meeting.Meeting, nil, "Visitor")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lobby.Decide(ctx, meeting.Room.ID, guest.GuestID, requests[0].UserID, true); err != nil {
		t.Fatal(err)
	}
	host := requests[0]
	host.RoomID = meeting.Room.ID
	if _, err := m.Join(ctx, host); err != nil {
		t.Fatal(err)
	}
	joined, err := m.Join(ctx, JoinCallRequest{TenantID: routedOrg, RoomID: meeting.Room.ID, UserID: guest.GuestID, IsGuest: true, DisplayName: "Visitor", Audio: true, ProtectIP: true})
	if err != nil {
		t.Fatal(err)
	}
	params.KeepGuestKeys = nil
	params.NewGuestTokens = nil
	if _, err := st.Chat().UpsertMeeting(ctx, params); err != nil {
		t.Fatal(err)
	}
	params.KeepGuestKeys = map[string]struct{}{"key": {}}
	params.NewGuestTokens = map[string]store.MeetingGuest{"key": {TokenHash: strings.Repeat("b", 64)}}
	if _, err := st.Chat().UpsertMeeting(ctx, params); err != nil {
		t.Fatal(err)
	}
	before := len(bus.snapshot())
	yes := true
	m.HandleClientFrame(ctx, guest.GuestID, true, ClientFrame{Type: ClientFrameCallMedia, RoomID: meeting.Room.ID, CallID: joined.CallID, Video: &yes})
	if len(bus.snapshot()) != before {
		t.Fatal("stale guest controlled a later invitation's call")
	}
	m.ReconcileTenants(ctx)
	state := m.GetState(meeting.Room.ID)
	if state == nil || len(state.Peers) != 1 || state.Peers[0].UserID != host.UserID {
		t.Fatalf("stale guest seat or missing host:%+v", state)
	}
	if _, err := lobby.Knock(ctx, link, meeting.Meeting, nil, "Replay"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old link replay minted an admission:%v", err)
	}
	pending, err := st.Chat().PendingCallEvictions(ctx, routedOrg, "", 200)
	if err != nil || len(pending) != 0 {
		t.Fatalf("revoked guest media cleanup remains:%+v %v", pending, err)
	}
	m.mu.Lock()
	if m.calls[meeting.Room.ID].stepDownTimer == nil {
		t.Error("revoked guest did not retain normal SFU step-down scheduling")
	}
	m.calls[meeting.Room.ID].stopStepDownLocked()
	m.mu.Unlock()
}

// A transient end failure must leave enough cached state to retry reconciliation.
type failEmptyCallEnd struct {
	store.ChatStore
	fail bool
}

var errEmptyCallEnd = errors.New("injected empty call end failure")

func (s *failEmptyCallEnd) EndOwnedCallSession(ctx context.Context, cs *store.CallSession, endedAt int64) error {
	if s.fail {
		s.fail = false
		return errEmptyCallEnd
	}
	return s.ChatStore.EndOwnedCallSession(ctx, cs, endedAt)
}

func TestRoomCallReconciliationEndsLastExpiredSeatAndRetriesFailure(t *testing.T) {
	t.Parallel()
	for _, failFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "retry"}[failFirst], func(t *testing.T) {
			ctx := context.Background()
			st, room, requests := seedRoutedCall(t)
			wrapped := &failEmptyCallEnd{ChatStore: st.Chat(), fail: failFirst}
			bus := &captureBus{}
			m := NewCallManager(wrapped, NewHub(bus), fakeLiveKitClient(t), nil)
			m.EnableRoomRouting()
			requests[0].ProtectIP = true
			first, err := m.Join(ctx, requests[0])
			if err != nil {
				t.Fatal(err)
			}
			otherRoom := &store.Room{TenantID: routedOrg, Kind: store.RoomKindChannel, CreatedBy: requests[1].UserID, Name: "Other call"}
			if err := st.Chat().CreateRoom(ctx, otherRoom, nil); err != nil {
				t.Fatal(err)
			}
			other := requests[1]
			other.RoomID = otherRoom.ID
			otherCall, err := m.Join(ctx, other)
			if err != nil {
				t.Fatal(err)
			}
			// Delete only on the primary; omit all best-effort manager callbacks.
			if err := st.Sessions().DeleteSession(ctx, requests[0].SessionHash); err != nil {
				t.Fatal(err)
			}
			if failFirst {
				if err := m.ClaimRoom(ctx, routedOrg, room); !errors.Is(err, errEmptyCallEnd) {
					t.Fatalf("end failure not returned: %v", err)
				}
				var revoked CallStatePayload
				for _, event := range bus.snapshot() {
					if event.Type == EventCallState && event.RoomID == room {
						if err := json.Unmarshal(event.Data, &revoked); err != nil {
							t.Fatal(err)
						}
					}
				}
				if revoked.CallID != first.CallID || revoked.Active || len(revoked.Peers) != 0 {
					t.Fatalf("end failure withheld revocation: %+v", revoked)
				}
			}
			m.ReconcileTenants(ctx)
			if state := m.GetState(room); state != nil {
				t.Fatalf("empty call stayed active: %+v", state)
			}
			if _, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("durable ghost call: %v", err)
			}
			if state := m.GetState(otherRoom.ID); state == nil || state.CallID != otherCall.CallID || len(state.Peers) != 1 {
				t.Fatalf("unrelated call changed: %+v", state)
			}
			requests[0].SessionHash = "renewed-session"
			if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: requests[0].SessionHash, UserID: requests[0].UserID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}, ""); err != nil {
				t.Fatal(err)
			}
			next, err := m.Join(ctx, requests[0])
			if err != nil {
				t.Fatal(err)
			}
			if !next.Started || next.CallID == first.CallID {
				t.Fatalf("reused ended call: %+v", next)
			}
		})
	}
}

func TestRoomCallInitialSeatFailureLeavesNoOrphan(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"missing_session", "nonmember"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			st, room, requests := seedRoutedCall(t)
			m := NewCallManager(st.Chat(), NewHub(&captureBus{}), nil, nil)
			m.EnableRoomRouting()
			invalid := requests[0]
			if failure == "missing_session" {
				invalid.SessionHash = "missing-session"
			} else {
				// Membership is checked after the tentative call insert; refusal must roll it back.
				if _, err := st.Chat().RemoveRoomMember(ctx, routedOrg, room, invalid.UserID); err != nil {
					t.Fatal(err)
				}
			}
			if response, err := m.Join(ctx, invalid); err == nil || response != nil {
				t.Fatalf("invalid initial seat admitted: %+v %v", response, err)
			}
			if session, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("failed initial seat left an active call: %+v %v", session, err)
			}
			if state := m.GetState(room); state != nil {
				t.Fatalf("failed initial seat cached: %+v", state)
			}
			first, err := m.Join(ctx, requests[1])
			if err != nil {
				t.Fatal(err)
			}
			if !first.Started {
				t.Fatal("first admitted participant did not start call")
			}
			second, err := m.Join(ctx, requests[1])
			if err != nil {
				t.Fatal(err)
			}
			if second.Started || second.CallID != first.CallID {
				t.Fatalf("rejoin split call: %+v %+v", first, second)
			}
		})
	}
}

func TestRoomCallFailedInitialMediaCreationEndsAndRetries(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"end", "retry_end", "retry_cleanup"} {
		t.Run(failure, func(t *testing.T) {
			endFailure := failure == "retry_end"
			ctx := context.Background()
			st, room, requests := seedRoutedCall(t)
			var failCreate atomic.Bool
			failCreate.Store(true)
			var failDelete atomic.Bool
			failDelete.Store(failure == "retry_cleanup")
			sfu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/CreateRoom") && failCreate.Swap(false) {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/DeleteRoom") && failDelete.Swap(false) {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer sfu.Close()
			wrapped := &failEmptyCallEnd{ChatStore: st.Chat(), fail: endFailure}
			m := NewCallManager(wrapped, NewHub(&captureBus{}), rtc.NewClient(sfu.URL, "test", "test-secret"), nil)
			m.EnableRoomRouting()
			requests[0].ProtectIP = true
			response, err := m.Join(ctx, requests[0])
			if err == nil || response != nil {
				t.Fatalf("failed media creation admitted: %v", err)
			}
			if endFailure && !errors.Is(err, errEmptyCallEnd) {
				t.Fatalf("failed rollback was hidden: %v", err)
			}
			if !endFailure {
				if call, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("failed media creation left active call: %+v %v", call, err)
				}
			}
			if m.GetState(room) != nil || m.Stats().ActiveCalls != 0 {
				t.Fatal("failed initial setup was advertised as an active call")
			}
			// An unsuccessful durable end must be retried before the next join can be admitted.
			next, err := m.Join(ctx, requests[0])
			if err != nil {
				t.Fatal(err)
			}
			if !next.Started {
				t.Fatal("first successful join recovered an orphan")
			}
			if len(next.Peers) != 1 {
				t.Fatalf("failed first join leaked a peer: %d", len(next.Peers))
			}
		})
	}
}

type failCallDeparture struct { // the last person's departure: it ends the call
	store.ChatStore
	fail bool
}

func (s *failCallDeparture) EndOwnedCallSession(ctx context.Context, cs *store.CallSession, endedAt int64) error {
	if s.fail {
		s.fail = false
		return errors.New("injected departure storage failure")
	}
	return s.ChatStore.EndOwnedCallSession(ctx, cs, endedAt)
}

func TestRoomCallTransientDisconnectPreservesCallForRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	hub := NewHub(&captureBus{})
	wrapped := &failCallDeparture{ChatStore: st.Chat()}
	m := NewCallManager(wrapped, hub, nil, nil)
	m.EnableRoomRouting()
	var expire func()
	scheduled := 0
	m.routing.afterFunc = func(delay time.Duration, callback func()) *time.Timer {
		if delay != DefaultGuestLeaveGrace {
			t.Fatalf("recovery grace: %s", delay)
		}
		scheduled++
		expire = callback
		timer := time.NewTimer(time.Hour)
		t.Cleanup(func() { timer.Stop() })
		return timer
	}
	hub.EnableRoomCalls(m.HandleRoomDisconnect)
	first, err := m.Join(ctx, requests[0])
	if err != nil {
		t.Fatal(err)
	}
	global := &Client{hub: hub, userID: requests[0].UserID, tenantID: routedOrg, sessionHash: requests[0].SessionHash, rooms: map[string]struct{}{}, stop: make(chan struct{})}
	socket := &Client{hub: hub, userID: requests[0].UserID, tenantID: routedOrg, sessionHash: requests[0].SessionHash, callRoomID: room, rooms: map[string]struct{}{}, stop: make(chan struct{})}
	if !hub.register(global, []string{room}) || !hub.register(socket, []string{room}) {
		t.Fatal("socket registration refused")
	}
	hub.unregister(socket)
	if state := m.GetState(room); state == nil || state.CallID != first.CallID {
		t.Fatal("transient transport loss ended the call before recovery")
	}
	next, err := m.Join(ctx, requests[0])
	if err != nil {
		t.Fatal(err)
	}
	if next.Started || next.CallID != first.CallID {
		t.Fatal("recovery started a different call")
	}
	if expire == nil {
		t.Fatal("missing bounded disconnect cleanup")
	}
	expire() // Already queued before the rejoin replaced the peer.
	if state := m.GetState(room); state == nil || state.CallID != first.CallID {
		t.Fatal("stale timer evicted rejoined peer")
	}
	// A second transport loss without recovery must end the call when grace expires.
	m.HandleRoomDisconnect(requests[0].UserID, room, requests[0].SessionHash)
	wrapped.fail = true
	expire()
	if m.GetState(room) == nil || scheduled != 3 {
		t.Fatal("failed disconnect cleanup was not retained for retry")
	}
	expire()
	if m.GetState(room) != nil {
		t.Fatal("abandoned call survived disconnect grace")
	}
	if _, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("abandoned durable call: %v", err)
	}
}

func TestRoomCallRevocationBypassesReconnectGrace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	m := NewCallManager(st.Chat(), NewHub(&captureBus{}), nil, nil)
	m.EnableRoomRouting()
	if _, err := m.Join(ctx, requests[0]); err != nil {
		t.Fatal(err)
	}
	m.HandleRoomDisconnect(requests[0].UserID, room, requests[0].SessionHash)
	if err := st.Sessions().DeleteSession(ctx, requests[0].SessionHash); err != nil {
		t.Fatal(err)
	}
	if err := m.ClaimRoom(ctx, routedOrg, room); err != nil {
		t.Fatal(err)
	}
	if m.GetState(room) != nil {
		t.Fatal("revoked primary seat was retained for reconnect grace")
	}
	if _, err := st.Chat().GetActiveCallSession(ctx, routedOrg, room); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoked durable call remained: %v", err)
	}
}

func TestRoomCallReadySocketRequestsExistingPeerNegotiation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	bus := &captureBus{}
	hub := NewHub(bus)
	m := NewCallManager(st.Chat(), hub, nil, nil)
	m.EnableRoomRouting()
	if _, err := m.Join(ctx, requests[0]); err != nil {
		t.Fatal(err)
	}
	newcomer, err := m.Join(ctx, requests[1])
	if err != nil {
		t.Fatal(err)
	}
	before := len(bus.snapshot())
	socket := &Client{hub: hub, userID: requests[1].UserID, tenantID: routedOrg, sessionHash: requests[1].SessionHash, callRoomID: room, rooms: map[string]struct{}{}, stop: make(chan struct{})}
	if !hub.register(socket, []string{room}) {
		t.Fatal("ready socket refused")
	}
	refreshed, err := m.Join(ctx, requests[1])
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.PeerID != newcomer.PeerID {
		t.Fatal("readiness changed seat identity")
	}
	found := false
	for _, ev := range bus.snapshot()[before:] {
		if ev.Type != EventCallMigrate {
			continue
		}
		var payload CallMigratePayload
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Reason == "peer_signaling_ready" && ev.UserID == requests[0].UserID && ev.SessionHash == requests[0].SessionHash && len(payload.Peers) == 1 && payload.Peers[0].PeerID == newcomer.PeerID {
			found = true
		}
	}
	if !found {
		t.Fatal("socket readiness did not request the dropped initial offer again")
	}
}

// Hosted calls past the P2P budget (E6 PR 2): members alone move to the relay, end-to-end
// encrypted; with a guest, whose media the relay could read, the budget is a cap (KM-1).
func TestHostedCallP2PBudget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	seed := func() (*CallManager, string, []JoinCallRequest) {
		st, room, requests := seedRoutedCall(t)
		for _, id := range []string{"routed-carol", "routed-dave", "routed-erin"} {
			u := &store.User{ID: id, Username: id, SSOProvider: "kyidentity", SSOSubject: id, OrgID: routedOrg, Role: "user", Status: "active"}
			if err := st.Users().CreateUser(ctx, u); err != nil {
				t.Fatal(err)
			}
			hash := "session-" + id
			if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: id, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}, u.PasswordHash); err != nil {
				t.Fatal(err)
			}
			if err := st.Chat().AddRoomMember(ctx, &store.RoomMember{TenantID: routedOrg, RoomID: room, UserID: id, Role: "member", NotifyMode: "all", JoinedAt: time.Now().UnixMilli()}, ""); err != nil {
				t.Fatal(err)
			}
			requests = append(requests, JoinCallRequest{TenantID: routedOrg, RoomID: room, UserID: id, SessionHash: hash, DisplayName: id, Audio: true})
		}
		m := NewCallManager(st.Chat(), NewHub(&captureBus{}), fakeLiveKitClient(t), nil)
		m.EnableRoomRouting()
		m.SetDirectLimits(2, 4)
		m.SetStepDownDelay(time.Hour)
		t.Cleanup(func() {
			m.mu.Lock()
			if c := m.calls[room]; c != nil {
				c.stopStepDownLocked()
			}
			m.mu.Unlock()
		})
		return m, room, requests
	}

	// Members alone: audio budget 4, and the fifth moves the call to the relay.
	members, _, requests := seed()
	for i, req := range requests {
		want := store.CallModeP2PMesh
		if i == 4 {
			want = store.CallModeSFULiveKit
		}
		if resp, err := members.Join(ctx, req); err != nil || resp.Mode != want {
			t.Fatalf("members join %d = %+v, %v; want %s", i, resp, err, want)
		}
	}

	// With a guest (the first seat marked as one, as the server's guest path does): the fifth is
	// refused, never escalated.
	m, room, requests := seed()
	for i, req := range requests {
		resp, err := m.Join(ctx, req)
		if i == 0 && err == nil {
			m.mu.Lock()
			m.calls[room].peers[resp.PeerID].IsGuest = true
			m.mu.Unlock()
		}
		if i < 4 {
			if err != nil || resp.Mode != store.CallModeP2PMesh {
				t.Fatalf("join %d = %+v, %v; want P2P", i, resp, err)
			}
			continue
		}
		if !errors.Is(err, ErrCallFull) {
			t.Fatalf("join %d = %+v, %v; want ErrCallFull", i, resp, err)
		}
	}
	// A camera over the video budget keeps the call P2P.
	state := m.GetState(room)
	yes := true
	m.HandleClientFrame(ctx, requests[1].UserID, false, ClientFrame{Type: ClientFrameCallMedia, RoomID: room, CallID: state.CallID, SessionHash: requests[1].SessionHash, Video: &yes})
	if after := m.GetState(room); after.Mode != store.CallModeP2PMesh || after.Epoch != state.Epoch {
		t.Fatalf("video escalated a hosted call: %+v", after)
	}
	// A seated member rejoining is never refused by the cap.
	if resp, err := m.Join(ctx, requests[1]); err != nil || resp.Mode != store.CallModeP2PMesh {
		t.Fatalf("rejoin = %+v, %v", resp, err)
	}
}

// Daybreak DB-M5: a member removed from the room whose live leave never ran (a failed or lost
// cleanup step) is taken out of the call by reconciliation, not kept until they hang up. The
// removal queues the seat eviction in its own transaction (store RemoveRoomMember).
func TestRoomCallReconciliationEvictsRemovedMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, roomID, requests := seedRoutedCall(t)
	m := NewCallManager(st.Chat(), NewHub(&captureBus{}), fakeLiveKitClient(t), nil)
	m.EnableRoomRouting()
	for _, req := range requests {
		if _, err := m.Join(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	bob := requests[1].UserID
	if _, err := st.Chat().RemoveRoomMember(ctx, routedOrg, roomID, bob); err != nil {
		t.Fatal(err)
	}
	if s := m.GetState(roomID); s == nil || len(s.Peers) != 2 {
		t.Fatalf("setup: the removed member should still hold a live seat: %+v", s)
	}
	m.ReconcileTenants(ctx)
	s := m.GetState(roomID)
	if s == nil || len(s.Peers) != 1 || s.Peers[0].UserID != requests[0].UserID {
		t.Fatalf("removed member kept a call seat: %+v", s)
	}
}

// Ended sessions leave their calls at the check of their user, on the replica that owns the call. A
// seat taken with a newer session stays.
func TestUserCheckTakesOnlySeatsOfEndedSessions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	hub := NewHub(&captureBus{})
	defer hub.Close()
	m := NewCallManager(st.Chat(), hub, nil, nil)
	m.EnableRoomRouting()
	checked := make(chan struct{}, 1)
	hub.SetUserCheckHandler(func(ctx context.Context, userID string) { m.CheckUser(ctx, userID); checked <- struct{}{} })
	alice := requests[0].UserID
	seated := func(step string, want bool) {
		t.Helper()
		hub.Dispatch(Event{Type: EventUserCheck, UserID: alice}) // as delivered by the bus
		select {
		case <-checked:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: not checked", step)
		}
		state := m.GetState(room)
		if state == nil {
			t.Fatalf("%s: the call ended", step)
		}
		got := map[string]bool{}
		for _, p := range state.Peers {
			got[p.UserID] = true
		}
		if got[alice] != want || !got[requests[1].UserID] {
			t.Fatalf("%s: seated %v, want the user %v and the other one", step, got, want)
		}
	}
	for _, r := range requests {
		if _, err := m.Join(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	seated("a valid session", true)
	if err := st.Sessions().DeleteUserSessions(ctx, alice); err != nil {
		t.Fatal(err)
	}
	seated("an ended session", false)
	u, err := st.Users().GetUserByID(ctx, alice)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "session-again", UserID: alice, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}, u.PasswordHash); err != nil {
		t.Fatal(err)
	}
	again := requests[0]
	again.SessionHash = "session-again"
	if _, err := m.Join(ctx, again); err != nil {
		t.Fatal(err)
	}
	seated("signed in again", true)
}
