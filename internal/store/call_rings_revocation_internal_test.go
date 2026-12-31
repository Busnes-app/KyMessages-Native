package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Every path that deletes a session or its target cancels the session's ringing ring in
// the same transaction and queues its end with a sealed delivery snapshot (§4.2).
var ringRevocationPaths = map[string]func(f *ringFix, sess string) error{
	"DeleteSession":      func(f *ringFix, sess string) error { return f.s.Sessions().DeleteSession(f.ctx, sess) },
	"RevokeSessionToken": func(f *ringFix, sess string) error { return f.s.Sessions().RevokeSessionToken(f.ctx, sess) },
	"expireSession": func(f *ringFix, sess string) error {
		f.exec(`UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, time.Now().UTC().Add(-time.Second), sess)
		if _, err := f.s.Sessions().GetSession(f.ctx, sess); !errors.Is(err, ErrSessionExpired) {
			return errors.Join(errors.New("not expired"), err)
		}
		return nil
	},
	"CleanExpiredSessions": func(f *ringFix, sess string) error {
		f.exec(`UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, time.Now().UTC().Add(-time.Second), sess)
		_, err := f.s.Sessions().CleanExpiredSessions(f.ctx)
		return err
	},
	"hard ceiling at sign-in check": func(f *ringFix, sess string) error {
		f.exec(`UPDATE sessions SET hard_expires_at = ? WHERE token_hash = ?`, time.Now().UTC().Add(-time.Second), sess)
		if _, err := f.s.Sessions().GetSession(f.ctx, sess); !errors.Is(err, ErrSessionExpired) {
			return errors.Join(errors.New("not expired"), err)
		}
		return nil
	},
	"hard ceiling swept": func(f *ringFix, sess string) error {
		f.exec(`UPDATE sessions SET hard_expires_at = ? WHERE token_hash = ?`, time.Now().UTC().Add(-time.Second), sess)
		_, err := f.s.Sessions().CleanExpiredSessions(f.ctx)
		return err
	},
	"deleteGrants": func(f *ringFix, _ string) error { return f.s.Sessions().DeleteUserSessions(f.ctx, "usr_b") },
	"ApplySSOLogout": func(f *ringFix, _ string) error {
		f.exec(`UPDATE users SET sso_provider = 'kyidentity', sso_subject = 'sub-b' WHERE id = 'usr_b'`)
		_, _, err := f.s.Sessions().ApplySSOLogout(f.ctx, "https://id.example", "sub-b", "", "", "jti-b", time.Now().Unix())
		return err
	},
	"ApplySSORestored": func(f *ringFix, _ string) error {
		f.exec(`UPDATE users SET sso_provider = 'kyidentity', sso_subject = 'sub-b' WHERE id = 'usr_b'`)
		_, _, err := f.s.Sessions().ApplySSORestored(f.ctx, "https://id.example", "sub-b", "", "", "jti-b", time.Now().Unix())
		return err
	},
	"ApplySSOSignInAgain": func(f *ringFix, _ string) error {
		f.exec(`UPDATE users SET sso_provider = 'kyidentity', sso_subject = 'sub-b' WHERE id = 'usr_b'`)
		_, _, err := f.s.Sessions().ApplySSOSignInAgain(f.ctx, "https://id.example", "sub-b", "", "", "jti-b", time.Now().Unix())
		return err
	},
	"DeleteUser":             func(f *ringFix, _ string) error { return f.s.Users().DeleteUser(f.ctx, "usr_b") },
	"DeleteNativePushTarget": func(f *ringFix, sess string) error { return f.s.Chat().DeleteNativePushTarget(f.ctx, sess) },
	"evicted by a newer target": func(f *ringFix, _ string) error {
		_, err := f.s.Chat().UpsertNativePushTarget(f.ctx, &NativePushTarget{TenantID: f.tenant, UserID: "usr_b", SessionHash: f.session("usr_b"),
			Transport: NativeTransportFCM, Token: "fcm-token-newest", Capabilities: NativeCapabilityRing}, 1)
		return err
	},
}

