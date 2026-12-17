package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
)

// ChatHub exposes the real-time WebSocket hub for metrics, revocation, and tests.
func (s *Server) ChatHub() *chat.Hub {
	return s.chatHub
}

// RunChatBus runs the backing EventBus (PostgreSQL LISTEN/NOTIFY or in-memory) until ctx is canceled.
func (s *Server) RunChatBus(ctx context.Context) error {
	if s.chatHub == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	done, rings := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); s.reconcileCallsLoop(ctx) }()
	go func() { defer close(rings); s.ringLoop(ctx) }()
	defer func() { <-done; <-rings }()
	return s.chatHub.Run(ctx)
}

// StartupDrainCallEvictions synchronously drains every queued SFU call eviction
// (such as pre-upgrade guest rooms queued by migration 79) before the server begins
// serving traffic. Returns an error if LiveKit cleanup cannot complete.
func (s *Server) StartupDrainCallEvictions(ctx context.Context) error {
	if s.calls == nil {
		return nil
	}
	return s.calls.DrainAllCleanup(ctx)
}

// callReconcileInterval bounds how long a call seat outlives its org after a missed
// tenant.revoked notification.
const callReconcileInterval = 30 * time.Second

func (s *Server) reconcileCallsLoop(ctx context.Context) {
	if s.calls == nil || (!s.config.Tenancy.IsMultiTenant() && !s.calls.SFUAvailable()) {
		return
	}
	t := time.NewTicker(callReconcileInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			s.calls.ReconcileTenants(rctx)
			cancel()
		}
	}
}

// CloseChat gracefully disconnects all live WebSocket clients during shutdown.
func (s *Server) CloseChat() {
	if s.chatHub != nil {
		s.chatHub.Close()
	}
}

// chatSessionCheck is the live socket's check: in multi mode it also closes the socket of an
// org that stopped serving, within one ping.
func (s *Server) chatSessionCheck(ctx context.Context, userID, sessionHash string) (bool, error) {
	var orgActive func(context.Context, string) (bool, error)
	hosted := s.config.Tenancy.IsMultiTenant()
	if hosted {
		orgActive = s.isTenantActive
	}
	return chatSessionValid(ctx, s.store, orgActive, hosted, s.now(), userID, sessionHash)
}

type batchSessionValidator interface {
	BatchValidateActiveSessions(ctx context.Context, hosted bool, sessions map[string]string) (map[string]bool, error)
}

// chatBatchSessionCheck validates active non-agent WebSocket sessions in batched SQL queries
// on the primary; sessions not confirmed valid fall back to chatSessionCheck individually.
func (s *Server) chatBatchSessionCheck(ctx context.Context, sessions map[string]string) (map[string]bool, error) {
	v, ok := s.store.(batchSessionValidator)
	if !ok {
		return nil, nil
	}
	return v.BatchValidateActiveSessions(ctx, s.config.Tenancy.IsMultiTenant(), sessions)
}

// chatSessionValid repeats AuthenticateRequest's checks for a live socket: the session
// still exists and is unexpired, and its user is active, allowed and not restricted.
// A lookup failure is returned as an error, never as a revocation. orgActive (multi mode,
// else nil) also requires the user's org to be serving.
func chatSessionValid(ctx context.Context, st store.Store, orgActive func(context.Context, string) (bool, error), hosted bool, now time.Time, userID, sessionHash string) (bool, error) {
	orgID, ok, err := chatCredentialValid(ctx, st, hosted, now, userID, sessionHash)
	if !ok || err != nil || orgActive == nil || orgID == "" {
		return ok, err
	}
	return orgActive(ctx, orgID)
}

func chatCredentialValid(ctx context.Context, st store.Store, hosted bool, now time.Time, userID, sessionHash string) (string, bool, error) {
	if rest, ok := strings.CutPrefix(sessionHash, auth.AgentSessionPrefix); ok {
		agentID, tokenHash, splitOK := strings.Cut(rest, ":")
		if !splitOK || agentID == "" || tokenHash == "" {
			return "", false, nil
		}
		agent, err := st.Agents().GetAgentByTokenHash(ctx, tokenHash)
		if errors.Is(err, store.ErrNotFound) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if agent.ID != agentID || agent.UserID != userID || agent.TokenState != store.AgentTokenActive {
			return "", false, nil
		}
		if hosted && !now.Before(auth.EffectiveAgentExpiry(agent)) {
			return "", false, nil
		}
		botUser, err := st.Users().GetUserByID(ctx, userID)
		if errors.Is(err, store.ErrNotFound) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if botUser.Status != "active" || botUser.Role != "bot" {
			return "", false, nil
		}
		owner, err := st.Users().GetUserByID(ctx, agent.OwnerUserID)
		if errors.Is(err, store.ErrNotFound) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if owner.Status != "active" {
			return "", false, nil
		}
		allowed, err := st.InstallerUserAllowed(ctx, owner)
		return botUser.OrgID, allowed, err
	}
	sess, err := st.Sessions().GetSession(ctx, sessionHash)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrSessionExpired) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if sess.UserID != userID {
		return "", false, nil
	}
	user, err := st.Users().GetUserByID(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if user.Status != "active" || user.MustChangePassword {
		return "", false, nil
	}
	allowed, err := st.InstallerUserAllowed(ctx, user)
	return user.OrgID, allowed, err
}

func hasBearerAuth(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (s *Server) handleChatWS(w http.ResponseWriter, r *http.Request) {
	// Strict Cross-Site WebSocket Hijacking (CSWSH) protection:
	// 1. Any supplied Origin must match the configured AppURL origin.
	// 2. Cookie-authenticated upgrades must present a valid same-origin Origin header
	//    (browsers always send Origin on RFC 6455 upgrades; non-browser clients use Bearer tokens).
	origin := r.Header.Get("Origin")
	if origin != "" {
		if !s.isSameOrigin(origin) {
			s.writeError(w, http.StatusForbidden, "Origin not allowed")
			return
		}
	} else if s.sessions.HasSessionCookie(r) && !hasBearerAuth(r) {
		s.writeError(w, http.StatusForbidden, "Origin header required for cookie WebSocket upgrade")
		return
	}

	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil {
		s.writeAuthError(w, err)
		return
	}
	r = s.withAuthContext(r, user, sess)

	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomIDs, err := s.store.Chat().ListUserRoomIDs(r.Context(), tenantID, user.ID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load room memberships")
		return
	}

	callRoom := r.PathValue("id")
	if callRoom != "" {
		if _, ok := s.requireRoomMember(w, r, tenantID, callRoom, user.ID); !ok {
			return
		}
		if user.Role != "user" {
			s.writeError(w, http.StatusForbidden, "Member account required")
			return
		}
		if !s.requireCallOwner(w, r, tenantID, callRoom) {
			return
		}
	}
	// Origin was validated strictly above via sameOrigin(origin, AppURL).
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}

	if callRoom != "" {
		s.chatHub.ServeRoomCallConn(r.Context(), conn, tenantID, user.ID, sess.TokenHash, callRoom)
	} else {
		s.chatHub.ServeConn(r.Context(), conn, tenantID, user.ID, sess.TokenHash, roomIDs)
	}
}
