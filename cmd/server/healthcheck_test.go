package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func settingsServer(t *testing.T, addr string, status *atomic.Int32) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/settings" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(int(status.Load()))
	}))
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("listen %s: %v", addr, err)
	}
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return srv, port
}

func TestHealthcheck(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv, port := settingsServer(t, "127.0.0.1:0", &status)
	t.Setenv("PORT", "1") // KY_PORT wins, as in config.Load
	t.Setenv("KY_PORT", port)
	t.Setenv("KY_HOST", "0.0.0.0") // every address: probe loopback

	if err := healthcheck(); err != nil {
		t.Fatalf("serving: %v", err)
	}
	status.Store(http.StatusServiceUnavailable)
	if err := healthcheck(); err == nil {
		t.Fatal("a 503 passed the health check")
	}
	srv.Close()
	if err := healthcheck(); err == nil {
		t.Fatal("a stopped server passed the health check")
	}
}

// A server bound to one address is probed there, not on 127.0.0.1.
func TestHealthcheckProbesTheBoundAddress(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	_, port := settingsServer(t, "127.0.0.2:0", &status)
	t.Setenv("KY_PORT", port)
	for _, h := range []string{"", "0.0.0.0"} {
		t.Setenv("KY_HOST", h)
		if got := probeHosts(); len(got) != 1 || got[0] != "127.0.0.1" {
			t.Errorf("KY_HOST=%q: probe %q, want 127.0.0.1", h, got)
		}
	}
	t.Setenv("KY_HOST", "127.0.0.2")
	if err := healthcheck(); err != nil {
		t.Fatalf("server on KY_HOST=127.0.0.2: %v", err)
	}
}

// KY_HOST=:: on an IPv6-only listener: 127.0.0.1 is refused, so the probe falls back to ::1.
func TestHealthcheckIPv6Wildcard(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	_, port := settingsServer(t, "[::1]:0", &status) // skips without IPv6 loopback
	t.Setenv("KY_PORT", port)
	for _, h := range []string{"::", "[::]"} {
		t.Setenv("KY_HOST", h)
		if err := healthcheck(); err != nil {
			t.Fatalf("IPv6-only server, KY_HOST=%q: %v", h, err)
		}
	}
	status.Store(http.StatusServiceUnavailable)
	if err := healthcheck(); err == nil {
		t.Fatal("draining IPv6-only server (503) passed the health check")
	}
}
