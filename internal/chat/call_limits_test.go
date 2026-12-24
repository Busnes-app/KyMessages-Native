package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

type limitedCall struct {
	*CallManager
	t      *testing.T
	st     store.Store
	bus    *captureBus
	room   string
	people []JoinCallRequest
}

// newLimitedCall is a hosted room with eight people; a call takes four with video, six with voice.
func newLimitedCall(t *testing.T, relay *rtc.Client) *limitedCall {
	t.Helper()
	st := openChatTestStore(t)
	names := make([]string, 8)
	for i := range names {
		names[i] = fmt.Sprintf("limit-%d", i)
	}
	room, people := seedOrgRoom(t, st, routedOrg, names...)
	for _, p := range people[2:] {
		if err := st.Chat().AddRoomMember(context.Background(), &store.RoomMember{TenantID: routedOrg, RoomID: room, UserID: p.UserID, Role: "member", NotifyMode: "all", JoinedAt: time.Now().UnixMilli()}, ""); err != nil {
			t.Fatal(err)
		}
	}
	bus := &captureBus{}
	m := NewCallManager(st.Chat(), NewHub(bus), relay, nil)
	m.EnableRoomRouting()
	m.SetDirectLimits(4, 6)
	m.SetStepDownDelay(time.Hour)
	t.Cleanup(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if c := m.calls[room]; c != nil {
			c.stopStepDownLocked()
		}
	})
	return &limitedCall{m, t, st, bus, room, people}
}

func (c *limitedCall) join(who int, video bool) (*JoinCallResponse, error) {
	req := c.people[who]
	req.Video = video
	return c.Join(context.Background(), req)
}

func (c *limitedCall) mustJoin(video bool, who ...int) {
	c.t.Helper()
	for _, i := range who {
		if _, err := c.join(i, video); err != nil {
			c.t.Fatalf("person %d: %v", i, err)
		}
	}
}

func (c *limitedCall) mustBeFull(who int, video bool) {
	c.t.Helper()
	if resp, err := c.join(who, video); !errors.Is(err, ErrCallFull) {
		c.t.Fatalf("person %d, video %v = %+v, %v; want ErrCallFull", who, video, resp, err)
	}
}

// media sends a camera or screen change and reports whether the server refused it.
func (c *limitedCall) media(who int, frame ClientFrame) bool {
	c.t.Helper()
	before := len(c.bus.snapshot())
	frame.Type, frame.RoomID, frame.CallID, frame.SessionHash = ClientFrameCallMedia, c.room, c.GetState(c.room).CallID, c.people[who].SessionHash
	c.HandleClientFrame(context.Background(), c.people[who].UserID, false, frame)
	refused := false
	for _, ev := range c.bus.snapshot()[before:] {
		if ev.Type != EventCallMigrate {
			continue
		}
		var notice CallMigratePayload
		if err := json.Unmarshal(ev.Data, &notice); err != nil {
			c.t.Fatal(err)
		}
		state := c.GetState(c.room)
		if notice.Reason != "video_refused" || ev.UserID != c.people[who].UserID || ev.SessionHash != c.people[who].SessionHash || notice.Epoch != state.Epoch || notice.TargetMode != state.Mode || len(notice.Peers) != 0 {
			c.t.Fatalf("notice = %+v for %s/%s", notice, ev.UserID, ev.SessionHash)
		}
		refused = true
	}
	return refused
}

func (c *limitedCall) peer(who int) *CallPeerState {
	for _, p := range c.GetState(c.room).Peers {
		if p.UserID == c.people[who].UserID {
			return &p
		}
	}
	return nil
}

func (c *limitedCall) markGuest(who int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.calls[c.room].peers {
		if p.UserID == c.people[who].UserID {
			p.IsGuest = true
		}
	}
}

