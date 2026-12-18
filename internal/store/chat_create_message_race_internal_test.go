package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// TestCreateMessagePGLockInterleavingRejectsRemovedMember proves deterministically on
// PostgreSQL READ COMMITTED that when a concurrent removal holds the rooms row lock, deletes
// the user from room_members, and bumps rooms.membership_gen before committing, CreateMessage
// blocks on the room row lock first and then takes a fresh READ COMMITTED snapshot for the
// membership check—rejecting the removed user with ErrNotFound, zero inserted messages, and
// zero sequence gap (both fast path and reply/non-fast path).
func TestCreateMessagePGLockInterleavingRejectsRemovedMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sqlSt := st.(*SQLStore)
	if sqlSt.driver != "postgres" {
		t.Skip("PostgreSQL-only lock-interleaving test")
	}

	alice := &User{ID: "u_pg_lock_alice", Username: "pglockalice", Role: "user", Status: "active", SSOProvider: "local"}
	bob := &User{ID: "u_pg_lock_bob", Username: "pglockbob", Role: "user", Status: "active", SSOProvider: "local"}
	for _, u := range []*User{alice, bob} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", u.ID, err)
		}
	}

	cases := []struct {
		name      string
		withReply bool
	}{
		{name: "fast_path", withReply: false},
		{name: "reply_path", withReply: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			roomID := "rm_pg_lock_" + tc.name
			rm := &Room{ID: roomID, TenantID: DefaultTenantID, Kind: RoomKindChannel, Name: tc.name, CreatedBy: alice.ID}
			if err := st.Chat().CreateRoom(ctx, rm, []string{alice.ID, bob.ID}); err != nil {
				t.Fatalf("CreateRoom: %v", err)
			}

			var replyToID string
			var expectedSeq int64
			if tc.withReply {
				seed, created, err := st.Chat().CreateMessage(ctx, CreateMessageParams{
					TenantID:   DefaultTenantID,
					RoomID:     roomID,
					SenderID:   alice.ID,
					SenderName: "Alice",
					Encoding:   MessageEncodingPlainV1,
					Body:       "seed",
				})
				if err != nil || !created {
					t.Fatalf("seed CreateMessage = (%+v, %v, %v)", seed, created, err)
				}
				replyToID = seed.ID
				expectedSeq = seed.Seq
			}

			// Mirror RemoveRoomMemberWithBots inside an open transaction and pause before COMMIT.
			remTx, err := sqlSt.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("BeginTx: %v", err)
			}
			defer func() { _ = remTx.Rollback() }()

			var lockedID string
			if err := remTx.QueryRowContext(ctx,
				`SELECT id FROM rooms WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`,
				DefaultTenantID, roomID,
			).Scan(&lockedID); err != nil {
				t.Fatalf("lock room: %v", err)
			}
			res, err := remTx.ExecContext(ctx,
				`DELETE FROM room_members WHERE tenant_id = $1 AND room_id = $2 AND user_id = $3`,
				DefaultTenantID, roomID, bob.ID,
			)
			if err := oneRow(res, err); err != nil {
				t.Fatalf("delete bob from room_members: %v", err)
			}
			var postGen int64
			if err := remTx.QueryRowContext(ctx,
				`UPDATE rooms SET membership_gen = membership_gen + 1 WHERE tenant_id = $1 AND id = $2 RETURNING membership_gen`,
				DefaultTenantID, roomID,
			).Scan(&postGen); err != nil {
				t.Fatalf("bump membership_gen: %v", err)
			}

			type sendResult struct {
				msg     *Message
				created bool
				err     error
			}
			done := make(chan sendResult, 1)
			go func() {
				msg, created, serr := st.Chat().CreateMessage(ctx, CreateMessageParams{
					TenantID:   DefaultTenantID,
					RoomID:     roomID,
					SenderID:   bob.ID,
					SenderName: "Bob",
					ReplyToID:  replyToID,
					Encoding:   MessageEncodingPlainV1,
					Body:       "post-removal-attempt",
				})
				done <- sendResult{msg: msg, created: created, err: serr}
			}()

			// Wait deterministically until PostgreSQL reports CreateMessage blocked on the room lock.
			deadline := time.Now().Add(5 * time.Second)
			blocked := false
			for time.Now().Before(deadline) {
				select {
				case r := <-done:
					t.Fatalf("CreateMessage returned before removal committed: msg=%+v created=%v err=%v", r.msg, r.created, r.err)
				default:
				}
				var waiting int
				if err := sqlSt.db.QueryRowContext(ctx, `
					SELECT COUNT(*)
					FROM pg_stat_activity
					WHERE datname = current_database()
					  AND pid <> pg_backend_pid()
					  AND wait_event_type = 'Lock'
				`).Scan(&waiting); err != nil {
					t.Fatalf("poll pg_stat_activity: %v", err)
				}
				if waiting > 0 {
					blocked = true
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !blocked {
				t.Fatal("CreateMessage did not block on the rooms row lock within 5s")
			}

			// Confirm CreateMessage is still waiting right before we commit the removal.
			select {
			case r := <-done:
				t.Fatalf("CreateMessage completed before removal commit: msg=%+v created=%v err=%v", r.msg, r.created, r.err)
			default:
			}

			if err := remTx.Commit(); err != nil {
				t.Fatalf("commit removal tx: %v", err)
			}

			select {
			case r := <-done:
				if !errors.Is(r.err, ErrNotFound) {
					t.Fatalf("CreateMessage err = %v, want ErrNotFound (msg=%+v created=%v)", r.err, r.msg, r.created)
				}
				if r.msg != nil || r.created {
					t.Fatalf("CreateMessage = (%+v, %v), want (nil, false)", r.msg, r.created)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for CreateMessage after removal commit")
			}

			var bobCount int
			if err := sqlSt.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM messages WHERE tenant_id = $1 AND room_id = $2 AND sender_id = $3`,
				DefaultTenantID, roomID, bob.ID,
			).Scan(&bobCount); err != nil {
				t.Fatalf("count bob messages: %v", err)
			}
			if bobCount != 0 {
				t.Fatalf("messages inserted by removed user = %d, want 0", bobCount)
			}

			var lastSeq, gotGen int64
			if err := sqlSt.db.QueryRowContext(ctx,
				`SELECT last_seq, membership_gen FROM rooms WHERE tenant_id = $1 AND id = $2`,
				DefaultTenantID, roomID,
			).Scan(&lastSeq, &gotGen); err != nil {
				t.Fatalf("read room state: %v", err)
			}
			if lastSeq != expectedSeq {
				t.Fatalf("rooms.last_seq = %d, want %d (no sequence gap)", lastSeq, expectedSeq)
			}
			if gotGen != postGen {
				t.Fatalf("rooms.membership_gen = %d, want %d", gotGen, postGen)
			}
		})
	}
}

// TestCreateMessageConcurrentRemovalLinearizability races RemoveRoomMemberWithBots against
// CreateMessage (both fast path and reply path) across multiple concurrent iterations and
// asserts strict linearizability: either the send commits strictly before removal
// (msg.RoomMembershipGen < removalGen) or it fails with ErrNotFound with zero messages stored
// and zero sequence gap.
func TestCreateMessageConcurrentRemovalLinearizability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	alice := &User{ID: "u_lin_alice", Username: "linalice", Role: "user", Status: "active", SSOProvider: "local"}
	bob := &User{ID: "u_lin_bob", Username: "linbob", Role: "user", Status: "active", SSOProvider: "local"}
	for _, u := range []*User{alice, bob} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", u.ID, err)
		}
	}

	const iterations = 24
	for i := range iterations {
		withReply := i%2 == 1
		roomID := fmt.Sprintf("rm_lin_%02d", i)
		rm := &Room{ID: roomID, TenantID: DefaultTenantID, Kind: RoomKindChannel, Name: roomID, CreatedBy: alice.ID}
		if err := st.Chat().CreateRoom(ctx, rm, []string{alice.ID, bob.ID}); err != nil {
			t.Fatalf("iter %d CreateRoom: %v", i, err)
		}

		var replyToID string
		var initialSeq int64
		if withReply {
			seed, created, err := st.Chat().CreateMessage(ctx, CreateMessageParams{
				TenantID:   DefaultTenantID,
				RoomID:     roomID,
				SenderID:   alice.ID,
				SenderName: "Alice",
				Encoding:   MessageEncodingPlainV1,
				Body:       "seed",
			})
			if err != nil || !created {
				t.Fatalf("iter %d seed CreateMessage = (%+v, %v, %v)", i, seed, created, err)
			}
			replyToID = seed.ID
			initialSeq = seed.Seq
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)

		var (
			changes []RoomDeparture
			remErr  error
			msg     *Message
			created bool
			msgErr  error
		)
		go func() {
			defer wg.Done()
			<-start
			changes, remErr = st.Chat().RemoveRoomMemberWithBots(ctx, DefaultTenantID, roomID, bob.ID)
		}()
		go func() {
			defer wg.Done()
			<-start
			msg, created, msgErr = st.Chat().CreateMessage(ctx, CreateMessageParams{
				TenantID:   DefaultTenantID,
				RoomID:     roomID,
				SenderID:   bob.ID,
				SenderName: "Bob",
				ReplyToID:  replyToID,
				Encoding:   MessageEncodingPlainV1,
				Body:       fmt.Sprintf("race-%d", i),
			})
		}()
		close(start)
		wg.Wait()

		if remErr != nil || len(changes) != 1 {
			t.Fatalf("iter %d RemoveRoomMemberWithBots = (%+v, %v)", i, changes, remErr)
		}
		removalGen := changes[0].MembershipGen

		msgs, _, err := st.Chat().ListMessages(ctx, MessagePageQuery{TenantID: DefaultTenantID, RoomID: roomID, Limit: 50})
		if err != nil {
			t.Fatalf("iter %d ListMessages: %v", i, err)
		}
		bobMsgs := 0
		for _, m := range msgs {
			if m.SenderID == bob.ID {
				bobMsgs++
			}
		}
		gotRoom, err := st.Chat().GetRoom(ctx, DefaultTenantID, roomID)
		if err != nil {
			t.Fatalf("iter %d GetRoom: %v", i, err)
		}

		if msgErr == nil {
			if !created || msg == nil {
				t.Fatalf("iter %d CreateMessage nil error but created=%v msg=%+v", i, created, msg)
			}
			if msg.RoomMembershipGen >= removalGen {
				t.Fatalf("iter %d (reply=%v): message stamped with post-removal membership_gen %d >= removalGen %d",
					i, withReply, msg.RoomMembershipGen, removalGen)
			}
			if bobMsgs != 1 || gotRoom.LastSeq != initialSeq+1 {
				t.Fatalf("iter %d winning send: bobMsgs=%d lastSeq=%d, want 1 and %d", i, bobMsgs, gotRoom.LastSeq, initialSeq+1)
			}
		} else {
			if !errors.Is(msgErr, ErrNotFound) {
				t.Fatalf("iter %d rejected CreateMessage err = %v, want ErrNotFound", i, msgErr)
			}
			if created || msg != nil {
				t.Fatalf("iter %d rejected CreateMessage returned msg=%+v created=%v", i, msg, created)
			}
			if bobMsgs != 0 || gotRoom.LastSeq != initialSeq {
				t.Fatalf("iter %d rejected send left side effects: bobMsgs=%d lastSeq=%d, want 0 and %d",
					i, bobMsgs, gotRoom.LastSeq, initialSeq)
			}
		}

		// Any send strictly after removal must always be rejected with ErrNotFound.
		lateMsg, lateCreated, lateErr := st.Chat().CreateMessage(ctx, CreateMessageParams{
			TenantID:   DefaultTenantID,
			RoomID:     roomID,
			SenderID:   bob.ID,
			SenderName: "Bob",
			ReplyToID:  replyToID,
			Encoding:   MessageEncodingPlainV1,
			Body:       "after-removal",
		})
		if !errors.Is(lateErr, ErrNotFound) || lateCreated || lateMsg != nil {
			t.Fatalf("iter %d post-removal CreateMessage = (%+v, %v, %v), want ErrNotFound", i, lateMsg, lateCreated, lateErr)
		}
	}
}
