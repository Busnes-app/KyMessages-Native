package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// The org storage pool (multi mode). KyIdentity holds each org's pool across every app; this
// app reports the bytes it stores per org and receives a grant: a ceiling it may fill until the
// grant expires, or, while KyIdentity gives no answer, for poolOutageGrace after the report that
// got the grant. Writes that add bytes check it under the tenant's quota lock; writes that free
// bytes never do.

const (
	poolOutageGrace = 24 * time.Hour
	// poolClockSlack: an answer further in the future than this was stamped before the database
	// clock was set back (or a failover) and counts as missing, or it would stretch the grace.
	poolClockSlack = 5 * time.Minute
	// PoolGrantAhead: a grant lasts 15 minutes at most, so one expiring later than this was dated by
	// a wrong clock and counts as expired.
	PoolGrantAhead = 15*time.Minute + poolClockSlack
)

// poolCeilingTx returns tenantID's usable ceiling, by the database clock, or ErrPoolUnavailable.
func (c *chatStore) poolCeilingTx(ctx context.Context, tx *sql.Tx, tenantID string) (ceiling int64, err error) {
	now := c.store.dbNowMillis()
	err = tx.QueryRowContext(ctx, c.store.rebind(`SELECT pool_ceiling_bytes FROM tenants WHERE id = ? AND pool_ceiling_bytes IS NOT NULL AND (
	pool_expires_at > `+now+` AND pool_expires_at <= `+now+` + ? OR
	pool_answered_at > `+now+` - ? AND pool_answered_at <= `+now+` + ?)`),
		tenantID, PoolGrantAhead.Milliseconds(), poolOutageGrace.Milliseconds(), poolClockSlack.Milliseconds()).Scan(&ceiling)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrPoolUnavailable
	}
	return ceiling, err
}

// PoolUsage is one org's storage figure for a pool report.
type PoolUsage struct {
	TenantID      string
	UsedBytes     int64  // posted/staged attachments, retained versions and live upload reservations
	ReportedBytes *int64 // last reported usage
	CeilingBytes  *int64
	ExpiresInMs   *int64 // until the grant expires, by the database clock
}

