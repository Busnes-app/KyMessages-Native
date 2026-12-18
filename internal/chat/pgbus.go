package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// NumPGShards spreads NOTIFY fan-out across 16 channels to avoid single-channel contention.
	NumPGShards = 16
	// UserBusChannel carries targeted user control events (auth.revoked, read.sync, membership).
	UserBusChannel = "km_user_bus"
	// MaxNotifyBytes keeps every pg_notify payload below PostgreSQL's 8000-byte limit.
	MaxNotifyBytes = 7600
)

// Notifier emits PostgreSQL NOTIFY statements (satisfied by store.Store).
type Notifier interface {
	Notify(ctx context.Context, channel, payload string) error
}

// ShardChannel returns the deterministic LISTEN/NOTIFY channel name for a room ID.
func ShardChannel(roomID string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(roomID))
	return fmt.Sprintf("km_bus_%d", h.Sum32()%NumPGShards)
}

// PostgresBus fans out real-time events across horizontally scaled KyMessages pods using
// sharded PostgreSQL LISTEN/NOTIFY without requiring Redis or Kafka.
type PostgresBus struct {
	dsn           string
	notifier      Notifier
	callFragments bool
	onReconnect   func()

	readyOnce sync.Once
	ready     chan struct{}
}

// SetReconnectHandler registers a callback invoked after LISTEN re-subscribes following a
// disconnect, so the hub can resync room memberships missed while disconnected.
func (b *PostgresBus) SetReconnectHandler(fn func()) { b.onReconnect = fn }

func NewPostgresBus(dsn string, notifier Notifier) *PostgresBus {
	return &PostgresBus{
		dsn:      dsn,
		notifier: notifier,
		ready:    make(chan struct{}),
	}
}

// EnableCallFragments preserves full call control payloads in multi mode. Configure before Run.
func (b *PostgresBus) EnableCallFragments() { b.callFragments = true }

// Ready returns a channel closed once the initial LISTEN subscriptions are active.
func (b *PostgresBus) Ready() <-chan struct{} {
	return b.ready
}

func encodeNotifyPayload(ev Event) (string, error) {
	b, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}
	if len(b) <= MaxNotifyBytes {
		return string(b), nil
	}
	// Oversized payload: drop full body and signal clients to refetch. The message ID (and Seq)
	// name the row, so an edit of a message a client already holds is fetched again exactly.
	var msg struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(ev.Data, &msg)
	data := map[string]any{"refetch": true}
	if msg.ID != "" && len(msg.ID) <= 128 {
		data["id"] = msg.ID
	}
	slim := Event{
		MembershipGen: ev.MembershipGen,
		Type:          ev.Type,
		RoomID:        ev.RoomID,
		Seq:           ev.Seq,
		UserID:        ev.UserID,
		Data:          MustMarshalData(data),
	}
	b, err = json.Marshal(slim)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (b *PostgresBus) PublishRoom(ctx context.Context, roomID string, ev Event) error {
	if ev.RoomID == "" {
		ev.RoomID = roomID
	}
	return b.publish(ctx, ShardChannel(roomID), ev)
}

func (b *PostgresBus) PublishUser(ctx context.Context, userID string, ev Event) error {
	if ev.UserID == "" {
		ev.UserID = userID
	}
	return b.publish(ctx, UserBusChannel, ev)
}

func (b *PostgresBus) publish(ctx context.Context, channel string, ev Event) error {
	if !b.callFragments {
		payload, err := encodeNotifyPayload(ev)
		if err != nil {
			return err
		}
		return b.notifier.Notify(ctx, channel, payload)
	}
	payloads, err := encodeBusNotifications(ev)
	if err != nil {
		return err
	}
	for _, payload := range payloads {
		if err := b.notifier.Notify(ctx, channel, payload); err != nil {
			return err
		}
	}
	return nil
}

// Run maintains a dedicated PostgreSQL LISTEN session with exponential-backoff reconnect.
func (b *PostgresBus) Run(ctx context.Context, onEvent func(Event)) error {
	backoff := 200 * time.Millisecond
	const maxBackoff = 5 * time.Second

	connectedOnce := false
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := b.listenOnce(ctx, onEvent, connectedOnce)
		connectedOnce = true
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("[CHAT BUS] PostgreSQL LISTEN disconnected (%v); reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (b *PostgresBus) listenOnce(ctx context.Context, onEvent func(Event), isReconnect bool) error {
	conn, err := pgx.Connect(ctx, b.dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = conn.Close(closeCtx)
		cancel()
	}()

	for i := 0; i < NumPGShards; i++ {
		if _, err := conn.Exec(ctx, fmt.Sprintf("LISTEN km_bus_%d", i)); err != nil {
			return fmt.Errorf("listen shard %d: %w", i, err)
		}
	}
	if _, err := conn.Exec(ctx, "LISTEN "+UserBusChannel); err != nil {
		return fmt.Errorf("listen user bus: %w", err)
	}
	b.readyOnce.Do(func() { close(b.ready) })
	if isReconnect && b.onReconnect != nil {
		b.onReconnect()
	}

	var calls callNotifyDecoder
	for {
		notif, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		ev, err := calls.decode(notif.Payload, time.Now())
		if err != nil {
			log.Printf("[CHAT BUS] ignoring malformed notify on %s", notif.Channel)
			continue
		}
		if ev != nil {
			onEvent(*ev)
		}
	}
}
