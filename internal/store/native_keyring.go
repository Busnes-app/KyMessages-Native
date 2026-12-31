package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxNativeFlows caps unexpired pending rows in sso_native_flows before fair eviction.
	DefaultMaxNativeFlows = 10000

	// NativeFlowMinEvictAge protects fresh pending flows from eviction under load.
	NativeFlowMinEvictAge = 60 * time.Second

	// RevocationTombstoneTTL retains session tombstones so native clients distinguish
	// revocation from expiry without an unknown-token oracle. It must outlive the 90-day
	// native credential cap (spec #422 §4), and KyIdentity's sign-out for a session that first only
	// expired, which may come about 97 days later.
	RevocationTombstoneTTL = 100 * 24 * time.Hour

	nativeLeafQuota  = 100
	nativeV6MidQuota = 400
	nativeV6AggQuota = 1000
	nativeV4AggQuota = 500
	nativeLeafFair   = 2
	nativeV6MidFair  = 8
	nativeV6AggFair  = 20
	nativeV4AggFair  = 10
)

var nativeFlowMaxRowsOverride atomic.Int64

// SetNativeFlowMaxRowsForTest overrides DefaultMaxNativeFlows for unit tests. Pass <= 0 to reset.
func SetNativeFlowMaxRowsForTest(n int) {
	nativeFlowMaxRowsOverride.Store(int64(n))
}

func maxNativeFlows() int {
	if v := nativeFlowMaxRowsOverride.Load(); v > 0 {
		return int(v)
	}
	return DefaultMaxNativeFlows
}

// NativeFlow stores one pending Android OIDC + keyring_pk authorization flow.
type NativeFlow struct {
	State         string
	Nonce         string
	CodeChallenge string
	KeyringPKHash string
	RedirectURI   string
	PrefixLeaf    string
	PrefixMid     string
	PrefixAgg     string
	CreatedAt     int64
	ExpiresAt     int64
}

// NativePrefixHierarchy maps a resolved client IP address to its leaf, mid, and aggregate
// quota prefixes: IPv4 (/32, /24, /24) and IPv6 (/64, /56, /48).
func NativePrefixHierarchy(rawIP string) (leaf, mid, agg string) {
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil {
		return "unknown:/0", "unknown:/0", "unknown:/0"
	}
	addr = addr.Unmap()
	if addr.Is4() {
		p32, _ := addr.Prefix(32)
		p24, _ := addr.Prefix(24)
		return "v4:" + p32.String(), "v4:" + p24.String(), "v4:" + p24.String()
	}
	p64, _ := addr.Prefix(64)
	p56, _ := addr.Prefix(56)
	p48, _ := addr.Prefix(48)
	return "v6:" + p64.String(), "v6:" + p56.String(), "v6:" + p48.String()
}

func nativeBlockQuotas(prefixAgg string) (midQuota, aggQuota, midFair, aggFair int) {
	if strings.HasPrefix(prefixAgg, "v6:") {
		return nativeV6MidQuota, nativeV6AggQuota, nativeV6MidFair, nativeV6AggFair
	}
	return nativeV4AggQuota, nativeV4AggQuota, nativeV4AggFair, nativeV4AggFair
}

func (s *sessionStore) CreateNativeFlow(ctx context.Context, flow *NativeFlow, now time.Time) error {
	nowUnix := now.UTC().Unix()
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sso_native_flows WHERE expires_at <= ?`), nowUnix); err != nil {
		return err
	}

	var leafCnt, midCnt, aggCnt, totalCnt int
	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM sso_native_flows WHERE prefix_leaf = ?`), flow.PrefixLeaf).Scan(&leafCnt); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM sso_native_flows WHERE prefix_mid = ?`), flow.PrefixMid).Scan(&midCnt); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM sso_native_flows WHERE prefix_agg = ?`), flow.PrefixAgg).Scan(&aggCnt); err != nil {
		return err
	}
	midQuota, aggQuota, midFair, aggFair := nativeBlockQuotas(flow.PrefixAgg)
	if leafCnt >= nativeLeafQuota || midCnt >= midQuota || aggCnt >= aggQuota {
		return ErrNativeFlowQuota
	}

	if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM sso_native_flows`)).Scan(&totalCnt); err != nil {
		return err
	}
	if totalCnt >= maxNativeFlows() {
		evictCutoff := now.UTC().Add(-NativeFlowMinEvictAge).Unix()
		var victimState string
		err := tx.QueryRowContext(ctx, s.store.rebind(`
