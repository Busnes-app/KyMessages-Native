package chat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// fakeLiveKit follows real LiveKit: CreateRoom (re)creates a room even after DeleteRoom, and a
// join to a missing room creates it only when auto_create is on. gate pauses CreateRoom,
// onRequest (when set) hears every request's method, room and participant identity in order,
// and fail (when set) answers a request with a 500 instead, changing nothing.
type fakeLiveKit struct {
	mu         sync.Mutex
	rooms      map[string]bool
	autoCreate bool
	gate       func(room string)
	onRequest  func(method, room, identity string)
	fail       func(method, room string) bool
	client     *rtc.Client
}

func newFakeLiveKit(t *testing.T) *fakeLiveKit {
	t.Helper()
	f := &fakeLiveKit{rooms: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name, Room, Identity string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		hook := f.onRequest
		f.mu.Unlock()
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if hook != nil {
			hook(method, in.Room+in.Name, in.Identity)
		}
		f.mu.Lock()
		fail := f.fail
		f.mu.Unlock()
		if fail != nil && fail(method, in.Room+in.Name) {
			http.Error(w, "injected failure", http.StatusInternalServerError)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/CreateRoom"):
			f.mu.Lock()
			gate := f.gate
			f.mu.Unlock()
			if gate != nil {
				gate(in.Name)
			}
			f.mu.Lock()
			f.rooms[in.Name] = true
			f.mu.Unlock()
		case strings.HasSuffix(r.URL.Path, "/DeleteRoom"):
			f.mu.Lock()
			delete(f.rooms, in.Room)
			f.mu.Unlock()
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	f.client = rtc.NewClient(srv.URL, "testkey", "testsecret1234567890")
	return f
}

func (f *fakeLiveKit) live(room string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rooms[room]
}

// connect is a participant joining with a cached JWT.
func (f *fakeLiveKit) connect(t *testing.T, token string) bool {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Video struct {
			Room string `json:"room"`
		} `json:"video"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.rooms[claims.Video.Room] && f.autoCreate {
		f.rooms[claims.Video.Room] = true
	}
	return f.rooms[claims.Video.Room]
}

// guestCall seeds a hosted meeting with its host already in the call and one admitted guest.
func guestCall(t *testing.T, lk *fakeLiveKit) (*CallManager, store.Store, JoinCallRequest) {
	t.Helper()
	st, _, requests := seedRoutedCall(t)
	m := NewCallManager(st.Chat(), NewHub(&captureBus{}), lk.client, nil)
	m.EnableRoomRouting()
	m.SetCleanupLease(func(context.Context) (bool, error) { return true, nil })
	guest := admitGuest(t, st, m, requests[0].UserID)
	host := requests[0]
	host.RoomID = guest.RoomID
	if _, err := m.Join(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	return m, st, guest
}

// admitGuest makes a meeting of host's and lets one guest into it.
func admitGuest(t *testing.T, st store.Store, m *CallManager, host string) JoinCallRequest {
	t.Helper()
	ctx := context.Background()
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, routedOrg, true); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("c", 64)
	params := store.UpsertMeetingParams{ID: "guest-media", TenantID: routedOrg, OrganizerID: host, OrganizerSub: host, Title: "T", KeepGuestKeys: map[string]struct{}{"key": {}}, NewGuestTokens: map[string]store.MeetingGuest{"key": {TokenHash: hash}}}
	meeting, err := st.Chat().UpsertMeeting(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	lobby := NewLobbyManager(m.hub, m)
	lobby.UseShared(st.GuestSessions())
	link := &store.MeetingGuest{TenantID: routedOrg, MeetingID: params.ID, GuestKey: "key", TokenHash: hash}
	guest, err := lobby.Knock(ctx, link, meeting.Meeting, nil, "Visitor")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lobby.Decide(ctx, meeting.Room.ID, guest.GuestID, host, true); err != nil {
		t.Fatal(err)
	}
	return JoinCallRequest{TenantID: routedOrg, RoomID: meeting.Room.ID, UserID: guest.GuestID, IsGuest: true, DisplayName: "Visitor", Audio: true, ProtectIP: true}
}

func disableGuests(t *testing.T, m *CallManager, st store.Store) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, routedOrg, false); err != nil {
		t.Fatal(err)
	}
	if err := m.DrainCleanup(ctx, routedOrg, ""); err != nil {
		t.Fatal(err)
	}
}

// Another replica disables guests while a guest join waits in CreateRoom. The late CreateRoom
// recreates the room the disable deleted; the join must retire it again and mint no token, also
// when guests were allowed again before CreateRoom finished.
func TestRoomCallGuestJoinRacingDisableRetiresRecreatedRoom(t *testing.T) {
	t.Parallel()
	for _, reenabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("reenabled=%v", reenabled), func(t *testing.T) {
			t.Parallel()
			testGuestJoinRacingDisable(t, reenabled)
		})
	}
}

func testGuestJoinRacingDisable(t *testing.T, reenabled bool) {
	ctx := context.Background()
	lk := newFakeLiveKit(t)
	m, st, guest := guestCall(t, lk)
	entered, release := make(chan string, 1), make(chan struct{})
	lk.mu.Lock()
	lk.gate = func(room string) {
		entered <- room
		<-release
	}
	lk.mu.Unlock()
	type result struct {
		resp *JoinCallResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := m.Join(ctx, guest)
		done <- result{resp, err}
	}()
	var room string
	select {
	case room = <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("guest join never reached CreateRoom")
	}
	disableGuests(t, m, st)
	if reenabled {
		if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, routedOrg, true); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	res := <-done
	if res.err == nil || res.resp != nil {
		t.Fatalf("guest join survived the disable: %+v %v", res.resp, res.err)
	}
	if lk.live(room) {
		t.Fatalf("room %s was recreated after the disable and left live", room)
	}
	pending, err := st.Chat().PendingCallEvictions(ctx, routedOrg, "", 200)
	if err != nil || len(pending) != 0 {
		t.Fatalf("cleanup still queued: %+v %v", pending, err)
	}
}

// Hosted LiveKit runs auto_create off: the join creates the room itself before minting a token,
// and a cached guest token cannot bring a retired room back.
func TestRoomCallCachedGuestTokenCannotResurrectRetiredRoom(t *testing.T) {
	t.Parallel()
	lk := newFakeLiveKit(t)
	m, st, guest := guestCall(t, lk)
	joined, err := m.Join(context.Background(), guest)
	if err != nil || joined.LiveKitToken == "" {
		t.Fatalf("guest join: %+v %v", joined, err)
	}
	if !lk.connect(t, joined.LiveKitToken) {
		t.Fatal("join issued a token for a room it never created")
	}
	disableGuests(t, m, st)
	if lk.connect(t, joined.LiveKitToken) {
		t.Fatal("cached guest token reached a retired room")
	}
}
