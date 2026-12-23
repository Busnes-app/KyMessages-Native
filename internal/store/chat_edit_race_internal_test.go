package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// An edit that names a version answers ErrNotFound when the message was deleted while the edit
// waited for its row, and ErrMessageChanged when it was edited. On SQLite the edit waits for the
// one connection instead and starts after the other change.
func TestEditOfAnExpectedVersionTellsADeletionFromAnEdit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := Open(ctx, testdb.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db := st.(*SQLStore)
	room := &Room{Kind: RoomKindChannel, Name: "race", CreatedBy: "u_alice"}
	if err := st.Chat().CreateRoom(ctx, room, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		change string
		want   error
	}{
		{`UPDATE messages SET deleted_at = 5, body = '' WHERE id = ?`, ErrNotFound},
		{`UPDATE messages SET edited_at = 5 WHERE id = ?`, ErrMessageChanged},
		{`DELETE FROM messages WHERE id = ?`, ErrNotFound},
	} {
		m, _, err := st.Chat().CreateMessage(ctx, CreateMessageParams{RoomID: room.ID, SenderID: "u_alice", Encoding: MessageEncodingE2EERoomV1, Body: "v0"})
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, db.rebind(tc.change), m.ID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			original := int64(0)
			_, err := st.Chat().EditMessage(ctx, "", room.ID, m.ID, "u_alice", "v1", MessageEncodingE2EERoomV1, &original)
			done <- err
		}()
		for waiting := 0; db.driver == "postgres" && waiting == 0; time.Sleep(5 * time.Millisecond) {
			if err := db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity
				WHERE datname = current_database() AND pid <> pg_backend_pid() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, tc.want) {
			t.Fatalf("after %q the edit = %v, want %v", tc.change, err, tc.want)
		}
	}
}
