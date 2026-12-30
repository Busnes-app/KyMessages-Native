package chat

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

const (
	// DefaultGuestLeaveGrace is how long a disconnected admitted guest has before
	// leaving means waiting in the lobby again (per meeting rooms spec).
	DefaultGuestLeaveGrace = 20 * time.Second
	// WindowEarlyGrace lets guests enter the lobby slightly before a scheduled start.
	WindowEarlyGrace = store.MeetingWindowGrace
	// WindowLateGrace prevents abrupt cutoffs right on the top of the hour.
	WindowLateGrace = store.MeetingWindowGrace
)

var (
	ErrGuestNotFound      = errors.New("guest session not found")
	ErrGuestNotAdmitted   = errors.New("guest has not been admitted")
	ErrMeetingClosed      = errors.New("meeting is closed")
	ErrMeetingNotInWindow = errors.New("meeting is outside its scheduled window")
	ErrGuestTokenRevoked  = errors.New("guest invite link has been revoked")
)

// GuestSession tracks one external meeting guest's lobby/room admission state.
type GuestSession struct {
	SessionSecret    string `json:"-"`
	GuestID          string `json:"guest_id"`
	MeetingID        string `json:"meeting_id"`
	TenantID         string `json:"tenant_id"`
	RoomID           string `json:"room_id"`
	GuestKey         string `json:"guest_key"`
	DisplayName      string `json:"display_name"`
	Status           string `json:"status"` // "waiting", "admitted", "denied"
	KnockedAt        int64  `json:"knocked_at"`
	DecidedBy        string `json:"decided_by,omitempty"`
	AdmittedAfterSeq int64  `json:"-"`
	inviteHash       string
	leaveTimer       *time.Timer
	leaveGen         uint64 // the running leave timer's number (LobbyManager.leaveSeq), 0 for none
}

// LobbyManager manages external meeting guest waiting rooms, admission, and confined sessions.
type LobbyManager struct {
	hub        *Hub
	calls      *CallManager
	leaveGrace time.Duration
	now        func() time.Time
	afterFunc  func(time.Duration, func()) *time.Timer

	mu           sync.Mutex
	leaveSeq     uint64                              // numbers each leave timer started (armLeaveLocked)
	bySecret     map[string]*GuestSession            // sessionSecret -> session
	byGuestID    map[string]*GuestSession            // guestID -> session
	byRoom       map[string]map[string]*GuestSession // roomID -> guestID -> session
	byMeetingKey map[string]string                   // inviteKey -> guestID (1 live session per token)

	// db, set by UseShared in multi mode, holds every session instead of the maps above;
	// timers then holds only this replica's leave timers (meetings_shared.go).
	db      *store.GuestSessionStore
	timers  map[string]*time.Timer
	live    map[string]struct{} // guests with a socket on this replica
	beating bool                // heartbeat goroutine running

	// Guests whose last socket closed because the server could not answer (lobby_hold.go).
	available func(ctx context.Context) bool
	held      map[string]struct{}
	holdTimer *time.Timer
}

// inviteKey names one invite: its org, meeting and guest key. Orgs share no meeting IDs.
func inviteKey(tenantID, meetingID, guestKey string) string {
	return tenantID + "|" + meetingID + "|" + guestKey
}

// NewLobbyManager constructs a LobbyManager wired to Hub and CallManager.
func NewLobbyManager(hub *Hub, calls *CallManager) *LobbyManager {
	return &LobbyManager{
		hub:          hub,
		calls:        calls,
		leaveGrace:   DefaultGuestLeaveGrace,
		now:          time.Now,
		afterFunc:    time.AfterFunc,
		bySecret:     make(map[string]*GuestSession),
		byGuestID:    make(map[string]*GuestSession),
		byRoom:       make(map[string]map[string]*GuestSession),
		byMeetingKey: make(map[string]string),
	}
}

// SetLeaveGrace overrides the 20s leave-means-wait-again grace period (useful for tests).
func (l *LobbyManager) SetLeaveGrace(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leaveGrace = d
}

