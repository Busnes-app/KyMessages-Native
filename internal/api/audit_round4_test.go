package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A plain member of a channel cannot list its guest links; the organizer can.
func TestGuestLinkListNeedsModeratorOrOrganizer(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	defer srv.CloseChat()
	_, owner := createChatTestUser(t, st, "list-owner", "listowner", "user")
	member, memberTok := createChatTestUser(t, st, "list-member", "listmember", "user")
	allowGuests(t, st, store.DefaultTenantID)
	channel := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", owner, map[string]any{
		"kind": store.RoomKindChannel, "name": "list", "member_ids": []string{member.ID},
	}, nil))
	issueChannelLink(t, srv, channel, owner)
	path := "/api/v1/rooms/" + channel + "/meeting/guest-links"
	if r := doBearerJSON(t, srv, http.MethodGet, path, memberTok, nil, nil); r.Code != http.StatusForbidden {
		t.Fatalf("plain member list: got %d, want 403", r.Code)
	}
	if r := doBearerJSON(t, srv, http.MethodGet, path, owner, nil, nil); r.Code != http.StatusOK {
		t.Fatalf("organizer list: got %d, want 200", r.Code)
	}
}

// A bot admin is no moderator: a human takes over when the last human moderator leaves or
// stops being active, and the meeting keeps an organizer.
func TestBotAdminDoesNotBlockMeetingSuccession(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"departure", "suspension"} {
		t.Run(name, func(t *testing.T) {
			srv, st, _ := setupTestServer(t)
			defer srv.CloseChat()
			ctx := t.Context()
			alice, aliceTok := createChatTestUser(t, st, "succ-alice", "succalice", "user")
			dave, daveTok := createChatTestUser(t, st, "succ-dave", "succdave", "user")
			allowGuests(t, st, store.DefaultTenantID)
			createChatTestBot(t, st, "succ-bot", "succbot", dave.ID)
			channel := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", aliceTok, map[string]any{
				"kind": store.RoomKindChannel, "name": "succession", "member_ids": []string{dave.ID},
			}, nil))
			derived := issueChannelLink(t, srv, channel, aliceTok)
			issueChannelLink(t, srv, channel, daveTok)
			for _, room := range []string{channel, derived} { // a bot joins the source channel first
				if err := st.Chat().AddRoomMember(ctx, &store.RoomMember{TenantID: store.DefaultTenantID, RoomID: room, UserID: "succ-bot", Role: store.RoomRoleAdmin}, ""); err != nil {
					t.Fatal(err)
				}
			}
			if name == "departure" {
				if r := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+channel+"/members/"+alice.ID, aliceTok, nil, nil); r.Code != http.StatusOK {
					t.Fatalf("leave: %d", r.Code)
				}
			} else {
				alice.Status = "suspended"
				if err := st.Users().UpdateUser(ctx, alice); err != nil {
					t.Fatal(err)
				}
				issueChannelLink(t, srv, channel, daveTok)
			}
			if m, err := st.Chat().GetRoomMember(ctx, store.DefaultTenantID, derived, dave.ID); err != nil || m.Role != store.RoomRoleOwner {
				t.Fatalf("dave in meeting room: %+v, %v; want owner", m, err)
			}
			if name == "departure" {
				if meeting, _, _, err := st.Chat().GetMeeting(ctx, store.DefaultTenantID, "chmtg_"+channel); err != nil || meeting.OrganizerSub != dave.ID {
					t.Fatalf("organizer = %+v, %v; want %s", meeting, err, dave.ID)
				}
			}
		})
	}
}

// grantHook runs before the store grants a guest link, as a removal committed after the
// handler's own membership check would.
type grantHook struct {
	store.ChatStore
	before func()
}

func (s grantHook) EnsureChannelMeetingGuest(ctx context.Context, p store.ChannelMeetingGuestParams) (*store.ChannelMeetingGuestResult, error) {
	s.before()
	return s.ChatStore.EnsureChannelMeetingGuest(ctx, p)
}

func (s grantHook) CreateMeetingGuestCapped(ctx context.Context, g *store.MeetingGuest, maxActive int, grantor string) error {
	s.before()
	return s.ChatStore.CreateMeetingGuestCapped(ctx, g, maxActive, grantor)
}

