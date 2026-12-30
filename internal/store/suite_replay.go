package store

import (
	"context"
	"database/sql"
	"errors"
)

const (
	// directoryReplayPrefix begins the key of a directory event in suite_replay_events:
	// directory:<provider>:<event ID>.
	directoryReplayPrefix = "directory:"
	// DirectoryEventBatch keeps one KeepDirectoryEvents short; the maintenance loop runs one a minute.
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

// spendDirectoryEvent uses a directory event ID once, applied or not, and reports whether it was
// unused. A -1 resend resets the revision order, which would otherwise make an earlier event
// eligible to apply again. The ID goes into directory_sync_events, and KeepDirectoryEvents moves it
// to suite_replay_events. It is always in one of them until it expires, so the second is read after
// the insert. The caller rolls back when the ID was used.
func spendDirectoryEvent(ctx context.Context, st *SQLStore, tx *sql.Tx, provider, eventID string) (bool, error) {
	res, err := tx.ExecContext(ctx, st.rebind(`INSERT INTO directory_sync_events (provider, event_id) VALUES (?, ?) ON CONFLICT (provider, event_id) DO NOTHING`), provider, eventID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	var moved bool
	err = tx.QueryRowContext(ctx, st.rebind(`SELECT EXISTS (SELECT 1 FROM suite_replay_events WHERE event_id = ?)`), directoryReplayPrefix+provider+":"+eventID).Scan(&moved)
	return !moved, err
}

// KeepDirectoryEvents moves a batch of spent directory event IDs, which carry no time, to
// suite_replay_events, where Prune deletes them at expiresAtUnix. The copy commits before the
// original goes, and only a copied one goes, so an ID is never missing in between and several
// servers may do this at once.
func (s *suiteReplayStore) KeepDirectoryEvents(ctx context.Context, nowUnix, expiresAtUnix int64) error {
	if _, err := s.store.db.ExecContext(ctx, s.store.rebind(`INSERT INTO suite_replay_events (event_id, seen_at, expires_at)
SELECT '`+directoryReplayPrefix+`' || provider || ':' || event_id, CAST(? AS BIGINT), CAST(? AS BIGINT)
FROM directory_sync_events ORDER BY provider, event_id LIMIT ?
ON CONFLICT (event_id) DO NOTHING`), nowUnix, expiresAtUnix, DirectoryEventBatch); err != nil {
		return err
	}
	_, err := s.store.db.ExecContext(ctx, `DELETE FROM directory_sync_events WHERE EXISTS (
SELECT 1 FROM suite_replay_events r WHERE r.event_id = '`+directoryReplayPrefix+`' || directory_sync_events.provider || ':' || directory_sync_events.event_id)`)
	return err
}
