package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"time"
)

// healthcheck is the image's HEALTHCHECK: the runtime image has no shell or wget, so the
// binary asks its own public /api/settings on loopback. It fails unless the answer is 200.
func healthcheck() error {
	port := os.Getenv("KY_PORT")
	if port == "" {
		port = os.Getenv("PORT")
	}
	if port == "" {
		port = "8080"
	}
	client := http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{}} // no proxy
	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/api/settings")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/api/settings: %s", resp.Status)
	}
	return nil
}
