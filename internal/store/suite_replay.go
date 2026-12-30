package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
)

const (
	// directoryMark begins the key of a directory event's time in suite_replay_events, then come the
	// provider, a newline and the event ID. directoryRestored begins the key of the time a provider's
	// number of restores was noticed, then come the provider, a newline and its number of restores. A suite event
	// ID comes in an HTTP header, so it never holds a newline and cannot meet either.
	directoryMark     = "directory\n"
	directoryRestored = "restored\n"
	// DirectoryEventBatch keeps one SweepDirectoryEvents short; a backlog takes one a minute.
	DirectoryEventBatch = 1000
)

type suiteReplayStore struct {
	store *SQLStore
}

// Record inserts eventID into suite_replay_events atomically if not already present.
// Returns fresh=true when newly inserted, fresh=false on duplicate.
func (s *suiteReplayStore) Record(ctx context.Context, eventID string, nowUnix, expiresAtUnix int64) (bool, error) {
	if eventID == "" {
		return false, errors.New("suite replay event_id is required")
	}
	res, err := s.store.db.ExecContext(
		ctx,
		s.store.rebind(`INSERT INTO suite_replay_events (event_id, seen_at, expires_at) VALUES (?, ?, ?) ON CONFLICT (event_id) DO NOTHING`),
		eventID, nowUnix, expiresAtUnix,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// Forget removes an event ID from the replay ledger (used only if a transient 5xx failure
// prevented handling so the peer can retry safely).
func (s *suiteReplayStore) Forget(ctx context.Context, eventID string) error {
	if eventID == "" {
		return nil
	}
	_, err := s.store.db.ExecContext(
		ctx,
		s.store.rebind(`DELETE FROM suite_replay_events WHERE event_id = ?`),
		eventID,
	)
	return err
}

// Prune deletes expired suite replay event entries whose expires_at <= beforeUnix.
func (s *suiteReplayStore) Prune(ctx context.Context, beforeUnix int64) error {
	_, err := s.store.db.ExecContext(
		ctx,
		s.store.rebind(`DELETE FROM suite_replay_events WHERE expires_at <= ?`),
		beforeUnix,
	)
	return err
}

const (
	// markKey is the key of the time of directory event d; its parameters are directoryMark and "\n".
	markKey = `CAST(? AS TEXT) || d.provider || CAST(? AS TEXT) || d.event_id`
	// restoreCounts is each provider's number of -1 messages. Its rows are never deleted, so it only grows.
	restoreCounts = `SELECT provider, CAST(SUM(restore_generation) AS BIGINT) AS restores FROM directory_sync_state GROUP BY provider`
)

// SweepDirectoryEvents deletes a batch of the directory event IDs it first saw keepSeconds ago or
// longer, and notes nowUnix for a batch of those without a time; more says that a batch was full.
// The IDs from up to a provider's last restore (a -1 message) stay for good: a -1 always applies and
// lowers the stored revision, so nothing else stops a repeat of it or of what came before it. So do
// those from before the first sweep: restores were not always counted.
//
// directory_sync_events has no time column, so the time is a row of suite_replay_events, which goes
// only with its event. It says only when an ID goes: whether an event is a repeat is read from
// directory_sync_events alone, so servers of an older version beside this one recognise it too.
func (s *suiteReplayStore) SweepDirectoryEvents(ctx context.Context, nowUnix, keepSeconds int64) (more bool, err error) {
	// Read before the IDs get their times, so that every ID from before these restores has one when
	// the restore is noted. A restore in between is noted by the next sweep.
	restores, err := s.newRestores(ctx)
	if err != nil {
		return false, err
	}
	const unmarked = `FROM directory_sync_events d WHERE NOT EXISTS (SELECT 1 FROM suite_replay_events r WHERE r.event_id = ` + markKey + `)`
	marked, err := s.affected(ctx, s.store.db, `INSERT INTO suite_replay_events (event_id, seen_at, expires_at)
SELECT `+markKey+`, CAST(? AS BIGINT), CAST(? AS BIGINT) `+unmarked+`
ORDER BY d.provider, d.event_id LIMIT ?
ON CONFLICT (event_id) DO NOTHING`,
		directoryMark, "\n", nowUnix, int64(math.MaxInt64), directoryMark, "\n", DirectoryEventBatch)
	if err != nil {
		return false, err
	}
	for _, key := range restores {
		// Not before the last ID has its time, and not earlier than any of them: another server's clock
		// may be ahead. Until then nothing of this provider is deleted.
		if _, err := s.affected(ctx, s.store.db, `INSERT INTO suite_replay_events (event_id, seen_at, expires_at)
SELECT CAST(? AS TEXT), CASE WHEN t.last > CAST(? AS BIGINT) THEN t.last ELSE CAST(? AS BIGINT) END, CAST(? AS BIGINT)
FROM (SELECT COALESCE(MAX(seen_at), 0) AS last FROM suite_replay_events WHERE substr(event_id, 1, ?) = ?) t
WHERE NOT EXISTS (SELECT 1 `+unmarked+`)
ON CONFLICT (event_id) DO NOTHING`,
			key, nowUnix, nowUnix, int64(math.MaxInt64), len(directoryMark), directoryMark, directoryMark, "\n"); err != nil {
			return false, err
		}
	}
	deleted, err := s.deleteDirectoryEvents(ctx, nowUnix-keepSeconds)
	return marked >= DirectoryEventBatch || deleted >= DirectoryEventBatch, err
}

// newRestores returns the keys of the providers' restores that have no time yet.
func (s *suiteReplayStore) newRestores(ctx context.Context) ([]string, error) {
	rows, err := s.store.db.QueryContext(ctx, s.store.rebind(`SELECT k.id FROM (
SELECT CAST(? AS TEXT) || g.provider || CAST(? AS TEXT) || CAST(g.restores AS TEXT) AS id FROM (`+restoreCounts+`) g) k
WHERE NOT EXISTS (SELECT 1 FROM suite_replay_events r WHERE r.event_id = k.id)`), directoryRestored, "\n")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// deleteDirectoryEvents deletes a batch of the IDs with a time up to seenBy, each with its time.
func (s *suiteReplayStore) deleteDirectoryEvents(ctx context.Context, seenBy int64) (int64, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// expires_at 0 picks the batch; nobody else sees it before both rows are gone.
	n, err := s.affected(ctx, tx, `UPDATE suite_replay_events SET expires_at = 0 WHERE event_id IN (
SELECT r.event_id FROM directory_sync_events d
JOIN suite_replay_events r ON r.event_id = `+markKey+`
JOIN (`+restoreCounts+`) g ON g.provider = d.provider
JOIN suite_replay_events b ON b.event_id = CAST(? AS TEXT) || g.provider || CAST(? AS TEXT) || CAST(g.restores AS TEXT)
WHERE r.seen_at <= ? AND r.seen_at > b.seen_at
ORDER BY d.provider, d.event_id LIMIT ?)`,
		directoryMark, "\n", directoryRestored, "\n", seenBy, DirectoryEventBatch)
	if err != nil || n == 0 {
		return 0, err
	}
	if _, err := s.affected(ctx, tx, `DELETE FROM directory_sync_events WHERE (provider, event_id) IN (
SELECT d.provider, d.event_id FROM directory_sync_events d
JOIN suite_replay_events r ON r.event_id = `+markKey+` WHERE r.expires_at = 0)`, directoryMark, "\n"); err != nil {
		return 0, err
	}
	if _, err := s.affected(ctx, tx, `DELETE FROM suite_replay_events WHERE expires_at = 0 AND substr(event_id, 1, ?) = ?`, len(directoryMark), directoryMark); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

func (s *suiteReplayStore) affected(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, query string, args ...any) (int64, error) {
	res, err := db.ExecContext(ctx, s.store.rebind(query), args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
