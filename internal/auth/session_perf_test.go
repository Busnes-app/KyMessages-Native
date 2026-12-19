package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/crypto"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

type countingStore struct {
	store.Store
	sessions *countingSessions
	users    *countingUsers
}

func (c *countingStore) Sessions() store.SessionStore { return c.sessions }
func (c *countingStore) Users() store.UserStore       { return c.users }

type countingSessions struct {
	store.SessionStore
	getSessionCalls     atomic.Int64
	getSessionUserCalls atomic.Int64
	touchCalls          atomic.Int64
}

func (c *countingSessions) GetSession(ctx context.Context, tokenHash string) (*store.Session, error) {
	c.getSessionCalls.Add(1)
	return c.SessionStore.GetSession(ctx, tokenHash)
}

func (c *countingSessions) GetSessionWithUser(ctx context.Context, tokenHash string) (*store.Session, *store.User, error) {
	c.getSessionUserCalls.Add(1)
	if joined, ok := c.SessionStore.(sessionWithUserGetter); ok {
		return joined.GetSessionWithUser(ctx, tokenHash)
	}
	sess, err := c.SessionStore.GetSession(ctx, tokenHash)
	if err != nil {
		return nil, nil, err
	}
	return sess, nil, store.ErrNotFound
}

func (c *countingSessions) TouchSession(ctx context.Context, tokenHash string, expiresAt, activeAt time.Time) error {
	c.touchCalls.Add(1)
	return c.SessionStore.TouchSession(ctx, tokenHash, expiresAt, activeAt)
}

type countingUsers struct {
	store.UserStore
	getByIDCalls atomic.Int64
}

func (c *countingUsers) GetUserByID(ctx context.Context, id string) (*store.User, error) {
	c.getByIDCalls.Add(1)
	return c.UserStore.GetUserByID(ctx, id)
}

func TestTouchSessionThrottledAndSSOUsesSingleJoinedRead(t *testing.T) {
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
		ID: "usr_sso_perf", Username: "ssoperf", Role: "user", Status: "active",
		SSOProvider: "kyidentity", SSOSubject: "sub-perf-1",
	}
	if err := st.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}

	raw := crypto.RandomHex(32)
	hash := crypto.SHA256Hex([]byte(raw))
	lastActive := t0
	if err := st.Sessions().CreateSession(ctx, &store.Session{
		TokenHash:     hash,
		UserID:        u.ID,
		CreatedAt:     t0,
		ExpiresAt:     t0.Add(8 * time.Hour),
		HardExpiresAt: t0.Add(24 * time.Hour),
		IdleTTL:       8 * time.Hour,
		LastActiveAt:  &lastActive,
		SessionKind:   store.SessionKindWeb,
	}, ""); err != nil {
		t.Fatal(err)
	}

	cs := &countingSessions{SessionStore: st.Sessions()}
	cu := &countingUsers{UserStore: st.Users()}
	wrapped := &countingStore{Store: st, sessions: cs, users: cu}

	cfg := config.SecurityConfig{SessionSecret: "0123456789abcdef0123456789abcdef", CookieSecure: true}
	sm := NewSessionManager(wrapped, cfg)
	sm.EnableHostedCeilings()
	sm.SetClock(func() time.Time { return now })

	authReq := func() {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/rooms", nil)
		req.AddCookie(&http.Cookie{Name: CookieName(SessionCookieName, cfg), Value: raw})
		gotUser, gotSess, err := sm.AuthenticateRequest(req)
		if err != nil || gotUser == nil || gotSess == nil {
			t.Fatalf("AuthenticateRequest at %v = (%v, %v, %v)", now.Sub(t0), gotUser, gotSess, err)
		}
	}

	// 10 requests spread across 4m59s: zero TouchSession writes, zero separate GetUserByID,
	// zero duplicate GetSession for SSO accounts, exactly 1 GetSessionWithUser per request.
	for i := 1; i <= 10; i++ {
		now = t0.Add(time.Duration(i) * 29 * time.Second)
		authReq()
	}
	if got := cs.touchCalls.Load(); got != 0 {
		t.Fatalf("TouchSession calls within 5m = %d, want 0", got)
	}
	if got := cs.getSessionCalls.Load(); got != 0 {
		t.Fatalf("separate GetSession calls for SSO = %d, want 0", got)
	}
	if got := cu.getByIDCalls.Load(); got != 0 {
		t.Fatalf("separate GetUserByID calls = %d, want 0", got)
	}
	if got := cs.getSessionUserCalls.Load(); got != 10 {
		t.Fatalf("GetSessionWithUser calls = %d, want 10", got)
	}

	// At +5m exact: TouchSession fires once and slides expires_at.
	now = t0.Add(5 * time.Minute)
	authReq()
	if got := cs.touchCalls.Load(); got != 1 {
		t.Fatalf("TouchSession calls at +5m = %d, want 1", got)
	}
	// Another request 10s later must stay throttled.
	now = t0.Add(5*time.Minute + 10*time.Second)
	authReq()
	if got := cs.touchCalls.Load(); got != 1 {
		t.Fatalf("TouchSession calls at +5m10s = %d, want 1", got)
	}
}