// A hosted call without a relay takes four people once anyone has a camera or screen on, and six
// with voice only.
func TestDirectCallLimits(t *testing.T) {
	t.Parallel()
	on, off := true, false

	video := newLimitedCall(t, nil)
	video.mustJoin(true, 0)
	video.mustJoin(false, 1, 2, 3)
	video.mustBeFull(4, true)
	video.mustBeFull(4, false) // a fifth person, whoever has the camera on
	if video.media(1, ClientFrame{Video: &on}) || !video.peer(1).Video {
		t.Fatal("a camera within the limit was refused")
	}
	if resp, err := video.join(0, true); err != nil || resp.DirectMaxVideo != 4 || resp.DirectMaxVoice != 6 || len(resp.Peers) != 4 {
		t.Fatalf("joining again = %+v, %v", resp, err)
	}

	voice := newLimitedCall(t, nil)
	voice.mustJoin(false, 0, 1, 2, 3)
	voice.mustBeFull(4, true)
	voice.mustJoin(false, 4)
	if !voice.media(0, ClientFrame{Video: &on, Audio: &off}) || voice.peer(0).Video || voice.peer(0).Audio {
		t.Fatalf("a camera with five people = %+v; want it refused and the microphone change kept", voice.peer(0))
	}
	if !voice.media(0, ClientFrame{ScreenShare: &on}) || voice.peer(0).ScreenShare {
		t.Fatal("a shared screen with five people was not refused")
	}
	voice.mustJoin(false, 5)
	voice.mustBeFull(6, false)
	// Someone in the call joins again with the camera on: they stay, without it.
	if _, err := voice.join(5, true); err != nil || voice.peer(5) == nil || voice.peer(5).Video {
		t.Fatalf("joining again with a camera: %v, %+v", err, voice.peer(5))
	}
	// The same from another device of theirs.
	other := voice.people[5]
	other.SessionHash, other.Video = "session-limit-5-b", true
	if err := voice.st.Sessions().CreateSession(context.Background(), &store.Session{TokenHash: other.SessionHash, UserID: other.UserID, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := voice.Join(context.Background(), other); err != nil || voice.peer(5) == nil || voice.peer(5).Video {
		t.Fatalf("joining from another device: %v, %+v", err, voice.peer(5))
	}
	for _, i := range []int{4, 5} {
		if err := voice.LeaveCall(context.Background(), voice.room, voice.people[i].UserID); err != nil {
			t.Fatal(err)
		}
	}
	if voice.media(0, ClientFrame{Video: &on}) || !voice.peer(0).Video {
		t.Fatal("a camera with four people was refused")
	}
}

// With a relay only a call with a guest stays direct, so only that one has the limits; members
// alone move to the relay, however generous their organization's own budget is.
func TestDirectCallLimitsWithRelay(t *testing.T) {
	t.Parallel()
	guest := newLimitedCall(t, fakeLiveKitClient(t))
	guest.mustJoin(false, 0)
	guest.markGuest(0)
	guest.mustJoin(true, 1, 2)
	guest.mustJoin(false, 3)
	guest.mustBeFull(4, false)

	members := newLimitedCall(t, fakeLiveKitClient(t))
	if _, _, err := members.st.Chat().UpdateTenantPolicy(context.Background(), routedOrg, store.P2PPolicyHybrid, 6, 8, false, nil); err != nil {
		t.Fatal(err)
	}
	members.mustJoin(true, 0, 1, 2, 3)
	if mode := members.GetState(members.room).Mode; mode != store.CallModeP2PMesh {
		t.Fatalf("four with video = %s", mode)
	}
	members.mustJoin(true, 4, 5, 6)
	if mode := members.GetState(members.room).Mode; mode != store.CallModeSFULiveKit {
		t.Fatalf("seven with video = %s; want the relay", mode)
	}
	on := true
	if members.media(4, ClientFrame{ScreenShare: &on}) {
		t.Fatal("a shared screen over the relay was refused")
	}
}

// A call with a guest that is on the relay for another reason has no limits there. Once that reason
// is gone, it goes back to direct links only when it fits them.
func TestRelayCallGoesDirectOnlyWithinTheLimit(t *testing.T) {
	t.Parallel()
	c := newLimitedCall(t, fakeLiveKitClient(t))
	c.SetStepDownDelay(10 * time.Millisecond)
	guest := admitGuest(t, c.st, c.CallManager, c.people[0].UserID)
	c.room, c.people[7] = guest.RoomID, guest
	for i, p := range c.people[:7] {
		c.people[i].RoomID = c.room
		if i == 0 {
			continue // the host is in the room
		}
		if err := c.st.Chat().AddRoomMember(context.Background(), &store.RoomMember{TenantID: routedOrg, RoomID: c.room, UserID: p.UserID, Role: "member", NotifyMode: "all", JoinedAt: time.Now().UnixMilli()}, ""); err != nil {
			t.Fatal(err)
		}
	}
	stays := func(why string) {
		t.Helper()
		time.Sleep(100 * time.Millisecond)
		if state := c.GetState(c.room); state.Mode != store.CallModeSFULiveKit {
			t.Fatalf("%s: %d people went to %s", why, len(state.Peers), state.Mode)
		}
	}
	on, off := true, false
	c.mustJoin(false, 0, 7) // the guest protects their address
	c.mustJoin(true, 1, 2, 3, 4)
	c.media(7, ClientFrame{ProtectIP: &off})
	stays("too many for video")
	if c.media(0, ClientFrame{Video: &on}) || !c.peer(0).Video {
		t.Fatal("a camera over the relay was refused")
	}
	c.mustJoin(true, 5)
	if !c.peer(5).Video {
		t.Fatal("somebody joined over the relay without their camera")
	}
	for i := 5; i > 2; i-- {
		stays("still too many")
		if i == 3 { // then only the kept place of somebody who never comes back is one too many
			c.mu.Lock()
			c.calls[c.room].held = map[string]heldPlace{"gone": {until: time.Now().Add(300 * time.Millisecond)}}
			c.mu.Unlock()
		}
		if err := c.LeaveCall(context.Background(), c.room, c.people[i].UserID); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); c.GetState(c.room).Mode != store.CallModeP2PMesh; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("four people never went back to direct links")
		}
	}
	c.mustBeFull(4, false)
}

