package sso

import (
	"testing"
	"time"
)

// An unfinished sweep goes on only while no other replica can have finished it meanwhile.
func TestAnUnfinishedSweepIsKeptForAMinute(t *testing.T) {
	t.Parallel()
	k := &KyIdentityClient{}
	for _, tc := range []struct {
		age  time.Duration
		kept bool
	}{{0, true}, {sweepKeptFor + time.Second, false}} {
		s := k.takeSweep("org", true)
		s.members["usr"] = true
		k.keepSweep("org", s, false)
		s.at = s.at.Add(-tc.age)
		if got := k.takeSweep("org", true); got.members["usr"] != tc.kept {
			t.Fatalf("sweep of %s ago kept = %v, want %v", tc.age, got.members["usr"], tc.kept)
		}
	}
}
