package store

import (
	"context"
	"errors"
	"math"
	"strings"
	"unicode/utf8"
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
	// restoreCounts is each provider's number of -1 messages and its highest revision. Its rows are
	// never deleted, so the number only grows.
	restoreCounts = `SELECT provider, CAST(SUM(restore_generation) AS BIGINT) AS restores, MAX(revision) AS newest FROM directory_sync_state GROUP BY provider`
	// timedRevisions is the lowest revision that is a time in milliseconds (2001), not a counter.
	timedRevisions = 1_000_000_000_000
)

// SweepDirectoryEvents deletes a batch of the directory event IDs it first saw keepSeconds ago or
// longer, and notes nowUnix for a batch of those without a time; more says that a batch was full.
//
// It deletes only what a stored revision refuses as well. A -1 message lowers that revision, so an ID
// goes only if it came after the provider's last -1 and after its first revision that is a time: a
// KyIdentity that sends those sends no -1 any more. All others stay for good, also those from before
// the first sweep.
//
// directory_sync_events has no time column, so the time is a row of suite_replay_events, which goes
// only with its event. It says only when an ID goes: whether an event is a repeat is read from
// directory_sync_events alone, so servers of an older version beside this one recognise it too.
//
// Each batch is read first and then written by its keys: a write holds up incoming messages on SQLite.
func (s *suiteReplayStore) SweepDirectoryEvents(ctx context.Context, nowUnix, keepSeconds int64) (more bool, err error) {
	// Read before the IDs get their times, so that every ID from before these restores has one when
	// the restore is noted. A restore in between is noted by the next sweep.
	restores, err := s.newRestores(ctx)
	if err != nil {
		return false, err
	}
	unmarked, err := s.eventKeys(ctx, `SELECT d.provider, d.event_id FROM directory_sync_events d
WHERE NOT EXISTS (SELECT 1 FROM suite_replay_events r WHERE r.event_id = `+markKey+`)
ORDER BY d.provider, d.event_id LIMIT ?`, directoryMark, "\n", DirectoryEventBatch)
	if err != nil {
		return false, err
	}
	if len(unmarked) > 0 {
		args := make([]any, 0, 3*len(unmarked))
		for _, e := range unmarked {
			args = append(args, e.mark(), nowUnix, int64(math.MaxInt64))
		}
		if _, err := s.store.db.ExecContext(ctx, s.store.rebind(`INSERT INTO suite_replay_events (event_id, seen_at, expires_at)
VALUES (?, ?, ?)`+strings.Repeat(`, (?, ?, ?)`, len(unmarked)-1)+` ON CONFLICT (event_id) DO NOTHING`), args...); err != nil {
			return false, err
		}
	}
	if len(unmarked) == DirectoryEventBatch {
		restores = nil // not before the last ID has its time
	}
	for _, r := range restores {
		if err := s.noteRestore(ctx, r, nowUnix); err != nil {
			return false, err
		}
	}
	due, err := s.dueDirectoryEvents(ctx, nowUnix-keepSeconds)
	if err != nil {
		return false, err
	}
	return len(unmarked) == DirectoryEventBatch || len(due) == DirectoryEventBatch, s.deleteDirectoryEvents(ctx, due, nowUnix-keepSeconds)
}

// directoryEvent is a directory event's provider and ID, or a provider and its number of restores.
type directoryEvent struct{ provider, id string }

func (e directoryEvent) mark() string { return directoryMark + e.provider + "\n" + e.id }

func (s *suiteReplayStore) eventKeys(ctx context.Context, query string, args ...any) ([]directoryEvent, error) {
	rows, err := s.store.db.QueryContext(ctx, s.store.rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []directoryEvent
	for rows.Next() {
		var e directoryEvent
		if err := rows.Scan(&e.provider, &e.id); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// newRestores returns the providers with timed revisions whose number of restores has no time yet.
func (s *suiteReplayStore) newRestores(ctx context.Context) ([]directoryEvent, error) {
	return s.eventKeys(ctx, `SELECT g.provider, CAST(g.restores AS TEXT) FROM (`+restoreCounts+`) g
WHERE g.newest >= ? AND NOT EXISTS (SELECT 1 FROM suite_replay_events r
	WHERE r.event_id = CAST(? AS TEXT) || g.provider || CAST(? AS TEXT) || CAST(g.restores AS TEXT))`, timedRevisions, directoryRestored, "\n")
}

// noteRestore notes the time of a provider's number of restores: not earlier than that of any of its
// IDs, because another server's clock may be ahead.
func (s *suiteReplayStore) noteRestore(ctx context.Context, r directoryEvent, nowUnix int64) error {
	ids := directoryMark + r.provider + "\n"
	var last int64
	if err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT COALESCE(MAX(seen_at), 0) FROM suite_replay_events WHERE substr(event_id, 1, ?) = ?`),
		utf8.RuneCountInString(ids), ids).Scan(&last); err != nil {
		return err
	}
	_, err := s.Record(ctx, directoryRestored+r.provider+"\n"+r.id, max(nowUnix, last), math.MaxInt64)
	return err
}

// dueDirectoryEvents returns a batch of the IDs that may go and have a time up to seenBy.
func (s *suiteReplayStore) dueDirectoryEvents(ctx context.Context, seenBy int64) ([]directoryEvent, error) {
	return s.eventKeys(ctx, `SELECT d.provider, d.event_id FROM directory_sync_events d
JOIN suite_replay_events r ON r.event_id = `+markKey+`
JOIN (`+restoreCounts+`) g ON g.provider = d.provider
JOIN suite_replay_events b ON b.event_id = CAST(? AS TEXT) || g.provider || CAST(? AS TEXT) || CAST(g.restores AS TEXT)
WHERE r.seen_at <= ? AND r.seen_at > b.seen_at
ORDER BY d.provider, d.event_id LIMIT ?`,
		directoryMark, "\n", directoryRestored, "\n", seenBy, DirectoryEventBatch)
}

// deleteDirectoryEvents deletes the due IDs, each with its time.
func (s *suiteReplayStore) deleteDirectoryEvents(ctx context.Context, due []directoryEvent, seenBy int64) error {
	if len(due) == 0 {
		return nil
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	events := make(map[string]directoryEvent, len(due))
	marks := make([]any, 0, len(due)+1)
	for _, e := range due {
		events[e.mark()] = e
		marks = append(marks, e.mark())
	}
	// Only the IDs whose old time goes here: another server may have deleted one since, and a message
	// brought it again.
	rows, err := tx.QueryContext(ctx, s.store.rebind(`DELETE FROM suite_replay_events WHERE event_id IN (?`+strings.Repeat(`, ?`, len(due)-1)+`) AND seen_at <= ? RETURNING event_id`), append(marks, seenBy)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []any
	for rows.Next() {
		var mark string
		if err := rows.Scan(&mark); err != nil {
			return err
		}
		ids = append(ids, events[mark].provider, events[mark].id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(ids) > 0 {
		if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM directory_sync_events WHERE (provider, event_id) IN (VALUES (?, ?)`+strings.Repeat(`, (?, ?)`, len(ids)/2-1)+`)`), ids...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
