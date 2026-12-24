package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	agentskill "github.com/Busnes-app/ky_server_base/agent-skill"
	"github.com/Busnes-app/ky_server_base/internal/auth"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/sso"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

// agentIdle is how long a bot token may go unused before ExpireIdleAgents revokes it.
const agentIdle = 90 * 24 * time.Hour

const agentTimeout = 10 * time.Second

// agentName enforces the agent- prefix so bots are always unmistakably identifiable.
var agentName = regexp.MustCompile(`^agent-[a-z0-9-]{1,32}$`).MatchString

type agentOwnerView struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Status      string `json:"status"` // owner's user status, or "unknown"
}

type agentView struct {
	ID          string         `json:"id"`
	UserID      string         `json:"user_id"`
	Username    string         `json:"username"`
	DisplayName string         `json:"display_name"`
	Owner       agentOwnerView `json:"owner"`
	TokenState  string         `json:"token_state"` // active, revoked, expired
	LastUsedAt  *time.Time     `json:"last_used_at"`
	ExpiresAt   *time.Time     `json:"expires_at"`
	CreatedAt   time.Time      `json:"created_at"`
}

func mintAgentToken() (raw, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	raw = auth.AgentTokenPrefix + hex.EncodeToString(b)
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

func (s *Server) loadUsersByID(ctx context.Context, orgID string) (map[string]*store.User, error) {
	filter := store.UserFilter{}
	if s.config.Tenancy.IsMultiTenant() {
		filter.OrgID = orgID
	}
	users, _, err := s.store.Users().ListUsers(ctx, 0, 10000, filter)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*store.User, len(users))
	for _, u := range users {
		byID[u.ID] = u
	}
	return byID, nil
}

func ownerViewFor(users map[string]*store.User, ownerID string) agentOwnerView {
	v := agentOwnerView{ID: ownerID, Status: "unknown"}
	if u := users[ownerID]; u != nil {
		v.ID = u.ID
		v.Username = u.Username
		v.DisplayName = displayNameFor(u)
		v.Status = u.Status
	}
	return v
}

func toAgentView(a *store.Agent, users map[string]*store.User, hosted bool, now time.Time) agentView {
	dn := a.DisplayName
	if dn == "" {
		dn = a.Username
	}
	state := a.TokenState
	var expiresAt *time.Time
	if hosted {
		if state == store.AgentTokenActive {
			exp := auth.EffectiveAgentExpiry(a)
			expiresAt = &exp
			if !now.Before(exp) {
				state = store.AgentTokenExpired
			}
		} else if a.ExpiresAt != nil {
			exp := a.ExpiresAt.UTC()
			expiresAt = &exp
		}
	}
	return agentView{
		ID:          a.ID,
		UserID:      a.UserID,
		Username:    a.Username,
		DisplayName: dn,
		Owner:       ownerViewFor(users, a.OwnerUserID),
		TokenState:  state,
		LastUsedAt:  a.LastUsedAt,
		ExpiresAt:   expiresAt,
		CreatedAt:   a.CreatedAt,
	}
}

