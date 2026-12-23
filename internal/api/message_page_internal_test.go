package api

import (
	"net/http/httptest"
	"testing"
)

func TestMessagePageQuerySource(t *testing.T) {
	t.Parallel()
	for query, want := range map[string]struct {
		primary bool
		invalid string
	}{
		"before=9":                {},
		"before=9&source=primary": {primary: true},
		"before=9&source=replica": {invalid: "source must be primary"},
	} {
		q, invalid := messagePageQuery(httptest.NewRequest("GET", "/api/v1/rooms/rm/messages?"+query, nil), "t", "rm")
		if q.Primary != want.primary || invalid != want.invalid || q.BeforeSeq != 9 {
			t.Errorf("%s = %+v %q", query, q, invalid)
		}
	}
}
