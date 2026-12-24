package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// GET /api/v1/rooms/{id}/calls/state
func (s *Server) handleCallState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")
	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	if s.config.Tenancy.IsMultiTenant() {
		room, err := s.store.Chat().GetRoom(r.Context(), tenantID, roomID)
		if err != nil {
			s.writeError(w, http.StatusServiceUnavailable, "Call state is temporarily unavailable")
			return
		}
		if room.ClosedAt != nil {
			s.writeJSON(w, http.StatusOK, map[string]any{"call": nil, "sfu_available": s.calls.SFUAvailable(), "ice_servers": s.calls.ICEServers()})
			return
		}
	}
	if !s.requireCallOwner(w, r, tenantID, roomID) {
		return
	}
	state := s.calls.GetState(roomID)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"call":          state,
		"sfu_available": s.calls.SFUAvailable(),
		"ice_servers":   s.calls.ICEServers(),
	})
}

// POST /api/v1/rooms/{id}/calls/join
func (s *Server) handleCallJoin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, sess, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot join calls")
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")
	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	if s.config.Tenancy.IsMultiTenant() && user.Role != "user" {
		s.writeError(w, http.StatusForbidden, "Member account required")
		return
	}
	room, err := s.store.Chat().GetRoom(r.Context(), tenantID, roomID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Room not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load room")
		return
	}
	if room.ClosedAt != nil {
		s.writeError(w, http.StatusConflict, "This room is closed")
		return
	}

	var body struct {
		Audio       *bool           `json:"audio"`
		Video       bool            `json:"video"`
		ScreenShare bool            `json:"screen_share"`
		ProtectIP   bool            `json:"protect_ip"`
		ECDHPubJWK  json.RawMessage `json:"ecdh_pub_jwk"`
		RingID      string          `json:"ring_id"` // answering a push ring (§4.6)
		DirectRules int             `json:"direct_rules"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if !s.knowsDirectRules(w, body.DirectRules) {
		return
	}
	audio := true
	if body.Audio != nil {
		audio = *body.Audio
	}

	if !s.requireCallOwner(w, r, tenantID, roomID) {
		return
	}
	resp, err := s.calls.Join(r.Context(), chat.JoinCallRequest{
		TenantID:    tenantID,
		SessionHash: sess.TokenHash,
		RoomID:      roomID,
		UserID:      user.ID,
		DisplayName: displayNameFor(user),
		IsGuest:     false,
		Audio:       audio,
		Video:       body.Video,
		ScreenShare: body.ScreenShare,
		ProtectIP:   body.ProtectIP,
		ECDHPubJWK:  body.ECDHPubJWK,
		RingID:      body.RingID,
	})
	if err != nil && s.config.Tenancy.IsMultiTenant() {
		valid, checkErr := s.chatSessionCheck(r.Context(), user.ID, sess.TokenHash)
		if checkErr == nil && !valid {
			s.writeError(w, http.StatusUnauthorized, "Authentication required")
			return
		}
		if checkErr != nil {
			s.writeError(w, http.StatusServiceUnavailable, "Call admission is temporarily unavailable")
			return
		}
	}
	if errors.Is(err, store.ErrCallOwnerLost) || errors.Is(err, store.ErrCallCleanupPending) || errors.Is(err, store.ErrCallStateStale) {
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, "Call control is temporarily unavailable; retry")
		return
	}
	if errors.Is(err, chat.ErrCallSeatLost) {
		s.writeError(w, http.StatusConflict, "The call seat ended while joining; join again")
		return
	}
	if errors.Is(err, chat.ErrCallRetirementPending) {
		writeCallRetirementPending(w, s)
		return
	}
	if errors.Is(err, chat.ErrNotServing) {
		writeCallsNotServing(w, s)
		return
	}
	if body.RingID != "" && errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Ring not found")
		return
	}
	if errors.Is(err, store.ErrRingEnded) {
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "This call has ended", "code": "ring_ended"})
		return
	}
	if errors.Is(err, chat.ErrTenantInactive) {
		s.writeOrgInactive(w)
		return
	}
	if errors.Is(err, chat.ErrCallFull) {
		s.writeCallFull(w)
		return
	}
	if errors.Is(err, chat.ErrSFUUnavailable) {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "LiveKit SFU is required for this call policy or IP privacy setting, but LiveKit is not configured on this server",
			"code":  "sfu_unavailable",
		})
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to join call")
		return
	}
	// A deactivation (an erasure, a pause) or the end of this session that landed while this join
	// was in flight gets no seat and no credentials. It is stored before its final disconnect, so a
	// join either sees it here or registered early enough for that disconnect.
	if valid, err := s.chatSessionCheck(r.Context(), user.ID, sess.TokenHash); err != nil || !valid {
		ctx := context.WithoutCancel(r.Context())
		paused, expired := errors.Is(err, chat.ErrUnavailable), errors.Is(err, chat.ErrSessionExpired)
		if err != nil && !paused && !expired {
			s.calls.Leave(ctx, roomID, user.ID)
			s.writeUnavailable(w, err)
			return
		}
		if rmErr := s.calls.Remove(ctx, roomID, user.ID); rmErr != nil {
			log.Printf("[CALL] SFU room retirement after a refused join remains pending")
		}
		switch {
		case paused:
			s.writeOrgInactive(w)
		case expired:
			s.writeAuthError(w, store.ErrSessionExpired)
		default:
			s.writeError(w, http.StatusUnauthorized, "Authentication required")
		}
		return
	}
	// A removal from the room that committed while this join was in flight: the seat comes back
	// out as a removal (retiring any LiveKit room it reached) and its token is never sent.
	if _, err := s.store.Chat().GetRoomMember(r.Context(), tenantID, roomID, user.ID); err != nil {
		ctx := context.WithoutCancel(r.Context())
		if errors.Is(err, store.ErrNotFound) {
			if rmErr := s.calls.Remove(ctx, roomID, user.ID); rmErr != nil {
				log.Printf("[CALL] SFU room retirement after a refused join remains pending")
			}
			s.writeError(w, http.StatusNotFound, "Room not found")
			return
		}
		s.calls.Leave(ctx, roomID, user.ID)
		s.writeError(w, http.StatusInternalServerError, "Failed to verify membership")
		return
	}
	if resp.Started {
		starter := displayNameFor(user)
		s.pushAsync(r.Context(), func(ctx context.Context) {
			s.dispatchCallPush(ctx, tenantID, roomID, user.ID, starter)
		})
	}
	if s.config.Tenancy.IsMultiTenant() {
		resp.CallWSPath = "/api/v1/rooms/" + url.PathEscape(roomID) + "/calls/ws"
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// directRules is the version of the rules for direct calls that an app must state when it joins a
// hosted call: it says before the first call that the others see one's address, keeps camera and
// screen off until the server allows them, and gives up a link that does not connect.
const directRules = 1

// knowsDirectRules refuses an app from before those rules, or answers true.
func (s *Server) knowsDirectRules(w http.ResponseWriter, version int) bool {
	if !s.config.Tenancy.IsMultiTenant() || version >= directRules {
		return true
	}
	s.writeJSON(w, http.StatusConflict, map[string]string{
		"error": "This version is too old for calls. Reload the page, or update the app, and join again.",
		"code":  "call_app_outdated",
	})
	return false
}

func (s *Server) writeCallFull(w http.ResponseWriter) {
	s.writeJSON(w, http.StatusConflict, map[string]any{
		"error":     s.calls.CallFullText(),
		"code":      "call_full",
		"max_video": s.config.RTC.DirectMaxVideo,
		"max_voice": s.config.RTC.DirectMaxVoice,
	})
}

// callLeave is how a call is left: {"lost": true} means the app lost the call and may come back.
func (s *Server) callLeave(r *http.Request) func(ctx context.Context, room, user string) error {
	var body struct {
		Lost bool `json:"lost"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if body.Lost {
		return s.calls.LeaveLostCall
	}
	return s.calls.LeaveCall
}

