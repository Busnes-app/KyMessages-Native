package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// hangUpBus ends the sender's request the moment its change is stored and its notice is due.
type hangUpBus struct {
	hangUp  context.CancelFunc
	event   chat.Event
	err     error         // the notice's context after the hang-up
	left    time.Duration // its time limit
	limited bool
}

func (b *hangUpBus) PublishRoom(ctx context.Context, _ string, ev chat.Event) error {
	b.hangUp()
	until, limited := ctx.Deadline()
	b.event, b.err, b.left, b.limited = ev, ctx.Err(), time.Until(until), limited
	return b.err
}
func (b *hangUpBus) PublishUser(context.Context, string, chat.Event) error { return nil }
func (b *hangUpBus) Run(ctx context.Context, _ func(chat.Event)) error {
	<-ctx.Done()
	return nil
}

// A message change that is stored reaches the others although its sender hangs up at that moment,
// and its notice has a time limit of its own.
func TestStoredMessageNoticeOutlivesTheRequest(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	allowGuests(t, st, store.DefaultTenantID)
	_, tok := createChatTestUser(t, st, "usr_notice_host", "notice_host", "admin")

	// A meeting with an admitted guest: its room takes messages from the host and the guest.
	var meeting struct {
		Room struct {
			ID string `json:"id"`
		} `json:"room"`
		GuestURL string `json:"guest_url"`
	}
	rec := doBearerJSON(t, srv, http.MethodPost, "/api/v1/meetings", tok, map[string]any{"title": "Notices"}, nil)
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &meeting) != nil {
		t.Fatalf("create meeting: %d %s", rec.Code, rec.Body)
	}
	_, link, _ := strings.Cut(meeting.GuestURL, "/meet/")
	rec = goldenWithCookie(srv, http.MethodPost, "/api/meet/"+link+"/knock", nil, `{"display_name":"Guest"}`)
	var knock struct {
		GuestID string `json:"guest_id"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &knock) != nil {
		t.Fatalf("knock: %d %s", rec.Code, rec.Body)
	}
	var guest *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "ky_guest_session" {
			guest = c
		}
	}
	room := "/api/v1/rooms/" + meeting.Room.ID
	if rec = doBearerJSON(t, srv, http.MethodPost, room+"/lobby/"+knock.GuestID+"/admit", tok, nil, nil); rec.Code != http.StatusOK || guest == nil {
		t.Fatalf("admit: %d %s", rec.Code, rec.Body)
	}

	bus := &hangUpBus{}
	api.SetChatHubForTest(srv, chat.NewHub(bus))
	send := func(method, path, body, want string, asGuest bool) *httptest.ResponseRecorder {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		*bus = hangUpBus{hangUp: cancel}
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if asGuest {
			req.AddCookie(guest)
		} else {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code/100 != 2 || bus.event.Type != want {
			t.Fatalf("%s %s: %d %s, notice %q, want %q", method, path, rec.Code, rec.Body, bus.event.Type, want)
		}
		if bus.err != nil {
			t.Errorf("%s: the notice ended with the request: %v", want, bus.err)
		}
		if !bus.limited || bus.left > 5*time.Second {
			t.Errorf("%s: the notice's time limit = %v (set: %v), want at most 5s", want, bus.left, bus.limited)
		}
		return rec
	}

	envelope := func(text string) string {
		b, _ := json.Marshal(map[string]string{"body": testEnvelope(text), "encoding": store.MessageEncodingE2EERoomV1})
		return string(b)
	}
	rec = send(http.MethodPost, room+"/messages", envelope("hello"), chat.EventMessageNew, false)
	var sent struct {
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sent); err != nil {
		t.Fatal(err)
	}
	msg := room + "/messages/" + sent.Message.ID
	send(http.MethodPatch, msg, envelope("hello again"), chat.EventMessageEdit, false)
	send(http.MethodPut, msg+"/reactions/+1", "", chat.EventReactionSet, false)
	send(http.MethodDelete, msg+"/reactions/+1", "", chat.EventReactionSet, false)
	send(http.MethodDelete, msg, "", chat.EventMessageDelete, false)
	send(http.MethodPost, "/api/meet/"+link+"/messages", `{"body":"from a guest"}`, chat.EventMessageNew, true)
}
