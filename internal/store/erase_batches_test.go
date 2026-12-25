package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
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

// waiter returns the query that waits for a lock of tx's, once there is one (PostgreSQL).
func (f *erasureFixture) waiter(t *testing.T, tx *sql.Tx) (query string) {
	t.Helper()
	var pid int
	if err := tx.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		err := f.raw.QueryRow(`SELECT query FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&query)
		if err == nil {
			return query
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
	}
	t.Fatal("nothing waits for the lock")
	return ""
}

// lock is a transaction that holds the rows a SELECT names until it is rolled back (PostgreSQL).
func (f *erasureFixture) lock(t *testing.T, q string, args ...any) *sql.Tx {
	t.Helper()
	tx, err := f.raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if res, err := tx.Exec(f.q(q+` FOR UPDATE`), args...); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n == 0 {
		t.Fatalf("no row to lock: %s", q)
	}
	return tx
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
		states, err := chat.MessageStates(ctx, batchOrg, f.bob.ID, f.hers[room], nil)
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
	chat := f.st.Chat()
	// Her messages were edited once. She has a direct message with bob, and one whose other person is
	// gone, which goes whole like her own room.
	if _, err := f.raw.Exec(`UPDATE messages SET original_body = 'before the edit'`); err != nil {
		t.Fatal(err)
	}
	carol := &store.User{ID: "carol", Username: "carol", SSOProvider: "kyidentity", SSOSubject: "carol", OrgID: batchOrg, Role: "user", Status: "active"}
	if err := f.st.Users().CreateUser(ctx, carol); err != nil {
		t.Fatal(err)
	}
	dms := map[string]string{}
	for _, other := range []*store.User{f.bob, carol} {
		dm, _, err := chat.GetOrCreateDM(ctx, batchOrg, f.alice.ID, other.ID)
		if err != nil {
			t.Fatal(err)
		}
		dms[other.ID] = dm.ID
		for _, u := range []*store.User{f.alice, other} {
			if _, _, err := chat.CreateMessage(ctx, store.CreateMessageParams{TenantID: batchOrg, RoomID: dm.ID, SenderID: u.ID, SenderName: u.DisplayName, Body: "direct", Encoding: store.MessageEncodingPlainV1}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, q := range []string{`UPDATE users SET status = 'deleted' WHERE id = 'carol'`, `UPDATE rooms SET topic = 'about her' WHERE created_by = 'alice'`} {
		if _, err := f.raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	expectDMs := func(when string) {
		t.Helper()
		page, _, err := chat.ListMessages(ctx, store.MessagePageQuery{TenantID: batchOrg, RoomID: dms["bob"], Limit: 10})
		if err != nil || len(page) != 2 {
			t.Fatalf("%s: the direct message with bob: %+v %v", when, page, err)
		}
		for _, m := range page {
			if gone := m.Body == "" && m.OriginalBody == "" && m.SenderName == "" && m.DeletedAt != nil; gone != (m.SenderID == f.alice.ID) {
				t.Fatalf("%s: direct message %+v", when, m)
			}
		}
		for _, id := range []string{dms["carol"], "solo"} {
			if r, err := chat.GetRoom(ctx, batchOrg, id); err == nil && (r.Name != "" || r.Topic != "" || r.DMPairKey != "" || r.ClosedAt == nil) || err != nil && !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s: room that goes whole: %+v %v", when, r, err)
			}
		}
	}
	f.begin(t, f.st)
	if n := f.count(t, `SELECT COUNT(*) FROM messages WHERE sender_id = 'alice' AND body <> ''`); n != 14 {
		t.Fatalf("%d texts after the first step, want all 14 (it must stay short)", n)
	}
	f.expectHidden(t, "first step")
	expectDMs("first step")
	replicas := []store.Store{f.st, f.second}
	batches, repeated := 0, false
	for open := true; open; batches++ {
		if batches > 200 {
			t.Fatal("no end")
		}
		if rooms, next := f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms`), f.count(t, `SELECT SUM(next_seq) FROM user_erasure_rooms`); batches >= 5 && next > 0 && !repeated {
			repeated = true // KyIdentity asks again: neither the work nor its progress starts over
			f.begin(t, f.second)
			if r, n := f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms`), f.count(t, `SELECT SUM(next_seq) FROM user_erasure_rooms`); r != rooms || n != next {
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
		expectDMs(fmt.Sprintf("batch %d", batches))
		// The last batch says so itself, in its transaction: nobody asks for one more.
		left, recorded := f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms`), f.count(t, `SELECT COUNT(*) FROM user_erasure_state WHERE user_id = 'alice' AND rows_erased_at IS NOT NULL`)
		if open != (left > 0) || open != (recorded == 0) {
			t.Fatalf("batch %d: open %v with %d rows of work, recorded %d", batches, open, left, recorded)
		}
		if f.audited(t) != 0 {
			t.Fatal("recorded complete before its rows and files were gone")
		}
	}
	if !repeated {
		t.Fatal("no repeat in between")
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
	for n := range 10 { // nothing to change, only to go through
		if _, _, err := f.st.Chat().CreateMessage(ctx, store.CreateMessageParams{TenantID: batchOrg, RoomID: "bobs", SenderID: f.bob.ID, SenderName: f.bob.DisplayName, Body: fmt.Sprintf("his row %d", n), Encoding: store.MessageEncodingPlainV1}); err != nil {
			t.Fatal(err)
		}
	}
	f.begin(t, f.st)
	left := func() (n [4]int) {
		t.Helper()
		for i, q := range []string{
			`SELECT COUNT(*) FROM messages WHERE sender_id IN ('alice', 'robot') AND body <> ''`,
			`SELECT COUNT(*) FROM attachments WHERE uploader_id = 'alice'`,
			`SELECT COUNT(*) FROM message_reactions WHERE user_id = 'alice'`,
			`SELECT -COALESCE(SUM(next_seq), 0) FROM user_erasure_rooms`, // goes back up with a finished room
		} {
			n[i] = f.count(t, q)
		}
		return n
	}
	for before, open := left(), true; open; {
		var err error
		if _, open, err = f.st.Chat().EraseNext(ctx, f.alice.ID); err != nil {
			t.Fatal(err)
		}
		now := left()
		for i, most := range [4]int{2, 2, 2, 4} { // from 0 to the 4th message: 3 of them
			if before[i]-now[i] > most {
				t.Fatalf("one batch: %v (texts, files, reactions, way gone) before, %v after, want %d at most", before, now, most)
			}
		}
		before = now
	}
	if n := left(); n != [4]int{} {
		t.Fatalf("left out: %v", n)
	}
	f.expectGone(t)
}

