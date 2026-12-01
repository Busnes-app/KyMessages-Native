package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/settings" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	t.Setenv("PORT", "1") // KY_PORT wins, as in config.Load
	t.Setenv("KY_PORT", port)

	if err := healthcheck(); err != nil {
		t.Fatalf("serving: %v", err)
	}
	status = http.StatusServiceUnavailable
	if err := healthcheck(); err == nil {
		t.Fatal("a 503 passed the health check")
	}
	srv.Close()
	if err := healthcheck(); err == nil {
		t.Fatal("a stopped server passed the health check")
	}
}
