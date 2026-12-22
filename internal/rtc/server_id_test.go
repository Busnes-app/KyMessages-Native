package rtc

import "testing"

// One server written differently is one server; another port or scheme is another. A path
// is not part of it: config keeps only KY_LIVEKIT_URL's origin, so a path would match nothing.
func TestServerIDNormalizes(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"wss://LiveKit.Example.com":                "https://livekit.example.com",
		"https://livekit.example.com:443/":         "https://livekit.example.com",
		" https://user:secret@livekit.example.com": "https://livekit.example.com",
		"https://livekit.example.com/?x=1#f":       "https://livekit.example.com",
		"ws://127.0.0.1:7880":                      "http://127.0.0.1:7880",
		"http://127.0.0.1:80/":                     "http://127.0.0.1",
		"https://livekit.example.com:8443":         "https://livekit.example.com:8443",
		"https://proxy.example.com/LiveKit//":      "https://proxy.example.com",
		"wss://livekit.example.com/rtc?x=1":        "https://livekit.example.com",
		"wss://[2001:DB8::1]:443":                  "https://[2001:db8::1]",
		"wss://[2001:db8::1]:7880":                 "https://[2001:db8::1]:7880",
		"https://livekit.example.com.":             "https://livekit.example.com",
		"wss://LiveKit.Example.com.:443/":          "https://livekit.example.com",
		"http://livekit.example.com:80":            "http://livekit.example.com",
		"ws://livekit.example.com:80/":             "http://livekit.example.com",
		"wss://livekit.example.com:443":            "https://livekit.example.com",
		"https://livekit.example.com:80":           "https://livekit.example.com:80",
		"https://bücher.example":                   "https://xn--bcher-kva.example",
		"https://xn--bcher-kva.example/":           "https://xn--bcher-kva.example",
		"https://BÜCHER.example.":                  "https://xn--bcher-kva.example",
		"ws://my_livekit:7880":                     "http://my_livekit:7880",
		"WS://My_LiveKit.:7880/rtc":                "http://my_livekit:7880",
		"wss://my_livekit:443":                     "https://my_livekit",
		"ws://10.0.0.5:7880":                       "http://10.0.0.5:7880",
		"ws://[FD00::1]:7880":                      "http://[fd00::1]:7880",
		"wss://Müller.example":                     "https://xn--mller-kva.example",
		"":                                         "",
		"ws://.:7880":                              "",
		"livekit.example.com":                      "",
		"ftp://livekit.example.com":                "",
	} {
		if got := ServerID(raw); got != want {
			t.Errorf("ServerID(%q) = %q, want %q", raw, got, want)
		}
	}
	if a, b := NewClient("wss://LIVEKIT.example.com/", "k", "s").ServerID(), ServerID("https://livekit.example.com:443"); a != b || a == "" {
		t.Fatalf("client %q, url %q", a, b)
	}
	if a, b := NewClient("ws://my_livekit:7880", "k", "s").ServerID(), ServerID("http://MY_LIVEKIT:7880/"); a != b || a == "" {
		t.Fatalf("client %q, url %q", a, b)
	}
}