// handleAgents lists native bot/agent accounts and active non-bot users eligible to own one.
func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout)
	defer cancel()
	users, err := s.loadUsersByID(ctx, tenantID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not load users")
		return
	}
	agents, err := s.store.Agents().ListAgents(ctx)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not read agents")
		return
	}
	hosted := s.config.Tenancy.IsMultiTenant()
	now := s.now()
	out := make([]agentView, 0, len(agents))
	for _, a := range agents {
		if hosted {
			if _, inOrg := users[a.OwnerUserID]; !inOrg {
				continue
			}
		}
		out = append(out, toAgentView(a, users, hosted, now))
	}
	owners := make([]agentOwnerView, 0)
	for _, u := range users {
		if u.Status == "active" && u.Role != "bot" {
			owners = append(owners, agentOwnerView{
				ID:          u.ID,
				Username:    u.Username,
				DisplayName: displayNameFor(u),
				Status:      u.Status,
			})
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	reply := map[string]any{
		"agents":    out,
		"owners":    owners,
		"idle_days": int(agentIdle / (24 * time.Hour)),
	}
	if hosted {
		reply["max_days"] = int(config.HostedAgentTokenMaxTTL / (24 * time.Hour))
	}
	s.writeJSON(w, http.StatusOK, reply)
}

type agentTokenReply struct {
	Agent   agentView         `json:"agent"`
	Token   string            `json:"token"`
	Configs map[string]string `json:"configs"`
}

// tokenReply is the only reply that carries a plaintext token; it is never stored or logged.
func (s *Server) tokenReply(w http.ResponseWriter, v agentView, token string) {
	configs := map[string]string{}
	serverURL := strings.TrimRight(s.config.Server.AppURL, "/")
	for _, rt := range agentskill.Runtimes {
		c, err := agentskill.Config(rt, agentskill.Values{
			ServerURL:   serverURL,
			AccessToken: token,
			Owner:       v.Owner.Username,
		})
		if err == nil {
			configs[rt] = c
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, agentTokenReply{Agent: v, Token: token, Configs: configs})
}

// agentAction runs an agent change detached so a dropped connection cannot leave a token
// minted in the store without an audit row.
func (s *Server) agentAction(r *http.Request, action string) (ctx context.Context, cancel func(), record func(resource, outcome string)) {
	actor := s.actorID(r)
	ctx, cancel = context.WithTimeout(context.WithoutCancel(r.Context()), agentTimeout)
	record = func(resource, outcome string) {
		actx, acancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
		defer acancel()
		failure := strings.HasPrefix(outcome, "refused:") || strings.HasPrefix(outcome, "error:")
		s.auditRecord(actx, actor, r, action, resource, auditFields(outcome), failure)
	}
	return ctx, cancel, record
}

// agentOwnerSignedOut refuses a token for the caller's own bot when their sign-out everywhere already
// covers the sign-in they use, or its session is gone.
const agentOwnerSignedOut = "This sign-in has ended. Sign in again, then retry."

func (s *Server) handleAgentCreate(w http.ResponseWriter, r *http.Request) {
	actorUser, sess, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, actorUser)
	if !ok {
		return
	}
	var req struct {
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		Owner       string `json:"owner"` // KyMessages user ID
	}
	if !decodeStrict(w, r, &req) {
		s.writeError(w, http.StatusBadRequest, `Body must be {"name", "owner", "display_name"?}`)
		return
	}
	ctx, cancel, record := s.agentAction(r, "agent.create")
	defer cancel()
	refuse := func(status int, msg string) {
		record("", "refused: "+msg)
		s.writeError(w, status, msg)
	}
	if !agentName(req.Name) {
		refuse(http.StatusBadRequest, "Name must be agent- followed by 1-32 of a-z, 0-9, -")
		return
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = req.Name
	}
	if len(displayName) > 80 {
		refuse(http.StatusBadRequest, "Display name must be at most 80 characters")
		return
	}
	owner, err := s.store.Users().GetUserByID(ctx, req.Owner)
	if err != nil || owner.Status != "active" || owner.Role == "bot" || (s.config.Tenancy.IsMultiTenant() && owner.OrgID != tenantID) {
		refuse(http.StatusBadRequest, "The owner must be an active member")
		return
	}

	rawToken, tokenHash, err := mintAgentToken()
	if err != nil {
		record("", "error: "+err.Error())
		s.writeError(w, http.StatusInternalServerError, "Could not generate agent token")
		return
	}

	botUser := &store.User{
		ID:          "bot_" + uuid.Must(uuid.NewV7()).String(),
		Username:    req.Name,
		DisplayName: displayName,
		Role:        "bot",
		Status:      "active",
		SSOProvider: "bot",
		OrgID:       owner.OrgID,
	}
	if err := s.store.Users().CreateUser(ctx, botUser); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			refuse(http.StatusConflict, "That username is already taken")
			return
		}
		record(botUser.ID, "error: "+err.Error())
		s.writeError(w, http.StatusInternalServerError, "Could not create bot user")
		return
	}

	now := s.now()
	hosted := s.config.Tenancy.IsMultiTenant()
	var expiresAt *time.Time
	if hosted {
		exp := now.Add(config.HostedAgentTokenMaxTTL)
		expiresAt = &exp
	}
	a := &store.Agent{
		ID:          uuid.NewString(),
		UserID:      botUser.ID,
		Username:    req.Name,
		DisplayName: displayName,
		OwnerUserID: owner.ID,
		TokenHash:   tokenHash,
		TokenState:  store.AgentTokenActive,
		ExpiresAt:   expiresAt,
		CreatedBy:   actorUser.ID,
		CreatedAt:   now,
		SessionHash: sess.TokenHash,
		SignedInAt:  sess.IssuedAt,
	}
	if err := s.store.Agents().CreateAgent(ctx, a); errors.Is(err, store.ErrAgentTokenEnded) {
		// The account was never used: without it the name can be used in the next attempt.
		if err := s.store.Users().DeleteUser(ctx, botUser.ID); err != nil {
			log.Printf("[AGENTS] bot user %s left after a refused agent create: %v", botUser.ID, err)
		}
		refuse(http.StatusConflict, agentOwnerSignedOut)
		return
	} else if err != nil {
		// Roll back the backing bot user so no orphan user remains.
		botUser.Status = "deleted"
		if uerr := s.store.Users().UpdateUser(ctx, botUser); uerr != nil {
			log.Printf("[AGENTS] bot user %s left active after a failed agent create: %v", botUser.ID, uerr)
		}
		record(a.ID, "error: "+err.Error())
		s.writeError(w, http.StatusInternalServerError, "Could not record the agent")
		return
	}
	// Reload created_at assigned by store.
	if stored, err := s.store.Agents().GetAgent(ctx, a.ID); err == nil {
		a = stored
	}
	record(a.ID, "created")
	users := map[string]*store.User{owner.ID: owner}
	s.tokenReply(w, toAgentView(a, users, hosted, now), rawToken)
}

