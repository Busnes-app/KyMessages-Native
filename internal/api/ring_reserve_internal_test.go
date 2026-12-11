package api

import (
	"fmt"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// reserveWake admits a wake once, at most wakeTenantMax per org and wakeSenders in all.
func TestRingReserveWakeCaps(t *testing.T) {
	s := &Server{}
	w := store.DueWake{ID: "w0", Tenant: "a"}
	if !s.reserveWake(w) || s.reserveWake(w) {
		t.Fatal("a wake in flight was reserved twice")
	}
	for i := 1; i < wakeTenantMax; i++ {
		if !s.reserveWake(store.DueWake{ID: fmt.Sprintf("w%d", i), Tenant: "a"}) {
			t.Fatalf("org a refused at %d", i)
		}
	}
	if s.reserveWake(store.DueWake{ID: "wx", Tenant: "a"}) {
		t.Fatal("org a went past its cap")
	}
	n := wakeTenantMax
	for i := 0; n < wakeSenders; i++ {
		if !s.reserveWake(store.DueWake{ID: fmt.Sprintf("o%d", i), Tenant: fmt.Sprintf("org%d", i/wakeTenantMax)}) {
			t.Fatalf("refused below the pod cap at %d", n)
		}
		n++
	}
	if s.reserveWake(store.DueWake{ID: "late", Tenant: "fresh"}) {
		t.Fatal("went past the pod cap")
	}
	s.releaseWake(w)
	if !s.reserveWake(store.DueWake{ID: "wy", Tenant: "a"}) || len(s.wakeOrgs) != wakeSenders/wakeTenantMax {
		t.Fatalf("release did not free a slot: %v", s.wakeOrgs)
	}
}
