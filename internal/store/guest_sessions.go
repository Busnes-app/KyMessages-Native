package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/crypto"
)

// GuestSession is one meeting guest's lobby session as every replica sees it (multi mode).
// The secret the guest presents is stored only as its SHA-256.
type GuestSession struct {
	GuestID          string
	TenantID         string
	MeetingID        string
	RoomID           string
	GuestKey         string
	InviteHash       string
	DisplayName      string
	Status           string // "waiting" or "admitted"
	KnockedAt        int64
	DecidedBy        string
	SeenAt           int64
	ExpiresAt        int64
	AdmittedAfterSeq int64
	Revived          bool // set by BySecret only, not stored
}

// GuestSessionStore holds lobby sessions in the shared database.
type GuestSessionStore struct{ s *SQLStore }

// GuestSessions returns the shared lobby session store.
func (s *SQLStore) GuestSessions() *GuestSessionStore { return &GuestSessionStore{s: s} }

const guestSessionCols = `guest_id, tenant_id, meeting_id, room_id, guest_key, invite_hash, display_name, status, knocked_at, decided_by, seen_at, expires_at, admitted_after_seq`

func scanGuestSession(row interface{ Scan(...any) error }) (*GuestSession, error) {
	var g GuestSession
	err := row.Scan(&g.GuestID, &g.TenantID, &g.MeetingID, &g.RoomID, &g.GuestKey, &g.InviteHash, &g.DisplayName, &g.Status, &g.KnockedAt, &g.DecidedBy, &g.SeenAt, &g.ExpiresAt, &g.AdmittedAfterSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &g, err
}

func (g *GuestSessionStore) list(ctx context.Context, q string, args ...any) ([]GuestSession, error) {
	rows, err := g.s.db.QueryContext(ctx, g.s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GuestSession
	for rows.Next() {
		s, err := scanGuestSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// Create stores sess under secret, replacing the live session of the same invite (tenant,
// meeting, guest key), whose rows it returns so the caller can evict them.
func (g *GuestSessionStore) Create(ctx context.Context, secret string, sess GuestSession) ([]GuestSession, error) {
	var lastErr error
	// Two replicas knocking with one invite at once: the loser meets the unique key and retries,
	// replacing the winner's session.
	for range 3 {
		replaced, err := g.create(ctx, secret, sess)
		if err == nil {
			return replaced, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (g *GuestSessionStore) create(ctx context.Context, secret string, sess GuestSession) ([]GuestSession, error) {
	tx, err := g.s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// Serialize the admitted/waiting principal with room closure before touching guest rows.
	if err := oneRow(tx.ExecContext(ctx, g.s.rebind(`UPDATE rooms SET topic=topic WHERE tenant_id=? AND id=? AND closed_at IS NULL`), sess.TenantID, sess.RoomID)); err != nil {
		return nil, err
	}
	var current int
	if err := tx.QueryRowContext(ctx, g.s.rebind(`SELECT 1 FROM meeting_guests i JOIN meetings m ON m.tenant_id=i.tenant_id AND m.id=i.meeting_id JOIN rooms r ON r.tenant_id=m.tenant_id AND r.id=m.room_id JOIN tenants t ON t.id=i.tenant_id WHERE i.tenant_id=? AND i.meeting_id=? AND i.guest_key=? AND i.token_hash=? AND i.revoked_at IS NULL AND m.room_id=? AND m.closed_at IS NULL AND r.closed_at IS NULL AND t.allow_meeting_guests=1 AND `+g.s.meetingWindowSQL("m")), sess.TenantID, sess.MeetingID, sess.GuestKey, sess.InviteHash, sess.RoomID).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, g.s.rebind(`DELETE FROM meeting_guest_sessions WHERE tenant_id = ? AND meeting_id = ? AND guest_key = ? RETURNING `+guestSessionCols),
		sess.TenantID, sess.MeetingID, sess.GuestKey)
	if err != nil {
		return nil, err
	}
	var replaced []GuestSession
	for rows.Next() {
		r, err := scanGuestSession(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		replaced = append(replaced, *r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, g.s.rebind(`INSERT INTO meeting_guest_sessions (secret_hash, `+guestSessionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, `+g.s.dbNowMillis()+`, ?, ?)`),
		crypto.SHA256Hex([]byte(secret)), sess.GuestID, sess.TenantID, sess.MeetingID, sess.RoomID, sess.GuestKey, sess.InviteHash, sess.DisplayName,
		sess.Status, sess.KnockedAt, sess.DecidedBy, sess.ExpiresAt, sess.AdmittedAfterSeq); err != nil {
		return nil, fmt.Errorf("guest session insert: %w", err)
	}
	return replaced, tx.Commit()
}

// present is the presence rule reads and admissions apply (BySecret: with one exception): a session counts only while
// some replica refreshed seen_at (database clock) within live. Departure is therefore enforced
// by the database, not by whichever replica's leave timer happens to run.
func (g *GuestSessionStore) present() string {
	return ` AND seen_at > ` + g.s.dbNowMillis() + ` - ? AND ` + g.s.liveGuestInviteSQL("meeting_guest_sessions")
}

// revive refreshes the waiting guests match names whose presence ran out, and returns them. No
// reader listed them meanwhile, so the caller announces them again. The row lock lets only one
// caller revive a guest.
func (g *GuestSessionStore) revive(ctx context.Context, match string, nowMs int64, live time.Duration, args ...any) ([]GuestSession, error) {
	return g.list(ctx, `UPDATE meeting_guest_sessions SET seen_at = `+g.s.dbNowMillis()+` WHERE `+match+` AND status = 'waiting' AND expires_at > ? AND seen_at <= `+
		g.s.dbNowMillis()+` - ? AND `+g.s.liveGuestInviteSQL("meeting_guest_sessions")+` RETURNING `+guestSessionCols, append(args, nowMs, live.Milliseconds())...)
}

// BySecret atomically checks and refreshes the live session a guest's secret names.
// It shares the row lock with DeleteIfUnseen: a poll cannot succeed without extending presence.
// A guest still waiting needs no earlier presence (Revived reports that it had run out): the
// request is presence, and one who was declined or has left has no row. Without it, a guest back
// from an outage longer than live would read as declined. An admission nobody refreshed within
// live stays ended.
func (g *GuestSessionStore) BySecret(ctx context.Context, secret string, nowMs int64, live time.Duration) (*GuestSession, error) {
	hash := crypto.SHA256Hex([]byte(secret))
	present := func() (*GuestSession, error) {
		return scanGuestSession(g.s.db.QueryRowContext(ctx, g.s.rebind(`UPDATE meeting_guest_sessions SET seen_at = `+g.s.dbNowMillis()+` WHERE secret_hash = ? AND expires_at > ?`+g.present()+` RETURNING `+guestSessionCols),
			hash, nowMs, live.Milliseconds()))
	}
	sess, err := present()
	if !errors.Is(err, ErrNotFound) {
		return sess, err
	}
	revived, err := g.revive(ctx, `secret_hash = ?`, nowMs, live, hash)
	if err != nil {
		return nil, err
	}
	if len(revived) > 0 {
		revived[0].Revived = true
		return &revived[0], nil
	}
	return present() // another request or a heartbeat may have revived it in between
}

// ByID resolves an unexpired session by guest ID.
func (g *GuestSessionStore) ByID(ctx context.Context, guestID string, nowMs int64, live time.Duration) (*GuestSession, error) {
	return scanGuestSession(g.s.db.QueryRowContext(ctx, g.s.rebind(`SELECT `+guestSessionCols+` FROM meeting_guest_sessions WHERE guest_id = ? AND expires_at > ?`+g.present()),
		guestID, nowMs, live.Milliseconds()))
}

// InRoom lists the unexpired sessions of roomID.
func (g *GuestSessionStore) InRoom(ctx context.Context, roomID string, nowMs int64, live time.Duration) ([]GuestSession, error) {
	return g.list(ctx, `SELECT `+guestSessionCols+` FROM meeting_guest_sessions WHERE room_id = ? AND expires_at > ?`+g.present()+` ORDER BY knocked_at ASC`, roomID, nowMs, live.Milliseconds())
}

// Admit marks guestID in roomID admitted by actorID, who must still be a member of
// the room: the check shares the room's row lock with room-member removal.
func (g *GuestSessionStore) Admit(ctx context.Context, roomID, guestID, actorID string, nowMs int64, live time.Duration) (*GuestSession, error) {
	tx, err := g.s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var tenantID string
	var lastSeq int64
	if err := tx.QueryRowContext(ctx, g.s.rebind(`UPDATE rooms SET topic=topic WHERE id=? AND closed_at IS NULL AND tenant_id=(SELECT tenant_id FROM meeting_guest_sessions WHERE guest_id=? AND room_id=?) RETURNING tenant_id, last_seq`), roomID, guestID, roomID).Scan(&tenantID, &lastSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if err := g.s.requireMemberTx(ctx, tx, tenantID, roomID, actorID); err != nil {
		return nil, err
	}
	session, err := scanGuestSession(tx.QueryRowContext(ctx, g.s.rebind(`UPDATE meeting_guest_sessions SET status='admitted',decided_by=?,admitted_after_seq=CASE WHEN status='admitted' THEN admitted_after_seq ELSE ? END WHERE guest_id=? AND room_id=? AND expires_at>?`+g.present()+` RETURNING `+guestSessionCols), actorID, lastSeq, guestID, roomID, nowMs, live.Milliseconds()))
	if err != nil {
		return nil, err
	}
	return session, tx.Commit()
}

// Touch records, on the database clock, that each guest has a live socket on the caller's
// replica, so no replica's leave timer ends its session. It returns the waiting guests whose
// presence had run out (revive).
func (g *GuestSessionStore) Touch(ctx context.Context, nowMs int64, live time.Duration, guestIDs ...string) ([]GuestSession, error) {
	if len(guestIDs) == 0 {
		return nil, nil
	}
	args := make([]any, len(guestIDs))
	for i, id := range guestIDs {
		args[i] = id
	}
	match := `guest_id IN (?` + strings.Repeat(", ?", len(guestIDs)-1) + `)`
	revived, err := g.revive(ctx, match, nowMs, live, args...)
	if err != nil {
		return nil, err
	}
	_, err = g.s.db.ExecContext(ctx, g.s.rebind(`UPDATE meeting_guest_sessions SET seen_at = `+g.s.dbNowMillis()+` WHERE `+match), args...)
	return revived, err
}

// Exists checks cleanup ownership without treating elapsed presence as completed departure.
func (g *GuestSessionStore) Exists(ctx context.Context, guestID string) (bool, error) {
	var one int
	err := g.s.db.QueryRowContext(ctx, g.s.rebind(`SELECT 1 FROM meeting_guest_sessions WHERE guest_id = ?`), guestID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (g *GuestSessionStore) deleteAndBump(ctx context.Context, query string, args ...any) ([]GuestSession, error) {
	rows, err := g.list(ctx, query, args...)
	if err != nil || len(rows) == 0 {
		return rows, err
	}
	seen := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		if r.RoomID == "" {
			continue
		}
		if _, ok := seen[r.RoomID]; ok {
			continue
		}
		seen[r.RoomID] = struct{}{}
		_, _ = g.s.db.ExecContext(ctx, g.s.rebind(`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE id = ?`), r.RoomID)
	}
	return rows, nil
}

// Delete removes guestID's session (in roomID when roomID is set) and returns it.
func (g *GuestSessionStore) Delete(ctx context.Context, roomID, guestID string) ([]GuestSession, error) {
	if roomID == "" {
		return g.deleteAndBump(ctx, `DELETE FROM meeting_guest_sessions WHERE guest_id = ? RETURNING `+guestSessionCols, guestID)
	}
	return g.deleteAndBump(ctx, `DELETE FROM meeting_guest_sessions WHERE guest_id = ? AND room_id = ? RETURNING `+guestSessionCols, guestID, roomID)
}

// DeleteIfUnseen removes guestID's session only if no replica touched it for idle.
func (g *GuestSessionStore) DeleteIfUnseen(ctx context.Context, guestID string, idle time.Duration) ([]GuestSession, error) {
	return g.deleteAndBump(ctx, `DELETE FROM meeting_guest_sessions WHERE guest_id = ? AND seen_at <= `+g.s.dbNowMillis()+` - ? RETURNING `+guestSessionCols, guestID, idle.Milliseconds())
}

// DeleteRoom removes every session in roomID.
func (g *GuestSessionStore) DeleteRoom(ctx context.Context, roomID string) ([]GuestSession, error) {
	return g.deleteAndBump(ctx, `DELETE FROM meeting_guest_sessions WHERE room_id = ? RETURNING `+guestSessionCols, roomID)
}

// DeleteTenant removes every session of tenantID.
func (g *GuestSessionStore) DeleteTenant(ctx context.Context, tenantID string) ([]GuestSession, error) {
	return g.deleteAndBump(ctx, `DELETE FROM meeting_guest_sessions WHERE tenant_id = ? RETURNING `+guestSessionCols, tenantID)
}

// DeleteKey removes the session of one invite.
func (g *GuestSessionStore) DeleteKey(ctx context.Context, tenantID, meetingID, guestKey string) ([]GuestSession, error) {
	return g.deleteAndBump(ctx, `DELETE FROM meeting_guest_sessions WHERE tenant_id = ? AND meeting_id = ? AND guest_key = ? RETURNING `+guestSessionCols, tenantID, meetingID, guestKey)
}

// alias is a fixed internal SQL identifier. Invitation binding and scheduling are checked
// against the primary, independently of whether a revocation notification was delivered.
func (s *SQLStore) liveGuestInviteSQL(alias string) string {
	return `EXISTS(SELECT 1 FROM meeting_guests i JOIN meetings m ON m.tenant_id=i.tenant_id AND m.id=i.meeting_id JOIN rooms r ON r.tenant_id=m.tenant_id AND r.id=m.room_id JOIN tenants t ON t.id=i.tenant_id
 WHERE i.tenant_id=` + alias + `.tenant_id AND i.meeting_id=` + alias + `.meeting_id AND i.guest_key=` + alias + `.guest_key AND i.token_hash=` + alias + `.invite_hash AND i.revoked_at IS NULL AND m.room_id=` + alias + `.room_id AND m.closed_at IS NULL AND r.closed_at IS NULL AND t.allow_meeting_guests=1
 AND ` + s.meetingWindowSQL("m") + `)`
}

// meetingWindowSQL is chat.IsWithinMeetingWindows by the database clock.
func (s *SQLStore) meetingWindowSQL(alias string) string {
	of := `SELECT 1 FROM meeting_windows w WHERE w.tenant_id=` + alias + `.tenant_id AND w.meeting_id=` + alias + `.id`
	return fmt.Sprintf(`(NOT EXISTS(%s) OR EXISTS(%s AND w.starts_at-%d<=%s AND w.ends_at+%d>=%s))`,
		of, of, MeetingWindowGrace.Milliseconds(), s.dbNowMillis(), MeetingWindowGrace.Milliseconds(), s.dbNowMillis())
}
