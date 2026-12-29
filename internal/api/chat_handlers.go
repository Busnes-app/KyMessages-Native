package api

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const (
	maxRoomNameLen    = 100
	maxRoomTopicLen   = 500
	maxMessageBodyLen = 16 << 10 // 16 KiB
	maxEmojiLen       = 32
	maxSearchQueryLen = 200
	// The column is VARCHAR(128) on Postgres.
	maxIdempotencyKeyLen = 128
)

// currentUser returns the already-verified user/session from request context when present,
// or authenticates the request, writing the refusal (writeAuthError) and returning false.
func (s *Server) currentUser(w http.ResponseWriter, r *http.Request) (*store.User, *store.Session, bool) {
	if ac := authContextFromRequest(r); ac != nil && ac.user != nil && ac.sess != nil {
		return ac.user, ac.sess, true
	}
	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil {
		s.writeAuthError(w, err)
		return nil, nil, false
	}
	return user, sess, true
}

func displayNameFor(u *store.User) string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

// Per-user chat limits per minute. Rooms covers what reaches other users' room
// lists: creating rooms and DMs, adding members, renaming, creating webhooks.
var (
	chatLimitRooms      = chatLimit{scope: "chat-rooms:", perMinute: 30}
	chatLimitWrites     = chatLimit{scope: "chat-writes:", perMinute: 240, localOnly: true}
	chatLimitGuestLinks = chatLimit{scope: "chat-guest-links:", perMinute: 10}
)

type chatLimit struct {
	scope     string
	perMinute int
	localOnly bool
}

// allowChatAction counts one action against the user's limit, writing 429 when it is spent.
func (s *Server) allowChatAction(w http.ResponseWriter, userID string, l chatLimit) bool {
	var ok bool
	if l.localOnly {
		ok = s.localChatAttempts.allow(l.scope+userID, l.perMinute, time.Minute)
	} else {
		ok = s.allowAccountAttempt(l.scope+userID, l.perMinute, time.Minute)
	}
	if ok {
		return true
	}
	w.Header().Set("Retry-After", "60")
	s.writeError(w, http.StatusTooManyRequests, "Too many chat actions; try again shortly")
	return false
}

// activeChatUser loads a user who can be put in a room within tenantID. A suspended,
// deleted, or cross-organization account reads as not found, like an unknown ID.
func (s *Server) activeChatUser(ctx context.Context, tenantID, id string) (*store.User, error) {
	u, err := s.store.Users().GetUserByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if u.Status != "active" {
		return nil, store.ErrNotFound
	}
	if s.config.Tenancy.IsMultiTenant() && u.OrgID != tenantID {
		return nil, store.ErrNotFound
	}
	return u, nil
}

func isRoomModerator(member *store.RoomMember, user *store.User) bool {
	if user != nil && user.Role == "admin" {
		return true
	}
	return member != nil && (member.Role == store.RoomRoleOwner || member.Role == store.RoomRoleAdmin)
}

func (s *Server) requireRoomMember(w http.ResponseWriter, r *http.Request, tenantID, roomID, userID string) (*store.RoomMember, bool) {
	m, err := s.store.Chat().GetRoomMember(r.Context(), tenantID, roomID, userID)
	if errors.Is(err, store.ErrNotFound) {
		// Return 404 (not 403) so non-members cannot enumerate room IDs.
		s.writeError(w, http.StatusNotFound, "Room not found")
		return nil, false
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to verify room membership")
		return nil, false
	}
	return m, true
}

type chatDirectoryUser struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role,omitempty"`
}

func (s *Server) resolveDMRoomNames(r *http.Request, tenantID, selfID string, rooms []*store.RoomSummary) {
	dmIDs := make([]string, 0, len(rooms))
	for _, rm := range rooms {
		if rm.Kind == store.RoomKindDM && rm.Name == "" {
			dmIDs = append(dmIDs, rm.ID)
		}
	}
	if len(dmIDs) == 0 {
		return
	}
	names, err := s.store.Chat().ResolveDMRoomPeerNames(r.Context(), tenantID, selfID, dmIDs)
	if err != nil {
		return
	}
	for _, rm := range rooms {
		if rm.Kind == store.RoomKindDM && rm.Name == "" {
			if name, ok := names[rm.ID]; ok {
				rm.Name = name
			}
		}
	}
}

