package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// dbNowMillis is the database clock in Unix milliseconds. Leases compare against it, never a
// replica's clock, so skew between hosts cannot give two replicas one lease.
func (s *SQLStore) dbNowMillis() string {
	if s.driver == "postgres" {
		return `CAST(EXTRACT(EPOCH FROM clock_timestamp()) * 1000 AS BIGINT)`
	}
	return `CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)`
}

// AcquireLease takes or renews the named job lease for holder until ttl from now. It wins
// only if the lease is free, expired or already holder's; exactly one row changes then.
func (s *SQLStore) AcquireLease(ctx context.Context, name, holder string, ttl time.Duration) (bool, error) {
	now := s.dbNowMillis()
	res, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO job_leases (name, holder, expires_at) VALUES (?, ?, `+now+` + ?)
ON CONFLICT (name) DO UPDATE SET holder = excluded.holder, expires_at = excluded.expires_at
WHERE job_leases.expires_at < `+now+` OR job_leases.holder = excluded.holder`), name, holder, ttl.Milliseconds())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReleaseLease releases only this holder's lease. An expired holder cannot release
// a successor's lease, and repeating a completed release is harmless.
func (s *SQLStore) ReleaseLease(ctx context.Context, name, holder string) error {
	_, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM job_leases WHERE name = ? AND holder = ?`), name, holder)
	return err
}

// Lease names one job lease and who takes or gives it up.
type Lease struct{ Name, Holder string }

// A lease row is only ever locked for one statement, so a skipped one is tried again shortly;
// one locked for longer is left out, and costs the whole batch leaseLockTries waits at most.
const (
	leaseLockTries = 5
	leaseLockWait  = 20 * time.Millisecond
)

// AcquireLeases is AcquireLease for many leases in one statement: it returns the names now held.
// On PostgreSQL it never waits for a row another transaction has locked: that lease is not
// returned (after leaseLockTries), and holds up no other.
func (s *SQLStore) AcquireLeases(ctx context.Context, leases []Lease, ttl time.Duration) (held []string, err error) {
	now := s.dbNowMillis()
	err = s.eachUnlocked(ctx, leases, `j.expires_at < `+now+` OR j.holder = v.holder`, func(with string, args []any) error {
		rows, err := s.db.QueryContext(ctx, s.rebind(with+`, free AS (SELECT name FROM job_leases WHERE name IN (SELECT name FROM v)`+s.skipLocked()+`)
INSERT INTO job_leases (name, holder, expires_at) SELECT v.name, v.holder, `+now+` + CAST(? AS BIGINT) FROM v
WHERE v.name IN (SELECT name FROM free) OR NOT EXISTS (SELECT 1 FROM job_leases j WHERE j.name = v.name)
ON CONFLICT (name) DO UPDATE SET holder = excluded.holder, expires_at = excluded.expires_at
WHERE job_leases.expires_at < `+now+` OR job_leases.holder = excluded.holder RETURNING name`), append(args, ttl.Milliseconds())...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			held = append(held, name)
		}
		return rows.Err()
	}, func(l Lease) bool { return slices.Contains(held, l.Name) })
	return held, err
}

// ReleaseLeases is ReleaseLease for many leases in one statement. Like AcquireLeases it leaves out
// a locked row: that lease ends by itself.
func (s *SQLStore) ReleaseLeases(ctx context.Context, leases []Lease) error {
	return s.eachUnlocked(ctx, leases, `j.holder = v.holder`, func(with string, args []any) error {
		_, err := s.db.ExecContext(ctx, s.rebind(with+` DELETE FROM job_leases WHERE name IN (SELECT name FROM job_leases WHERE (name, holder) IN (SELECT name, holder FROM v)`+s.skipLocked()+`)`), args...)
		return err
	}, func(Lease) bool { return false })
}

// eachUnlocked runs pass on leases, which with and args make the table v (name, holder), and on
// PostgreSQL again on those it left undone although open (a condition on the lease row j and v)
// says it should have done them: another transaction had their rows locked.
func (s *SQLStore) eachUnlocked(ctx context.Context, leases []Lease, open string, pass func(with string, args []any) error, done func(Lease) bool) error {
	leases = slices.Clone(leases)
	// In name order, so two batches that insert the same new rows do not wait on each other in turn.
	slices.SortFunc(leases, func(a, b Lease) int { return strings.Compare(a.Name, b.Name) })
	leases = slices.Compact(leases)
	for try := 0; len(leases) > 0; try++ {
		with, args := leaseTable(leases)
		if err := pass(with, args); err != nil || s.driver != "postgres" {
			return err
		}
		if leases = slices.DeleteFunc(leases, done); len(leases) == 0 || try == leaseLockTries {
			return nil
		}
		with, args = leaseTable(leases)
		rows, err := s.db.QueryContext(ctx, s.rebind(with+` SELECT v.name, v.holder FROM v JOIN job_leases j ON j.name = v.name WHERE `+open+` ORDER BY v.name`), args...)
		if err != nil {
			return err
		}
		leases = leases[:0]
		for rows.Next() {
			var l Lease
			if err := rows.Scan(&l.Name, &l.Holder); err != nil {
				rows.Close()
				return err
			}
			leases = append(leases, l)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil || len(leases) == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(leaseLockWait):
		}
	}
	return nil
}

func leaseTable(leases []Lease) (with string, args []any) {
	args = make([]any, 0, 2*len(leases)+1)
	for _, l := range leases {
		args = append(args, l.Name, l.Holder)
	}
	return `WITH v (name, holder) AS (VALUES ` + strings.TrimSuffix(strings.Repeat(`(CAST(? AS TEXT), CAST(? AS TEXT)),`, len(leases)), ",") + `)`, args
}

// skipLocked ends a SELECT of job_leases rows about to be changed: on PostgreSQL it locks them and
// leaves out those another transaction has locked. Not for a table others reference: a foreign-key
// check would make its row look locked. SQLite has no row locks.
func (s *SQLStore) skipLocked() string {
	if s.driver == "postgres" {
		return ` FOR UPDATE SKIP LOCKED`
	}
	return ""
}

// sqlList is n comma-separated placeholders, for an IN list.
func sqlList(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
