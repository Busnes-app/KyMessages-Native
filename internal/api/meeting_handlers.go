package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

const (
	guestSessionCookieName    = "ky_guest_session"
	maxMeetingMembers         = 100
	maxMeetingGuests          = 100
	maxMeetingWindows         = 400
	maxMeetingAheadDays       = 90
	defaultAdHocMeetingWindow = 24 * time.Hour
	guestKnockRateLimit       = 10
	guestKnockRateWindow      = 15 * time.Minute
)

func channelGuestMeetingID(roomID string) string { return "chmtg_" + roomID }

func newGuestInviteKey() string { return "invite-" + uuid.NewString() }

// ---------------------------------------------------------------------
// KyCalendar Sync Endpoints: PUT /api/meetings/{id}, DELETE /api/meetings/{id}
// ---------------------------------------------------------------------

// KyCalendar meeting event types (contract B); each route verifies its own under the kycalendar
// pair secret, the one KyCalendar signs with.
const (
	meetingEventPut   = "kycalendar.meeting.put"
	meetingEventClose = "kycalendar.meeting.close"
	codeGuestsOff     = "guests_off"
	msgGuestsOff      = "People outside the organisation are not allowed to join meetings"
)

// PUT /api/meetings/{id}
func (s *Server) handleKyCalendarUpsertMeeting(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	meetingID := strings.TrimSpace(r.PathValue("id"))
	if meetingID == "" || len(meetingID) > 128 {
		s.writeError(w, http.StatusBadRequest, "Invalid meeting ID")
		return
	}
	body, ev, ok := s.verifySuite(w, r, s.kycal, meetingEventPut)
	if !ok {
		return
	}

	var req struct {
		ID         string   `json:"id"`
		Sub        string   `json:"sub"`
		Issuer     string   `json:"issuer"`
		Title      string   `json:"title"`
		MemberSubs []string `json:"member_subs"`
		Guests     []struct {
			Key string `json:"key"`
		} `json:"guests"`
		Windows []struct {
			Start string `json:"start"`
			End   string `json:"end"`
		} `json:"windows"`
	}
	// The path is not signed, so the body must name the same meeting.
	orgID, err := s.decodeSuiteBody(body, &req)
	if err != nil || req.ID != meetingID || !suiteText(req.Sub, 255) || !suiteText(req.Issuer, 512) {
		s.suiteRefusal(w, http.StatusBadRequest, "bad_body", "Invalid request")
		return
	}
	organizer, err := s.suiteUser(r.Context(), r, req.Sub, req.Issuer, orgID)
	if err != nil {
		s.forgetSuiteEvent(ev)
		s.suiteRefusal(w, http.StatusServiceUnavailable, "unavailable", "Try again later")
		return
	}
	if organizer == nil {
		s.auditFailure(r.Context(), "", r, "meeting.put", meetingID, "refused: no_user")
		s.suiteRefusal(w, http.StatusNotFound, "no_user", "account not found")
		return
	}
	tenantID := s.suiteTenant(orgID)
	if len(req.Guests) > 0 {
		allowed, err := s.isMeetingGuestsAllowed(r.Context(), tenantID)
		if err != nil {
			s.forgetSuiteEvent(ev)
			s.suiteRefusal(w, http.StatusServiceUnavailable, "unavailable", "Try again later")
			return
		}
		if !allowed {
			s.auditFailure(r.Context(), "", r, "meeting.refused", meetingID, auditFields(codeGuestsOff, "op", "put"))
			s.suiteRefusal(w, http.StatusUnprocessableEntity, codeGuestsOff, msgGuestsOff)
			return
		}
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Meeting"
	}
	if len(title) > maxRoomNameLen {
		title = title[:maxRoomNameLen]
	}
	if len(req.MemberSubs) > maxMeetingMembers {
		s.writeError(w, http.StatusBadRequest, "Too many meeting members (max 100)")
		return
	}
	if len(req.Guests) > maxMeetingGuests {
		s.writeError(w, http.StatusBadRequest, "Too many external guests (max 100)")
		return
	}
	if len(req.Windows) > maxMeetingWindows {
		s.writeError(w, http.StatusBadRequest, "Too many meeting windows (max 400)")
		return
	}

	now := time.Now().UTC()
	maxHorizon := now.Add(maxMeetingAheadDays * 24 * time.Hour)
	windows := make([]store.MeetingWindow, 0, len(req.Windows))
	for _, rw := range req.Windows {
		start, err1 := time.Parse(time.RFC3339, rw.Start)
		end, err2 := time.Parse(time.RFC3339, rw.End)
		if err1 != nil || err2 != nil || !end.After(start) {
			s.writeError(w, http.StatusBadRequest, "Invalid meeting window RFC3339 timestamps")
			return
		}
		if start.After(maxHorizon) {
			s.writeError(w, http.StatusBadRequest, "Meeting window exceeds 90-day horizon")
			return
		}
		windows = append(windows, store.MeetingWindow{
			MeetingID: meetingID,
			StartsAt:  start.UTC().UnixMilli(),
			EndsAt:    end.UTC().UnixMilli(),
		})
	}

	// Members are subjects under the organizer's issuer and org; one without an everyday
	// account here is skipped and reported, and a later PUT picks it up.
	memberIDs := []string{organizer.ID}
	skipped := []string{}
	for _, sub := range req.MemberSubs {
		u, err := s.suiteUser(r.Context(), r, sub, req.Issuer, orgID)
		if err != nil {
			s.forgetSuiteEvent(ev)
			s.suiteRefusal(w, http.StatusServiceUnavailable, "unavailable", "Try again later")
			return
		}
		if u == nil {
			skipped = append(skipped, sub)
		} else {
			memberIDs = append(memberIDs, u.ID)
		}
	}

	keepGuests := make(map[string]struct{}, len(req.Guests))
	newGuestTokens := make(map[string]store.MeetingGuest, len(req.Guests))
	rawGuestTokens := make(map[string]string, len(req.Guests))
	for _, g := range req.Guests {
		key := strings.TrimSpace(g.Key)
		if key == "" || len(key) > 128 {
			continue
		}
		keepGuests[key] = struct{}{}
		rawTok, err := chat.GenerateOpaqueToken()
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to mint guest token")
			return
		}
		rawGuestTokens[key] = rawTok
		newGuestTokens[key] = store.MeetingGuest{
			MeetingID: meetingID,
			GuestKey:  key,
			TokenHash: chat.HashMeetingToken(rawTok),
		}
	}

	res, err := s.store.Chat().UpsertMeeting(r.Context(), store.UpsertMeetingParams{
		ID:             meetingID,
		TenantID:       tenantID,
		OrganizerID:    organizer.ID,
		OrganizerSub:   req.Sub,
		Title:          title,
		MemberUserIDs:  memberIDs,
		Windows:        windows,
		NewGuestTokens: newGuestTokens,
		KeepGuestKeys:  keepGuests,
	})
	if errors.Is(err, store.ErrMeetingGuestsOff) {
		s.auditFailure(r.Context(), "", r, "meeting.refused", meetingID, auditFields(codeGuestsOff, "op", "put"))
		s.suiteRefusal(w, http.StatusUnprocessableEntity, codeGuestsOff, msgGuestsOff)
		return
	}
	if err != nil {
		s.forgetSuiteEvent(ev)
		s.writeError(w, http.StatusInternalServerError, "Failed to sync meeting")
		return
	}

	// Emit real-time room membership deltas for added/removed members.
	for _, uid := range res.AddedMemberIDs {
		_ = s.chatHub.PublishRoom(r.Context(), res.Room.ID, chat.Event{
			MembershipGen: res.Room.MembershipGen,
			Type:          chat.EventRoomMember,
			RoomID:        res.Room.ID,
			Data:          chat.MustMarshalData(chat.RoomMemberDelta{Action: "added", UserID: uid, Role: store.RoomRoleMember}),
		})
	}
	for _, uid := range res.RemovedMemberIDs {
		s.publishRoomMemberRemoved(r.Context(), res.Room.ID, uid, res.Room.MembershipGen)
	}
	// Evict any live guests whose invite keys were removed.
	for _, gk := range res.RevokedGuestKeys {
		s.lobby.RevokeGuestKey(r.Context(), res.Meeting.TenantID, meetingID, gk)
	}

	baseURL := strings.TrimRight(s.config.Server.AppURL, "/")
	guestURLs := make(map[string]string, len(res.IssuedGuestKeys))
	for _, gk := range res.IssuedGuestKeys {
		if tok := rawGuestTokens[gk]; tok != "" {
			guestURLs[gk] = baseURL + "/meet/" + tok
		}
	}

	s.writeJSON(w, http.StatusOK, map[string]any{
		"meeting_id":   res.Meeting.ID,
		"room_id":      res.Room.ID,
		"member_url":   baseURL + "/chat/" + res.Room.ID,
		"skipped_subs": skipped,
		"guest_urls":   guestURLs,
	})
}

