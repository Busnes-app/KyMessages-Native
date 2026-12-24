package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Busnes-app/ky_server_base/internal/chat"
	"github.com/Busnes-app/ky_server_base/internal/config"
	"github.com/Busnes-app/ky_server_base/internal/rtc"
	"github.com/Busnes-app/ky_server_base/internal/store"
)

// callServerClients are the clients of a hosted cell's call servers, by ID.
func callServerClients(servers []config.CallServer) map[string]*rtc.Client {
	clients := make(map[string]*rtc.Client, len(servers))
	for _, s := range servers {
		clients[s.ID] = rtc.NewServerClient(s.URL, s.AdminURL, s.Key, s.Secret)
	}
	return clients
}

// requireCallTester admits the monitor that makes the test calls, by its own bearer secret
// (test_secret_file of KY_CALL_SERVERS_FILE).
func (s *Server) requireCallTester(next http.HandlerFunc) http.HandlerFunc {
	secret := s.config.RTC.CallServerTestSecret
	want := sha256.Sum256([]byte(secret))
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(bearer))
		if !ok || secret == "" || bearer == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			s.writeError(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		next(w, r)
	}
}

// POST /api/call-servers/test opens a new test room on the active call server, prepared or open,
// and answers two tickets for it.
func (s *Server) handleCallServerTest(w http.ResponseWriter, r *http.Request) {
	test, err := s.calls.StartCallServerTest(r.Context())
	if err != nil {
		s.writeCallServerTestError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, test)
}

// POST /api/call-servers/test/passed {"generation": n} records that the test call of that
// generation worked. A failed one is not reported: only a passed test lets a server open.
func (s *Server) handleCallServerTestPassed(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Generation int64 `json:"generation"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&body); err != nil || body.Generation < 1 {
		s.writeError(w, http.StatusBadRequest, "generation is required")
		return
	}
	if err := s.store.Chat().RecordCallServerTest(r.Context(), body.Generation); err != nil {
		s.writeCallServerTestError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeCallServerTestError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrCallServerClosed):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "No call server is prepared or open in this generation", "code": "call_server_closed"})
	case errors.Is(err, chat.ErrSFUUnavailable):
		s.writeJSON(w, http.StatusBadGateway, map[string]string{"error": "The call server does not answer", "code": "call_server_unreachable"})
	default:
		s.writeError(w, http.StatusInternalServerError, "The test call could not start")
	}
}

// writeNoSFU answers a call that needs the relay while none takes people. notConfigured is the
// text of an install without one; a cell with call servers has them closed only for a while.
func (s *Server) writeNoSFU(w http.ResponseWriter, notConfigured string) {
	if len(s.config.RTC.CallServers) > 0 {
		w.Header().Set("Retry-After", "30")
		notConfigured = "Calls are interrupted. Please try again shortly."
	}
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": notConfigured, "code": "sfu_unavailable"})
}

func noSFU(err error) bool {
	return errors.Is(err, chat.ErrSFUUnavailable) || errors.Is(err, store.ErrCallServerClosed)
}
