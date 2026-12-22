package rtc

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestJoinTokenFormatAndClaims(t *testing.T) {
	fixed := time.Unix(1700000000, 0)
	c := NewClient("https://rtc.example.com", "APIKey123", "SuperSecretKeyValueThatIsLongEnough123")
	c.now = func() time.Time { return fixed }

	if c.WSURL() != "wss://rtc.example.com" {
		t.Fatalf("expected wss URL, got %q", c.WSURL())
	}

	tok := c.JoinToken("room-abc", "peer-1", "Alice", `{"role":"member"}`, 10*time.Minute)
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT parts, got %d", len(parts))
	}

	// Verify HS256 signature.
	mac := hmac.New(sha256.New, []byte("SuperSecretKeyValueThatIsLongEnough123"))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if parts[2] != wantSig {
		t.Fatalf("signature mismatch: got %q want %q", parts[2], wantSig)
	}

	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(rawClaims, &claims); err != nil {
		t.Fatalf("unmarshal claims: %v", err)
	}
	if claims["iss"] != "APIKey123" || claims["sub"] != "peer-1" || claims["name"] != "Alice" {
		t.Fatalf("unexpected identity claims: %#v", claims)
	}
	if int64(claims["exp"].(float64)) != fixed.Unix()+600 {
		t.Fatalf("expected exp %d, got %v", fixed.Unix()+600, claims["exp"])
	}
	video := claims["video"].(map[string]any)
	if video["room"] != "room-abc" || video["roomJoin"] != true {
		t.Fatalf("unexpected video grant: %#v", video)
	}
}

func TestTwirpCreateAndRemove(t *testing.T) {
	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/RemoveParticipant") || strings.HasSuffix(r.URL.Path, "/DeleteRoom") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k", "s")
	if err := c.CreateRoom(context.Background(), "call-1", ""); err != nil {
		t.Fatalf("CreateRoom failed: %v", err)
	}
	// 404 on RemoveParticipant should be treated as already-removed (idempotent).
	if err := c.RemoveParticipant(context.Background(), "call-1", "peer-1"); err != nil {
		t.Fatalf("RemoveParticipant 404 should succeed idempotently: %v", err)
	}
	if err := c.DeleteRoom(context.Background(), "call-1"); err != nil {
		t.Fatalf("DeleteRoom404 must be idempotent: %v", err)
	}
	if len(seenPaths) != 3 {
		t.Fatalf("expected 3 requests, got %v", seenPaths)
	}
}

// Only LiveKit's own "not found" (404 with the Twirp code not_found) means the server does not
// have the room. A proxy's 404 page, or an error whose text happens to mention a 404, proves
// nothing: it stays an error, so the retirement is retried.
func TestFoundOnlyOnTwirpNotFound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		found  bool
		gone   bool // answered "not found"
	}{
		{"twirp not_found", http.StatusNotFound, `{"code":"not_found","msg":"requested room does not exist"}`, false, true},
		{"deleted", http.StatusOK, `{}`, true, false},
		{"html 404 from a proxy", http.StatusNotFound, `<html><body>404 Not Found</body></html>`, false, false},
		{"bare 404", http.StatusNotFound, ``, false, false},
		{"another twirp code on 404", http.StatusNotFound, `{"code":"bad_route"}`, false, false},
		{"502 naming a 404", http.StatusBadGateway, `upstream said: livekit DeleteRoom: status 404: {"code":"not_found"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := NewClient(srv.URL, "k", "s")
			found, err := c.DeleteRoomFound(context.Background(), "call-1")
			if tc.found || tc.gone {
				if err != nil || found != tc.found {
					t.Fatalf("DeleteRoomFound = %v, %v; want %v, nil", found, err, tc.found)
				}
				return
			}
			var apiErr *APIError
			if err == nil || found || !errors.As(err, &apiErr) || apiErr.Status != tc.status {
				t.Fatalf("DeleteRoomFound = %v, %v; want an APIError with status %d", found, err, tc.status)
			}
			if _, err := c.RemoveParticipantFound(context.Background(), "call-1", "peer-1"); err == nil {
				t.Fatal("RemoveParticipantFound took it as not found")
			}
		})
	}
}
