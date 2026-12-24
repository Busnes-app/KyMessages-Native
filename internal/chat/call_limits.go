package chat

import (
	"fmt"
	"time"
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