// The numbers of a room's messages jump after a restore; an erasure goes on across it, in as many
// batches as there are messages.
func TestErasureCrossesTheJumpOfARestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	if err := f.st.InvalidateRestoredGrants(ctx); err != nil {
		t.Fatal(err)
	}
	for n := range 4 {
		if _, _, err := f.st.Chat().CreateMessage(ctx, store.CreateMessageParams{TenantID: batchOrg, RoomID: "bobs", SenderID: f.alice.ID, SenderName: f.alice.DisplayName, Body: fmt.Sprintf("after it %d", n), Encoding: store.MessageEncodingPlainV1}); err != nil {
			t.Fatal(err)
		}
	}
	f.begin(t, f.st)
	for batches, open := 0, true; open; batches++ {
		if batches == 200 {
			t.Fatalf("not done after %d batches", batches)
		}
		var err error
		if _, open, err = f.st.Chat().EraseNext(ctx, f.alice.ID); err != nil {
			t.Fatal(err)
		}
	}
	f.expectGone(t)
}

// The oldest erasure comes first: the alert and /readyz go by it.
func TestOpenErasuresTheOldestFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	f.begin(t, f.st)
	if err := f.st.Chat().DeactivateForErasure(ctx, batchOrg, f.bob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Chat().BeginErasure(ctx, batchOrg, f.bob); err != nil {
		t.Fatal(err)
	}
	for _, order := range [][2]string{{"bob", "alice"}, {"alice", "bob"}} {
		if _, err := f.raw.Exec(f.q(`UPDATE user_erasure_rooms SET created_at = CASE WHEN owner_user_id = ? THEN 1000 ELSE 2000 END`), order[0]); err != nil {
			t.Fatal(err)
		}
		if open, err := f.st.Chat().OpenErasures(ctx); err != nil || len(open) != 2 || open[0].OwnerID != order[0] || open[1].OwnerID != order[1] || open[0].Since.UnixMilli() != 1000 {
			t.Fatalf("open: %+v %v, want %v", open, err, order)
		}
	}
}

