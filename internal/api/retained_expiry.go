package api

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/blobs"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

const (
	// retainedExpiryBatch bounds the versions one sweep reads; the rest wait for the next run.
	retainedExpiryBatch = 100
	// retainedExpiryBudget bounds one run's bucket reads, leaving the sweep time for its drain.
	retainedExpiryBudget = time.Minute
	// retainedRecheckEvery spaces re-reads of a version the lifecycle has not removed yet.
	retainedRecheckEvery = 6 * time.Hour
	// sweepCheckpointEvery is how many finished items a sweep records per transaction.
	sweepCheckpointEvery = 20
	// sweepCheckpointTimeout bounds recording finished work after the run's context ends.
	sweepCheckpointTimeout = 10 * time.Second
)

// retainedExpiryRun counts one reconciliation run. Only Released lowers an org's usage; every
// other outcome keeps the version charged and its uploader's provenance for erasure.
type retainedExpiryRun struct {
	Released   int // the bucket confirmed the recorded version gone
	Rehidden   int // the recorded version was still current and unreferenced: hidden again
	Waiting    int // still a noncurrent version: the lifecycle has not removed it yet
	Unexpected int // another current version (a restore), or a live row: left alone
	Invalid    int // the stored address is invalid: absence cannot be established
	Failed     int // reading the bucket or hiding failed; retried after retainedRecheckEvery
	Unstarted  int // left for the next run because the run's budget ended
}

func (r retainedExpiryRun) incomplete() int { return r.Invalid + r.Failed + r.Unstarted }

// reconcileRetainedVersions ends the charge of retained versions the hosted bucket has removed.
// A version becomes eligible once retained for KY_ATTACHMENTS_RETAINED_VERSION_TTL, but its
// charge is released only when a read-only listing shows the recorded version gone and no other
// data under its key. KyMessages never deletes a version here: hosted app keys may not, and the
// bucket's lifecycle rule is what removes it. A recorded version that is still current (its
// hide failed) is hidden again so the lifecycle clock starts; an unexpected current version (a
// restore) is reported and left alone. Work is bounded per run, stops starting reads once ctx
// ends, and is recorded in small groups so finished checks survive a cut-short run.
func (s *Server) reconcileRetainedVersions(ctx context.Context, now time.Time) (retainedExpiryRun, error) {
	var run retainedExpiryRun
	ttl := s.config.Attachments.RetainedVersionTTL
	inspector, ok := s.blobs.(blobs.Versions)
	if ttl <= 0 || !ok {
		return run, nil
	}
	due, err := s.store.Chat().DueRetainedVersions(ctx, now.Add(-ttl), now.Add(-retainedRecheckEvery), retainedExpiryBatch)
	if err != nil {
		return run, err
	}
	var released, kept []store.RetainedVersionRef
	flush := func() error {
		if len(released)+len(kept) == 0 {
			return nil
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepCheckpointTimeout)
		defer cancel()
		err := s.store.Chat().RecordRetainedVersionChecks(cctx, released, kept, now)
		released, kept = released[:0], kept[:0]
		return err
	}
loop:
	for i, v := range due {
		if ctx.Err() != nil {
			run.Unstarted = len(due) - i
			break
		}
		st, err := inspector.VersionState(ctx, v.TenantID, v.BlobKey, v.VersionID)
		switch {
		case errors.Is(err, blobs.ErrInvalidKey):
			run.Invalid++
			kept = append(kept, v)
		case err != nil:
			if ctx.Err() != nil {
				run.Unstarted = len(due) - i
				break loop
			}
			run.Failed++
			kept = append(kept, v)
		case !st.RecordedPresent && st.OtherVersions == 0:
			run.Released++
			released = append(released, v)
		case st.OtherCurrent || !st.RecordedPresent || v.Referenced:
			run.Unexpected++
			kept = append(kept, v)
		case st.RecordedCurrent:
			// The member's delete never hid it, so the lifecycle clock has not started.
			if err := s.blobs.Delete(v.TenantID, v.BlobKey); err != nil {
				run.Failed++
			} else {
				run.Rehidden++
			}
			kept = append(kept, v)
		default:
			run.Waiting++
			kept = append(kept, v)
		}
		if len(released)+len(kept) >= sweepCheckpointEvery {
			if err := flush(); err != nil {
				return run, err
			}
		}
	}
	return run, flush()
}

// logRetainedExpiry reports one run's counts (never keys, orgs or people).
func logRetainedExpiry(run retainedExpiryRun, err error) {
	if err != nil {
		log.Printf("[ATTACHMENTS] retained version expiry incomplete (retrying next sweep): %v", err)
	}
	if run == (retainedExpiryRun{}) {
		return
	}
	log.Printf("[ATTACHMENTS] retained version expiry: released=%d rehidden=%d waiting=%d unexpected=%d invalid=%d failed=%d unstarted=%d",
		run.Released, run.Rehidden, run.Waiting, run.Unexpected, run.Invalid, run.Failed, run.Unstarted)
}