func TestRingRevocationDeliversRingEnd(t *testing.T) {
	t.Parallel()
	for name, revoke := range ringRevocationPaths {
		for _, unified := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newRingFix(t, "usr_a", "usr_b")
				device := f.device
				if unified {
					device = f.upDevice
				}
				sess := device("usr_b")
				f.ring()
				ring := f.sendAll()[0]
				f.must(revoke(f, sess))
				if st := mustOne(f, `SELECT state FROM call_rings WHERE target_session_token_hash = ?`, sess); st != RingCancelled {
					t.Fatalf("ring %s", st)
				}
				if n := f.count(`SELECT COUNT(*) FROM native_push_targets WHERE session_token_hash = ?`, sess); n != 0 {
					t.Fatal("target kept")
				}
				if n := f.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring_end' AND target_snapshot_sealed LIKE 'v1:%'`); n != 1 {
					t.Fatalf("sealed snapshot ends = %d", n)
				}
				if dump := f.rowText(); strings.Contains(dump, ring.Token) || (ring.Auth != "" && strings.Contains(dump, ring.Auth)) {
					t.Fatalf("plaintext in rows:\n%s", dump)
				}
				ends := f.sendAll()
				if len(ends) != 1 {
					t.Fatalf("ends sent %d", len(ends))
				}
				end := ends[0]
				if end.Kind != WakeKindRingEnd || end.TargetID != "" || end.TargetGeneration != 0 || end.Transport != ring.Transport ||
					end.Token != ring.Token || end.P256DH != ring.P256DH || end.Auth != ring.Auth || (unified && end.Auth == "") {
					t.Fatalf("snapshot end %+v for ring %+v", end, ring)
				}
				if n := f.count(`SELECT COUNT(*) FROM push_wakes WHERE wake_sealed IS NOT NULL OR target_snapshot_sealed IS NOT NULL`); n != 0 {
					t.Fatal("sealed values kept after the send")
				}
				// The device's claim is refused (the API answers 401 session_revoked) unless only its target went.
				claim, err := f.s.Chat().ClaimWake(f.ctx, end.Wake, sess, f.seats)
				if name == "DeleteNativePushTarget" || name == "evicted by a newer target" {
					if err != nil || claim.State != RingCancelled || claim.Live {
						t.Fatalf("claim after DELETE: %+v %v", claim, err)
					}
				} else if !errors.Is(err, ErrNotFound) {
					t.Fatalf("claim on a dead session: %+v %v", claim, err)
				}
			})
		}
	}
}

func TestRingRevocationOfUnsentRingAndQueuedEnd(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	a, b := f.device("usr_b"), f.upDevice("usr_b")
	f.ring()
	// a was never sent: it is cancelled with no end.
	l, err := f.s.Chat().LeaseWake(f.ctx, mustOne(f, `SELECT w.id FROM push_wakes w JOIN call_rings r ON r.id = w.ring_id WHERE r.target_session_token_hash = ?`, b), "w")
	f.must(err)
	_, err = f.s.Chat().GuardWake(f.ctx, l, f.seats)
	f.must(err)
	f.must(f.s.Chat().MarkWakeSent(f.ctx, l))
	f.must(f.s.Sessions().RevokeSessionToken(f.ctx, a))
	if f.state(a) != RingCancelled || f.ends(a) != 0 {
		t.Fatalf("unsent ring: %s, %d ends", f.state(a), f.ends(a))
	}
	// b answered elsewhere: its end is queued without a snapshot; revoking b before it is
	// sent seals one in, so it still goes out.
	f.seat(f.call.ID, "usr_b", "web")
	f.must(f.s.Chat().RingTargetJoined(f.ctx, f.call.ID, "usr_b"))
	if f.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring_end' AND target_snapshot_sealed IS NULL`) != 1 {
		t.Fatal("plain end missing")
	}
	f.must(f.s.Sessions().RevokeSessionToken(f.ctx, b))
	if f.state(b) != RingAnswered {
		t.Fatal("revocation rewrote a final state")
	}
	if f.count(`SELECT COUNT(*) FROM push_wakes WHERE kind = 'ring_end' AND target_snapshot_sealed LIKE 'v1:%'`) != 1 {
		t.Fatal("snapshot not attached to the queued end")
	}
	// Unsent past its 60 s, the sweep clears the snapshot and the wake id.
	f.exec(`UPDATE push_wakes SET expires_at = ? WHERE kind = 'ring_end'`, f.dbNow()-1)
	if _, err := f.s.Chat().SweepRings(f.ctx, f.seats); err != nil {
		f.t.Fatal(err)
	}
	if f.count(`SELECT COUNT(*) FROM push_wakes WHERE target_snapshot_sealed IS NOT NULL OR wake_sealed IS NOT NULL`) != 0 {
		t.Fatal("sweep kept the snapshot")
	}
}

func TestRingDeadTokenCancelsWithoutEnd(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	b := f.device("usr_b")
	f.ring()
	d := f.sendAll()[0]
	f.must(f.s.Chat().DeleteNativePushTargetIfGeneration(f.ctx, d.TargetID, d.TargetGeneration)) // UNREGISTERED
	if f.state(b) != RingCancelled || f.ends(b) != 0 {
		t.Fatalf("state %s ends %d", f.state(b), f.ends(b))
	}
}

