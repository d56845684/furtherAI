package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// Personal API keys: ak_<key_id>_<secret>. Only sha256(secret) is stored; the
// key_id is the public lookup handle and shows up in audit as
// auth_method = "apikey:<key_id>". Shared by authz (issues) and bff (verifies).

const APIKeyPrefix = "ak_"

var ErrAPIKeyFormat = errors.New("malformed api key")

// NewAPIKey returns the full key (shown once) and its key_id + secret hash.
func NewAPIKey() (full, keyID string, hash []byte, err error) {
	var id [5]byte
	var secret [32]byte
	if _, err = rand.Read(id[:]); err != nil {
		return
	}
	if _, err = rand.Read(secret[:]); err != nil {
		return
	}
	keyID = hex.EncodeToString(id[:])
	sec := base64.RawURLEncoding.EncodeToString(secret[:])
	full = APIKeyPrefix + keyID + "_" + sec
	hash = HashAPIKeySecret(sec)
	return
}

func HashAPIKeySecret(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// ParseAPIKey splits a presented key into key_id and the secret's hash.
func ParseAPIKey(raw string) (keyID string, hash []byte, err error) {
	rest, ok := strings.CutPrefix(raw, APIKeyPrefix)
	if !ok {
		return "", nil, ErrAPIKeyFormat
	}
	id, sec, ok := strings.Cut(rest, "_")
	if !ok || len(id) != 10 || len(sec) < 32 || len(sec) > 64 {
		return "", nil, ErrAPIKeyFormat
	}
	return id, HashAPIKeySecret(sec), nil
}

func IsAPIKey(raw string) bool { return strings.HasPrefix(raw, APIKeyPrefix) }
