package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A second single-mode instance against the same database is refused while the first holds the
// lease; it starts once the first releases it, or once a crashed holder's lease lapses.
func TestSingleInstanceLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const ttl = 900 * time.Millisecond

	release, err := claimSingleInstance(ctx, st, ttl, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Held past its TTL by renewal: a second instance waiting longer than the TTL is refused.
	if _, err := claimSingleInstance(ctx, st, ttl, 2*ttl); !errors.Is(err, ErrSecondInstance) {
		t.Fatalf("second instance = %v, want ErrSecondInstance", err)
	}
	release()
	release2, err := claimSingleInstance(ctx, st, ttl, 0)
	if err != nil {
		t.Fatalf("start after the first released = %v", err)
	}
	release2()

	// A crashed holder (never renewed, never released): the next start waits out its lease.
	if ok, err := st.AcquireLease(ctx, singleInstanceLease, "crashed", ttl); err != nil || !ok {
		t.Fatalf("seed crashed holder = %v, %v", ok, err)
	}
	if _, err := claimSingleInstance(ctx, st, ttl, 0); !errors.Is(err, ErrSecondInstance) {
		t.Fatalf("start while a crashed holder's lease is current = %v, want ErrSecondInstance", err)
	}
	release3, err := claimSingleInstance(ctx, st, ttl, 2*ttl)
	if err != nil {
		t.Fatalf("start after a crashed holder's lease lapsed = %v", err)
	}
	release3()
}
