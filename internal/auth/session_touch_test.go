package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

type failingTouchStore struct {
	store.Store
	sessions store.SessionStore
}

func (f *failingTouchStore) Sessions() store.SessionStore { return f.sessions }

type failingTouchSessions struct {
	store.SessionStore
	err error
}

func (f *failingTouchSessions) TouchSession(ctx context.Context, tokenHash string, expiresAt, activeAt time.Time) error {
	return f.err
}

func TestAuthenticateRequestPropagatesTouchSessionError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	t0 := time.Now().UTC().Truncate(time.Second)
	now := t0

	u := &store.User{
		ID: "usr_touch_err", Username: "toucherr", Role: "user", Status: "active", SSOProvider: "local",
	}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}

	raw := crypto.RandomHex(32)
	hash := crypto.SHA256Hex([]byte(raw))
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash:     hash,
		UserID:        u.ID,
		CreatedAt:     t0,
		ExpiresAt:     t0.Add(8 * time.Hour),
		HardExpiresAt: t0.Add(24 * time.Hour),
		IdleTTL:       8 * time.Hour,
		SessionKind:   store.SessionKindWeb,
	}, ""); err != nil {
		t.Fatal(err)
	}

	touchErr := errors.New("simulated touch write failure")
	wrapped := &failingTouchStore{
		Store:    st,
		sessions: &failingTouchSessions{SessionStore: st.Sessions(), err: touchErr},
	}
	cfg := config.SecurityConfig{SessionSecret: "0123456789abcdef0123456789abcdef", CookieSecure: true}
	sm := NewSessionManager(wrapped, cfg)
	sm.EnableHostedCeilings()
	sm.SetClock(func() time.Time { return now })

	now = t0.Add(time.Minute)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
	req.AddCookie(&http.Cookie{Name: CookieName(SessionCookieName, cfg), Value: raw})
	gotUser, gotSess, err := sm.AuthenticateRequest(req)
	if !errors.Is(err, touchErr) {
		t.Fatalf("AuthenticateRequest err = %v, want %v", err, touchErr)
	}
	if gotUser != nil || gotSess != nil {
		t.Fatalf("AuthenticateRequest returned user=%v sess=%v on TouchSession failure, want nil", gotUser, gotSess)
	}
}

func TestHostedIssueDerivedSessionRefusesZeroParentHardExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	u := &store.User{
		ID: "usr_derived_zero", Username: "derivedzero", Role: "user", Status: "active", SSOProvider: "local",
	}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	cfg := config.SecurityConfig{SessionSecret: "0123456789abcdef0123456789abcdef", CookieSecure: true}
	sm := NewSessionManager(st, cfg)
	sm.EnableHostedCeilings()

	req := httptest.NewRequest(http.MethodPost, "/api/devices/pair/verify", nil)
	rec := httptest.NewRecorder()
	sess, tok, err := sm.IssueDerivedSession(ctx, rec, req, u, time.Now().UTC(), time.Time{})
	if !errors.Is(err, store.ErrSessionExpired) {
		t.Fatalf("IssueDerivedSession(zero parentHard) err = %v, want ErrSessionExpired", err)
	}
	if sess != nil || tok != "" {
		t.Fatalf("IssueDerivedSession(zero parentHard) returned sess=%v tok=%q, want nil/empty", sess, tok)
	}
}
