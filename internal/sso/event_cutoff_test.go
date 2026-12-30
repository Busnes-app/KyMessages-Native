package sso

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// An event reaches as far past its time as KyIdentity's clocks may differ. A time that cannot be right counts as none, so that the event ends everything: one long ago
// would end nothing, one far ahead would refuse new sign-ins until then.
func TestEventCutoff(t *testing.T) {
	now := time.Now().Unix()
	for _, c := range []struct {
		json string
		want int64
	}{
		{fmt.Sprint(now), now + 10},
		{fmt.Sprint(now + 60), now + 70},
		{fmt.Sprint(now + 3600), 0},
		{"1e300", 0},
		{"0", 0},
		{"1577836799", 0},
		{"1577836800", 1577836810},
		{"-5", 0},
		{"1700000000.5", 0},
		{`"1700000000"`, 0},
		{"null", 0},
		{"true", 0},
	} {
		var v any
		if err := json.Unmarshal([]byte(c.json), &v); err != nil {
			t.Fatal(err)
		}
		if got := EventCutoff(v); got != c.want {
			t.Errorf("%s: %d, want %d", c.json, got, c.want)
		}
	}
}