// DELETE /api/meetings/{id}
func (s *Server) handleKyCalendarCloseMeeting(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	meetingID := strings.TrimSpace(r.PathValue("id"))
	if meetingID == "" {
		s.writeError(w, http.StatusBadRequest, "Invalid meeting ID")
		return
	}
	body, ev, ok := s.verifySuite(w, r, s.kycal, meetingEventClose)
	if !ok {
		return
	}
	var req struct {
		ID     string `json:"id"`
		Sub    string `json:"sub"`
		Issuer string `json:"issuer"`
	}
	orgID, err := s.decodeSuiteBody(body, &req)
	if err != nil || req.ID != meetingID {
		s.suiteRefusal(w, http.StatusBadRequest, "bad_body", "Invalid request")
		return
	}
	tenantID := s.suiteTenant(orgID)

	closed, err := s.store.Chat().CloseMeeting(r.Context(), tenantID, meetingID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeJSON(w, http.StatusOK, map[string]bool{"closed": true})
		return
	}
	if err != nil {
		s.forgetSuiteEvent(ev)
		s.writeError(w, http.StatusInternalServerError, "Failed to close meeting")
		return
	}

	for _, id := range closed.RevokedGuestIDs {
		_ = s.chatHub.RevokeUser(r.Context(), id)
	}
	s.lobby.RevokeMeeting(r.Context(), closed.RoomID)
	_ = s.chatHub.PublishRoom(r.Context(), closed.RoomID, chat.Event{
		Type:   chat.EventRoomClosed,
		RoomID: closed.RoomID,
		Data:   chat.MustMarshalData(map[string]any{"room_id": closed.RoomID, "meeting_id": closed.ID}),
	})
	if err := s.calls.DrainRoomCleanup(r.Context(), tenantID, closed.RoomID); err != nil {
		s.forgetSuiteEvent(ev)
		s.writeError(w, http.StatusServiceUnavailable, "Meeting media cleanup is pending; retry")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"closed": true})
}

