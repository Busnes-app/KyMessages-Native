package store

import (
	"context"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/jackc/pgx/v5/stdlib"
)

// holdingLink forwards TCP to target; while hold is set it accepts new connections and never
// answers them, as a saturated router does.
type holdingLink struct {
	hold  atomic.Bool
	mu    sync.Mutex
	conns []net.Conn
}

func newHoldingLink(t *testing.T, target string) (*holdingLink, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &holdingLink{}
	t.Cleanup(func() {
		_ = ln.Close()
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, c := range l.conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.mu.Lock()
			l.conns = append(l.conns, c)
			l.mu.Unlock()
			if l.hold.Load() {
				continue // accepted, never answered
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			l.mu.Lock()
			l.conns = append(l.conns, s)
			l.mu.Unlock()
			go func() { _, _ = copyAndClose(s, c) }()
			go func() { _, _ = copyAndClose(c, s) }()
		}
	}()
	return l, ln.Addr().String()
}

func copyAndClose(dst, src net.Conn) (int64, error) {
	defer dst.Close()
	defer src.Close()
	var n int64
	buf := make([]byte, 32<<10)
	for {
		k, err := src.Read(buf)
		if k > 0 {
			if _, werr := dst.Write(buf[:k]); werr != nil {
				return n, werr
			}
			n += int64(k)
		}
		if err != nil {
			return n, err
		}
	}
}

// A connection the pool opens for waiting callers must not hang for good on a server that
// accepts and never answers: database/sql dials those in one background goroutine with no
// deadline of its own, so the dial's own limit is all that frees the slot. Callers then get an
// answer within the connect timeout, and the pool recovers once the server answers again.
func TestPostgresPoolDialIsBounded(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only")
	}
	u, err := url.Parse(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	link, addr := newHoldingLink(t, u.Host)
	u.Host = addr
	db, err := openPGPool(u.String(), 1, 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	held, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := held.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	// Two callers wait for the only connection.
	const patience = 20 * time.Second
	type answer struct {
		err   error
		after time.Duration
	}
	answers := make(chan answer, 2)
	start := time.Now()
	for range 2 {
		go func() {
			qctx, cancel := context.WithTimeout(ctx, patience)
			defer cancel()
			var one int
			err := db.QueryRowContext(qctx, `SELECT 1`).Scan(&one)
			answers <- answer{err, time.Since(start)}
		}()
	}
	for db.Stats().WaitCount < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	// The held connection dies while new dials are held: the pool replaces it from its opener.
	link.hold.Store(true)
	if err := held.Raw(func(dc any) error { return dc.(*stdlib.Conn).Conn().Close(ctx) }); err != nil {
		t.Fatal(err)
	}
	_ = held.Close()
	time.Sleep(time.Second)
	link.hold.Store(false)

	ok := 0
	for range 2 {
		a := <-answers
		if a.after > pgConnectTimeout+3*time.Second {
			t.Fatalf("a caller waited %s for a connection: %v", a.after, a.err)
		}
		if a.err == nil {
			ok++
		}
	}
	if ok == 0 {
		t.Fatal("no caller got a connection once the server answered again")
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("pool did not recover: %v", err)
	}
}

func TestPostgresConnectTimeoutIsTheOperators(t *testing.T) {
	t.Setenv("PGCONNECT_TIMEOUT", "")
	for dsn, want := range map[string]time.Duration{
		"postgres://u:p@h/db":                                     pgConnectTimeout,
		"postgres://u:p@h/db?sslmode=disable":                     pgConnectTimeout,
		"postgres://u:p@h/db?connect_timeout=0":                   0,
		"postgresql://u:p@h/db?sslmode=disable&connect_timeout=0": 0,
		"postgres://u:p@h/db?connect_timeout=9":                   9 * time.Second,
		"postgres://u:p?connect_timeout=0@h/db":                   pgConnectTimeout,
		"postgres://u:p?x@h/db?connect_timeout=0":                 0,
		"postgres://h?connect_timeout=0":                          0,
		"host=h dbname=db":                                        pgConnectTimeout,
		"host=h connect_timeout=0":                                0,
		"connect_timeout = 3 host=h":                              3 * time.Second,
		"host=h password='a connect_timeout=0'":                   pgConnectTimeout,
	} {
		cfg, err := pgConfig(dsn)
		if err != nil {
			t.Fatalf("%s: %v", dsn, err)
		}
		if cfg.ConnectTimeout != want {
			t.Errorf("%s: connect timeout %v, want %v", dsn, cfg.ConnectTimeout, want)
		}
	}
	t.Setenv("PGCONNECT_TIMEOUT", "0")
	cfg, err := pgConfig("postgres://u:p@h/db")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnectTimeout != 0 {
		t.Fatalf("PGCONNECT_TIMEOUT=0: connect timeout %v", cfg.ConnectTimeout)
	}
}