// GET /api/v1/bootstrap
func (s *Server) handleChatBootstrap(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	tenant, err := s.store.Chat().GetTenant(r.Context(), tenantID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load tenant")
		return
	}
	rooms, err := s.store.Chat().ListUserRooms(r.Context(), tenantID, user.ID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load rooms")
		return
	}
	s.resolveDMRoomNames(r, tenantID, user.ID, rooms)
	roomIDs := make([]string, 0, len(rooms))
	for _, rm := range rooms {
		if rm.ClosedAt == nil {
			roomIDs = append(roomIDs, rm.ID)
		}
	}
	activeCallRoomIDs := []string{}
	if len(roomIDs) > 0 {
		ids, err := s.store.Chat().ListActiveCallRoomIDs(r.Context(), tenantID, roomIDs)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to load active calls")
			return
		}
		activeCallRoomIDs = ids
	}
	activeCalls := make(map[string]*chat.CallStatePayload)
	if s.calls != nil {
		for _, rm := range rooms {
			if st := s.calls.GetState(rm.ID); st != nil {
				activeCalls[rm.ID] = st
			}
		}
	}
	// So that the page can ask a new person before it looks usable.
	_, err = s.store.E2EE().GetMasterKey(r.Context(), user.ID)
	encryptionSetUp := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusInternalServerError, "Failed to load encryption setup")
		return
	}
	tenantView := *tenant
	if tenantView.ID != store.DefaultTenantID && humanOrgName(tenantView.DisplayName, tenantView.ID) == "" {
		tenantView.DisplayName = ""
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"user":                 user,
		"tenant":               &tenantView,
		"rooms":                rooms,
		"active_calls":         activeCalls,
		"active_call_room_ids": activeCallRoomIDs,
		"encryption_set_up":    encryptionSetUp,
		"rtc": map[string]any{
			"sfu_available": s.calls != nil && s.calls.SFUAvailable(),
			"ice_servers":   s.calls.ICEServers(),
		},
		"attachments": map[string]any{
			"available":        s.blobs != nil,
			"max_upload_bytes": s.maxUploadBytes(),
			"max_per_message":  maxAttachmentsPerMessage,
		},
		"push": map[string]any{
			"available":        s.push != nil,
			"vapid_public_key": s.PushVAPIDPublicKey(),
		},
	})
}

// GET /api/v1/users
func (s *Server) handleChatListUsers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	filter := store.UserFilter{}
	if s.config.Tenancy.IsMultiTenant() {
		filter.OrgID = tenantID
	}
	users, _, err := s.store.Users().ListUsers(r.Context(), 0, 500, filter)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to list directory")
		return
	}
	dir := make([]chatDirectoryUser, 0, len(users))
	for _, u := range users {
		if u.Status != "" && u.Status != "active" {
			continue
		}
		dir = append(dir, chatDirectoryUser{
			ID:          u.ID,
			Username:    u.Username,
			DisplayName: displayNameFor(u),
			Role:        u.Role,
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"users": dir})
}

// GET /api/v1/rooms
func (s *Server) handleChatListRooms(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	rooms, err := s.store.Chat().ListUserRooms(r.Context(), tenantID, user.ID)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	s.resolveDMRoomNames(r, tenantID, user.ID, rooms)
	s.writeJSON(w, http.StatusOK, map[string]any{"rooms": rooms})
}

type createRoomRequest struct {
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	Topic     string   `json:"topic"`
	IsPrivate bool     `json:"is_private"`
	MemberIDs []string `json:"member_ids"`
	DMUserID  string   `json:"dm_user_id"`
}

