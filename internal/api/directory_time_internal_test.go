package api

import (
	"net/http/httptest"
	"testing"
	"time"
)

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	read time.Time
}

func (r *deadlineRecorder) SetReadDeadline(t time.Time) error { r.read = t; return nil }

// The webhook route hands a managed server's delivery on to the installer's, which limits it again:
// neither its time nor the time its body has starts anew.
func TestDirectoryTimeCountsFromTheFirstCall(t *testing.T) {
	t.Parallel()
	w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	r, cancel := directoryTime(w, httptest.NewRequest("POST", "/", nil))
	defer cancel()
	first, _ := r.Context().Deadline()
	time.Sleep(10 * time.Millisecond)
	r, cancel = directoryTime(w, r)
	defer cancel()
	if end, _ := r.Context().Deadline(); !end.Equal(first) || !w.read.Equal(first) {
		t.Fatalf("the second call: until %s, body until %s, want %s", end, w.read, first)
	}
}
