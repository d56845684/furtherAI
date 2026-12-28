// Package secretbox encrypts small secrets at rest: session blobs (bff) and
// data-source connection strings (P65).
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Sealer envelope-encrypts a secret at rest (AES-256-GCM). Keys come from an
// environment variable shaped "v1:<base64 32B>,v2:<base64 32B>"; the last one is
// active, older ones only decrypt (rotation: add a key, redeploy, drop the old
// one once nothing sealed with it is left). In prod the value is a KMS data key decrypted
// into the secret store at deploy time — no code path differs.
// Ciphertext: "<keyID>:" + base64(nonce || ct). AAD binds the blob to the row
// it belongs to so it cannot be replayed under another one.
type Sealer struct {
	active string
	keys   map[string]cipher.AEAD
}

// New: name is the environment variable the spec came from, for error messages.
func New(name, spec string) (*Sealer, error) {
	s := &Sealer{keys: map[string]cipher.AEAD{}}
	for _, part := range strings.Split(spec, ",") {
		id, b64, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok || id == "" {
			return nil, fmt.Errorf("%s: want id:base64key, got %q", name, part)
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("%s: key %s must be 32 bytes base64", name, id)
		}
		block, _ := aes.NewCipher(raw)
		s.keys[id], _ = cipher.NewGCM(block)
		s.active = id
	}
	if s.active == "" {
		return nil, fmt.Errorf("%s: no keys", name)
	}
	return s, nil
}

func (s *Sealer) Seal(plaintext []byte, aad string) (string, error) {
	aead := s.keys[s.active]
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := aead.Seal(nonce, nonce, plaintext, []byte(aad))
	return s.active + ":" + base64.StdEncoding.EncodeToString(ct), nil
}

func (s *Sealer) Open(blob, aad string) ([]byte, error) {
	id, b64, ok := strings.Cut(blob, ":")
	aead := s.keys[id]
	if !ok || aead == nil {
		return nil, fmt.Errorf("sealed blob: unknown key id %q", id)
	}
	ct, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(ct) < aead.NonceSize() {
		return nil, errors.New("sealed blob: malformed")
	}
	return aead.Open(nil, ct[:aead.NonceSize()], ct[aead.NonceSize():], []byte(aad))
}