// POST /api/v1/rooms
func (s *Server) handleChatCreateRoom(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot create rooms")
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitRooms) {
		return
	}
	var req createRoomRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		kind = store.RoomKindChannel
	}

	switch kind {
	case store.RoomKindDM:
		targetID := strings.TrimSpace(req.DMUserID)
		if targetID == "" {
			s.writeError(w, http.StatusBadRequest, "dm_user_id is required for DM rooms")
			return
		}
		target, err := s.activeChatUser(r.Context(), tenantID, targetID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				s.writeError(w, http.StatusNotFound, "Target user not found")
				return
			}
			s.writeError(w, http.StatusInternalServerError, "Failed to verify target user")
			return
		}
		if target.Role == "bot" {
			agent, err := s.store.Agents().GetAgentByUserID(r.Context(), target.ID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				s.writeError(w, http.StatusInternalServerError, "Failed to verify bot owner")
				return
			}
			if agent != nil && agent.OwnerUserID != user.ID {
				s.writeError(w, http.StatusForbidden, "Only a bot's owner can direct-message it")
				return
			}
		}
		room, created, err := s.store.Chat().GetOrCreateDM(r.Context(), tenantID, user.ID, targetID)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to create DM")
			return
		}
		if created {
			for _, uid := range []string{user.ID, targetID} {
				_ = s.chatHub.PublishRoom(r.Context(), room.ID, chat.Event{
					Type:   chat.EventRoomMember,
					RoomID: room.ID,
					Data:   chat.MustMarshalData(chat.RoomMemberDelta{Action: "added", UserID: uid, Role: store.RoomRoleMember}),
				})
			}
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		s.writeJSON(w, status, map[string]any{"room": room, "created": created})

	case store.RoomKindChannel:
		name := strings.TrimSpace(req.Name)
		topic := strings.TrimSpace(req.Topic)
		if name == "" || len(name) > maxRoomNameLen {
			s.writeError(w, http.StatusBadRequest, "Room name must be 1 to 100 characters")
			return
		}
		if len(topic) > maxRoomTopicLen {
			s.writeError(w, http.StatusBadRequest, "Room topic must be at most 500 characters")
			return
		}
		validMembers := make([]string, 0, len(req.MemberIDs))
		memberSet := map[string]struct{}{user.ID: {}}
		var pendingBots []string
		for _, uid := range req.MemberIDs {
			uid = strings.TrimSpace(uid)
			if uid == "" || uid == user.ID {
				continue
			}
			u, err := s.activeChatUser(r.Context(), tenantID, uid)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					s.writeError(w, http.StatusBadRequest, "Unknown member user_id")
					return
				}
				s.writeError(w, http.StatusInternalServerError, "Failed to validate member")
				return
			}
			validMembers = append(validMembers, uid)
			memberSet[uid] = struct{}{}
			if u.Role == "bot" {
				pendingBots = append(pendingBots, uid)
			}
		}
		for _, botID := range pendingBots {
			agent, err := s.store.Agents().GetAgentByUserID(r.Context(), botID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				s.writeError(w, http.StatusInternalServerError, "Failed to validate bot owner")
				return
			}
			if agent != nil {
				if _, ok := memberSet[agent.OwnerUserID]; !ok {
					s.writeError(w, http.StatusBadRequest, "Bot owner must be a member of the room")
					return
				}
			}
		}

		room := &store.Room{
			TenantID:  tenantID,
			Kind:      store.RoomKindChannel,
			Name:      name,
			Topic:     topic,
			IsPrivate: req.IsPrivate,
			CreatedBy: user.ID,
		}
		if err := s.store.Chat().CreateRoom(r.Context(), room, validMembers); err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to create room")
			return
		}

		// Subscribe creator and initial members on all pods immediately.
		_ = s.chatHub.PublishRoom(r.Context(), room.ID, chat.Event{
			Type:   chat.EventRoomMember,
			RoomID: room.ID,
			Data:   chat.MustMarshalData(chat.RoomMemberDelta{Action: "added", UserID: user.ID, Role: store.RoomRoleOwner}),
		})
		for _, uid := range validMembers {
			_ = s.chatHub.PublishRoom(r.Context(), room.ID, chat.Event{
				Type:   chat.EventRoomMember,
				RoomID: room.ID,
				Data:   chat.MustMarshalData(chat.RoomMemberDelta{Action: "added", UserID: uid, Role: store.RoomRoleMember}),
			})
		}

		s.writeJSON(w, http.StatusCreated, map[string]any{"room": room})

	default:
		s.writeError(w, http.StatusBadRequest, "Unsupported room kind")
	}
}

// GET /api/v1/rooms/{id}
func (s *Server) handleChatGetRoom(w http.ResponseWriter, r *http.Request) {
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

	member, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID)
	if !ok {
		return
	}
	room, err := s.store.Chat().GetRoom(r.Context(), tenantID, roomID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "Room not found")
		return
	}
	members, err := s.store.Chat().ListRoomMembers(r.Context(), tenantID, roomID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to list room members")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"room":    room,
		"member":  member,
		"members": members,
	})
}

type updateRoomRequest struct {
	Name  string `json:"name"`
	Topic string `json:"topic"`
}