// ---------------------------------------------------------------------
// Instant Native Meeting & Guest Invite Generation (Authenticated Users)
// ---------------------------------------------------------------------

// POST /api/v1/meetings — creates an instant meeting room + shareable external guest invite link.
func (s *Server) handleCreateInstantMeeting(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot create meetings")
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	allowed, err := s.isMeetingGuestsAllowed(r.Context(), tenantID)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to verify meeting policy")
		return
	}
	if !allowed {
		s.suiteRefusal(w, http.StatusUnprocessableEntity, codeGuestsOff, msgGuestsOff)
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitRooms) {
		return
	}
	var req struct {
		Title     string   `json:"title"`
		MemberIDs []string `json:"member_ids"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = displayNameFor(user) + "'s Meeting"
	}
	if len(title) > maxRoomNameLen {
		title = title[:maxRoomNameLen]
	}

	members := make([]string, 0, len(req.MemberIDs)+1)
	members = append(members, user.ID)
	for _, uid := range req.MemberIDs {
		uid = strings.TrimSpace(uid)
		if uid == "" || uid == user.ID {
			continue
		}
		if _, err := s.activeChatUser(r.Context(), tenantID, uid); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				s.writeError(w, http.StatusBadRequest, "Unknown member user_id")
				return
			}
			s.writeError(w, http.StatusInternalServerError, "Failed to validate member")
			return
		}
		members = append(members, uid)
	}

	meetingID := "mtg_" + uuid.Must(uuid.NewV7()).String()
	rawTok, err := chat.GenerateOpaqueToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to generate invite link")
		return
	}
	guestKey := newGuestInviteKey()
	now := time.Now().UTC()
	windowEnd := now.Add(defaultAdHocMeetingWindow)

	res, err := s.store.Chat().UpsertMeeting(r.Context(), store.UpsertMeetingParams{
		ID:            meetingID,
		TenantID:      tenantID,
		OrganizerID:   user.ID,
		OrganizerSub:  user.ID,
		Title:         title,
		MemberUserIDs: members,
		Windows: []store.MeetingWindow{{
			MeetingID: meetingID,
			StartsAt:  now.UnixMilli(),
			EndsAt:    windowEnd.UnixMilli(),
		}},
		NewGuestTokens: map[string]store.MeetingGuest{
			guestKey: {MeetingID: meetingID, GuestKey: guestKey, TokenHash: chat.HashMeetingToken(rawTok)},
		},
		KeepGuestKeys: map[string]struct{}{guestKey: {}},
	})
	if errors.Is(err, store.ErrMeetingGuestsOff) {
		s.suiteRefusal(w, http.StatusUnprocessableEntity, codeGuestsOff, msgGuestsOff)
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to create meeting")
		return
	}

	for _, uid := range res.AddedMemberIDs {
		role := store.RoomRoleMember
		if uid == user.ID {
			role = store.RoomRoleOwner
		}
		_ = s.chatHub.PublishRoom(r.Context(), res.Room.ID, chat.Event{
			Type:   chat.EventRoomMember,
			RoomID: res.Room.ID,
			Data:   chat.MustMarshalData(chat.RoomMemberDelta{Action: "added", UserID: uid, Role: role}),
		})
	}

	baseURL := strings.TrimRight(s.config.Server.AppURL, "/")
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"meeting":    res.Meeting,
		"room":       res.Room,
		"member_url": baseURL + "/chat/" + res.Room.ID,
		"guest_url":  baseURL + "/meet/" + rawTok,
		"guest_path": "/meet/" + rawTok,
		"guest_key":  guestKey,
		"expires_at": windowEnd.UnixMilli(),
	})
}

// POST /api/v1/rooms/{id}/meeting/guest-link — mints a fresh external guest invite link for a meeting room.
func (s *Server) handleCreateRoomGuestLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot create meeting links")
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
		s.suiteRefusal(w, http.StatusUnprocessableEntity, codeGuestsOff, msgGuestsOff)
		return
	}
	if !s.allowChatAction(w, user.ID, chatLimitGuestLinks) {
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
		s.writeError(w, http.StatusConflict, "Room is closed")
		return
	}

	meeting, _, err := s.store.Chat().GetMeetingByRoomID(r.Context(), tenantID, roomID)
	if errors.Is(err, store.ErrNotFound) {
		// Allow attaching a guest link to any non-DM channel by reusing one dedicated
		// ad-hoc guest meeting per channel with a bounded default window (D11: generic title).
		if room.Kind == store.RoomKindDM {
			s.writeError(w, http.StatusBadRequest, "External guest links are only available in channels and meeting rooms")
			return
		}
		// Drain first: during a media outage each retry would otherwise insert another link
		// before the post-rollover drain refuses, using up the active-link cap.
		var rooms []string // the guest meeting's room, once it has one
		if m, _, _, err := s.store.Chat().GetMeeting(r.Context(), tenantID, channelGuestMeetingID(roomID)); err == nil {
			rooms = append(rooms, m.RoomID)
		} else if !errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusInternalServerError, "Failed to load meeting")
			return
		}
		if !s.drainGuestMedia(w, r, tenantID, rooms...) {
			return
		}
		rawTok, err := chat.GenerateOpaqueToken()
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to generate guest token")
			return
		}
		meetingID := channelGuestMeetingID(roomID)
		guestKey := newGuestInviteKey()
		now := time.Now().UTC()
		windowEnd := now.Add(defaultAdHocMeetingWindow)
		res, err := s.store.Chat().EnsureChannelMeetingGuest(r.Context(), store.ChannelMeetingGuestParams{
			SourceRoomID: roomID,
			TenantID:     tenantID,
			MeetingID:    meetingID,
			OrganizerID:  user.ID,
			Title:        "Guest meeting", // D11: guests never see the channel's name
			Guest: store.MeetingGuest{
				TenantID:  tenantID,
				MeetingID: meetingID,
				GuestKey:  guestKey,
				TokenHash: chat.HashMeetingToken(rawTok),
			},
			Window: store.MeetingWindow{
				MeetingID: meetingID,
				StartsAt:  now.UnixMilli(),
				EndsAt:    windowEnd.UnixMilli(),
			},
			MaxActive: maxMeetingGuests,
			NowMs:     now.UnixMilli(),
		})
		if errors.Is(err, store.ErrMeetingGuestsOff) {
			s.suiteRefusal(w, http.StatusUnprocessableEntity, codeGuestsOff, msgGuestsOff)
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Channel not found")
			return
		}
		if errors.Is(err, store.ErrMeetingGuestLimitReached) {
			s.writeError(w, http.StatusConflict, "Too many active guest links for this meeting")
			return
		}
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to create guest meeting link")
			return
		}
		// Tells the creator's pages, and their sockets, about the room its guests knock in.
		if res.OrganizerRole != "" {
			_ = s.chatHub.PublishRoom(r.Context(), res.Room.ID, chat.Event{
				Type:   chat.EventRoomMember,
				RoomID: res.Room.ID,
				Data:   chat.MustMarshalData(chat.RoomMemberDelta{Action: "added", UserID: user.ID, Role: res.OrganizerRole}),
			})
		}
		for _, gid := range res.RevokedGuestIDs {
			_ = s.chatHub.RevokeUser(r.Context(), gid)
		}
		for _, gk := range res.RevokedGuestKeys {
			s.lobby.RevokeGuestKey(r.Context(), res.Meeting.TenantID, res.Meeting.ID, gk)
		}
		if !s.drainGuestMedia(w, r, tenantID, res.Room.ID) {
			return
		}
		baseURL := strings.TrimRight(s.config.Server.AppURL, "/")
		s.writeJSON(w, http.StatusCreated, map[string]any{
			"guest_url":  baseURL + "/meet/" + rawTok,
			"guest_path": "/meet/" + rawTok,
			"guest_key":  guestKey,
			"meeting_id": res.Meeting.ID,
			"room_id":    res.Room.ID,
			"expires_at": res.ExpiresAt,
		})
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load meeting")
		return
	}
	if meeting.ClosedAt != nil {
		s.writeError(w, http.StatusConflict, "Meeting is closed")
		return
	}

	if !s.drainGuestMedia(w, r, tenantID, meeting.RoomID) {
		return
	}
	rawTok, err := chat.GenerateOpaqueToken()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to generate guest token")
		return
	}
	guestKey := newGuestInviteKey()
	guest := &store.MeetingGuest{
		TenantID:  meeting.TenantID,
		MeetingID: meeting.ID,
		GuestKey:  guestKey,
		TokenHash: chat.HashMeetingToken(rawTok),
	}
	if err := s.store.Chat().CreateMeetingGuestCapped(r.Context(), guest, maxMeetingGuests, user.ID); err != nil {
		if errors.Is(err, store.ErrMeetingGuestsOff) {
			s.suiteRefusal(w, http.StatusUnprocessableEntity, codeGuestsOff, msgGuestsOff)
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			s.writeError(w, http.StatusNotFound, "Room not found")
			return
		}
		if errors.Is(err, store.ErrMeetingGuestLimitReached) {
			s.writeError(w, http.StatusConflict, "Too many active guest links for this meeting")
			return
		}
		if errors.Is(err, store.ErrMeetingExpired) {
			s.writeError(w, http.StatusConflict, "The meeting window has ended")
			return
		}
		if errors.Is(err, store.ErrRoomClosed) {
			s.writeError(w, http.StatusConflict, "Meeting is closed")
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Failed to save guest invite")
		return
	}
	baseURL := strings.TrimRight(s.config.Server.AppURL, "/")
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"guest_url":  baseURL + "/meet/" + rawTok,
		"guest_path": "/meet/" + rawTok,
		"guest_key":  guestKey,
		"meeting_id": meeting.ID,
		"room_id":    meeting.RoomID,
	})
}

// drainGuestMedia retries durable media cleanup left by earlier guest revocations in roomIDs.
// Every link issuance calls it, so none returns while an old guest's media there lives on.
func (s *Server) drainGuestMedia(w http.ResponseWriter, r *http.Request, tenantID string, roomIDs ...string) bool {
	if err := s.calls.DrainRoomCleanup(r.Context(), tenantID, roomIDs...); err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Guest media cleanup is pending; retry")
		return false
	}
	return true
}

func (s *Server) resolveRoomMeeting(r *http.Request, tenantID, roomID string) (*store.Meeting, []store.MeetingWindow, []store.MeetingGuest, error) {
	ctx := r.Context()
	if m, _, err := s.store.Chat().GetMeetingByRoomID(ctx, tenantID, roomID); err == nil {
		return s.store.Chat().GetMeeting(ctx, tenantID, m.ID)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, nil, nil, err
	}
	return s.store.Chat().GetMeeting(ctx, tenantID, channelGuestMeetingID(roomID))
}

func canManageRoomMeeting(member *store.RoomMember, user *store.User, meeting *store.Meeting) bool {
	if isRoomModerator(member, user) {
		return true
	}
	if user == nil || meeting == nil || meeting.OrganizerSub == "" {
		return false
	}
	if meeting.OrganizerSub == user.ID {
		return true
	}
	return user.SSOSubject != "" && meeting.OrganizerSub == user.SSOSubject
}

// GET /api/v1/rooms/{id}/meeting/guest-links — lists a room's meeting guest links (without tokens).
func (s *Server) handleListRoomGuestLinks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot manage meeting links")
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
	meeting, windows, guests, err := s.resolveRoomMeeting(r, tenantID, roomID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Meeting not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load meeting")
		return
	}
	if !canManageRoomMeeting(member, user, meeting) {
		s.writeError(w, http.StatusForbidden, "Room moderator or meeting organizer role required")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"meeting_id":  meeting.ID,
		"room_id":     meeting.RoomID,
		"closed_at":   meeting.ClosedAt,
		"windows":     windows,
		"guest_links": guests,
	})
}

// DELETE /api/v1/rooms/{id}/meeting/guest-links/{key} — revokes one guest invite link and evicts its live guest session.
func (s *Server) handleRevokeRoomGuestLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot revoke meeting links")
		return
	}
	tenantID, ok := s.requireUserTenant(w, r, user)
	if !ok {
		return
	}
	roomID := r.PathValue("id")
	guestKey := strings.TrimSpace(r.PathValue("key"))
	if guestKey == "" || len(guestKey) > 128 {
		s.writeError(w, http.StatusBadRequest, "Invalid guest link key")
		return
	}
	member, ok := s.requireRoomMember(w, r, tenantID, roomID, user.ID)
	if !ok {
		return
	}
	meeting, _, _, err := s.resolveRoomMeeting(r, tenantID, roomID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Meeting not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load meeting")
		return
	}
	if !canManageRoomMeeting(member, user, meeting) {
		s.writeError(w, http.StatusForbidden, "Room moderator or meeting organizer role required")
		return
	}
	revokedGuestIDs, err := s.store.Chat().RevokeMeetingGuest(r.Context(), tenantID, meeting.ID, guestKey, store.MeetingActor{RoomID: roomID, UserID: user.ID})
	if errors.Is(err, store.ErrNotRoomModerator) {
		s.writeError(w, http.StatusForbidden, "Room moderator or meeting organizer role required")
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Guest link not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to revoke guest link")
		return
	}
	for _, gid := range revokedGuestIDs {
		_ = s.chatHub.RevokeUser(r.Context(), gid)
	}
	s.lobby.RevokeGuestKey(r.Context(), meeting.TenantID, meeting.ID, guestKey)
	if err := s.calls.DrainRoomCleanup(r.Context(), tenantID, meeting.RoomID); err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Guest media cleanup is pending; retry")
		return
	}
	s.audit(r.Context(), user.ID, r, "meeting.guest_link_revoked", meeting.ID, "")
	s.writeJSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

// DELETE /api/v1/rooms/{id}/meeting/guest-link — revokes all active guest invite links for the room's meeting.
func (s *Server) handleRevokeAllRoomGuestLinks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot revoke meeting links")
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
	meeting, _, _, err := s.resolveRoomMeeting(r, tenantID, roomID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Meeting not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load meeting")
		return
	}
	if !canManageRoomMeeting(member, user, meeting) {
		s.writeError(w, http.StatusForbidden, "Room moderator or meeting organizer role required")
		return
	}
	revokedKeys, revokedGuestIDs, err := s.store.Chat().RevokeAllMeetingGuests(r.Context(), tenantID, meeting.ID, store.MeetingActor{RoomID: roomID, UserID: user.ID})
	if errors.Is(err, store.ErrNotRoomModerator) {
		s.writeError(w, http.StatusForbidden, "Room moderator or meeting organizer role required")
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Meeting not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to revoke guest links")
		return
	}
	for _, gid := range revokedGuestIDs {
		_ = s.chatHub.RevokeUser(r.Context(), gid)
	}
	for _, gk := range revokedKeys {
		s.lobby.RevokeGuestKey(r.Context(), meeting.TenantID, meeting.ID, gk)
	}
	if err := s.calls.DrainRoomCleanup(r.Context(), tenantID, meeting.RoomID); err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Guest media cleanup is pending; retry")
		return
	}
	s.audit(r.Context(), user.ID, r, "meeting.guest_link_revoked", meeting.ID, "")
	s.writeJSON(w, http.StatusOK, map[string]any{"revoked": len(revokedKeys)})
}

// POST /api/v1/rooms/{id}/meeting/close — closes the room's meeting, revoking all guest links and evicting live guests.
func (s *Server) handleCloseRoomMeeting(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(w, r)
	if !ok {
		return
	}
	if user.Role == "bot" {
		s.writeError(w, http.StatusForbidden, "Bot accounts cannot close meetings")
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
	meeting, _, _, err := s.resolveRoomMeeting(r, tenantID, roomID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Meeting not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load meeting")
		return
	}
	if !canManageRoomMeeting(member, user, meeting) {
		s.writeError(w, http.StatusForbidden, "Room moderator or meeting organizer role required")
		return
	}
	closed, err := s.store.Chat().CloseMeetingAs(r.Context(), tenantID, meeting.ID, store.MeetingActor{RoomID: roomID, UserID: user.ID})
	if errors.Is(err, store.ErrNotRoomModerator) {
		s.writeError(w, http.StatusForbidden, "Room moderator or meeting organizer role required")
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Meeting not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to close meeting")
		return
	}
	for _, gid := range closed.RevokedGuestIDs {
		_ = s.chatHub.RevokeUser(r.Context(), gid)
	}
	s.lobby.RevokeMeeting(r.Context(), closed.RoomID)
	_ = s.chatHub.PublishRoom(r.Context(), closed.RoomID, chat.Event{
		Type:   chat.EventRoomClosed,
		RoomID: closed.RoomID,
		Data:   chat.MustMarshalData(map[string]any{"room_id": closed.RoomID, "meeting_id": closed.ID}),
	})
	if err := s.calls.DrainRoomCleanup(r.Context(), tenantID, closed.RoomID); err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Meeting media cleanup is pending; retry")
		return
	}
	s.audit(r.Context(), user.ID, r, "meeting.closed", closed.ID, "")
	s.writeJSON(w, http.StatusOK, map[string]bool{"closed": true})
}

// ---------------------------------------------------------------------
// External Guest Waiting Room & Confined Meeting API (/api/meet/{token}...)
// ---------------------------------------------------------------------

func (s *Server) lookupGuestToken(r *http.Request) (*store.MeetingGuest, *store.Meeting, []store.MeetingWindow, error) {
	rawTok := strings.TrimSpace(r.PathValue("token"))
	if len(rawTok) < 16 || len(rawTok) > 128 {
		return nil, nil, nil, store.ErrNotFound
	}
	guest, meeting, windows, err := s.store.Chat().GetMeetingGuestByTokenHash(r.Context(), chat.HashMeetingToken(rawTok))
	if err != nil {
		return nil, nil, nil, err
	}
	allowed, err := s.isMeetingGuestsAllowed(r.Context(), meeting.TenantID)
	if err != nil {
		return nil, nil, nil, err
	}
	if !allowed {
		return nil, nil, nil, store.ErrNotFound
	}
	return guest, meeting, windows, nil
}

func (s *Server) authenticateGuestRequest(w http.ResponseWriter, r *http.Request, requireAdmitted bool) (*chat.GuestSession, *store.Meeting, bool) {
	guestRow, meeting, windows, err := s.lookupGuestToken(r)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusInternalServerError, "Failed to verify meeting link")
		return nil, nil, false
	}
	if errors.Is(err, store.ErrNotFound) || guestRow.RevokedAt != nil || meeting.ClosedAt != nil {
		s.writeError(w, http.StatusNotFound, "Meeting link is invalid or has ended")
		return nil, nil, false
	}
	if !chat.IsWithinMeetingWindows(time.Now().UTC(), windows) {
		s.writeError(w, http.StatusForbidden, "This meeting is outside its scheduled time window")
		return nil, nil, false
	}

	if room := r.PathValue("id"); room != "" && room != meeting.RoomID {
		s.writeError(w, http.StatusNotFound, "Meeting link is invalid or has ended")
		return nil, nil, false
	}
	secret := strings.TrimSpace(r.Header.Get("X-Guest-Session"))
	if secret == "" {
		if c, err := r.Cookie(guestSessionCookieName); err == nil {
			secret = c.Value
		}
	}
	sess, err := s.lobby.SessionBySecret(secret)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusInternalServerError, "Failed to verify guest session")
		return nil, nil, false
	}
	if err != nil || sess.TenantID != meeting.TenantID || sess.MeetingID != meeting.ID || subtle.ConstantTimeCompare([]byte(sess.GuestKey), []byte(guestRow.GuestKey)) != 1 {
		s.writeError(w, http.StatusUnauthorized, "Guest session expired — please knock again")
		return nil, nil, false
	}
	if requireAdmitted && sess.Status != "admitted" {
		s.writeError(w, http.StatusForbidden, "Waiting for a meeting participant to admit you")
		return nil, nil, false
	}
	return sess, meeting, true
}

// GET /api/meet/{token}
func (s *Server) handleGuestMeetInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.allowClientAttempt("meet_info", r, 60, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many requests")
		return
	}
	guestRow, meeting, windows, err := s.lookupGuestToken(r)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusInternalServerError, "Failed to look up meeting")
		return
	}
	if errors.Is(err, store.ErrNotFound) || guestRow.RevokedAt != nil {
		s.writeError(w, http.StatusNotFound, "Meeting link is invalid or revoked")
		return
	}

	inWindow := meeting.ClosedAt == nil && chat.IsWithinMeetingWindows(time.Now().UTC(), windows)
	resp := map[string]any{
		"meeting_title": meeting.Title,
		"closed":        meeting.ClosedAt != nil,
		"in_window":     inWindow,
		"pow_required":  s.config.Captcha.Provider == "pow",
		"sfu_available": s.calls.SFUAvailable(),
	}
	if s.config.Tenancy.IsMultiTenant() {
		resp["call_room_id"] = meeting.RoomID
	}
	// If guest already has a valid session cookie for this link, report their current status.
	if c, err := r.Cookie(guestSessionCookieName); err == nil {
		sess, err := s.lobby.SessionBySecret(c.Value)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			// Not "no session": a waiting guest's page would take that for a refusal.
			s.writeError(w, http.StatusInternalServerError, "Failed to look up guest session")
			return
		}
		if err == nil && sess.TenantID == meeting.TenantID && sess.MeetingID == meeting.ID && sess.GuestKey == guestRow.GuestKey {
			resp["session"] = map[string]any{
				"guest_id":     sess.GuestID,
				"display_name": sess.DisplayName,
				"status":       sess.Status,
				"room_id":      sess.RoomID,
			}
		}
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// POST /api/meet/{token}/knock
func (s *Server) handleGuestMeetKnock(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !jsonRequest(r) {
		s.writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	if !s.allowClientAttempt("meet_knock", r, guestKnockRateLimit, guestKnockRateWindow) {
		s.writeError(w, http.StatusTooManyRequests, "Too many knock attempts; try again later")
		return
	}

	guestRow, meeting, windows, err := s.lookupGuestToken(r)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusInternalServerError, "Failed to look up meeting")
		return
	}
	if errors.Is(err, store.ErrNotFound) || guestRow.RevokedAt != nil {
		s.writeError(w, http.StatusNotFound, "Meeting link is invalid or revoked")
		return
	}

	var req struct {
		DisplayName  string `json:"display_name"`
		CaptchaToken string `json:"captcha_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if s.config.Captcha.Provider == "pow" && !s.pow.Spend(req.CaptchaToken, s.config.Security.SessionSecret) {
		s.writeError(w, http.StatusForbidden, "Proof-of-work verification failed")
		return
	}

	sess, err := s.lobby.Knock(r.Context(), guestRow, meeting, windows, req.DisplayName)
	switch {
	case errors.Is(err, chat.ErrMeetingClosed), errors.Is(err, chat.ErrGuestTokenRevoked):
		s.writeError(w, http.StatusGone, "This meeting has ended")
		return
	case errors.Is(err, chat.ErrMeetingNotInWindow):
		s.writeError(w, http.StatusForbidden, "This meeting is not currently open")
		return
	case err != nil:
		s.writeError(w, http.StatusInternalServerError, "Failed to enter waiting room")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     guestSessionCookieName,
		Value:    sess.SessionSecret,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   4 * 60 * 60,
	})
	s.writeJSON(w, http.StatusOK, map[string]any{
		"guest_id":      sess.GuestID,
		"display_name":  sess.DisplayName,
		"status":        sess.Status,
		"meeting_title": meeting.Title,
		"room_id":       meeting.RoomID,
	})
}

