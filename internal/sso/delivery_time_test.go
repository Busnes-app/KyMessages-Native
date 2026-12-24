package sso_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/google/uuid"
)

// Deliveries are applied one at a time. One that waits for another gives up with its own time, and
// is applied when it comes again.
func TestDeliveryStopsWaitingForAnother(t *testing.T) {
	t.Parallel()
	d := newDirectory(t)
	d.must("user.created", scimUser("first", "user", true, 1))
	started, release := make(chan struct{}), make(chan struct{})
	d.client.OnUserRevoked(func(context.Context, string) error { close(started); <-release; return nil })
	first := make(chan error, 1)
	go func() { first <- d.send("user.deleted", scimUser("first", "user", false, 2)) }()
	<-started

	body := scimUser("second", "user", true, 1)
	h, err := syncauth.Sign([]byte(webhookSecret), time.Now(), "user.created", uuid.NewString(), body)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { second <- d.client.HandleSyncWebhook(ctx, h, body) }()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the waiting delivery = %v, want its deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting delivery outlived its time")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if d.user("second") != nil {
		t.Fatal("the delivery that gave up was applied")
	}
	if err := d.client.HandleSyncWebhook(context.Background(), h, body); err != nil || d.user("second") == nil {
		t.Fatalf("repeat: %v, %v", err, d.user("second"))
	}
}
