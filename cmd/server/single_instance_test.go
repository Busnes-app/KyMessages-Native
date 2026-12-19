package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/rtc"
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

	first, err := claimSingleInstance(ctx, st, ttl, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Held past its TTL by renewal: a second instance waiting longer than the TTL is refused.
	if _, err := claimSingleInstance(ctx, st, ttl, 2*ttl); !errors.Is(err, ErrSecondInstance) {
		t.Fatalf("second instance = %v, want ErrSecondInstance", err)
	}
	if !first.Held() {
		t.Fatal("the first instance stopped holding a lease it renews")
	}
	first.release()
	if first.Held() {
		t.Fatal("a released lease still reads as held")
	}
	release2, err := claimSingleInstance(ctx, st, ttl, 0)
	if err != nil {
		t.Fatalf("start after the first released = %v", err)
	}
	release2.release()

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
	release3.release()
}

// failingRenewals passes lease calls through until broken, then fails every one: the process
// that holds it can no longer reach the lease (a database outage, a partition, a hung pool).
type failingRenewals struct {
	leaseStore
	broken atomic.Bool
}

func (f *failingRenewals) AcquireLease(ctx context.Context, name, holder string, ttl time.Duration) (bool, error) {
	if f.broken.Load() {
		return false, errors.New("lease store unreachable")
	}
	return f.leaseStore.AcquireLease(ctx, name, holder, ttl)
}

// A process whose renewals fail past the lease TTL loses the lease: a second instance claims it,
// and from then on the first admits no call and mints no LiveKit token, and its Lost channel
// (which shuts the server down) is closed. Its renewals failing inside the TTL keep it serving.
func TestSingleInstanceLeaseLossFencesCalls(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const ttl = 900 * time.Millisecond

	firstStore := &failingRenewals{leaseStore: st}
	first, err := claimSingleInstance(ctx, firstStore, ttl, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.release)

	// The first process's call manager, fenced on its lease as main wires it.
	const org = "org-a"
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "standup", CreatedBy: "u1"}
	if err := st.Chat().CreateRoom(ctx, room, []string{"u1", "u2", "u3"}); err != nil {
		t.Fatal(err)
	}
	lk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	t.Cleanup(lk.Close)
	calls := chat.NewCallManager(st.Chat(), chat.NewHub(chat.NewMemoryBus()), rtc.NewClient(lk.URL, "testkey", "testsecret1234567890"), nil)
	calls.SetServingCheck(first.Held)
	join := func(user string) (*chat.JoinCallResponse, error) {
		return calls.Join(ctx, chat.JoinCallRequest{TenantID: org, RoomID: room.ID, UserID: user, DisplayName: user, Audio: true, ProtectIP: true})
	}
	if resp, err := join("u1"); err != nil || resp.LiveKitToken == "" {
		t.Fatalf("join while holding the lease = %+v, %v; want a token", resp, err)
	}

	firstStore.broken.Store(true)
	// A failed renewal inside the TTL is retried: still held, still serving.
	time.Sleep(ttl / 2)
	if !first.Held() {
		t.Fatal("one failed renewal inside the TTL already lost the lease")
	}
	select {
	case <-first.Lost():
		t.Fatal("lost inside the TTL")
	default:
	}

	// Past the TTL the database lets the lease go and a second instance takes it.
	second, err := claimSingleInstance(ctx, st, ttl, 3*ttl)
	if err != nil {
		t.Fatalf("second instance after the first's lease lapsed = %v", err)
	}
	t.Cleanup(second.release)
	if first.Held() {
		t.Fatal("the first instance still reads its lease as held after a second claimed it")
	}
	select {
	case <-first.Lost():
	case <-time.After(ttl):
		t.Fatal("Lost was not closed, so the first process would keep running")
	}
	if resp, err := join("u2"); !errors.Is(err, chat.ErrNotServing) || resp != nil {
		t.Fatalf("join after losing the lease = %+v, %v; want ErrNotServing and no token", resp, err)
	}
	if _, err := calls.ForceEscalate(ctx, room.ID, "u1", "test"); !errors.Is(err, chat.ErrNotServing) {
		t.Fatalf("escalation (migration tokens) after losing the lease = %v, want ErrNotServing", err)
	}

	// Its connection back does not revive it: past the TTL the lease stays lost.
	firstStore.broken.Store(false)
	time.Sleep(ttl / 2)
	if first.Held() {
		t.Fatal("the first instance took its lease back")
	}
	if !second.Held() {
		t.Fatal("the second instance lost its lease")
	}
}

// A renewal that finds another holder loses the lease at once, without waiting out the TTL.
func TestSingleInstanceLeaseTakenOverIsLostAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const ttl = 3 * time.Second
	first, err := claimSingleInstance(ctx, st, ttl, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.release)
	// Another holder takes the row (an operator cleared it, or a clock jump expired it).
	if err := st.ReleaseLease(ctx, singleInstanceLease, first.holder); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.AcquireLease(ctx, singleInstanceLease, "intruder", ttl); err != nil || !ok {
		t.Fatalf("intruder acquire = %v, %v", ok, err)
	}
	select {
	case <-first.Lost():
	case <-time.After(ttl / 2):
		t.Fatal("a renewal that found another holder did not lose the lease")
	}
	if first.Held() {
		t.Fatal("still held after another holder was found")
	}
}
