package store_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

const sealPlain = "dGhpcy1pcy1hLXNlY3JldA" // base64url, as a browser sends it

func rawDB(t *testing.T, cfg config.DatabaseConfig) (*sql.DB, func(string) string) {
	t.Helper()
	driver := "sqlite"
	if cfg.Driver == "postgres" {
		driver = "pgx"
	}
	db, err := sql.Open(driver, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rb := func(q string) string {
		if cfg.Driver != "postgres" {
			return q
		}
		n := 0
		var b strings.Builder
		for _, r := range q {
			if r == '?' {
				n++
				b.WriteString("$" + string(rune('0'+n)))
			} else {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	return db, rb
}

func sealedStore(t *testing.T) (store.Store, config.DatabaseConfig) {
	t.Helper()
	cfg := testdb.Config(t)
	seedSQLiteTestStore(t, cfg)
	st, err := store.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, cfg
}

func seedPush(t *testing.T, st store.Store, userID, endpoint string) *store.PushSubscription {
	t.Helper()
	ctx := context.Background()
	if err := st.Users().CreateUser(ctx, &store.User{ID: userID, Username: userID, Role: "user", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	sub, err := st.Chat().UpsertPushSubscription(ctx, liveSession(t, st, userID), &store.PushSubscription{
		TenantID: store.DefaultTenantID, UserID: userID, Endpoint: endpoint, P256DH: "p256dh-key", AuthSecret: sealPlain,
	}, 5)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func storedAuth(t *testing.T, cfg config.DatabaseConfig, id string) string {
	t.Helper()
	db, rb := rawDB(t, cfg)
	var v string
	if err := db.QueryRow(rb(`SELECT auth_secret FROM push_subscriptions WHERE id = ?`), id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestPushAuthSecretIsSealedAtRest(t *testing.T) {
	t.Parallel()
	st, cfg := sealedStore(t)
	sub := seedPush(t, st, "usr_seal_a", "https://push.example/a")

	if got := storedAuth(t, cfg, sub.ID); !strings.HasPrefix(got, "v1:") || strings.Contains(got, sealPlain) {
		t.Fatalf("stored auth_secret is not sealed: %q", got)
	}
	list, err := st.Chat().ListPushSubscriptions(context.Background(), store.DefaultTenantID, "usr_seal_a")
	if err != nil || len(list) != 1 || list[0].AuthSecret != sealPlain {
		t.Fatalf("round trip: %v %+v", err, list)
	}
	// Re-registering the same endpoint (key check opens the stored value) keeps working.
	if _, err := st.Chat().UpsertPushSubscription(context.Background(), liveSession(t, st, "usr_seal_a"), &store.PushSubscription{
		TenantID: store.DefaultTenantID, UserID: "usr_seal_a", Endpoint: "https://push.example/a", P256DH: "p256dh-key", AuthSecret: sealPlain,
	}, 5); err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if got := storedAuth(t, cfg, sub.ID); !strings.HasPrefix(got, "v1:") {
		t.Fatalf("re-register stored %q", got)
	}
}

func TestPushAuthSecretCopiedToAnotherRowDoesNotOpen(t *testing.T) {
	t.Parallel()
	st, cfg := sealedStore(t)
	a := seedPush(t, st, "usr_swap_a", "https://push.example/swap-a")
	b := seedPush(t, st, "usr_swap_b", "https://push.example/swap-b")
	db, rb := rawDB(t, cfg)
	if _, err := db.Exec(rb(`UPDATE push_subscriptions SET auth_secret = ? WHERE id = ?`), storedAuth(t, cfg, a.ID), b.ID); err != nil {
		t.Fatal(err)
	}
	list, err := st.Chat().ListPushSubscriptions(context.Background(), store.DefaultTenantID, "usr_swap_b")
	if err != nil || len(list) != 0 {
		t.Fatalf("a secret sealed for another row must not open: %v %+v", err, list)
	}
}

func TestPushAuthSecretMigrationUpgradesLegacyRowsOnceAndResumes(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	seedSQLiteTestStore(t, cfg)
	ctx := context.Background()
	noKey := cfg
	noKey.EncryptionKey = nil
	st, err := store.Open(ctx, noKey) // an old build: no key, nothing sealed
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"usr_mig_1", "usr_mig_2"} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Role: "user", Status: "active", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	db, rb := rawDB(t, cfg)
	for i, id := range []string{"usr_mig_1", "usr_mig_2"} {
		if _, err := db.Exec(rb(`INSERT INTO push_subscriptions (id,tenant_id,user_id,endpoint,p256dh,auth_secret,created_at) VALUES (?,?,?,?,?,?,1)`),
			"ps_"+id, store.DefaultTenantID, id, "https://push.example/"+id, "k", sealPlain+string(rune('A'+i))); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()

	open := func() {
		s, err := store.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
	open()
	first := storedAuth(t, cfg, "ps_usr_mig_1")
	if !strings.HasPrefix(first, "v1:") || strings.Contains(first, sealPlain) {
		t.Fatalf("legacy row not upgraded: %q", first)
	}
	// Crash halfway: row 2 is back to plaintext, row 1 stays sealed.
	if _, err := db.Exec(rb(`UPDATE push_subscriptions SET auth_secret = ? WHERE id = ?`), sealPlain+"B", "ps_usr_mig_2"); err != nil {
		t.Fatal(err)
	}
	open()
	open()
	if got := storedAuth(t, cfg, "ps_usr_mig_1"); got != first {
		t.Fatalf("a sealed row was sealed again")
	}
	s, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, id := range []string{"usr_mig_1", "usr_mig_2"} {
		l, err := s.Chat().ListPushSubscriptions(ctx, store.DefaultTenantID, id)
		if err != nil || len(l) != 1 || l[0].AuthSecret != sealPlain+string(rune('A'+i)) {
			t.Fatalf("%s after migration: %v %+v", id, err, l)
		}
	}
}

func TestPushWithoutKeyRefusesToStorePlaintext(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	seedSQLiteTestStore(t, cfg)
	cfg.EncryptionKey = nil
	st, err := store.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_nokey", Username: "nokey", Role: "user", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().UpsertPushSubscription(ctx, liveSession(t, st, "usr_nokey"), &store.PushSubscription{
		TenantID: store.DefaultTenantID, UserID: "usr_nokey", Endpoint: "https://push.example/nk", P256DH: "k", AuthSecret: sealPlain,
	}, 5); err == nil {
		t.Fatal("stored a push secret without a sealing key")
	}
}

func TestPushReRegistrationHealsAnUnreadableSecret(t *testing.T) {
	t.Parallel()
	st, cfg := sealedStore(t)
	sub := seedPush(t, st, "usr_heal", "https://push.example/heal")
	db, rb := rawDB(t, cfg)
	if _, err := db.Exec(rb(`UPDATE push_subscriptions SET auth_secret = 'v1:garbage' WHERE id = ?`), sub.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().UpsertPushSubscription(context.Background(), liveSession(t, st, "usr_heal"), &store.PushSubscription{
		TenantID: store.DefaultTenantID, UserID: "usr_heal", Endpoint: "https://push.example/heal", P256DH: "p256dh-key", AuthSecret: sealPlain,
	}, 5); err != nil {
		t.Fatalf("same owner must be able to replace a damaged secret: %v", err)
	}
	l, err := st.Chat().ListPushSubscriptions(context.Background(), store.DefaultTenantID, "usr_heal")
	if err != nil || len(l) != 1 || l[0].AuthSecret != sealPlain {
		t.Fatalf("after heal: %v %+v", err, l)
	}
}
