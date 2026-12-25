package api_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky_server_base/internal/api"
	"github.com/Busnes-app/ky_server_base/internal/store"
	"github.com/Busnes-app/ky_server_base/internal/testdb"
)

// commitCutter forwards TCP to PostgreSQL. The first commit after the statement insert on the
// same connection reaches the server; its answer does not reach the client, whose connection ends
// there, as when a router restarts at that moment.
type commitCutter struct {
	insert string
	cuts   atomic.Int32
}

func newCommitCutter(t *testing.T, target, insert string) (*commitCutter, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	c := &commitCutter{insert: insert}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				continue
			}
			go c.forward(client, server)
		}
	}()
	return c, ln.Addr().String()
}

func (c *commitCutter) forward(client, server net.Conn) {
	defer client.Close()
	defer server.Close()
	var cut atomic.Bool
	go func() {
		defer client.Close()
		buf := make([]byte, 64<<10)
		for {
			// PostgreSQL answers a commit only once it is done, so whatever it sends next proves it.
			n, err := server.Read(buf)
			if cut.Load() && n > 0 {
				c.cuts.Add(1)
				return
			}
			if n > 0 {
				if _, err := client.Write(buf[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	inserted := false
	buf := make([]byte, 64<<10)
	for {
		n, err := client.Read(buf)
		if n > 0 {
			inserted = inserted || bytes.Contains(buf[:n], []byte(c.insert))
			if inserted && c.cuts.Load() == 0 && bytes.Contains(buf[:n], []byte("commit\x00")) {
				cut.Store(true)
			}
			if _, err := server.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// An upload whose commit reached PostgreSQL but whose answer was lost is reported as failed; its
// row exists, so its bytes stay, at once and through every later sweep.
func TestUploadKeepsItsBytesWhenTheCommitAnswerIsLost(t *testing.T) {
	t.Parallel()
	db := testdb.Config(t)
	if db.Driver != "postgres" {
		t.Skip("PostgreSQL through a link that ends at the commit")
	}
	u, err := url.Parse(db.DSN)
	if err != nil {
		t.Fatal(err)
	}
	cutter, addr := newCommitCutter(t, u.Host, "INSERT INTO attachments")
	u.Host = addr
	db.DSN = u.String()
	cfg := newTestConfig(t, db)
	st := openTestStore(t, cfg.Database)
	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)
	startChatBus(t, srv)
	defer srv.CloseChat()
	_, token := createChatTestUser(t, st, "u_cut", "cut", "user")
	room := roomOf(t, doBearerJSON(t, srv, http.MethodPost, "/api/v1/rooms", token, map[string]any{"kind": store.RoomKindChannel, "name": "cut"}, nil))

	ciphertext := []byte("opaque file")
	rec := doMultipartUpload(t, srv, "/api/v1/rooms/"+room+"/attachments", token, "file", "file.bin", ciphertext)
	if rec.Code != http.StatusInternalServerError || cutter.cuts.Load() != 1 {
		t.Fatalf("upload = %d after %d cuts, want 500 after 1: %s", rec.Code, cutter.cuts.Load(), rec.Body.String())
	}
	staged, err := st.Chat().ListStagedAttachments(context.Background(), store.DefaultTenantID, room, "u_cut")
	if err != nil || len(staged) != 1 {
		t.Fatalf("committed rows = %d, %v, want 1", len(staged), err)
	}
	for _, at := range []time.Duration{0, time.Hour} {
		if _, err := srv.SweepOrphanAttachments(context.Background(), time.Now().Add(at)); err != nil {
			t.Fatal(err)
		}
		rec = doBearerJSON(t, srv, http.MethodGet, "/api/v1/attachments/"+staged[0].ID, token, nil, nil)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), ciphertext) {
			t.Fatalf("download after a sweep at +%s = %d, %q", at, rec.Code, rec.Body.Bytes())
		}
	}
}
