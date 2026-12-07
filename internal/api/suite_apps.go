package api

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"golang.org/x/oauth2"
)

const (
	suiteAppsTTL      = 60 * time.Second
	suiteAppsTimeout  = 5 * time.Second
	suiteAppsMaxCache = 4096
)

type suiteAppsEntry struct {
	apps  []suitedir.App
	until time.Time
}

type suiteAppsCache struct {
	mu      sync.Mutex
	entries map[string]suiteAppsEntry
}

func (c *suiteAppsCache) get(key string) ([]suitedir.App, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	return e.apps, ok && time.Now().Before(e.until)
}

func (c *suiteAppsCache) put(key string, apps []suitedir.App) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]suiteAppsEntry)
	}
	now := time.Now()
	for k, e := range c.entries {
		if !now.Before(e.until) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) >= suiteAppsMaxCache {
		for k := range c.entries {
			delete(c.entries, k)
			if len(c.entries) < suiteAppsMaxCache {
				break
			}
		}
	}
	c.entries[key] = suiteAppsEntry{apps: apps, until: now.Add(suiteAppsTTL)}
}

// humanOrgName returns name when it is a usable human organisation label, or "" when it is empty,
// a raw tenant ID, a UUID, "default", overly long, or contains control characters.
func humanOrgName(name, tenantID string) string {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return ""
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return ""
		}
	}
	lower := strings.ToLower(name)
	if lower == "default" || config.IsCanonicalUUID(lower) {
		return ""
	}
	if id := strings.TrimSpace(tenantID); id != "" && strings.EqualFold(name, id) {
		return ""
	}
	return name
}

func safeSuiteApps(in []suitedir.App) []suitedir.App {
	out := make([]suitedir.App, 0, len(in))
	for _, app := range in {
		if app.ID == "" || app.Name == "" {
			continue
		}
		u, err := url.Parse(app.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			continue
		}
		out = append(out, app)
	}
	return out
}

// GET /api/v1/suite/apps serves the ky-ui app rail for the signed-in SSO user.
// Password sessions, bots, unconfigured KyIdentity and upstream failures answer an empty list.
func (s *Server) handleSuiteApps(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, _, ok := s.currentUser(r)
	if !ok {
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	apps := []suitedir.App{}
	if s.kyidentity != nil && user.SSOProvider == "kyidentity" && user.SSOSubject != "" {
		dir, err := s.kyidentity.SuiteDirectory()
		if err == nil && dir != nil && dir.ClientSecret != "" {
			// Keyed by user and everything that shapes the answer: never shared across users.
			key := user.ID + "\x00" + dir.Issuer + "\x00" + dir.ClientID + "\x00" + user.SSOSubject
			if cached, hit := s.suiteApps.get(key); hit {
				apps = cached
			} else {
				if c, ok := r.Context().Value(oauth2.HTTPClient).(*http.Client); ok {
					dir.HTTP = c
				}
				ctx, cancel := context.WithTimeout(r.Context(), suiteAppsTimeout)
				got, err := dir.Apps(ctx, user.SSOSubject)
				cancel()
				if err != nil {
					log.Printf("[SUITE] suite apps unavailable: %v", err)
				} else {
					apps = safeSuiteApps(got)
					s.suiteApps.put(key, apps)
				}
			}
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"apps": apps})
}
