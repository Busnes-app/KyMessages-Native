package api_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// beforeMemberChange runs before right before a member is added or removed by someone else,
// after every HTTP check the handler makes.
type beforeMemberChange struct {
	store.ChatStore
	before func()
}

func (s beforeMemberChange) AddRoomMember(ctx context.Context, member *store.RoomMember, actorID string) error {
	s.before()
	return s.ChatStore.AddRoomMember(ctx, member, actorID)
}

func (s beforeMemberChange) RemoveRoomMemberRetiringCalls(ctx context.Context, tenantID, roomID, actorID, userID string) ([]store.RoomDeparture, error) {
	s.before()
	return s.ChatStore.RemoveRoomMemberRetiringCalls(ctx, tenantID, roomID, actorID, userID)
}

// A room admin removed from the room after the handler checked their role, but before the change
// commits, neither removes nor adds anyone: the store rechecks the role under the room's lock.
func TestDemotedModeratorChangesNoMembership(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	defer srv.CloseChat()
	_, ownerTok := createChatTestUser(t, st, "u_mrc_owner", "mrcowner", "user")
	adm, admTok := createChatTestUser(t, st, "u_mrc_admin", "mrcadmin", "user")
	target, _ := createChatTestUser(t, st, "u_mrc_target", "mrctarget", "user")
	extra, _ := createChatTestUser(t, st, "u_mrc_extra", "mrcextra", "user")
	room := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", ownerTok, map[string]any{
		"kind": store.RoomKindChannel, "name": "recheck", "member_ids": []string{target.ID},
	}, nil))
	members := "/api/v1/rooms/" + room + "/members"
	promote := func() {
		t.Helper()
		if r := doBearerJSON(t, srv, http.MethodPost, members, ownerTok, map[string]string{"user_id": adm.ID, "role": store.RoomRoleAdmin}, nil); r.Code != http.StatusCreated {
			t.Fatalf("add admin: %d %s", r.Code, r.Body)
		}
	}
	demote := func() {
		if r := doBearerJSON(t, srv, http.MethodDelete, members+"/"+adm.ID, ownerTok, nil, nil); r.Code != http.StatusOK {
			t.Errorf("remove admin: %d %s", r.Code, r.Body)
		}
	}
	interleaved := api.NewServer(cfg, memberInsertStore{st, beforeMemberChange{st.Chat(), demote}})
	t.Cleanup(interleaved.Close)
	defer interleaved.CloseChat()

	promote()
	if r := doBearerJSON(t, interleaved, http.MethodDelete, members+"/"+target.ID, admTok, nil, nil); r.Code != http.StatusForbidden {
		t.Errorf("removal by a demoted admin: got %d, want 403", r.Code)
	}
	if _, err := st.Chat().GetRoomMember(t.Context(), store.DefaultTenantID, room, target.ID); err != nil {
		t.Errorf("the target lost the membership: %v", err)
	}

	promote()
	if r := doBearerJSON(t, interleaved, http.MethodPost, members, admTok, map[string]string{"user_id": extra.ID, "role": store.RoomRoleAdmin}, nil); r.Code != http.StatusForbidden {
		t.Errorf("addition by a demoted admin: got %d, want 403", r.Code)
	}
	if _, err := st.Chat().GetRoomMember(t.Context(), store.DefaultTenantID, room, extra.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the demoted admin added a member: %v", err)
	}

	// Still a moderator when the change commits: it goes through.
	promote()
	if r := doBearerJSON(t, srv, http.MethodDelete, members+"/"+target.ID, admTok, nil, nil); r.Code != http.StatusOK {
		t.Errorf("removal by an admin: got %d, want 200", r.Code)
	}
}
