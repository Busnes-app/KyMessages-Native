package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// runBlockedCalls prints, per day, how many calls could not connect directly. It only reads, so
// it works next to a running server.
func runBlockedCalls(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("blocked-calls", flag.ContinueOnError)
	flags.SetOutput(out)
	days := flags.Int("days", 30, "how many days back, today included")
	flags.Usage = func() {
		fmt.Fprint(out, "Usage: kymessages blocked-calls [-days <n>]\n\n"+
			"Shows per day (UTC) how many direct calls had people who could not connect with each\n"+
			"other because a network blocks the direct link, and how many such pairs there were. A\n"+
			"call server is the remedy. Days without any are left out. No names are stored.\n\n")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return errors.New("invalid arguments")
	}
	if flags.NArg() > 0 || *days < 1 {
		flags.Usage()
		return errors.New("invalid arguments")
	}
	cfg, err := config.LoadForMaintenance()
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return fmt.Errorf("DB error: %w", err)
	}
	return errors.Join(printBlockedCalls(ctx, st, time.Now(), *days, out), st.Close())
}

func printBlockedCalls(ctx context.Context, st store.Store, now time.Time, days int, out io.Writer) error {
	list, err := st.Chat().BlockedCalls(ctx, now.AddDate(0, 0, 1-days))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%-10s %6s %6s\n", "day", "calls", "pairs")
	var calls, pairs int64
	for _, d := range list {
		fmt.Fprintf(out, "%-10s %6d %6d\n", d.Day, d.Calls, d.Pairs)
		calls, pairs = calls+d.Calls, pairs+d.Pairs
	}
	_, err = fmt.Fprintf(out, "%-10s %6d %6d\n", "total", calls, pairs)
	return err
}
