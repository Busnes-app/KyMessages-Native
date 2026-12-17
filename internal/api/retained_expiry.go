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
	// retainedExpiryBudget bounds one run's bucket work, leaving the sweep time for its drain.
	retainedExpiryBudget = time.Minute
	// retainedReadTimeout bounds one version's read and any hide that follows it, so one slow
	// key cannot use up a run: the attempt is recorded and the next run moves past it.
	retainedReadTimeout = 15 * time.Second
	// retainedRecheckEvery spaces re-reads of a version, attempted or not yet removed.
	retainedRecheckEvery = 6 * time.Hour
	// sweepCheckpointEvery is how many finished items a sweep records per transaction.
	sweepCheckpointEvery = 20
	// sweepCheckpointTimeout bounds recording finished work after the run's context ends; it is
	// the only step that may outlive the run.
	sweepCheckpointTimeout = 10 * time.Second
)

// retainedExpiryRun counts one reconciliation run. Released and Rehidden are completed changes
// (committed releases, acknowledged delete markers); Waiting and Unexpected are observations;
// the rest is unfinished work. Only Released lowers an org's usage; every other outcome keeps the
// version charged and its uploader's provenance for erasure.
type retainedExpiryRun struct {
	Released   int // committed: the bucket showed the recorded version gone and no data left
	Rehidden   int // a delete marker was written over a still-current recorded version
	Waiting    int // observed: still a noncurrent version the lifecycle has not removed
	Unexpected int // observed: another current version (a restore) or a live row; left alone
	Invalid    int // the stored address is invalid: absence cannot be established
	Failed     int // the read or hide failed or ran out of time; retried after the recheck
	Unstarted  int // not attempted because the run's budget ended; still due
	Unrecorded int // attempted, but recording the group failed; retried next run
}

func (r retainedExpiryRun) incomplete() int {
	return r.Invalid + r.Failed + r.Unstarted + r.Unrecorded
}

// reconcileRetainedVersions ends the charge of retained versions the hosted bucket has removed.
// A version becomes eligible once retained for KY_ATTACHMENTS_RETAINED_VERSION_TTL, but its
// charge is released only when a read-only listing shows the recorded version gone and no other
// data under its key. KyMessages never deletes a version here: hosted app keys may not, and the
// bucket's lifecycle rule is what removes it. A recorded version that is still current (its
// hide failed) is hidden again so the lifecycle clock starts; an unexpected current version (a
// restore) is reported and left alone.
//
// ctx bounds every bucket operation, the cell lookup included, and each version gets at most
// retainedReadTimeout of it. Every attempted version is recorded (released, or stamped so the
// next run moves past it), in groups under a short context of their own; once ctx ends no
// further read or hide starts and the rest stay due.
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
		n := len(released) + len(kept)
		if n == 0 {
			return nil
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sweepCheckpointTimeout)
		defer cancel()
		got, err := s.store.Chat().RecordRetainedVersionChecks(cctx, released, kept, now)
		released, kept = released[:0], kept[:0]
		if err != nil {
			run.Unrecorded += n
			return err
		}
		run.Released += got
		return nil
	}
	for i, v := range due {
		if ctx.Err() != nil {
			run.Unstarted = len(due) - i
			break
		}
		if s.checkRetainedVersion(ctx, inspector, v, &run) {
			released = append(released, v)
		} else {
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

// checkRetainedVersion reads one version's bucket state within its own deadline and, when the
// recorded version is still current and unreferenced, hides it within the same deadline. It
// reports whether the charge may be released; it counts every other outcome in run.
func (s *Server) checkRetainedVersion(ctx context.Context, inspector blobs.Versions, v store.RetainedVersionRef, run *retainedExpiryRun) bool {
	rctx, cancel := context.WithTimeout(ctx, s.retainedReadTimeout())
	defer cancel()
	st, err := inspector.VersionState(rctx, v.TenantID, v.BlobKey, v.VersionID)
	switch {
	case errors.Is(err, blobs.ErrInvalidKey):
		run.Invalid++
	case err != nil: // a failed read, or one that ran out of time
		run.Failed++
	case !st.RecordedPresent && st.OtherVersions == 0:
		return true
	case st.OtherCurrent || !st.RecordedPresent || v.Referenced:
		run.Unexpected++
	case st.RecordedCurrent:
		// The member's delete never hid it, so the lifecycle clock has not started. No write
		// starts once the deadline or the run has ended.
		if rctx.Err() != nil {
			run.Failed++
		} else if err := inspector.Hide(rctx, v.TenantID, v.BlobKey); err != nil {
			run.Failed++
		} else {
			run.Rehidden++
		}
	default:
		run.Waiting++
	}
	return false
}

func (s *Server) retainedReadTimeout() time.Duration {
	if s.retainedReadLimit > 0 {
		return s.retainedReadLimit
	}
	return retainedReadTimeout
}

func (s *Server) retainedExpiryBudget() time.Duration {
	if s.retainedBudget > 0 {
		return s.retainedBudget
	}
	return retainedExpiryBudget
}

// logRetainedExpiry reports one run's counts (never keys, orgs or people).
func logRetainedExpiry(run retainedExpiryRun, err error) {
	if err != nil {
		log.Printf("[ATTACHMENTS] retained version expiry incomplete (retrying next sweep): %v", err)
	}
	if run == (retainedExpiryRun{}) {
		return
	}
	log.Printf("[ATTACHMENTS] retained version expiry: released=%d rehidden=%d; observed waiting=%d unexpected=%d; incomplete invalid=%d failed=%d unstarted=%d unrecorded=%d",
		run.Released, run.Rehidden, run.Waiting, run.Unexpected, run.Invalid, run.Failed, run.Unstarted, run.Unrecorded)
}