func (s *Server) agentFor(w http.ResponseWriter, r *http.Request, ctx context.Context) (*store.Agent, bool) {
	actorUser, _, ok := s.currentUser(w, r)
	if !ok {
		return nil, false
	}
	tenantID, ok := s.requireUserTenant(w, r, actorUser)
	if !ok {
		return nil, false
	}
	id := r.PathValue("id")
	if _, err := uuid.Parse(id); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid agent ID")
		return nil, false
	}
	a, err := s.store.Agents().GetAgent(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "No such agent")
		return nil, false
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not read the agent")
		return nil, false
	}
	if s.config.Tenancy.IsMultiTenant() {
		owner, err := s.store.Users().GetUserByID(ctx, a.OwnerUserID)
		if err != nil || owner.OrgID != tenantID {
			s.writeError(w, http.StatusNotFound, "No such agent")
			return nil, false
		}
	}
	return a, true
}

func (s *Server) disconnectBot(ctx context.Context, botUserID string) {
	if s.chatHub != nil && botUserID != "" {
		_ = s.chatHub.RevokeUser(ctx, botUserID)
	}
}

func (s *Server) handleAgentRotate(w http.ResponseWriter, r *http.Request) {
	actor, sess, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	ctx, cancel, record := s.agentAction(r, "agent.rotate")
	defer cancel()
	a, ok := s.agentFor(w, r, ctx)
	if !ok {
		return
	}
	owner, err := s.store.Users().GetUserByID(ctx, a.OwnerUserID)
	if err != nil || owner.Status != "active" {
		record(a.ID, "refused: owner inactive")
		s.writeError(w, http.StatusConflict, "The agent's owner is no longer active")
		return
	}
	rawToken, tokenHash, err := mintAgentToken()
	if err != nil {
		record(a.ID, "error: "+err.Error())
		s.writeError(w, http.StatusInternalServerError, "Could not generate agent token")
		return
	}
	hosted := s.config.Tenancy.IsMultiTenant()
	now := s.now()
	var expiresAt *time.Time
	if hosted {
		exp := now.Add(config.HostedAgentTokenMaxTTL)
		expiresAt = &exp
	}
	expect := store.AgentTokenExpect{
		TokenHash: a.TokenHash,
		State:     a.TokenState,
		Revision:  a.TokenRevision,
	}
	// In hosted multi-tenant mode, renewing a bot token atomically invalidates its uploaded
	// devices and owner-vouched device list so an admin cannot extend encrypted access
	// indefinitely without the owner vouching again.
	if err := s.store.Agents().SetAgentToken(ctx, a.ID, expect, tokenHash, store.AgentTokenActive, expiresAt, hosted, store.AgentIssuer{UserID: actor.ID, SessionHash: sess.TokenHash, SignedInAt: sess.IssuedAt}); err != nil {
		if errors.Is(err, store.ErrAgentTokenEnded) {
			record(a.ID, "refused: "+agentOwnerSignedOut)
			s.writeError(w, http.StatusConflict, agentOwnerSignedOut)
			return
		}
		record(a.ID, "error: "+err.Error())
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusConflict, "The agent changed meanwhile; retry rotation")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Could not record the new token")
		return
	}
	s.disconnectBot(ctx, a.UserID)
	outcome := "rotated"
	if a.TokenState != store.AgentTokenActive || (hosted && !now.Before(auth.EffectiveAgentExpiry(a))) {
		outcome = "reissued"
	}
	a.TokenHash = tokenHash
	a.TokenState = store.AgentTokenActive
	a.TokenRevision++
	a.ExpiresAt = expiresAt
	record(a.ID, outcome)
	users := map[string]*store.User{owner.ID: owner}
	s.tokenReply(w, toAgentView(a, users, hosted, now), rawToken)
}

