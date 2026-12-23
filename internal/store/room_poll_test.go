package store_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// A room poll (ListMemberMessagesAfter) answers as GetRoomMember followed by ListMessages:
// ErrNotFound and no message for anyone who is not a current member (never a member, removed,
// a bot whose owner is not in the room, another org), and for a member the same page, reactions,
// edits, deletions and attachments included,
// an empty one when nothing is new.
func TestRoomPollAnswersAsMembershipThenList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := openTestStore(t)
	chat := st.Chat()
	const org, otherOrg = "t_poll", "t_poll_other"
	for _, id := range []string{org, otherOrg} {
		if _, err := chat.EnsureTenant(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"u_poll_alice", "u_poll_bob", "u_poll_eve", "u_poll_gone", "u_poll_owner", "u_poll_bot"} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Role: "user", Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Agents().CreateAgent(ctx, &store.Agent{ID: "agt_poll", UserID: "u_poll_bot", Username: "u_poll_bot",
		OwnerUserID: "u_poll_owner", TokenHash: "hash-poll-bot", TokenState: store.AgentTokenActive, CreatedBy: "u_poll_owner", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	room := &store.Room{TenantID: org, Kind: store.RoomKindChannel, Name: "poll", CreatedBy: "u_poll_alice"}
	if err := chat.CreateRoom(ctx, room, []string{"u_poll_alice", "u_poll_bob", "u_poll_gone", "u_poll_bot"}); err != nil {
		t.Fatal(err)
	}
	var last int64
	for i := 0; i < 5; i++ {
		m, _, err := chat.CreateMessage(ctx, store.CreateMessageParams{TenantID: org, RoomID: room.ID, SenderID: "u_poll_alice", Body: fmt.Sprintf("m%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		last = m.Seq
		if i == 3 {
			if err := chat.AddReaction(ctx, org, room.ID, m.ID, "u_poll_bob", "👍"); err != nil {
				t.Fatal(err)
			}
		}
	}
	// An edited message, a deleted one and one with an attachment, past the first.
	edited, _, err := chat.CreateMessage(ctx, store.CreateMessageParams{TenantID: org, RoomID: room.ID, SenderID: "u_poll_alice", Body: "before"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chat.EditMessage(ctx, org, room.ID, edited.ID, "u_poll_alice", "after", store.MessageEncodingPlainV1, nil); err != nil {
		t.Fatal(err)
	}
	deleted, _, err := chat.CreateMessage(ctx, store.CreateMessageParams{TenantID: org, RoomID: room.ID, SenderID: "u_poll_alice", Body: "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chat.DeleteMessage(ctx, org, room.ID, deleted.ID, "u_poll_alice", false); err != nil {
		t.Fatal(err)
	}
	att := &store.Attachment{ID: "att_poll", TenantID: org, RoomID: room.ID, UploaderID: "u_poll_alice", BlobKey: "poll-key", Filename: "f.bin", MimeType: "application/octet-stream", SizeBytes: 3, SHA256Hex: strings.Repeat("b", 64)}
	if err := chat.CreateAttachment(ctx, att); err != nil {
		t.Fatal(err)
	}
	withFile, _, err := chat.CreateMessage(ctx, store.CreateMessageParams{TenantID: org, RoomID: room.ID, SenderID: "u_poll_alice", Body: "file", AttachmentIDs: []string{att.ID}})
	if err != nil {
		t.Fatal(err)
	}
	last = withFile.Seq
	// u_poll_gone leaves. The bot's row stays, but its owner is not in the room, so it is not a
	// current member (currentMemberSQL).
	if _, err := chat.RemoveRoomMember(ctx, org, room.ID, "u_poll_gone"); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name   string
		tenant string
		user   string
		after  int64
		limit  int
		member bool
	}{
		{"member, new messages", org, "u_poll_bob", 1, 50, true},
		{"member, more than a page", org, "u_poll_bob", 1, 2, true},
		{"member, nothing new", org, "u_poll_bob", last, 50, true},
		{"member, cursor ahead", org, "u_poll_bob", last + 10, 50, true},
		{"never a member", org, "u_poll_eve", 1, 50, false},
		{"removed member", org, "u_poll_gone", 1, 50, false},
		{"bot whose owner is not in the room", org, "u_poll_bot", 1, 50, false},
		{"member, other org", otherOrg, "u_poll_bob", 1, 50, false},
	} {
		q := store.MessagePageQuery{TenantID: c.tenant, RoomID: room.ID, AfterSeq: c.after, Limit: c.limit}
		got, more, err := chat.ListMemberMessagesAfter(ctx, q, c.user)
		_, memberErr := chat.GetRoomMember(ctx, c.tenant, room.ID, c.user)
		if !c.member {
			if !errors.Is(err, store.ErrNotFound) || got != nil || !errors.Is(memberErr, store.ErrNotFound) {
				t.Errorf("%s: %d messages, %v (GetRoomMember: %v), want ErrNotFound and none", c.name, len(got), err, memberErr)
			}
			continue
		}
		if err != nil || memberErr != nil {
			t.Fatalf("%s: %v (GetRoomMember: %v)", c.name, err, memberErr)
		}
		want, wantMore, err := chat.ListMessages(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) || more != wantMore {
			t.Errorf("%s: %+v more=%v, ListMessages gives %+v more=%v", c.name, got, more, want, wantMore)
		}
		if got == nil {
			t.Errorf("%s: nil list, want an empty one", c.name)
		}
		if c.name == "member, new messages" {
			seen := map[string]*store.Message{}
			for _, m := range got {
				seen[m.ID] = m
			}
			if m := seen[edited.ID]; m == nil || m.EditedAt == nil || m.Body != "after" {
				t.Errorf("%s: edited message %+v", c.name, m)
			}
			if m := seen[deleted.ID]; m == nil || m.DeletedAt == nil {
				t.Errorf("%s: deleted message %+v", c.name, m)
			}
			if m := seen[withFile.ID]; m == nil || len(m.Attachments) != 1 || m.Attachments[0].ID != att.ID {
				t.Errorf("%s: message with a file %+v", c.name, m)
			}
		}
	}
	if _, _, err := chat.ListMemberMessagesAfter(ctx, store.MessagePageQuery{TenantID: org, RoomID: room.ID}, "u_poll_bob"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("without a cursor: %v, want ErrInvalidInput", err)
	}
}
