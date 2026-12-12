package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/push"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// Push ringing (spec 2026-12-11 §4.3-§4.6): the claim and decline routes, which any pod
// serves from the database, and the push_wakes sender.

// POST /api/v1/wakes/{w}/claim: the wake's own session learns its ring's state, with the
// room and caller only while the ring is live.
func (s *Server) handleClaimWake(w http.ResponseWriter, r *http.Request) {
	_, sess, tenantID, ok := s.nativePushSession(w, r)
	if !ok {
		return
	}
	c, err := s.store.Chat().ClaimWake(r.Context(), r.PathValue("w"), sess.TokenHash, s.calls.RingSeats())
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Wake not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Ringing is temporarily unavailable")
		return
	}
	out := map[string]any{"kind": c.Kind, "ring_id": c.RingID, "state": c.State}
	if c.Live {
		guests, err := s.calls.HasGuests(r.Context(), tenantID, c.RoomID)
		if err != nil {
			s.writeError(w, http.StatusServiceUnavailable, "Ringing is temporarily unavailable")
			return
		}
		out["room_id"] = c.RoomID
		out["caller"] = map[string]string{"user_id": c.CallerUserID, "display_name": c.CallerName}
		out["video"] = c.Video
		out["expires_at"] = c.ExpiresAt
		out["guests"] = guests
	}
	s.writeJSON(w, http.StatusOK, out)
}

// POST /api/v1/rings/{ring_id}/decline: the ring's own session declines it (and the user's
// other devices' rings for that call).
func (s *Server) handleDeclineRing(w http.ResponseWriter, r *http.Request) {
	user, sess, tenantID, ok := s.nativePushSession(w, r)
	if !ok {
		return
	}
	ringID := r.PathValue("ring_id")
	state, err := s.store.Chat().DeclineRing(r.Context(), ringID, sess.TokenHash, user.ID, tenantID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Ring not found")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusServiceUnavailable, "Ringing is temporarily unavailable")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"ring_id": ringID, "state": state})
}

const (
	wakeSendEvery  = time.Second      // ExpireDueRings and the outbox pass
	ringSweepEvery = 30 * time.Second // SweepRings
	wakeBatch      = 50
	wakeSenders    = 16 // sends in flight on this pod
	wakeTenantMax  = 4  // of which one org may hold, so a slow endpoint can't starve others
	wakeUserMax    = 2  // and one member's devices, so they can't take all of their org's
	wakeRenewEvery = 5 * time.Second
	wakeAttempts   = 3 // leases before a failing wake is dropped
)

var (
	errWakeGone       = errors.New("push target is gone")      // drop the wake and the target
	errWakeUnsendable = errors.New("wake cannot be delivered") // drop the wake only
)

// wakeFCM is push.FCMSender as the worker uses it; tests stand in a fake endpoint.
type wakeFCM interface {
	Send(ctx context.Context, token, wake string, ttl time.Duration, high bool) error
}

// ringLoop runs on every pod until ctx ends: each second it expires due rings and sends due
// wakes (each held by its own lease, so pods never send one twice); every 30 s it sweeps,
// on one pod at a time in multi mode.
func (s *Server) ringLoop(ctx context.Context) {
	if s.rings == nil {
		return
	}
	send := time.NewTicker(wakeSendEvery)
	defer send.Stop()
	sweep := time.NewTicker(ringSweepEvery)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			s.wakeSends.Wait() // settle in-flight sends before the store closes
			return
		case <-send.C:
			s.ringTick(ctx)
		case <-sweep.C:
			s.sweepRings(ctx)
		}
	}
}

func (s *Server) ringTick(ctx context.Context) {
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	noAnswer, err := s.rings.Chat().ExpireDueRings(rctx)
	cancel()
	if err != nil && ctx.Err() == nil {
		log.Printf("[RING] expiry failed: %v", err)
	}
	s.publishNoAnswer(ctx, noAnswer)
	s.sendDueWakes(ctx)
}

// noAnswerTries bounds the passes (about one a second) a refused "No answer" report is
// retried before it is dropped.
const noAnswerTries = 30

type noAnswerRetry struct {
	call  store.NoAnswerCall
	tries int
}

// publishNoAnswer goes over the bus, so the room's call owner (any pod in multi mode)
// re-sends call.state. The expiry behind a report is already final and nothing reports it
// again, so a report the bus refuses is kept and retried on the next passes, at most
// noAnswerTries times.
func (s *Server) publishNoAnswer(ctx context.Context, calls []store.NoAnswerCall) {
	s.noAnswerMu.Lock()
	pending := s.noAnswerRetry
	s.noAnswerRetry = nil
	s.noAnswerMu.Unlock()
	for _, n := range calls {
		pending = append(pending, noAnswerRetry{call: n})
	}
	var keep []noAnswerRetry
	for _, p := range pending {
		n := p.call
		if err := s.chatHub.PublishCallNoAnswer(ctx, n.TenantID, n.RoomID, n.CallID); err != nil && ctx.Err() == nil {
			if p.tries++; p.tries < noAnswerTries {
				keep = append(keep, p)
			}
		}
	}
	if len(keep) > 0 {
		s.noAnswerMu.Lock()
		s.noAnswerRetry = append(s.noAnswerRetry, keep...)
		s.noAnswerMu.Unlock()
	}
}