func (s *Server) revokeAgent(ctx context.Context, a *store.Agent, state string) error {
	_, err := s.revokeAgentIf(ctx, a, state, nil)
	return err
}

// revokeAgentIf transitions an agent to state (revoked or expired), retrying on compare-and-swap
// conflicts. When shouldProceed is non-nil (expiry sweeps), it re-evaluates the condition after
// each reload so a token renewed concurrently is not expired.
func (s *Server) revokeAgentIf(ctx context.Context, a *store.Agent, state string, shouldProceed func(*store.Agent) bool) (bool, error) {
	hosted := s.config.Tenancy.IsMultiTenant()
	for range 3 {
		if shouldProceed != nil && !shouldProceed(a) {
			return false, nil
		}
		expect := store.AgentTokenExpect{
			TokenHash: a.TokenHash,
			State:     a.TokenState,
			Revision:  a.TokenRevision,
		}
		err := s.store.Agents().SetAgentToken(ctx, a.ID, expect, "", state, nil, hosted, store.AgentIssuer{})
		if err == nil {
			a.TokenHash, a.TokenState, a.ExpiresAt = "", state, nil
			a.TokenRevision++
			s.disconnectBot(ctx, a.UserID)
			if hosted {
				return true, nil
			}
			// Its devices go too, so no colleague's client lists them for new room keys (E4).
			return true, s.store.E2EE().DeleteUserDevices(ctx, a.UserID)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
		a, err = s.store.Agents().GetAgent(ctx, a.ID)
		if err != nil {
			return false, err
		}
	}
	return false, errors.New("the agent's token kept changing; try again")
}

func (s *Server) handleAgentRevoke(w http.ResponseWriter, r *http.Request) {
	ctx, cancel, record := s.agentAction(r, "agent.revoke")
	defer cancel()
	a, ok := s.agentFor(w, r, ctx)
	if !ok {
		return
	}
	if err := s.revokeAgent(ctx, a, store.AgentTokenRevoked); err != nil {
		record(a.ID, "error: "+err.Error())
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "No such agent")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Could not revoke the agent token")
		return
	}
	record(a.ID, "revoked")
	s.writeJSON(w, http.StatusOK, map[string]string{"outcome": "revoked"})
}

// handleAgentDelete revokes the token, marks the backing bot user deleted (preserving chat
// history attribution), and deletes the agent row.
func (s *Server) handleAgentDelete(w http.ResponseWriter, r *http.Request) {
	ctx, cancel, record := s.agentAction(r, "agent.delete")
	defer cancel()
	a, ok := s.agentFor(w, r, ctx)
	if !ok {
		return
	}
	if err := s.revokeAgent(ctx, a, store.AgentTokenRevoked); err != nil {
		record(a.ID, "error: "+err.Error())
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "No such agent")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Could not revoke the agent")
		return
	}
	if botUser, err := s.store.Users().GetUserByID(ctx, a.UserID); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("[AGENTS] bot user %s of deleted agent %s not marked deleted: %v", a.UserID, a.ID, err)
		}
	} else {
		botUser.Status = "deleted"
		if err := s.store.Users().UpdateUser(ctx, botUser); err != nil {
			log.Printf("[AGENTS] bot user %s of deleted agent %s not marked deleted: %v", botUser.ID, a.ID, err)
		}
	}
	if err := s.store.Agents().DeleteAgent(ctx, a.ID); err != nil {
		record(a.ID, "error: "+err.Error())
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "No such agent")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Could not delete the agent")
		return
	}
	s.disconnectBot(ctx, a.UserID)
	record(a.ID, "deleted")
	s.writeJSON(w, http.StatusOK, map[string]string{"outcome": "deleted"})
}

