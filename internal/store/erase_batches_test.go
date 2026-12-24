package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

const batchOrg = "00000000-0000-4000-8000-0000000000e1"

// erasureFixture is alice, who is erased, with her bot, and bob, who stays, on two replicas.
type erasureFixture struct {
	st, second store.Store
	raw        *sql.DB
	q          func(string) string
	alice, bob *store.User
	hers, his  map[string][]string // message IDs by room
	files      []string            // attachment IDs of alice's
}

func newErasureFixture(t *testing.T) *erasureFixture {
	t.Helper()
	ctx := context.Background()
	cfg := testdb.Config(t)
	f := &erasureFixture{hers: map[string][]string{}, his: map[string][]string{}}
	open := func() store.Store {
		st, err := store.Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	f.st, f.second = open(), open()
	f.raw, f.q = rawDB(t, cfg)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := f.st.Chat().EnsureTenant(ctx, batchOrg)
	must(err)
	user := func(id, provider, org string) *store.User {
		u := &store.User{ID: id, Username: id, DisplayName: "Name of " + id, SSOProvider: provider, SSOSubject: id, OrgID: org, Role: "user", Status: "active"}
		must(f.st.Users().CreateUser(ctx, u))
		return u
	}
	f.alice, f.bob = user("alice", "kyidentity", batchOrg), user("bob", "kyidentity", batchOrg)
	bot := user("robot", "bot", "")
	must(f.st.Agents().CreateAgent(ctx, &store.Agent{ID: "agt", UserID: bot.ID, Username: bot.ID, OwnerUserID: f.alice.ID, TokenHash: "h", TokenState: store.AgentTokenActive, CreatedBy: "admin", CreatedAt: time.Now()}))
	room := func(id string, owner *store.User, members ...*store.User) {
		must(f.st.Chat().CreateRoom(ctx, &store.Room{ID: id, TenantID: batchOrg, Kind: store.RoomKindChannel, Name: "Name of " + id, CreatedBy: owner.ID}, nil))
		for i, u := range members {
			must(f.st.Chat().AddRoomMember(ctx, &store.RoomMember{TenantID: batchOrg, RoomID: id, UserID: u.ID, Role: store.RoomRoleMember, JoinedAt: int64(i + 1)}, ""))
		}
	}
	room("shared", f.alice, f.bob, bot)
	room("bobs", f.bob, f.alice)
	room("solo", f.alice)
	say := func(room string, u *store.User, n int) (id string) {
		m, _, err := f.st.Chat().CreateMessage(ctx, store.CreateMessageParams{TenantID: batchOrg, RoomID: room, SenderID: u.ID, SenderName: u.DisplayName, Body: fmt.Sprintf("text %d of %s", n, u.ID), Encoding: store.MessageEncodingPlainV1})
		must(err)
		if u == f.bob {
			f.his[room] = append(f.his[room], m.ID)
		} else {
			f.hers[room] = append(f.hers[room], m.ID)
		}
		return m.ID
	}
	file := func(id, room, message string, u *store.User) {
		must(f.st.Chat().CreateAttachment(ctx, &store.Attachment{ID: id, TenantID: batchOrg, RoomID: room, UploaderID: u.ID, BlobKey: "blob_" + id, Filename: "f", MimeType: "x", SizeBytes: 5}))
		if message != "" {
			if _, err := f.raw.Exec(f.q(`UPDATE attachments SET message_id = ? WHERE id = ?`), message, id); err != nil {
				t.Fatal(err)
			}
		}
		if u != f.bob {
			f.files = append(f.files, id)
		}
	}
	for n := range 4 {
		for _, r := range []string{"shared", "bobs"} {
			file(fmt.Sprintf("file_%s_%d", r, n), r, say(r, f.alice, n), f.alice)
			his := say(r, f.bob, n)
			must(f.st.Chat().AddReaction(ctx, batchOrg, r, his, f.alice.ID, "+1"))
		}
		say("shared", bot, n)
		file(fmt.Sprintf("file_solo_%d", n), "solo", say("solo", f.alice, n), f.alice)
		file(fmt.Sprintf("staged_%d", n), "bobs", "", f.alice)
	}
	file("bobs_file", "shared", f.his["shared"][0], f.bob)
	return f
}

// begin is the first step as the server runs it.
func (f *erasureFixture) begin(t *testing.T, st store.Store) {
	t.Helper()
	ctx := context.Background()
	if err := st.Chat().DeactivateForErasure(ctx, batchOrg, f.alice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().BeginErasure(ctx, batchOrg, f.alice); err != nil {
		t.Fatal(err)
	}
}

func (f *erasureFixture) count(t *testing.T, q string, args ...any) (n int) {
	t.Helper()
	if err := f.raw.QueryRow(f.q(q), args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// expectHidden checks everything bob can ask for: nothing of alice or her bot, all of his own.
func (f *erasureFixture) expectHidden(t *testing.T, when string) {
	t.Helper()
	ctx := context.Background()
	chat := f.st.Chat()
	for _, room := range []string{"shared", "bobs"} {
		own := func(m *store.Message) {
			t.Helper()
			mine := m.SenderID == f.bob.ID
			if gone := m.Body == "" && m.OriginalBody == "" && m.SenderName == "" && m.DeletedAt != nil && len(m.Attachments) == 0; gone == mine {
				t.Fatalf("%s: message of %s in %s: %+v", when, m.SenderID, room, m)
			}
			if len(m.Reactions) != 0 {
				t.Fatalf("%s: reactions %+v", when, m.Reactions)
			}
		}
		page, _, err := chat.ListMessages(ctx, store.MessagePageQuery{TenantID: batchOrg, RoomID: room, Limit: 100})
		if err != nil || len(page) != len(f.hers[room])+len(f.his[room]) {
			t.Fatalf("%s: %d messages in %s, %v", when, len(page), room, err)
		}
		poll, _, err := chat.ListMemberMessagesAfter(ctx, store.MessagePageQuery{TenantID: batchOrg, RoomID: room, AfterSeq: 1, Limit: 100}, f.bob.ID)
		if err != nil || len(poll) != len(page)-1 {
			t.Fatalf("%s: %d messages polled in %s, %v", when, len(poll), room, err)
		}
		for _, m := range append(page, poll...) {
			own(m)
		}
		for _, id := range append(slices.Clone(f.hers[room]), f.his[room]...) {
			m, err := chat.GetMessage(ctx, batchOrg, room, id)
			if err != nil {
				t.Fatal(when, err)
			}
			own(m)
		}
		states, err := chat.MessageStates(ctx, batchOrg, f.bob.ID, f.hers[room])
		if err != nil || len(states) != len(f.hers[room]) {
			t.Fatalf("%s: states %+v %v", when, states, err)
		}
		for _, s := range states {
			if !s.Deleted {
				t.Fatalf("%s: search still finds %s", when, s.ID)
			}
		}
		if err := chat.AddReaction(ctx, batchOrg, room, f.hers[room][3], f.bob.ID, "+1"); err == nil {
			t.Fatalf("%s: reaction to an erased message", when)
		}
		ms, err := chat.ListRoomMembers(ctx, batchOrg, room)
		if err != nil || len(ms) != 1 || ms[0].UserID != f.bob.ID || ms[0].Role != store.RoomRoleOwner {
			t.Fatalf("%s: members of %s: %+v %v", when, room, ms, err)
		}
	}
	for _, id := range f.files {
		if a, err := chat.GetAttachment(ctx, batchOrg, id); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: file %+v, %v", when, a, err)
		}
	}
	if as, err := chat.ListMessageAttachments(ctx, batchOrg, "bobs", f.hers["bobs"][3]); err != nil || len(as) != 0 {
		t.Fatalf("%s: files of a message: %+v %v", when, as, err)
	}
	if _, err := chat.GetAttachment(ctx, batchOrg, "bobs_file"); err != nil {
		t.Fatalf("%s: bob's file: %v", when, err)
	}
	if r, err := chat.GetRoom(ctx, batchOrg, "solo"); err == nil && (r.Name != "" || !r.IsPrivate || r.ClosedAt == nil) || err != nil && !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("%s: her own room: %+v %v", when, r, err)
	}
	for _, id := range []string{f.alice.ID, "robot"} {
		if _, err := f.st.Users().GetUserByID(ctx, id); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: account of %s: %v", when, id, err)
		}
	}
}

func (f *erasureFixture) expectGone(t *testing.T) {
	t.Helper()
	for name, q := range map[string]string{
		"texts or names": `SELECT COUNT(*) FROM messages WHERE sender_id IN ('alice', 'robot') AND (body <> '' OR original_body <> '' OR sender_name <> '' OR deleted_at IS NULL)`,
		"reactions":      `SELECT COUNT(*) FROM message_reactions WHERE user_id IN ('alice', 'robot')`,
		"files":          `SELECT COUNT(*) FROM attachments WHERE uploader_id IN ('alice', 'robot')`,
		"rooms":          `SELECT COUNT(*) FROM rooms WHERE id = 'solo'`,
		"messages there": `SELECT COUNT(*) FROM messages WHERE room_id = 'solo'`,
		"open work":      `SELECT COUNT(*) FROM user_erasure_rooms`,
	} {
		if n := f.count(t, q); n != 0 {
			t.Errorf("%d %s left", n, name)
		}
	}
	if n := f.count(t, `SELECT COUNT(*) FROM pending_blob_deletes WHERE user_id = 'alice' AND uploader_id = 'alice'`); n != len(f.files) {
		t.Errorf("%d files queued, want %d", n, len(f.files))
	}
}

func (f *erasureFixture) audited(t *testing.T) int {
	t.Helper()
	_, n, err := f.st.Audit().ListAuditRecords(context.Background(), 0, 10, "sso.user_erased")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// From the commit of the first step nobody sees anything of the person, however long the batches
// take, whichever replica does them and whatever is repeated meanwhile.
func TestErasureIsHiddenFromItsFirstStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	f.begin(t, f.st)
	if n := f.count(t, `SELECT COUNT(*) FROM messages WHERE sender_id = 'alice' AND body <> ''`); n != 12 {
		t.Fatalf("%d texts after the first step, want all 12 (it must stay short)", n)
	}
	f.expectHidden(t, "first step")
	replicas := []store.Store{f.st, f.second}
	batches := 0
	for open := true; open; batches++ {
		if batches > 200 {
			t.Fatal("no end")
		}
		if batches == 5 { // KyIdentity asks again: neither the work nor its progress starts over
			rooms, next := f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms`), f.count(t, `SELECT SUM(next_seq) FROM user_erasure_rooms`)
			f.begin(t, f.second)
			if r, n := f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms`), f.count(t, `SELECT SUM(next_seq) FROM user_erasure_rooms`); r != rooms || n != next || next == 0 {
				t.Fatalf("a repeat changed the work: %d rooms at %d, before %d at %d", r, n, rooms, next)
			}
		}
		if err := f.st.Chat().ClearPendingBlobDeletes(ctx, nil); err != nil {
			t.Fatal(err)
		}
		var err error
		if _, open, err = replicas[batches%2].Chat().EraseNext(ctx, f.alice.ID); err != nil {
			t.Fatal(err)
		}
		f.expectHidden(t, fmt.Sprintf("batch %d", batches))
		if f.audited(t) != 0 {
			t.Fatal("recorded complete before its rows and files were gone")
		}
	}
	f.expectGone(t)
	f.begin(t, f.st) // a late repeat finds it done and lists nothing again
	f.expectGone(t)
	refs, err := f.st.Chat().PendingBlobDeletes(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.Chat().ClearPendingBlobDeletes(ctx, refs); err != nil || f.audited(t) != 1 {
		t.Fatalf("not recorded complete once: %v", err)
	}
}

// A batch changes at most erasureRows messages (2 in these tests), also where every one is the
// person's, and the next one goes on right behind it.
func TestErasureBatchIsLimitedByTheRowsItChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	for n := range 7 {
		if _, _, err := f.st.Chat().CreateMessage(ctx, store.CreateMessageParams{TenantID: batchOrg, RoomID: "bobs", SenderID: f.alice.ID, SenderName: f.alice.DisplayName, Body: fmt.Sprintf("in a row %d", n), Encoding: store.MessageEncodingPlainV1}); err != nil {
			t.Fatal(err)
		}
	}
	f.begin(t, f.st)
	left := func() int {
		t.Helper()
		return f.count(t, `SELECT COUNT(*) FROM messages WHERE sender_id IN ('alice', 'robot') AND body <> ''`)
	}
	for before, open := left(), true; open; {
		var err error
		if _, open, err = f.st.Chat().EraseNext(ctx, f.alice.ID); err != nil {
			t.Fatal(err)
		}
		now := left()
		if before-now > 2 {
			t.Fatalf("one batch changed %d messages, want 2 at most", before-now)
		}
		before = now
	}
	if n := left(); n != 0 {
		t.Fatalf("%d messages were left out", n)
	}
	f.expectGone(t)
}

