package bff

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Sealer envelope-encrypts session blobs at rest (AES-256-GCM). Keys come
// from SESSION_ENC_KEYS="v1:<base64 32B>,v2:<base64 32B>"; the last one is
// active, older ones only decrypt (rotation: add a key, redeploy, drop the old
// one after the session TTL). In prod the value is a KMS data key decrypted
// into the secret store at deploy time — no code path differs.
// Ciphertext: "<keyID>:" + base64(nonce || ct). AAD binds the blob to its
// session id so a blob cannot be replayed under another key.
type Sealer struct {
	active string
	keys   map[string]cipher.AEAD
}

func NewSealer(spec string) (*Sealer, error) {
	s := &Sealer{keys: map[string]cipher.AEAD{}}
	for _, part := range strings.Split(spec, ",") {
		id, b64, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok || id == "" {
			return nil, fmt.Errorf("SESSION_ENC_KEYS: want id:base64key, got %q", part)
		}
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("SESSION_ENC_KEYS: key %s must be 32 bytes base64", id)
		}
		block, _ := aes.NewCipher(raw)
		s.keys[id], _ = cipher.NewGCM(block)
		s.active = id
	}
	if s.active == "" {
		return nil, errors.New("SESSION_ENC_KEYS: no keys")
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
		return nil, fmt.Errorf("session blob: unknown key id %q", id)
	}
	ct, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(ct) < aead.NonceSize() {
		return nil, errors.New("session blob: malformed")
	}
	return aead.Open(nil, ct[:aead.NonceSize()], ct[aead.NonceSize():], []byte(aad))
}

// sessKey is the Valkey key: the cookie value is never stored, only its hash,
// so a Valkey dump does not yield usable cookies.
func sessKey(id string) string {
	h := sha256.Sum256([]byte(id))
	return "sess:" + hex.EncodeToString(h[:])
}