// The camera a direct call has no room for comes with the move to the relay. When that fails, the
// call goes on as it was, without the camera, and a later try can still work.
func TestVideoStaysOffWhenTheRelayFails(t *testing.T) {
	t.Parallel()
	on := true
	for name, frame := range map[string]ClientFrame{"camera": {Video: &on}, "screen": {ScreenShare: &on}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var broken atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if broken.Load() {
					w.WriteHeader(http.StatusInternalServerError)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)
			c := newLimitedCall(t, rtc.NewClient(srv.URL, "testkey", "testsecret1234567890"))
			if _, _, err := c.st.Chat().UpdateTenantPolicy(context.Background(), routedOrg, store.P2PPolicyHybrid, 6, 8, false, nil); err != nil {
				t.Fatal(err)
			}
			c.mustJoin(false, 0, 1, 2, 3, 4)
			ask := func() (reasons []string) {
				before := len(c.bus.snapshot())
				frame.Type, frame.RoomID, frame.CallID, frame.SessionHash = ClientFrameCallMedia, c.room, c.GetState(c.room).CallID, c.people[0].SessionHash
				c.HandleClientFrame(context.Background(), c.people[0].UserID, false, frame)
				for _, ev := range c.bus.snapshot()[before:] {
					var got CallMigratePayload
					if ev.Type != EventCallMigrate || ev.UserID != c.people[0].UserID {
						continue
					}
					if err := json.Unmarshal(ev.Data, &got); err != nil {
						t.Fatal(err)
					}
					if (got.TargetMode == store.CallModeP2PMesh) == (got.LiveKitToken != "") {
						t.Fatalf("migration = %+v", got)
					}
					reasons = append(reasons, got.Reason)
				}
				return reasons
			}
			broken.Store(true)
			for range 2 {
				if got := ask(); len(got) == 0 || got[len(got)-1] != CallReasonVideoRefused || slices.Contains(got, "video_limit") || slices.Contains(got, "screen_share") {
					t.Fatalf("told %v; want only that the camera stays off", got)
				}
				state := c.GetState(c.room)
				if p := c.peer(0); state.Mode != store.CallModeP2PMesh || len(state.Peers) != 5 || p.Video || p.ScreenShare {
					t.Fatalf("after the failed move: %s, %+v", state.Mode, p)
				}
				session, err := c.st.Chat().GetActiveCallSession(context.Background(), routedOrg, c.room)
				if err != nil || session.Mode != store.CallModeP2PMesh || session.Epoch != state.Epoch {
					t.Fatalf("stored call = %+v, %v", session, err)
				}
			}
			// Signaling still works while the relay is down.
			relaysKinds(t, c.CallManager, c.bus, c.people[0].UserID, ClientFrame{RoomID: c.room, CallID: c.GetState(c.room).CallID, SessionHash: c.people[0].SessionHash, ToPeerID: c.peer(1).PeerID})
			broken.Store(false)
			if got := ask(); len(got) != 1 || got[0] == CallReasonVideoRefused || c.GetState(c.room).Mode != store.CallModeSFULiveKit || !c.peer(0).Video && !c.peer(0).ScreenShare {
				t.Fatalf("with the relay back: %v, %s, %+v", got, c.GetState(c.room).Mode, c.peer(0))
			}
		})
	}
}

