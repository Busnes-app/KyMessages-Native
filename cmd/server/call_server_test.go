package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// The commands of a whole switch, each with what the operator reads. A prepare that makes rooms
// count as gone waits for the server's ID.
func TestCallServerCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, c := range []struct {
		cmd         store.CallServerCommand
		typed, want string
		fails       bool
	}{
		{cmd: store.CallServerCommand{Op: "status"}, want: "active: none yet\nstate: closed\ngeneration: 0\n"},
		{cmd: store.CallServerCommand{Op: "prepare", Server: "a"}, want: "active: a\nstate: testing\ngeneration: 1\n"},
		{cmd: store.CallServerCommand{Op: "open", Server: "a", From: 1}, want: "refused, nothing was changed", fails: true},
		{cmd: store.CallServerCommand{Op: "close", Server: "a", From: 1}, want: "active: a\nstate: closed\ngeneration: 2\n"},
		{cmd: store.CallServerCommand{Op: "close", Server: "a", From: 1}, want: "This command was applied before; nothing was changed.\nactive: a\nstate: closed\ngeneration: 2\n"},
		{cmd: store.CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 2}, typed: "b\n", want: "not confirmed; nothing was changed", fails: true},
		{cmd: store.CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 2}, want: "not confirmed; nothing was changed", fails: true},
		{cmd: store.CallServerCommand{Op: "prepare", Server: "b", Fenced: "a", From: 2}, typed: "a\n", want: "Type a to confirm that it is powered off, and that nothing can reach it: \nactive: b\nstate: testing\ngeneration: 3\n"},
		{cmd: store.CallServerCommand{Op: "close", Server: "b", From: 3}, want: "active: b\nstate: closed\ngeneration: 4\n"},
		{cmd: store.CallServerCommand{Op: "prepare", Server: "b", Restarted: true, From: 4}, typed: "yes\n", want: "not confirmed; nothing was changed", fails: true},
		{cmd: store.CallServerCommand{Op: "prepare", Server: "b", Restarted: true, From: 4}, typed: "b\n", want: "Type b to confirm that it is restarted since it was closed: \nactive: b\nstate: testing\ngeneration: 5\n"},
	} {
		var out bytes.Buffer
		err := applyCallServer(ctx, st, c.cmd, strings.NewReader(c.typed), &out)
		if c.fails {
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%s, typed %q: %v; want %q", c.cmd, c.typed, err, c.want)
			}
			continue
		}
		if err != nil || out.String() != c.want {
			t.Fatalf("%s, typed %q: %q, %v; want %q", c.cmd, c.typed, out.String(), err, c.want)
		}
	}
	if err := st.Chat().RecordCallServerTest(ctx, 5); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := applyCallServer(ctx, st, store.CallServerCommand{Op: "status"}, nil, &out); err != nil || !strings.Contains(out.String(), "generation: 5\ntest call passed: 20") {
		t.Errorf("%q %v", out.String(), err)
	}
}

// Mistyped commands are refused before anything is opened.
func TestCallServerUsage(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{
		"":                   "name a command",
		"switch b --from 1":  "unknown command switch",
		"status a":           "status takes no arguments",
		"close":              "close needs a server ID",
		"close --from 1":     "close needs a server ID",
		"close a":            "close needs --from",
		"close a --from x":   "invalid value",
		"close a --from 1 b": "unexpected b",
		"close a --fenced b": "not defined: -fenced",
		"open a --restarted": "not defined: -restarted",
		"prepare a --from 1 --fenced b --restarted": "either --fenced or --restarted",
	} {
		err := runCallServer(strings.Fields(args), strings.NewReader(""), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "Usage: kymessages call-server") {
			t.Errorf("%q: %v; want %q", args, err, want)
		}
	}
}

// The active server can be closed after it has left the file, and "status" names what no server of
// the file can end. No other command takes an ID that is not in the file.
func TestCallServerThatLeftTheFile(t *testing.T) {
	dbCfg := testdb.Config(t)
	if dbCfg.Driver != "postgres" {
		t.Skip("multi mode requires PostgreSQL")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, _, err := st.Chat().SwitchCallServer(ctx, store.CallServerCommand{Op: "prepare", Server: "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().QueueCallEviction(ctx, store.CallEviction{TenantID: "org", LiveKitRoom: "older"}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := func(name, text string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	secret := strings.Repeat("s", 32)
	servers := file("servers.json", fmt.Sprintf(`{"servers":[{"id":"b","url":"wss://b.example.test","admin_url":"https://admin-b.example.test","key_file":%q}],"test_secret_file":%q}`, file("b.key", "key: "+secret), file("test", secret)))
	for key, value := range map[string]string{"KY_DATA_DIR": dir, "KY_DB_DRIVER": dbCfg.Driver, "KY_DB_DSN": dbCfg.DSN, "KY_APP_URL": "http://127.0.0.1:8080", "KY_TENANCY_MODE": "multi", "KY_STAFF_ORG_ID": "00000000-0000-4000-8000-000000000001", "KY_SESSION_SECRET": "maintenance-session-secret-0123456789", "KY_ENCRYPTION_KEY": strings.Repeat("ab", 32), "KY_PUSH_ENABLED": "false", "KY_CELLS": "us-east-2", "PUSH_RELAY_URL": "", "APNS_RELAY_URL": "", "KY_CALL_SERVERS_FILE": servers} {
		t.Setenv(key, value)
	}
	run := func(args string) (string, error) {
		var out bytes.Buffer
		err := runCallServer(strings.Fields(args), strings.NewReader("gone\n"), &out)
		return out.String(), err
	}
	for _, args := range []string{"open gone --from 1", "prepare gone --restarted --from 2"} {
		if _, err := run(args); err == nil || !strings.Contains(err.Error(), `has no server "gone" (it has b)`) {
			t.Errorf("%s: %v", args, err)
		}
	}
	if _, err := run("close b --from 1"); err == nil || !strings.Contains(err.Error(), `the active call server is "gone"`) {
		t.Errorf("close another: %v", err)
	}
	if out, err := run("status"); err != nil || !strings.Contains(out, "without a call server (from KY_LIVEKIT_URL): calls 0, people 0, rooms still to be ended 1\n") {
		t.Errorf("status: %q %v", out, err)
	}
	if out, err := run("close gone --from 1"); err != nil || !strings.Contains(out, "state: closed\ngeneration: 2\n") {
		t.Errorf("close: %q %v", out, err)
	}
	if out, err := run("prepare b --fenced gone --from 2"); err != nil || !strings.Contains(out, "active: b\nstate: testing\n") {
		t.Errorf("prepare: %q %v", out, err)
	}
}