// A member removed between the handler's check and the grant mints no link, for a channel's
// first link and for a later link on its guest meeting room.
func TestRemovedMemberMintsNoGuestLink(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	defer srv.CloseChat()
	_, owner := createChatTestUser(t, st, "grant-owner", "grantowner", "user")
	member, memberTok := createChatTestUser(t, st, "grant-member", "grantmember", "user")
	other, otherTok := createChatTestUser(t, st, "grant-other", "grantother", "user")
	allowGuests(t, st, store.DefaultTenantID)
	_ = other
	var armed atomic.Pointer[func()]
	interleaved := api.NewServer(cfg, memberInsertStore{st, grantHook{st.Chat(), func() {
		if f := armed.Swap(nil); f != nil {
			(*f)()
		}
	}}})
	t.Cleanup(interleaved.Close)
	defer interleaved.CloseChat()
	remove := func(channel string) *func() {
		f := func() {
			if r := doBearerJSON(t, srv, http.MethodDelete, "/api/v1/rooms/"+channel+"/members/"+member.ID, owner, nil, nil); r.Code != http.StatusOK {
				t.Fatalf("remove member: %d", r.Code)
			}
		}
		return &f
	}
	links := func(channel string) int {
		_, _, guests, err := st.Chat().GetMeeting(t.Context(), store.DefaultTenantID, "chmtg_"+channel)
		if err != nil {
			return 0
		}
		return len(guests)
	}
	newChannel := func(name string) string {
		return roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", owner, map[string]any{
			"kind": store.RoomKindChannel, "name": name, "member_ids": []string{member.ID, other.ID},
		}, nil))
	}

	first := newChannel("first-link")
	armed.Store(remove(first))
	if r := doBearerJSON(t, interleaved, http.MethodPost, "/api/v1/rooms/"+first+"/meeting/guest-link", memberTok, nil, nil); r.Code != http.StatusNotFound {
		t.Fatalf("first link by removed member: got %d, want 404", r.Code)
	}
	if n := links(first); n != 0 {
		t.Fatalf("%d guest links after a refused first link", n)
	}

	second := newChannel("later-link")
	derived := issueChannelLink(t, srv, second, otherTok)
	issueChannelLink(t, srv, second, memberTok)
	armed.Store(remove(second))
	if r := doBearerJSON(t, interleaved, http.MethodPost, "/api/v1/rooms/"+derived+"/meeting/guest-link", memberTok, nil, nil); r.Code != http.StatusNotFound {
		t.Fatalf("later link by removed member: got %d, want 404", r.Code)
	}
	if n := links(second); n != 2 {
		t.Fatalf("%d guest links, want the 2 issued before the removal", n)
	}
}

// afterMemberCheck runs a function once a handler has read the caller's membership.
type afterMemberCheck struct {
	store.ChatStore
	after func()
}

func (s afterMemberCheck) GetRoomMember(ctx context.Context, tenantID, roomID, userID string) (*store.RoomMember, error) {
	m, err := s.ChatStore.GetRoomMember(ctx, tenantID, roomID, userID)
	s.after()
	return m, err
}

// A member removed after the handler's check cannot admit a guest, on either lobby.
func TestRemovedMemberCannotAdmitGuest(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		name := "single"
		if multi {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			var armed atomic.Pointer[func()]
			hook := func() {
				if f := armed.Swap(nil); f != nil {
					(*f)()
				}
			}
			var srv, base http.Handler
			var hostTok, hostID, roomID, token string
			if multi {
				a, _, st, _ := newReplicasWithStore(t, func(s store.Store) store.Store {
					return memberInsertStore{s, afterMemberCheck{s.Chat(), hook}}
				}, withKyCalendar)
				host, tok := createOrgUser(t, st, "adm-host", "admhost", "user", replicaOrgA)
				allowGuests(t, st, replicaOrgA)
				m := putMeeting(t, a, "adm", replicaOrgA, host.SSOSubject)
				srv, base, hostTok, hostID, roomID, token = a, a, tok, host.ID, m.roomID, m.token
			} else {
				s, st, cfg := setupTestServer(t)
				defer s.CloseChat()
				host, tok := createChatTestUser(t, st, "adm-host", "admhost", "user")
				allowGuests(t, st, store.DefaultTenantID)
				r := doBearerJSON(t, s, http.MethodPost, "/api/v1/meetings", tok, nil, nil)
				var m struct {
					Room     store.Room `json:"room"`
					GuestURL string     `json:"guest_url"`
				}
				decodeBody(t, r.Body.Bytes(), &m)
				_, invite, _ := strings.Cut(m.GuestURL, "/meet/")
				// The lobby lives in memory per server, so the guest knocks on the hooked one.
				interleaved := api.NewServer(cfg, memberInsertStore{st, afterMemberCheck{st.Chat(), hook}})
				t.Cleanup(interleaved.Close)
				defer interleaved.CloseChat()
				srv, base, hostTok, hostID, roomID, token = interleaved, s, tok, host.ID, m.Room.ID, invite
			}
			room := "/api/v1/rooms/" + roomID
			gid, secret := guestKnock(t, srv, token)
			remove := func() {
				if r := doBearerJSON(t, base, http.MethodDelete, room+"/members/"+hostID, hostTok, nil, nil); r.Code != http.StatusOK {
					t.Fatalf("host leaves: %d", r.Code)
				}
			}
			armed.Store(&remove)
			if r := doBearerJSON(t, srv, http.MethodPost, room+"/lobby/"+gid+"/admit", hostTok, nil, nil); r.Code != http.StatusNotFound {
				t.Fatalf("admit by removed member: got %d, want 404: %s", r.Code, r.Body.String())
			}
			if guestMessages(srv, token, secret) == http.StatusOK {
				t.Fatal("guest admitted by a removed member")
			}
		})
	}
}

