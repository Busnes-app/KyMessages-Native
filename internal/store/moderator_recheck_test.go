package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A member change by someone else commits only while that actor still moderates the room, read
// under the room's lock: a room owner or admin, or an account admin, active and a current member.
func TestMemberChangesRecheckTheActorUnderTheRoomLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	users := map[string]string{"own": "user", "site": "admin", "adm": "user", "t1": "user", "t2": "user", "t3": "user", "t4": "user"}
	for id, role := range users {
		if err := s.Users().CreateUser(ctx, &User{ID: id, Username: id, Role: role, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Users().CreateUser(ctx, &User{ID: "bot_mod", Username: "agent-mod", Role: "bot", Status: "active", SSOProvider: "bot"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Agents().CreateAgent(ctx, &Agent{ID: "agt_mod", UserID: "bot_mod", Username: "agent-mod", OwnerUserID: "own", TokenHash: "h", TokenState: AgentTokenActive, CreatedBy: "own", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	room := &Room{TenantID: DefaultTenantID, Kind: RoomKindChannel, Name: "recheck", CreatedBy: "own"}
	if err := chat.CreateRoom(ctx, room, []string{"own", "site", "t1", "t2", "t3"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"adm", "bot_mod"} {
		if err := chat.AddRoomMember(ctx, &RoomMember{TenantID: DefaultTenantID, RoomID: room.ID, UserID: id, Role: RoomRoleAdmin}, "own"); err != nil {
			t.Fatal(err)
		}
	}
	member := func(id string) bool {
		_, err := chat.GetRoomMember(ctx, DefaultTenantID, room.ID, id)
		return err == nil
	}
	remove := func(actor, target string) error {
		_, err := chat.RemoveRoomMemberRetiringCalls(ctx, DefaultTenantID, room.ID, actor, target)
		return err
	}
	set := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, s.rebind(q), args...); err != nil {
			t.Fatal(err)
		}
	}

	// An account admin who is a plain member of the room moderates it; once no longer an account
	// admin, it does not.
	if err := remove("site", "t1"); err != nil || member("t1") {
		t.Fatalf("account admin's removal: %v, still a member %v", err, member("t1"))
	}
	set(`UPDATE users SET role = 'user' WHERE id = ?`, "site")
	if err := remove("site", "t2"); !errors.Is(err, ErrNotRoomModerator) || !member("t2") {
		t.Fatalf("former account admin's removal: %v, still a member %v", err, member("t2"))
	}
	// A bot the room made admin moderates it (its owner is a member).
	if err := remove("bot_mod", "t2"); err != nil || member("t2") {
		t.Fatalf("bot admin's removal: %v, still a member %v", err, member("t2"))
	}
	// A room admin no longer active, or no longer an admin, neither removes nor adds anyone.
	set(`UPDATE users SET status = 'suspended' WHERE id = ?`, "adm")
	if err := remove("adm", "t3"); !errors.Is(err, ErrNotRoomModerator) || !member("t3") {
		t.Fatalf("suspended admin's removal: %v, still a member %v", err, member("t3"))
	}
	set(`UPDATE users SET status = 'active' WHERE id = ?`, "adm")
	set(`UPDATE room_members SET role = ? WHERE room_id = ? AND user_id = ?`, RoomRoleMember, room.ID, "adm")
	if err := remove("adm", "t3"); !errors.Is(err, ErrNotRoomModerator) || !member("t3") {
		t.Fatalf("demoted admin's removal: %v, still a member %v", err, member("t3"))
	}
	err = chat.AddRoomMember(ctx, &RoomMember{TenantID: DefaultTenantID, RoomID: room.ID, UserID: "t4", Role: RoomRoleAdmin}, "adm")
	if !errors.Is(err, ErrNotRoomModerator) || member("t4") {
		t.Fatalf("demoted admin's addition: %v, a member %v", err, member("t4"))
	}
	// Nor does a removal name no actor; additions without one (system changes) still go through.
	if err := remove("", "t3"); !errors.Is(err, ErrNotRoomModerator) || !member("t3") {
		t.Fatalf("removal with no actor: %v, still a member %v", err, member("t3"))
	}
	if err := chat.AddRoomMember(ctx, &RoomMember{TenantID: DefaultTenantID, RoomID: room.ID, UserID: "t4"}, ""); err != nil {
		t.Fatal(err)
	}
	// The owner still moderates, and a self-leave needs no moderator.
	if err := remove("own", "t3"); err != nil || member("t3") {
		t.Fatalf("owner's removal: %v, still a member %v", err, member("t3"))
	}
	if _, err := chat.RemoveRoomMemberWithBots(ctx, DefaultTenantID, room.ID, "adm"); err != nil || member("adm") {
		t.Fatalf("self-leave: %v, still a member %v", err, member("adm"))
	}
}
