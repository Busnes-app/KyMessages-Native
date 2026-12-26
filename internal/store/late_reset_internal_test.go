package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// A two-step reset with its time takes the call seat and the pending phone pairing of an earlier
// sign-in, and leaves those of a newer one.
func TestLateResetLeavesNewerSeatAndPairing(t *testing.T) {
	t.Parallel()
	const at = 1_800_000_000
	for _, c := range []struct {
		signedIn, at int64
		left         int
	}{{at, at, 0}, {at + 1, at, 1}, {at + 1, 0, 0}} {
		t.Run(fmt.Sprintf("signed in %+d, reset %d", c.signedIn-at, c.at), func(t *testing.T) {
			t.Parallel()
			f, l := newMultiRingFix(t, "usr_a", "usr_b")
			cs, seat := f.ownedCall(l)
			sso := SSOSession{Issuer: "https://id.example", SID: "sid", IssuedAt: c.signedIn}
			now := time.Now().UTC()
			seat.SessionHash = "signed-in"
			f.must(f.s.Sessions().CreateSession(f.ctx, &Session{TokenHash: seat.SessionHash, UserID: "usr_a", CreatedAt: now, ExpiresAt: now.Add(time.Hour), SSOSession: sso}, ""))
			f.must(f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs, seat, false))
			f.must(f.s.Devices().CreatePairing(f.ctx, &DevicePairing{Secret: "pair", UserID: "usr_a", Status: "pending", SSOSession: sso}, ""))

			user, err := f.s.Users().GetUserByID(f.ctx, "usr_a")
			f.must(err)
			_, err = f.s.Users().ResetDirectoryMFA(f.ctx, user, sso.Issuer, DirectoryEvent{ID: "reset", Revision: 2, Until: c.at})
			f.must(err)
			for _, table := range []string{"sessions", "call_seats", "device_pairings"} {
				if n := f.count(`SELECT COUNT(*) FROM ` + table + ` WHERE user_id = 'usr_a'`); n != c.left {
					t.Errorf("%s: %d left, want %d", table, n, c.left)
				}
			}
		})
	}
}

// A sign-in that read the account before the reset arrived is judged by its time as well.
func TestLateResetJudgesASignInThatReadTheAccountBefore(t *testing.T) {
	t.Parallel()
	at := time.Now().Unix() - 60
	for _, c := range []struct {
		signedIn, at int64
		in           bool
	}{{at, at, false}, {at + 1, at, true}, {at + 1, 0, false}} {
		t.Run(fmt.Sprintf("signed in %+d, reset with its time %v", c.signedIn-at, c.at != 0), func(t *testing.T) {
			t.Parallel()
			f, _ := newMultiRingFix(t, "usr_a", "usr_b")
			f.exec(`UPDATE users SET password_hash = 'before' WHERE id = 'usr_a'`)
			user, err := f.s.Users().GetUserByID(f.ctx, "usr_a")
			f.must(err)
			_, err = f.s.Users().ResetDirectoryMFA(f.ctx, user, "https://id.example", DirectoryEvent{ID: "reset", Revision: 2, Until: c.at})
			f.must(err)
			now := time.Now().UTC()
			err = f.s.Sessions().CreateSession(f.ctx, &Session{TokenHash: "signed-in", UserID: "usr_a", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
				SSOSession: SSOSession{Issuer: "https://id.example", SID: "sid", IssuedAt: c.signedIn, Generation: 1 << 40}}, "before")
			if (err == nil) != c.in || (err != nil && !errors.Is(err, ErrNotFound)) {
				t.Errorf("the sign-in: %v, want in %v", err, c.in)
			}
		})
	}
}