SELECT f.state
FROM sso_native_flows f
JOIN (SELECT prefix_agg, COUNT(*) AS agg_cnt FROM sso_native_flows GROUP BY prefix_agg) a ON a.prefix_agg = f.prefix_agg
JOIN (SELECT prefix_mid, COUNT(*) AS mid_cnt FROM sso_native_flows GROUP BY prefix_mid) m ON m.prefix_mid = f.prefix_mid
JOIN (SELECT prefix_leaf, COUNT(*) AS leaf_cnt FROM sso_native_flows GROUP BY prefix_leaf) l ON l.prefix_leaf = f.prefix_leaf
WHERE f.created_at <= ?
  AND (
    l.leaf_cnt > ?
    OR (f.prefix_agg LIKE 'v6:%' AND (m.mid_cnt > ? OR a.agg_cnt > ?))
    OR (f.prefix_agg NOT LIKE 'v6:%' AND a.agg_cnt > ?)
  )
ORDER BY a.agg_cnt DESC, m.mid_cnt DESC, l.leaf_cnt DESC, f.created_at ASC, f.state ASC
LIMIT 1
`), evictCutoff, nativeLeafFair, nativeV6MidFair, nativeV6AggFair, nativeV4AggFair).Scan(&victimState)
		if err == nil && victimState != "" {
			if _, delErr := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sso_native_flows WHERE state = ?`), victimState); delErr != nil {
				return delErr
			}
		} else if !errorsIs(err, sql.ErrNoRows) {
			return err
		} else {
			// No over-share victim older than 60 s exists: refuse only callers already above fair share.
			callerOverFair := leafCnt >= nativeLeafFair || midCnt >= midFair || aggCnt >= aggFair
			if callerOverFair {
				return ErrNativeFlowQuota
			}
		}
	}

	if _, err := tx.ExecContext(ctx, s.store.rebind(`
INSERT INTO sso_native_flows (state, nonce, code_challenge, keyring_pk_hash, redirect_uri, prefix_leaf, prefix_mid, prefix_agg, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
`), flow.State, flow.Nonce, flow.CodeChallenge, flow.KeyringPKHash, flow.RedirectURI, flow.PrefixLeaf, flow.PrefixMid, flow.PrefixAgg, flow.CreatedAt, flow.ExpiresAt); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sessionStore) ConsumeNativeFlow(ctx context.Context, state string, now time.Time) (*NativeFlow, error) {
	var f NativeFlow
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`
DELETE FROM sso_native_flows
WHERE state = ? AND expires_at > ?
RETURNING state, nonce, code_challenge, keyring_pk_hash, redirect_uri, prefix_leaf, prefix_mid, prefix_agg, created_at, expires_at
`), state, now.UTC().Unix()).Scan(
		&f.State, &f.Nonce, &f.CodeChallenge, &f.KeyringPKHash, &f.RedirectURI,
		&f.PrefixLeaf, &f.PrefixMid, &f.PrefixAgg, &f.CreatedAt, &f.ExpiresAt,
	)
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// sessionEnd says how a session ended. Apps only learn revoked or expired (session_revocations.expired:
// everything but endRevoked). A browser also learns whether something ended it or time ran out
// (ended_by, SessionEndReason). A stronger end replaces a weaker one, never the other way round.
type sessionEnd string

