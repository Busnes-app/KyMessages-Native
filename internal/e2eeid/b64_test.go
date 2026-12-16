package e2eeid

import (
	"bytes"
	"testing"
)

func TestDecodeB64AcceptsOnlyTheCanonicalSpelling(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0xfb}, 32)
	canon := "+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/s" // key, unpadded standard alphabet
	for _, c := range []struct {
		name string
		in   string
		want []byte
	}{
		{"canonical", canon, key},
		{"empty", "", []byte{}},
		{"padding", canon + "=", nil},
		{"trailing bits", canon[:len(canon)-1] + "t", nil},
		{"LF", canon[:20] + "\n" + canon[20:], nil},
		{"CRLF", canon[:20] + "\r\n" + canon[20:], nil},
		{"trailing LF", canon + "\n", nil},
		{"URL alphabet", "-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_s", nil},
		{"space", canon[:20] + " " + canon[20:], nil},
		{"one stray character", "A", nil},
	} {
		got, err := DecodeB64(c.in)
		if c.want == nil {
			if err == nil {
				t.Errorf("%s: %q decoded to %x, want refused", c.name, c.in, got)
			}
			continue
		}
		if err != nil || !bytes.Equal(got, c.want) {
			t.Errorf("%s: %q = %x, %v; want %x", c.name, c.in, got, err, c.want)
		}
	}
}

// The browser's string API decodes with the same rule.
func TestCallRefusesNonCanonicalBase64(t *testing.T) {
	t.Parallel()
	if _, err := dec("+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/t"); err == nil {
		t.Fatal("dec accepted non-zero trailing bits")
	}
	if _, err := dec("+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/v7+/s"); err != nil {
		t.Fatal(err)
	}
}