// With the SFU down, rolling a channel's guest window cannot return a link until the old
// guests' media is retired, and every later attempt retries that cleanup.
func TestChannelRolloverWaitsForMediaCleanup(t *testing.T) {
	t.Parallel()
	var unavailable atomic.Bool
	unavailable.Store(true)
	sfu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer sfu.Close()
	a, b, st, _ := newReplicas(t, withKyCalendar, func(c *config.Config) {
		c.RTC.LiveKitURL = sfu.URL
		c.RTC.LiveKitAPIKey = "test"
		c.RTC.LiveKitAPISecret = "test-secret"
	})
	host, token := createOrgUser(t, st, "roll-host", "rollhost", "user", replicaOrgA)
	allowGuests(t, st, replicaOrgA)
	channel := roomOf(t, doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms", token, map[string]any{"kind": store.RoomKindChannel, "name": "roll"}, nil))
	link := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+channel+"/meeting/guest-link", token, nil, nil)
	var issued struct {
		GuestURL  string `json:"guest_url"`
		GuestKey  string `json:"guest_key"`
		MeetingID string `json:"meeting_id"`
		RoomID    string `json:"room_id"`
	}
	decodeBody(t, link.Body.Bytes(), &issued)
	_, invite, _ := strings.Cut(issued.GuestURL, "/meet/")
	gid, _ := guestKnock(t, a, invite)
	if r := doBearerJSON(t, a, http.MethodPost, "/api/v1/rooms/"+issued.RoomID+"/lobby/"+gid+"/admit", token, nil, nil); r.Code != http.StatusOK {
		t.Fatalf("admit: %d", r.Code)
	}
	ctx := t.Context()
	lease, err := st.Chat().AcquireCallRoom(ctx, replicaOrgA, issued.RoomID, "owner", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	call := &store.CallSession{ID: "roll-call", TenantID: replicaOrgA, RoomID: issued.RoomID, Mode: store.CallModeSFULiveKit,
		Epoch: 1, LiveKitRoom: "retired", StartedBy: host.ID, OwnerID: lease.Holder, OwnerGeneration: lease.Generation}
	if err := st.Chat().CreateOwnedCallSession(ctx, call, store.CallSeat{UserID: gid, PeerID: "peer", Guest: true}); err != nil {
		t.Fatal(err)
	}
	// End the window; the next link starts a new one and retires the old guests.
	if _, err := st.Chat().UpsertMeeting(ctx, store.UpsertMeetingParams{
		ID: issued.MeetingID, TenantID: replicaOrgA, OrganizerID: host.ID, OrganizerSub: host.ID,
		MemberUserIDs: []string{host.ID}, KeepGuestKeys: map[string]struct{}{issued.GuestKey: {}},
		Windows: []store.MeetingWindow{{StartsAt: 1, EndsAt: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/rooms/" + channel + "/meeting/guest-link"
	for _, srv := range []http.Handler{a, b} {
		if r := doBearerJSON(t, srv, http.MethodPost, path, token, nil, nil); r.Code != http.StatusServiceUnavailable {
			t.Fatalf("rollover with pending cleanup: got %d, want 503: %s", r.Code, r.Body.String())
		}
	}
	// Retries during the outage must not each insert a link and use up the active-link cap.
	for range 3 {
		if r := doBearerJSON(t, a, http.MethodPost, path, token, nil, nil); r.Code != http.StatusServiceUnavailable {
			t.Fatalf("retry during outage: got %d, want 503", r.Code)
		}
	}
	_, _, guests, err := st.Chat().GetMeeting(ctx, replicaOrgA, issued.MeetingID)
	if err != nil {
		t.Fatal(err)
	}
	active := 0
	for _, g := range guests {
		if g.RevokedAt == nil {
			active++
		}
	}
	if active > 1 {
		t.Fatalf("outage retries left %d active links, want at most 1", active)
	}
	unavailable.Store(false)
	if r := doBearerJSON(t, b, http.MethodPost, path, token, nil, nil); r.Code != http.StatusCreated {
		t.Fatalf("retry after cleanup: got %d, want 201: %s", r.Code, r.Body.String())
	}
	if pending, err := st.Chat().PendingCallEvictions(ctx, replicaOrgA, gid, 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending after retry: %v (%v)", pending, err)
	}
}
