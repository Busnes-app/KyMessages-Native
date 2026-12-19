package chat

import "errors"

// ErrNotServing refuses a call operation while this process may not serve calls: a single-mode
// instance that lost (or can no longer confirm) the database's single_instance lease, so another
// instance may already own the calls (cmd/server single_instance.go).
var ErrNotServing = errors.New("call service unavailable on this instance")

// SetServingCheck installs the check that gates call admission and every LiveKit token this
// manager mints: when it reports false, Join is refused and no token or migration is minted.
// Call it before serving; nil (the default) always serves.
func (m *CallManager) SetServingCheck(serving func() bool) {
	if serving == nil {
		m.serving.Store(nil)
		return
	}
	m.serving.Store(&serving)
}

// servingNow reports whether this process may serve calls right now.
func (m *CallManager) servingNow() bool {
	f := m.serving.Load()
	return f == nil || (*f)()
}
