package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// healthcheck is the image's HEALTHCHECK: the runtime image has no shell or wget, so the
// binary asks its own public /api/settings. It fails unless the answer is 200.
func healthcheck() error {
	port := os.Getenv("KY_PORT")
	if port == "" {
		port = os.Getenv("PORT")
	}
	if port == "" {
		port = "8080"
	}
	client := http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{}} // no proxy
	resp, err := client.Get("http://" + net.JoinHostPort(probeHost(), port) + "/api/settings")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/api/settings: %s", resp.Status)
	}
	return nil
}

// probeHost is where the server listens (KY_HOST, as config.Load reads it), or loopback
// when it listens on every address.
func probeHost() string {
	h := strings.Trim(strings.TrimSpace(os.Getenv("KY_HOST")), "[]")
	if ip := net.ParseIP(h); h == "" || ip != nil && ip.IsUnspecified() {
		return "127.0.0.1"
	}
	return h
}
