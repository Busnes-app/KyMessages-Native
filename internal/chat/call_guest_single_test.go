package chat

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A single-tenant SFU setup snapshots the call and its guests, pauses in CreateRoom, and an
// admin turns guests off meanwhile: the call rotates to a new room and the old one is
// deleted. The resumed setup must not leave the old room recreated, nor mint a token or send
// a migration for the removed guest, also when guests were allowed again before it resumed.
func TestSingleCallStaleSFUSetupAfterGuestRevocation(t *testing.T) {
	t.Parallel()
	const org = "org-a"
	yes := true
	cases := []struct {
		name    string
		hostSFU bool // the host's join creates the call on the relay
		trigger func(m *CallManager, room string) error
	}{
		{"force_escalate", false, func(m *CallManager, room string) error {
			_, err := m.ForceEscalate(context.Background(), room, "host", "manual")
			return err
		}},
		{"media_update", false, func(m *CallManager, room string) error {
			m.HandleClientFrame(context.Background(), "host", false, ClientFrame{Type: ClientFrameCallMedia, RoomID: room, ProtectIP: &yes})
			return nil
		}},
		{"host_join_creates_call", true, func(m *CallManager, room string) error {
			_, err := m.Join(context.Background(), JoinCallRequest{TenantID: org, RoomID: room, UserID: "host", DisplayName: "host", Audio: true, ProtectIP: true})
			return err
		}},
	}
	for i := range 2 * len(cases) {
		tc, reenabled := cases[i/2], i%2 == 1
		t.Run(fmt.Sprintf("%s/reenabled=%v", tc.name, reenabled), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			st := openChatTestStore(t)
			if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
				t.Fatal(err)
			}
			if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, org, true); err != nil {
				t.Fatal(err)
			}
			room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "standup", CreatedBy: "host"}
			if err := st.Chat().CreateRoom(ctx, room, []string{"host"}); err != nil {
				t.Fatal(err)
			}
			lk := newFakeLiveKit(t)
			bus := &captureBus{}
			m := NewCallManager(st.Chat(), NewHub(bus), lk.client, nil)

			// The first CreateRoom (the stale setup) pauses; later ones pass.
			var paused atomic.Bool
			var staleRoom string
			reached, release := make(chan struct{}), make(chan struct{})
			lk.gate = func(name string) {
				if paused.CompareAndSwap(false, true) {
					staleRoom = name
					close(reached)
					<-release
				}
			}

			guestReq := JoinCallRequest{TenantID: org, RoomID: room.ID, UserID: "guest", DisplayName: "guest", IsGuest: true, Audio: true, ProtectIP: tc.hostSFU}
			var guestToken string
			if !tc.hostSFU {
				if _, err := m.Join(ctx, JoinCallRequest{TenantID: org, RoomID: room.ID, UserID: "host", DisplayName: "host", Audio: true}); err != nil {
					t.Fatal(err)
				}
				if _, err := m.Join(ctx, guestReq); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- tc.trigger(m, room.ID) }()
			select {
			case <-reached:
			case <-time.After(5 * time.Second):
				t.Fatal("setup never reached CreateRoom")
			}
			if tc.hostSFU { // the guest joins the relay call the host is still setting up
				resp, err := m.Join(ctx, guestReq)
				if err != nil {
					t.Fatal(err)
				}
				guestToken = resp.LiveKitToken
			}

			if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, org, false); err != nil {
				t.Fatal(err)
			}
			if err := m.RevokeTenantGuests(ctx, org); err != nil {
				t.Fatal(err)
			}
			if reenabled {
				if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, org, true); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			if err := <-done; tc.hostSFU && !errors.Is(err, ErrCallSeatLost) {
				t.Fatalf("stale join = %v, want ErrCallSeatLost", err)
			} else if !tc.hostSFU && err != nil {
				t.Fatal(err)
			}

			if lk.live(staleRoom) {
				t.Fatalf("retired room %q was recreated and left live", staleRoom)
			}
			if guestToken != "" && lk.connect(t, guestToken) {
				t.Fatal("the removed guest's token reached a live room")
			}
			for _, ev := range bus.snapshot() {
				if ev.Type == EventCallMigrate && ev.UserID == "guest" {
					t.Fatalf("migration sent to the removed guest: %+v", ev)
				}
			}
			if cs, err := st.Chat().GetActiveCallSession(ctx, org, room.ID); err == nil && cs.LiveKitRoom == staleRoom {
				t.Fatalf("persisted call rolled back to the retired room %q", staleRoom)
			}
		})
	}
}

// sendMigrations takes a snapshot of targets; a guest removed since gets no migration.
func TestSendMigrationsSkipsPeersRemovedSinceSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const org = "org-a"
	st := openChatTestStore(t)
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, org, true); err != nil {
		t.Fatal(err)
	}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "standup", CreatedBy: "host"}
	if err := st.Chat().CreateRoom(ctx, room, []string{"host"}); err != nil {
		t.Fatal(err)
	}
	bus := &captureBus{}
	m := NewCallManager(st.Chat(), NewHub(bus), newFakeLiveKit(t).client, nil)
	for _, u := range []string{"host", "guest"} {
		if _, err := m.Join(ctx, JoinCallRequest{TenantID: org, RoomID: room.ID, UserID: u, DisplayName: u, IsGuest: u == "guest", Audio: true}); err != nil {
			t.Fatal(err)
		}
	}
	m.mu.Lock()
	session := m.calls[room.ID].session
	var targets []*callPeer
	for _, p := range m.calls[room.ID].peers {
		targets = append(targets, p)
	}
	m.mu.Unlock()
	if err := m.RevokeTenantGuests(ctx, org); err != nil {
		t.Fatal(err)
	}
	m.sendMigrations(ctx, room.ID, session, "test", nil, targets)
	var hostGot bool
	for _, ev := range bus.snapshot() {
		if ev.Type == EventCallMigrate {
			if ev.UserID == "guest" {
				t.Fatalf("migration sent to the removed guest: %+v", ev)
			}
			hostGot = hostGot || ev.UserID == "host"
		}
	}
	if !hostGot {
		t.Fatal("the host still in the call got no migration")
	}
}
