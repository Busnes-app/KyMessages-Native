package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"sync"
	"time"
)

// Single mode is one instance per database: it keeps calls, guest sessions and limits in
// memory, and its startup ends every call session left open (CallManager.EndOrphanedCalls),
// which would end a second instance's live calls. Each single-mode process therefore holds the
// database's single_instance job lease for its whole life and refuses to start while another
// holder's lease is current. A process that loses the lease stops serving calls at once
// (instanceLease.Held fences call admission and token minting) and shuts down (Lost), so the
// platform restarts it and the restart waits for the lease again.
const (
	singleInstanceLease = "single_instance"
	singleInstanceTTL   = 30 * time.Second
)

// ErrSecondInstance refuses a single-mode start against a database another instance holds.
var ErrSecondInstance = errors.New("another KyMessages instance is running against this database; single mode serves one instance per database")

// errInstanceLeaseLost ends a single-mode process that lost the single_instance lease.
var errInstanceLeaseLost = errors.New("lost this database's single-instance lease; another instance may be serving it, so this one stopped")

type leaseStore interface {
	AcquireLease(ctx context.Context, name, holder string, ttl time.Duration) (bool, error)
	ReleaseLease(ctx context.Context, name, holder string) error
}

// instanceLease is a held single_instance lease. It is held until another holder is seen, until
// no renewal has succeeded for a whole TTL, or until release. The TTL is counted from the start
// of the last successful acquisition: the database's own expiry is counted from a later moment,
// so this side never believes it holds a lease the database has already let lapse.
type instanceLease struct {
	st     leaseStore
	holder string
	ttl    time.Duration

	mu        sync.Mutex
	confirmed time.Time // start of the last successful acquisition
	gone      bool      // lost or released: never held again
	lost      chan struct{}
	lostOnce  sync.Once

	stop context.CancelFunc
	done chan struct{}
}

// Held reports whether this process still owns the lease. It turns false by itself once the
// TTL passes without a renewal, even if the renewal goroutine is stuck.
func (l *instanceLease) Held() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.gone && time.Since(l.confirmed) < l.ttl
}

// Lost is closed once the lease is lost (not on release).
func (l *instanceLease) Lost() <-chan struct{} { return l.lost }

func (l *instanceLease) markLost(why string) {
	l.mu.Lock()
	l.gone = true
	l.mu.Unlock()
	l.lostOnce.Do(func() {
		log.Printf("[KYMESSAGES] ALERT: %s; refusing calls and shutting down (run one single-mode instance per database)", why)
		close(l.lost)
	})
}

// release stops renewal and gives the lease up.
func (l *instanceLease) release() {
	l.stop()
	<-l.done
	l.mu.Lock()
	wasLost := l.gone
	l.gone = true
	l.mu.Unlock()
	if wasLost {
		return // another holder may own it now; releasing would only touch our own row anyway
	}
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = l.st.ReleaseLease(rctx, singleInstanceLease, l.holder)
}

// claimSingleInstance takes the single_instance lease, waiting up to wait for a predecessor's
// lease to lapse (a crashed process leaves one for at most ttl), and renews it every ttl/3
// until release. A renewal that finds another holder loses the lease at once; a failed renewal
// is retried while the lease is within its TTL and loses it past that.
func claimSingleInstance(ctx context.Context, st leaseStore, ttl, wait time.Duration) (*instanceLease, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	holder := hex.EncodeToString(raw[:])
	deadline := time.Now().Add(wait)
	var confirmed time.Time
	for {
		confirmed = time.Now()
		ok, err := st.AcquireLease(ctx, singleInstanceLease, holder, ttl)
		if err != nil {
			return nil, err
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			return nil, ErrSecondInstance
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(time.Second, ttl/3)):
		}
	}
	renewCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	l := &instanceLease{st: st, holder: holder, ttl: ttl, confirmed: confirmed, lost: make(chan struct{}), stop: stop, done: make(chan struct{})}
	go l.renew(renewCtx)
	return l, nil
}

func (l *instanceLease) renew(ctx context.Context) {
	defer close(l.done)
	t := time.NewTicker(l.ttl / 3)
	defer t.Stop()
	// Closes Lost on time even while a renewal hangs; reset on each success.
	expire := time.NewTimer(l.ttl)
	defer expire.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-expire.C:
			l.markLost("the single-instance lease expired before it could be renewed")
			return
		case <-t.C:
			start := time.Now()
			rctx, cancel := context.WithTimeout(ctx, l.ttl/3)
			ok, err := l.st.AcquireLease(rctx, singleInstanceLease, l.holder, l.ttl)
			cancel()
			if ctx.Err() != nil {
				return
			}
			switch {
			case err == nil && !ok:
				l.markLost("another instance took this database's single-instance lease")
				return
			case err != nil:
				if !l.Held() {
					l.markLost("renewing the single-instance lease failed past its TTL")
					return
				}
				log.Printf("[KYMESSAGES] renewing the single-instance lease failed; retrying")
			default:
				// Past the TTL the lease counts as lost even if this renewal took it back:
				// the fence may already have refused calls, and another instance could have
				// held it meanwhile.
				l.mu.Lock()
				lapsed := l.gone || time.Since(l.confirmed) >= l.ttl
				if !lapsed {
					l.confirmed = start
				}
				l.mu.Unlock()
				if lapsed {
					l.markLost("the single-instance lease lapsed before it was renewed")
					return
				}
				if !expire.Stop() {
					select {
					case <-expire.C:
					default:
					}
				}
				expire.Reset(l.ttl - time.Since(start))
			}
		}
	}
}
