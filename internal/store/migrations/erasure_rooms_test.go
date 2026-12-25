package migrations_test

import (
	"database/sql"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store/migrations"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// Erasures from before migration 92 removed every row at once: none of them begins again.
func TestErasuresBeforeTheListHaveNoRowsLeft(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	driver := cfg.Driver
	if driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrations.RunThrough(t.Context(), db, cfg.Driver, 91); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO user_erasure_state (user_id, tenant_id, completed_at) VALUES ('waits for files', 'default', NULL), ('complete', 'default', 5)`); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Run(t.Context(), db, cfg.Driver); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int64{"waits for files": 0, "complete": 5} {
		var at sql.NullInt64
		if err := db.QueryRow(`SELECT rows_erased_at FROM user_erasure_state WHERE user_id = '` + id + `'`).Scan(&at); err != nil || !at.Valid || at.Int64 != want {
			t.Errorf("%s: %+v %v, want %d", id, at, err, want)
		}
	}
}
