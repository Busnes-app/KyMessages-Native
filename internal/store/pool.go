package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// The org storage pool (multi mode). KyIdentity holds each org's pool across every app; this
// app reports the bytes it stores per org and receives a grant: a ceiling it may fill until the
// grant expires. Writes that add bytes check it under the tenant's quota lock; writes that free
// bytes never do.

// poolCeilingTx returns tenantID's unexpired ceiling, or ErrPoolUnavailable.
func (c *chatStore) poolCeilingTx(ctx context.Context, tx *sql.Tx, tenantID string, nowMs int64) (int64, error) {
	var ceiling, expires sql.NullInt64
	err := tx.QueryRowContext(ctx, c.store.rebind(`SELECT pool_ceiling_bytes, pool_expires_at FROM tenants WHERE id = ?`), tenantID).Scan(&ceiling, &expires)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!ceiling.Valid || !expires.Valid || expires.Int64 <= nowMs) {
		return 0, ErrPoolUnavailable
	}
	return ceiling.Int64, err
}

// PoolUsage is one org's storage figure for a pool report.
type PoolUsage struct {
	TenantID      string
	UsedBytes     int64  // posted/staged attachments, retained versions and live upload reservations
	ReportedBytes *int64 // last reported usage
	CeilingBytes  *int64
	ExpiresAt     *int64 // Unix ms
}

// PoolUsages lists every active org with its usage, or only tenantID when it is set.
func (c *chatStore) PoolUsages(ctx context.Context, nowMs int64, tenantID string) ([]PoolUsage, error) {
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`
SELECT t.id, `+poolUsedSQL+`,
	t.pool_reported_bytes, t.pool_ceiling_bytes, t.pool_expires_at
FROM tenants t WHERE t.status = 'active' AND `+directoryReady("t")+` AND (? = '' OR t.id = ?) ORDER BY t.id`), nowMs, tenantID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PoolUsage
	for rows.Next() {
		var u PoolUsage
		var rep, ceil, exp sql.NullInt64
		if err := rows.Scan(&u.TenantID, &u.UsedBytes, &rep, &ceil, &exp); err != nil {
			return nil, err
		}
		u.ReportedBytes, u.CeilingBytes, u.ExpiresAt = nullPtr(rep), nullPtr(ceil), nullPtr(exp)
		out = append(out, u)
	}
	return out, rows.Err()
}

// poolUsedSQL is the bytes org t stores: posted and staged attachments, retained versions and
// live upload reservations (one parameter: now, Unix ms).
const poolUsedSQL = `COALESCE((SELECT SUM(a.size_bytes) FROM attachments a WHERE a.tenant_id = t.id), 0) +
	COALESCE((SELECT SUM(v.size_bytes) FROM retained_attachment_versions v WHERE v.tenant_id = t.id), 0) +
	COALESCE((SELECT SUM(r.reserved_bytes) FROM attachment_upload_reservations r WHERE r.tenant_id = t.id AND r.expires_at > ?), 0)`

func nullPtr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

// PoolReportNumber is one org's numbered report: its sequence and the usage it carries.
type PoolReportNumber struct {
	TenantID  string
	Seq, Used int64
}

// NextPoolReport numbers one report for tenantID (NextPoolReports): ErrNotFound for an unknown
// org, ErrPoolUnavailable while its sequence awaits operator reconciliation.
func (c *chatStore) NextPoolReport(ctx context.Context, tenantID string) (seq, used int64, err error) {
	numbered, fenced, err := c.NextPoolReports(ctx, []string{tenantID})
	switch {
	case err != nil:
		return 0, 0, err
	case len(fenced) > 0:
		return 0, 0, ErrPoolUnavailable
	case len(numbered) == 0:
		return 0, 0, ErrNotFound
	}
	return numbered[0].Seq, numbered[0].Used, nil
}

