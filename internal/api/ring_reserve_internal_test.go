package api

import (
	"fmt"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// reserveWake admits a wake once, at most wakeUserMax per member, wakeTenantMax per org and
// wakeSenders in all.
func TestRingReserveWakeCaps(t *testing.T) {
	s := &Server{}
	w := store.DueWake{ID: "w0", Tenant: "a", User: "u0"}
	if !s.reserveWake(w) || s.reserveWake(w) {
		t.Fatal("a wake in flight was reserved twice")
	}
	if !s.reserveWake(store.DueWake{ID: "w0b", Tenant: "a", User: "u0"}) || s.reserveWake(store.DueWake{ID: "w0c", Tenant: "a", User: "u0"}) {
		t.Fatal("one member's devices went past their cap")
	}
	if !s.reserveWake(store.DueWake{ID: "w0d", Tenant: "b", User: "u0"}) {
		t.Fatal("the same user id in another org shared the cap")
	}
	s.releaseWake(store.DueWake{ID: "w0d", Tenant: "b", User: "u0"})
	for i := 1; i < wakeTenantMax-1; i++ {
		if !s.reserveWake(store.DueWake{ID: fmt.Sprintf("w%d", i), Tenant: "a", User: fmt.Sprintf("u%d", i)}) {
			t.Fatalf("org a refused at %d", i)
		}
	}
	if s.reserveWake(store.DueWake{ID: "wx", Tenant: "a", User: "fresh"}) {
		t.Fatal("org a went past its cap")
	}
	n := wakeTenantMax
	for i := 0; n < wakeSenders; i++ {
		if !s.reserveWake(store.DueWake{ID: fmt.Sprintf("o%d", i), Tenant: fmt.Sprintf("org%d", i/wakeTenantMax), User: fmt.Sprintf("v%d", i)}) {
			t.Fatalf("refused below the pod cap at %d", n)
		}
		n++
	}
	if s.reserveWake(store.DueWake{ID: "late", Tenant: "fresh", User: "late"}) {
		t.Fatal("went past the pod cap")
	}
	s.releaseWake(w)
	if !s.reserveWake(store.DueWake{ID: "wy", Tenant: "a", User: "u0"}) || len(s.wakeOrgs) != wakeSenders/wakeTenantMax {
		t.Fatalf("release did not free a slot: %v", s.wakeOrgs)
	}
	if s.wakeUsers["a\x00u0"] != 2 {
		t.Fatalf("member count after release and reserve: %v", s.wakeUsers)
	}
}
