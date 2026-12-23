package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// pairPollStore answers a room poll the way it was answered before: GetRoomMember, then
// ListMessages.
type pairPollStore struct{ store.Store }

func (p pairPollStore) Chat() store.ChatStore { return pairPollChat{p.Store.Chat()} }

type pairPollChat struct{ store.ChatStore }

func (c pairPollChat) ListMemberMessagesAfter(ctx context.Context, q store.MessagePageQuery, userID string) ([]*store.Message, bool, error) {
	if _, err := c.GetRoomMember(ctx, q.TenantID, q.RoomID, userID); err != nil {
		return nil, false, err
	}
	return c.ListMessages(ctx, q)
}

func pollRoomFixture(t *testing.T, st store.Store) (roomID, memberTok, outsiderTok string, last int64) {
	t.Helper()
	ctx := context.Background()
	alice, aliceTok := createChatTestUser(t, st, "usr_poll_alice", "pollalice", "user")
	_, outsiderTok = createChatTestUser(t, st, "usr_poll_eve", "polleve", "user")
	room := &store.Room{TenantID: store.DefaultTenantID, Kind: store.RoomKindChannel, Name: "poll", CreatedBy: alice.ID}
	if err := st.Chat().CreateRoom(ctx, room, []string{alice.ID}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		m, _, err := st.Chat().CreateMessage(ctx, store.CreateMessageParams{TenantID: store.DefaultTenantID, RoomID: room.ID, SenderID: alice.ID, Body: fmt.Sprintf("secret %d", i)})
		if err != nil {
			t.Fatal(err)
		}
		last = m.Seq
	}
	return room.ID, aliceTok, outsiderTok, last
}

