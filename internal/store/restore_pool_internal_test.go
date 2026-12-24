package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// Each org's sequence becomes the largest of its own, the one KyIdentity answered and the current
// time in ms; the stale mark and every trace of an older grant go.
func TestResumePoolReports(t *testing.T) {
	ctx := context.Background()
	s := openRevokeTestStore(t)
	ahead := time.Now().Add(time.Hour).UnixMilli()
	orgs := map[string]struct{ seq, required int64 }{
		"0a000000-0000-4000-8000-000000000001": {seq: 7},                       // below everything: the time
		"0a000000-0000-4000-8000-000000000002": {seq: 7, required: 9},          // the same, marked stale
		"0a000000-0000-4000-8000-000000000003": {seq: ahead, required: 9},      // its own
		"0a000000-0000-4000-8000-000000000004": {seq: 7, required: ahead + 50}, // KyIdentity's
	}
	for id, o := range orgs {
		if _, err := s.Chat().EnsureTenant(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, s.rebind(`UPDATE tenants SET pool_seq = ?, pool_required_seq = ?,
			pool_ceiling_bytes = 1, pool_expires_at = ?, pool_answered_at = ?, pool_reported_bytes = 1 WHERE id = ?`), o.seq, o.required, ahead, ahead, id); err != nil {
			t.Fatal(err)
		}
	}
	before := time.Now().UnixMilli()
	if err := s.ResumePoolReports(ctx); err != nil {
		t.Fatal(err)
	}
	for id, o := range orgs {
		var seq, required int64
		var ceiling, expires, answered, reported sql.NullInt64
		if err := s.db.QueryRowContext(ctx, s.rebind(`SELECT pool_seq, pool_required_seq, pool_ceiling_bytes, pool_expires_at, pool_answered_at, pool_reported_bytes FROM tenants WHERE id = ?`), id).
			Scan(&seq, &required, &ceiling, &expires, &answered, &reported); err != nil {
			t.Fatal(err)
		}
		if want := max(o.seq, o.required); want >= ahead && seq != want || want < ahead && (seq < before-5000 || seq >= ahead) {
			t.Errorf("%+v: sequence %d (now %d)", o, seq, before)
		}
		if required != 0 || ceiling.Valid || expires.Valid || answered.Valid || reported.Valid {
			t.Errorf("%+v: left %d %v %v %v %v", o, required, ceiling, expires, answered, reported)
		}
	}
	var audits int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_records WHERE action = 'restore.storage_reports_resumed'`).Scan(&audits); err != nil || audits != 1 {
		t.Errorf("audit rows: %d %v", audits, err)
	}
}
