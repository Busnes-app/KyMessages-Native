package chat

import (
	"context"
	"testing"

	"github.com/Busnes-app/ky_server_base/internal/store"
)

// ringsUnanswered reports every call's rings as all ended unanswered.
type ringsUnanswered struct{ store.ChatStore }

func (ringsUnanswered) CallNoAnswer(context.Context, string, string) (bool, error) {
	return true, nil
}

// A new owner recovering the call rebuilds "No answer" from the rings: the old owner's
// flag lived only in its memory, and the final rings report no expiry again.
func TestNoAnswerSurvivesOwnerRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	a := NewCallManager(st.Chat(), NewHub(&captureBus{}), fakeLiveKitClient(t), nil)
	a.EnableRoomRouting()
	b := NewCallManager(ringsUnanswered{st.Chat()}, NewHub(&captureBus{}), fakeLiveKitClient(t), nil)
	b.EnableRoomRouting()
	if _, err := a.Join(ctx, requests[0]); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	session := a.calls[room].session
	a.mu.Unlock()
	if err := st.Chat().ReleaseCallRoom(ctx, store.CallLease{TenantID: routedOrg, RoomID: room, Holder: session.OwnerID, Generation: session.OwnerGeneration}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Join(ctx, requests[0]); err != nil { // the caller rejoins the new owner
		t.Fatal(err)
	}
	if st := b.GetState(room); st == nil || st.CallID != session.ID || !st.NoAnswer {
		t.Fatalf("recovered state %+v", st)
	}
	if _, err := b.Join(ctx, requests[1]); err != nil {
		t.Fatal(err)
	}
	if err := b.LeaveCall(ctx, room, requests[1].UserID); err != nil {
		t.Fatal(err)
	}
	if st := b.GetState(room); st == nil || st.NoAnswer {
		t.Fatalf("after a join on the new owner: %+v", st)
	}
}