// A file whose message somebody else deletes just as the erasure begins has no row left to go by,
// only the copy the storage retains: that is queued too.
func TestErasureQueuesAFileDeletedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	message, deleted := f.hers["bobs"][0], make(chan error, 1)
	if _, err := f.raw.Exec(`UPDATE attachments SET version_id = 'v1' WHERE id = 'file_bobs_0'`); err != nil {
		t.Fatal(err)
	}
	if f.q("?") == "?" { // one writer at a time: what such a delete writes
		f.begin(t, f.st)
		for _, q := range []string{`INSERT INTO retained_attachment_versions (tenant_id, attachment_id, blob_key, version_id, uploader_id, uploader_provider, uploader_subject, size_bytes, sha256_hex, retained_at)
 SELECT tenant_id, id, blob_key, version_id, uploader_id, '', '', size_bytes, sha256_hex, 1 FROM attachments WHERE id = 'file_bobs_0'`, `DELETE FROM attachments WHERE id = 'file_bobs_0'`} {
			if _, err := f.raw.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		deleted <- nil
	} else { // it has read the message before the first step, and writes after it
		tx := f.lock(t, `SELECT 1 FROM messages WHERE id = ?`, message)
		go func() {
			_, err := f.second.Chat().DeleteMessage(ctx, batchOrg, "bobs", message, f.bob.ID, true)
			deleted <- err
		}()
		f.waiter(t, tx)
		f.begin(t, f.st)
		_ = tx.Rollback()
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM retained_attachment_versions`); n != 1 {
		t.Fatalf("%d retained files, want the deleted one", n)
	}
	for open := true; open; { // without a repeat of the first step, which looks for itself
		var err error
		if _, open, err = f.st.Chat().EraseNext(ctx, f.alice.ID); err != nil {
			t.Fatal(err)
		}
	}
	f.expectGone(t)
}

// Other transactions delete the same rows: the batches lock them in the same order (PostgreSQL).
func TestErasureLocksInTheOrderOfOthers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	next := func(f *erasureFixture, st store.Store) chan error {
		done := make(chan error, 1)
		go func() {
			_, _, err := st.Chat().EraseNext(ctx, f.alice.ID)
			done <- err
		}()
		return done
	}
	onlyUploadsLeft := func(t *testing.T, f *erasureFixture) {
		t.Helper()
		f.begin(t, f.st)
		for f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms WHERE room_id <> ''`) > 0 {
			if _, _, err := f.st.Chat().EraseNext(ctx, f.alice.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The batch stops at the first row, which is held, and has none of the others yet.
	stopsAtTheFirst := func(t *testing.T, f *erasureFixture, tx *sql.Tx, others string, want int) {
		t.Helper()
		done := next(f, f.st)
		f.waiter(t, tx)
		if n := f.count(t, `SELECT COUNT(*) FROM (`+others+` FOR UPDATE SKIP LOCKED) free`); n != want {
			t.Errorf("%d of %d other rows are free while the batch waits for the first", n, want)
		}
		_ = tx.Rollback()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for name, run := range map[string]func(*testing.T, *erasureFixture){
		"uploads": func(t *testing.T, f *erasureFixture) { // as PurgeOrphanAttachments: the oldest first
			onlyUploadsLeft(t, f)
			if _, err := f.raw.Exec(`UPDATE attachments SET created_at = CASE id WHEN 'staged_3' THEN 1 WHEN 'staged_2' THEN 2 ELSE 3 END WHERE uploader_id = 'alice'`); err != nil {
				t.Fatal(err)
			}
			stopsAtTheFirst(t, f, f.lock(t, `SELECT 1 FROM attachments WHERE id = 'staged_3'`), `SELECT 1 FROM attachments WHERE uploader_id = 'alice'`, 3)
		},
		"reactions": func(t *testing.T, f *erasureFixture) {
			onlyUploadsLeft(t, f)
			if _, err := f.raw.Exec(`DELETE FROM attachments WHERE uploader_id = 'alice'`); err != nil {
				t.Fatal(err)
			}
			var first string // written again: the last in the table, the first by its key
			if err := f.raw.QueryRow(`SELECT MIN(message_id) FROM message_reactions`).Scan(&first); err != nil {
				t.Fatal(err)
			}
			for _, q := range []string{`DELETE FROM message_reactions WHERE message_id = ?`, `INSERT INTO message_reactions (message_id, user_id, emoji, created_at) VALUES (?, 'alice', '+1', 1)`} {
				if _, err := f.raw.Exec(f.q(q), first); err != nil {
					t.Fatal(err)
				}
			}
			stopsAtTheFirst(t, f, f.lock(t, `SELECT 1 FROM message_reactions WHERE message_id = ?`, first), `SELECT 1 FROM message_reactions WHERE user_id = 'alice'`, 7)
		},
		"purge after the batch": func(t *testing.T, f *erasureFixture) {
			f.begin(t, f.st)
			f.deleteOrg(t)
			held := f.lock(t, `SELECT 1 FROM messages WHERE id = ?`, f.hers["bobs"][0])
			batch := next(f, f.st)
			f.waiter(t, held)
			var pid int
			if err := f.raw.QueryRow(`SELECT pid FROM pg_locks l JOIN pg_class c ON c.oid = l.relation JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE l.pid IN (SELECT pid FROM pg_stat_activity WHERE cardinality(pg_blocking_pids(pid)) > 0) AND c.relname = 'user_erasure_rooms' AND n.nspname = current_schema() AND l.mode = 'RowShareLock'`).Scan(&pid); err != nil {
				t.Fatal("the batch does not hold its row of the list:", err)
			}
			purged := make(chan error, 1)
			go func() { purged <- f.second.Chat().PurgeTenantRows(ctx, batchOrg) }()
			var waits string
			for end := time.Now().Add(20 * time.Second); waits == "" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				_ = f.raw.QueryRow(`SELECT query FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&waits)
			}
			if !strings.Contains(waits, "user_erasure_rooms") {
				t.Errorf("the purge waits at %q, want at the list, before any row the batch has", waits)
			}
			_ = held.Rollback()
			if err := errors.Join(<-batch, <-purged); err != nil {
				t.Fatal(err)
			}
		},
		"purge before the batch": func(t *testing.T, f *erasureFixture) {
			f.begin(t, f.st)
			f.deleteOrg(t)
			held := f.lock(t, `SELECT 1 FROM messages WHERE id = ?`, f.his["bobs"][0])
			purged := make(chan error, 1)
			go func() { purged <- f.second.Chat().PurgeTenantRows(ctx, batchOrg) }()
			f.waiter(t, held)
			batch := next(f, f.st)
			for end := time.Now().Add(20 * time.Second); f.count(t, `SELECT COUNT(*) FROM pg_stat_activity WHERE query LIKE 'SELECT actor_id, room_id%FOR UPDATE' AND wait_event_type = 'Lock' AND datname = current_database()`) == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the batch does not wait for the purge")
				}
			}
			_ = held.Rollback()
			if err := errors.Join(<-purged, <-batch); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newErasureFixture(t)
			if f.q("?") == "?" {
				t.Skip("SQLite has one writer")
			}
			run(t, f)
			if _, err := f.st.Chat().EraseUser(ctx, batchOrg, f.alice); err != nil {
				t.Fatal(err)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM user_erasure_rooms`) + f.count(t, `SELECT COUNT(*) FROM message_reactions WHERE user_id = 'alice'`) + f.count(t, `SELECT COUNT(*) FROM attachments WHERE uploader_id = 'alice'`); n != 0 {
				t.Errorf("%d rows left", n)
			}
		})
	}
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
	f.waiter(t, tx)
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

// deleteOrg deletes the organization, up to its purge.
func (f *erasureFixture) deleteOrg(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.st.Chat().ApplyTenantLifecycle(ctx, batchOrg, store.TenantStatusDeleted, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Chat().CompleteTenantRevocation(ctx, batchOrg, true); err != nil {
		t.Fatal(err)
	}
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
			f.deleteOrg(t)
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

// A meeting whose room goes whole is gone from the first step: its links end, and the same meeting
// asked for again gets a room of its own, which the batches still to come leave alone.
func TestErasedMeetingIsNotOpenedAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	chat := f.st.Chat()
	if _, err := f.raw.Exec(f.q(`UPDATE tenants SET allow_meeting_guests = 1 WHERE id = ?`), batchOrg); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	past, open := store.MeetingWindow{StartsAt: now - 2000, EndsAt: now - 1000}, store.MeetingWindow{StartsAt: now - 1000, EndsAt: now + 600_000}
	calendar := func(who *store.User, token string) *store.UpsertMeetingResult {
		t.Helper()
		res, err := chat.UpsertMeeting(ctx, store.UpsertMeetingParams{ID: "mtg", TenantID: batchOrg, OrganizerID: who.ID, OrganizerSub: who.SSOSubject, Title: "Title of " + who.ID,
			Windows: []store.MeetingWindow{open}, NewGuestTokens: map[string]store.MeetingGuest{"guest " + who.ID: {TokenHash: token}}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	link := func(who *store.User, token string, w store.MeetingWindow) *store.ChannelMeetingGuestResult {
		t.Helper()
		res, err := chat.EnsureChannelMeetingGuest(ctx, store.ChannelMeetingGuestParams{SourceRoomID: "shared", TenantID: batchOrg, MeetingID: "mtg-shared", OrganizerID: who.ID, Title: "Title of " + who.ID,
			Guest: store.MeetingGuest{GuestKey: "link " + who.ID, TokenHash: token}, Window: w, MaxActive: 5, NowMs: w.StartsAt})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	say := func(room string, who *store.User, text string) string {
		t.Helper()
		m, _, err := chat.CreateMessage(ctx, store.CreateMessageParams{TenantID: batchOrg, RoomID: room, SenderID: who.ID, SenderName: who.DisplayName, Body: text, Encoding: store.MessageEncodingPlainV1})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	old := []string{calendar(f.alice, "t1").Meeting.RoomID, link(f.alice, "t2", past).Meeting.RoomID}
	for _, room := range old {
		for n := range 7 {
			say(room, f.alice, fmt.Sprintf("text %d", n))
		}
	}
	if _, err := f.raw.Exec(f.q(`INSERT INTO meeting_guest_sessions (secret_hash, guest_id, tenant_id, meeting_id, room_id, guest_key, invite_hash, display_name, status, knocked_at, seen_at, expires_at) VALUES ('s', 'visitor', ?, 'mtg', ?, 'guest alice', 't1', 'Visitor', 'admitted', 1, 1, ?)`), batchOrg, old[0], now+600_000); err != nil {
		t.Fatal(err)
	}
	f.begin(t, f.st)
	for _, table := range []string{"meetings", "meeting_windows", "meeting_guests", "meeting_guest_sessions"} {
		if n := f.count(t, `SELECT COUNT(*) FROM `+table); n != 0 {
			t.Errorf("%d rows left in %s after the first step", n, table)
		}
	}
	for _, token := range []string{"t1", "t2"} {
		if _, m, _, err := chat.GetMeetingGuestByTokenHash(ctx, token); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("link %s after the first step: %+v %v, want not found", token, m, err)
		}
	}
	rooms := []string{calendar(f.bob, "t3").Meeting.RoomID, link(f.bob, "t4", open).Meeting.RoomID}
	var kept []string
	for i, room := range rooms {
		if room == old[i] {
			t.Errorf("meeting %d opened the erased room again", i)
		}
		kept = append(kept, say(room, f.bob, "text of bob"))
	}
	for more := true; more; {
		var err error
		if _, more, err = chat.EraseNext(ctx, f.alice.ID); err != nil {
			t.Fatal(err)
		}
	}
	for i := range rooms {
		if n := f.count(t, `SELECT COUNT(*) FROM rooms WHERE id = ?`, old[i]); n != 0 {
			t.Errorf("room %d is still there", i)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM messages WHERE id = ? AND body = 'text of bob'`, kept[i]); n != 1 {
			t.Errorf("bob's message in meeting %d is gone", i)
		}
	}
}

// A request that read the meeting before the first step and writes after it opens nothing either, and
// waits at the room, which the first step locks first, holding nothing of the meeting.
func TestMeetingRequestBesideAnErasure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	calendar := func(f *erasureFixture, who *store.User, _ string) error { // without windows or guests, only its own check stops it
		_, err := f.st.Chat().UpsertMeeting(ctx, store.UpsertMeetingParams{ID: "mtg", TenantID: batchOrg, OrganizerID: who.ID, OrganizerSub: who.SSOSubject, Title: "t"})
		return err
	}
	link := func(f *erasureFixture, who *store.User, token string) error {
		now := time.Now().UnixMilli()
		_, err := f.st.Chat().EnsureChannelMeetingGuest(ctx, store.ChannelMeetingGuestParams{SourceRoomID: "shared", TenantID: batchOrg, MeetingID: "mtg", OrganizerID: who.ID, Title: "t",
			Guest: store.MeetingGuest{GuestKey: "link " + token, TokenHash: token}, Window: store.MeetingWindow{StartsAt: now - 1000, EndsAt: now + 600_000}, MaxActive: 5})
		return err
	}
	for name, c := range map[string]struct {
		open, ask func(f *erasureFixture, who *store.User, token string) error
		gone      bool // the meeting has gone, and that is the answer
	}{
		"calendar":   {calendar, calendar, false},
		"guest link": {link, link, false},
		"end meeting": {calendar, func(f *erasureFixture, _ *store.User, _ string) error {
			_, err := f.st.Chat().CloseMeeting(ctx, batchOrg, "mtg")
			return err
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newErasureFixture(t)
			if f.q("?") == "?" {
				t.Skip("SQLite runs one writer at a time")
			}
			if _, err := f.raw.Exec(f.q(`UPDATE tenants SET allow_meeting_guests = 1 WHERE id = ?`), batchOrg); err != nil {
				t.Fatal(err)
			}
			if err := c.open(f, f.alice, "t1"); err != nil {
				t.Fatal(err)
			}
			var room string
			if err := f.raw.QueryRow(f.q(`SELECT room_id FROM meetings WHERE id = 'mtg'`)).Scan(&room); err != nil {
				t.Fatal(err)
			}
			tx := f.lock(t, `SELECT 1 FROM rooms WHERE id = ?`, room) // the first step, before its commit
			asked := make(chan error, 1)
			go func() { asked <- c.ask(f, f.bob, "t2") }()
			if q := f.waiter(t, tx); !strings.Contains(q, "UPDATE rooms") {
				t.Fatalf("the request waits at %q, want at the room", q)
			}
			if _, err := tx.Exec(`SELECT 1 FROM meetings WHERE id = 'mtg' FOR UPDATE NOWAIT`); err != nil {
				t.Fatal("the request holds the meeting while it waits for the room:", err)
			}
			if _, err := tx.Exec(`DELETE FROM meetings WHERE id = 'mtg'`); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-asked; err == nil || errors.Is(err, store.ErrNotFound) != c.gone {
				t.Fatalf("the request beside it: %v", err)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM room_members WHERE room_id = ? AND user_id = 'bob'`, room); n != 0 {
				t.Error("bob is in the erased room")
			}
			if err := c.open(f, f.bob, "t3"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Guests can still be in the call of a meeting whose host is erased: the first step ends it and
// queues its media room, before the rows that name it go with the room.
func TestErasedMeetingEndsItsCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newErasureFixture(t)
	res, err := f.st.Chat().UpsertMeeting(ctx, store.UpsertMeetingParams{ID: "mtg", TenantID: batchOrg, OrganizerID: f.alice.ID, OrganizerSub: f.alice.SSOSubject, Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	for id, room := range map[string]string{"gone": res.Meeting.RoomID, "stays": "bobs"} {
		for _, q := range []string{
			`INSERT INTO call_sessions (id, tenant_id, room_id, mode, epoch, livekit_room, started_by, started_at, sfu_server, sfu_generation) VALUES ('` + id + `', ?, ?, 'sfu_livekit', 1, 'media_` + id + `', 'bob', 1, 'sfu-a', 3)`,
			`INSERT INTO call_room_owners (tenant_id, room_id, holder, generation, expires_at) VALUES (?, ?, 'replica', 1, 9999999999999)`,
			`INSERT INTO call_seats (tenant_id, room_id, user_id, peer_id, call_id, livekit_room, sfu_server, sfu_generation) VALUES (?, ?, 'visitor', 'peer', '` + id + `', 'media_` + id + `', 'sfu-a', 3)`,
		} {
			if _, err := f.raw.Exec(f.q(q), batchOrg, room); err != nil {
				t.Fatal(err)
			}
		}
	}
	queued := func(when string) {
		t.Helper()
		if n := f.count(t, `SELECT COUNT(*) FROM pending_call_evictions WHERE livekit_room = 'media_gone' AND sfu_server = 'sfu-a' AND sfu_generation = 3 AND peer_id IN ('', 'peer')`); n != 2 {
			t.Errorf("%s: %d entries for the call's media room, want the room and the guest", when, n)
		}
		if n := f.count(t, `SELECT COUNT(*) FROM pending_call_evictions WHERE livekit_room = 'media_stays'`) + f.count(t, `SELECT COUNT(*) FROM call_sessions WHERE id = 'stays' AND ended_at IS NOT NULL`); n != 0 {
			t.Errorf("%s: the call in the room that stays was ended", when)
		}
	}
	f.begin(t, f.st)
	queued("after the first step")
	if n := f.count(t, `SELECT COUNT(*) FROM call_sessions WHERE id = 'gone' AND ended_at IS NULL`) + f.count(t, `SELECT COUNT(*) FROM call_seats WHERE call_id = 'gone'`) + f.count(t, `SELECT COUNT(*) FROM call_room_owners WHERE room_id = ? AND (expires_at <> 0 OR generation <> 2)`, res.Meeting.RoomID); n != 0 {
		t.Errorf("%d rows still keep the call open", n)
	}
	if _, err := f.second.Chat().EraseUser(ctx, batchOrg, f.alice); err != nil {
		t.Fatal(err)
	}
	queued("after the last batch")
}

// An edit or a reaction that is under way when the erasure begins is refused: a reaction written
// after the last batch would stay for good, and an edit would be sent to the others.
func TestWritesBesideAnErasureAreRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, write := range map[string]func(*erasureFixture) error{
		"edit": func(f *erasureFixture) error {
			_, err := f.second.Chat().EditMessage(ctx, batchOrg, "bobs", f.hers["bobs"][0], f.alice.ID, "edited", store.MessageEncodingPlainV1, nil)
			return err
		},
		"reaction": func(f *erasureFixture) error {
			return f.second.Chat().AddReaction(ctx, batchOrg, "bobs", f.his["bobs"][0], f.alice.ID, "late")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newErasureFixture(t)
			if err := write(f); err != nil {
				t.Fatal("before the erasure:", err)
			}
			if _, err := f.raw.Exec(`DELETE FROM message_reactions WHERE emoji = 'late'`); err != nil {
				t.Fatal(err)
			}
			asked := make(chan error, 1)
			if f.q("?") == "?" {
				f.begin(t, f.st)
				asked <- write(f)
			} else {
				// The first step waits for the account's row with every room locked.
				held := f.lock(t, `SELECT 1 FROM users WHERE id = ?`, f.alice.ID)
				begun := make(chan error, 1)
				go func() { _, err := f.st.Chat().BeginErasure(ctx, batchOrg, f.alice); begun <- err }()
				f.waiter(t, held)
				go func() { asked <- write(f) }()
				for end := time.Now().Add(20 * time.Second); f.count(t, `SELECT COUNT(*) FROM pg_stat_activity WHERE query LIKE 'SELECT 1 FROM rooms%SHARE' AND wait_event_type = 'Lock' AND datname = current_database()`) == 0; time.Sleep(10 * time.Millisecond) {
					if len(asked) > 0 || time.Now().After(end) {
						t.Fatal("the write does not wait for the first step")
					}
				}
				_ = held.Rollback()
				if err := <-begun; err != nil {
					t.Fatal(err)
				}
			}
			if err := <-asked; !errors.Is(err, store.ErrNotFound) {
				t.Errorf("beside the erasure: %v, want not found", err)
			}
			if n := f.count(t, `SELECT COUNT(*) FROM message_reactions WHERE emoji = 'late'`); n != 0 {
				t.Errorf("%d reactions written", n)
			}
		})
	}
}
