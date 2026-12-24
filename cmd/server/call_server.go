package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const callServerUsage = `Usage: kymessages call-server status
       kymessages call-server close <id> --from <generation>
       kymessages call-server prepare <id> --fenced <old id> --from <generation>
       kymessages call-server prepare <id> --restarted --from <generation>
       kymessages call-server prepare <id> --from <generation>     (only the very first one)
       kymessages call-server open <id> --from <generation>

Switches the call servers of KY_CALL_SERVERS_FILE. It works while KyMessages runs. --from is the
generation that "status" shows; every command that applies raises it by one. Repeating a command
changes nothing, and a late one is refused.

  close    Nobody new gets in; calls on the server end. Direct calls go on.
  prepare  Moves to a server for test calls. --fenced: the old server is proven to be powered off.
           --restarted: LiveKit on this same server was restarted. Both make every room of the
           old server count as gone, so you confirm them by typing that server's ID.
  open     Lets people in, once a test call passed in this generation in the last 10 minutes.
`

// runCallServer is `kymessages call-server`: it shows or switches which call server of a hosted cell is
// active (store SwitchCallServer).
func runCallServer(args []string, in io.Reader, out io.Writer) error {
	usage := func(reason string) error { return fmt.Errorf("%s\n\n%s", reason, callServerUsage) }
	if len(args) == 0 {
		return usage("name a command")
	}
	cmd := store.CallServerCommand{Op: args[0], From: -1}
	switch cmd.Op {
	case "status":
		if len(args) > 1 {
			return usage("status takes no arguments")
		}
	case "close", "prepare", "open":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return usage(cmd.Op + " needs a server ID")
		}
		cmd.Server = args[1]
		flags := flag.NewFlagSet("call-server "+cmd.Op, flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		flags.Int64Var(&cmd.From, "from", -1, "")
		if cmd.Op == "prepare" {
			flags.StringVar(&cmd.Fenced, "fenced", "", "")
			flags.BoolVar(&cmd.Restarted, "restarted", false, "")
		}
		if err := flags.Parse(args[2:]); err != nil {
			return usage(err.Error())
		}
		switch {
		case flags.NArg() > 0:
			return usage("unexpected " + flags.Arg(0))
		case cmd.From < 0:
			return usage(cmd.Op + " needs --from <generation>")
		case cmd.Fenced != "" && cmd.Restarted:
			return usage("give either --fenced or --restarted")
		}
	default:
		return usage("unknown command " + cmd.Op)
	}
	cfg, err := config.LoadForMaintenance()
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}
	known := make([]string, 0, len(cfg.RTC.CallServers))
	for _, s := range cfg.RTC.CallServers {
		known = append(known, s.ID)
	}
	if len(known) == 0 {
		return errors.New("KY_CALL_SERVERS_FILE is not set: there is nothing to switch")
	}
	// close takes any ID: the active server may have left the file.
	if cmd.Server != "" && cmd.Op != "close" && !slices.Contains(known, cmd.Server) {
		return fmt.Errorf("KY_CALL_SERVERS_FILE has no server %q (it has %s)", cmd.Server, strings.Join(known, ", "))
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return fmt.Errorf("DB error: %w", err)
	}
	defer st.Close()
	return applyCallServer(ctx, st, cmd, in, out)
}

// applyCallServer shows the active call server or runs cmd, asking for a confirmation where it
// makes rooms count as gone.
func applyCallServer(ctx context.Context, st store.Store, cmd store.CallServerCommand, in io.Reader, out io.Writer) error {
	if cmd.Op == "status" {
		state, err := st.Chat().CallServer(ctx)
		if err != nil {
			return err
		}
		printCallServer(out, state)
		load, err := st.Chat().CallServerWork(ctx)
		if err != nil {
			return err
		}
		for _, l := range load {
			if l.Server == "" {
				l.Server = "without a call server (from KY_LIVEKIT_URL)"
			}
			fmt.Fprintf(out, "%s: calls %d, people %d, rooms still to be ended %d\n", l.Server, l.Calls, l.Seats, l.Retirements)
		}
		return nil
	}
	if gone := cmd.Fenced; gone != "" || cmd.Restarted {
		say := "powered off, and that nothing can reach it"
		if cmd.Restarted {
			gone, say = cmd.Server, "restarted since it was closed"
		}
		fmt.Fprintf(out, "Type %s to confirm that it is %s: ", gone, say)
		line, _ := bufio.NewReader(in).ReadString('\n')
		if strings.TrimSpace(line) != gone {
			return errors.New("not confirmed; nothing was changed")
		}
		fmt.Fprintln(out)
	}
	state, done, err := st.Chat().SwitchCallServer(ctx, cmd)
	var refused *store.CallServerRefused
	if errors.As(err, &refused) {
		return fmt.Errorf("refused, nothing was changed: %w", err)
	}
	if err != nil {
		return fmt.Errorf("the answer is unknown, check with status and repeat the same command: %w", err)
	}
	if !done {
		fmt.Fprintln(out, "This command was applied before; nothing was changed.")
	}
	printCallServer(out, state)
	return nil
}

func printCallServer(out io.Writer, s store.CallServerState) {
	server := s.Server
	if server == "" {
		server = "none yet"
	}
	fmt.Fprintf(out, "active: %s\nstate: %s\ngeneration: %d\n", server, s.State, s.Generation)
	if s.TestedGeneration == s.Generation && s.TestedAt > 0 {
		fmt.Fprintf(out, "test call passed: %s\n", time.UnixMilli(s.TestedAt).UTC().Format(time.RFC3339))
	}
}
