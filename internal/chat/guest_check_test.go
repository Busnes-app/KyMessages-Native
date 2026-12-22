package chat

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// Only a completed read ends a guest's session. Whichever read behind the guest check fails, the
// answer is ErrUnavailable (the socket closes as unavailable), and the same session passes again
// once the read works.
func TestGuestCheckFailedReadKeepsTheSession(t *testing.T) {
	t.Parallel()
	rename := func(table string) (string, string) {
		return "ALTER TABLE " + table + " RENAME TO unreadable", "ALTER TABLE unreadable RENAME TO " + table
	}
	for _, tc := range []struct {
		name          string
		shared, live  bool
		table         string // unreadable during the check
		noWrites, org bool   // instead: the presence refresh or the org lookup fails
	}{
		{name: "shared session", shared: true, table: "meeting_guest_sessions"},
		{name: "shared refresh", shared: true, live: true, noWrites: true},
		{name: "shared org", shared: true, org: true},
		{name: "invite", table: "meeting_guests"},
		{name: "meeting", table: "meetings"},
		{name: "windows", table: "meeting_windows"},
		{name: "org", org: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			cfg := testdb.Config(t)
			st, err := store.Open(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			driver := "sqlite"
			if cfg.Driver == "postgres" {
				driver = "pgx"
			}
			db, err := sql.Open(driver, cfg.DSN)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			exec := func(stmt string) {
				t.Helper()
				if stmt == "" {
					return
				}
				if _, err := db.Exec(stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			res, err := st.Chat().UpsertMeeting(ctx, store.UpsertMeetingParams{ID: "m", TenantID: store.DefaultTenantID, OrganizerSub: "s", Title: "T"})
			if err != nil {
				t.Fatal(err)
			}
			l := NewLobbyManager(NewHub(&captureBus{}), nil)
			if tc.shared {
				l.UseShared(st.GuestSessions())
			}
			l.SetLeaveGrace(time.Hour)
			s, err := l.Knock(ctx, sharedInviteFixture(t, st, res.Meeting, "k"), res.Meeting, nil, "Visitor")
			if err != nil {
				t.Fatal(err)
			}
			var orgErr error
			check := l.GuestCheck(func(context.Context, string) (bool, error) { return orgErr == nil, orgErr }, st.Chat())

			var breakIt, repair string
			switch {
			case tc.table != "":
				breakIt, repair = rename(tc.table)
			case tc.noWrites && driver == "pgx":
				exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
				breakIt = `CREATE TRIGGER refuse BEFORE UPDATE ON meeting_guest_sessions FOR EACH ROW EXECUTE FUNCTION refuse()`
				repair = `DROP TRIGGER refuse ON meeting_guest_sessions`
			case tc.noWrites:
				breakIt = `CREATE TRIGGER refuse BEFORE UPDATE ON meeting_guest_sessions BEGIN SELECT RAISE(ABORT, 'refused'); END`
				repair = `DROP TRIGGER refuse`
			}
			if tc.live { // a socket open here, not refreshed for longer than the presence window
				l.mu.Lock()
				l.live[s.GuestID] = struct{}{}
				l.mu.Unlock()
				ageSharedPresence(t, cfg, s.GuestID)
			}
			if tc.org {
				orgErr = errors.New("org lookup failed")
			}
			exec(breakIt)
			if ok, err := check(s.GuestID); ok || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("failed read = %v, %v; want false, ErrUnavailable", ok, err)
			}
			exec(repair)
			orgErr = nil
			if ok, err := check(s.GuestID); !ok || err != nil {
				t.Fatalf("the same session after the failed read = %v, %v; want it accepted", ok, err)
			}
			if _, ok := l.GetBySecret(s.SessionSecret); !ok {
				t.Fatal("the failed read ended the session")
			}
		})
	}
}