// failingRelay is a call of five members, without video, whose call server answers slowly and fails.
func failingRelay(t *testing.T) *limitedCall {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(10 * time.Millisecond)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	c := newLimitedCall(t, rtc.NewClient(srv.URL, "testkey", "testsecret1234567890"))
	if _, _, err := c.st.Chat().UpdateTenantPolicy(context.Background(), routedOrg, store.P2PPolicyHybrid, 6, 8, false, nil); err != nil {
		t.Fatal(err)
	}
	c.mustJoin(false, 0, 1, 2, 3, 4)
	return c
}

// refusals counts per person how often the server said that their video stays off.
func (c *limitedCall) refusals(events []Event) map[string]int {
	c.t.Helper()
	got := map[string]int{}
	for _, ev := range events {
		var notice CallMigratePayload
		if ev.Type != EventCallMigrate {
			continue
		}
		if err := json.Unmarshal(ev.Data, &notice); err != nil {
			c.t.Fatal(err)
		}
		if notice.Reason == CallReasonVideoRefused {
			got[ev.UserID]++
		}
	}
	return got
}

// When everybody asks for video while the call server fails, the call never goes on directly with
// anybody's video on, and everybody hears that theirs stays off.
func TestVideoOfManyWhenTheRelayFails(t *testing.T) {
	t.Parallel()
	c := failingRelay(t)
	before, on := len(c.bus.snapshot()), true
	var wg sync.WaitGroup
	for _, p := range c.people[:5] {
		wg.Go(func() {
			c.HandleClientFrame(context.Background(), p.UserID, false, ClientFrame{Type: ClientFrameCallMedia, RoomID: c.room, CallID: c.GetState(c.room).CallID, SessionHash: p.SessionHash, Video: &on})
		})
	}
	wg.Wait()
	events := c.bus.snapshot()[before:]
	for _, ev := range events {
		var state CallStatePayload
		if ev.Type != EventCallState {
			continue
		}
		if err := json.Unmarshal(ev.Data, &state); err != nil {
			t.Fatal(err)
		}
		if state.Mode == store.CallModeP2PMesh && slices.ContainsFunc(state.Peers, func(p CallPeerState) bool { return p.Video }) {
			t.Fatalf("a direct call of five with video: %+v", state.Peers)
		}
	}
	if state := c.GetState(c.room); state.Mode != store.CallModeP2PMesh || len(state.Peers) != 5 {
		t.Fatalf("after the failed moves: %s with %d people", state.Mode, len(state.Peers))
	}
	for i, p := range c.people[:5] {
		if got := c.refusals(events)[p.UserID]; got != 1 || c.peer(i).Video {
			t.Fatalf("person %d: refused %d times, %+v", i, got, c.peer(i))
		}
	}
}

// Before the call goes back to direct links, everybody's video is judged, not only that of the one
// who asked; and with another reason for the call server it does not go back.
func TestFailedMoveJudgesEverybody(t *testing.T) {
	t.Parallel()
	c := failingRelay(t)
	on := true
	ask := func(frame ClientFrame) map[string]int {
		before := len(c.bus.snapshot())
		frame.Type, frame.RoomID, frame.CallID, frame.SessionHash = ClientFrameCallMedia, c.room, c.GetState(c.room).CallID, c.people[0].SessionHash
		c.HandleClientFrame(context.Background(), c.people[0].UserID, false, frame)
		return c.refusals(c.bus.snapshot()[before:])
	}
	setScreen := func(who int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, p := range c.calls[c.room].peers {
			p.ScreenShare = p.UserID == c.people[who].UserID
		}
	}
	setScreen(1)
	refused := ask(ClientFrame{Video: &on})
	if state := c.GetState(c.room); state.Mode != store.CallModeP2PMesh || c.peer(0).Video || c.peer(1).ScreenShare || refused[c.people[0].UserID] != 1 || refused[c.people[1].UserID] != 1 || len(refused) != 2 {
		t.Fatalf("%s, %+v, %+v, refused %v", state.Mode, c.peer(0), c.peer(1), refused)
	}
	refused = ask(ClientFrame{Video: &on, ProtectIP: &on})
	if state := c.GetState(c.room); state.Mode != store.CallModeSFULiveKit || c.peer(0).Video || !c.peer(0).ProtectIP || refused[c.people[0].UserID] != 1 {
		t.Fatalf("a protected address: %s, %+v, refused %v", state.Mode, c.peer(0), refused)
	}
}