// HashMeetingToken computes the SHA-256 hex digest stored in meeting_guests.token_hash.
func HashMeetingToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// GenerateOpaqueToken generates a 32-byte URL-safe random token for guest links or guest sessions.
func GenerateOpaqueToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// IsWithinMeetingWindows reports whether now falls within any scheduled window (with grace),
// or returns true when a meeting has no scheduled windows (ad-hoc meeting).
func IsWithinMeetingWindows(now time.Time, windows []store.MeetingWindow) bool {
	if len(windows) == 0 {
		return true
	}
	ms := now.UTC().UnixMilli()
	early := WindowEarlyGrace.Milliseconds()
	late := WindowLateGrace.Milliseconds()
	for _, w := range windows {
		if ms >= w.StartsAt-early && ms <= w.EndsAt+late {
			return true
		}
	}
	return false
}

// Knock registers a guest in the meeting's waiting room and notifies internal members.
// Enforces 1 live session per guest invite token: knocking again replaces any older session.
func (l *LobbyManager) Knock(ctx context.Context, guest *store.MeetingGuest, meeting *store.Meeting, windows []store.MeetingWindow, displayName string) (*GuestSession, error) {
	if meeting.ClosedAt != nil {
		return nil, ErrMeetingClosed
	}
	if guest.RevokedAt != nil {
		return nil, ErrGuestTokenRevoked
	}
	if !IsWithinMeetingWindows(l.now(), windows) {
		return nil, ErrMeetingNotInWindow
	}

	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = "Guest"
	}
	if len(displayName) > 64 {
		displayName = displayName[:64]
	}

	secret, err := GenerateOpaqueToken()
	if err != nil {
		return nil, err
	}
	guestID := "guest_" + uuid.Must(uuid.NewV7()).String()
	nowMs := l.now().UTC().UnixMilli()
	if l.db != nil {
		sess, err := l.knockShared(ctx, meeting, guest.GuestKey, guest.TokenHash, displayName, secret, guestID, nowMs)
		if err != nil {
			return nil, err
		}
		l.publishKnock(ctx, meeting, guestID, displayName, nowMs)
		return sess, nil
	}
	mk := inviteKey(meeting.TenantID, meeting.ID, guest.GuestKey)

	var evictedGuestID string
	var evictedRoomID string

	l.mu.Lock()
	if oldID, exists := l.byMeetingKey[mk]; exists {
		if old := l.byGuestID[oldID]; old != nil {
			evictedGuestID = old.GuestID
			evictedRoomID = old.RoomID
			l.deleteSessionLocked(old)
		}
	}

	sess := &GuestSession{
		SessionSecret: secret,
		GuestID:       guestID,
		MeetingID:     meeting.ID,
		TenantID:      meeting.TenantID,
		RoomID:        meeting.RoomID,
		GuestKey:      guest.GuestKey,
		inviteHash:    guest.TokenHash,
		DisplayName:   displayName,
		Status:        "waiting",
		KnockedAt:     nowMs,
	}
	l.bySecret[secret] = sess
	l.byGuestID[guestID] = sess
	if l.byRoom[meeting.RoomID] == nil {
		l.byRoom[meeting.RoomID] = make(map[string]*GuestSession)
	}
	l.byRoom[meeting.RoomID][guestID] = sess
	l.byMeetingKey[mk] = guestID
	sessCopy := *sess
	l.mu.Unlock()

	if evictedGuestID != "" {
		l.evictLiveGuest(ctx, evictedRoomID, evictedGuestID)
	}

	l.publishKnock(ctx, meeting, guestID, displayName, nowMs)
	return &sessCopy, nil
}

func (l *LobbyManager) publishKnock(ctx context.Context, meeting *store.Meeting, guestID, displayName string, nowMs int64) {
	if l.hub != nil {
		_ = l.hub.PublishRoom(ctx, meeting.RoomID, Event{
			Type:   EventLobbyKnock,
			RoomID: meeting.RoomID,
			Data: MustMarshalData(LobbyKnockPayload{
				MeetingID:   meeting.ID,
				RoomID:      meeting.RoomID,
				GuestID:     guestID,
				DisplayName: displayName,
				KnockedAt:   nowMs,
				Status:      "waiting",
			}),
		})
	}
}

