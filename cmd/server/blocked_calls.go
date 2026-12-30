package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// runBlockedCalls prints, per day, how many direct calls there were and how many could not connect. It only reads, so
// it works next to a running server.
func runBlockedCalls(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("blocked-calls", flag.ContinueOnError)
	flags.SetOutput(out)
	days := flags.Int("days", 30, "how many days back, today included")
	flags.Usage = func() {
		fmt.Fprint(out, "Usage: kymessages blocked-calls [-days <n>]\n\n"+
			"Shows per day (UTC, when the people first tried) in how many direct calls at least two\n"+
			"people tried to connect, how many of those had people who could not because a network\n"+
			"blocks the direct link, their share, and how many such pairs there were. A call server\n"+
			"is the remedy. Each server counts at most 20 calls a day per person and room; the others\n"+
			"are in none of the numbers, and neither are calls that another server took over before\n"+
			"two people tried. Days without any are left out. Days on which an older version counted\n"+
			"blocked calls have no share, and neither has a total with such a day: ask for fewer days.\n"+
			"No names are stored.\n\n")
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
	return writeBlockedCalls(out, list)
}

func writeBlockedCalls(out io.Writer, list []store.BlockedCallsDay) error {
	fmt.Fprintf(out, "%-10s %7s %7s %7s %7s\n", "day", "calls", "blocked", "share", "pairs")
	line := func(d store.BlockedCallsDay) error {
		tried, share := "-", "-"
		if d.Whole {
			tried, share = strconv.FormatInt(d.Tried, 10), fmt.Sprintf("%.1f%%", 100*float64(d.Blocked)/float64(d.Tried))
		}
		_, err := fmt.Fprintf(out, "%-10s %7s %7d %7s %7d\n", d.Day, tried, d.Blocked, share, d.Pairs)
		return err
	}
	total := store.BlockedCallsDay{Day: "total", Whole: len(list) > 0}
	for _, d := range list {
		if err := line(d); err != nil {
			return err
		}
		total.Tried, total.Blocked, total.Pairs = total.Tried+d.Tried, total.Blocked+d.Blocked, total.Pairs+d.Pairs
		total.Whole = total.Whole && d.Whole
	}
	return line(total)
}
