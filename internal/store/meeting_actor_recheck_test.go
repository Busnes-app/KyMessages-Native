package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

const meetingActorOrg = "00000000-0000-4000-8000-0000000000c1"

// meetingActorFixture is a channel with a guest meeting, one guest link and one admitted guest.
// "own" owns the channel, "adm" administers it and "org" organizes the meeting without a role.
type meetingActorFixture struct {
	s                      *SQLStore
	db                     config.DatabaseConfig
	channel, room, meeting string
}

func newMeetingActorFixture(t *testing.T) *meetingActorFixture {
	t.Helper()
	ctx := context.Background()
	db := testdb.Config(t)
	opened, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	f := &meetingActorFixture{s: opened.(*SQLStore), db: db, meeting: "mtg_actor"}
	chat := f.s.Chat()
	if _, err := chat.EnsureTenant(ctx, meetingActorOrg); err != nil {
		t.Fatal(err)
	}
	if _, _, err := chat.SetTenantAllowMeetingGuests(ctx, meetingActorOrg, true); err != nil {
		t.Fatal(err)
	}
	for id, role := range map[string]string{"own": "user", "adm": "user", "org": "user", "site": "admin", "plain": "user"} {
		if err := f.s.Users().CreateUser(ctx, &User{ID: id, Username: id, Role: role, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	channel := &Room{TenantID: meetingActorOrg, Kind: RoomKindChannel, Name: "actor", CreatedBy: "own"}
	if err := chat.CreateRoom(ctx, channel, []string{"own", "org", "site", "plain"}); err != nil {
		t.Fatal(err)
	}
	f.channel = channel.ID
	if err := chat.AddRoomMember(ctx, &RoomMember{TenantID: meetingActorOrg, RoomID: f.channel, UserID: "adm", Role: RoomRoleAdmin}, "own"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	res, err := chat.EnsureChannelMeetingGuest(ctx, ChannelMeetingGuestParams{SourceRoomID: f.channel, TenantID: meetingActorOrg, MeetingID: f.meeting, OrganizerID: "org", Title: "t",
		Guest: MeetingGuest{GuestKey: "key", TokenHash: "hash"}, Window: MeetingWindow{StartsAt: now - 1000, EndsAt: now + 600_000}, MaxActive: 5})
	if err != nil {
		t.Fatal(err)
	}
	f.room = res.Room.ID
	f.set(t, `INSERT INTO meeting_guest_sessions (secret_hash, guest_id, tenant_id, meeting_id, room_id, guest_key, invite_hash, display_name, status, knocked_at, seen_at, expires_at) VALUES ('s', 'visitor', ?, ?, ?, 'key', 'hash', 'Visitor', 'admitted', 1, 1, ?)`,
		meetingActorOrg, f.meeting, f.room, now+600_000)
	return f
}

func (f *meetingActorFixture) set(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.s.db.Exec(f.s.rebind(q), args...); err != nil {
		t.Fatal(err)
	}
}

// beside runs stmts in a transaction on another connection and leaves it open until commit.
func (f *meetingActorFixture) beside(t *testing.T, stmts ...string) (commit func()) {
	t.Helper()
	ctx := context.Background()
	db, begin := f.s.db, `BEGIN`
	if f.db.Driver == "sqlite" {
		other, err := sql.Open("sqlite", f.db.DSN+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = other.Close() })
		db, begin = other, `BEGIN IMMEDIATE`
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	run := func(q string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	run(begin)
	for _, q := range stmts {
		run(q)
	}
	return func() { t.Helper(); run(`COMMIT`) }
}

// untouched reports whether the meeting is open with its link and its guest.
func (f *meetingActorFixture) untouched(t *testing.T) bool {
	t.Helper()
	var n int
	if err := f.s.db.QueryRow(f.s.rebind(`SELECT COUNT(*) FROM meetings m
		JOIN meeting_guests g ON g.tenant_id = m.tenant_id AND g.meeting_id = m.id AND g.revoked_at IS NULL
		JOIN meeting_guest_sessions s ON s.tenant_id = m.tenant_id AND s.meeting_id = m.id
		JOIN rooms r ON r.id = m.room_id AND r.closed_at IS NULL
		WHERE m.id = ? AND m.closed_at IS NULL`), f.meeting).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

var meetingActorChanges = map[string]func(f *meetingActorFixture, a MeetingActor) error{
	"revoke one": func(f *meetingActorFixture, a MeetingActor) error {
		_, err := f.s.Chat().RevokeMeetingGuest(context.Background(), meetingActorOrg, f.meeting, "key", a)
		return err
	},
	"revoke all": func(f *meetingActorFixture, a MeetingActor) error {
		_, _, err := f.s.Chat().RevokeAllMeetingGuests(context.Background(), meetingActorOrg, f.meeting, a)
		return err
	},
	"close": func(f *meetingActorFixture, a MeetingActor) error {
		_, err := f.s.Chat().CloseMeetingAs(context.Background(), meetingActorOrg, f.meeting, a)
		return err
	},
}

// Ending a meeting or its guest links needs an active current member of the room acted from who
// moderates that room or organizes the meeting; anyone else changes nothing.
func TestMeetingChangesRecheckTheActor(t *testing.T) {
	t.Parallel()
	for name, change := range meetingActorChanges {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMeetingActorFixture(t)
			other := &Room{TenantID: meetingActorOrg, Kind: RoomKindChannel, Name: "other", CreatedBy: "plain"}
			if err := f.s.Chat().CreateRoom(context.Background(), other, []string{"plain"}); err != nil {
				t.Fatal(err)
			}
			role := func(id, role string) {
				f.set(t, `UPDATE room_members SET role = ? WHERE room_id = ? AND user_id = ?`, role, f.channel, id)
			}
			status := func(id, status string) { f.set(t, `UPDATE users SET status = ? WHERE id = ?`, status, id) }
			refused := func(what string, a MeetingActor) {
				t.Helper()
				if err := change(f, a); !errors.Is(err, ErrNotRoomModerator) || !f.untouched(t) {
					t.Fatalf("%s: %v, untouched %v; want ErrNotRoomModerator and no change", what, err, f.untouched(t))
				}
			}
			refused("no actor", MeetingActor{})
			refused("plain member", MeetingActor{f.channel, "plain"})
			refused("owner of another room", MeetingActor{other.ID, "plain"})
			status("adm", "suspended")
			refused("suspended room admin", MeetingActor{f.channel, "adm"})
			status("adm", "active")
			role("adm", RoomRoleMember)
			refused("demoted room admin", MeetingActor{f.channel, "adm"})
			f.set(t, `UPDATE users SET role = 'user' WHERE id = 'site'`)
			refused("former account admin", MeetingActor{f.channel, "site"})
			f.set(t, `UPDATE users SET role = 'bot' WHERE id = 'own'`)
			refused("bot", MeetingActor{f.channel, "own"})
			// Out of the channel, the organizer has no say from either room.
			if _, err := f.s.Chat().RemoveRoomMemberWithBots(context.Background(), meetingActorOrg, f.channel, "org"); err != nil {
				t.Fatal(err)
			}
			refused("organizer who left, from the channel", MeetingActor{f.channel, "org"})
			refused("organizer who left, from the meeting", MeetingActor{f.room, "org"})
		})
		for who, from := range map[string]string{"own": "channel", "adm": "channel", "site": "channel", "org": "channel", "org ": "meeting"} {
			t.Run(name+" by "+who+" from the "+from, func(t *testing.T) {
				t.Parallel()
				f := newMeetingActorFixture(t)
				a := MeetingActor{f.channel, strings.TrimSpace(who)}
				if from == "meeting" {
					a.RoomID = f.room
				}
				if err := change(f, a); err != nil || f.untouched(t) {
					t.Fatalf("%v, untouched %v; want the change", err, f.untouched(t))
				}
			})
		}
	}
}

// A demotion, removal or suspension under way when the change starts, on another connection, is
// waited for and then seen.
func TestMeetingChangeSeesAnActorLosingTheRoleBesideIt(t *testing.T) {
	t.Parallel()
	losses := map[string]string{
		"demoted":   `UPDATE room_members SET role = 'member' WHERE user_id = 'adm'`,
		"removed":   `DELETE FROM room_members WHERE user_id = 'adm'`,
		"suspended": `UPDATE users SET status = 'suspended' WHERE id = 'adm'`,
	}
	for name, change := range meetingActorChanges {
		for loss, q := range losses {
			t.Run(name+" "+loss, func(t *testing.T) {
				t.Parallel()
				f := newMeetingActorFixture(t)
				// The room first, as every membership change does.
				commit := f.beside(t, `UPDATE rooms SET id = id WHERE id = '`+f.channel+`'`, q)
				done := make(chan error, 1)
				go func() { done <- change(f, MeetingActor{f.channel, "adm"}) }()
				select {
				case err := <-done:
					t.Fatalf("the change did not wait: %v", err)
				case <-time.After(300 * time.Millisecond):
				}
				commit()
				if err := <-done; !errors.Is(err, ErrNotRoomModerator) {
					t.Fatalf("the change: %v, want ErrNotRoomModerator", err)
				}
				if !f.untouched(t) {
					t.Fatal("the meeting changed")
				}
			})
		}
	}
}

// On PostgreSQL a suspension issued after the check waits until the change has committed.
func TestMeetingActorHeldUntilTheChangeCommits(t *testing.T) {
	t.Parallel()
	for name, change := range meetingActorChanges {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newMeetingActorFixture(t)
			if f.db.Driver != "postgres" {
				t.Skip("PostgreSQL row locks")
			}
			pause, err := f.s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pause.Rollback() }()
			for _, q := range []string{`SELECT 1 FROM meetings WHERE id = $1 FOR UPDATE`, `SELECT 1 FROM meeting_guests WHERE meeting_id = $1 FOR UPDATE`} {
				if _, err := pause.ExecContext(ctx, q, f.meeting); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- change(f, MeetingActor{f.channel, "adm"}) }()
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				var waiting int
				if err := f.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%UPDATE meeting%'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the change never reached its first write to the meeting")
				}
			}
			suspended := make(chan error, 1)
			go func() {
				_, err := f.s.db.ExecContext(ctx, `UPDATE users SET status = 'suspended' WHERE id = 'adm'`)
				suspended <- err
			}()
			blocked := false
			select {
			case err := <-suspended:
				suspended <- err
			case <-time.After(300 * time.Millisecond):
				blocked = true
			}
			if err := pause.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("the change: %v", err)
			}
			if err := <-suspended; err != nil {
				t.Fatal(err)
			}
			if !blocked {
				t.Fatal("suspending the actor did not wait for the change they were checked for")
			}
			if f.untouched(t) {
				t.Fatal("the change did nothing")
			}
		})
	}
}

