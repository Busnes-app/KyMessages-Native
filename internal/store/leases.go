package store

import (
	"context"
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

// AcquireLeases is AcquireLease for many names in one statement: it returns the names holder
// now holds. Names are taken in sorted order, so two holders never wait on each other's rows.
func (s *SQLStore) AcquireLeases(ctx context.Context, names []string, holder string, ttl time.Duration) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(names)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	now := s.dbNowMillis()
	args := make([]any, 0, 2*len(sorted)+1)
	rows := make([]string, len(sorted))
	for i, name := range sorted {
		rows[i] = `(?, ?, ` + now + ` + ?)`
		args = append(args, name, holder, ttl.Milliseconds())
	}
	q := `INSERT INTO job_leases (name, holder, expires_at) VALUES ` + strings.Join(rows, ",") + `
ON CONFLICT (name) DO UPDATE SET holder = excluded.holder, expires_at = excluded.expires_at
WHERE job_leases.expires_at < ` + now + ` OR job_leases.holder = excluded.holder RETURNING name`
	res, err := s.db.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var held []string
	for res.Next() {
		var name string
		if err := res.Scan(&name); err != nil {
			return nil, err
		}
		held = append(held, name)
	}
	return held, res.Err()
}

// ReleaseLeases is ReleaseLease for many names in one statement.
func (s *SQLStore) ReleaseLeases(ctx context.Context, names []string, holder string) error {
	if len(names) == 0 {
		return nil
	}
	args := make([]any, 0, len(names)+1)
	args = append(args, holder)
	for _, name := range names {
		args = append(args, name)
	}
	_, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM job_leases WHERE holder = ? AND name IN (`+sqlList(len(names))+`)`), args...)
	return err
}

// sqlList is n comma-separated placeholders, for an IN list.
func sqlList(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
