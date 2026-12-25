package blobs

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
)

const (
	sealAADPrefix = "kymessages-attachments/v1\x00"
	sealNonceSize = 12
	sealTagSize   = 16
	// SealedOverhead is the nonce and authentication tag in a v1 sealed blob.
	SealedOverhead = sealNonceSize + sealTagSize
)

// Sealer preserves the attachment mirror's v1 AES-256-GCM encoding. The identity
// is authenticated with the content: backup mirrors use the flat blob key;
// org-scoped objects must use their complete org/object key.
type Sealer struct{ aead cipher.AEAD }

func NewSealer(key []byte) (*Sealer, error) {
	if len(key) != 32 {
		return nil, errors.New("blobs: seal key must contain 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead}, nil
}

func (s *Sealer) Seal(identity string, plain []byte) ([]byte, error) {
	buf := make([]byte, sealNonceSize+len(plain), len(plain)+SealedOverhead)
	copy(buf[sealNonceSize:], plain)
	return s.sealInPlace(identity, buf)
}

// sealInPlace seals buf[sealNonceSize:] within buf, whose capacity needs sealTagSize more.
func (s *Sealer) sealInPlace(identity string, buf []byte) ([]byte, error) {
	nonce := buf[:sealNonceSize]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return s.aead.Seal(nonce, nonce, buf[sealNonceSize:], []byte(sealAADPrefix+identity)), nil
}

// Open releases no plaintext unless both the complete content and its identity
// authenticate. Empty/truncated blobs retain the legacy mirror refusal. The plaintext takes the
// place of sealed, which is lost either way.
func (s *Sealer) Open(identity string, sealed []byte) ([]byte, error) {
	if len(sealed) <= SealedOverhead {
		return nil, errors.New("ciphertext too short")
	}
	return s.aead.Open(sealed[sealNonceSize:sealNonceSize], sealed[:sealNonceSize], sealed[sealNonceSize:], []byte(sealAADPrefix+identity))
}