// PATCH /api/v1/rooms/{id}
func (s *Server) handleChatUpdateRoom(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitRooms) {
		return
	}
	roomID := r.PathValue("id")

	member, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID)
	if !ok {
		return
	}
	if !isRoomModerator(member, user) {
		s.writeError(w, http.StatusForbidden, "Room moderator role required")
		return
	}
	var req updateRoomRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	name := strings.TrimSpace(req.Name)
	topic := strings.TrimSpace(req.Topic)
	if name == "" || len(name) > maxRoomNameLen {
		s.writeError(w, http.StatusBadRequest, "Room name must be 1 to 100 characters")
		return
	}
	if len(topic) > maxRoomTopicLen {
		s.writeError(w, http.StatusBadRequest, "Room topic must be at most 500 characters")
		return
	}

	room, err := s.store.Chat().UpdateRoom(r.Context(), tenantID, roomID, name, topic)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to update room")
		return
	}
	_ = s.chatHub.PublishRoom(r.Context(), roomID, chat.Event{
		MembershipGen: room.MembershipGen,
		Type:          chat.EventRoomUpdated,
		RoomID:        roomID,
		Data:          chat.MustMarshalData(room),
	})
	s.writeJSON(w, http.StatusOK, map[string]any{"room": room})
}

type addMemberRequest struct {
	UserID string `json:"user_id"`
	Role   string `json:"role"`
}

// POST /api/v1/rooms/{id}/members
func (s *Server) handleChatAddMember(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitRooms) {
		return
	}
	roomID := r.PathValue("id")

	actorMember, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID)
	if !ok {
		return
	}
	if !isRoomModerator(actorMember, user) {
		s.writeError(w, http.StatusForbidden, "Room moderator role required")
		return
	}
	room, err := s.store.Chat().GetRoom(r.Context(), tenantID, roomID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "Room not found")
		return
	}
	if room.Kind == store.RoomKindDM {
		s.writeError(w, http.StatusBadRequest, "Cannot add members to a direct message")
		return
	}

	var req addMemberRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	targetID := strings.TrimSpace(req.UserID)
	if targetID == "" {
		s.writeError(w, http.StatusBadRequest, "user_id is required")
		return
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = store.RoomRoleMember
	}
	if role != store.RoomRoleMember && role != store.RoomRoleAdmin {
		s.writeError(w, http.StatusBadRequest, "role must be member or admin")
		return
	}
	target, err := s.activeChatUser(r.Context(), tenantID, targetID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Target user not found")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to verify user")
		return
	}
	member := &store.RoomMember{
		TenantID: tenantID,
		RoomID:   roomID,
		UserID:   targetID,
		Role:     role,
	}
	if err := s.store.Chat().AddRoomMember(r.Context(), member, user.ID); err != nil {
		if errors.Is(err, store.ErrNotRoomModerator) {
			s.writeError(w, http.StatusForbidden, "Room moderator role required")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			if target.Role == "bot" {
				s.writeError(w, http.StatusBadRequest, "Bot owner must be a member of the room")
				return
			}
			s.writeError(w, http.StatusNotFound, "Room or channel member not found")
			return
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			s.writeError(w, http.StatusConflict, "User is already a member")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to add member")
		return
	}

	_ = s.chatHub.PublishRoom(r.Context(), roomID, chat.Event{
		MembershipGen: member.RoomMembershipGen,
		Type:          chat.EventRoomMember,
		RoomID:        roomID,
		Data:          chat.MustMarshalData(chat.RoomMemberDelta{Action: "added", UserID: targetID, Role: role}),
	})
	s.writeJSON(w, http.StatusCreated, map[string]any{"member": member})
}

