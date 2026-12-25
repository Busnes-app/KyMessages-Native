package api

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// erasureLate is how long an erasure may have rows left before the log and /readyz say so. Without
// failures even a very large one takes minutes.
const erasureLate = time.Hour

const erasureAlertEvery = 5 * time.Minute

// finishErasure works through the batches of one erasure until nothing is left or ctx ends. What
// is left then stays recorded, and ContinueErasures goes on.
func (s *Server) finishErasure(ctx context.Context, userID string) error {
	for {
		_, open, err := s.store.Chat().EraseNext(ctx, userID)
		if err != nil {
			return err
		}
		if !open {
			// Records the erasure complete at once when no file is left to wait for.
			return s.store.Chat().ClearPendingBlobDeletes(ctx, nil)
		}
	}
}

// ContinueErasures goes on with every open erasure, one batch of each in turn, while held. An
// erasure whose batch fails is left alone until the next run, so it holds up no other.
func (s *Server) ContinueErasures(ctx context.Context, held func() bool) error {
	open, err := s.store.Chat().OpenErasures(ctx)
	if err != nil || len(open) == 0 {
		return err
	}
	var failed error
	var stuck []store.OpenErasure
	for len(open) > 0 && ctx.Err() == nil && held() {
		var left []store.OpenErasure
		for i, e := range open {
			if ctx.Err() != nil {
				left = append(left, open[i:]...)
				break
			}
			_, more, err := s.store.Chat().EraseNext(ctx, e.OwnerID)
			if err == nil && !more {
				err = s.store.Chat().ClearPendingBlobDeletes(ctx, nil)
			}
			if err != nil && ctx.Err() == nil {
				failed, stuck = err, append(stuck, e)
			} else if more {
				left = append(left, e)
			}
		}
		open = left
	}
	open = append(open, stuck...)
	if len(open) == 0 {
		return nil
	}
	oldest := slices.MinFunc(open, func(a, b store.OpenErasure) int { return a.Since.Compare(b.Since) })
	if age := time.Since(oldest.Since); age >= erasureLate && time.Since(s.erasureAlert) >= erasureAlertEvery {
		s.erasureAlert = time.Now()
		log.Printf("[ERASURE] ALERT: the erasure of user %s has waited %s (%d open): %v", oldest.OwnerID, age.Round(time.Minute), len(open), errOrEmpty(failed))
	}
	return failed
}
