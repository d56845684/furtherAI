package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequestID(t *testing.T) {
	var got string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = RequestIDFrom(r.Context()) }))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if !uuidRe.MatchString(got) || rec.Header().Get(HeaderRequestID) != got {
		t.Fatalf("generated id not a uuid or not propagated: ctx=%q header=%q", got, rec.Header().Get(HeaderRequestID))
	}

	const valid = "0193b2c4-7a1e-7c3d-9f1a-2b3c4d5e6f70"
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set(HeaderRequestID, valid)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got != valid {
		t.Fatalf("incoming uuid not honoured: %q", got)
	}

	req = httptest.NewRequest("GET", "/", nil)
	req.Header.Set(HeaderRequestID, "not-a-uuid'; DROP TABLE x;--")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !uuidRe.MatchString(got) {
		t.Fatalf("malformed incoming id must be replaced, got %q", got)
	}
}
