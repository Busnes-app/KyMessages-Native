package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// The report's usage queries, and the check each upload makes, add up an org's bytes from
// migration 89's indexes, not from the attachment rows.
func TestPoolUsageIsReadFromTheIndexes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openRevokeTestStore(t)
	c := s.Chat().(*chatStore)
	built, err := s.BuildBackgroundIndexes(ctx)
	if err != nil || (s.driver == "postgres") != (len(built) == 2) {
		t.Fatalf("built %v, %v", built, err)
	}
	explain := "EXPLAIN QUERY PLAN "
	if s.driver == "postgres" {
		explain = "EXPLAIN "
		// Enough rows, on one connection with foreign keys off, that no plan reads a whole table.
		conn, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for _, q := range []string{
			`SET session_replication_role = replica`,
			`INSERT INTO tenants (id, slug, display_name, plan, status, created_at) SELECT 'org'||g, 'org'||g, 'org', 'free', 'active', 0 FROM generate_series(1, 200) g`,
			`INSERT INTO attachments (id, tenant_id, room_id, uploader_id, blob_key, filename, mime_type, size_bytes, sha256_hex, created_at)
SELECT 'a'||g, 'org'||(g % 200 + 1), 'r', 'u', 'b'||g, 'f', 'm', 1000, '', 0 FROM generate_series(1, 20000) g`,
			`INSERT INTO retained_attachment_versions (tenant_id, blob_key, version_id, attachment_id, uploader_id, uploader_provider, uploader_subject, size_bytes, sha256_hex, retained_at)
SELECT 'org'||(g % 200 + 1), 'b'||g, 'v', 'a'||g, 'u', '', '', 1000, '', 0 FROM generate_series(1, 20000) g`,
			`VACUUM ANALYZE attachments, retained_attachment_versions, tenants`,
			`RESET session_replication_role`,
		} {
			if _, err := conn.ExecContext(ctx, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"every org's usage": {c.poolUsagesSQL(), []any{int64(1), "", ""}},
		"numbered orgs":     {c.numberedUsagesSQL(3), []any{int64(1), "org1", "org2", "org3"}},
	} {
		rows, err := s.db.QueryContext(ctx, explain+q.sql, q.args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cols, _ := rows.Columns()
		var plan strings.Builder
		for rows.Next() {
			row := make([]any, len(cols))
			for i := range row {
				row[i] = new(any)
			}
			if err := rows.Scan(row...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&plan, *row[len(row)-1].(*any))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		for _, index := range []string{"idx_attachments_tenant_size", "idx_retained_versions_tenant_size"} {
			want := "Index Only Scan using " + index
			if s.driver == "sqlite" {
				want = "USING COVERING INDEX " + index
			}
			if !strings.Contains(plan.String(), want) {
				t.Errorf("%s: want %q in\n%s", name, want, plan.String())
			}
		}
	}
}