// WithRoomMember reads the room's last message under the lock it holds while fn runs: a message
// under way before it is counted, and one that comes during fn waits for it.
func TestWithRoomMemberFencesMessages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMeetingActorFixture(t)
	chat := f.s.Chat()
	say := func() (int64, error) {
		m, _, err := chat.CreateMessage(ctx, CreateMessageParams{TenantID: meetingActorOrg, RoomID: f.channel, SenderID: "own", SenderName: "own", Body: "text", Encoding: MessageEncodingPlainV1})
		if err != nil {
			return 0, err
		}
		return m.Seq, nil
	}
	before, err := say()
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		seq int64
		err error
	}
	sent := make(chan result, 1)
	if err := chat.WithRoomMember(ctx, meetingActorOrg, f.channel, "own", func(lastSeq int64) error {
		if lastSeq != before {
			t.Errorf("last message %d, want %d", lastSeq, before)
		}
		go func() { seq, err := say(); sent <- result{seq, err} }()
		select {
		case r := <-sent:
			t.Errorf("a message was stored while the room was held: %+v", r)
			sent <- r
		case <-time.After(200 * time.Millisecond):
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if r := <-sent; r.err != nil || r.seq != before+1 {
		t.Fatalf("the message after it: %+v, want seq %d", r, before+1)
	}
	if err := chat.WithRoomMember(ctx, meetingActorOrg, "no-room", "own", func(int64) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a room that is not there: %v, want ErrNotFound", err)
	}
}

// The shared lobby's admission counts a message that was under way when it started: the guest reads
// from after it. Admitting the guest again leaves their reach as it was.
func TestAdmissionCountsAMessageUnderWay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMeetingActorFixture(t)
	now := time.Now().UnixMilli()
	f.set(t, `UPDATE meeting_guest_sessions SET status = 'waiting', seen_at = ? WHERE guest_id = 'visitor'`, now)
	f.set(t, `UPDATE rooms SET last_seq = 7 WHERE id = ?`, f.room)
	commit := f.beside(t, `UPDATE rooms SET last_seq = 8 WHERE id = '`+f.room+`'`)
	type result struct {
		g   *GuestSession
		err error
	}
	done := make(chan result, 1)
	admit := func() (*GuestSession, error) {
		return f.s.GuestSessions().Admit(ctx, f.room, "visitor", "org", now, time.Minute)
	}
	go func() { g, err := admit(); done <- result{g, err} }()
	select {
	case r := <-done:
		t.Fatalf("the admission did not wait: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	commit()
	if r := <-done; r.err != nil || r.g.AdmittedAfterSeq != 8 {
		t.Fatalf("admitted: %+v %v, want after message 8", r.g, r.err)
	}
	f.set(t, `UPDATE rooms SET last_seq = 9 WHERE id = ?`, f.room)
	if g, err := admit(); err != nil || g.AdmittedAfterSeq != 8 {
		t.Fatalf("admitted again: %+v %v, want still after message 8", g, err)
	}
}
