package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// beforeMeetingChange runs before right before the store ends a meeting or its links, after
// every check the handler makes.
type beforeMeetingChange struct {
	store.ChatStore
	before func()
}

func (s beforeMeetingChange) RevokeMeetingGuest(ctx context.Context, tenantID, meetingID, guestKey string, actor store.MeetingActor) ([]string, error) {
	s.before()
	return s.ChatStore.RevokeMeetingGuest(ctx, tenantID, meetingID, guestKey, actor)
}

func (s beforeMeetingChange) RevokeAllMeetingGuests(ctx context.Context, tenantID, meetingID string, actor store.MeetingActor) ([]string, []string, error) {
	s.before()
	return s.ChatStore.RevokeAllMeetingGuests(ctx, tenantID, meetingID, actor)
}

func (s beforeMeetingChange) CloseMeetingAs(ctx context.Context, tenantID, meetingID string, actor store.MeetingActor) (*store.Meeting, error) {
	s.before()
	return s.ChatStore.CloseMeetingAs(ctx, tenantID, meetingID, actor)
}

// admissionStore runs before right before an admission takes the room's lock, and counts what the
// event hub reads from the database while the lock is held.
type admissionStore struct {
	store.ChatStore
	before func()
	held   *atomic.Bool
	reads  *atomic.Int32
}

func (s admissionStore) WithRoomMember(ctx context.Context, tenantID, roomID, userID string, fn func(int64) error) error {
	s.before()
	return s.ChatStore.WithRoomMember(ctx, tenantID, roomID, userID, func(lastSeq int64) error {
		s.held.Store(true)
		defer s.held.Store(false)
		return fn(lastSeq)
	})
}

func (s admissionStore) GetRoomMembershipGen(ctx context.Context, roomID string) (int64, error) {
	if s.held.Load() {
		s.reads.Add(1)
	}
	return s.ChatStore.GetRoomMembershipGen(ctx, roomID)
}

// A room admin who leaves the room after the handler's check, but before the change commits, ends
// neither the meeting nor its links.
func TestFormerModeratorEndsNoMeeting(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	defer srv.CloseChat()
	_, ownerTok := createChatTestUser(t, st, "u_fme_owner", "fmeowner", "user")
	adm, admTok := createChatTestUser(t, st, "u_fme_admin", "fmeadmin", "user")
	allowGuests(t, st, store.DefaultTenantID)
	channel := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", ownerTok, map[string]any{"kind": store.RoomKindChannel, "name": "former"}, nil))
	members := "/api/v1/rooms/" + channel + "/members"
	issueChannelLink(t, srv, channel, ownerTok)
	_, _, links, err := st.Chat().GetMeeting(t.Context(), store.DefaultTenantID, "chmtg_"+channel)
	if err != nil || len(links) != 1 {
		t.Fatalf("links %+v, %v", links, err)
	}
	interleaved := api.NewServer(cfg, memberInsertStore{st, beforeMeetingChange{st.Chat(), func() {
		if r := doBearerJSON(t, srv, http.MethodDelete, members+"/"+adm.ID, ownerTok, nil, nil); r.Code != http.StatusOK {
			t.Errorf("remove admin: %d %s", r.Code, r.Body)
		}
	}}})
	t.Cleanup(interleaved.Close)
	defer interleaved.CloseChat()
	for _, c := range []struct{ method, path string }{
		{http.MethodDelete, "/meeting/guest-links/" + links[0].GuestKey},
		{http.MethodDelete, "/meeting/guest-link"},
		{http.MethodPost, "/meeting/close"},
	} {
		if r := doBearerJSON(t, srv, http.MethodPost, members, ownerTok, map[string]string{"user_id": adm.ID, "role": store.RoomRoleAdmin}, nil); r.Code != http.StatusCreated {
			t.Fatalf("add admin: %d %s", r.Code, r.Body)
		}
		if r := doBearerJSON(t, interleaved, c.method, "/api/v1/rooms/"+channel+c.path, admTok, nil, nil); r.Code != http.StatusForbidden {
			t.Errorf("%s by a former admin: got %d, want 403: %s", c.path, r.Code, r.Body)
		}
		m, _, links, err := st.Chat().GetMeeting(t.Context(), store.DefaultTenantID, "chmtg_"+channel)
		if err != nil || m.ClosedAt != nil || len(links) != 1 || links[0].RevokedAt != nil {
			t.Fatalf("%s changed the meeting: %+v %+v %v", c.path, m, links, err)
		}
	}
	// Still an admin when the change commits: it goes through.
	if r := doBearerJSON(t, srv, http.MethodPost, members, ownerTok, map[string]string{"user_id": adm.ID, "role": store.RoomRoleAdmin}, nil); r.Code != http.StatusCreated {
		t.Fatalf("add admin: %d", r.Code)
	}
	if r := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+channel+"/meeting/close", admTok, nil, nil); r.Code != http.StatusOK {
		t.Fatalf("close by an admin: %d %s", r.Code, r.Body)
	}
}

// Single mode: a message stored just before the admission commits stays above the guest's reach,
// and the notices of the admission, which read the database, go out after the lock.
func TestMessageBesideAnAdmissionStaysHidden(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	defer srv.CloseChat()
	host, hostTok := createChatTestUser(t, st, "u_mba_host", "mbahost", "user")
	allowGuests(t, st, store.DefaultTenantID)
	var m struct {
		Room     store.Room `json:"room"`
		GuestURL string     `json:"guest_url"`
	}
	decodeBody(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/meetings", hostTok, nil, nil).Body.Bytes(), &m)
	_, invite, _ := strings.Cut(m.GuestURL, "/meet/")
	room := "/api/v1/rooms/" + m.Room.ID
	say := func() (id string) {
		t.Helper()
		m, _, err := st.Chat().CreateMessage(t.Context(), store.CreateMessageParams{TenantID: store.DefaultTenantID, RoomID: m.Room.ID, SenderID: host.ID, SenderName: "host", Body: "text", Encoding: store.MessageEncodingPlainV1})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	var held atomic.Bool
	var reads atomic.Int32
	interleaved := api.NewServer(cfg, memberInsertStore{st, admissionStore{st.Chat(), func() { say() }, &held, &reads}})
	t.Cleanup(interleaved.Close)
	defer interleaved.CloseChat()
	guestID, secret := guestKnock(t, interleaved, invite)
	if r := doBearerJSON(t, interleaved, http.MethodPost, room+"/lobby/"+guestID+"/admit", hostTok, nil, nil); r.Code != http.StatusOK {
		t.Fatalf("admit: %d %s", r.Code, r.Body)
	}
	if n := reads.Load(); n != 0 {
		t.Errorf("%d database reads of the event hub under the room's lock", n)
	}
	after := say()
	r := goldenWithCookie(interleaved, http.MethodGet, "/api/meet/"+invite+"/messages", &http.Cookie{Name: "ky_guest_session", Value: secret}, "")
	var got struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &got); err != nil || r.Code != http.StatusOK {
		t.Fatalf("guest messages: %d %v %s", r.Code, err, r.Body)
	}
	if len(got.Messages) != 1 || got.Messages[0].ID != after {
		t.Fatalf("the guest reads %+v, want only the message after the admission", got.Messages)
	}
}
