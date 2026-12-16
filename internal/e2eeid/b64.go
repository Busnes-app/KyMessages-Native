package e2eeid

import (
	"encoding/base64"
	"errors"
)

// ErrBase64 is a value that is not canonical unpadded standard base64.
var ErrBase64 = errors.New("e2eeid: not canonical unpadded base64")

// DecodeB64 decodes the protocol's unpadded standard base64 and accepts only its canonical
// spelling: Strict refuses non-zero unused trailing bits, and the re-encoding check also refuses
// the line breaks Go's decoder skips, padding and the URL alphabet. So each byte string has one
// accepted text, and a key stored and compared as text is compared as its bytes. The server, its
// migrations and the browser (through Call) all use this one rule.
func DecodeB64(s string) ([]byte, error) {
	b, err := base64.RawStdEncoding.Strict().DecodeString(s)
	if err != nil || base64.RawStdEncoding.EncodeToString(b) != s {
		return nil, ErrBase64
	}
	return b, nil
}