// GET /api/meet/{token}/ws — confined WebSocket for waiting or admitted meeting guest.
func (s *Server) handleGuestMeetWS(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin != "" {
		if !sameOrigin(origin, s.config.Server.AppURL) {
			s.writeError(w, http.StatusForbidden, "Origin not allowed")
			return
		}
	} else if _, err := r.Cookie(guestSessionCookieName); err == nil && r.Header.Get("X-Guest-Session") == "" {
		s.writeError(w, http.StatusForbidden, "Origin header required for cookie WebSocket upgrade")
		return
	}

	roomCall := r.PathValue("id") != ""
	sess, meeting, ok := s.authenticateGuestRequest(w, r, roomCall)
	if !ok {
		return
	}
	if roomCall && !s.requireCallOwner(w, r, meeting.TenantID, meeting.RoomID) {
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin strictly checked above against AppURL.
	})
	if err != nil {
		return
	}

	s.lobby.MarkConnected(sess.GuestID)
	var rooms []string
	if sess.Status == "admitted" {
		rooms = []string{meeting.RoomID}
	}
	if roomCall {
		s.chatHub.ServeGuestRoomCallConn(r.Context(), conn, meeting.TenantID, sess.GuestID, meeting.RoomID)
	} else {
		s.chatHub.ServeGuestConn(r.Context(), conn, meeting.TenantID, sess.GuestID, rooms)
	}
}