// GET /api/v1/rooms/{id}/messages?after=N: a non-member gets 404 and no message (also with an
// invalid cursor, as before), a member with nothing new 200 and an empty list, a member the
// new messages; other pages keep their answers.
func TestRoomPollAnswers(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	roomID, memberTok, outsiderTok, last := pollRoomFixture(t, st)
	get := func(tok, query string) (int, string, []*store.Message) {
		rec := doBearerJSON(t, srv, http.MethodGet, "/api/v1/rooms/"+roomID+"/messages"+query, tok, nil, nil)
		var body struct {
			Messages []*store.Message `json:"messages"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, rec.Body.String(), body.Messages
	}
	for _, c := range []struct {
		name, tok, query string
		code, n          int
	}{
		{"member, new messages", memberTok, fmt.Sprintf("?after=%d", last-2), http.StatusOK, 2},
		{"member, nothing new", memberTok, fmt.Sprintf("?after=%d", last), http.StatusOK, 0},
		{"member, newest page", memberTok, "", http.StatusOK, 3},
		{"member, invalid cursor", memberTok, "?after=x", http.StatusBadRequest, 0},
		{"non-member, poll", outsiderTok, "?after=1", http.StatusNotFound, 0},
		{"non-member, nothing new", outsiderTok, fmt.Sprintf("?after=%d", last), http.StatusNotFound, 0},
		{"non-member, invalid cursor", outsiderTok, "?after=x", http.StatusNotFound, 0},
		{"non-member, newest page", outsiderTok, "", http.StatusNotFound, 0},
	} {
		code, body, msgs := get(c.tok, c.query)
		if code != c.code || len(msgs) != c.n {
			t.Errorf("%s: %d with %d messages, want %d with %d: %s", c.name, code, len(msgs), c.code, c.n, body)
		}
		if c.code == http.StatusNotFound && strings.Contains(body, "secret") {
			t.Errorf("%s: a non-member saw a message: %s", c.name, body)
		}
		if c.name == "member, nothing new" && !strings.Contains(body, `"messages":[]`) {
			t.Errorf("%s: %s, want an empty list", c.name, body)
		}
	}
}

// A poll with nothing new takes one statement fewer than membership then list.
func TestRoomPollReadsInOneStatement(t *testing.T) {
	db := testdb.Config(t)
	if db.Driver != "sqlite" {
		t.Skip("statements are counted by the SQLite test driver")
	}
	registerFaultyDriver()
	cfg := newTestConfig(t, db)
	cfg.Database.SQLiteDriver = faultyDriver
	st := openTestStore(t, cfg.Database)
	one := api.NewServer(cfg, st)
	t.Cleanup(one.Close)
	pair := api.NewServer(cfg, pairPollStore{st})
	t.Cleanup(pair.Close)
	roomID, memberTok, _, last := pollRoomFixture(t, st)
	// The fewest statements of a few requests: background work only ever adds some.
	count := func(srv *api.Server, after int64) int {
		least := -1
		for range 5 {
			faults.arm(0)
			rec := doBearerJSON(t, srv, http.MethodGet, fmt.Sprintf("/api/v1/rooms/%s/messages?after=%d", roomID, after), memberTok, nil, nil)
			got := faults.disarm()
			if rec.Code != http.StatusOK {
				t.Fatalf("poll = %d %s", rec.Code, rec.Body)
			}
			if least < 0 || got < least {
				least = got
			}
		}
		return least
	}
	for _, c := range []struct {
		name  string
		after int64
	}{{"nothing new", last}, {"new messages", last - 2}} {
		got, was := count(one, c.after), count(pair, c.after)
		t.Logf("poll, %s: %d statements, %d with membership then list", c.name, got, was)
		if was-got != 1 {
			t.Errorf("poll, %s: %d statements, %d with membership then list: want one fewer", c.name, got, was)
		}
	}
}

// Every room-messages request answers exactly as membership then list did: status, headers and
// the whole body, for a member, a removed member and an outsider, over edited and deleted
// messages, a reaction and an attachment.
func TestRoomPollAnswersAsBefore(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	pair := api.NewServer(cfg, pairPollStore{st})
	t.Cleanup(pair.Close)
	ctx := context.Background()
	roomID, memberTok, outsiderTok, _ := pollRoomFixture(t, st)
	const alice, tenant = "usr_poll_alice", store.DefaultTenantID
	_, removedTok := createChatTestUser(t, st, "usr_poll_bob", "pollbob", "user")
	if err := st.Chat().AddRoomMember(ctx, &store.RoomMember{TenantID: tenant, RoomID: roomID, UserID: "usr_poll_bob", Role: "member"}, ""); err != nil {
		t.Fatal(err)
	}
	edited, _, err := st.Chat().CreateMessage(ctx, store.CreateMessageParams{TenantID: tenant, RoomID: roomID, SenderID: alice, Body: "secret before"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().EditMessage(ctx, tenant, roomID, edited.ID, alice, "secret after", store.MessageEncodingPlainV1, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Chat().AddReaction(ctx, tenant, roomID, edited.ID, "usr_poll_bob", "👍"); err != nil {
		t.Fatal(err)
	}
	deleted, _, err := st.Chat().CreateMessage(ctx, store.CreateMessageParams{TenantID: tenant, RoomID: roomID, SenderID: alice, Body: "secret gone"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().DeleteMessage(ctx, tenant, roomID, deleted.ID, alice, false); err != nil {
		t.Fatal(err)
	}
	att := &store.Attachment{ID: "att_poll_api", TenantID: tenant, RoomID: roomID, UploaderID: alice, BlobKey: "poll-api-key", Filename: "f.bin", MimeType: "application/octet-stream", SizeBytes: 3, SHA256Hex: strings.Repeat("c", 64)}
	if err := st.Chat().CreateAttachment(ctx, att); err != nil {
		t.Fatal(err)
	}
	withFile, _, err := st.Chat().CreateMessage(ctx, store.CreateMessageParams{TenantID: tenant, RoomID: roomID, SenderID: alice, Body: "secret file", AttachmentIDs: []string{att.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Chat().RemoveRoomMember(ctx, tenant, roomID, "usr_poll_bob"); err != nil {
		t.Fatal(err)
	}
	last := withFile.Seq

	queries := []string{"", "?after=1", fmt.Sprintf("?after=%d", edited.Seq-1), fmt.Sprintf("?after=%d", last-1), fmt.Sprintf("?after=%d", last),
		fmt.Sprintf("?after=%d", last+5), "?after=1&limit=2", "?after=1&limit=100", "?after=0", "?after=x", "?after=-1", "?after=1&limit=0",
		"?after=1&limit=101", fmt.Sprintf("?before=%d", last), fmt.Sprintf("?after=1&before=%d", last)}
	sawAll := false
	for who, tok := range map[string]string{"member": memberTok, "removed member": removedTok, "outsider": outsiderTok} {
		for _, q := range queries {
			path := "/api/v1/rooms/" + roomID + "/messages" + q
			now := doBearerJSON(t, srv, http.MethodGet, path, tok, nil, nil)
			was := doBearerJSON(t, pair, http.MethodGet, path, tok, nil, nil)
			if now.Code != was.Code || now.Body.String() != was.Body.String() {
				t.Errorf("%s %s: %d %s, before %d %s", who, q, now.Code, now.Body, was.Code, was.Body)
			}
			for _, h := range []string{"Content-Type", "Cache-Control"} {
				if now.Header().Get(h) != was.Header().Get(h) {
					t.Errorf("%s %s: %s %q, before %q", who, q, h, now.Header().Get(h), was.Header().Get(h))
				}
			}
			if who != "member" && (now.Code != http.StatusNotFound || strings.Contains(now.Body.String(), "secret")) {
				t.Errorf("%s %s: %d %s, want 404 and no message", who, q, now.Code, now.Body)
			}
			if who == "member" && q == "?after=1" {
				body := now.Body.String()
				sawAll = strings.Contains(body, edited.ID) && strings.Contains(body, `"edited_at"`) && strings.Contains(body, deleted.ID) &&
					strings.Contains(body, `"deleted_at"`) && strings.Contains(body, att.ID) && strings.Contains(body, "👍")
			}
		}
	}
	if !sawAll {
		t.Fatal("the member's poll did not carry the edited, deleted, reacted and attached messages")
	}
}
