package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// forget-call-server names one server, refuses the configured one, counts before it drops
// anything, and drops only with -confirm. -unrecorded drops only the rooms recorded without a
// server, also while a server is configured, and only with -earlier-servers-shut-down.
func TestForgetCallServerCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KY_DB_DRIVER", "sqlite")
	t.Setenv("KY_DATA_DIR", dir)
	t.Setenv("KY_APP_URL", "http://127.0.0.1:8080")
	t.Setenv("KY_LIVEKIT_URL", "wss://LK.example.com/")
	t.Setenv("KY_LIVEKIT_API_KEY", "key")
	t.Setenv("KY_LIVEKIT_API_SECRET", "livekit-test-secret-0123456789-abcdef")
	cfg, err := config.LoadForMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(cfg.Database.DSN) != dir && !strings.HasPrefix(cfg.Database.DSN, dir) {
		t.Fatalf("test database at %q", cfg.Database.DSN)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().EnsureTenant(ctx, store.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().RecordCallIssuedRoom(ctx, store.CallIssuedRoom{TenantID: store.DefaultTenantID, LiveKitRoom: "ky_c_e2", RoomID: "room", CallID: "c", Server: "https://old.example.com"}, []string{"u1", "u2"}); err != nil {
		t.Fatal(err)
	}
	// Recorded by an older version: no server.
	if err := st.Chat().RecordCallIssuedRoom(ctx, store.CallIssuedRoom{TenantID: store.DefaultTenantID, LiveKitRoom: "ky_c_e1", RoomID: "room", CallID: "c"}, []string{"u3"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := runForgetCallServer(args, &out)
		return out.String(), err
	}
	if _, err := run("-url", "https://lk.example.com:443"); err == nil || !strings.Contains(err.Error(), "configured LiveKit server") {
		t.Fatalf("the configured server: %v", err)
	}
	if _, err := run("-url", "lk.example.com"); err == nil {
		t.Fatal("a URL naming no server was accepted")
	}
	if _, err := run(); err == nil {
		t.Fatal("no -url was accepted")
	}
	if _, err := run("-url", "https://old.example.com", "-unrecorded"); err == nil {
		t.Fatal("-url with -unrecorded was accepted")
	}
	if _, err := run("-unrecorded", "-confirm"); err == nil || !strings.Contains(err.Error(), "-earlier-servers-shut-down") {
		t.Fatalf("-unrecorded -confirm without the confirmation: %v", err)
	}
	if out, err := run("-unrecorded"); err != nil || !strings.Contains(out, "1 call rooms on no recorded server") || !strings.Contains(out, "naming 1 people") {
		t.Fatalf("unrecorded count: %q %v", out, err)
	}
	out, err := run("-url", "wss://old.example.com")
	if err != nil || !strings.Contains(out, "1 call rooms on https://old.example.com") || !strings.Contains(out, "naming 2 people") || !strings.Contains(out, "Nothing changed") {
		t.Fatalf("count: %q %v", out, err)
	}
	out, err = run("-url", "https://old.example.com", "-confirm")
	if err != nil || !strings.Contains(out, "Dropped 1 call rooms") {
		t.Fatalf("confirm: %q %v", out, err)
	}
	if out, err := run("-url", "https://old.example.com"); err != nil || !strings.Contains(out, "Nothing is queued") {
		t.Fatalf("after: %q %v", out, err)
	}
	if out, err := run("-unrecorded"); err != nil || !strings.Contains(out, "1 call rooms on no recorded server") {
		t.Fatalf("-url touched the unrecorded room: %q %v", out, err)
	}
	if out, err := run("-unrecorded", "-earlier-servers-shut-down", "-confirm"); err != nil || !strings.Contains(out, "Dropped 1 call rooms on no recorded server") {
		t.Fatalf("unrecorded confirm: %q %v", out, err)
	}
}

// Help is no error; a mistyped flag or an extra argument is. Each shows the usage once.
func TestForgetCallServerUsage(t *testing.T) {
	for arg, wantErr := range map[string]bool{"-h": false, "-help": false, "-ulr": true, "extra": true} {
		var out bytes.Buffer
		if err := runForgetCallServer([]string{arg}, &out); (err != nil) != wantErr {
			t.Errorf("%s: error %v, want one: %v", arg, err, wantErr)
		}
		if n := strings.Count(out.String(), "Usage: kymessages forget-call-server"); n != 1 {
			t.Errorf("%s: usage shown %d times, want once", arg, n)
		}
		if !strings.Contains(out.String(), "shut down for good") || !strings.Contains(out.String(), "-earlier-servers-shut-down") {
			t.Errorf("%s: usage %q", arg, out.String())
		}
	}
}

// While an instance runs (it holds the single_instance lease) nothing is forgotten, whatever the
// command's own environment says; nor the server the last start recorded as its own. A forget
// whose transaction fails part-way changes nothing and lets the instance start again.
func TestForgetCallServerNeedsTheInstanceStopped(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KY_DB_DRIVER", "sqlite")
	t.Setenv("KY_DATA_DIR", dir)
	t.Setenv("KY_APP_URL", "http://127.0.0.1:8080")
	cfg, err := config.LoadForMaintenance()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.Chat().EnsureTenant(ctx, store.DefaultTenantID); err != nil {
		t.Fatal(err)
	}
	const old, current = "https://old.example.com", "https://current.example.com"
	for _, server := range []string{old, current} {
		if err := st.Chat().RecordCallIssuedRoom(ctx, store.CallIssuedRoom{TenantID: store.DefaultTenantID, LiveKitRoom: "ky_" + server[8:11] + "_e2", RoomID: "room", CallID: "c", Server: server}, []string{"u1"}); err != nil {
			t.Fatal(err)
		}
	}
	// The last start used current, and is still running.
	if err := st.Settings().SetSetting(ctx, store.CallServerSettingKey, current); err != nil {
		t.Fatal(err)
	}
	running, err := claimSingleInstance(ctx, st, singleInstanceTTL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := forgetCallServer(ctx, st, store.CallRoomSet{Server: old}, true); !errors.Is(err, errInstanceRunning) {
		t.Fatalf("while running: %v", err)
	}
	running.release()

	if _, err := forgetCallServer(ctx, st, store.CallRoomSet{Server: current}, true); err == nil || !strings.Contains(err.Error(), "last started with") {
		t.Fatalf("the server the last start used: %v", err)
	}

	// Interrupted: the audit row cannot be written, so the whole forget rolls back.
	db, err := sql.Open("sqlite", cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, `ALTER TABLE audit_records RENAME TO audit_records_off`); err != nil {
		t.Fatal(err)
	}
	if _, err := forgetCallServer(ctx, st, store.CallRoomSet{Server: old}, true); err == nil {
		t.Fatal("a forget that could not be audited succeeded")
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE audit_records_off RENAME TO audit_records`); err != nil {
		t.Fatal(err)
	}
	if n, err := forgetCallServer(ctx, st, store.CallRoomSet{Server: old}, false); err != nil || n.Rooms != 1 {
		t.Fatalf("after the interrupted forget: %+v %v", n, err)
	}
	// The forget gave the lease back: an instance starts.
	again, err := claimSingleInstance(ctx, st, singleInstanceTTL, 0)
	if err != nil {
		t.Fatalf("instance after the forget: %v", err)
	}
	again.release()

	if n, err := forgetCallServer(ctx, st, store.CallRoomSet{Server: old}, true); err != nil || n.Rooms != 1 {
		t.Fatalf("forget once stopped: %+v %v", n, err)
	}
	// The current server's room is still there.
	hold := claimForTest(t, st)
	if n, err := st.Chat().ForgetCallRooms(ctx, store.CallRoomSet{Server: current}, hold, "test", false); err != nil || n.Rooms != 1 {
		t.Fatalf("the current server's room: %+v %v", n, err)
	}
}

// claimForTest takes the single_instance lease for the test's lifetime and names it for the store.
func claimForTest(t *testing.T, st store.Store) store.LeaseHold {
	t.Helper()
	l, err := claimSingleInstance(context.Background(), st, singleInstanceTTL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.release)
	return store.LeaseHold{Name: singleInstanceLease, Holder: l.holder, TTL: singleInstanceTTL}
}