// SessionBySecret resolves an active guest session from its bearer/cookie secret:
// store.ErrNotFound when there is none, any other error when the lookup failed.
func (l *LobbyManager) SessionBySecret(secret string) (*GuestSession, error) {
	if secret == "" {
		return nil, store.ErrNotFound
	}
	if l.db != nil {
		return l.bySecretShared(secret)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.bySecret[secret]
	if s == nil {
		return nil, store.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

// ListWaiting returns all currently waiting (and admitted) guests for roomID.
func (l *LobbyManager) ListWaiting(roomID string) []LobbyKnockPayload {
	if l.db != nil {
		return l.listShared(roomID)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.byRoom[roomID]
	out := make([]LobbyKnockPayload, 0, len(m))
	for _, s := range m {
		if s.Status == "waiting" || s.Status == "admitted" {
			out = append(out, LobbyKnockPayload{
				MeetingID:   s.MeetingID,
				RoomID:      s.RoomID,
				GuestID:     s.GuestID,
				DisplayName: s.DisplayName,
				KnockedAt:   s.KnockedAt,
				Status:      s.Status,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].KnockedAt < out[j].KnockedAt
	})
	return out
}

// Decide admits or denies a waiting guest in roomID.
func (l *LobbyManager) Decide(ctx context.Context, roomID, guestID, actorID string, admit bool) (*GuestSession, error) {
	return l.DecideFenced(ctx, roomID, guestID, actorID, admit, nil)
}

// DecideFenced admits or denies a waiting guest in roomID. In single mode fence, when set, runs the
// decision under the room's lock and passes the room's last message, above which the guest reads
// from their first admission on. The notices go out after it: they read the database, which the
// lock keeps from them. (Multi mode does both in GuestSessionStore.Admit.)
func (l *LobbyManager) DecideFenced(ctx context.Context, roomID, guestID, actorID string, admit bool, fence func(decide func(lastSeq int64) error) error) (*GuestSession, error) {
	if l.db != nil {
		return l.decideShared(ctx, roomID, guestID, actorID, admit)
	}
	decision := "denied"
	if admit {
		decision = "admitted"
	}
	var cp GuestSession
	decide := func(lastSeq int64) error {
		l.mu.Lock()
		s := l.byGuestID[guestID]
		if s == nil || s.RoomID != roomID {
			l.mu.Unlock()
			return ErrGuestNotFound
		}
		if admit && s.Status != "admitted" {
			s.AdmittedAfterSeq = lastSeq
		}
		s.Status = decision
		s.DecidedBy = actorID
		if !admit {
			l.deleteSessionLocked(s)
		}
		cp = *s
		l.mu.Unlock()
		if admit && l.hub != nil {
			// Confined guest socket now receives events for this single meeting room only.
			l.hub.SubscribeUserToRoom(guestID, roomID)
		}
		return nil
	}
	var err error
	if fence != nil {
		err = fence(decide)
	} else {
		err = decide(0)
	}
	if err != nil {
		return nil, err
	}

	if l.hub != nil {
		// Notify room members so the lobby badge updates across all host tabs.
		_ = l.hub.PublishRoom(ctx, roomID, Event{
			Type:   EventLobbyKnock,
			RoomID: roomID,
			Data: MustMarshalData(LobbyKnockPayload{
				MeetingID:   cp.MeetingID,
				RoomID:      roomID,
				GuestID:     guestID,
				DisplayName: cp.DisplayName,
				KnockedAt:   cp.KnockedAt,
				Status:      decision,
			}),
		})
		// Deliver decision directly to the waiting guest.
		ev := Event{
			Type:   EventLobbyDecision,
			RoomID: roomID,
			UserID: guestID,
			Data: MustMarshalData(LobbyDecisionPayload{
				MeetingID: cp.MeetingID,
				RoomID:    roomID,
				GuestID:   guestID,
				Decision:  decision,
				DecidedBy: actorID,
			}),
		}
		if !l.hub.SendToUserLocal(guestID, ev) {
			_ = l.hub.PublishUser(ctx, guestID, ev)
		}
		if !admit {
			_ = l.hub.RevokeUser(ctx, guestID)
		}
	}
	return &cp, nil
}

// MarkConnected cancels any pending 20s leave timer if the guest reconnected in time.
func (l *LobbyManager) MarkConnected(guestID string) {
	if l.db != nil {
		l.markConnectedShared(guestID)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.held, guestID)
	if s := l.byGuestID[guestID]; s != nil {
		l.stopLeaveLocked(s)
	}
}

// HandleDisconnect starts the 20s leave-means-wait-again grace timer when a guest disconnects.
func (l *LobbyManager) HandleDisconnect(guestID string, remainingConns int) {
	if remainingConns > 0 {
		return
	}
	if l.db != nil {
		l.disconnectShared(guestID)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.byGuestID[guestID]; s != nil {
		l.armLeaveLocked(s)
	}
}

// armLeaveLocked (single mode) starts s's leave grace: the session ends when it runs out. Each
// timer carries its own number, from a counter of the whole lobby, so a callback that runs late,
// or before afterFunc has even returned, acts only while its timer is still s's.
func (l *LobbyManager) armLeaveLocked(s *GuestSession) {
	l.stopLeaveLocked(s)
	l.leaveSeq++
	gen := l.leaveSeq
	guestID, roomID, meetingID, displayName, knockedAt := s.GuestID, s.RoomID, s.MeetingID, s.DisplayName, s.KnockedAt
	s.leaveGen = gen
	s.leaveTimer = l.afterFunc(l.leaveGrace, func() {
		l.expireGuest(gen, guestID, roomID, meetingID, displayName, knockedAt)
	})
}

// stopLeaveLocked stops s's leave timer; a callback of it already running then does nothing.
func (l *LobbyManager) stopLeaveLocked(s *GuestSession) {
	if s.leaveTimer != nil {
		s.leaveTimer.Stop()
		s.leaveTimer = nil
	}
	s.leaveGen = 0
}

func (l *LobbyManager) expireGuest(gen uint64, guestID, roomID, meetingID, displayName string, knockedAt int64) {
	// Nobody leaves while the server cannot answer: the guest is held instead (lobby_hold.go).
	if !l.availableNow() {
		l.mu.Lock()
		if s := l.byGuestID[guestID]; s != nil && s.leaveGen == gen {
			l.stopLeaveLocked(s)
			l.holdLocked(guestID)
		}
		l.mu.Unlock()
		return
	}
	l.mu.Lock()
	s := l.byGuestID[guestID]
	if s == nil || s.leaveGen != gen {
		l.mu.Unlock()
		return
	}
	l.deleteSessionLocked(s)
	l.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	l.evictLiveGuest(ctx, roomID, guestID)
	if l.hub != nil {
		_ = l.hub.PublishRoom(ctx, roomID, Event{
			Type:   EventLobbyKnock,
			RoomID: roomID,
			Data: MustMarshalData(LobbyKnockPayload{
				MeetingID:   meetingID,
				RoomID:      roomID,
				GuestID:     guestID,
				DisplayName: displayName,
				KnockedAt:   knockedAt,
				Status:      "left",
			}),
		})
	}
}

// RevokeMeeting evicts every guest currently waiting in or admitted to roomID.
func (l *LobbyManager) RevokeMeeting(ctx context.Context, roomID string) {
	if l.db != nil {
		rows, _ := l.db.DeleteRoom(ctx, roomID)
		l.evictShared(ctx, rows)
		return
	}
	l.mu.Lock()
	m := l.byRoom[roomID]
	var guestIDs []string
	for gid, s := range m {
		guestIDs = append(guestIDs, gid)
		l.deleteSessionLocked(s)
	}
	l.mu.Unlock()

	for _, gid := range guestIDs {
		l.evictLiveGuest(ctx, roomID, gid)
	}
}

// GuestFloor reports the history floor of an admitted guest: the room's last seq at admission.
func (l *LobbyManager) GuestFloor(guestID string) (int64, bool) {
	if l.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), sharedLobbyTimeout)
		defer cancel()
		g, err := l.db.ByID(ctx, guestID, l.now().UnixMilli(), l.presence())
		if err != nil || g.Status != "admitted" {
			return 0, false
		}
		return g.AdmittedAfterSeq, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.byGuestID[guestID]
	if s == nil || s.Status != "admitted" {
		return 0, false
	}
	return s.AdmittedAfterSeq, true
}

// GuestCheck revalidates the original invitation on registration and every
// ping. Never hold the lobby lock during primary reads or evict a replacement.
// Only a completed read ends a session: when one fails the check answers ErrUnavailable, which
// still closes the socket, and the session stays.
func (l *LobbyManager) GuestCheck(isActive func(ctx context.Context, tenantID string) (bool, error), meetings store.ChatStore) func(guestID string) (bool, error) {
	return func(guestID string) (bool, error) {
		if l.db != nil {
			return l.guestValidShared(isActive, guestID)
		}
		l.mu.Lock()
		s := l.byGuestID[guestID]
		l.mu.Unlock()
		if s == nil {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		valid, err := isActive(ctx, s.TenantID)
		if err != nil {
			return false, undecidedGuest(err)
		}
		if valid {
			g, m, windows, err := meetings.GetMeetingGuestByTokenHash(ctx, s.inviteHash)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return false, undecidedGuest(err)
			}
			valid = err == nil && g.RevokedAt == nil && g.GuestKey == s.GuestKey &&
				m.TenantID == s.TenantID && m.ID == s.MeetingID && m.RoomID == s.RoomID &&
				m.ClosedAt == nil && IsWithinMeetingWindows(l.now(), windows)
		}
		l.mu.Lock()
		if l.byGuestID[guestID] != s {
			l.mu.Unlock()
			return false, nil
		}
		if !valid {
			l.deleteSessionLocked(s)
		}
		l.mu.Unlock()
		if !valid {
			l.evictLiveGuest(ctx, s.RoomID, guestID)
		}
		return valid, nil
	}
}

// undecidedGuest is a guest check's answer when a read failed with err: ErrUnavailable.
func undecidedGuest(err error) error {
	if errors.Is(err, ErrUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, err)
}

// RevokeTenant evicts every guest of tenantID this pod holds, waiting or admitted, and takes
// them out of their calls.
func (l *LobbyManager) RevokeTenant(ctx context.Context, tenantID string) error {
	if l.db != nil {
		rows, err := l.db.DeleteTenant(ctx, tenantID)
		l.evictShared(ctx, rows)
		return err
	}
	type gone struct{ roomID, guestID string }
	var evict []gone
	l.mu.Lock()
	for _, s := range l.byGuestID {
		if s.TenantID == tenantID {
			evict = append(evict, gone{s.RoomID, s.GuestID})
			l.deleteSessionLocked(s)
		}
	}
	l.mu.Unlock()
	for _, g := range evict {
		l.evictLiveGuest(ctx, g.roomID, g.guestID)
	}
	return nil
}

// RevokeGuestKey evicts the live session for one revoked guest_key in tenantID's meetingID.
func (l *LobbyManager) RevokeGuestKey(ctx context.Context, tenantID, meetingID, guestKey string) {
	if l.db != nil {
		rows, _ := l.db.DeleteKey(ctx, tenantID, meetingID, guestKey)
		l.evictShared(ctx, rows)
		return
	}
	mk := inviteKey(tenantID, meetingID, guestKey)
	l.mu.Lock()
	gid := l.byMeetingKey[mk]
	if gid == "" {
		l.mu.Unlock()
		return
	}
	s := l.byGuestID[gid]
	var roomID string
	if s != nil {
		roomID = s.RoomID
		l.deleteSessionLocked(s)
	}
	l.mu.Unlock()

	if gid != "" {
		l.evictLiveGuest(ctx, roomID, gid)
	}
}

func (l *LobbyManager) evictLiveGuest(ctx context.Context, roomID, guestID string) {
	if l.calls != nil && roomID != "" {
		l.calls.Leave(ctx, roomID, guestID)
	}
	if l.hub != nil {
		if roomID != "" {
			l.hub.UnsubscribeUserFromRoom(guestID, roomID)
		}
		_ = l.hub.RevokeUser(ctx, guestID)
	}
}

func (l *LobbyManager) deleteSessionLocked(s *GuestSession) {
	l.stopLeaveLocked(s)
	delete(l.bySecret, s.SessionSecret)
	delete(l.byGuestID, s.GuestID)
	if rm := l.byRoom[s.RoomID]; rm != nil {
		delete(rm, s.GuestID)
		if len(rm) == 0 {
			delete(l.byRoom, s.RoomID)
		}
	}
	mk := inviteKey(s.TenantID, s.MeetingID, s.GuestKey)
	if l.byMeetingKey[mk] == s.GuestID {
		delete(l.byMeetingKey, mk)
	}
}