// With no file to wait for, only the open rows keep an erasure from being recorded complete.
func TestOpenErasureIsNotRecordedComplete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	if _, err := f.raw.Exec(`DELETE FROM attachments`); err != nil {
		t.Fatal(err)
	}
	f.begin(t, f.st)
	if err := f.st.Chat().ClearPendingBlobDeletes(ctx, nil); err != nil || f.audited(t) != 0 {
		t.Fatalf("recorded complete with rows left: %v", err)
	}
	if open, err := f.st.Chat().OpenErasures(ctx); err != nil || len(open) != 1 || open[0].OwnerID != f.alice.ID || time.Since(open[0].Since) > time.Minute {
		t.Fatalf("open erasures: %+v %v", open, err)
	}
	if _, err := f.st.Chat().EraseUser(ctx, batchOrg, f.alice); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Chat().ClearPendingBlobDeletes(ctx, nil); err != nil || f.audited(t) != 1 {
		t.Fatalf("not recorded complete: %v", err)
	}
}

// Both people of a room are erased at once by several workers; the room goes with the second.
func TestTwoErasuresOfOneRoomAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	for _, u := range []*store.User{f.alice, f.bob} {
		if err := f.st.Chat().DeactivateForErasure(ctx, batchOrg, u.ID); err != nil {
			t.Fatal(err)
		}
	}
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	for _, st := range []store.Store{f.st, f.second} {
		for _, u := range []*store.User{f.alice, f.bob} {
			wg.Add(1)
			go func() { defer wg.Done(); _, err := st.Chat().EraseUser(ctx, batchOrg, u); errs <- err }()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	for _, table := range []string{"messages", "message_reactions", "attachments", "rooms", "room_members", "user_erasure_rooms"} {
		if n := f.count(t, `SELECT COUNT(*) FROM `+table); n != 0 {
			t.Errorf("%d rows left in %s", n, table)
		}
	}
	if n := f.count(t, `SELECT COUNT(*) FROM pending_blob_deletes`); n != len(f.files)+1 {
		t.Errorf("%d files queued, want %d", n, len(f.files)+1)
	}
}

// A batch that PostgreSQL ends because of a deadlock is done again by the next call.
func TestErasureGoesOnAfterADeadlock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	if f.q("?") == "?" {
		t.Skip("SQLite has one writer")
	}
	f.begin(t, f.st)
	for f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms WHERE room_id <> ''`) > 0 {
		if _, _, err := f.st.Chat().EraseNext(ctx, f.alice.ID); err != nil {
			t.Fatal(err)
		}
	}
	// Next are her staged files, then her reactions. The other transaction locks them the other way
	// round, and waits longer before it looks for a deadlock.
	tx, err := f.raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	lock := func(q string) {
		t.Helper()
		if _, err := tx.Exec(q); err != nil {
			t.Error(err)
		}
	}
	lock(`SET LOCAL deadlock_timeout = '1min'`)
	lock(`SELECT 1 FROM message_reactions WHERE user_id = 'alice' FOR UPDATE`)
	type answer struct {
		open bool
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		_, open, err := f.st.Chat().EraseNext(ctx, f.alice.ID)
		done <- answer{open, err}
	}()
	for f.count(t, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	lock(`SELECT 1 FROM attachments WHERE uploader_id = 'alice' FOR UPDATE`)
	if a := <-done; a.err != nil || !a.open {
		t.Fatalf("after the deadlock: %+v, want no error and the erasure open", a)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM attachments WHERE uploader_id = 'alice'`); n != 4 {
		t.Fatalf("%d staged files, want all 4: the batch was undone", n)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Chat().EraseUser(ctx, batchOrg, f.alice); err != nil {
		t.Fatal(err)
	}
	f.expectGone(t)
}

