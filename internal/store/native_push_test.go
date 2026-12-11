package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

const (
	nativeFCMToken = "fcm-token:APA91bExampleRegistrationToken_0123456789"
	nativeUPAuth   = "dXAtYXV0aC1zZWNyZXQtMTY" // base64url, as the device sends it
	nativeUPKey    = "BPublicP256dhKeyForTheDevice"
)

func nativeUser(t *testing.T, st store.Store, id string) {
	t.Helper()
	if err := st.Users().CreateUser(context.Background(), &store.User{ID: id, Username: id, Role: "user", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func fcmTarget(userID, sess, token string) *store.NativePushTarget {
	return &store.NativePushTarget{TenantID: store.DefaultTenantID, UserID: userID, SessionHash: sess,
		Transport: store.NativeTransportFCM, Token: token, Capabilities: store.NativeCapabilityRing}
}

func upTarget(userID, sess, endpoint string) *store.NativePushTarget {
	return &store.NativePushTarget{TenantID: store.DefaultTenantID, UserID: userID, SessionHash: sess,
		Transport: store.NativeTransportUnifiedPush, Token: endpoint, P256DH: nativeUPKey, Auth: nativeUPAuth,
		Capabilities: store.NativeCapabilityRing}
}

// storedNativeRow reads every column of the row as text, as a database dump would.
func storedNativeRow(t *testing.T, cfg config.DatabaseConfig, sess string) (row, token, auth string) {
	t.Helper()
	db, rb := rawDB(t, cfg)
	var id, tenant, user, hash, transport, p256dh, caps string
	var gen, created, updated, ok int64
	if err := db.QueryRow(rb(`SELECT id, principal_tenant_id, user_id, session_token_hash, transport, token_sealed, p256dh,
		auth_sealed, capabilities, generation, created_at, updated_at, last_ok_at
		FROM native_push_targets WHERE session_token_hash = ?`), sess).Scan(
		&id, &tenant, &user, &hash, &transport, &token, &p256dh, &auth, &caps, &gen, &created, &updated, &ok); err != nil {
		t.Fatal(err)
	}
	return strings.Join([]string{id, tenant, user, hash, transport, token, p256dh, auth, caps}, "|"), token, auth
}

func TestNativePushTargetIsSealedAtRest(t *testing.T) {
	t.Parallel()
	st, cfg := sealedStore(t)
	ctx := context.Background()
	nativeUser(t, st, "usr_np_seal")
	fcmSess, upSess := liveSession(t, st, "usr_np_seal"), liveSession(t, st, "usr_np_seal")
	endpoint := "https://ntfy.example/up/secret-topic-123"
	if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_seal", fcmSess, nativeFCMToken), 10); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().UpsertNativePushTarget(ctx, upTarget("usr_np_seal", upSess, endpoint), 10); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ sess, token, auth string }{{fcmSess, nativeFCMToken, ""}, {upSess, endpoint, nativeUPAuth}} {
		row, token, auth := storedNativeRow(t, cfg, c.sess)
		if strings.Contains(row, c.token) || strings.Contains(row, nativeUPAuth) || !strings.HasPrefix(token, "v1:") {
			t.Fatalf("row holds a plaintext secret: %q", row)
		}
		if (c.auth != "") != strings.HasPrefix(auth, "v1:") {
			t.Fatalf("auth_sealed = %q", auth)
		}
		got, err := st.Chat().GetNativePushTarget(ctx, c.sess)
		if err != nil || got.Token != c.token || got.Auth != c.auth || got.TenantID != store.DefaultTenantID || got.Generation != 1 {
			t.Fatalf("round trip: %v %+v", err, got)
		}
	}
}

// A sealed value moved to another row does not open there: the AAD names the row.
func TestNativePushTokenCopiedToAnotherRowDoesNotOpen(t *testing.T) {
	t.Parallel()
	st, cfg := sealedStore(t)
	ctx := context.Background()
	nativeUser(t, st, "usr_np_swap")
	a, b := liveSession(t, st, "usr_np_swap"), liveSession(t, st, "usr_np_swap")
	for _, s := range []string{a, b} {
		if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_swap", s, nativeFCMToken+s), 10); err != nil {
			t.Fatal(err)
		}
	}
	_, tokenA, _ := storedNativeRow(t, cfg, a)
	db, rb := rawDB(t, cfg)
	if _, err := db.Exec(rb(`UPDATE native_push_targets SET token_sealed = ? WHERE session_token_hash = ?`), tokenA, b); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Chat().GetNativePushTarget(ctx, b); err == nil {
		t.Fatalf("a token copied from another row opened: %+v", got)
	}
}

func TestNativePushWithoutKeyRefusesToStore(t *testing.T) {
	t.Parallel()
	cfg := testdb.Config(t)
	seedSQLiteTestStore(t, cfg)
	cfg.EncryptionKey = nil
	st, err := store.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	nativeUser(t, st, "usr_np_nokey")
	sess := liveSession(t, st, "usr_np_nokey")
	if _, err := st.Chat().UpsertNativePushTarget(context.Background(), fcmTarget("usr_np_nokey", sess, nativeFCMToken), 10); err == nil {
		t.Fatal("stored a native push token without a sealing key")
	}
	if _, err := st.Chat().GetNativePushTarget(context.Background(), sess); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a row was written: %v", err)
	}
}