const (
	endRevoked     sessionEnd = "revoked"
	endSignInAgain sessionEnd = "event"    // a new password, role or second factor, or KyIdentity's logout
	endTime        sessionEnd = "time"     // it ran out
	endOrg         sessionEnd = "org"      // the org or the person is paused
	endRenewed     sessionEnd = "renewed"  // the same browser got a new session in its place
	endRestored    sessionEnd = "restored" // KyIdentity was restored from a backup; servers before it read "not known"
)

// signInAgainIf is the end of a person's sessions by an event: revoked, unless their app may keep its data.
func signInAgainIf(keep bool) sessionEnd {
	if keep {
		return endSignInAgain
	}
	return endRevoked
}

// tombstoneConflict is what a new tombstone does to an earlier one, and its expired column. Only a
// revocation replaces it here; strengthenTombstonesTx does the rest.
func tombstoneConflict(end sessionEnd) (onConflict string, flag int) {
	if end == endRevoked {
		return `DO UPDATE SET revoked_at = excluded.revoked_at, expires_at = excluded.expires_at, expired = 0`, 0
	}
	return `DO NOTHING`, 1
}

// recordSessionEndsTx tombstones the sessions that predicate selects, before the caller deletes them.
// Each keeps its own sid: a later logout of another session of the person must not turn an expired
// one into a revocation (strengthenTombstonesTx).
func recordSessionEndsTx(ctx context.Context, st *SQLStore, tx *sql.Tx, now time.Time, end sessionEnd, predicate string, args ...any) error {
	now = now.UTC()
	if _, err := tx.ExecContext(ctx, st.rebind(`DELETE FROM session_revocations WHERE expires_at <= ?`), now.Unix()); err != nil {
		return err
	}
	onConflict, flag := tombstoneConflict(end)
	endedBy := "'" + string(end) + "'"
	if end == endRestored { // the browser has yet to delete what an earlier end told it to
		endedBy = `CASE WHEN prior_ended = 1 THEN 'event' ELSE 'restored' END`
	}
	_, err := tx.ExecContext(ctx, st.rebind(fmt.Sprintf(`
INSERT INTO session_revocations (token_hash, revoked_at, expires_at, expired, user_id, sso_sid, ended_by)
SELECT token_hash, ?, ?, %d, user_id, sso_sid, %s FROM sessions WHERE %s
ON CONFLICT (token_hash) %s`, flag, endedBy, predicate, onConflict)), append([]any{now.Unix(), now.Add(RevocationTombstoneTTL).Unix()}, args...)...)
	return err
}

// recordSessionRevocationsTx tombstones session hashes.
func recordSessionRevocationsTx(ctx context.Context, st *SQLStore, tx *sql.Tx, hashes []string, userID, sid string, now time.Time, end sessionEnd) error {
	nowUnix := now.UTC().Unix()
	if _, err := tx.ExecContext(ctx, st.rebind(`DELETE FROM session_revocations WHERE expires_at <= ?`), nowUnix); err != nil {
		return err
	}
	expUnix := now.UTC().Add(RevocationTombstoneTTL).Unix()
	onConflict, flag := tombstoneConflict(end)
	for _, h := range hashes {
		if h == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, st.rebind(`
INSERT INTO session_revocations (token_hash, revoked_at, expires_at, expired, user_id, sso_sid, ended_by) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (token_hash) `+onConflict), h, nowUnix, expUnix, flag, userID, sid, string(end)); err != nil {
			return err
		}
	}
	return nil
}

