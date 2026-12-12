package chat

import (
	"context"
	"encoding/json"
	"testing"
)

// A call.state without no_answer marshals exactly as before the field existed.
func TestCallStatePayloadOmitsNoAnswer(t *testing.T) {
	t.Parallel()
	got, _ := json.Marshal(CallStatePayload{CallID: "c", RoomID: "r", Active: true, Mode: "p2p_mesh", Epoch: 1, Peers: []CallPeerState{}})
	if want := `{"call_id":"c","room_id":"r","active":true,"mode":"p2p_mesh","epoch":1,"sfu_sticky":false,"sfu_available":false,"peers":[]}`; string(got) != want {
		t.Fatalf("payload %s", got)
	}
}

// Multi mode: whichever pod expired the ring publishes call.no_answer on the bus; only the
// room's owner, which holds the call, re-sends call.state with no_answer.
func TestNoAnswerReachesTheRoomOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, room, requests := seedRoutedCall(t)
	ownerBus, otherBus := &captureBus{}, &captureBus{}
	owner := NewCallManager(st.Chat(), NewHub(ownerBus), fakeLiveKitClient(t), nil)
	owner.EnableRoomRouting()
	other := NewCallManager(st.Chat(), NewHub(otherBus), fakeLiveKitClient(t), nil)
	other.EnableRoomRouting()
	joined, err := owner.Join(ctx, requests[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := other.hub.PublishCallNoAnswer(ctx, routedOrg, room, joined.CallID); err != nil {
		t.Fatal(err)
	}
	notice := otherBus.snapshot()[0]
	if notice.Type != EventCallNoAnswer || notice.UserID != "" {
		t.Fatalf("bus notice %+v", notice)
	}
	other.hub.Dispatch(notice)
	if n := len(otherBus.snapshot()); n != 1 {
		t.Fatalf("a pod without the call sent %d events", n)
	}
	before := len(ownerBus.snapshot())
	owner.hub.Dispatch(notice)
	events := ownerBus.snapshot()[before:]
	if len(events) != 1 || events[0].Type != EventCallState {
		t.Fatalf("owner events %+v", events)
	}
	var state CallStatePayload
	if err := json.Unmarshal(events[0].Data, &state); err != nil || !state.NoAnswer || state.CallID != joined.CallID {
		t.Fatalf("owner state %+v %v", state, err)
	}
	// A late joiner who leaves again: the caller is alone, but someone came.
	if _, err := owner.Join(ctx, requests[1]); err != nil {
		t.Fatal(err)
	}
	if err := owner.LeaveCall(ctx, room, requests[1].UserID); err != nil {
		t.Fatal(err)
	}
	if st := owner.GetState(room); st == nil || st.NoAnswer || len(st.Peers) != 1 {
		t.Fatalf("after a late join and leave: %+v", st)
	}
	owner.hub.Dispatch(notice) // a repeated report changes nothing now
	if st := owner.GetState(room); st == nil || st.NoAnswer {
		t.Fatalf("report after a join: %+v", st)
	}
}