// The daily refresh with unchanged values keeps (id, generation), so an in-flight send's
// fence stays valid; a new token or new keys bump generation.
func TestNativePushRefreshKeepsGenerationAndChangeBumpsIt(t *testing.T) {
	t.Parallel()
	st, cfg := sealedStore(t)
	ctx := context.Background()
	nativeUser(t, st, "usr_np_gen")
	sess := liveSession(t, st, "usr_np_gen")
	endpoint := "https://ntfy.example/up/gen"
	first, err := st.Chat().UpsertNativePushTarget(ctx, upTarget("usr_np_gen", sess, endpoint), 10)
	if err != nil {
		t.Fatal(err)
	}
	db, rb := rawDB(t, cfg)
	if _, err := db.Exec(rb(`UPDATE native_push_targets SET updated_at = 1, last_ok_at = 1 WHERE id = ?`), first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().UpsertNativePushTarget(ctx, upTarget("usr_np_gen", sess, endpoint), 10); err != nil {
		t.Fatal(err)
	}
	got, err := st.Chat().GetNativePushTarget(ctx, sess)
	if err != nil || got.ID != first.ID || got.Generation != 1 || got.UpdatedAt <= 1 || got.LastOKAt <= 1 {
		t.Fatalf("identical refresh: %v %+v", err, got)
	}

	changed := upTarget("usr_np_gen", sess, endpoint)
	changed.Auth = "bmV3LWF1dGgtc2VjcmV0LTE2"
	steps := []*store.NativePushTarget{
		changed,
		upTarget("usr_np_gen", sess, endpoint+"/rotated"),
		fcmTarget("usr_np_gen", sess, nativeFCMToken),
	}
	for i, next := range steps {
		if _, err := st.Chat().UpsertNativePushTarget(ctx, next, 10); err != nil {
			t.Fatal(err)
		}
		got, err := st.Chat().GetNativePushTarget(ctx, sess)
		if err != nil || got.ID != first.ID || got.Generation != int64(i+2) || got.Token != next.Token || got.Auth != next.Auth || got.P256DH != next.P256DH {
			t.Fatalf("step %d: %v %+v", i, err, got)
		}
	}

	// A row that no longer opens counts as changed and is healed.
	if _, err := db.Exec(rb(`UPDATE native_push_targets SET token_sealed = 'v1:garbage' WHERE id = ?`), first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_gen", sess, nativeFCMToken), 10); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Chat().GetNativePushTarget(ctx, sess); err != nil || got.Token != nativeFCMToken || got.Generation != 5 {
		t.Fatalf("heal: %v %+v", err, got)
	}
}

// Beyond ten targets the user's oldest last_ok_at goes; a refreshed one survives; other
// users are untouched.
func TestNativePushCapEvictsOldestLastOK(t *testing.T) {
	t.Parallel()
	st, cfg := sealedStore(t)
	ctx := context.Background()
	db, rb := rawDB(t, cfg)
	nativeUser(t, st, "usr_np_cap")
	nativeUser(t, st, "usr_np_other")
	other := liveSession(t, st, "usr_np_other")
	if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_other", other, nativeFCMToken), 10); err != nil {
		t.Fatal(err)
	}
	var sessions []string
	for i := 0; i < 10; i++ {
		s := liveSession(t, st, "usr_np_cap")
		sessions = append(sessions, s)
		if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_cap", s, fmt.Sprintf("%s%d", nativeFCMToken, i)), 10); err != nil {
			t.Fatal(err)
		}
		// Ages: session 0 oldest.
		if _, err := db.Exec(rb(`UPDATE native_push_targets SET last_ok_at = ? WHERE session_token_hash = ?`), int64(100+i), s); err != nil {
			t.Fatal(err)
		}
	}
	// Refresh session 0 (identical): it becomes newest, so session 1 is now the oldest.
	if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_cap", sessions[0], nativeFCMToken+"0"), 10); err != nil {
		t.Fatal(err)
	}
	eleventh := liveSession(t, st, "usr_np_cap")
	if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_cap", eleventh, nativeFCMToken+"x"), 10); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(rb(`SELECT COUNT(*) FROM native_push_targets WHERE user_id = ?`), "usr_np_cap").Scan(&n); err != nil || n != 10 {
		t.Fatalf("targets = %d, %v", n, err)
	}
	if _, err := st.Chat().GetNativePushTarget(ctx, sessions[1]); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("oldest last_ok_at kept: %v", err)
	}
	for _, s := range []string{sessions[0], sessions[2], eleventh, other} {
		if _, err := st.Chat().GetNativePushTarget(ctx, s); err != nil {
			t.Fatalf("target %s evicted: %v", s, err)
		}
	}
}

