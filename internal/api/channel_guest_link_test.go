package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A guest link of a channel opens a meeting room of its own. The page of whoever makes it is told of
// that room, and its socket gets what happens there: without it nobody sees the guest knock.
func TestChannelGuestLinkTellsItsCreatorOfTheRoom(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	startChatBus(t, srv)
	defer srv.CloseChat()
	first, firstToken := createChatTestUser(t, st, "link-first", "linkfirst", "user")
	next, nextToken := createChatTestUser(t, st, "link-next", "linknext", "user")
	allowGuests(t, st, store.DefaultTenantID)
	channel := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", firstToken, map[string]any{
		"kind": store.RoomKindChannel, "name": "lobby", "member_ids": []string{next.ID},
	}, nil))
	server := httptest.NewServer(srv)
	defer server.Close()
	dial := func(token string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"/api/v1/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		if ev := readWSEvent(t, conn); ev.Type != chat.EventHello {
			t.Fatalf("hello: %+v", ev)
		}
		return conn
	}
	// The next event of a kind; others (presence and the like) may come before it.
	await := func(conn *websocket.Conn, kind string) chat.Event {
		t.Helper()
		for {
			if ev := readWSEvent(t, conn); ev.Type == kind {
				return ev
			}
		}
	}
	link := func(token string) (room, guest string) {
		t.Helper()
		r := doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms/"+channel+"/meeting/guest-link", token, map[string]any{}, nil)
		var out struct {
			RoomID    string `json:"room_id"`
			GuestPath string `json:"guest_path"`
		}
		if r.Code != http.StatusCreated || json.Unmarshal(r.Body.Bytes(), &out) != nil {
			t.Fatalf("guest link: %d %s", r.Code, r.Body.String())
		}
		return out.RoomID, strings.TrimPrefix(out.GuestPath, "/meet/")
	}

	for _, who := range []struct{ id, token, role string }{{first.ID, firstToken, store.RoomRoleOwner}, {next.ID, nextToken, store.RoomRoleMember}} {
		conn := dial(who.token)
		room, guest := link(who.token)
		ev := await(conn, chat.EventRoomMember)
		var member chat.RoomMemberDelta
		if err := json.Unmarshal(ev.Data, &member); err != nil {
			t.Fatal(err)
		}
		if ev.RoomID != room || member != (chat.RoomMemberDelta{Action: "added", UserID: who.id, Role: who.role}) {
			t.Fatalf("announced %s %+v, want room %s and %s as %s", ev.RoomID, member, room, who.id, who.role)
		}
		guestKnock(t, srv, guest)
		if ev := await(conn, chat.EventLobbyKnock); ev.RoomID != room {
			t.Fatalf("knock in %s, want %s", ev.RoomID, room)
		}
		// Another link by a member of the room is no news.
		link(who.token)
		if _, second := link(who.token); second != "" {
			guestKnock(t, srv, second)
		}
		for {
			ev := readWSEvent(t, conn)
			if ev.Type == chat.EventRoomMember {
				t.Fatalf("announced again: %+v", ev)
			}
			if ev.Type == chat.EventLobbyKnock {
				break
			}
		}
		_ = conn.CloseNow()
	}
}
