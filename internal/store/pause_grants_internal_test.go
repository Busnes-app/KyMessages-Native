package store

import (
	"testing"
	"time"
)

// PauseUserGrants ends what a member has running: a ringing device gets its ring_end although the
// org no longer serves, the call seat is queued for removal, a pending pairing is gone. The
// session and its push target stay, with no revocation on record, and nothing rings them again
// until the org serves.
func TestPauseUserGrantsKeepsSessionAndPushTarget(t *testing.T) {
	t.Parallel()
	f, l := newMultiRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	cs, seat := f.ownedCall(l)
	f.must(f.s.Chat().CreateOwnedCallSessionRinging(f.ctx, cs, seat, false))
	f.call = cs
	if got := f.sendAllDB(); len(got) != 1 || got[0].Kind != WakeKindRing {
		t.Fatalf("setup: sent %+v", got)
	}
	f.exec(`INSERT INTO device_pairings (secret, user_id, expires_at, created_at, authenticated_at) VALUES ('pair', 'usr_b', ?, ?, ?)`,
		time.Now().Add(time.Hour).UTC(), time.Now().UTC(), time.Now().UTC())

	f.must(f.s.Chat().ApplyTenantDirectory(f.ctx, TenantDirectoryEntry{TenantID: "org-a", Status: TenantStatusSuspended, Enabled: true, Valid: true, Revision: 2}))
	for _, u := range []string{"usr_a", "usr_b"} {
		f.must(f.s.Sessions().PauseUserGrants(f.ctx, u))
	}
	if got := f.state(b); got != RingCancelled {
		t.Fatalf("ring %s, want cancelled", got)
	}
	if got := f.sendAllDB(); len(got) != 1 || got[0].Kind != WakeKindRingEnd || got[0].Token != "fcm-token-"+b {
		t.Fatalf("ends sent %+v, want one to the ringing device", got)
	}
	for table, want := range map[string]int{"call_seats": 0, "device_pairings": 0, "session_revocations": 0, "native_push_targets": 1, "sessions": 2} {
		if n := f.count(`SELECT COUNT(*) FROM ` + table); n != want {
			t.Errorf("%s rows = %d, want %d", table, n, want)
		}
	}
	if s, err := f.s.Sessions().GetSession(f.ctx, b); err != nil || s.UserID != "usr_b" {
		t.Fatalf("session: %+v %v", s, err)
	}
}

// A deletion applied while a sweep that kept the sessions runs stays pending, so the next sweep
// ends them; only a sweep that ended them completes it.
func TestDeletionDuringAPausingSweepStaysPending(t *testing.T) {
	t.Parallel()
	s, _ := callRoutingStore(t)
	ctx := t.Context()
	const org = "org-late-delete"
	if _, err := s.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	pending := func() int {
		t.Helper()
		ids, err := s.Chat().PendingTenantRevocations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(ids)
	}
	apply := func(status string, rev int64) {
		t.Helper()
		if err := s.Chat().ApplyTenantDirectory(ctx, TenantDirectoryEntry{TenantID: org, Status: status, Enabled: true, Valid: true, Revision: rev}); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(ended bool) {
		t.Helper()
		if err := s.Chat().CompleteTenantRevocation(ctx, org, ended); err != nil {
			t.Fatal(err)
		}
	}
	apply(TenantStatusSuspended, 1)
	complete(false)
	if pending() != 0 {
		t.Fatal("a suspension's sweep left its revocation pending")
	}
	apply(TenantStatusSuspended, 2)
	apply(TenantStatusDeleted, 3) // during the sweep
	complete(false)
	if pending() != 1 {
		t.Fatal("the deletion's revocation was dropped by a sweep that kept the sessions")
	}
	complete(true)
	if pending() != 0 {
		t.Fatal("still pending after the sessions ended")
	}
}
