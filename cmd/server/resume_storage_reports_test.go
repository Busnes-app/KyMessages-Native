package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// resume-storage-reports runs only with -replicas-stopped, and only in multi mode.
func TestResumeStorageReportsCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"-replicas-stopped=false"}, {"-replicas-stopped", "org"}, {"-h"}} {
		if err := runResumeStorageReports(args, io.Discard); err == nil || !strings.Contains(err.Error(), "Usage: kymessages resume-storage-reports -replicas-stopped") {
			t.Errorf("%q: %v", args, err)
		}
	}
	dbCfg := testdb.Config(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_DB_DRIVER", dbCfg.Driver)
	t.Setenv("KY_DB_DSN", dbCfg.DSN)
	t.Setenv("KY_APP_URL", "http://127.0.0.1:8080")
	if err := runResumeStorageReports([]string{"-replicas-stopped"}, io.Discard); err == nil || !strings.Contains(err.Error(), "is for multi mode") {
		t.Errorf("single mode: %v", err)
	}
	if dbCfg.Driver != "postgres" {
		return // multi mode requires PostgreSQL
	}
	ctx := context.Background()
	st, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const org = "0a000000-0000-4000-8000-000000000001"
	if _, err := st.Chat().EnsureTenant(ctx, org); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"KY_TENANCY_MODE": "multi", "KY_STAFF_ORG_ID": "00000000-0000-4000-8000-000000000001", "KY_SESSION_SECRET": "maintenance-session-secret-0123456789", "KY_ENCRYPTION_KEY": strings.Repeat("ab", 32), "KY_PUSH_ENABLED": "false", "KY_CELLS": "us-east-2", "PUSH_RELAY_URL": "", "APNS_RELAY_URL": ""} {
		t.Setenv(key, value)
	}
	var out bytes.Buffer
	if err := runResumeStorageReports([]string{"-replicas-stopped"}, &out); err != nil || !strings.Contains(out.String(), "resume for every organization") {
		t.Fatalf("multi mode: %v %q", err, out.String())
	}
	if seq, _, err := st.Chat().NextPoolReport(ctx, org); err != nil || seq < 1_700_000_000_000 {
		t.Errorf("next report %d %v, want a sequence above the time in ms", seq, err)
	}
}