// DELETE /api/v1/rooms/{id}/members/{uid}
func (s *Server) handleChatRemoveMember(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")
	targetID := r.PathValue("uid")

	actorMember, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID)
	if !ok {
		return
	}
	if targetID != user.ID && !isRoomModerator(actorMember, user) {
		s.writeError(w, http.StatusForbidden, "Room moderator role required to remove other members")
		return
	}
	room, err := s.store.Chat().GetRoom(r.Context(), tenantID, roomID)
	if err != nil {
		s.writeError(w, http.StatusNotFound, "Room not found")
		return
	}
	if room.Kind == store.RoomKindDM {
		s.writeError(w, http.StatusBadRequest, "Cannot remove members from a direct message")
		return
	}

	// Leaving a room yourself is a voluntary leave, and so is the departure of the bots you own
	// that leave with you (RemovedIDs): the call keeps its SFU room. A removal by someone else
	// queues the retirement of every room the departing users hold a token for in the same
	// transaction; if that fails nothing is removed and the caller retries.
	// A removal by someone else rechecks, under the room's lock, that the actor still moderates
	// the room, so one demoted since the check above removes no one.
	selfLeave := targetID == user.ID
	var changes []store.RoomDeparture
	if selfLeave {
		changes, err = s.store.Chat().RemoveRoomMemberWithBots(r.Context(), tenantID, roomID, targetID)
	} else {
		changes, err = s.store.Chat().RemoveRoomMemberRetiringCalls(r.Context(), tenantID, roomID, user.ID, targetID)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotRoomModerator) {
			s.writeError(w, http.StatusForbidden, "Room moderator role required to remove other members")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Member not found")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to remove member")
		return
	}

	retirementPending := false
	for _, change := range changes {
		for _, id := range change.RemovedIDs {
			if selfLeave {
				s.calls.Leave(r.Context(), change.RoomID, id)
			} else if err := s.calls.Remove(context.WithoutCancel(r.Context()), change.RoomID, id); err != nil {
				// The membership removal stands and the retirement is retried (the user stays
				// blocked from the room's calls meanwhile), but the caller is told it is not complete.
				retirementPending = true
				log.Printf("[CALL] SFU room retirement after a removal remains pending")
			}
			s.publishRoomMemberRemoved(r.Context(), change.RoomID, id, change.MembershipGen)
		}
		if change.Promoted != "" {
			_ = s.chatHub.PublishRoom(r.Context(), change.RoomID, chat.Event{
				MembershipGen: change.MembershipGen,
				Type:          chat.EventRoomMember,
				RoomID:        change.RoomID,
				Data:          chat.MustMarshalData(chat.RoomMemberDelta{Action: "role", UserID: change.Promoted, Role: store.RoomRoleOwner}),
			})
		}
	}
	if retirementPending {
		w.Header().Set("Retry-After", "10")
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":   "Member removed; ending their access to the call is still in progress",
			"code":    "call_retirement_pending",
			"removed": true,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
}

// publishRoomMemberRemoved retries membership-removal bus delivery briefly so transient
// transport errors do not leave remote replicas waiting for the next event or resync tick.
// Even if every retry fails, local sockets are unsubscribed immediately, rooms.membership_gen
// forces primary membership verification on remote replicas before any subsequent room event
// is delivered (including unstamped zero-generation events), and the bounded resync sweep
// reconciles or closes any remaining stale socket within the 25-second reconciliation deadline.
func (s *Server) publishRoomMemberRemoved(ctx context.Context, roomID, userID string, membershipGen int64) {
	ev := chat.Event{
		MembershipGen: membershipGen,
		Type:          chat.EventRoomMember,
		RoomID:        roomID,
		Data:          chat.MustMarshalData(chat.RoomMemberDelta{Action: "removed", UserID: userID}),
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	var err error
	for attempt := range 3 {
		if err = s.chatHub.PublishRoom(pctx, roomID, ev); err == nil {
			return
		}
		if attempt < 2 {
			delay := time.Duration(25*(1<<attempt)) * time.Millisecond
			select {
			case <-time.After(delay):
			case <-pctx.Done():
			}
		}
	}
	log.Printf("[CHAT] failed to publish member removal for room %s after retries: %v", roomID, err)
	s.chatHub.UnsubscribeUserFromRoom(userID, roomID)
}

// messageNoticeTimeout bounds the live notice of a change that is already stored.
const messageNoticeTimeout = 5 * time.Second

// publishStored sends the live notice of a message change that is already stored. The sender's
// request no longer decides whether the others hear of it: a sender who hangs up right after a
// message is stored must not cancel its notice, as the repeated send finds it and sends none. It runs
// in the request, within messageNoticeTimeout, so an outage piles up no goroutines and notices keep
// their order. One that fails is not retried: clients catch up from history when they reconnect.
func (s *Server) publishStored(ctx context.Context, roomID string, ev chat.Event) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), messageNoticeTimeout)
	defer cancel()
	_ = s.chatHub.PublishRoom(ctx, roomID, ev)
}

