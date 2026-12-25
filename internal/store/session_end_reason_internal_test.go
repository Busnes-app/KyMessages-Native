package store

import (
	"context"
	"testing"
	"time"
)

// A record an older version wrote says how the session ended to an app only; a browser gets no reason
// until something ends it again.
func TestSessionEndReasonOfAnOlderRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	now := time.Now().UTC()
	for hash, expired := range map[string]int{"older-expired": 1, "older-revoked": 0} {
		if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO session_revocations (token_hash, revoked_at, expires_at, expired, user_id, sso_sid) VALUES (?, ?, ?, ?, 'usr_older', '')`),
			hash, now.Unix(), now.Add(time.Hour).Unix(), expired); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(step string, want map[string]string) {
		t.Helper()
		for hash, reason := range want {
			if got, err := s.Sessions().SessionEndReason(ctx, hash); err != nil || got != reason {
				t.Errorf("%s: %s = %q %v, want %q", step, hash, got, err, reason)
			}
		}
	}
	expect("as written", map[string]string{"older-expired": "", "older-revoked": "ended", "no record": ""})
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, end := range []sessionEnd{endTime, endOrg, endSignInAgain} {
		if err := strengthenTombstonesTx(ctx, s, tx, "usr_older", "", now, end); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect("signed in again", map[string]string{"older-expired": "ended", "older-revoked": "ended"})
	// A session that ran out weeks ago and ends for good now is news to the browser for as long as any other.
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, s.rebind(q), args...); err != nil {
			t.Fatal(err)
		}
	}
	long := now.Add(-29 * 24 * time.Hour).Unix()
	exec(`UPDATE session_revocations SET ended_by = 'time', revoked_at = ? WHERE token_hash = 'older-expired'`, long)
	if err := s.Users().CreateUser(ctx, &User{ID: "usr_older", Username: "older", Role: "user", Status: "active", SSOProvider: "local", PasswordHash: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Users().ResetAdminPassword(ctx, "usr_older", "new"); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return now.Add(20 * 24 * time.Hour) })
	expect("20 days after a new password", map[string]string{"older-expired": "ended"})
	s.SetClock(nil)
	if _, err := s.db.ExecContext(ctx, `UPDATE session_revocations SET expires_at = 1`); err != nil {
		t.Fatal(err)
	}
	expect("past its time", map[string]string{"older-expired": "", "older-revoked": ""})
}

// A session that runs out when its cookie is used is on record as run out, and never weakens what
// something else recorded about it first.
func TestAnExpiryIsRecordedAsOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	user := &User{ID: "usr_x", Username: "x", Role: "user", Status: "active", SSOProvider: "local"}
	if err := s.Users().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for name, c := range map[string]struct {
		hard     time.Time
		recorded sessionEnd
		want     string
	}{
		"fixed": {time.Time{}, "", "expired"}, "ceiling": {now.Add(-time.Second), "", "expired"},
		"fixed, ended before": {time.Time{}, endSignInAgain, "ended"}, "ceiling, ended before": {now.Add(-time.Second), endSignInAgain, "ended"},
	} {
		hash := "hash " + name
		if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: hash, UserID: user.ID, CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(-time.Second), HardExpiresAt: c.hard}, user.PasswordHash); err != nil {
			t.Fatal(err)
		}
		if c.recorded != "" {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := recordSessionRevocationsTx(ctx, s, tx, []string{hash}, user.ID, "", now, c.recorded); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		if c.hard.IsZero() {
			if err := s.Sessions().ExpireSessionToken(ctx, hash); err != nil {
				t.Fatal(err)
			}
		} else if _, err := s.Sessions().GetSession(ctx, hash); !errorsIs(err, ErrSessionExpired) {
			t.Fatalf("%s: %v, want expired", name, err)
		}
		if got, err := s.Sessions().SessionEndReason(ctx, hash); err != nil || got != c.want {
			t.Errorf("%s: %q %v, want %q", name, got, err, c.want)
		}
	}
}