// Two people who join at the same moment never both take the last place.
func TestDirectCallLimitAtTheSameMoment(t *testing.T) {
	t.Parallel()
	c := newLimitedCall(t, nil)
	c.mustJoin(true, 0, 1, 2)
	errs := make([]error, 5)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = c.join(3+i, true)
		}()
	}
	wg.Wait()
	in := 0
	for _, err := range errs {
		if err == nil {
			in++
		} else if !errors.Is(err, ErrCallFull) {
			t.Fatal(err)
		}
	}
	if in != 1 || len(c.GetState(c.room).Peers) != 4 {
		t.Fatalf("%d of five got the last place; %d are in the call", in, len(c.GetState(c.room).Peers))
	}
}

// Who loses the connection has their place back for a minute, also when the call is full. Who
// leaves gives it up at once.
func TestLostPlaceInAFullCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, lose := range map[string]func(c *limitedCall, who int, fire func()){
		"connection": func(c *limitedCall, who int, fire func()) {
			c.HandleRoomDisconnect(c.people[who].UserID, c.room, c.people[who].SessionHash)
			c.mustBeFull(7, true) // still in the call
			fire()
		},
		"app": func(c *limitedCall, who int, _ func()) {
			if err := c.LeaveLostCall(ctx, c.room, c.people[who].UserID); err != nil {
				c.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newLimitedCall(t, nil)
			var expire func()
			c.routing.afterFunc = func(_ time.Duration, f func()) *time.Timer { expire = f; return time.NewTimer(time.Hour) }
			c.mustJoin(true, 0, 1, 2, 3)
			on := true

			lose(c, 3, func() { expire() })
			if c.peer(3) != nil {
				t.Fatal("still in the call")
			}
			c.mustBeFull(4, true)
			c.mustBeFull(4, false)
			c.mustJoin(true, 3)
			if !c.peer(3).Video {
				t.Fatal("came back without the camera that was on")
			}

			// Back for good: leaving now frees the place.
			lose(c, 3, func() { expire() })
			c.mustJoin(true, 3)
			if err := c.LeaveCall(ctx, c.room, c.people[3].UserID); err != nil {
				t.Fatal(err)
			}
			c.mustJoin(true, 4)

			// Leaving after the loss frees it as well.
			lose(c, 4, func() { expire() })
			if err := c.LeaveCall(ctx, c.room, c.people[4].UserID); err != nil {
				t.Fatal(err)
			}
			c.mustJoin(true, 5)

			// After the minute it is anyone's.
			lose(c, 5, func() { expire() })
			c.mu.Lock()
			place := c.calls[c.room].held[c.people[5].UserID]
			if left := time.Until(place.until); left < 30*time.Second || left > placeKept {
				t.Errorf("place kept for another %s", left)
			}
			place.until = time.Now()
			c.calls[c.room].held[c.people[5].UserID] = place
			c.mu.Unlock()
			c.mustJoin(true, 6)
			c.mustBeFull(5, true)

			// A kept place counts for the camera limit too, and brings no camera into a full call.
			c = newLimitedCall(t, nil)
			c.routing.afterFunc = func(_ time.Duration, f func()) *time.Timer { expire = f; return time.NewTimer(time.Hour) }
			c.mustJoin(false, 0, 1, 2, 5)
			if err := c.LeaveLostCall(ctx, c.room, c.people[5].UserID); err != nil {
				t.Fatal(err)
			}
			c.mustJoin(false, 3)
			if !c.media(0, ClientFrame{Video: &on}) {
				t.Fatal("a camera was let in while someone can still come back")
			}
			c.mustJoin(true, 5)
			if c.peer(5).Video {
				t.Fatal("came back with a camera into a call of five")
			}

			// The camera of someone who may come back counts, even as the only one.
			c = newLimitedCall(t, nil)
			c.mustJoin(false, 0, 1, 2)
			c.mustJoin(true, 5)
			if err := c.LeaveLostCall(ctx, c.room, c.people[5].UserID); err != nil {
				t.Fatal(err)
			}
			c.mustBeFull(3, false)
		})
	}
}
