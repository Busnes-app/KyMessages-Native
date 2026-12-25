package store_test

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
	"github.com/google/uuid"
)

func seedSQLiteTestStore(t *testing.T, db config.DatabaseConfig) {
	t.Helper()
	testdb.SeedSQLiteTemplate(t, db, func(dsn string) error {
		s, err := store.Open(context.Background(), config.DatabaseConfig{Driver: "sqlite", DSN: dsn})
		if err != nil {
			return err
		}
		return s.Close()
	})
}

func newTestStore(t *testing.T) store.Store {
	t.Helper()
	db := testdb.Config(t)
	seedSQLiteTestStore(t, db)
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}

	t.Cleanup(func() {
		_ = st.Close()
	})

	return st
}

func TestUserStoreLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)

	userID := uuid.NewString()
	user := &store.User{
		ID:           userID,
		Username:     "alice",
		Email:        "alice@busnes.app",
		DisplayName:  "Alice Admin",
		PasswordHash: "argon2id$mockedhash",
		Role:         "admin",
		Status:       "active",
		SSOProvider:  "local",
	}

	// 1. Create
	if err := st.Users().CreateUser(ctx, user); err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	// Duplicate should fail
	if err := st.Users().CreateUser(ctx, user); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", err)
	}

	// 2. GetByID
	got, err := st.Users().GetUserByID(ctx, userID)
	if err != nil {
		t.Fatalf("GetUserByID error: %v", err)
	}
	if got.Username != "alice" || got.DisplayName != "Alice Admin" {
		t.Errorf("unexpected user data: %+v", got)
	}

	// 3. GetByUsername (case-insensitive)
	gotByU, err := st.Users().GetLocalUserByUsername(ctx, "ALICE")
	if err != nil {
		t.Fatalf("GetLocalUserByUsername error: %v", err)
	}
	if gotByU.ID != userID {
		t.Errorf("expected ID %s, got %s", userID, gotByU.ID)
	}

	// 4. GetByEmail
	gotByE, err := st.Users().GetUserByEmail(ctx, "alice@busnes.app")
	if err != nil {
		t.Fatalf("GetUserByEmail error: %v", err)
	}
	if gotByE.ID != userID {
		t.Errorf("expected ID %s, got %s", userID, gotByE.ID)
	}

	// 5. Update
	user.DisplayName = "Alice Operations"
	user.Role = "manager"
	if err := st.Users().UpdateUser(ctx, user); err != nil {
		t.Fatalf("UpdateUser error: %v", err)
	}
	gotUpdated, _ := st.Users().GetUserByID(ctx, userID)
	if gotUpdated.DisplayName != "Alice Operations" || gotUpdated.Role != "manager" {
		t.Errorf("update not reflected: %+v", gotUpdated)
	}

	// 6. List & Count
	users, count, err := st.Users().ListUsers(ctx, 0, 10, store.UserFilter{Field: store.UserFieldUsername, Value: "ALICE"})
	if err != nil {
		t.Fatalf("ListUsers error: %v", err)
	}
	if count != 1 || len(users) != 1 {
		t.Errorf("expected 1 user, got count=%d len=%d", count, len(users))
	}

	// 7. Delete
	if err := st.Users().DeleteUser(ctx, userID); err != nil {
		t.Fatalf("DeleteUser error: %v", err)
	}
	if _, err := st.Users().GetUserByID(ctx, userID); err != store.ErrNotFound {
		t.Fatalf("expected ErrNotFound after deletion, got %v", err)
	}
}

func TestSessionStoreLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)

	userID := uuid.NewString()
	user := &store.User{
		ID:       userID,
		Username: "bob",
		Role:     "user",
		Status:   "active",
	}
	_ = st.Users().CreateUser(ctx, user)

	tokenHash := "mockhash12345"
	sess := &store.Session{
		TokenHash: tokenHash,
		UserID:    userID,
		UserAgent: "Mozilla/5.0 BusnesApp",
		IPAddress: "127.0.0.1",
		CreatedAt: time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(1 * time.Hour),
	}

	if err := st.Sessions().CreateSession(ctx, sess, user.PasswordHash); err != nil {
		t.Fatalf("failed to create session: %v", err)
	}

	got, err := st.Sessions().GetSession(ctx, tokenHash)
	if err != nil {
		t.Fatalf("GetSession error: %v", err)
	}
	if got.UserID != userID {
		t.Errorf("expected userID %s, got %s", userID, got.UserID)
	}

	if err := st.Sessions().DeleteSession(ctx, tokenHash); err != nil {
		t.Fatalf("DeleteSession error: %v", err)
	}
	if _, err := st.Sessions().GetSession(ctx, tokenHash); err != store.ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestDevicePairingLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)

	if err := st.Users().CreateUser(ctx, &store.User{ID: "u", Username: "u", PasswordHash: "h", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	pairing := &store.DevicePairing{
		Secret:     "secret-pairing-token-abc",
		UserID:     "u",
		DeviceName: "Yoshi's Pixel 9",
		Platform:   "android",
		Status:     "pending",
		CreatedAt:  time.Now().UTC(),
		ExpiresAt:  time.Now().UTC().Add(90 * time.Second),
	}

	if err := st.Devices().CreatePairing(ctx, pairing, "h"); err != nil {
		t.Fatalf("CreatePairing error: %v", err)
	}

	bySecret, err := st.Devices().GetPairingBySecret(ctx, "secret-pairing-token-abc")
	if err != nil {
		t.Fatalf("GetPairingBySecret error: %v", err)
	}
	if bySecret.Status != "pending" {
		t.Errorf("unexpected status: %s", bySecret.Status)
	}

	if err := st.Devices().ConsumePairing(ctx, pairing.Secret, "Pixel", "android", "fcm-token-xyz"); err != nil {
		t.Fatalf("ConsumePairing error: %v", err)
	}

	updated, _ := st.Devices().GetPairingBySecret(ctx, pairing.Secret)
	if updated.Status != "consumed" || updated.PushToken != "fcm-token-xyz" {
		t.Errorf("pairing update failed: %+v", updated)
	}
}

func TestGroupStoreAndMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)

	u1 := &store.User{ID: uuid.NewString(), Username: "u1", Role: "user", Status: "active"}
	u2 := &store.User{ID: uuid.NewString(), Username: "u2", Role: "user", Status: "active"}
	_ = st.Users().CreateUser(ctx, u1)
	_ = st.Users().CreateUser(ctx, u2)

	grp := &store.Group{
		ID:          uuid.NewString(),
		DisplayName: "Engineering",
		ExternalID:  "okta-grp-eng-001",
	}

	if err := st.Groups().CreateGroup(ctx, grp); err != nil {
		t.Fatalf("CreateGroup error: %v", err)
	}

	_ = st.Groups().AddGroupMember(ctx, grp.ID, u1.ID)
	_ = st.Groups().AddGroupMember(ctx, grp.ID, u2.ID)

	got, err := st.Groups().GetGroupByID(ctx, grp.ID)
	if err != nil {
		t.Fatalf("GetGroupByID error: %v", err)
	}
	if len(got.Members) != 2 {
		t.Errorf("expected 2 members, got %d", len(got.Members))
	}

	u1Groups, err := st.Groups().GetUserGroups(ctx, u1.ID)
	if err != nil {
		t.Fatalf("GetUserGroups error: %v", err)
	}
	if len(u1Groups) != 1 || u1Groups[0].DisplayName != "Engineering" {
		t.Errorf("unexpected user groups: %+v", u1Groups)
	}
}

func TestAuditAndSettings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)

	// Audit log
	rec := &store.AuditRecord{
		UserID:    "user-1",
		Action:    "auth.login",
		Resource:  "session",
		Details:   `{"method":"totp"}`,
		IPAddress: "127.0.0.1",
	}
	if err := st.Audit().LogAudit(ctx, rec); err != nil {
		t.Fatalf("LogAudit error: %v", err)
	}

	records, count, err := st.Audit().ListAuditRecords(ctx, 0, 10)
	if err != nil || count != 1 || len(records) != 1 {
		t.Fatalf("ListAuditRecords failed: count=%d, err=%v", count, err)
	}

	// Settings
	if err := st.Settings().SetSetting(ctx, "theme_default", "patina"); err != nil {
		t.Fatalf("SetSetting error: %v", err)
	}
	val, err := st.Settings().GetSetting(ctx, "theme_default")
	if err != nil || val != "patina" {
		t.Fatalf("GetSetting failed: val=%s, err=%v", val, err)
	}
}

func TestSpendTOTPCounterRefusesReplay(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()
	u := &store.User{ID: "usr_t", Username: "t", Role: "user", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().SpendTOTPCounter(ctx, u.ID, 100); err != nil {
		t.Fatalf("first spend: %v", err)
	}
	if err := st.Users().SpendTOTPCounter(ctx, u.ID, 100); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("replay: got %v, want ErrAlreadyExists", err)
	}
	if err := st.Users().SpendTOTPCounter(ctx, u.ID, 99); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("older counter: got %v, want ErrAlreadyExists", err)
	}
	if err := st.Users().SpendTOTPCounter(ctx, u.ID, 101); err != nil {
		t.Fatalf("next counter: %v", err)
	}
	got, _ := st.Users().GetUserByID(ctx, u.ID)
	if got.TOTPLastCounter != 101 {
		t.Fatalf("stored counter %d, want 101", got.TOTPLastCounter)
	}
}