// NextPoolReports takes each org's next report sequence from the shared database (so it rises
// across replicas and lease handovers, whatever their clocks say) and the usage that report
// carries, for every org of a batch in one transaction of a few statements. The sequence update
// holds the tenant rows until commit, and the usage is read by a later statement, so a later
// sequence always reads a later snapshot: KyIdentity, which keeps the highest sequence, never
// keeps an older total. An org whose sequence awaits operator reconciliation is returned in
// fenced and numbered nothing; an unknown org is left out.
func (c *chatStore) NextPoolReports(ctx context.Context, tenantIDs []string) (numbered []PoolReportNumber, fenced []string, err error) {
	ids := slices.Clone(tenantIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return nil, nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	in := sqlList(len(ids))
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if c.store.driver == "postgres" {
		// In id order, so two batches over the same orgs never wait on each other's rows.
		if _, err := tx.ExecContext(ctx, c.store.rebind(`SELECT id FROM tenants WHERE id IN (`+in+`) ORDER BY id FOR NO KEY UPDATE`), args...); err != nil {
			return nil, nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, c.store.rebind(`UPDATE tenants SET pool_seq = CASE WHEN pool_required_seq = 0 THEN pool_seq + 1 ELSE pool_seq END WHERE id IN (`+in+`) RETURNING id, pool_seq, pool_required_seq`), args...)
	if err != nil {
		return nil, nil, err
	}
	seqs := make(map[string]int64, len(ids))
	for rows.Next() {
		var id string
		var seq, required int64
		if err := rows.Scan(&id, &seq, &required); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if required != 0 {
			fenced = append(fenced, id)
		} else {
			seqs[id] = seq
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	if len(seqs) == 0 {
		return nil, fenced, tx.Commit()
	}
	rows, err = tx.QueryContext(ctx, c.store.rebind(`SELECT t.id, `+poolUsedSQL+` FROM tenants t WHERE t.id IN (`+in+`) ORDER BY t.id`), append([]any{nowMilli()}, args...)...)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var n PoolReportNumber
		if err := rows.Scan(&n.TenantID, &n.Used); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if seq, ok := seqs[n.TenantID]; ok {
			n.Seq = seq
			numbered = append(numbered, n)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	return numbered, fenced, tx.Commit()
}

// PoolGrant is KyIdentity's grant for one org's report with sequence Seq.
type PoolGrant struct {
	TenantID                                      string
	Seq, ReportedBytes, CeilingBytes, ExpiresAtMs int64
}

// SetPoolGrant stores KyIdentity's grant for the report with seq (SetPoolGrants); a lower
// ceiling whose org stays busy is not stored and answers ErrPoolUnavailable.
func (c *chatStore) SetPoolGrant(ctx context.Context, tenantID string, seq, reportedBytes, ceilingBytes, expiresAtMs int64) error {
	busy, err := c.SetPoolGrants(ctx, []PoolGrant{{TenantID: tenantID, Seq: seq, ReportedBytes: reportedBytes, CeilingBytes: ceilingBytes, ExpiresAtMs: expiresAtMs}})
	if err == nil && len(busy) > 0 {
		err = ErrPoolUnavailable
	}
	return err
}

// A lower ceiling waits for its org's quota lock at most poolGrantLockWait, and the lower
// ceilings of one call at most poolGrantLockBudget together.
const (
	poolGrantLockWait   = 250 * time.Millisecond
	poolGrantLockBudget = time.Second
)

// SetPoolGrants stores KyIdentity's grants, each only while no later report was numbered for its
// org (that report's answer, not this one, is current).
//
// A grant that keeps or raises an org's ceiling, or gives one where none is stored, is stored at
// once without a lock: no upload can commit above it. The statement itself compares with the
// stored ceiling, so it never lowers one. A lower ceiling (a withdrawn grant, ceiling 0,
// included) must wait for an upload that already read the old one, so it is stored under the
// org's quota lock; a batch never waits for one. The locks free now are taken together; each
// other org is tried alone for at most poolGrantLockWait, all within poolGrantLockBudget. The
// lower grants whose org stayed busy are returned, with nothing of theirs stored: the caller
// installs them first next time. SQLite's one writer takes them all in one transaction.
func (c *chatStore) SetPoolGrants(ctx context.Context, grants []PoolGrant) ([]PoolGrant, error) {
	if len(grants) == 0 {
		return nil, nil
	}
	values, args := poolGrantValues(grants)
	rows, err := c.store.db.QueryContext(ctx, c.store.rebind(`UPDATE tenants SET pool_reported_bytes = v.column3, pool_ceiling_bytes = v.column4, pool_expires_at = v.column5
FROM (VALUES `+values+`) AS v
WHERE tenants.id = v.column1 AND tenants.pool_seq = v.column2 AND tenants.pool_required_seq = 0
 AND (tenants.pool_ceiling_bytes IS NULL OR v.column4 >= tenants.pool_ceiling_bytes)
RETURNING tenants.id`), args...)
	if err != nil {
		return nil, err
	}
	stored, err := scanIDSet(rows)
	if err != nil {
		return nil, err
	}
	var rest []PoolGrant
	for _, g := range grants {
		if !stored[g.TenantID] {
			rest = append(rest, g)
		}
	}
	if len(rest) == 0 {
		return nil, nil
	}
	// Of the rest, those still current lower their org's ceiling; the others are superseded.
	values, args = poolGrantValues(rest)
	rows, err = c.store.db.QueryContext(ctx, c.store.rebind(`SELECT t.id FROM tenants t JOIN (VALUES `+values+`) AS v ON t.id = v.column1
WHERE t.pool_seq = v.column2 AND t.pool_required_seq = 0`), args...)
	if err != nil {
		return nil, err
	}
	current, err := scanIDSet(rows)
	if err != nil {
		return nil, err
	}
	var lower []PoolGrant
	for _, g := range rest {
		if current[g.TenantID] {
			lower = append(lower, g)
		}
	}
	if len(lower) == 0 {
		return nil, nil
	}
	if c.store.driver != "postgres" {
		return nil, c.lowerPoolGrants(ctx, lower, 0)
	}
	return c.lowerPoolGrantsPG(ctx, lower)
}

// lowerPoolGrantsPG stores the lower grants whose org's quota lock is free now in one
// transaction, then tries each other org alone (lowerPoolGrants), and returns those still busy.
func (c *chatStore) lowerPoolGrantsPG(ctx context.Context, lower []PoolGrant) ([]PoolGrant, error) {
	deadline := time.Now().Add(poolGrantLockBudget)
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var b strings.Builder
	args := make([]any, len(lower))
	for i, g := range lower {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "($%d::text)", i+1)
		args[i] = g.TenantID
	}
	// A try never waits, so the order these are taken in does not matter.
	rows, err := tx.QueryContext(ctx, `SELECT v.k FROM (VALUES `+b.String()+`) AS v(k) WHERE pg_try_advisory_xact_lock(hashtext('kymessages:attachment-quota:' || current_schema()), hashtext(v.k))`, args...)
	if err != nil {
		return nil, err
	}
	locked, err := scanIDSet(rows)
	if err != nil {
		return nil, err
	}
	var now, busy []PoolGrant
	for _, g := range lower {
		if locked[g.TenantID] {
			now = append(now, g)
		} else {
			busy = append(busy, g)
		}
	}
	if len(now) > 0 {
		if err := c.setPoolGrantsTx(ctx, tx, now); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	var still []PoolGrant
	for i, g := range busy {
		wait := min(poolGrantLockWait, time.Until(deadline))
		if wait < time.Millisecond {
			still = append(still, busy[i:]...)
			break
		}
		if err := c.lowerPoolGrants(ctx, []PoolGrant{g}, wait); errors.Is(err, errPoolGrantBusy) {
			still = append(still, g)
		} else if err != nil {
			return nil, err
		}
	}
	return still, nil
}

// errPoolGrantBusy reports an org whose quota lock stayed taken for the whole wait.
var errPoolGrantBusy = errors.New("store: org quota lock busy")

// lowerPoolGrants stores grants under their orgs' quota locks in one transaction. With wait (one
// org, PostgreSQL) the lock is waited for at most that long, else errPoolGrantBusy.
func (c *chatStore) lowerPoolGrants(ctx context.Context, grants []PoolGrant, wait time.Duration) error {
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ids := make([]string, len(grants))
	for i, g := range grants {
		ids[i] = g.TenantID
	}
	if wait > 0 {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, wait.Milliseconds())); err != nil {
			return err
		}
	}
	if err := c.lockAttachmentQuotasTx(ctx, tx, ids); err != nil {
		if pgErr := (*pgconn.PgError)(nil); wait > 0 && errors.As(err, &pgErr) && pgErr.Code == "55P03" { // lock_not_available
			return errPoolGrantBusy
		}
		return err
	}
	if err := c.setPoolGrantsTx(ctx, tx, grants); err != nil {
		return err
	}
	return tx.Commit()
}

// setPoolGrantsTx stores grants whose org's quota lock tx holds.
func (c *chatStore) setPoolGrantsTx(ctx context.Context, tx *sql.Tx, grants []PoolGrant) error {
	values, args := poolGrantValues(grants)
	_, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET pool_reported_bytes = v.column3, pool_ceiling_bytes = v.column4, pool_expires_at = v.column5
FROM (VALUES `+values+`) AS v
WHERE tenants.id = v.column1 AND tenants.pool_seq = v.column2 AND tenants.pool_required_seq = 0`), args...)
	return err
}

// poolGrantValues is the VALUES list of grants: (id, seq, reported, ceiling, expires).
func poolGrantValues(grants []PoolGrant) (string, []any) {
	rows := make([]string, len(grants))
	args := make([]any, 0, 5*len(grants))
	for i, g := range grants {
		rows[i] = `(CAST(? AS TEXT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT))`
		args = append(args, g.TenantID, g.Seq, g.ReportedBytes, g.CeilingBytes, g.ExpiresAtMs)
	}
	return strings.Join(rows, ","), args
}

// scanIDSet reads one text column into a set and closes rows.
func scanIDSet(rows *sql.Rows) (map[string]bool, error) {
	set := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		set[id] = true
	}
	return set, errors.Join(rows.Err(), rows.Close())
}

// RecordStalePoolReport fences growth after sequence rewind without following the newer writer.
func (c *chatStore) RecordStalePoolReport(ctx context.Context, tenantID string, sentSeq, heldSeq int64) error {
	if heldSeq < sentSeq {
		return ErrInvalidInput
	}
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET pool_required_seq = ?, pool_ceiling_bytes = NULL, pool_expires_at = NULL WHERE id = ? AND pool_seq = ?`), heldSeq, tenantID, sentSeq)
	return err
}

// RaisePoolSeq is an explicit offline operator reconciliation, never an automatic reporter action.
func (c *chatStore) RaisePoolSeq(ctx context.Context, tenantID string, seq int64) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET pool_seq = CASE WHEN pool_seq < ? THEN ? ELSE pool_seq END, pool_required_seq = 0 WHERE id = ? AND pool_required_seq <= ?`), seq, seq, tenantID, seq)
	return err
}
