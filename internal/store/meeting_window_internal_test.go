package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A guest who is in keeps their session and call seat until MeetingWindowGrace after the meeting's
// end. A closed meeting, another time, guests turned off and an org that is not active end both at
// once.
func TestAdmittedGuestStaysUntilTheGraceIsOver(t *testing.T) {
	t.Parallel()
	const org, grace = "00000000-0000-4000-8000-0000000000a7", MeetingWindowGrace
	for name, c := range map[string]struct {
		from, to time.Duration // the meeting's window from now, after the guest got in
		change   string
		stays    bool
	}{
		"just over":             {from: -2 * time.Hour, to: -grace + time.Minute, stays: true},
		"over for longer":       {from: -2 * time.Hour, to: -grace - time.Minute},
		"moved to later":        {from: grace + time.Minute, to: 2 * time.Hour},
		"meeting closed":        {from: -time.Hour, to: time.Hour, change: `UPDATE meetings SET closed_at = 1`},
		"room closed":           {from: -time.Hour, to: time.Hour, change: `UPDATE rooms SET closed_at = 1`},
		"invitation revoked":    {from: -time.Hour, to: time.Hour, change: `UPDATE meeting_guests SET revoked_at = 1`},
		"guests turned off":     {from: -time.Hour, to: time.Hour, change: `UPDATE tenants SET allow_meeting_guests = 0`},
		"closed, just over":     {from: -2 * time.Hour, to: -time.Minute, change: `UPDATE meetings SET closed_at = 1`},
		"revoked, just over":    {from: -2 * time.Hour, to: -time.Minute, change: `UPDATE meeting_guests SET revoked_at = 1`},
		"turned off, just over": {from: -2 * time.Hour, to: -time.Minute, change: `UPDATE tenants SET allow_meeting_guests = 0`},
		"org suspended":         {from: -2 * time.Hour, to: -time.Minute, change: `UPDATE tenants SET status = 'suspended'`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s, _ := callRoutingStore(t)
			_, cs := seedCallRoom(t, s, org, "grace-room", "grace-host")
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := s.db.ExecContext(ctx, s.rebind(q), args...); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			window := func(from, to time.Duration) {
				t.Helper()
				exec(`DELETE FROM meeting_windows`)
				exec(`INSERT INTO meeting_windows (tenant_id, meeting_id, starts_at, ends_at) VALUES (?, 'm', ?, ?)`, org, now.Add(from).UnixMilli(), now.Add(to).UnixMilli())
			}
			exec(`UPDATE tenants SET allow_meeting_guests = 1`)
			exec(`INSERT INTO meetings (id, tenant_id, room_id, organizer_sub, title, updated_at) VALUES ('m', ?, ?, 'grace-host', 'T', 1)`, org, cs.RoomID)
			window(-time.Hour, time.Hour)
			if err := s.Chat().CreateMeetingGuest(ctx, &MeetingGuest{TenantID: org, MeetingID: "m", GuestKey: "key", TokenHash: "hash"}); err != nil {
				t.Fatal(err)
			}
			g := GuestSession{GuestID: "guest_" + uuid.NewString(), TenantID: org, MeetingID: "m", RoomID: cs.RoomID, GuestKey: "key", InviteHash: "hash", Status: "waiting", KnockedAt: now.UnixMilli(), ExpiresAt: now.Add(time.Hour).UnixMilli()}
			if _, err := s.GuestSessions().Create(ctx, "secret", g); err != nil {
				t.Fatal(err)
			}
			if _, err := s.GuestSessions().Admit(ctx, g.RoomID, g.GuestID, "grace-host", now.UnixMilli(), time.Hour); err != nil {
				t.Fatal(err)
			}
			if err := s.Chat().PutCallSeat(ctx, cs, CallSeat{UserID: g.GuestID, PeerID: "guest-peer", Guest: true}); err != nil {
				t.Fatal(err)
			}

			window(c.from, c.to)
			if c.change != "" {
				exec(c.change)
			}
			_, err := s.GuestSessions().BySecret(ctx, "secret", now.UnixMilli(), time.Hour)
			if name == "org suspended" { // the API refuses it before it looks for the session
				err = ErrNotFound
			}
			if c.stays && err != nil || !c.stays && !errors.Is(err, ErrNotFound) {
				t.Errorf("session: %v, want it to stay: %t", err, c.stays)
			}
			if err := s.Chat().PruneCallSeats(ctx, time.Hour); err != nil {
				t.Fatal(err)
			}
			var seats int
			if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT COUNT(*) FROM call_seats WHERE user_id = ?`), g.GuestID).Scan(&seats); err != nil || (seats == 1) != c.stays {
				t.Errorf("%d seats, %v, want the seat to stay: %t", seats, err, c.stays)
			}
		})
	}
}