// seedUserGrants gives the user a session, an MFA challenge and a pending pairing.
func seedUserGrants(t *testing.T, st store.Store, userID, hash string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "sess-" + userID, UserID: userID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, hash); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateMFAChallenge(ctx, &store.MFAChallenge{TokenHash: "mfa-" + userID, UserID: userID, ExpiresAt: now.Add(time.Minute)}, hash); err != nil {
		t.Fatal(err)
	}
	if err := st.Devices().CreatePairing(ctx, &store.DevicePairing{Secret: "pair-" + userID, UserID: userID, Status: "pending", CreatedAt: now, ExpiresAt: now.Add(time.Minute)}, hash); err != nil {
		t.Fatal(err)
	}
	seedE2EEPairing(t, st, userID, false)
}

// seedE2EEPairing opens a QR encryption pairing for userID from a verified device, joined and
// with keys sealed to it when sealed.
func seedE2EEPairing(t *testing.T, st store.Store, userID string, sealed bool) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	signedInitiator(t, st, userID, store.DefaultTenantID, "DEVQR_"+userID)
	p := &store.E2EEPairing{ID: "qr-" + userID, TenantID: store.DefaultTenantID, UserID: userID, InitiatorDevice: "DEVQR_" + userID, MasterVersion: 1, ExpiresAt: now.Add(time.Minute)}
	if err := st.E2EE().CreatePairing(ctx, p); err != nil {
		t.Fatal(err)
	}
	if !sealed {
		return
	}
	if err := st.E2EE().JoinPairing(ctx, store.DefaultTenantID, userID, p.ID, "DEVNEW_"+userID, "eph", now); err != nil {
		t.Fatal(err)
	}
	if err := st.E2EE().SealPairing(ctx, store.DefaultTenantID, userID, p.ID, p.InitiatorDevice, "sealed-keys", now); err != nil {
		t.Fatal(err)
	}
}

func assertNoGrants(t *testing.T, st store.Store, userID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := st.Sessions().GetSession(ctx, "sess-"+userID); err == nil {
		t.Error("session survived")
	}
	if _, _, err := st.Sessions().ConsumeMFAChallenge(ctx, "mfa-"+userID); err == nil {
		t.Error("MFA challenge survived")
	}
	if _, err := st.Devices().GetPairingBySecret(ctx, "pair-"+userID); err == nil {
		t.Error("device pairing survived")
	}
	if _, err := st.E2EE().GetPairing(ctx, store.DefaultTenantID, userID, "qr-"+userID, time.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("QR encryption pairing survived: %v", err)
	}
}

