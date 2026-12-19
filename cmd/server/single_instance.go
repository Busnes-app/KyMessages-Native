package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"time"
)

// Single mode is one instance per database: it keeps calls, guest sessions and limits in
// memory, and its startup ends every call session left open (CallManager.EndOrphanedCalls),
// which would end a second instance's live calls. Each single-mode process therefore holds the
// database's single_instance job lease for its whole life and refuses to start while another
// holder's lease is current.
const (
	singleInstanceLease = "single_instance"
	singleInstanceTTL   = 30 * time.Second
)

// ErrSecondInstance refuses a single-mode start against a database another instance holds.
var ErrSecondInstance = errors.New("another KyMessages instance is running against this database; single mode serves one instance per database")

type leaseStore interface {
	AcquireLease(ctx context.Context, name, holder string, ttl time.Duration) (bool, error)
	ReleaseLease(ctx context.Context, name, holder string) error
}

// claimSingleInstance takes the single_instance lease, waiting up to wait for a predecessor's
// lease to lapse (a crashed process leaves one for at most ttl), and renews it every ttl/3
// until release is called, which also gives the lease up.
func claimSingleInstance(ctx context.Context, st leaseStore, ttl, wait time.Duration) (release func(), err error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	holder := hex.EncodeToString(raw[:])
	deadline := time.Now().Add(wait)
	for {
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
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(ttl / 3)
		defer t.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-t.C:
				rctx, cancel := context.WithTimeout(renewCtx, ttl/3)
				ok, err := st.AcquireLease(rctx, singleInstanceLease, holder, ttl)
				cancel()
				if err == nil && !ok {
					log.Printf("[KYMESSAGES] ALERT: another instance took this database's single-instance lease; run one single-mode instance per database")
				} else if err != nil && renewCtx.Err() == nil {
					log.Printf("[KYMESSAGES] renewing the single-instance lease failed; retrying")
				}
			}
		}
	}()
	return func() {
		stop()
		<-done
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = st.ReleaseLease(rctx, singleInstanceLease, holder)
	}, nil
}
