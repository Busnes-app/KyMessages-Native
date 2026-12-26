package blobs

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const mib = 1 << 20

// room asks for room in the background; the channel answers once it is decided.
func room(g *memoryGate, ctx context.Context, person string, bytes int64) (func() (func(), error), func() bool) {
	type answer struct {
		release func()
		err     error
	}
	c := make(chan answer, 1)
	go func() {
		release, err := g.acquire(ctx, person, bytes)
		c <- answer{release, err}
	}()
	synctest.Wait()
	return func() (func(), error) { a := <-c; return a.release, a.err }, func() bool { return len(c) == 1 }
}

func TestMemoryGateLimitsTheServerAndThePerson(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		g := newMemoryGate()
		must := func(person string, bytes int64) func() {
			t.Helper()
			release, err := g.acquire(ctx, person, bytes)
			if err != nil {
				t.Fatalf("%s, %d MiB: %v", person, bytes/mib, err)
			}
			return release
		}
		first := must("ann", 20*mib)
		second, decided := room(g, ctx, "ann", 13*mib)
		if decided() {
			t.Fatal("a person got more than their share")
		}
		others := must("ben", 30*mib) // Ann's wait holds up nobody else
		large, decided := room(g, ctx, "cem", 20*mib)
		small, smallDecided := room(g, ctx, "dan", mib)
		if decided() || smallDecided() {
			t.Fatal("more than the server's room, or a small file overtook a large one")
		}
		first()
		synctest.Wait()
		if !decided() || !smallDecided() {
			t.Fatal("room that came free was not given on")
		}
		others()
		for _, answer := range []func() (func(), error){second, large, small} {
			release, err := answer()
			if err != nil {
				t.Fatal(err)
			}
			release()
		}
		// A file larger than all the room there is goes alone.
		alone := must("ann", 100*mib)
		if _, decided := room(g, ctx, "ben", 1); decided() {
			t.Fatal("a file beside one that fills the server's room")
		}
		alone()
		synctest.Wait()
		if len(g.queue) != 0 {
			t.Fatalf("still waiting: %d", len(g.queue))
		}
	})
}

func TestMemoryGateGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newMemoryGate()
		release, err := g.acquire(context.Background(), "ann", memoryTotal)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := g.acquire(context.Background(), "ben", mib); !errors.Is(err, ErrBusy) || time.Since(start) != memoryWait {
			t.Fatalf("after %s: %v", time.Since(start), err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		gone, _ := room(g, ctx, "ben", mib)
		cancel()
		if _, err := gone(); !errors.Is(err, context.Canceled) {
			t.Fatalf("the reader left: %v", err)
		}
		release()
		if g.used != 0 || len(g.persons) != 0 || len(g.queue) != 0 {
			t.Fatalf("left behind: %d bytes, %v, %d waiting", g.used, g.persons, len(g.queue))
		}
	})
}

// Whoever just had room waits behind the others, and only so many of their files wait at all.
func TestMemoryGateServesEveryone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		g := newMemoryGate()
		release, err := g.acquire(ctx, "ann", memoryTotal)
		if err != nil {
			t.Fatal(err)
		}
		next, _ := room(g, ctx, "ann", memoryTotal)
		for range memoryWaiting - 1 {
			_, _ = room(g, ctx, "ann", memoryTotal)
		}
		start := time.Now()
		if _, err := g.acquire(ctx, "ann", mib); !errors.Is(err, ErrBusy) || time.Since(start) != 0 {
			t.Fatalf("one file too many, after %s: %v", time.Since(start), err)
		}
		ben, benDecided := room(g, ctx, "ben", memoryTotal)
		_, cemDecided := room(g, ctx, "cem", mib)
		release()
		synctest.Wait()
		if !benDecided() || cemDecided() {
			t.Fatal("the next file of the same person went first, or the order was lost")
		}
		release, _ = ben()
		release()
		synctest.Wait()
		if !cemDecided() {
			t.Fatal("the next file of the first person went before one who had none")
		}
		g.mu.Lock()
		if g.queue[0].person != "ann" || len(g.queue) != memoryWaiting {
			t.Errorf("%d waiting", len(g.queue))
		}
		g.mu.Unlock()
		time.Sleep(memoryWait)
		if _, err := next(); !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
	})
}