// Revoking a user's sessions must also revoke what would mint the next one: a pending MFA
// challenge or device pairing outlived a SCIM deactivation or role change.
func TestDeleteUserSessionsRevokesEveryGrant(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	if err := st.Users().CreateUser(context.Background(), &store.User{ID: "usr_g", Username: "g", PasswordHash: "h", Role: "admin", Status: "active", SSOProvider: "scim"}); err != nil {
		t.Fatal(err)
	}
	seedUserGrants(t, st, "usr_g", "h")
	if err := st.Sessions().DeleteUserSessions(context.Background(), "usr_g"); err != nil {
		t.Fatal(err)
	}
	assertNoGrants(t, st, "usr_g")
	// A QR pairing whose keys were already sealed goes too.
	seedE2EEPairing(t, st, "usr_g", true)
	if err := st.Sessions().DeleteUserSessions(context.Background(), "usr_g"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.E2EE().GetPairing(context.Background(), store.DefaultTenantID, "usr_g", "qr-usr_g", time.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("sealed QR pairing survived: %v", err)
	}
}

// Enrolment only moves forward from the expected state; enabling revokes every earlier grant.
func TestTOTPEnrolmentStates(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()
	for _, u := range []*store.User{
		{ID: "usr_l", Username: "l", PasswordHash: "h", Role: "admin", Status: "active", SSOProvider: "local"},
		{ID: "usr_k", Username: "k", PasswordHash: "h", Role: "admin", Status: "active", SSOProvider: "kyidentity", SSOSubject: "s"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Users().SetPendingTOTP(ctx, "usr_k", "enc"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("pending TOTP on a suite account: %v", err)
	}
	if err := st.Users().DisableTOTP(ctx, "usr_l"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("disable while off: %v", err)
	}
	if err := st.Users().SetPendingTOTP(ctx, "usr_l", "enc-1"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	session := func(hash string) *store.Session {
		return &store.Session{TokenHash: hash, UserID: "usr_l", CreatedAt: now, ExpiresAt: now.Add(time.Hour), SignIn: "s1"}
	}
	if err := st.Users().EnableTOTP(ctx, "usr_l", "enc-1", `["x"]`, "own", session("next")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("enable from a session that is gone: %v", err)
	}
	if err := st.Sessions().CreateSession(ctx, session("own"), "h"); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().EnableTOTP(ctx, "usr_l", "enc-other", `["x"]`, "own", session("next")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("enable with a replaced secret: %v", err)
	}
	// When the new session cannot be stored, nothing changes: the browser keeps the one it has.
	taken := &store.Session{TokenHash: "taken", UserID: "usr_k", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if err := st.Sessions().CreateSession(ctx, taken, "h"); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().EnableTOTP(ctx, "usr_l", "enc-1", `["x"]`, "own", session("taken")); err == nil {
		t.Fatal("two sessions under one hash")
	}
	if _, err := st.Sessions().GetSession(ctx, "own"); err != nil {
		t.Fatalf("the session of a failed enrolment: %v", err)
	}
	if u, _ := st.Users().GetUserByID(ctx, "usr_l"); u.TOTPEnabled {
		t.Fatal("enabled although it failed")
	}
	seedUserGrants(t, st, "usr_l", "h")
	if err := st.Users().EnableTOTP(ctx, "usr_l", "enc-1", `["x"]`, "own", session("next")); err != nil {
		t.Fatal(err)
	}
	if next, err := st.Sessions().GetSession(ctx, "next"); err != nil || next.SignIn != "s1" {
		t.Fatalf("the new session = %+v %v", next, err)
	}
	reason := func(want string) {
		t.Helper()
		if got, err := st.Sessions().SessionEndReason(ctx, "own"); err != nil || got != want {
			t.Fatalf("the replaced session: %q %v, want %q", got, err, want)
		}
	}
	reason(store.SessionRenewed)
	st.(*store.SQLStore).SetClock(func() time.Time { return now.Add(2 * time.Minute) })
	reason(store.SessionRanOut)
	st.(*store.SQLStore).SetClock(nil)
	if err := st.Sessions().DeleteSession(ctx, "next"); err != nil {
		t.Fatal(err)
	}
	assertNoGrants(t, st, "usr_l")
	if err := st.Users().SetPendingTOTP(ctx, "usr_l", "enc-2"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a new secret replaced an enabled one: %v", err)
	}
	if u, _ := st.Users().GetUserByID(ctx, "usr_l"); !u.TOTPEnabled || u.TOTPSecretEnc != "enc-1" || u.RecoveryCodesHash != `["x"]` {
		t.Fatalf("enabled: %+v", u)
	}
	if err := st.Users().DisableTOTP(ctx, "usr_l"); err != nil {
		t.Fatal(err)
	}
	if u, _ := st.Users().GetUserByID(ctx, "usr_l"); u.TOTPEnabled || u.TOTPSecretEnc != "" || u.RecoveryCodesHash != "[]" {
		t.Fatalf("disabled: %+v", u)
	}
}

// A taken username is a typed error on both engines, from every path that writes one, and the
// directory write leaves its event unspent.
func TestUsernameTakenIsTyped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_admin", Username: "admin", Role: "admin", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	err := st.Users().CreateUser(ctx, &store.User{ID: "usr_2", Username: "admin", SSOProvider: "local"})
	if !errors.Is(err, store.ErrUsernameTaken) || !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("CreateUser: %v", err)
	}
	dir := &store.User{ID: "usr_dir", Username: "admin", SSOProvider: "kyidentity", SSOSubject: "kid"}
	ev := store.DirectoryEvent{ID: uuid.NewString(), Revision: 1}
	if _, err := st.Users().CreateDirectoryUser(ctx, dir, ev); !errors.Is(err, store.ErrUsernameTaken) {
		t.Fatalf("CreateDirectoryUser: %v", err)
	}
	dir.Username = "kid"
	if applied, err := st.Users().CreateDirectoryUser(ctx, dir, ev); err != nil || !applied {
		t.Fatalf("the refused event was spent: %v %v", applied, err)
	}
	dir.Username = "admin"
	if _, _, err := st.Users().ApplyDirectoryProfile(ctx, dir, store.DirectoryEvent{ID: uuid.NewString(), Revision: 2}); !errors.Is(err, store.ErrUsernameTaken) {
		t.Fatalf("ApplyDirectoryProfile: %v", err)
	}
	dir.Username = "kid" // its own name is not taken
	if applied, _, err := st.Users().ApplyDirectoryProfile(ctx, dir, store.DirectoryEvent{ID: uuid.NewString(), Revision: 3}); err != nil || !applied {
		t.Fatalf("same-name update: %v %v", applied, err)
	}
}

func TestDeleteSettingIsIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)

	if err := st.Settings().DeleteSetting(ctx, "never"); err != nil {
		t.Fatal(err)
	}
	_ = st.Settings().SetSetting(ctx, "k", "v")
	_ = st.Settings().DeleteSetting(ctx, "k")
	if _, err := st.Settings().GetSetting(ctx, "k"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestDirectoryStatuses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	mk := func(sub, status string, rev int64) *store.User {
		u := &store.User{ID: "usr_" + sub, Username: sub, Role: "user", Status: status, SSOProvider: "kyidentity", SSOSubject: sub}
		if _, err := st.Users().CreateDirectoryUser(ctx, u, store.DirectoryEvent{ID: "c-" + sub, Revision: rev}); err != nil {
			t.Fatal(err)
		}
		return u
	}
	mk("on", "active", 1)
	mk("off", "inactive", 1)
	gone := mk("gone", "active", 1)
	if _, err := st.Users().DeleteDirectoryUser(ctx, gone, "https://id.example", store.DirectoryEvent{ID: "d-gone", Revision: 2}); err != nil {
		t.Fatal(err)
	}
	// A suite sign-in with no webhook yet: a user row and no order row.
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_oidc", Username: "oidc", Role: "user", Status: "active", SSOProvider: "kyidentity", SSOSubject: "oidc"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().CreateUser(ctx, &store.User{ID: "usr_local", Username: "local", Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Users().DirectoryStatuses(ctx, "kyidentity")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"on": "active", "off": "inactive", "gone": "deleted", "oidc": "active"}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Nothing makes a subject unique, so two rows for one subject must fail closed whichever
// order the database returns them in.
func TestDirectoryStatusesDuplicateSubjectFailsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, order := range [][2]string{{"active", "inactive"}, {"inactive", "active"}} {
		st := newTestStore(t)
		for i, status := range order {
			id := "usr_dup" + strconv.Itoa(i)
			if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Role: "user", Status: status, SSOProvider: "kyidentity", SSOSubject: "dup"}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.Users().DirectoryStatuses(ctx, "kyidentity")
		if err != nil {
			t.Fatal(err)
		}
		if got["dup"] != "inactive" {
			t.Errorf("rows %v: dup = %q, want inactive", order, got["dup"])
		}
	}
}

// Kinds filter by literal action prefix: "admin.backupXrun" would match LIKE 'admin.backup_%'
// because '_' is a wildcard there. Order is insertion order even when the clock runs back.
func TestAuditListingFiltersByKindNewestFirst(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for i, action := range []string{"auth.login", "admin.backup_run", "matrix.lock", "admin.backupXrun", "admin.backup_media", "scim.user.create"} {
		if err := st.Audit().LogAudit(ctx, &store.AuditRecord{Action: action, CreatedAt: now.Add(-time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	list := func(offset, limit int, prefixes ...string) ([]string, int) {
		t.Helper()
		recs, n, err := st.Audit().ListAuditRecords(ctx, offset, limit, prefixes...)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range recs {
			out = append(out, r.Action)
		}
		return out, n
	}
	if got, n := list(0, 10); n != 6 || !reflect.DeepEqual(got, []string{"scim.user.create", "admin.backup_media", "admin.backupXrun", "matrix.lock", "admin.backup_run", "auth.login"}) {
		t.Errorf("all: %v (%d)", got, n)
	}
	if got, n := list(0, 10, "backup.", "admin.backup_"); n != 2 || !reflect.DeepEqual(got, []string{"admin.backup_media", "admin.backup_run"}) {
		t.Errorf("backup kind: %v (%d)", got, n)
	}
	if got, n := list(1, 2); n != 6 || !reflect.DeepEqual(got, []string{"admin.backup_media", "admin.backupXrun"}) {
		t.Errorf("page: %v (%d)", got, n)
	}
	if got, n := list(0, 10, "nothing."); n != 0 || len(got) != 0 {
		t.Errorf("no match: %v (%d)", got, n)
	}
}