// handleAgentSkill serves the skill folder as a zip; it holds no secret.
func (s *Server) handleAgentSkill(w http.ResponseWriter, r *http.Request) {
	data, err := agentskill.Zip()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not build the skill")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="kymessages-skill.zip"`)
	_, _ = w.Write(data)
}

// revokeAgentsForOwner immediately revokes all active bots owned by ownerUserID and closes the
// live WebSockets of all their bots. Called whenever an owner is disabled or deleted via SSO/SCIM/directory.
func (s *Server) revokeAgentsForOwner(ctx context.Context, ownerUserID string) error {
	if s.store == nil || ownerUserID == "" {
		return nil
	}
	agents, err := s.store.Agents().ListAgentsByOwner(ctx, ownerUserID)
	if err != nil {
		return err
	}
	var failed []error
	for _, a := range agents {
		if a.TokenState != store.AgentTokenActive {
			// Ended with the owner's access (store.revokeOwnerAgents), or before: only sockets are left.
			failed = append(failed, s.chatHub.RevokeUser(ctx, a.UserID))
			continue
		}
		outcome := "revoked"
		if err := s.revokeAgent(ctx, a, store.AgentTokenRevoked); err != nil && !errors.Is(err, store.ErrNotFound) {
			outcome = "error: " + err.Error()
			failed = append(failed, err)
		}
		actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = s.store.Audit().LogAudit(actx, &store.AuditRecord{
			Action:   "agent.owner_inactive",
			Resource: a.ID,
			Details:  auditFields(outcome, "owner", ownerUserID),
		})
		acancel()
	}
	return errors.Join(failed...)
}

// endOwnerAgentTokens answers KyIdentity's logout for the bot tokens of a person who signed out
// everywhere: those issued with a sign-in up to before end, and nothing else. It spends no jti: a repeated
// delivery ends no token of a newer sign-in, and tells the live connections again.
func (s *Server) endOwnerAgentTokens(w http.ResponseWriter, r *http.Request, claims *sso.LogoutClaims, before int64) {
	owner, ended, err := s.store.Agents().EndOwnerAgentTokens(r.Context(), claims.Subject, claims.OrgID, before, s.config.Tenancy.IsMultiTenant())
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, 400, "Logout token refused")
		return
	}
	if err != nil {
		s.writeError(w, 503, "Logout unavailable")
		return
	}
	ctx := context.WithoutCancel(r.Context())
	told := s.disconnectEndedBots(ctx, owner)
	for _, a := range ended {
		s.audit(ctx, "", r, "agent.owner_signed_out", a.ID, auditFields("revoked", "owner", owner))
	}
	if told != nil {
		log.Printf("[AGENTS] live connections of ended bot tokens not told (KyIdentity sends the sign-out again): %v", told)
		s.writeError(w, 503, "Logout unavailable")
		return
	}
	s.writeJSON(w, 200, map[string]bool{"logged_out": len(ended) > 0})
}

// disconnectEndedBots closes the sockets of the owner's bots that have no token, on every
// replica, whenever it ended: a repeated sign-out reaches those an earlier, failed notice left
// open. A bot whose token was renewed since stays connected.
func (s *Server) disconnectEndedBots(ctx context.Context, ownerUserID string) error {
	if ownerUserID == "" {
		return nil
	}
	agents, err := s.store.Agents().ListAgentsByOwner(ctx, ownerUserID)
	if err != nil {
		return err
	}
	var failed []error
	for _, a := range agents {
		if a.TokenState != store.AgentTokenActive {
			failed = append(failed, s.chatHub.RevokeUser(ctx, a.UserID))
		}
	}
	return errors.Join(failed...)
}

// checkUser closes what live connections of a person and their bots are left without a valid session
// or token, on every replica. A directory delivery that comes again uses it: the first one may have
// run out of time before it told them, and the person may have signed in since.
func (s *Server) checkUser(ctx context.Context, userID string) error {
	return errors.Join(s.chatHub.CheckUser(ctx, userID), s.disconnectEndedBots(ctx, userID))
}

