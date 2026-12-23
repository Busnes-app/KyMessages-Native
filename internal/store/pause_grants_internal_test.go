package store

import (
	"context"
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

// The same on PostgreSQL with the two really at once: the deletion has done everything but commit
// when the sweep that kept the sessions completes. The sweep waits for it on the tenant row and
// then sees it; without the row lock it would drop the pending revocation the deletion relies on.
func TestDeletionCommittingDuringAPausingSweepStaysPending(t *testing.T) {
	t.Parallel()
	s, _ := callRoutingStore(t)
	if s.driver != "postgres" {
		t.Skip("PostgreSQL only: SQLite runs one transaction at a time")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const org = "org-late-delete"
	if _, err := s.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	apply := func(status string, rev int64) error {
		return s.Chat().ApplyTenantDirectory(ctx, TenantDirectoryEntry{TenantID: org, Status: status, Enabled: true, Valid: true, Revision: rev})
	}
	if err := apply(TenantStatusSuspended, 1); err != nil {
		t.Fatal(err)
	}
	// A deletion stops at its commit until the gate opens.
	for _, stmt := range []string{
		`CREATE FUNCTION gate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock_shared(4242); RETURN NULL; END $$`,
		`CREATE CONSTRAINT TRIGGER gate AFTER UPDATE ON tenants DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.status = 'deleted') EXECUTE FUNCTION gate()`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	gate, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback() }()
	if _, err := gate.ExecContext(ctx, `SELECT pg_advisory_xact_lock(4242)`); err != nil {
		t.Fatal(err)
	}
	blocked := func(want int, done <-chan error) { // until want statements wait, or done answers
		for len(done) == 0 {
			var n int
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n >= want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	deleted, completed := make(chan error, 1), make(chan error, 1)
	go func() { deleted <- apply(TenantStatusDeleted, 2) }()
	blocked(1, deleted)
	go func() { completed <- s.Chat().CompleteTenantRevocation(ctx, org, false) }()
	blocked(2, completed)
	if err := gate.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan error{deleted, completed} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if ids, err := s.Chat().PendingTenantRevocations(ctx); err != nil || len(ids) != 1 {
		t.Fatalf("pending revocations %v (%v), want the deletion's", ids, err)
	}
}