// One who gives up at the head of the queue holds up nobody behind them.
func TestMemoryGateGoesOnWhenTheFirstLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newMemoryGate()
		if _, err := g.acquire(context.Background(), "ann", 60*mib); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		_, _ = room(g, ctx, "ben", 20*mib)
		_, decided := room(g, context.Background(), "cem", mib)
		if decided() {
			t.Fatal("a small file overtook a large one")
		}
		cancel()
		synctest.Wait()
		if !decided() {
			t.Fatal("still held up")
		}
	})
}

// A file takes its size once: it is opened and sealed where it lies.
func TestSealedFilesTakeOneBuffer(t *testing.T) {
	s, err := NewSealer(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, sealNonceSize+5, 5+SealedOverhead)
	copy(buf[sealNonceSize:], "hello")
	sealed, err := s.sealInPlace("a", buf)
	if err != nil || &sealed[0] != &buf[0] {
		t.Fatalf("sealed into another buffer: %v", err)
	}
	plain, err := s.Open("a", sealed)
	if err != nil || string(plain) != "hello" || &plain[0] != &sealed[sealNonceSize] {
		t.Fatalf("opened into another buffer: %q %v", plain, err)
	}

	st, _, _ := s3Fixture(t)
	st.maxBytes = 8 * mib
	if _, err := st.Put(context.Background(), objectOrgA, "att_large", bytes.NewReader(make([]byte, 8*mib)), 8*mib, PutOptions{Opaque: true}); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f, _, err := st.Open(context.Background(), objectOrgA, "att_large", 8*mib, "reader")
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	// The bucket of this test lies in the same process and copies the object once itself.
	if used := after.TotalAlloc - before.TotalAlloc; used > 20*mib {
		t.Fatalf("opening 8 MiB took %d MiB", used/mib)
	}
}

func TestS3StoreIsBusy(t *testing.T) {
	st, bucket, scratch := s3Fixture(t)
	ctx := context.Background()
	if _, err := st.Put(ctx, objectOrgA, "att_here", strings.NewReader("here"), 1024, PutOptions{Person: "ann"}); err != nil {
		t.Fatal(err)
	}
	if st.memory.used != 0 {
		t.Fatalf("an upload keeps %d bytes", st.memory.used)
	}
	release, err := st.memory.acquire(ctx, "ben", memoryTotal)
	if err != nil {
		t.Fatal(err)
	}
	st.memory.wait = 10 * time.Millisecond
	if _, _, err := st.Open(ctx, objectOrgA, "att_here", 4, "ann"); !errors.Is(err, ErrBusy) {
		t.Fatalf("download: %v", err)
	}
	if _, err := st.Put(ctx, objectOrgA, "att_newer", strings.NewReader("new"), 1024, PutOptions{Person: "ann"}); !errors.Is(err, ErrBusy) || len(bucket.versions(objectOrgA+"/att/att_newer")) != 0 {
		t.Fatalf("upload: %v", err)
	}
	// Whoever left waits for nothing and fetches nothing.
	left, cancel := context.WithCancel(ctx)
	cancel()
	st.memory.wait = time.Hour
	if _, _, err := st.Open(left, objectOrgA, "att_here", 4, "ann"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a reader who left: %v", err)
	}
	release()
	leaving, leave := context.WithCancel(ctx)
	bucket.onGet = func(ctx context.Context) {
		leave()
		select { // the bucket hears it too, and an answer now could still arrive
		case <-ctx.Done():
			panic(http.ErrAbortHandler)
		case <-time.After(5 * time.Second):
		}
	}
	if _, _, err := st.Open(leaving, objectOrgA, "att_here", 4, "ann"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a reader who left during the fetch: %v", err)
	}
	bucket.onGet = nil
	f, _, err := st.Open(ctx, objectOrgA, "att_here", 4, "ann")
	if err != nil {
		t.Fatal(err)
	}
	if st.memory.used != 0 {
		t.Fatalf("a file being sent keeps %d bytes", st.memory.used)
	}
	f.Close()
	assertNoScratch(t, scratch)
}