// POST /api/v1/rooms/{id}/calls/leave
func (s *Server) handleCallLeave(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")
	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	if !s.requireCallOwner(w, r, tenantID, roomID) {
		return
	}
	if err := s.callLeave(r)(r.Context(), roomID, user.ID); err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Call departure cleanup is pending; retry")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"left": true})
}

// POST /api/v1/rooms/{id}/calls/escalate
func (s *Server) handleCallEscalate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")
	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if !s.requireCallOwner(w, r, tenantID, roomID) {
		return
	}
	state, err := s.calls.ForceEscalate(r.Context(), roomID, user.ID, strings.TrimSpace(body.Reason))
	switch {
	case errors.Is(err, chat.ErrCallNotActive):
		s.writeError(w, http.StatusNotFound, "No active call in this room")
	case errors.Is(err, store.ErrForbidden):
		s.writeError(w, http.StatusForbidden, "Join the call before escalating")
	case errors.Is(err, chat.ErrEscalationRefused):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "A guest is in this call, so it stays off the relay", "code": "escalation_refused"})
	case errors.Is(err, chat.ErrSFUUnavailable):
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "LiveKit SFU is not configured on this server",
			"code":  "sfu_unavailable",
		})
	case errors.Is(err, store.ErrCallOwnerLost), errors.Is(err, store.ErrCallCleanupPending), errors.Is(err, store.ErrCallStateStale):
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, "Call control is temporarily unavailable; retry")
	case errors.Is(err, chat.ErrNotServing):
		writeCallsNotServing(w, s)
	case err != nil:
		s.writeError(w, http.StatusInternalServerError, "Failed to escalate call")
	default:
		s.writeJSON(w, http.StatusOK, map[string]any{"call": state})
	}
}

