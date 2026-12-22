package rtc

import (
	"net"
	"net/url"
	"strings"

	"golang.org/x/net/idna"
)

// ServerID names a LiveKit server the same way however its URL is written, so a room's record
// can say which server it is on: ws and http are one scheme, wss and https another, the host is
// in its lower-case ASCII form (an internationalised name as punycode, without a trailing dot),
// a default port and trailing slashes are dropped, and so are any credentials, query or fragment
// (none is stored). "" for a URL that names no server.
func ServerID(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	name := u.Hostname()
	if !strings.Contains(name, ":") { // not an IPv6 literal
		if name, err = idna.Lookup.ToASCII(strings.TrimSuffix(name, ".")); err != nil || name == "" {
			return ""
		}
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	case "http", "https":
	default:
		return ""
	}
	host, port := strings.ToLower(name), u.Port()
	if scheme == "http" && port == "80" || scheme == "https" && port == "443" {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/")
}

// ServerID is ServerID of the server this client talks to.
func (c *Client) ServerID() string { return ServerID(c.base) }
