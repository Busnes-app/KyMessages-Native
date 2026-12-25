package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A write that loses a race to a concurrent insert of the same username meets the UNIQUE
// constraint after usernameTaken passed. Each engine's real error must become ErrUsernameTaken;
// other unique violations must not.
func TestUsernameUniqueViolationIsTyped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	opened, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	s := opened.(*SQLStore)
	insert := func(id, username string) error {
		now := time.Now().UTC()
		_, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO users (id, username, created_at, updated_at) VALUES (?, ?, ?, ?)`), id, username, now, now)
		return err
	}
	if err := insert("u1", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := insert("u2", "other"); err != nil {
		t.Fatal(err)
	}

	dupName := insert("u3", "admin")
	if got := uniqueError(dupName); !errors.Is(got, ErrUsernameTaken) {
		t.Fatalf("username violation %v -> %v, want ErrUsernameTaken", dupName, got)
	}
	dupID := insert("u1", "fresh")
	if got := uniqueError(dupID); errors.Is(got, ErrUsernameTaken) || !errors.Is(got, ErrAlreadyExists) {
		t.Fatalf("id violation %v -> %v, want ErrAlreadyExists only", dupID, got)
	}
	_, rename := s.db.ExecContext(ctx, s.rebind(`UPDATE users SET username = ? WHERE id = ?`), "admin", "u2")
	if got := uniqueError(rename); !errors.Is(got, ErrUsernameTaken) {
		t.Fatalf("rename violation %v -> %v, want ErrUsernameTaken", rename, got)
	}
	if got := uniqueError(nil); got != nil {
		t.Fatalf("nil -> %v", got)
	}
}

// The writes of the directory leave the accounts of the installer alone, also their names.
func TestNobodyTakesAnInstallerAccountsName(t *testing.T) {
	t.Parallel()
	s := openRevokeTestStore(t)
	ctx := t.Context()
	account := func(id, status string) *User {
		return &User{ID: id, Username: "ops", Role: "user", Status: status, SSOProvider: "kyidentity", SSOSubject: "kid-" + id}
	}
	if err := s.Users().CreateUser(ctx, account("usr_0123456789abcdef01234567", "inactive")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, s.rebind(`INSERT INTO server_settings (key, value, updated_at) VALUES (?, '{}', ?)`), "installer.user.0123456789abcdef01234567", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.Users().CreateSSOUser(ctx, account("usr_new", "active"), SSOSession{}); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("a first sign-in: %v, want the name taken", err)
	}
	if u, err := s.Users().GetUserByID(ctx, "usr_0123456789abcdef01234567"); err != nil || u.Username != "ops" {
		t.Fatalf("the installer's account = %+v, %v", u, err)
	}
	for _, u := range []*User{{Username: "removed:"}, {Username: "removed:", SSOProvider: "kyidentity", Status: "inactive"}} {
		if !reservedUsername(u) {
			t.Errorf("%+v may have that name", u)
		}
	}
}

// Two people who get each other's old name at one moment lock the two accounts crosswise. The one
// that PostgreSQL ends then goes on by itself.
func TestTakingANameGoesOnAfterADeadlock(t *testing.T) {
	t.Parallel()
	s := openRevokeTestStore(t)
	if s.driver != "postgres" {
		t.Skip("SQLite has one writer")
	}
	ctx := t.Context()
	ann := &User{ID: "usr_ann", Username: "ann", Role: "user", Status: "inactive", SSOProvider: "kyidentity", SSOSubject: "kid-ann"}
	ben := &User{ID: "usr_ben", Username: "ben", Role: "user", Status: "inactive", SSOProvider: "kyidentity", SSOSubject: "kid-ben"}
	for _, u := range []*User{ann, ben} {
		if err := s.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run := func(q string) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	run(`SET LOCAL deadlock_timeout = '1min'`) // the other one looks for a deadlock first
	run(`UPDATE users SET id = id WHERE id = 'usr_ben'`)
	ann.Username, ann.Status = "ben", "active"
	done := make(chan error, 1)
	go func() {
		_, _, err := s.Users().ApplyDirectoryProfile(ctx, ann, DirectoryEvent{ID: "swap", Revision: 1})
		done <- err
	}()
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("it did not wait for the other account: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pg_backend_pid() = ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	run(`UPDATE users SET id = id WHERE id = 'usr_ann'`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("after the deadlock: %v", err)
	}
	for id, name := range map[string]string{"usr_ann": "ben", "usr_ben": "removed:usr_ben"} {
		if u, err := s.Users().GetUserByID(ctx, id); err != nil || u.Username != name {
			t.Errorf("%s = %+v, %v, want username %s", id, u, err, name)
		}
	}
}
