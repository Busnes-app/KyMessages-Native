package store

import (
	"bytes"
	"context"
	"database/sql"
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

// Every connection of both pools has the time limits, and ends a transaction its replica abandoned.
func TestPostgresIdleTransactionTimeout(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only")
	}
	ctx := context.Background()
	timeouts := func(db *sql.DB) {
		t.Helper()
		for range 3 { // a new connection each time
			c, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for name, want := range pgTimeouts {
				var got string
				if err := c.QueryRowContext(ctx, `SHOW `+name).Scan(&got); err != nil || got != want {
					t.Fatalf("%s = %q (%v), want %q", name, got, err, want)
				}
			}
		}
	}
	cfg.ReadReplicaDSN = cfg.DSN
	st, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := st.(*SQLStore)
	timeouts(s.db)
	timeouts(s.readDB)

	u, err := url.Parse(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("idle_in_transaction_session_timeout", "300ms")
	u.RawQuery = q.Encode()

	// What it is for: the row a vanished replica had locked is free again.
	db, err := openPGPool(u.String(), 5, 5, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, `CREATE TABLE abandoned (id INT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO abandoned VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE abandoned SET id = 2`); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := db.ExecContext(wait, `UPDATE abandoned SET id = 3 WHERE id = 1`); err != nil {
		t.Fatalf("the abandoned transaction still holds the row: %v", err)
	}
	if err := tx.Commit(); err == nil {
		t.Fatal("the abandoned transaction committed")
	}

	// The connection PostgreSQL ended is not used again, not even by a pool that has no other.
	one, err := openPGPool(u.String(), 1, 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = one.Close() })
	paused, err := one.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ended, next int
	if err := paused.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	for alive := true; alive; time.Sleep(20 * time.Millisecond) {
		if err := db.QueryRowContext(wait, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, ended).Scan(&alive); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := paused.ExecContext(ctx, `SELECT 1`); err == nil {
		t.Fatal("a statement succeeded in a transaction PostgreSQL had ended")
	}
	_ = paused.Rollback()
	if err := one.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&next); err != nil || next == ended {
		t.Fatalf("the pool kept the ended connection: backend %d, then %d (%v)", ended, next, err)
	}
}

var pgTimeouts = map[string]string{
	"idle_in_transaction_session_timeout": pgIdleTxTimeout,
	"lock_timeout":                        pgLockTimeout,
	"statement_timeout":                   pgStatementTimeout,
}

// The operator's own timeouts are kept wherever they are set, and so is a 0 (no timeout); the
// others still apply.
func TestPostgresTimeoutsAreTheOperators(t *testing.T) {
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only")
	}
	t.Setenv("PGOPTIONS", "")
	ctx := context.Background()
	admin, err := sql.Open("pgx", cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	exec := func(stmt string) {
		t.Helper()
		if _, err := admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var database string
	if err := admin.QueryRowContext(ctx, `SELECT current_database()`).Scan(&database); err != nil {
		t.Fatal(err)
	}
	role := database + "_role"
	exec(`CREATE ROLE "` + role + `" LOGIN PASSWORD 'pw'`)
	t.Cleanup(func() { _, _ = admin.ExecContext(ctx, `DROP ROLE "`+role+`"`) })
	u, err := url.Parse(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "pw")
	check := func(where, dsn, chosen, value string) {
		t.Helper()
		db, err := openPGPool(dsn, 1, 1, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for name, want := range pgTimeouts {
			if name == chosen {
				want = value
			}
			var got string
			if err := db.QueryRowContext(ctx, `SHOW `+name).Scan(&got); err != nil || got != want {
				t.Errorf("%s chosen in %s: %s = %q (%v), want %q", chosen, where, name, got, err, want)
			}
		}
	}
	check("nowhere", u.String(), "", "")
	for name := range pgTimeouts {
		for _, v := range []string{"0", "5min"} {
			withDSN := *u
			q := withDSN.Query()
			q.Set(name, v)
			withDSN.RawQuery = q.Encode()
			check("DSN", withDSN.String(), name, v)

			t.Setenv("PGOPTIONS", "-c "+name+"="+v)
			check("PGOPTIONS", u.String(), name, v)
			t.Setenv("PGOPTIONS", "")

			for where, target := range map[string]string{
				"database":         `DATABASE "` + database + `"`,
				"role":             `ROLE "` + role + `"`,
				"role in database": `ROLE "` + role + `" IN DATABASE "` + database + `"`,
			} {
				exec(`ALTER ` + target + ` SET ` + name + ` = '` + v + `'`)
				check(where, u.String(), name, v)
				exec(`ALTER ` + target + ` RESET ` + name)
			}
		}
	}
	check("nowhere again", u.String(), "", "")
}

// The timeout's statement is part of opening a connection, so it is bounded like the dial: a
// server that lets the connection in and then stops answering must not hold the pool's opener.
func TestPostgresConnectionSetupIsBounded(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	if cfg.Driver != "postgres" {
		t.Skip("PostgreSQL only")
	}
	u, err := url.Parse(cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	target := u.Host
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			go func() { _, _ = copyAndClose(c, s) }()
			go func() { // forwards the login, then drops the first statement and all after it
				defer s.Close()
				buf := make([]byte, 32<<10)
				for stalled := false; ; {
					n, err := c.Read(buf)
					stalled = stalled || bytes.Contains(buf[:n], []byte("set_config"))
					if err != nil {
						return
					}
					if !stalled {
						_, _ = s.Write(buf[:n])
					}
				}
			}()
		}
	}()
	u.Host = ln.Addr().String()
	q := u.Query()
	q.Set("connect_timeout", "1")
	u.RawQuery = q.Encode()
	db, err := openPGPool(u.String(), 1, 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	done := make(chan error, 1)
	go func() { done <- db.PingContext(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the connection was used without its timeout")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("opening a connection hung on a server that stopped answering")
	}
}