// POST /api/meet/{token}/call/join
func (s *Server) handleGuestCallJoin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess, meeting, ok := s.authenticateGuestRequest(w, r, true)
	if !ok {
		return
	}
	if s.config.Tenancy.IsMultiTenant() {
		if r.PathValue("id") != meeting.RoomID {
			s.writeError(w, http.StatusNotFound, "Call room route required")
			return
		}
		if !s.requireCallOwner(w, r, meeting.TenantID, meeting.RoomID) {
			return
		}
	}

	var body struct {
		Audio       *bool           `json:"audio"`
		Video       bool            `json:"video"`
		ScreenShare bool            `json:"screen_share"`
		ProtectIP   bool            `json:"protect_ip"`
		ECDHPubJWK  json.RawMessage `json:"ecdh_pub_jwk"`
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
	resp, err := s.calls.Join(r.Context(), chat.JoinCallRequest{
		TenantID:    meeting.TenantID,
		RoomID:      meeting.RoomID,
		UserID:      sess.GuestID,
		DisplayName: sess.DisplayName + " (Guest)",
		IsGuest:     true,
		Audio:       audio,
		Video:       body.Video,
		ScreenShare: body.ScreenShare,
		ProtectIP:   body.ProtectIP,
		ECDHPubJWK:  body.ECDHPubJWK,
	})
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
	if errors.Is(err, chat.ErrTenantInactive) {
		s.writeError(w, http.StatusForbidden, "Meeting is not available")
		return
	}
	if errors.Is(err, chat.ErrCallFull) {
		s.writeCallFull(w)
		return
	}
	if noSFU(err) {
		s.writeNoSFU(w, "Guests can't join this call right now. Please ask the person who invited you.")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to join meeting call")
		return
	}
	if s.config.Tenancy.IsMultiTenant() {
		resp.CallWSPath = "/api/v1/rooms/" + url.PathEscape(meeting.RoomID) + "/calls/guest/" + url.PathEscape(r.PathValue("token")) + "/ws"
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// POST /api/meet/{token}/call/leave
func (s *Server) handleGuestCallLeave(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess, meeting, ok := s.authenticateGuestRequest(w, r, false)
	if !ok {
		return
	}
	if s.config.Tenancy.IsMultiTenant() {
		if r.PathValue("id") != meeting.RoomID {
			s.writeError(w, http.StatusNotFound, "Call room route required")
			return
		}
		if !s.requireCallOwner(w, r, meeting.TenantID, meeting.RoomID) {
			return
		}
	}

	if err := s.callLeave(r)(r.Context(), meeting.RoomID, sess.GuestID); err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Call departure cleanup is pending; retry")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"left": true})
}

// GET /api/meet/{token}/messages
func (s *Server) handleGuestListMessages(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess, meeting, ok := s.authenticateGuestRequest(w, r, true)
	if !ok {
		return
	}
	q := store.MessagePageQuery{
		TenantID: meeting.TenantID,
		RoomID:   meeting.RoomID,
		AfterSeq: sess.AdmittedAfterSeq,
		Limit:    50,
	}
	if v := r.URL.Query().Get("after_seq"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > q.AfterSeq {
			q.AfterSeq = n
		}
	}
	msgs, hasMore, err := s.store.Chat().ListMessages(r.Context(), q)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to load meeting chat")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"messages": msgs,
		"has_more": hasMore,
	})
}

