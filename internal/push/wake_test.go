package push

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The push half of the revocation test: a ring end sent from a deletion snapshot (endpoint,
// p256dh, auth) is RFC 8291-encrypted to the device, which decrypts exactly {"w":...}, at
// urgency normal with the end's TTL. Revert proof: a snapshot without p256dh/auth cannot be
// encrypted, and nothing reaches the endpoint.
func TestUnifiedPushRevocationDeliversRingEnd(t *testing.T) {
	type delivery struct {
		body             []byte
		urgency, ttl, ct string
	}
	got := make(chan delivery, 2)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- delivery{body, r.Header.Get("Urgency"), r.Header.Get("TTL"), r.Header.Get("Content-Encoding")}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	key, err := GenerateVAPIDKey()
	if err != nil {
		t.Fatal(err)
	}
	sender := NewSender(SenderOptions{VAPID: key, Subject: "mailto:ops@example.com", AllowPrivate: true,
		TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
	ua, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	snapshot := Subscription{Endpoint: srv.URL + "/up/device", P256DH: base64.RawURLEncoding.EncodeToString(ua.PublicKey().Bytes()),
		AuthSecret: base64.RawURLEncoding.EncodeToString(auth)}
	wake := []byte(`{"w":"` + fakeWake + `"}`)
	if _, err := sender.SendBytes(context.Background(), snapshot, wake, SendOptions{TTL: 60, Urgency: "normal"}); err != nil {
		t.Fatal(err)
	}
	d := <-got
	if plain := decryptAES128GCM(t, ua, auth, d.body); !bytes.Equal(plain, wake) || d.urgency != "normal" || d.ttl != "60" || d.ct != "aes128gcm" {
		t.Fatalf("delivered %q urgency %q TTL %q encoding %q", plain, d.urgency, d.ttl, d.ct)
	}

	snapshot.P256DH, snapshot.AuthSecret = "", ""
	if _, err := sender.SendBytes(context.Background(), snapshot, wake, SendOptions{TTL: 60, Urgency: "normal"}); err == nil {
		t.Fatal("an end without the device keys was sent")
	}
	select {
	case <-got:
		t.Fatal("the endpoint received an end it cannot decrypt")
	default:
	}
}
