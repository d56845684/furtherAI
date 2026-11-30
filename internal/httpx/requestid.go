// Package httpx holds HTTP middleware and helpers shared by every service
// (request id, problem+json errors). No business logic.
package httpx

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"regexp"
)

type ctxKey struct{}

const HeaderRequestID = "X-Request-ID"

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// RequestID ensures every request carries a UUID X-Request-ID (honoured when
// the caller sent a well-formed one, otherwise generated) and exposes it via
// RequestIDFrom. It must be a UUID because audit.set_context() casts it.
// ponytail: random v4, not time-ordered v7; switch if ordering by id matters.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(HeaderRequestID)
		if !uuidRe.MatchString(id) {
			id = NewUUID()
		}
		w.Header().Set(HeaderRequestID, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	})
}

func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// NewUUID returns a random RFC 4122 v4 UUID string (stdlib only).
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