// strengthenTombstonesTx gives the user's expiry tombstones, all of them or one sid's, the later
// end: the row is gone, so the session sweep cannot reach them. Unlike live sessions
// (ApplySSOLogout) a record without a sid is left alone by a logout that names another session.
func strengthenTombstonesTx(ctx context.Context, st *SQLStore, tx *sql.Tx, userID, sid string, now time.Time, end sessionEnd) error {
	var q string
	var args []any
	switch end {
	case endRevoked:
		q = `UPDATE session_revocations SET expired = 0, revoked_at = ?, expires_at = ? WHERE expired = 1 AND user_id = ?`
		args = []any{now.UTC().Unix(), now.UTC().Add(RevocationTombstoneTTL).Unix(), userID}
	case endSignInAgain:
		// The browser hears of it for EndReasonTTL from now.
		q = `UPDATE session_revocations SET ended_by = ?, revoked_at = ?, expires_at = ? WHERE expired = 1 AND ended_by <> 'event' AND user_id = ?`
		args = []any{string(end), now.UTC().Unix(), now.UTC().Add(RevocationTombstoneTTL).Unix(), userID}
	case endRestored:
		// How they ended stays; an app only hears of it for as long as after any other logout.
		q = `UPDATE session_revocations SET expires_at = ? WHERE expired = 1 AND ended_by <> 'event' AND user_id = ?`
		args = []any{now.UTC().Add(RevocationTombstoneTTL).Unix(), userID}
	default:
		return nil
	}
	if sid != "" {
		q += ` AND sso_sid = ?`
		args = append(args, sid)
	}
	_, err := tx.ExecContext(ctx, st.rebind(q), args...)
	return err
}

// expireSession deletes an expired session and tombstones it as expired.
func (s *sessionStore) expireSession(ctx context.Context, tokenHash, userID, sid string) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.store.finalizeSessionRingsTx(ctx, tx, true, `token_hash = ? AND hard_expires_at IS NULL`, tokenHash); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sessions WHERE token_hash = ? AND hard_expires_at IS NULL`), tokenHash)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM session_keyring_bindings WHERE token_hash = ?`), tokenHash); err != nil {
		return err
	}
	if err := recordSessionRevocationsTx(ctx, s.store, tx, []string{tokenHash}, userID, sid, s.store.now(), endTime); err != nil {
		return err
	}
	return tx.Commit()
}