// GET /api/v1/rooms/{id}/lobby
func (s *Server) handleRoomLobbyList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")
	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	allowed, err := s.isMeetingGuestsAllowed(r.Context(), tenantID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to verify meeting policy")
		return
	}
	if !allowed {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"guests": []chat.LobbyKnockPayload{},
		})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"guests": s.lobby.ListWaiting(roomID),
	})
}

// POST /api/v1/rooms/{id}/lobby/{gid}/admit
func (s *Server) handleRoomLobbyAdmit(w http.ResponseWriter, r *http.Request) {
	s.handleRoomLobbyDecide(w, r, true)
}

// POST /api/v1/rooms/{id}/lobby/{gid}/deny
func (s *Server) handleRoomLobbyDeny(w http.ResponseWriter, r *http.Request) {
	s.handleRoomLobbyDecide(w, r, false)
}

func (s *Server) handleRoomLobbyDecide(w http.ResponseWriter, r *http.Request, admit bool) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")
	guestID := r.PathValue("gid")
	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	if admit {
		allowed, err := s.isMeetingGuestsAllowed(r.Context(), tenantID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to verify meeting policy")
			return
		}
		if !allowed {
			s.suiteRefusal(w, http.StatusUnprocessableEntity, codeGuestsOff, msgGuestsOff)
			return
		}
	}
	var roomLastSeq int64
	if admit {
		room, err := s.store.Chat().GetRoom(r.Context(), tenantID, roomID)
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Room not found")
			return
		}
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to load room")
			return
		}
		roomLastSeq = room.LastSeq
	}
	var sess *chat.GuestSession
	decide := func() (err error) {
		sess, err = s.lobby.DecideAt(r.Context(), roomID, guestID, user.ID, admit, roomLastSeq)
		return err
	}
	var err error
	if admit && !s.config.Tenancy.IsMultiTenant() {
		// The in-memory lobby has no transaction; the room lock fences its admission.
		err = s.store.Chat().WithRoomMember(r.Context(), tenantID, roomID, user.ID, decide)
	} else {
		err = decide() // the shared lobby checks the admitter inside its own transaction
	}
	if errors.Is(err, chat.ErrGuestNotFound) {
		s.writeError(w, http.StatusNotFound, "Waiting guest not found")
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Room not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to update lobby decision")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"guest": sess})
}