func (s *Server) sweepRings(ctx context.Context) {
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if s.config.Tenancy.IsMultiTenant() {
		if held, err := s.rings.AcquireLease(rctx, "ring_sweep", s.wakeHolder, 3*ringSweepEvery); err != nil || !held {
			return
		}
	}
	noAnswer, err := s.rings.Chat().SweepRings(rctx, s.calls.RingSeats())
	if err != nil && ctx.Err() == nil {
		log.Printf("[RING] sweep failed: %v", err)
	}
	s.publishNoAnswer(ctx, noAnswer)
}

// sendDueWakes starts sends for due wakes in the background and returns at once, so a slow
// push endpoint never delays expiry, the sweep or the next pass. A wake already in flight
// here, or past the pod's or its org's send cap, waits for a later pass.
func (s *Server) sendDueWakes(ctx context.Context) {
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	due, err := s.rings.Chat().DueWakes(qctx, wakeBatch, wakeTenantMax, wakeUserMax)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[RING] outbox read failed: %v", err)
		}
		return
	}
	for _, w := range due {
		if !s.reserveWake(w) {
			continue
		}
		s.wakeSends.Add(1)
		go func() {
			defer s.wakeSends.Done()
			defer s.releaseWake(w)
			s.sendWake(ctx, w.ID)
		}()
	}
}

func (s *Server) reserveWake(w store.DueWake) bool {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.wakeBusy == nil {
		s.wakeBusy, s.wakeOrgs, s.wakeUsers = map[string]bool{}, map[string]int{}, map[string]int{}
	}
	user := w.Tenant + "\x00" + w.User
	if s.wakeBusy[w.ID] || len(s.wakeBusy) >= wakeSenders || s.wakeOrgs[w.Tenant] >= wakeTenantMax || s.wakeUsers[user] >= wakeUserMax {
		return false
	}
	s.wakeBusy[w.ID] = true
	s.wakeOrgs[w.Tenant]++
	s.wakeUsers[user]++
	return true
}

func (s *Server) releaseWake(w store.DueWake) {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	delete(s.wakeBusy, w.ID)
	if s.wakeOrgs[w.Tenant]--; s.wakeOrgs[w.Tenant] <= 0 {
		delete(s.wakeOrgs, w.Tenant)
	}
	user := w.Tenant + "\x00" + w.User
	if s.wakeUsers[user]--; s.wakeUsers[user] <= 0 {
		delete(s.wakeUsers, user)
	}
}

// sendWake leases, guards, sends and settles one wake.
func (s *Server) sendWake(ctx context.Context, id string) {
	st := s.rings.Chat()
	l, err := st.LeaseWake(ctx, id, s.wakeHolder)
	if err != nil {
		return // another pod has it, or it is done
	}
	d, err := st.GuardWake(ctx, l, s.calls.RingSeats())
	if err != nil {
		if !errors.Is(err, store.ErrWakeDropped) && !errors.Is(err, store.ErrWakeLeaseLost) && ctx.Err() == nil {
			log.Printf("[RING] send guard failed: %v", err) // the lease lapses and the wake is retried
		}
		return
	}
	ttl := time.Until(time.UnixMilli(d.ExpiresAt))
	sctx, cancel := context.WithTimeout(ctx, max(ttl, 0))
	stop, renewed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(renewed)
		t := time.NewTicker(wakeRenewEvery)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if st.RenewWakeLease(sctx, l) != nil {
					cancel() // lost the lease: stop sending
					return
				}
			}
		}
	}()
	err = s.deliverWake(sctx, d, ttl)
	close(stop)
	<-renewed
	cancel()

	// Settle even during shutdown: the store closes only after this loop returns.
	wctx, wcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer wcancel()
	switch {
	case err == nil:
		_ = st.MarkWakeSent(wctx, l)
		if d.TargetID != "" {
			_ = st.MarkNativePushTargetOK(wctx, d.TargetID, d.TargetGeneration)
		}
	case errors.Is(err, errWakeGone):
		_ = st.DropWake(wctx, l)
		if d.TargetID != "" { // a snapshot end never writes back
			_ = st.DeleteNativePushTargetIfGeneration(wctx, d.TargetID, d.TargetGeneration)
		}
	case errors.Is(err, errWakeUnsendable) || l.Attempts >= wakeAttempts:
		_ = st.DropWake(wctx, l)
	default:
		_ = st.RetryWake(wctx, l, time.Duration(l.Attempts)*2*time.Second)
	}
}

// deliverWake sends WakePayload(d.Wake): a ring at high priority, an end at normal, with the
// time left as TTL. A transport without a configured sender drops the wake.
func (s *Server) deliverWake(ctx context.Context, d *store.WakeDelivery, ttl time.Duration) error {
	if ttl < time.Second {
		return errWakeUnsendable
	}
	ring := d.Kind == store.WakeKindRing
	switch d.Transport {
	case store.NativeTransportFCM:
		if s.fcm == nil {
			return errWakeUnsendable
		}
		err := s.fcm.Send(ctx, d.Token, d.Wake, ttl, ring)
		if errors.Is(err, push.ErrFCMUnregistered) {
			return errWakeGone
		}
		return err
	case store.NativeTransportUnifiedPush:
		sender := s.push.Sender()
		if sender == nil {
			return errWakeUnsendable
		}
		urgency := "normal"
		if ring {
			urgency = "high"
		}
		res, err := sender.SendBytes(ctx, push.Subscription{Endpoint: d.Token, P256DH: d.P256DH, AuthSecret: d.Auth},
			store.WakePayload(d.Wake), push.SendOptions{TTL: int(ttl / time.Second), Urgency: urgency})
		if res.Gone {
			return errWakeGone
		}
		return err
	}
	return errWakeUnsendable
}
