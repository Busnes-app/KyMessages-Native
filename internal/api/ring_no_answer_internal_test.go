package api

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// flakyBus refuses the first fail publishes, then records the events it carries.
type flakyBus struct {
	mu   sync.Mutex
	fail int
	sent []chat.Event
}

func (b *flakyBus) PublishRoom(context.Context, string, chat.Event) error { return nil }
func (b *flakyBus) Run(ctx context.Context, _ func(chat.Event)) error {
	<-ctx.Done()
	return nil
}

func (b *flakyBus) PublishUser(_ context.Context, _ string, ev chat.Event) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail > 0 {
		b.fail--
		return errors.New("bus down")
	}
	b.sent = append(b.sent, ev)
	return nil
}

func (b *flakyBus) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sent)
}

// A "No answer" the bus refused is retried on the next passes (the expiry is already final,
// so nothing would report it again), a bounded number of times.
func TestRingNoAnswerRetriesFailedPublish(t *testing.T) {
	bus := &flakyBus{fail: 1}
	s := &Server{chatHub: chat.NewHub(bus)}
	ctx := context.Background()
	call := store.NoAnswerCall{TenantID: "t", RoomID: "r", CallID: "c"}
	s.publishNoAnswer(ctx, []store.NoAnswerCall{call})
	if bus.count() != 0 {
		t.Fatal("published through a failing bus")
	}
	s.publishNoAnswer(ctx, nil) // the next tick
	if bus.count() != 1 {
		t.Fatalf("retry sent %d", bus.count())
	}
	s.publishNoAnswer(ctx, nil)
	if bus.count() != 1 {
		t.Fatalf("sent again after success: %d", bus.count())
	}

	bus.fail = noAnswerTries + 5 // a bus that stays down: given up after noAnswerTries
	s.publishNoAnswer(ctx, []store.NoAnswerCall{call})
	for range noAnswerTries + 2 {
		s.publishNoAnswer(ctx, nil)
	}
	if n := len(s.noAnswerRetry); n != 0 {
		t.Fatalf("still retrying %d", n)
	}
	bus.fail = 0
	s.publishNoAnswer(ctx, nil)
	if bus.count() != 1 {
		t.Fatalf("a dropped report was sent: %d", bus.count())
	}
}
