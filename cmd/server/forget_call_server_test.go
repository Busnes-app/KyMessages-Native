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
// anything, and drops only with -confirm.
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
	var help bytes.Buffer
	_ = runForgetCallServer([]string{"-h"}, &help)
	if !strings.Contains(help.String(), "shut down for good") {
		t.Fatalf("help: %q", help.String())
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
	if _, err := forgetCallServer(ctx, st, old, true); !errors.Is(err, errInstanceRunning) {
		t.Fatalf("while running: %v", err)
	}
	running.release()

	if _, err := forgetCallServer(ctx, st, current, true); err == nil || !strings.Contains(err.Error(), "last started with") {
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
	if _, err := forgetCallServer(ctx, st, old, true); err == nil {
		t.Fatal("a forget that could not be audited succeeded")
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE audit_records_off RENAME TO audit_records`); err != nil {
		t.Fatal(err)
	}
	if n, err := st.Chat().ForgetCallServer(ctx, old, "test", false, false); err != nil || n.Rooms != 1 {
		t.Fatalf("after the interrupted forget: %+v %v", n, err)
	}
	// The forget gave the lease back: an instance starts.
	again, err := claimSingleInstance(ctx, st, singleInstanceTTL, 0)
	if err != nil {
		t.Fatalf("instance after the forget: %v", err)
	}
	again.release()

	if n, err := forgetCallServer(ctx, st, old, true); err != nil || n.Rooms != 1 {
		t.Fatalf("forget once stopped: %+v %v", n, err)
	}
	if n, err := st.Chat().ForgetCallServer(ctx, current, "test", false, false); err != nil || n.Rooms != 1 {
		t.Fatalf("the current server's room: %+v %v", n, err)
	}
}