// Every way a session ends takes its target with it, and a session that is already gone
// cannot register one.
func TestNativePushTargetGoesWithItsSession(t *testing.T) {
	t.Parallel()
	st, cfg := sealedStore(t)
	ctx := context.Background()
	nativeUser(t, st, "usr_np_end")
	register := func() string {
		s := liveSession(t, st, "usr_np_end")
		if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_end", s, nativeFCMToken), 10); err != nil {
			t.Fatal(err)
		}
		return s
	}
	gone := func(name, s string) {
		t.Helper()
		if _, err := st.Chat().GetNativePushTarget(ctx, s); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: target outlived its session: %v", name, err)
		}
	}

	s := register()
	if err := st.Sessions().RevokeSessionToken(ctx, s); err != nil {
		t.Fatal(err)
	}
	gone("revocation", s)
	if _, err := st.Chat().UpsertNativePushTarget(ctx, fcmTarget("usr_np_end", s, nativeFCMToken), 10); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("registered on a revoked session: %v", err)
	}

	s = register()
	if err := st.Sessions().DeleteSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	gone("logout", s)

	s = register()
	db, rb := rawDB(t, cfg)
	if _, err := db.Exec(rb(`UPDATE sessions SET expires_at = ? WHERE token_hash = ?`), time.Now().Add(-time.Minute), s); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sessions().GetSession(ctx, s); !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("expected session_expired, got %v", err)
	}
	gone("expiry", s)

	s1, s2 := register(), register()
	if err := st.Chat().DeleteNativePushTarget(ctx, s1); err != nil {
		t.Fatal(err)
	}
	gone("DELETE", s1)
	if err := st.Sessions().DeleteUserSessions(ctx, "usr_np_end"); err != nil {
		t.Fatal(err)
	}
	gone("device removal", s2)
}
