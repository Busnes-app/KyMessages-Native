package api

import (
	"fmt"
	"strconv"
	"testing"
	"time"
)

func TestAttemptLimiterHardCapAndSampledEviction(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		cfgCap      int
		expectedCap int
	}{
		{name: "zero_cap_defaults_to_attemptsCap", cfgCap: 0, expectedCap: attemptsCap},
		{name: "explicit_cap", cfgCap: 256, expectedCap: 256},
		{name: "local_chat_cap", cfgCap: localChatAttemptsCap, expectedCap: localChatAttemptsCap},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := attemptLimiter{m: make(map[string]attemptWindow), cap: tc.cfgCap}
			total := 2 * tc.expectedCap
			for i := 0; i < total; i++ {
				if !l.allow("k:"+strconv.Itoa(i), 5, 5*time.Minute) {
					t.Fatalf("new key %d unexpectedly denied", i)
				}
				if got := len(l.m); got > tc.expectedCap {
					t.Fatalf("after %d distinct keys, len(m)=%d exceeds cap %d", i+1, got, tc.expectedCap)
				}
			}
			if got := len(l.m); got != tc.expectedCap {
				t.Fatalf("after %d distinct live keys, len(m)=%d, want %d", total, got, tc.expectedCap)
			}
		})
	}
}

func TestAttemptLimiterSemanticsAndExpiryReclaim(t *testing.T) {
	t.Parallel()

	l := attemptLimiter{m: make(map[string]attemptWindow), cap: 64}
	// Core allow/deny/blocked/resetIn semantics.
	for i := 1; i <= 3; i++ {
		if !l.allow("user:1", 3, time.Minute) {
			t.Fatalf("attempt %d/3 unexpectedly denied", i)
		}
	}
	if !l.blocked("user:1", 3) {
		t.Fatal("user:1 should report blocked at limit")
	}
	if l.allow("user:1", 3, time.Minute) {
		t.Fatal("attempt 4/3 unexpectedly allowed")
	}
	if left := l.resetIn("user:1"); left <= 0 || left > time.Minute {
		t.Fatalf("resetIn = %v, want (0, 1m]", left)
	}

	// Fill remaining slots with already-expired windows; inserting a new key must reclaim
	// expired entries without evicting the live user:1 entry.
	past := time.Now().Add(-time.Second)
	for i := 0; i < 63; i++ {
		l.m["exp:"+strconv.Itoa(i)] = attemptWindow{count: 1, reset: past}
	}
	if !l.allow("user:fresh", 3, time.Minute) {
		t.Fatal("fresh key denied when expired slots were available")
	}
	if len(l.m) > 64 {
		t.Fatalf("len(m)=%d exceeds cap 64", len(l.m))
	}
	if _, ok := l.m["user:1"]; !ok {
		t.Fatal("live key evicted despite 63 expired entries available")
	}
}

func TestAttemptLimiterAllowO1WhenFullOfLiveEntries(t *testing.T) {
	measure := func(capSize int) time.Duration {
		l := attemptLimiter{m: make(map[string]attemptWindow), cap: capSize}
		for i := 0; i < capSize; i++ {
			l.allow("seed:"+strconv.Itoa(i), 10, 10*time.Minute)
		}
		if len(l.m) != capSize {
			t.Fatalf("seed len=%d, want %d", len(l.m), capSize)
		}
		const probes = 4000
		keys := make([]string, probes)
		for i := range keys {
			keys[i] = "probe:" + strconv.Itoa(i)
		}
		start := time.Now()
		for _, k := range keys {
			l.allow(k, 10, 10*time.Minute)
		}
		elapsed := time.Since(start)
		if len(l.m) > capSize {
			t.Fatalf("len(m)=%d exceeds cap %d", len(l.m), capSize)
		}
		return elapsed / probes
	}

	smallPerOp := measure(512)
	largePerOp := measure(16384) // 32x larger full map
	t.Logf("allow() full-live per-op: cap=512 -> %v, cap=16384 -> %v", smallPerOp, largePerOp)

	// Under O(n) scanning, 32x map size scales ~32x (and costs >100us/op). With O(1) sampled
	// eviction, both stay in the low microseconds regardless of cap.
	if largePerOp > 200*time.Microsecond {
		t.Fatalf("allow() on 16384 full live map too slow (%v/op); expected O(1) bounded work", largePerOp)
	}
	if smallPerOp > 0 && largePerOp > 10*smallPerOp && largePerOp > 25*time.Microsecond {
		t.Fatalf("allow() scaled super-linearly with cap: cap=512=%v/op cap=16384=%v/op", smallPerOp, largePerOp)
	}
}

func BenchmarkAttemptLimiterAllowFullLive(b *testing.B) {
	for _, capSize := range []int{512, 4096, 16384} {
		b.Run(fmt.Sprintf("cap=%d", capSize), func(b *testing.B) {
			l := attemptLimiter{m: make(map[string]attemptWindow), cap: capSize}
			for i := 0; i < capSize; i++ {
				l.allow("seed:"+strconv.Itoa(i), 10, 10*time.Minute)
			}
			keys := make([]string, b.N)
			for i := range keys {
				keys[i] = "bench:" + strconv.Itoa(i)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				l.allow(keys[i], 10, 10*time.Minute)
			}
		})
	}
}
