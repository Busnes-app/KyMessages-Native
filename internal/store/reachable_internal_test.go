package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
)

// A probe that only waited for a connection says so; a database that fails is its own error.
func TestReachableTellsABusyPoolFromAFailure(t *testing.T) {
	st, err := Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: t.TempDir() + "/k.db"})
	if err != nil {
		t.Fatal(err)
	}
	s := st.(*SQLStore)
	probe := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		return s.Reachable(ctx)
	}
	if err := probe(); err != nil {
		t.Fatal(err)
	}
	conn, err := s.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := probe(); !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("every connection in use: %v", err)
	}
	conn.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := probe(); err == nil || errors.Is(err, ErrPoolBusy) {
		t.Fatalf("closed database: %v", err)
	}
}