// pauseAgentsForOwner closes the sockets of the owner's bots. The tokens stay, refused until the
// owner is active again.
func (s *Server) pauseAgentsForOwner(ctx context.Context, ownerUserID string) error {
	agents, err := s.store.Agents().ListAgentsByOwner(ctx, ownerUserID)
	if err != nil {
		return err
	}
	var failed []error
	for _, a := range agents {
		failed = append(failed, s.chatHub.PauseUser(ctx, a.UserID))
	}
	return errors.Join(failed...)
}

// ExpireIdleAgents revokes every active agent token unused for agentIdle (90 days), and
// revokes any active agent whose owner is no longer active (a store.UserPaused owner's stay,
// refused). cmd/server's maintenance loop runs it hourly.
func (s *Server) ExpireIdleAgents(ctx context.Context, now time.Time) error {
	if s.store == nil {
		return nil
	}
	agents, err := s.store.Agents().ListAgents(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range agents {
		if a.TokenState != store.AgentTokenActive {
			continue
		}
		// Check owner status first: offboarded owners must never keep active bots.
		owner, oerr := s.store.Users().GetUserByID(ctx, a.OwnerUserID)
		if errors.Is(oerr, store.ErrNotFound) || (oerr == nil && owner.Status != "active" && owner.Status != store.UserPaused) {
			outcome := "revoked"
			if err := s.revokeAgent(ctx, a, store.AgentTokenRevoked); err != nil && !errors.Is(err, store.ErrNotFound) {
				errs = append(errs, err)
				outcome = "error: " + err.Error()
			}
			actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if err := s.store.Audit().LogAudit(actx, &store.AuditRecord{
				Action:   "agent.owner_inactive",
				Resource: a.ID,
				Details:  auditFields(outcome, "owner", a.OwnerUserID),
			}); err != nil {
				errs = append(errs, err)
			}
			acancel()
			continue
		}
		if oerr != nil {
			errs = append(errs, oerr)
			continue
		}

		if s.config.Tenancy.IsMultiTenant() {
			exp := auth.EffectiveAgentExpiry(a)
			if !now.Before(exp) {
				expired, err := s.revokeAgentIf(ctx, a, store.AgentTokenExpired, func(cur *store.Agent) bool {
					return cur.TokenState == store.AgentTokenActive && !now.Before(auth.EffectiveAgentExpiry(cur))
				})
				if !expired && err == nil {
					continue
				}
				outcome := "expired"
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					errs = append(errs, err)
					outcome = "error: " + err.Error()
				}
				actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				if err := s.store.Audit().LogAudit(actx, &store.AuditRecord{
					Action:   "agent.expire",
					Resource: a.ID,
					Details:  auditFields(outcome, "reason", "max_lifetime", "expires_at", exp.UTC().Format(time.RFC3339)),
				}); err != nil {
					errs = append(errs, err)
				}
				acancel()
				continue
			}
		}

		agentIdleExpired := func(cur *store.Agent) (time.Time, bool) {
			if cur.TokenState != store.AgentTokenActive {
				return time.Time{}, false
			}
			since := cur.CreatedAt
			if cur.LastUsedAt != nil && !cur.LastUsedAt.IsZero() && cur.LastUsedAt.After(since) {
				since = *cur.LastUsedAt
			}
			return since, !since.IsZero() && now.Sub(since) >= agentIdle
		}
		since, idleExpired := agentIdleExpired(a)
		if !idleExpired {
			continue
		}
		expired, err := s.revokeAgentIf(ctx, a, store.AgentTokenExpired, func(cur *store.Agent) bool {
			_, due := agentIdleExpired(cur)
			return due
		})
		if !expired && err == nil {
			continue
		}
		outcome := "expired"
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, err)
			outcome = "error: " + err.Error()
		}
		actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := s.store.Audit().LogAudit(actx, &store.AuditRecord{
			Action:   "agent.expire",
			Resource: a.ID,
			Details:  auditFields(outcome, "idle_since", since.UTC().Format(time.RFC3339)),
		}); err != nil {
			errs = append(errs, err)
		}
		acancel()
	}
	return errors.Join(errs...)
}
