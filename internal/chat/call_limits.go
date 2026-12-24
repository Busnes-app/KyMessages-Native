package chat

import (
	"context"
	"fmt"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// placeKept is how long someone who lost their connection keeps their place in a full direct
// call, counted from the loss.
const placeKept = time.Minute

// CallReasonVideoRefused is the call.migrate reason that tells one session its camera or shared
// screen stays off: the direct call has too many people for video.
const CallReasonVideoRefused = "video_refused"

// heldPlace is the place of someone who lost their connection; it counts until then.
type heldPlace struct {
	video bool // their camera or screen was on
	until time.Time
}

// SetDirectLimits limits how many people a hosted call takes while it runs directly between them:
// video with anyone's camera or screen on, voice without. Call it after EnableRoomRouting.
func (m *CallManager) SetDirectLimits(video, voice int) {
	m.routing.maxVideo, m.routing.maxVoice = video, voice
}

// CallFullText is what someone reads whom a full call refused.
func (m *CallManager) CallFullText() string {
	return fmt.Sprintf("This call is full. Up to %d people can join with video, or %d with voice only.", m.routing.maxVideo, m.routing.maxVoice)
}

// overDirectLimit reports whether peers, together with the kept places of others, are too many for
// a direct call. The caller holds the room's lock and m.mu.
func (m *CallManager) overDirectLimit(c *activeCall, peers map[string]*callPeer) bool {
	if m.routing.maxVoice <= 0 {
		return false
	}
	n, video := len(peers), false
	here := make(map[string]bool, len(peers))
	for _, p := range peers {
		here[p.UserID] = true
		video = video || p.Video || p.ScreenShare
	}
	now := time.Now()
	for user, place := range c.held {
		if !here[user] && now.Before(place.until) {
			n++
			video = video || place.video
		}
	}
	return n > m.routing.maxVoice || video && n > m.routing.maxVideo
}

// staysDirect reports whether a call that should have mode runs directly, so that its limits hold.
// One on the relay stays there until it fits (stepDownOwned). relay says that it can go there now.
// The caller holds m.mu.
func (m *CallManager) staysDirect(c *activeCall, mode string, relay bool) bool {
	return !relay || mode == store.CallModeP2PMesh && c.session.Mode != store.CallModeSFULiveKit
}

// keepPlaces keeps the places of gone, who left the call because their connection was lost.
func (m *CallManager) keepPlaces(room, call string, gone []*callPeer, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.calls[room]
	if c == nil || c.session.ID != call {
		return
	}
	for _, p := range gone {
		if c.peers[p.PeerID] != nil {
			continue // not gone after all
		}
		if c.held == nil {
			c.held = make(map[string]heldPlace)
		}
		c.held[p.UserID] = heldPlace{video: p.Video || p.ScreenShare, until: time.Now().Add(d)}
	}
}

// sendVideoRefused tells one session that its camera or shared screen stays off. Same epoch, no
// peers: an app that does not know the reason changes nothing.
func (m *CallManager) sendVideoRefused(ctx context.Context, to callPeer, state CallStatePayload) {
	_ = m.hub.PublishUser(ctx, to.UserID, Event{MembershipGen: m.roomMembershipGen(ctx, state.RoomID), Type: EventCallMigrate, RoomID: state.RoomID, UserID: to.UserID, SessionHash: to.sessionHash, Data: MustMarshalData(CallMigratePayload{CallID: state.CallID, RoomID: state.RoomID, Epoch: state.Epoch, TargetMode: state.Mode, Reason: CallReasonVideoRefused, Peers: []CallPeerState{}})})
}

// undoVideoMove leaves the call direct when the move to the relay failed that one person's camera
// or shared screen needed, and puts these back to video and screen. A move that already reached
// someone is not undone: the next reconciliation finishes it. The caller has held the room's lock
// since the request, so this undoes that move only and nobody else has asked for video since.
func (m *CallManager) undoVideoMove(ctx context.Context, room, call, peerID string, video, screen bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	m.mu.Lock()
	c := m.calls[room]
	if c == nil || c.session.ID != call || c.peers[peerID] == nil {
		m.mu.Unlock()
		return
	}
	session, p := c.session, c.peers[peerID]
	for _, other := range c.peers {
		if session.Mode == store.CallModeSFULiveKit && other.issuedEpoch >= session.Epoch {
			m.mu.Unlock()
			return
		}
	}
	p.Video, p.ScreenShare = p.Video && video, p.ScreenShare && screen
	refused := []callPeer{*p}
	if m.overDirectLimit(c, c.peers) { // others' video does not fit a direct call either
		for _, other := range c.peers {
			if other.Video || other.ScreenShare {
				other.Video, other.ScreenShare = false, false
				refused = append(refused, *other)
			}
		}
	}
	mode, _, _ := m.callMode(c.tenant, session.SFUSticky, c.peers)
	m.mu.Unlock()
	// Something else may need the relay too, such as a protected address: then the move stays due.
	if session.Mode == store.CallModeSFULiveKit && mode == store.CallModeP2PMesh {
		// If the relay did make the room, it closes it by itself: nobody got a token for it. Queued
		// for removal, it would hold up this call's signaling until the relay is back.
		session.Mode = store.CallModeP2PMesh
		session.Epoch++
		session.LiveKitRoom, session.SFUServer, session.SFUGeneration = "", "", 0
		if err := m.chatStore.UpdateCallSession(ctx, &session); err != nil {
			return
		}
		m.mu.Lock()
		c.session = session
		m.mu.Unlock()
		_ = m.migrateOwnedPeers(ctx, c, "within_p2p_budget")
	}
	m.mu.Lock()
	state := m.buildStateLocked(c, true)
	m.mu.Unlock()
	m.broadcastState(ctx, room, state)
	for _, to := range refused {
		m.sendVideoRefused(ctx, to, state)
	}
}
