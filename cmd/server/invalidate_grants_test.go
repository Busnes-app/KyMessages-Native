package main

import (
	"context"
	"errors"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestInvalidateGrantsFromMultiEnvironment(t *testing.T) {
	if os.Getenv("KY_TEST_INVALIDATE_GRANTS_CHILD") == "1" {
		if err := runInvalidateGrants([]string{"-replicas-stopped"}, io.Discard); err != nil {
			t.Fatal(err)
		}
		return
	}
	dbCfg := testdb.Config(t)
	if dbCfg.Driver != "postgres" {
		t.Skip("multi-tenant maintenance requires PostgreSQL")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "offline-user", Username: "offline-user", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "offline-sub"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{UserID: "offline-user", TokenHash: "old-session", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, ""); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{"KY_TENANCY_MODE": "multi", "KY_DATA_DIR": t.TempDir(), "KY_DB_DRIVER": "postgres", "KY_DB_DSN": dbCfg.DSN, "KY_STAFF_ORG_ID": "00000000-0000-4000-8000-000000000001", "KY_SESSION_SECRET": "maintenance-session-secret-0123456789", "KY_ENCRYPTION_KEY": strings.Repeat("ab", 32), "KY_PUSH_ENABLED": "false", "KY_CELLS": "us-east-2", "PUSH_RELAY_URL": "", "APNS_RELAY_URL": ""} {
		t.Setenv(key, value)
	}
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("server startup accepted multi mode")
	}
	for _, args := range [][]string{nil, {"now"}, {"-replicas-stopped", "now"}} {
		if err := runInvalidateGrants(args, io.Discard); !errors.Is(err, errInvalidateGrantsUsage) {
			t.Errorf("%v: %v, want the usage", args, err)
		}
	}
	// Refused before the database is opened: this one can't be.
	t.Setenv("KY_DB_DSN", "postgres://nobody@127.0.0.1:1/none")
	if err := runInvalidateGrants(nil, io.Discard); !errors.Is(err, errInvalidateGrantsUsage) {
		t.Errorf("without the flag: %v, want the usage", err)
	}
	t.Setenv("KY_DB_DSN", dbCfg.DSN)
	if _, err := st.Sessions().GetSession(ctx, "old-session"); err != nil {
		t.Fatalf("a refused command changed something: %v", err)
	}
	// The restored database says it as well, whatever the environment does.
	if err := st.Settings().SetSetting(ctx, store.TenancyModeSettingKey, string(config.TenancyMulti)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KY_TENANCY_MODE", "single")
	t.Setenv("KY_CELLS", "")
	if err := runInvalidateGrants(nil, io.Discard); !errors.Is(err, errInvalidateGrantsUsage) {
		t.Errorf("a multi-tenant database: %v, want the usage", err)
	}
	t.Setenv("KY_TENANCY_MODE", "multi")
	t.Setenv("KY_CELLS", "us-east-2")
	cmd := exec.Command(os.Args[0], "-test.run=^TestInvalidateGrantsFromMultiEnvironment$")
	cmd.Env = append(os.Environ(), "KY_TEST_INVALIDATE_GRANTS_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("offline command: %v %s", err, out)
	}
	if _, err := st.Sessions().GetSession(ctx, "old-session"); err == nil {
		t.Fatal("offline command left restored session")
	}
	if _, err := config.LoadFromEnv(); err == nil {
		t.Fatal("maintenance lifted server gate")
	}
}

// In single mode it refuses while an instance holds the database, and lets go of it when done.
func TestInvalidateGrantsNeedsAStoppedServer(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	running, err := claimSingleInstance(ctx, st, singleInstanceTTL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := invalidateGrants(ctx, st, false, 0); err == nil || !strings.Contains(err.Error(), "stop it first") {
		t.Fatalf("with an instance running: %v", err)
	}
	if at, err := st.E2EE().LastRestore(ctx); err != nil || at != 0 {
		t.Fatalf("a refused command changed something: %d %v", at, err)
	}
	running.release()
	if err := invalidateGrants(ctx, st, false, 0); err != nil {
		t.Fatal(err)
	}
	next, err := claimSingleInstance(ctx, st, singleInstanceTTL, 0)
	if err != nil {
		t.Fatalf("the server can't start afterwards: %v", err)
	}
	next.release()
}
