package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/rtc"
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
// serving traffic. Returns an error if LiveKit cleanup cannot complete. In single mode it
// first ends the call sessions a restart left open and queues their LiveKit rooms
// (CallManager.EndOrphanedCalls), so no room from before the restart stays live.
func (s *Server) StartupDrainCallEvictions(ctx context.Context) error {
	if s.calls == nil {
		return nil
	}
	if !s.config.Tenancy.IsMultiTenant() {
		// The LiveKit server this instance retires rooms on: kymessages forget-call-server
		// refuses it, whatever its own environment says.
		server := ""
		if s.config.RTC.LiveKitEnabled() {
			server = rtc.ServerID(s.config.RTC.LiveKitURL)
		}
		if err := s.store.Settings().SetSetting(ctx, store.CallServerSettingKey, server); err != nil {
			return err
		}
		if err := s.calls.EndOrphanedCalls(ctx); err != nil {
			return err
		}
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
			// While unavailable rooms are left over, the next pass starts at once.
			for more := true; more && ctx.Err() == nil; {
				more = s.calls.ReconcileTenants(ctx)
			}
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
	BatchValidateActiveSessions(ctx context.Context, sessions map[string]string) (map[string]string, error)
}

// chatBatchSessionCheck validates active non-agent WebSocket sessions in batched SQL queries
// on the primary and, in hosted multi-tenant mode, enforces the exact same tenant-serving rules
// as chatSessionCheck / s.isTenantActive once per distinct tenant_id. Sessions not confirmed
// valid (including org-less/blank-org accounts or any suspended, pending-revocation,
// directory-not-ready, or unserved-cell org) fall back to chatSessionCheck individually so
// expiry tombstones, installer rules, and socket closes run identically.
func (s *Server) chatBatchSessionCheck(ctx context.Context, sessions map[string]string) (map[string]bool, error) {
	v, ok := s.store.(batchSessionValidator)
	if !ok {
		return nil, nil
	}
	candidates, err := v.BatchValidateActiveSessions(ctx, sessions)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return map[string]bool{}, nil
	}
	if !s.config.Tenancy.IsMultiTenant() {
		valid := make(map[string]bool, len(candidates))
		for h := range candidates {
			valid[h] = true
		}
		return valid, nil
	}
	orgSet := make(map[string]struct{})
	for _, rawOrgID := range candidates {
		if orgID := strings.TrimSpace(rawOrgID); orgID != "" {
			orgSet[orgID] = struct{}{}
		}
	}
	activeOrgs, err := s.batchTenantsActive(ctx, orgSet)
	if err != nil {
		return nil, err
	}
	valid := make(map[string]bool, len(candidates))
	for h, rawOrgID := range candidates {
		orgID := strings.TrimSpace(rawOrgID)
		if orgID == "" || !activeOrgs[orgID] {
			continue
		}
		valid[h] = true
	}
	return valid, nil
}

// chatSessionValid repeats AuthenticateRequest's checks for a live socket: the session
// still exists and is unexpired, and its user is active, allowed and not restricted.
// A lookup failure is returned as an error, never as a revocation. orgActive (multi mode,
// else nil) also requires the user's org to be serving; a valid session of an org that is not, or
// of a person who is store.UserPaused, is chat.ErrUnavailable, so the socket closes without a
// sign-out. An expired one is chat.ErrSessionExpired, or chat.ErrSessionEnded.
func chatSessionValid(ctx context.Context, st store.Store, orgActive func(context.Context, string) (bool, error), hosted bool, now time.Time, userID, sessionHash string) (bool, error) {
	orgID, ok, err := chatCredentialValid(ctx, st, hosted, now, userID, sessionHash)
	if !ok || err != nil || orgActive == nil || orgID == "" {
		return ok, err
	}
	if active, err := orgActive(ctx, orgID); err != nil || active {
		return active, err
	}
	return false, chat.ErrUnavailable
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
		if owner.Status == store.UserPaused {
			return "", false, chat.ErrUnavailable
		}
		if owner.Status != "active" {
			return "", false, nil
		}
		allowed, err := st.InstallerUserAllowed(ctx, owner)
		return botUser.OrgID, allowed, err
	}
	sess, err := st.Sessions().GetSession(ctx, sessionHash)
	if errors.Is(err, store.ErrSessionExpired) {
		if reason, err := st.Sessions().SessionEndReason(ctx, sessionHash); err == nil && reason == store.SessionEnded {
			return "", false, chat.ErrSessionEnded
		}
		return "", false, chat.ErrSessionExpired
	}
	if errors.Is(err, store.ErrNotFound) {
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
	if user.Status == store.UserPaused {
		return "", false, chat.ErrUnavailable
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
		s.writeUnavailable(w, err)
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

	var opts []chat.ConnOption
	if hasBearerAuth(r) { // a paired phone's session is of the web kind
		opts = append(opts, chat.NativeApp)
	}
	if callRoom != "" {
		s.chatHub.ServeRoomCallConn(r.Context(), conn, tenantID, user.ID, sess.TokenHash, callRoom, opts...)
	} else {
		s.chatHub.ServeConn(r.Context(), conn, tenantID, user.ID, sess.TokenHash, roomIDs, opts...)
	}
}