// GET /api/v1/rooms/{id}/messages?before=&after=&limit=
// POST /api/v1/messages/state {ids, room_ids?} answers, for up to 50 message IDs, which ones the
// caller can still read and when each was last edited. On-device search checks its hits with it, so a
// message deleted, edited or left behind while this browser was away is never shown. With room_ids,
// one for each ID, it also says which ones of the caller's rooms a restore of the server lost.
func (s *Server) handleChatMessageStates(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	var req struct {
		IDs     []string `json:"ids"`
		RoomIDs []string `json:"room_ids"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.IDs) == 0 || len(req.IDs) > 50 || req.RoomIDs != nil && len(req.RoomIDs) != len(req.IDs) {
		s.writeError(w, http.StatusBadRequest, "Name 1 to 50 message IDs")
		return
	}
	states, err := s.store.Chat().MessageStates(r.Context(), tenantID, user.ID, req.IDs, req.RoomIDs)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to check messages")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"messages": states})
}

func (s *Server) handleChatListMessages(w http.ResponseWriter, r *http.Request) {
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
	q, invalid := messagePageQuery(r, tenantID, roomID)

	// A poll for new messages checks membership in the statement that reads them.
	if invalid == "" && q.AfterSeq > 0 {
		msgs, hasMore, err := s.store.Chat().ListMemberMessagesAfter(r.Context(), q, user.ID)
		if errors.Is(err, store.ErrNotFound) {
			// Return 404 (not 403) so non-members cannot enumerate room IDs.
			s.writeError(w, http.StatusNotFound, "Room not found")
			return
		}
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to list messages")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "has_more": hasMore})
		return
	}

	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	if invalid != "" {
		s.writeError(w, http.StatusBadRequest, invalid)
		return
	}

	msgs, hasMore, err := s.store.Chat().ListMessages(r.Context(), q)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to list messages")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"messages": msgs,
		"has_more": hasMore,
	})
}

// messagePageQuery reads the before, after, limit and source parameters (source=primary: not from
// the read replica, for an export); invalid names the first one
// that is not valid.
func messagePageQuery(r *http.Request, tenantID, roomID string) (q store.MessagePageQuery, invalid string) {
	q = store.MessagePageQuery{
		TenantID: tenantID,
		RoomID:   roomID,
		Limit:    50,
	}
	if v := r.URL.Query().Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return q, "Invalid before cursor"
		}
		q.BeforeSeq = n
	}
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return q, "Invalid after cursor"
		}
		q.AfterSeq = n
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			return q, "limit must be between 1 and 100"
		}
		q.Limit = n
	}
	switch r.URL.Query().Get("source") {
	case "":
	case "primary":
		q.Primary = true
	default:
		return q, "source must be primary"
	}
	return q, ""
}

type sendMessageRequest struct {
	Body           string   `json:"body"`
	ReplyToID      string   `json:"reply_to_id"`
	Encoding       string   `json:"encoding"`
	IdempotencyKey string   `json:"idempotency_key"`
	AttachmentIDs  []string `json:"attachment_ids"`
}

// POST /api/v1/rooms/{id}/messages
func (s *Server) handleChatSendMessage(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitWrites) {
		return
	}
	roomID := r.PathValue("id")

	var req sendMessageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	attIDs := make([]string, 0, len(req.AttachmentIDs))
	seenAtt := make(map[string]struct{}, len(req.AttachmentIDs))
	for _, rawID := range req.AttachmentIDs {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, dup := seenAtt[id]; dup {
			continue
		}
		seenAtt[id] = struct{}{}
		attIDs = append(attIDs, id)
	}
	if len(attIDs) > maxAttachmentIDsPerMessage {
		s.writeError(w, http.StatusBadRequest, "At most 10 files (and their thumbnails) per message")
		return
	}
	body := strings.TrimSpace(req.Body)
	if body == "" && len(attIDs) == 0 {
		s.writeError(w, http.StatusBadRequest, "Message body must be 1 to 16384 bytes (or include at least one attachment)")
		return
	}
	encoding, err := s.messageEncoding(w, req.Encoding, body)
	if err != nil {
		return
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if idemKey == "" {
		idemKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	if len(idemKey) > maxIdempotencyKeyLen {
		s.writeError(w, http.StatusBadRequest, "idempotency_key too long")
		return
	}

	msg, created, err := s.store.Chat().CreateMessage(r.Context(), store.CreateMessageParams{
		TenantID:       tenantID,
		RoomID:         roomID,
		SenderID:       user.ID,
		SenderName:     displayNameFor(user),
		ReplyToID:      strings.TrimSpace(req.ReplyToID),
		Encoding:       encoding,
		Body:           body,
		IdempotencyKey: idemKey,
		AttachmentIDs:  attIDs,
	})
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Room not found")
		return
	}
	if errors.Is(err, store.ErrRoomClosed) {
		s.writeError(w, http.StatusConflict, "Room is closed")
		return
	}
	if errors.Is(err, store.ErrReplyNotFound) {
		s.writeError(w, http.StatusBadRequest, "reply_to_id is not a message in this room")
		return
	}
	if errors.Is(err, store.ErrAttachmentInvalid) {
		s.writeError(w, http.StatusBadRequest, "One or more attachments are invalid, already used, or belong to another room or user")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to send message")
		return
	}

	if created {
		s.publishStored(r.Context(), roomID, chat.Event{
			MembershipGen: msg.RoomMembershipGen,
			Type:          chat.EventMessageNew,
			RoomID:        roomID,
			Seq:           msg.Seq,
			Data:          chat.MustMarshalData(msg),
		})
		s.pushAsync(r.Context(), func(ctx context.Context) { s.dispatchMessagePush(ctx, tenantID, roomID, msg) })
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	s.writeJSON(w, status, map[string]any{"message": msg})
}

type editMessageRequest struct {
	Body     string `json:"body"`
	Encoding string `json:"encoding"`
	// The edited_at of the version the edit was made from (0: never edited); optional.
	ExpectedEditedAt *int64 `json:"expected_edited_at"`
}

// GET /api/v1/rooms/{id}/messages/{mid}
// One message, for a member, read from the primary like the membership check: a client refetching
// the exact row a slim bus frame names must see the edit that frame announced, never a lagging copy.
func (s *Server) handleChatGetMessage(w http.ResponseWriter, r *http.Request) {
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
	msg, err := s.store.Chat().GetMessage(r.Context(), tenantID, roomID, r.PathValue("mid"))
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Message not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load message")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"message": msg})
}

// PATCH /api/v1/rooms/{id}/messages/{mid}
func (s *Server) handleChatEditMessage(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitWrites) {
		return
	}
	roomID := r.PathValue("id")
	msgID := r.PathValue("mid")

	if _, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID); !ok {
		return
	}
	var req editMessageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		s.writeError(w, http.StatusBadRequest, "Message body must be 1 to 16384 bytes")
		return
	}
	encoding, err := s.messageEncoding(w, req.Encoding, body)
	if err != nil {
		return
	}

	msg, err := s.store.Chat().EditMessage(r.Context(), tenantID, roomID, msgID, user.ID, body, encoding, req.ExpectedEditedAt)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Message not found")
		return
	}
	if errors.Is(err, store.ErrMessageChanged) {
		s.writeError(w, http.StatusConflict, "The message was edited meanwhile; reload it")
		return
	}
	if errors.Is(err, store.ErrForbidden) {
		s.writeError(w, http.StatusForbidden, "Only the message sender can edit it")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to edit message")
		return
	}

	s.publishStored(r.Context(), roomID, chat.Event{
		MembershipGen: msg.RoomMembershipGen,
		Type:          chat.EventMessageEdit,
		RoomID:        roomID,
		Seq:           msg.Seq,
		Data:          chat.MustMarshalData(msg),
	})
	s.writeJSON(w, http.StatusOK, map[string]any{"message": msg})
}

// DELETE /api/v1/rooms/{id}/messages/{mid}
func (s *Server) handleChatDeleteMessage(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitWrites) {
		return
	}
	roomID := r.PathValue("id")
	msgID := r.PathValue("mid")

	member, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID)
	if !ok {
		return
	}

	linkedAttachments, _ := s.store.Chat().ListMessageAttachments(r.Context(), tenantID, roomID, msgID)

	msg, err := s.store.Chat().DeleteMessage(r.Context(), tenantID, roomID, msgID, user.ID, isRoomModerator(member, user))
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Message not found")
		return
	}
	if errors.Is(err, store.ErrForbidden) {
		s.writeError(w, http.StatusForbidden, "Not allowed to delete this message")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to delete message")
		return
	}

	if s.blobs != nil {
		var queued []store.BlobRef
		for _, att := range linkedAttachments {
			if att.VersionID == "" {
				queued = append(queued, store.BlobRef{TenantID: att.TenantID, Key: att.BlobKey})
				continue
			}
			// Hides the file; the bucket keeps this version as the retained copy (§9.4).
			_ = s.blobs.Delete(att.TenantID, att.BlobKey)
		}
		s.eraseQueued(r.Context(), queued)
	}

	s.publishStored(r.Context(), roomID, chat.Event{
		MembershipGen: msg.RoomMembershipGen,
		Type:          chat.EventMessageDelete,
		RoomID:        roomID,
		Seq:           msg.Seq,
		Data: chat.MustMarshalData(map[string]any{
			"id":         msg.ID,
			"deleted_at": msg.DeletedAt,
		}),
	})
	s.writeJSON(w, http.StatusOK, map[string]any{"message": msg})
}

// PUT /api/v1/rooms/{id}/messages/{mid}/reactions/{emoji}
func (s *Server) handleChatAddReaction(w http.ResponseWriter, r *http.Request) {
	s.handleChatReaction(w, r, true)
}

// DELETE /api/v1/rooms/{id}/messages/{mid}/reactions/{emoji}
func (s *Server) handleChatRemoveReaction(w http.ResponseWriter, r *http.Request) {
	s.handleChatReaction(w, r, false)
}

func (s *Server) handleChatReaction(w http.ResponseWriter, r *http.Request, add bool) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitWrites) {
		return
	}
	roomID := r.PathValue("id")
	msgID := r.PathValue("mid")
	emoji := strings.TrimSpace(r.PathValue("emoji"))

	if emoji == "" || len(emoji) > maxEmojiLen {
		s.writeError(w, http.StatusBadRequest, "Invalid reaction emoji")
		return
	}
	member, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID)
	if !ok {
		return
	}

	var err error
	if add {
		err = s.store.Chat().AddReaction(r.Context(), tenantID, roomID, msgID, user.ID, emoji)
	} else {
		err = s.store.Chat().RemoveReaction(r.Context(), tenantID, roomID, msgID, user.ID, emoji)
	}
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Message not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to update reaction")
		return
	}

	s.publishStored(r.Context(), roomID, chat.Event{
		MembershipGen: member.RoomMembershipGen,
		Type:          chat.EventReactionSet,
		RoomID:        roomID,
		Data: chat.MustMarshalData(map[string]any{
			"message_id": msgID,
			"user_id":    user.ID,
			"emoji":      emoji,
			"added":      add,
		}),
	})
	s.writeJSON(w, http.StatusOK, map[string]any{
		"message_id": msgID,
		"emoji":      emoji,
		"added":      add,
	})
}

type readCursorRequest struct {
	Seq int64 `json:"seq"`
}

// POST /api/v1/rooms/{id}/read
func (s *Server) handleChatMarkRead(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")

	var req readCursorRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Seq < 0 {
		s.writeError(w, http.StatusBadRequest, "Invalid seq")
		return
	}

	cur, advanced, err := s.store.Chat().UpdateReadCursor(r.Context(), tenantID, roomID, user.ID, req.Seq)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Room not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to update read cursor")
		return
	}

	if advanced {
		_ = s.chatHub.PublishUser(r.Context(), user.ID, chat.Event{
			Type:   chat.EventReadSync,
			UserID: user.ID,
			Data:   chat.MustMarshalData(chat.ReadSyncPayload{RoomID: roomID, LastReadSeq: cur}),
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"room_id": roomID, "last_read_seq": cur})
}

// POST /api/v1/webhooks/in/{id}: incoming webhooks were removed so every room can be end-to-end
// encrypted (docs/superpowers/specs/2026-11-22-e2ee-design.md §8). It answers every sender alike,
// without looking the ID up, so it says nothing about which webhooks existed.
func (s *Server) handleChatIncomingWebhook(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusGone, map[string]string{
		"error": "Incoming webhooks were removed because rooms are end-to-end encrypted; post through a bot (Bots & Agents) instead",
		"code":  "gone",
	})
}

// writeCallRetirementPending refuses a call join while the caller's removal from the room is
// still retiring the call's old LiveKit room (chat.ErrCallRetirementPending).
func writeCallRetirementPending(w http.ResponseWriter, s *Server) {
	w.Header().Set("Retry-After", "10")
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "Ending a removed member's access to this call is still in progress; retry",
		"code":  "call_retirement_pending",
	})
}

// writeCallsNotServing answers a call operation this instance may not serve: it lost the
// database's single-instance lease and is shutting down (chat.ErrNotServing).
func writeCallsNotServing(w http.ResponseWriter, s *Server) {
	w.Header().Set("Retry-After", "10")
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "Calls are unavailable on this server right now; retry",
		"code":  "calls_unavailable",
	})
}
