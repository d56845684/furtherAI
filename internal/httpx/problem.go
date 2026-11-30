package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// Problem is an RFC 9457 problem document plus the platform fields documented
// in docs/02-api.md §8. ReasonCode is shared with audit.events.reason_code.
type Problem struct {
	Type       string       `json:"type"`
	Title      string       `json:"title"`
	Status     int          `json:"status"`
	Detail     string       `json:"detail,omitempty"`
	Instance   string       `json:"instance,omitempty"`
	ReasonCode string       `json:"reason_code,omitempty"`
	RequestID  string       `json:"request_id,omitempty"`
	Errors     []FieldError `json:"errors,omitempty"`
}

type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

const problemTypeBase = "https://agent-platform/problems/"

// WriteProblem writes a problem+json response. detail must never contain other
// users' data, SQL, or stack traces.
func WriteProblem(w http.ResponseWriter, r *http.Request, status int, reasonCode, detail string, fields ...FieldError) {
	p := Problem{
		Type:       problemTypeBase + reasonCode,
		Title:      http.StatusText(status),
		Status:     status,
		Detail:     detail,
		Instance:   r.URL.Path,
		ReasonCode: reasonCode,
		RequestID:  RequestIDFrom(r.Context()),
		Errors:     fields,
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(p)
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

const maxBody = 1 << 20 // 1MB

var ErrUnknownField = errors.New("unknown field")

// DecodeJSON decodes a single JSON object, rejecting unknown fields and
// trailing data. Callers map the error to validation.invalid_params /
// validation.unknown_field.
func DecodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data after JSON object")
	}
	_, _ = io.Copy(io.Discard, r.Body)
	return nil
}