func TestRingBulkPathsDropRings(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	f.device("usr_b")
	f.ring()
	f.sendAll()
	f.must(f.s.InvalidateRestoredGrants(f.ctx))
	if f.count(`SELECT COUNT(*) FROM call_rings`)+f.count(`SELECT COUNT(*) FROM push_wakes`) != 0 {
		t.Fatal("restore kept rings")
	}

	// Org purge: every ring naming the org goes, with its wakes.
	_, err := f.s.Chat().EnsureTenant(f.ctx, "org-p")
	f.must(err)
	f.exec(`UPDATE tenants SET status = 'deleted' WHERE id = 'org-p'`)
	for i, tenants := range [][3]string{{"org-p", "org-p", "org-p"}, {"org-q", "org-p", "org-q"}, {"org-q", "org-q", "org-q"}} {
		id := newRingID()
		f.exec(`INSERT INTO call_rings (id, room_tenant_id, caller_tenant_id, target_tenant_id, room_id, call_generation, caller_user_id,
			target_user_id, target_session_token_hash, state, expires_at, created_at) VALUES (?, ?, ?, ?, 'r', ?, 'c', 't', 's', 'ringing', 1, 1)`,
			id, tenants[0], tenants[1], tenants[2], "g"+string(rune('0'+i)))
		f.exec(`INSERT INTO push_wakes (id, wake_hash, ring_id, target_session_token_hash, kind, send_after, expires_at) VALUES (?, ?, ?, 's', 'ring', 1, 1)`, id, id, id)
	}
	f.must(f.s.Chat().PurgeTenantRows(f.ctx, "org-p"))
	if f.count(`SELECT COUNT(*) FROM call_rings`) != 1 || f.count(`SELECT COUNT(*) FROM push_wakes`) != 1 {
		t.Fatal("purge kept org-p rings")
	}
}

// DeleteUser locks the user before its sessions, as push registration does, so the two
// running at once on PostgreSQL queue instead of deadlocking.
func TestRingDeleteUserLocksUserFirst(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	if f.s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	sess := f.device("usr_b")
	f.ring()
	tx, err := f.s.db.BeginTx(f.ctx, nil)
	f.must(err)
	defer func() { _ = tx.Rollback() }()
	// Registration's order: the user, then the session.
	if _, err := tx.ExecContext(f.ctx, f.s.rebind(`UPDATE users SET id = id WHERE id = ?`), "usr_b"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.s.Users().DeleteUser(f.ctx, "usr_b") }()
	time.Sleep(300 * time.Millisecond) // DeleteUser is now waiting on a lock
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	if _, err := tx.ExecContext(ctx, f.s.rebind(`UPDATE sessions SET token_hash = token_hash WHERE token_hash = ?`), sess); err != nil {
		t.Fatalf("DeleteUser took the session before the user: %v", err)
	}
	f.must(tx.Commit())
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A bulk session delete locks all its rings in id order before finalizing any session, so
// it can't hold one device's ring while waiting for another that a decline holds.
func TestRingBulkFinalizeLocksRingsInOrder(t *testing.T) {
	t.Parallel()
	f := newRingFix(t, "usr_a", "usr_b")
	if f.s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	sessions := []string{f.device("usr_b"), f.device("usr_b"), f.device("usr_b")}
	f.ring()
	// The session finalized last (highest token hash) gets the lowest ring id.
	last := sessions[0]
	for _, s := range sessions {
		if s > last {
			last = s
		}
	}
	old, _, _ := f.ringOf(last)
	low := strings.Repeat("0", 32)
	f.exec(`UPDATE call_rings SET id = ? WHERE id = ?`, low, old)
	f.exec(`UPDATE push_wakes SET ring_id = ? WHERE ring_id = ?`, low, old)

	tx, err := f.s.db.BeginTx(f.ctx, nil)
	f.must(err)
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(f.ctx, f.s.rebind(`UPDATE call_rings SET state = state WHERE id = ?`), low); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.s.Sessions().DeleteUserSessions(f.ctx, "usr_b") }()
	time.Sleep(300 * time.Millisecond) // the delete is now waiting on the lowest ring
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	if _, err := tx.ExecContext(ctx, f.s.rebind(`UPDATE call_rings SET state = state WHERE target_user_id = 'usr_b' AND id <> ?`), low); err != nil {
		t.Fatalf("the delete took a higher ring before the lowest: %v", err)
	}
	f.must(tx.Commit())
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
