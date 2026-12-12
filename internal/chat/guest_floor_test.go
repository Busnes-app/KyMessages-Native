package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

// A guest socket never sees an event for a message at or below its admission floor: not a
// delayed new message, not an edit, delete or reaction of an older one. Members still do.
func TestGuestSocketHidesEventsAtOrBelowAdmissionFloor(t *testing.T) {
	t.Parallel()
	hub := NewHub(nil)
	t.Cleanup(hub.Close)
	hub.SetGuestHistory(
		func(id string) (int64, bool) { return 10, id == "gst_1" },
		func(_ context.Context, _, _, id string) (int64, error) {
			if id == "old" {
				return 7, nil
			}
			return 12, nil
		})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		if r.URL.Query().Get("guest") != "" {
			hub.ServeGuestConn(r.Context(), conn, "org-a", "gst_1", []string{"rm_1"})
			return
		}
		hub.ServeConn(r.Context(), conn, "org-a", "usr_1", "", []string{"rm_1"})
	}))
	t.Cleanup(srv.Close)
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	guest, member := dialTestWS(t, url+"?guest=1"), dialTestWS(t, url)
	for _, c := range []*websocket.Conn{guest, member} {
		if ev := readEvent(t, c); ev.Type != EventHello {
			t.Fatalf("first frame = %+v, want hello", ev)
		}
	}

	pub := func(typ string, seq int64, data string) {
		t.Helper()
		if err := hub.PublishRoom(context.Background(), "rm_1", Event{Type: typ, Seq: seq, Data: MustMarshalData(map[string]string{"message_id": data})}); err != nil {
			t.Fatal(err)
		}
	}
	pub(EventMessageNew, 10, "")        // delayed message at the floor
	pub(EventMessageEdit, 7, "")        // edit of an older message
	pub(EventMessageDelete, 3, "")      // delete of an older message
	pub(EventReactionSet, 0, "old")     // reaction on an older message, no seq of its own
	pub(EventReactionSet, 0, "unknown") // seq lookup says 12: visible
	pub(EventMessageNew, 11, "")        // visible

	for _, want := range []struct {
		typ string
		seq int64
	}{{EventMessageNew, 10}, {EventMessageEdit, 7}, {EventMessageDelete, 3}, {EventReactionSet, 0}, {EventReactionSet, 0}, {EventMessageNew, 11}} {
		if ev := readEvent(t, member); ev.Type != want.typ || ev.Seq != want.seq {
			t.Fatalf("member got %s/%d, want %s/%d", ev.Type, ev.Seq, want.typ, want.seq)
		}
	}
	if ev := readEvent(t, guest); ev.Type != EventReactionSet {
		t.Fatalf("guest first frame = %s/%d, want the reaction on the newer message", ev.Type, ev.Seq)
	}
	if ev := readEvent(t, guest); ev.Type != EventMessageNew || ev.Seq != 11 {
		t.Fatalf("guest second frame = %s/%d, want message.new/11", ev.Type, ev.Seq)
	}
}
