package api

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/jackc/pgx/v5/pgconn"
)

// Not parallel: it reads the process's log.
func TestStoreUnavailableLogsNoSubmittedValue(t *testing.T) {
	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(orig) })
	s := &Server{config: &config.Config{}}
	for want, err := range map[string]error{
		"database error 22P02": fmt.Errorf("read: %w", &pgconn.PgError{Code: "22P02", Message: `invalid input syntax: "private-value"`}),
		"no connection":        errors.New("no connection"),
	} {
		logs.Reset()
		w := httptest.NewRecorder()
		s.writeUnavailable(w, err)
		if got := logs.String(); w.Code != 503 || !strings.Contains(got, want) || strings.Contains(got, "private-value") {
			t.Errorf("status %d, logged %q, want %q", w.Code, got, want)
		}
	}
}