const mediaPolicyTimeout = 10 * time.Second

func (s *Server) adminPolicyTenant(w http.ResponseWriter, r *http.Request, user *store.User, bodyOrgID string) (string, bool) {
	queryOrg := strings.TrimSpace(r.URL.Query().Get("org_id"))
	bodyOrg := strings.TrimSpace(bodyOrgID)
	if queryOrg != "" && bodyOrg != "" && queryOrg != bodyOrg {
		s.writeError(w, http.StatusBadRequest, "org_id query and body mismatch")
		return "", false
	}
	targetOrg := queryOrg
	if targetOrg == "" {
		targetOrg = bodyOrg
	}
	if !s.config.Tenancy.IsMultiTenant() {
		if targetOrg != "" {
			s.writeError(w, http.StatusBadRequest, "org_id is not accepted in single-tenant mode")
			return "", false
		}
		return store.DefaultTenantID, true
	}
	callerTenant, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return "", false
	}
	if targetOrg == "" {
		return callerTenant, true
	}
	if !config.IsCanonicalUUID(targetOrg) {
		s.writeError(w, http.StatusBadRequest, "Invalid org_id")
		return "", false
	}
	target, err := s.store.Chat().GetTenant(r.Context(), targetOrg)
	if errors.Is(err, store.ErrNotFound) || (err == nil && target.Status == store.TenantStatusDeleted) {
		s.writeError(w, http.StatusNotFound, "Organization not found")
		return "", false
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load organization")
		return "", false
	}
	return target.ID, true
}