// PoolUsages lists every active org with its usage, or only tenantID when it is set.
func (c *chatStore) PoolUsages(ctx context.Context, nowMs int64, tenantID string) ([]PoolUsage, error) {
	rows, err := c.store.db.QueryContext(ctx, c.poolUsagesSQL(), nowMs, tenantID, tenantID)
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
		u.ReportedBytes, u.CeilingBytes, u.ExpiresInMs = nullPtr(rep), nullPtr(ceil), nullPtr(exp)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (c *chatStore) poolUsagesSQL() string {
	return c.store.rebind(`
SELECT t.id, ` + poolUsedSQL + `,
	t.pool_reported_bytes, t.pool_ceiling_bytes, t.pool_expires_at - ` + c.store.dbNowMillis() + `
FROM tenants t WHERE t.status = 'active' AND ` + directoryReady("t") + ` AND (? = '' OR t.id = ?) ORDER BY t.id`)
}

// numberedUsagesSQL is the usage of orgs just numbered (NextPoolReports).
func (c *chatStore) numberedUsagesSQL(orgs int) string {
	return c.store.rebind(`SELECT t.id, ` + poolUsedSQL + ` FROM tenants t WHERE t.id IN (` + sqlList(orgs) + `) ORDER BY t.id`)
}

// poolUsedSQL is the bytes org t stores: posted and staged attachments, retained versions and
// live upload reservations (one parameter: now, Unix ms). The background indexes answer the first two.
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

// PoolReportNumber is one org's numbered report: its sequence, the usage it carries and when it
// was numbered (Unix ms, the database clock). Its answer is dated by that time, so neither a
// replica's clock nor how long the answer took to arrive or to be stored matters.
type PoolReportNumber struct {
	TenantID        string
	Seq, Used, AtMs int64
}

// NextPoolReport numbers one report for tenantID (NextPoolReports): ErrNotFound for an unknown
// org, ErrPoolUnavailable while its sequence awaits operator reconciliation.
func (c *chatStore) NextPoolReport(ctx context.Context, tenantID string) (seq, used int64, err error) {
	numbered, skipped, err := c.NextPoolReports(ctx, []string{tenantID})
	switch {
	case err != nil:
		return 0, 0, err
	case len(skipped) > 0:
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
// skipped and numbered nothing; so is, on PostgreSQL, one of several whose row another transaction
// holds, so that a stuck row costs no other org its report (a single org waits for its row). An
// unknown org is left out.
func (c *chatStore) NextPoolReports(ctx context.Context, tenantIDs []string) (numbered []PoolReportNumber, skipped []string, err error) {
	ids := slices.Clone(tenantIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) == 0 {
		return nil, nil, nil
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if c.store.driver == "postgres" && len(ids) > 1 {
		if ids, skipped, err = c.lockFreeTenantsTx(ctx, tx, ids); err != nil {
			return nil, nil, err
		}
		if len(ids) == 0 {
			return nil, skipped, nil
		}
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	in := sqlList(len(ids))
	// A time too far in the future is dropped here, once a minute in an outage, so it does not
	// count again when the clock gets there.
	now := c.store.dbNowMillis()
	rows, err := tx.QueryContext(ctx, c.store.rebind(`UPDATE tenants SET pool_seq = CASE WHEN pool_required_seq = 0 THEN pool_seq + 1 ELSE pool_seq END,
	pool_answered_at = CASE WHEN pool_answered_at <= `+now+` + ? THEN pool_answered_at END,
	pool_expires_at = CASE WHEN pool_expires_at <= `+now+` + ? THEN pool_expires_at END
WHERE id IN (`+in+`) RETURNING id, pool_seq, pool_required_seq, `+now), append([]any{poolClockSlack.Milliseconds(), PoolGrantAhead.Milliseconds()}, args...)...)
	if err != nil {
		return nil, nil, err
	}
	seqs := make(map[string]PoolReportNumber, len(ids))
	for rows.Next() {
		var n PoolReportNumber
		var required int64
		if err := rows.Scan(&n.TenantID, &n.Seq, &required, &n.AtMs); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if required != 0 {
			skipped = append(skipped, n.TenantID)
		} else {
			seqs[n.TenantID] = n
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	if len(seqs) == 0 {
		return nil, skipped, tx.Commit()
	}
	rows, err = tx.QueryContext(ctx, c.numberedUsagesSQL(len(ids)), append([]any{nowMilli()}, args...)...)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id string
		var used int64
		if err := rows.Scan(&id, &used); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if n, ok := seqs[id]; ok {
			n.Used = used
			numbered = append(numbered, n)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	return numbered, skipped, tx.Commit()
}

// PoolGrant is KyIdentity's grant for one org's report with sequence Seq, numbered at
// NumberedAtMs (PoolReportNumber.AtMs; 0: no outage grace). ExpiresAtMs counts from there too.
type PoolGrant struct {
	TenantID                                                    string
	Seq, ReportedBytes, CeilingBytes, ExpiresAtMs, NumberedAtMs int64
}

// SetPoolGrant stores KyIdentity's grant for the report with seq (SetPoolGrants), or answers
// ErrPoolUnavailable while another transaction holds the org's row.
func (c *chatStore) SetPoolGrant(ctx context.Context, tenantID string, seq, reportedBytes, ceilingBytes, expiresAtMs int64) error {
	_, busy, err := c.SetPoolGrants(ctx, []PoolGrant{{TenantID: tenantID, Seq: seq, ReportedBytes: reportedBytes, CeilingBytes: ceilingBytes, ExpiresAtMs: expiresAtMs}})
	if err == nil && len(busy) > 0 {
		return ErrPoolUnavailable
	}
	return err
}

// SetPoolGrants stores each grant in one statement, higher or lower, unless a later report was
// numbered for its org since (that report's answer, not this one, is current); stored counts
// the grants written. On PostgreSQL it skips orgs whose row another transaction holds and returns
// them in busy: only their grants are left to store, so a stuck row costs no other org its grant.
// No single grant can fail the statement either: it sets plain, nullable BIGINT columns with no
// constraint or trigger.
//
// It takes no quota lock: an upload checks the ceiling again under that lock when it commits, so
// only a commit that already read the old ceiling can still land above a lower one. Waiting for
// that commit would end in the same bytes and the same ceiling, and admit more uploads under the
// old one meanwhile. Uploads never lock the org's row.
func (c *chatStore) SetPoolGrants(ctx context.Context, grants []PoolGrant) (stored int, busy []string, err error) {
	if len(grants) == 0 {
		return 0, nil, nil
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if c.store.driver == "postgres" {
		ids := make([]string, len(grants))
		for i, g := range grants {
			ids[i] = g.TenantID
		}
		if _, busy, err = c.lockFreeTenantsTx(ctx, tx, ids); err != nil {
			return 0, nil, err
		}
	}
	rows := make([]string, 0, len(grants))
	args := make([]any, 0, 6*len(grants))
	for _, g := range grants {
		if slices.Contains(busy, g.TenantID) {
			continue
		}
		var answered any
		if g.NumberedAtMs != 0 {
			answered = g.NumberedAtMs
		}
		rows = append(rows, `(CAST(? AS TEXT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS BIGINT))`)
		args = append(args, g.TenantID, g.Seq, g.ReportedBytes, g.CeilingBytes, g.ExpiresAtMs, answered)
	}
	if len(rows) == 0 {
		return 0, busy, nil
	}
	res, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET pool_reported_bytes = v.column3, pool_ceiling_bytes = v.column4, pool_expires_at = v.column5,
	pool_answered_at = v.column6
FROM (VALUES `+strings.Join(rows, ",")+`) AS v
WHERE tenants.id = v.column1 AND tenants.pool_seq = v.column2 AND tenants.pool_required_seq = 0`), args...)
	if err != nil {
		return 0, nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return int(n), busy, nil
}

// lockFreeTenantsTx locks (PostgreSQL) the rows of ids that no other transaction holds, without
// waiting, and returns them. busy are those another one holds; an unknown org is in neither. A
// foreign-key check does not make a row busy.
func (c *chatStore) lockFreeTenantsTx(ctx context.Context, tx *sql.Tx, ids []string) (free, busy []string, err error) {
	pick := func(ids []string, lock string) ([]string, error) {
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		rows, err := tx.QueryContext(ctx, c.store.rebind(`SELECT id FROM tenants WHERE id IN (`+sqlList(len(ids))+`)`+lock), args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, rows.Err()
	}
	if free, err = pick(ids, ` FOR NO KEY UPDATE SKIP LOCKED`); err != nil {
		return nil, nil, err
	}
	rest := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(free, id) })
	if len(rest) > 0 {
		busy, err = pick(rest, "")
	}
	return free, busy, err
}

// EndPoolOutageGrace records that KyIdentity answered these orgs' reports without a usable grant:
// that is no outage, so their last grant counts only until it expires. A report that is no longer
// its org's latest ends nothing: a grant may have come since. An org whose row another
// transaction holds is skipped: ErrPoolUnavailable, and the answer to its next report ends it.
func (c *chatStore) EndPoolOutageGrace(ctx context.Context, reports []PoolReportNumber) error {
	if len(reports) == 0 {
		return nil
	}
	tx, err := c.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var busy []string
	if c.store.driver == "postgres" {
		ids := make([]string, len(reports))
		for i, r := range reports {
			ids[i] = r.TenantID
		}
		if _, busy, err = c.lockFreeTenantsTx(ctx, tx, ids); err != nil {
			return err
		}
	}
	var rows []string
	var args []any
	for _, r := range reports {
		if !slices.Contains(busy, r.TenantID) {
			rows = append(rows, `(CAST(? AS TEXT), CAST(? AS BIGINT))`)
			args = append(args, r.TenantID, r.Seq)
		}
	}
	if len(rows) > 0 {
		if _, err := tx.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET pool_answered_at = NULL WHERE (id, pool_seq) IN (VALUES `+strings.Join(rows, ",")+`)`), args...); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(busy) > 0 {
		return ErrPoolUnavailable
	}
	return nil
}

// RecordStalePoolReport fences growth after sequence rewind without following the newer writer.
// On PostgreSQL it answers ErrPoolUnavailable at once while another transaction holds the org's row.
func (c *chatStore) RecordStalePoolReport(ctx context.Context, tenantID string, sentSeq, heldSeq int64) error {
	if heldSeq < sentSeq {
		return ErrInvalidInput
	}
	const fenced = ` FROM tenants WHERE id = ? AND pool_seq = ?`
	lock := ""
	if c.store.driver == "postgres" {
		lock = ` FOR NO KEY UPDATE SKIP LOCKED` // as lockFreeTenantsTx: a foreign-key check does not count
	}
	res, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET pool_required_seq = ?, pool_ceiling_bytes = NULL, pool_expires_at = NULL, pool_answered_at = NULL WHERE id IN (SELECT id`+fenced+lock+`)`), heldSeq, tenantID, sentSeq)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 || c.store.driver != "postgres" {
		return err
	}
	// Nothing to fence once a later report is numbered; otherwise the row was locked.
	var locked bool
	if err := c.store.db.QueryRowContext(ctx, c.store.rebind(`SELECT EXISTS (SELECT 1`+fenced+`)`), tenantID, sentSeq).Scan(&locked); err != nil {
		return err
	}
	if locked {
		return ErrPoolUnavailable
	}
	return nil
}

// RaisePoolSeq is an explicit offline operator reconciliation, never an automatic reporter action.
func (c *chatStore) RaisePoolSeq(ctx context.Context, tenantID string, seq int64) error {
	_, err := c.store.db.ExecContext(ctx, c.store.rebind(`UPDATE tenants SET pool_seq = CASE WHEN pool_seq < ? THEN ? ELSE pool_seq END, pool_required_seq = 0 WHERE id = ? AND pool_required_seq <= ?`), seq, seq, tenantID, seq)
	return err
}
