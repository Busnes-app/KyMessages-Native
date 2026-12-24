package store

import (
	"context"
	"database/sql"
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
	if err := s.Agents().CreateAgent(ctx, &Agent{ID: "agt_mod", UserID: "bot_mod", Username: "agent-mod", OwnerUserID: "own", TokenHash: "h", TokenState: AgentTokenActive, CreatedBy: "admin", CreatedAt: time.Now()}); err != nil {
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

// On PostgreSQL the actor's account row is held from the role check until the member change
// commits: a demotion or suspension of the actor issued while a change is under way waits for
// it, so the role the change was allowed under is still the actor's when it lands. The test
// pauses each change after its check by holding a row its next write needs.
func TestModeratorRoleHeldUntilTheChangeCommits(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL row locks")
	}
	ctx := context.Background()
	opened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"own", "adm", "gone", "new"} {
		if err := s.Users().CreateUser(ctx, &User{ID: id, Username: id, Role: "user", Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	room := &Room{TenantID: DefaultTenantID, Kind: RoomKindChannel, Name: "held", CreatedBy: "own"}
	if err := chat.CreateRoom(ctx, room, []string{"own", "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := chat.AddRoomMember(ctx, &RoomMember{TenantID: DefaultTenantID, RoomID: room.ID, UserID: "adm", Role: RoomRoleAdmin}, "own"); err != nil {
		t.Fatal(err)
	}
	// waits reports whether q, run while a change is paused after its check, is still blocked
	// after a moment (it would otherwise commit at once).
	waits := func(q string, args ...any) (blocked bool, finish func()) {
		done := make(chan error, 1)
		go func() {
			_, err := s.db.ExecContext(ctx, q, args...)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return false, func() {}
		case <-time.After(300 * time.Millisecond):
			return true, func() {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	paused := func(change func() error, hold func(*sql.Tx)) (wait func() error, release func()) {
		pause, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		hold(pause)
		done := make(chan error, 1)
		go func() { done <- change() }()
		// The change has taken the room and checked its actor once it waits on the held row.
		deadline := time.Now().Add(10 * time.Second)
		for {
			var waiting int
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%room_members%'`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the change never reached its write")
			}
			time.Sleep(10 * time.Millisecond)
		}
		return func() error { return <-done }, func() { _ = pause.Rollback() }
	}

	// A removal paused after its check (the target's membership row is held): demoting the
	// actor waits, and the removal lands under the role it was checked with.
	wait, release := paused(func() error {
		_, err := chat.RemoveRoomMemberRetiringCalls(ctx, DefaultTenantID, room.ID, "adm", "gone")
		return err
	}, func(tx *sql.Tx) {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM room_members WHERE room_id = $1 AND user_id = $2 FOR UPDATE`, room.ID, "gone"); err != nil {
			t.Fatal(err)
		}
	})
	blocked, finish := waits(`UPDATE users SET status = 'suspended' WHERE id = $1`, "adm")
	release()
	if err := wait(); err != nil {
		t.Fatalf("removal: %v", err)
	}
	finish()
	if !blocked {
		t.Fatal("suspending the actor did not wait for the removal it was checked for")
	}
	if _, err := chat.GetRoomMember(ctx, DefaultTenantID, room.ID, "gone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed member still there: %v", err)
	}
	// Back to active, now an account admin too.
	if _, err := s.db.ExecContext(ctx, `UPDATE users SET status = 'active', role = 'admin' WHERE id = $1`, "adm"); err != nil {
		t.Fatal(err)
	}

	// An addition paused after its check (the same membership is being inserted, uncommitted,
	// elsewhere): demoting the actor's account waits likewise.
	wait, release = paused(func() error {
		return chat.AddRoomMember(ctx, &RoomMember{TenantID: DefaultTenantID, RoomID: room.ID, UserID: "new"}, "adm")
	}, func(tx *sql.Tx) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO room_members (tenant_id, room_id, user_id, role, joined_at) VALUES ($1, $2, $3, 'member', 1)`, DefaultTenantID, room.ID, "new"); err != nil {
			t.Fatal(err)
		}
	})
	blocked, finish = waits(`UPDATE users SET role = 'user' WHERE id = $1`, "adm")
	release()
	if err := wait(); err != nil {
		t.Fatalf("addition: %v", err)
	}
	finish()
	if !blocked {
		t.Fatal("demoting the actor did not wait for the addition it was checked for")
	}
	if _, err := chat.GetRoomMember(ctx, DefaultTenantID, room.ID, "new"); err != nil {
		t.Fatalf("added member missing: %v", err)
	}
}

// On SQLite a member change takes the writer lock before it reads the actor's role, so a
// demotion committed by another connection while the change starts is seen (the change waits
// for it, then refuses) instead of failing the change's write with a busy error.
func TestSQLiteModeratorChangeWaitsForADemotion(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "sqlite" {
		t.Skip("SQLite writer lock")
	}
	ctx := context.Background()
	opened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	chat := s.Chat()
	if _, err := chat.EnsureTenant(ctx, DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	for id, role := range map[string]string{"own": "user", "site": "admin", "gone": "user", "new": "user"} {
		if err := s.Users().CreateUser(ctx, &User{ID: id, Username: id, Role: role, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	room := &Room{TenantID: DefaultTenantID, Kind: RoomKindChannel, Name: "writer", CreatedBy: "own"}
	if err := chat.CreateRoom(ctx, room, []string{"own", "site", "gone"}); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", cfg.DSN+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	other.SetMaxOpenConns(1)
	for _, change := range []struct {
		name string
		run  func() error
	}{
		{"removal", func() error {
			_, err := chat.RemoveRoomMemberRetiringCalls(ctx, DefaultTenantID, room.ID, "site", "gone")
			return err
		}},
		{"addition", func() error {
			return chat.AddRoomMember(ctx, &RoomMember{TenantID: DefaultTenantID, RoomID: room.ID, UserID: "new"}, "site")
		}},
	} {
		if _, err := other.ExecContext(ctx, `UPDATE users SET role = 'admin' WHERE id = 'site'`); err != nil {
			t.Fatal(err)
		}
		conn, err := other.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE users SET role = 'user' WHERE id = 'site'`); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- change.run() }()
		time.Sleep(200 * time.Millisecond)
		if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		if err := <-done; !errors.Is(err, ErrNotRoomModerator) {
			t.Fatalf("%s by an account admin demoted meanwhile: %v, want ErrNotRoomModerator", change.name, err)
		}
	}
	for id, want := range map[string]bool{"gone": true, "new": false} {
		if _, err := chat.GetRoomMember(ctx, DefaultTenantID, room.ID, id); (err == nil) != want {
			t.Fatalf("%s a member: %v, want %v", id, err == nil, want)
		}
	}
}
