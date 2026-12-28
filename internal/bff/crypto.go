package bff

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/ikala/agent-platform/internal/secretbox"
)

// Sealer encrypts session blobs at rest; see internal/secretbox.
type Sealer = secretbox.Sealer

func NewSealer(spec string) (*Sealer, error) { return secretbox.New("SESSION_ENC_KEYS", spec) }

// sessKey is the Valkey key: the cookie value is never stored, only its hash,
// so a Valkey dump does not yield usable cookies.
func sessKey(id string) string {
	h := sha256.Sum256([]byte(id))
	return "sess:" + hex.EncodeToString(h[:])
}