// expireSessionIfExpired deletes tokenHash and records an expired tombstone only if the
// persisted expires_at or hard_expires_at is still <= now, preventing a stale GetSession read
// from deleting a sliding session that a concurrent TouchSession already extended.
func (s *sessionStore) expireSessionIfExpired(ctx context.Context, tokenHash, userID, sid string, now time.Time) (bool, error) {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	nowUTC := now.UTC()
	var n int64
	if s.store.driver == "postgres" {
		if err := s.store.finalizeSessionRingsTx(ctx, tx, true, `token_hash = ? AND (expires_at <= ? OR (hard_expires_at IS NOT NULL AND hard_expires_at <= ?))`, tokenHash, nowUTC, nowUTC); err != nil {
			return false, err
		}
		res, err := tx.ExecContext(ctx, `
DELETE FROM sessions
WHERE token_hash = $1
  AND (expires_at <= $2::timestamptz OR (hard_expires_at IS NOT NULL AND hard_expires_at <= $2::timestamptz))
`, tokenHash, nowUTC)
		if err != nil {
			return false, err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return false, err
		}
	} else {
		var curExp time.Time
		var curHard sql.NullTime
		err = tx.QueryRowContext(ctx, `SELECT expires_at, hard_expires_at FROM sessions WHERE token_hash = ?`, tokenHash).Scan(&curExp, &curHard)
		if errorsIs(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		eff := curExp.UTC()
		if curHard.Valid && curHard.Time.UTC().Before(eff) {
			eff = curHard.Time.UTC()
		}
		if nowUTC.Before(eff) {
			return false, nil
		}
		if err := s.store.finalizeSessionRingsTx(ctx, tx, true, `token_hash = ?`, tokenHash); err != nil {
			return false, err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
		if err != nil {
			return false, err
		}
		n, err = res.RowsAffected()
		if err != nil {
			return false, err
		}
	}
	if n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM session_keyring_bindings WHERE token_hash = ?`), tokenHash); err != nil {
		return false, err
	}
	if err := recordSessionRevocationsTx(ctx, s.store, tx, []string{tokenHash}, userID, sid, nowUTC, endTime); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *sessionStore) RevokeSessionToken(ctx context.Context, tokenHash string) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var userID, sid string
	err = tx.QueryRowContext(ctx, s.store.rebind(`SELECT user_id, sso_sid FROM sessions WHERE token_hash = ?`), tokenHash).Scan(&userID, &sid)
	found := err == nil
	if err != nil && !errorsIs(err, sql.ErrNoRows) {
		return err
	}
	if err := s.store.finalizeSessionRingsTx(ctx, tx, true, `token_hash = ?`, tokenHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sessions WHERE token_hash = ?`), tokenHash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM session_keyring_bindings WHERE token_hash = ?`), tokenHash); err != nil {
		return err
	}
	now := s.store.now()
	if found {
		if err := recordSessionRevocationsTx(ctx, s.store, tx, []string{tokenHash}, userID, sid, now, endRevoked); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, s.store.rebind(`UPDATE session_revocations SET expired = 0, revoked_at = ?, expires_at = ? WHERE token_hash = ? AND expired = 1`), now.Unix(), now.Add(RevocationTombstoneTTL).Unix(), tokenHash); err != nil {
		return err
	}
	return tx.Commit()
}

type tombstoneKind int

const (
	tombstoneNone tombstoneKind = iota
	tombstoneRevoked
	tombstoneExpired
)

// tombstone reads tokenHash's revocation record. Only "no row" is tombstoneNone: a read that
// failed is returned, never taken for an answer (a client acts on revoked, expired or none).
func (s *sessionStore) tombstone(ctx context.Context, tokenHash string, now time.Time) (tombstoneKind, error) {
	var expired int
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT expired FROM session_revocations WHERE token_hash = ? AND expires_at > ?`), tokenHash, now.UTC().Unix()).Scan(&expired)
	switch {
	case errorsIs(err, sql.ErrNoRows):
		return tombstoneNone, nil
	case err != nil:
		return tombstoneNone, err
	case expired == 1:
		return tombstoneExpired, nil
	}
	return tombstoneRevoked, nil
}

// How a browser's session ended (SessionEndReason).
const (
	SessionEnded   = "ended"   // something ended it: the browser deletes what it stored
	SessionRanOut  = "expired" // it ran out, or its org is paused: the browser keeps it
	SessionRenewed = "renewed" // the browser is about to receive its new cookie: it asks again
)

// EndReasonTTL is how long a browser learns how its session ended; the record itself stays for apps.
const EndReasonTTL = 30 * 24 * time.Hour

// renewedFor is how long the answer that carries a browser's new cookie may take to reach it. If it
// never does, the replaced session counts as run out.
const renewedFor = time.Minute

// SessionEndReason tells a browser about the ended session of its cookie, "" when that is not on
// record (an older server version wrote the record).
func (s *sessionStore) SessionEndReason(ctx context.Context, tokenHash string) (string, error) {
	return s.endReason(ctx, s.store.db, tokenHash)
}

func (s *sessionStore) endReason(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tokenHash string) (string, error) {
	var expired int
	var by string
	var at int64
	now := s.store.now().UTC()
	err := q.QueryRowContext(ctx, s.store.rebind(`SELECT expired, ended_by, revoked_at FROM session_revocations WHERE token_hash = ? AND expires_at > ? AND revoked_at > ?`), tokenHash, now.Unix(), now.Add(-EndReasonTTL).Unix()).Scan(&expired, &by, &at)
	if errorsIs(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	switch end := sessionEnd(by); {
	case expired == 0 || end == endSignInAgain:
		return SessionEnded, nil
	case end == endRenewed && now.Unix()-at < int64(renewedFor/time.Second):
		return SessionRenewed, nil
	case end == endTime || end == endOrg || end == endRestored || end == endRenewed:
		return SessionRanOut, nil
	}
	return "", nil
}
