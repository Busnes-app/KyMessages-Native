package chat

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrUnavailable from a session check means the session cannot be served right now but is not
// revoked (multi mode: the org directory is out of date, or the user's org stopped serving). The
// sweep closes the socket with EventUnavailable, never EventAuthRevoked.
var ErrUnavailable = errors.New("chat: service temporarily unavailable")

// ErrSessionExpired from a session check means the session has ended, but nobody revoked it. The
// socket is then closed without EventAuthRevoked, on which clients delete their local data: the
// refused reconnect tells an app 401 session_expired, and a browser asks /api/auth/me.
var ErrSessionExpired = errors.New("chat: session expired")

// ErrSessionEnded is ErrSessionExpired when something ended the session (a new password, for example).
// Apps still only sign in again; a browser gets EventAuthRevoked.
var ErrSessionEnded = fmt.Errorf("%w by an event", ErrSessionExpired)

// CloseReasonUnavailable is the close reason sent with StatusTryAgainLater, and only then,
// when the session cannot be served for now but is not revoked. Clients read only this
// reason (or EventUnavailable) as "temporarily unavailable": 1013 also closes overloaded and
// slow sockets, which reconnect and keep their calls.
const CloseReasonUnavailable = "unavailable"

// Wire event types shared across the event bus and WebSocket clients.
const (
	EventHello         = "hello"
	EventPong          = "pong"
	EventMessageNew    = "message.new"
	EventMessageEdit   = "message.edit"
	EventMessageDelete = "message.delete"
	EventReactionSet   = "reaction.set"
	EventRoomMember    = "room.member"
	EventRoomUpdated   = "room.updated"
	EventRoomClosed    = "room.closed"
	EventTyping        = "typing"
	EventReadSync      = "read.sync"
	EventAuthRevoked   = "auth.revoked"
	// EventUnavailable precedes a close (StatusTryAgainLater) when the session cannot be served
	// for now. It is no sign-out: the client keeps its session and device and reconnects.
	EventUnavailable = "unavailable"
	// EventToDevice tells a user's sockets that end-to-end encryption mail is waiting.
	EventToDevice = "to_device"
	// EventUserPaused travels only on the bus: every pod closes that user's sockets as unavailable
	// and ends their calls. Their sessions stay.
	EventUserPaused = "user.paused"
	// EventUserCheck travels only on the bus: every pod checks that user's sockets now instead of at
	// the next sweep, and closes those whose session is gone.
	EventUserCheck = "user.check"
	// EventTenantRevoked travels only on the bus: every pod drops that tenant's guests.
	EventTenantRevoked = "tenant.revoked"
	// EventCallNoAnswer travels only on the bus: the room's call owner re-sends call.state.
	EventCallNoAnswer = "call.no_answer"

	// Phase 3: Hybrid P2P + LiveKit SFU calling & external guest waiting room events.
	EventCallState     = "call.state"
	EventCallSignal    = "call.signal"
	EventCallMigrate   = "call.migrate"
	EventLobbyKnock    = "lobby.knock"
	EventLobbyDecision = "lobby.decision"
)

// Client-to-server frame types.
const (
	ClientFramePing          = "ping"
	ClientFrameTyping        = "typing"
	ClientFrameCallSignal    = "call.signal"
	ClientFrameCallMedia     = "call.media"
	ClientFrameCallMigrated  = "call.migrated"
	ClientFrameCallICEFailed = "call.ice_failed"
	// ClientFrameCallLinkFailed says that the direct link to ToPeerID never worked: only counted.
	ClientFrameCallLinkFailed = "call.link_failed"
)

// Event is the single envelope used on both the internal event bus (in-memory or
// PostgreSQL LISTEN/NOTIFY) and server-to-client WebSocket frames. UserID is the recipient:
// Dispatch sends an event that has it to that user only, so a room event leaves it empty and
// puts any actor ID in Data.
type Event struct {
	// SessionHash is an internal bus recipient fence, stripped before client delivery.
	SessionHash string `json:"session_hash,omitempty"`
	// MembershipGen is an internal bus room-membership generation fence, stripped before client delivery.
	MembershipGen int64           `json:"membership_gen,omitempty"`
	Type          string          `json:"t"`
	RoomID        string          `json:"room,omitempty"`
	Seq           int64           `json:"seq,omitempty"`
	UserID        string          `json:"user_id,omitempty"`
	Data          json.RawMessage `json:"d,omitempty"`
}

