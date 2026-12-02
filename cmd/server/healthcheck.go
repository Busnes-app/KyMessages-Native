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
	var resp *http.Response
	var err error
	for _, host := range probeHosts() { // the first address that answers decides
		if resp, err = client.Get("http://" + net.JoinHostPort(host, port) + "/api/settings"); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/api/settings: %s", resp.Status)
	}
	return nil
}

// probeHosts is where the server listens (KY_HOST, as config.Load reads it), or loopback when
// it listens on every address. An IPv6 wildcard also tries ::1: an IPv6-only listener refuses
// 127.0.0.1, while Docker containers often have no ::1, so IPv4 goes first.
func probeHosts() []string {
	h := strings.Trim(strings.TrimSpace(os.Getenv("KY_HOST")), "[]")
	ip := net.ParseIP(h)
	switch {
	case h == "" || ip != nil && ip.IsUnspecified() && ip.To4() != nil:
		return []string{"127.0.0.1"}
	case ip != nil && ip.IsUnspecified():
		return []string{"127.0.0.1", "::1"}
	}
	return []string{h}
}
