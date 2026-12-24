package chat

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/google/uuid"
)

// callServers are the call servers of a hosted cell, by ID. Which one runs calls now, and whether
// it takes people, is in the database (store call_servers.go): every use reads it there, and the
// store checks it again in the transaction that takes a seat.
type callServers struct {
	clients map[string]*rtc.Client
	last    atomic.Pointer[store.CallServerState] // last read, for what a call's roster says
}

// SetCallServers gives a hosted cell's calls several call servers instead of the one LiveKit
// client. Call it after EnableRoomRouting, before serving.
func (m *CallManager) SetCallServers(clients map[string]*rtc.Client) {
	m.servers = &callServers{clients: clients}
}

// callPlace is where a new SFU room goes: a server and generation (both empty with one configured
// LiveKit). ok is false while no server takes people.
type callPlace struct {
	server     string
	generation int64
	ok         bool
}

func (m *CallManager) callPlace(ctx context.Context) (callPlace, error) {
	if m.servers == nil {
		return callPlace{ok: m.livekit != nil}, nil
	}
	st, err := m.chatStore.CallServer(ctx)
	if err != nil {
		return callPlace{}, err
	}
	m.servers.last.Store(&st)
	return callPlace{st.Server, st.Generation, st.State == store.CallServerOpen && m.servers.clients[st.Server] != nil}, nil
}

// has reports whether an SFU call's room was opened at p, and p still takes people.
func (p callPlace) has(s store.CallSession) bool {
	return p.ok && s.SFUServer == p.server && s.SFUGeneration == p.generation
}

// put places an SFU call at p under a new room name; the caller has raised its epoch.
func (p callPlace) put(s *store.CallSession) {
	s.SFUServer, s.SFUGeneration = p.server, p.generation
	s.LiveKitRoom = mediaRoom(*s)
}

// media is the client of the server s's room is on; nil when no server is configured for it.
func (m *CallManager) media(s store.CallSession) *rtc.Client {
	if m.servers == nil {
		return m.livekit
	}
	return m.servers.clients[s.SFUServer]
}

// sfuReady reports whether a call can move to an SFU, as last read from the database.
func (m *CallManager) sfuReady() bool {
	if m.servers == nil {
		return m.livekit != nil
	}
	st := m.servers.last.Load()
	return st != nil && st.State == store.CallServerOpen && m.servers.clients[st.Server] != nil
}

// drainOpenCleanup is DrainCleanup of one org for its calls: a room on a server that takes nobody
// now holds up none of them, and waits for that server or for an operator's fence.
func (m *CallManager) drainOpenCleanup(ctx context.Context, tenantID string) error {
	return m.drainOrg(tenantID, nil)(ctx)
}

// drainOrg is drainOpenCleanup of tenant, with the servers known not to answer (drainCleanup).
func (m *CallManager) drainOrg(tenant string, silent map[string]bool) func(context.Context) error {
	return func(ctx context.Context) error {
		return m.drainCleanup(ctx, tenant, "", nil, true, false, m.servers != nil, silent)
	}
}

// retireOnServer ends the room of e on the server it is on.
func (m *CallManager) retireOnServer(ctx context.Context, e store.CallEviction, silent map[string]bool) error {
	if e.Gone {
		return nil
	}
	client := m.servers.clients[e.Server]
	if client == nil {
		return ErrCallRetirementHeld
	}
	if silent[e.Server] {
		return errSFUNoAnswer // asked for another room just now
	}
	_, err := client.DeleteRoomFound(ctx, e.LiveKitRoom)
	if sfuSilent(ctx, err) {
		silent[e.Server] = true
		return errors.Join(errSFUNoAnswer, err)
	}
	return err
}

// sfuSilent reports whether err means that LiveKit is not there: no connection, a time-out of the
// request itself, or a 5xx.
func sfuSilent(ctx context.Context, err error) bool {
	var network net.Error
	var answer *rtc.APIError
	return ctx.Err() == nil && (errors.As(err, &network) || errors.As(err, &answer) && answer.Status >= http.StatusInternalServerError)
}

// endMisplaced ends c when its room is on a server, or of a generation, that takes nobody any
// more: the people in it see the call end and may join again. A call with nobody in it stays, and
// the next to join takes it to the open server.
func (m *CallManager) endMisplaced(ctx context.Context, c *activeCall, fresh store.CallSession, drain func(context.Context) error) (ended bool, err error) {
	if m.servers == nil || fresh.Mode != store.CallModeSFULiveKit {
		return false, nil
	}
	place, err := m.callPlace(ctx)
	if err != nil || place.has(fresh) {
		return false, err
	}
	m.mu.Lock()
	empty := len(c.peers) == 0
	m.mu.Unlock()
	if empty {
		return false, nil
	}
	return true, m.endOwnedRoom(ctx, c, drain)
}

// CallServerTest is what a test call needs: the active server and two tickets for a room of
// its own.
type CallServerTest struct {
	Server     string   `json:"server"`
	Generation int64    `json:"generation"`
	URL        string   `json:"url"`
	Tickets    []string `json:"tickets"`
}

const callServerTestTTL = 5 * time.Minute

// StartCallServerTest opens a new test room on the active server, prepared or open, and issues two
// tickets for it.
func (m *CallManager) StartCallServerTest(ctx context.Context) (CallServerTest, error) {
	var t CallServerTest
	if m.servers == nil {
		return t, ErrSFUUnavailable
	}
	st, err := m.chatStore.CallServer(ctx)
	if err != nil {
		return t, err
	}
	client := m.servers.clients[st.Server]
	if client == nil || st.State == store.CallServerClosed {
		return t, store.ErrCallServerClosed
	}
	room := "ky_test_" + uuid.NewString()
	if err := client.CreateRoom(ctx, room, ""); err != nil {
		log.Printf("[CALL] test room on call server %s: %v", st.Server, err)
		return t, ErrSFUUnavailable
	}
	// As before a customer's ticket: no switch may have happened while the room was opened.
	now, err := m.chatStore.CallServer(ctx)
	if err != nil {
		return t, err
	}
	if now.Generation != st.Generation {
		return t, store.ErrCallServerClosed
	}
	t = CallServerTest{Server: st.Server, Generation: st.Generation, URL: client.WSURL()}
	for _, who := range []string{"test-1", "test-2"} {
		t.Tickets = append(t.Tickets, client.JoinToken(room, who, "", "", callServerTestTTL))
	}
	return t, nil
}