// ClientFrame is a client-to-server WebSocket control frame.
type ClientFrame struct {
	// Assigned by the authenticated socket, never accepted from JSON.
	SessionHash string          `json:"-"`
	Type        string          `json:"t"`
	RoomID      string          `json:"room,omitempty"`
	Active      bool            `json:"active,omitempty"`
	CallID      string          `json:"call_id,omitempty"`
	PeerID      string          `json:"peer_id,omitempty"`
	FromPeerID  string          `json:"from_peer_id,omitempty"`
	ToPeerID    string          `json:"to_peer_id,omitempty"`
	Kind        string          `json:"kind,omitempty"`
	Epoch       int             `json:"epoch,omitempty"`
	Audio       *bool           `json:"audio,omitempty"`
	Video       *bool           `json:"video,omitempty"`
	ScreenShare *bool           `json:"screen_share,omitempty"`
	ProtectIP   *bool           `json:"protect_ip,omitempty"`
	Data        json.RawMessage `json:"data,omitempty"`
}

// RoomMemberDelta is the payload for EventRoomMember so every pod updates its live
// room subscription index without requiring clients to reconnect.
type RoomMemberDelta struct {
	Action string `json:"action"` // "added", "removed" or "role"
	UserID string `json:"user_id"`
	Role   string `json:"role,omitempty"`
}

// TypingPayload is the ephemeral payload for EventTyping (never persisted to SQL).
type TypingPayload struct {
	UserID string `json:"user_id"`
	Active bool   `json:"active"`
}

// ReadSyncPayload synchronizes read cursors across a user's open tabs/devices.
type ReadSyncPayload struct {
	RoomID      string `json:"room_id"`
	LastReadSeq int64  `json:"last_read_seq"`
}

// CallPeerState describes one live participant inside an active call.
type CallPeerState struct {
	PeerID      string          `json:"peer_id"`
	UserID      string          `json:"user_id"`
	DisplayName string          `json:"display_name"`
	IsGuest     bool            `json:"is_guest"`
	Audio       bool            `json:"audio"`
	Video       bool            `json:"video"`
	ScreenShare bool            `json:"screen_share"`
	ProtectIP   bool            `json:"protect_ip,omitempty"`
	ECDHPubJWK  json.RawMessage `json:"ecdh_pub_jwk,omitempty"`
	JoinedAt    int64           `json:"joined_at"`
}

// CallStatePayload is broadcast to the room whenever call membership, media flags,
// mode, or epoch changes (and when a call ends, with Active=false and empty Peers).
type CallStatePayload struct {
	CallID       string          `json:"call_id"`
	RoomID       string          `json:"room_id"`
	Active       bool            `json:"active"`
	Mode         string          `json:"mode"`
	Epoch        int             `json:"epoch"`
	SFUSticky    bool            `json:"sfu_sticky"`
	SFUAvailable bool            `json:"sfu_available"`
	LiveKitURL   string          `json:"livekit_url,omitempty"`
	Peers        []CallPeerState `json:"peers"`
	// NoAnswer: every ring of the call ended unanswered, the last by expiry, and the caller
	// is still alone in it.
	NoAnswer bool `json:"no_answer,omitempty"`
}

// CallSignalPayload relays one P2P WebRTC SDP/ICE/E2EE key signal between two peers in a call.
type CallSignalPayload struct {
	CallID     string          `json:"call_id"`
	RoomID     string          `json:"room_id"`
	FromPeerID string          `json:"from_peer_id"`
	ToPeerID   string          `json:"to_peer_id"`
	Kind       string          `json:"kind"` // callSignalKinds
	Data       json.RawMessage `json:"data"`
}

// CallMigratePayload instructs a single participant to execute a make-before-break
// handover between p2p_mesh and sfu_livekit. Each peer receives its own scoped LiveKit JWT.
type CallMigratePayload struct {
	CallID       string          `json:"call_id"`
	RoomID       string          `json:"room_id"`
	Epoch        int             `json:"epoch"`
	TargetMode   string          `json:"target_mode"` // "p2p_mesh" or "sfu_livekit"
	Reason       string          `json:"reason"`
	LiveKitURL   string          `json:"livekit_url,omitempty"`
	LiveKitToken string          `json:"livekit_token,omitempty"`
	Peers        []CallPeerState `json:"peers"`
}

// LobbyKnockPayload notifies internal meeting members that an external guest is waiting.
type LobbyKnockPayload struct {
	MeetingID   string `json:"meeting_id"`
	RoomID      string `json:"room_id"`
	GuestID     string `json:"guest_id"`
	DisplayName string `json:"display_name"`
	KnockedAt   int64  `json:"knocked_at"`
	Status      string `json:"status"` // "waiting", "admitted", "denied", "left"
}

// LobbyDecisionPayload informs a waiting guest whether they were admitted or denied.
type LobbyDecisionPayload struct {
	MeetingID    string `json:"meeting_id"`
	RoomID       string `json:"room_id"`
	GuestID      string `json:"guest_id"`
	Decision     string `json:"decision"` // "admitted", "denied", "expired"
	DecidedBy    string `json:"decided_by,omitempty"`
	LiveKitURL   string `json:"livekit_url,omitempty"`
	LiveKitToken string `json:"livekit_token,omitempty"`
}

// MustMarshalData encodes v as json.RawMessage for an Event payload.
func MustMarshalData(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