// POST /api/meet/{token}/messages
// Hosted (multi mode), guest chat is off (owner D6): rooms are end-to-end encrypted and guests
// hold no room key until E6 PR 2, so a guest's text would sit on Krotri's servers as plaintext.
// Admission is still checked first, so the refusal tells an unadmitted caller nothing.
// Self-hosted (single mode) is unchanged.
func (s *Server) handleGuestSendMessage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess, meeting, ok := s.authenticateGuestRequest(w, r, true)
	if !ok {
		return
	}
	if s.config.Tenancy.IsMultiTenant() {
		s.writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "Meeting chat is end-to-end encrypted, so guests can't send messages yet",
			"code":  CodeE2EERequired,
		})
		return
	}
	var req struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	body := strings.TrimSpace(req.Body)
	if body == "" || len(body) > maxMessageBodyLen {
		s.writeError(w, http.StatusBadRequest, "Message body is required and must be <= 16 KiB")
		return
	}
	msg, created, err := s.store.Chat().CreateMessage(r.Context(), store.CreateMessageParams{
		TenantID:        meeting.TenantID,
		RoomID:          meeting.RoomID,
		SenderID:        sess.GuestID,
		SenderName:      sess.DisplayName + " (Guest)",
		Encoding:        store.MessageEncodingPlainV1,
		Body:            body,
		SkipMemberCheck: true, // Guest admission was just verified strictly for this one meeting room
	})
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to send message")
		return
	}
	if created {
		s.publishStored(r.Context(), meeting.RoomID, chat.Event{
			MembershipGen: msg.RoomMembershipGen,
			Type:          chat.EventMessageNew,
			RoomID:        meeting.RoomID,
			Seq:           msg.Seq,
			Data:          chat.MustMarshalData(msg),
		})
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"message": msg})
}