// What somebody else deletes during an erasure is no obstacle: a room, or the organization.
func TestErasureEndsWhenItsRoomOrOrgIsDeletedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, remove := range map[string]func(*testing.T, *erasureFixture){
		"room": func(t *testing.T, f *erasureFixture) {
			for _, table := range []string{"messages WHERE room_id", "room_members WHERE room_id", "rooms WHERE id"} { // SQLite cascades only on the store's connections
				if _, err := f.raw.Exec(`DELETE FROM ` + table + ` = 'bobs'`); err != nil {
					t.Fatal(err)
				}
			}
		},
		"organization": func(t *testing.T, f *erasureFixture) {
			if _, err := f.st.Chat().ApplyTenantLifecycle(ctx, batchOrg, store.TenantStatusDeleted, 1); err != nil {
				t.Fatal(err)
			}
			if err := f.st.Chat().CompleteTenantRevocation(ctx, batchOrg, true); err != nil {
				t.Fatal(err)
			}
			if err := f.st.Chat().PurgeTenantRows(ctx, batchOrg); err != nil {
				t.Fatal(err)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms`); n != 0 {
				t.Errorf("%d rows of work left by the purge", n)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newErasureFixture(t)
			f.begin(t, f.st)
			for range 2 {
				if _, _, err := f.st.Chat().EraseNext(ctx, f.alice.ID); err != nil {
					t.Fatal(err)
				}
			}
			remove(t, f)
			if _, err := f.second.Chat().EraseUser(ctx, batchOrg, f.alice); err != nil {
				t.Fatal(err)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms`) + f.count(t, `SELECT COUNT(*) FROM messages WHERE sender_id = 'alice' AND body <> ''`); n != 0 {
				t.Errorf("%d rows left", n)
			}
		})
	}
}

// After a restore nothing counts as erased because the backup says so: the erased list is applied
// again, and each erasure looks for what is left. Work the backup left open stays hidden.
func TestRestoredErasuresAreCheckedAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	restore := func() {
		t.Helper()
		if err := f.st.(*store.SQLStore).InvalidateRestoredGrants(ctx); err != nil {
			t.Fatal(err)
		}
	}
	f.begin(t, f.st)
	restore()
	f.expectHidden(t, "restored with open work")
	if _, err := f.st.Chat().EraseUser(ctx, batchOrg, f.alice); err != nil {
		t.Fatal(err)
	}
	f.expectGone(t)
	if _, err := f.raw.Exec(`UPDATE messages SET body = 'left', deleted_at = NULL WHERE sender_id = 'alice'`); err != nil {
		t.Fatal(err)
	}
	restore()
	f.begin(t, f.st)
	f.expectHidden(t, "restored as erased")
	if _, err := f.st.Chat().EraseUser(ctx, batchOrg, f.alice); err != nil {
		t.Fatal(err)
	}
	f.expectGone(t)
}
