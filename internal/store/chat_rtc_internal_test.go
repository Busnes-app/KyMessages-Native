package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// Enabling outside meeting guests must refuse with ErrCallCleanupPending inside
// the same row-locked transaction whenever pending_call_evictions has rows for
// that tenant, rolling back all policy columns and serializing with an in-flight
// disable transaction on PostgreSQL.
func TestTenantPolicyEnableRefusedWhileCallEvictionsPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	opened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	st := opened.(*SQLStore)

	orgA := "00000000-0000-4000-8000-0000000000c1"
	orgB := "00000000-0000-4000-8000-0000000000c2"
	for _, org := range []string{orgA, orgB} {
		if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
			t.Fatalf("EnsureTenant(%s): %v", org, err)
		}
	}

	ev := CallEviction{TenantID: orgA, LiveKitRoom: "lk_pending_re_1"}
	if err := st.Chat().QueueCallEviction(ctx, ev); err != nil {
		t.Fatalf("QueueCallEviction: %v", err)
	}

	allowTrue := true
	if _, _, err := st.Chat().UpdateTenantPolicy(ctx, orgA, P2PPolicySFUOnly, 4, 6, true, &allowTrue); !errors.Is(err, ErrCallCleanupPending) {
		t.Fatalf("UpdateTenantPolicy(allow=true) with pending eviction = %v, want ErrCallCleanupPending", err)
	}
	gotA, err := st.Chat().GetTenant(ctx, orgA)
	if err != nil {
		t.Fatal(err)
	}
	if gotA.AllowMeetingGuests || gotA.P2PPolicy != P2PPolicyHybrid || gotA.P2PMaxVideo != 2 || gotA.P2PMaxAudio != 4 || gotA.GuestForceSFU {
		t.Fatalf("refused UpdateTenantPolicy left partial mutation: %+v", gotA)
	}

	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, orgA, true); !errors.Is(err, ErrCallCleanupPending) {
		t.Fatalf("SetTenantAllowMeetingGuests(true) with pending eviction = %v, want ErrCallCleanupPending", err)
	}

	// Unrelated tenant without pending evictions can still enable guests.
	if _, _, err := st.Chat().SetTenantAllowMeetingGuests(ctx, orgB, true); err != nil {
		t.Fatalf("SetTenantAllowMeetingGuests(orgB, true): %v", err)
	}

	// Clearing orgA's eviction allows enabling guests.
	if err := st.Chat().ClearCallEviction(ctx, ev); err != nil {
		t.Fatalf("ClearCallEviction: %v", err)
	}
	if _, _, err := st.Chat().UpdateTenantPolicy(ctx, orgA, P2PPolicyHybrid, 2, 4, true, &allowTrue); err != nil {
		t.Fatalf("UpdateTenantPolicy after ClearCallEviction: %v", err)
	}

	if cfg.Driver != "postgres" {
		return
	}

	// PostgreSQL row-lock serialization: an in-flight disable transaction holds
	// the tenants row lock, inserts a pending_call_evictions row, and commits
	// while a concurrent UpdateTenantPolicy(allow=true) is waiting on the lock.
	holder, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `UPDATE tenants SET allow_meeting_guests = 0 WHERE id = $1`, orgA); err != nil {
		t.Fatal(err)
	}

	enableErr := make(chan error, 1)
	go func() {
		_, _, err := st.Chat().UpdateTenantPolicy(ctx, orgA, P2PPolicySFUOnly, 4, 6, false, &allowTrue)
		enableErr <- err
	}()

	// Give the concurrent enable transaction time to block on the tenants row lock.
	select {
	case err := <-enableErr:
		t.Fatalf("UpdateTenantPolicy did not wait on tenants row lock: err=%v", err)
	case <-time.After(100 * time.Millisecond):
	}

	if _, err := holder.ExecContext(ctx, `INSERT INTO pending_call_evictions(tenant_id, livekit_room, peer_id, user_id) VALUES($1, 'lk_in_flight_pg', '', '')`, orgA); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := <-enableErr; !errors.Is(err, ErrCallCleanupPending) {
		t.Fatalf("UpdateTenantPolicy after concurrent disable commit = %v, want ErrCallCleanupPending", err)
	}
	gotA, err = st.Chat().GetTenant(ctx, orgA)
	if err != nil {
		t.Fatal(err)
	}
	if gotA.AllowMeetingGuests || gotA.P2PPolicy != P2PPolicyHybrid {
		t.Fatalf("in-flight raced enable mutated tenant: %+v", gotA)
	}
}

// Both link-grant transactions re-read the guest switch under the tenant lock: with it off
// they refuse before any room or membership lookup, so a handler-side check cannot be raced.
func TestLinkGrantsRefuseWhileGuestSwitchOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	org := "00000000-0000-4000-8000-0000000000c3"
	if _, err := opened.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	g := MeetingGuest{TenantID: org, MeetingID: "m", GuestKey: "k", TokenHash: "h"}
	if err := opened.Chat().CreateMeetingGuestCapped(ctx, &g, 5, "u"); !errors.Is(err, ErrMeetingGuestsOff) {
		t.Fatalf("CreateMeetingGuestCapped = %v, want ErrMeetingGuestsOff", err)
	}
	_, err = opened.Chat().EnsureChannelMeetingGuest(ctx, ChannelMeetingGuestParams{
		TenantID: org, SourceRoomID: "rm", MeetingID: "m", OrganizerID: "u", Guest: g,
	})
	if !errors.Is(err, ErrMeetingGuestsOff) {
		t.Fatalf("EnsureChannelMeetingGuest = %v, want ErrMeetingGuestsOff", err)
	}
}