// GET /api/admin/media-policy
func (s *Server) handleAdminGetMediaPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.adminPolicyTenant(w, r, user, "")
	if !ok {
		return
	}
	tenant, err := s.store.Chat().GetTenant(r.Context(), tenantID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load tenant media policy")
		return
	}
	resp := map[string]any{
		"policy": map[string]any{
			"p2p_policy":           tenant.P2PPolicy,
			"p2p_max_video":        tenant.P2PMaxVideo,
			"p2p_max_audio":        tenant.P2PMaxAudio,
			"guest_force_sfu":      tenant.GuestForceSFU,
			"allow_meeting_guests": tenant.AllowMeetingGuests,
		},
		"rtc": map[string]any{
			"sfu_available": s.calls.SFUAvailable(),
			"livekit_url":   s.calls.LiveKitURL(),
			"stun_urls":     s.config.RTC.STUNURLs,
		},
		"stats": s.calls.Stats(),
	}
	if s.config.Tenancy.IsMultiTenant() {
		resp["tenant_id"] = tenant.ID
		tenants, err := s.store.Chat().ListTenants(r.Context())
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to load organizations")
			return
		}
		orgs := make([]map[string]any, 0, len(tenants))
		for _, t := range tenants {
			if t.ID == store.DefaultTenantID {
				continue
			}
			orgs = append(orgs, map[string]any{
				"id":                   t.ID,
				"display_name":         humanOrgName(t.DisplayName, t.ID),
				"status":               t.Status,
				"allow_meeting_guests": t.AllowMeetingGuests,
			})
		}
		resp["orgs"] = orgs
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// PUT /api/admin/media-policy
func (s *Server) handleAdminUpdateMediaPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	var req struct {
		OrgID              string `json:"org_id"`
		P2PPolicy          string `json:"p2p_policy"`
		P2PMaxVideo        int    `json:"p2p_max_video"`
		P2PMaxAudio        int    `json:"p2p_max_audio"`
		GuestForceSFU      bool   `json:"guest_force_sfu"`
		AllowMeetingGuests *bool  `json:"allow_meeting_guests"`
	}
	if !decodeStrict(w, r, &req) {
		s.writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	tenantID, ok := s.adminPolicyTenant(w, r, user, req.OrgID)
	if !ok {
		return
	}
	if req.P2PPolicy != store.P2PPolicyHybrid && req.P2PPolicy != store.P2PPolicySFUOnly {
		s.writeError(w, http.StatusBadRequest, "p2p_policy must be 'hybrid' or 'sfu_only'")
		return
	}
	if req.P2PMaxVideo < 2 || req.P2PMaxVideo > 6 {
		s.writeError(w, http.StatusBadRequest, "p2p_max_video must be between 2 and 6")
		return
	}
	if req.P2PMaxAudio < 2 || req.P2PMaxAudio > 8 {
		s.writeError(w, http.StatusBadRequest, "p2p_max_audio must be between 2 and 8")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), mediaPolicyTimeout)
	defer cancel()
	if req.AllowMeetingGuests != nil && *req.AllowMeetingGuests {
		if err := s.calls.DrainPendingGuestCleanup(ctx, tenantID); err != nil {
			w.Header().Set("Retry-After", "1")
			s.writeError(w, http.StatusServiceUnavailable, "Guest media eviction is pending; retry")
			return
		}
	}
	updated, revokedGuestIDs, err := s.store.Chat().UpdateTenantPolicy(
		ctx,
		tenantID,
		req.P2PPolicy,
		req.P2PMaxVideo,
		req.P2PMaxAudio,
		req.GuestForceSFU,
		req.AllowMeetingGuests,
	)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Organization not found")
		return
	}
	if errors.Is(err, store.ErrCallCleanupPending) {
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, "Guest media eviction is pending; retry")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to update media policy")
		return
	}
	if req.AllowMeetingGuests != nil && !*req.AllowMeetingGuests {
		revokeErr := s.calls.RevokeTenantGuests(ctx, tenantID)
		if err := s.lobby.RevokeTenant(ctx, tenantID); err != nil {
			revokeErr = errors.Join(revokeErr, err)
		}
		for _, gid := range revokedGuestIDs {
			if err := s.chatHub.RevokeUser(ctx, gid); err != nil {
				revokeErr = errors.Join(revokeErr, err)
			}
		}
		if revokeErr != nil {
			s.auditFailure(ctx, user.ID, r, "admin.meeting_guests", "tenant:"+updated.ID, auditFields("eviction_pending"))
			w.Header().Set("Retry-After", "1")
			s.writeError(w, http.StatusServiceUnavailable, "Guest media eviction is pending; retry")
			return
		}
	}
	s.audit(ctx, user.ID, r, "admin.media_policy_updated", "tenant:"+updated.ID, auditFields(
		"saved",
		"p2p_policy", updated.P2PPolicy,
		"allow_meeting_guests", strconv.FormatBool(updated.AllowMeetingGuests),
	))
	if req.AllowMeetingGuests != nil {
		outcome := "disabled"
		if *req.AllowMeetingGuests {
			outcome = "enabled"
		}
		s.audit(ctx, user.ID, r, "admin.meeting_guests", "tenant:"+updated.ID, auditFields(outcome))
	}
	resp := map[string]any{
		"policy": map[string]any{
			"p2p_policy":           updated.P2PPolicy,
			"p2p_max_video":        updated.P2PMaxVideo,
			"p2p_max_audio":        updated.P2PMaxAudio,
			"guest_force_sfu":      updated.GuestForceSFU,
			"allow_meeting_guests": updated.AllowMeetingGuests,
		},
	}
	if s.config.Tenancy.IsMultiTenant() {
		resp["tenant_id"] = updated.ID
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// Owner contention is retryable without exposing internal replica addresses or permitting
// a second call. The edge hashes the room segment identically for HTTP and WebSocket.
func (s *Server) requireCallOwner(w http.ResponseWriter, r *http.Request, tenant, room string) bool {
	if !s.config.Tenancy.IsMultiTenant() {
		return true
	}
	if err := s.calls.ClaimRoom(r.Context(), tenant, room); err != nil {
		w.Header().Set("Retry-After", "1")
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Call room is temporarily unavailable; retry through its room route", "code": "call_owner_unavailable"})
		return false
	}
	return true
}
