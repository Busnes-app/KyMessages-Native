package main

import (
	"bytes"
	"context"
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
