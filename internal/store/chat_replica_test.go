package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// A replica that has not yet seen a removal must not extend the removed member's access.
func TestChatRoomListIgnoresLaggingReplica(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	primaryCfg := testdb.Config(t)
	if primaryCfg.Driver != "postgres" {
		t.Skip("read replicas exist only on Postgres; set KY_TEST_POSTGRES_DSN")
	}
	replicaCfg := testdb.Config(t)

	seed := func(cfg store.Store) {
		t.Helper()
		room := &store.Room{ID: "rm_lag", Kind: store.RoomKindChannel, Name: "ops", CreatedBy: "u_alice"}
		if err := cfg.Chat().CreateRoom(ctx, room, []string{"u_bob"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := cfg.Chat().CreateMessage(ctx, store.CreateMessageParams{ID: "msg_lag", RoomID: room.ID, SenderID: "u_alice", Body: "invoice"}); err != nil {
			t.Fatal(err)
		}
	}
	replica, err := store.Open(ctx, replicaCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	seed(replica)

	withReplica := primaryCfg
	withReplica.ReadReplicaDSN = replicaCfg.DSN
	st, err := store.Open(ctx, withReplica)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seed(st)
	if _, err := st.Chat().RemoveRoomMember(ctx, store.DefaultTenantID, "rm_lag", "u_bob"); err != nil {
		t.Fatal(err)
	}

	if rooms, err := st.Chat().ListUserRooms(ctx, store.DefaultTenantID, "u_bob"); err != nil || len(rooms) != 0 {
		t.Fatalf("removed member rooms = (%d, %v), want none", len(rooms), err)
	}

}

// The exact-row read reads the primary: it sees an edit a lagging replica has not.
func TestChatGetMessageIgnoresLaggingReplica(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	primaryCfg := testdb.Config(t)
	if primaryCfg.Driver != "postgres" {
		t.Skip("read replicas exist only on Postgres; set KY_TEST_POSTGRES_DSN")
	}
	replicaCfg := testdb.Config(t)
	seed := func(s store.Store) {
		t.Helper()
		room := &store.Room{ID: "rm_lag_get", Kind: store.RoomKindChannel, Name: "ops", CreatedBy: "u_alice"}
		if err := s.Chat().CreateRoom(ctx, room, nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Chat().CreateMessage(ctx, store.CreateMessageParams{ID: "msg_lag_get", RoomID: room.ID, SenderID: "u_alice", Body: "first"}); err != nil {
			t.Fatal(err)
		}
	}
	replica, err := store.Open(ctx, replicaCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	seed(replica)
	withReplica := primaryCfg
	withReplica.ReadReplicaDSN = replicaCfg.DSN
	st, err := store.Open(ctx, withReplica)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seed(st)
	if _, err := st.Chat().EditMessage(ctx, store.DefaultTenantID, "rm_lag_get", "msg_lag_get", "u_alice", "edited", store.MessageEncodingPlainV1, nil); err != nil {
		t.Fatal(err)
	}
	if page, _, err := st.Chat().ListMessages(ctx, store.MessagePageQuery{RoomID: "rm_lag_get", Limit: 10}); err != nil || len(page) != 1 || page[0].Body != "first" {
		t.Fatalf("replica read = %v %v, want the lagging copy (the test's premise)", page, err)
	}
	if m, err := st.Chat().GetMessage(ctx, store.DefaultTenantID, "rm_lag_get", "msg_lag_get"); err != nil || m.Body != "edited" {
		t.Fatalf("GetMessage = %v %v, want the edited row from the primary", m, err)
	}
}

// An export's history read misses nothing a lagging replica has not: neither messages nor that
// there are more of them.
func TestChatListMessagesFromPrimaryIgnoresLaggingReplica(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	primaryCfg := testdb.Config(t)
	if primaryCfg.Driver != "postgres" {
		t.Skip("read replicas exist only on Postgres; set KY_TEST_POSTGRES_DSN")
	}
	replicaCfg := testdb.Config(t)
	seed := func(s store.Store, n int) {
		t.Helper()
		room := &store.Room{ID: "rm_lag_page", Kind: store.RoomKindChannel, Name: "ops", CreatedBy: "u_alice"}
		if err := s.Chat().CreateRoom(ctx, room, nil); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			if _, _, err := s.Chat().CreateMessage(ctx, store.CreateMessageParams{ID: fmt.Sprintf("msg_page_%d", i), RoomID: room.ID, SenderID: "u_alice", Body: "x"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	replica, err := store.Open(ctx, replicaCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	seed(replica, 2)
	withReplica := primaryCfg
	withReplica.ReadReplicaDSN = replicaCfg.DSN
	st, err := store.Open(ctx, withReplica)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seed(st, 6)
	for _, before := range []int64{0, 1000} {
		q := store.MessagePageQuery{RoomID: "rm_lag_page", BeforeSeq: before, Limit: 4}
		if page, more, err := st.Chat().ListMessages(ctx, q); err != nil || len(page) != 2 || more {
			t.Fatalf("before %d: replica read = %d more=%v %v, want the lagging copy (the test's premise)", before, len(page), more, err)
		}
		q.Primary = true
		if page, more, err := st.Chat().ListMessages(ctx, q); err != nil || len(page) != 4 || !more {
			t.Fatalf("before %d: primary read = %d more=%v %v, want 4 and more", before, len(page), more, err)
		}
	}
}

// A room's member list decides whose devices get its keys: a lagging replica must not name
// someone who was removed, nor leave out someone who was added.
func TestChatListRoomMembersIgnoresLaggingReplica(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	primaryCfg := testdb.Config(t)
	if primaryCfg.Driver != "postgres" {
		t.Skip("read replicas exist only on Postgres; set KY_TEST_POSTGRES_DSN")
	}
	replicaCfg := testdb.Config(t)
	seed := func(s store.Store, member string) {
		t.Helper()
		room := &store.Room{ID: "rm_lag_members", Kind: store.RoomKindChannel, Name: "ops", CreatedBy: "u_alice"}
		if err := s.Chat().CreateRoom(ctx, room, []string{member}); err != nil {
			t.Fatal(err)
		}
	}
	replica, err := store.Open(ctx, replicaCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	seed(replica, "u_removed")
	withReplica := primaryCfg
	withReplica.ReadReplicaDSN = replicaCfg.DSN
	st, err := store.Open(ctx, withReplica)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seed(st, "u_added")
	members, err := st.Chat().ListRoomMembers(ctx, store.DefaultTenantID, "rm_lag_members")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range members {
		ids = append(ids, m.UserID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"u_added", "u_alice"}) {
		t.Fatalf("members = %v, want the primary's", ids)
	}
}
