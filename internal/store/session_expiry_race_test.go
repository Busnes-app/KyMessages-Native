package store

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

func TestExpireSessionIfExpiredPreservesConcurrentRenewal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sqlSt := st.(*SQLStore)

	t0 := time.Now().UTC().Truncate(time.Second)
	now := t0
	sqlSt.SetClock(func() time.Time { return now })

	u := &User{ID: "usr_exp_race", Username: "exprace", Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}

	const tokHash = "hash_exp_race_1"
	if err := st.Sessions().CreateSession(ctx, &Session{
		TokenHash:     tokHash,
		UserID:        u.ID,
		CreatedAt:     t0,
		ExpiresAt:     t0.Add(8 * time.Hour),
		HardExpiresAt: t0.Add(24 * time.Hour),
		IdleTTL:       8 * time.Hour,
		SessionKind:   SessionKindWeb,
	}, ""); err != nil {
		t.Fatal(err)
	}

	// Simulate another request extending the sliding deadline to +15h just before +8h.
	if err := st.Sessions().TouchSession(ctx, tokHash, t0.Add(15*time.Hour), t0.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// A stale reader observing t0+8h must NOT delete the renewed row or write a tombstone.
	now = t0.Add(8 * time.Hour)
	ss := &sessionStore{store: sqlSt}
	expired, err := ss.expireSessionIfExpired(ctx, tokHash, u.ID, "", now)
	if err != nil {
		t.Fatalf("expireSessionIfExpired: %v", err)
	}
	if expired {
		t.Fatal("expireSessionIfExpired deleted a concurrently renewed session")
	}
	got, err := st.Sessions().GetSession(ctx, tokHash)
	if err != nil {
		t.Fatalf("GetSession after stale expiry attempt: %v", err)
	}
	if !got.ExpiresAt.UTC().Equal(t0.Add(15 * time.Hour)) {
		t.Fatalf("ExpiresAt = %v, want %v", got.ExpiresAt, t0.Add(15*time.Hour))
	}

	// Once actually expired at +15h, conditional expiry deletes the row and records the tombstone.
	now = t0.Add(15 * time.Hour)
	expired, err = ss.expireSessionIfExpired(ctx, tokHash, u.ID, "", now)
	if err != nil || !expired {
		t.Fatalf("expireSessionIfExpired at +15h: expired=%v err=%v, want true nil", expired, err)
	}
	if _, err := st.Sessions().GetSession(ctx, tokHash); err != ErrSessionExpired {
		t.Fatalf("GetSession after true expiry = %v, want ErrSessionExpired", err)
	}
}
