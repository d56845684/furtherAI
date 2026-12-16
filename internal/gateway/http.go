package gateway

import (
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"

	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/authz"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/otelx"
)

func nvl(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Service-to-service headers (docs/02-api.md §5). Honoured only when
// X-Service-Token matches; the user identity still comes from the JWT.
const (
	HeaderServiceToken    = "X-Service-Token"
	HeaderChannel         = "X-Channel"
	HeaderAgentID         = "X-Agent-ID"
	HeaderChatID          = "X-Chat-ID"
	HeaderClientIP        = "X-Client-IP"
	HeaderClientUserAgent = "X-Client-User-Agent"
)

type HTTP struct {
	Svc *Service
	// ServiceToken authenticates bff when there is no mTLS (compose). With
	// mTLS the client cert CN=bff is the proof and the token may be unset.
	ServiceToken string
	// Presign issues document download URLs (nil → endpoint returns 501).
	Presign Presigner
}

func (h *HTTP) Routes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	mux.Handle("GET /v1/tools", requireUser(http.HandlerFunc(h.listTools)))
	mux.Handle("POST /v1/tools/{name}", requireUser(http.HandlerFunc(h.invoke)))
	mux.Handle("GET /v1/documents/{doc_id}/url", requireUser(http.HandlerFunc(h.documentURL)))
	mux.Handle("POST /v1/tools/{name}/confirm", requireUser(http.HandlerFunc(h.confirm)))
	mux.Handle("GET /v1/approvals", requireUser(http.HandlerFunc(h.listApprovals)))
	mux.Handle("POST /v1/approvals/{id}/decide", requireUser(http.HandlerFunc(h.decide)))
}

// listApprovals: the caller's own requests plus the ones awaiting a role they hold.
func (h *HTTP) listApprovals(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	limit, offset, ok := httpx.PageParams(r)
	if !ok {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "limit must be 1..500; cursor is not one this endpoint returned")
		return
	}
	items, err := h.Svc.ListApprovals(r.Context(), c, limit, offset)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": httpx.NextOffset(len(items), limit, offset)})
}

// decide: second approver's verdict (P16). Like confirm, the browser calls it, never the LLM.
func (h *HTTP) decide(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	var req DecideRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "decision and justification required")
		return
	}
	resp, err := h.Svc.Decide(r.Context(), c, httpx.RequestIDFrom(r.Context()), h.meta(r), r.PathValue("id"), req)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// listTools returns declarations for bff/ADK. Visibility filtering per user is
// bff's job (it asks authz /v1/tools/allowed); enforcement is per call here.
func (h *HTTP) listTools(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"tools": h.Svc.Tools.List()})
}

func (h *HTTP) meta(r *http.Request) CallMeta {
	m := CallMeta{Channel: "api", TraceID: nvl(otelx.TraceID(r.Context()), traceIDFrom(r.Header.Get("traceparent")))}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		m.ClientIP = host
	}
	m.UserAgent = r.UserAgent()
	if !h.trusted(r) {
		return m // untrusted caller: ignore the X-* context headers
	}
	if v := r.Header.Get(HeaderChannel); v != "" {
		m.Channel = v
	}
	m.AgentID = r.Header.Get(HeaderAgentID)
	m.ChatID = r.Header.Get(HeaderChatID)
	if v := r.Header.Get(HeaderClientIP); v != "" {
		m.ClientIP = v
	}
	if v := r.Header.Get(HeaderClientUserAgent); v != "" {
		m.UserAgent = v
	}
	return m
}

// trusted: the caller proved it is bff, by client certificate or shared token.
func (h *HTTP) trusted(r *http.Request) bool {
	if httpx.PeerService(r) == "bff" {
		return true
	}
	return h.ServiceToken != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(HeaderServiceToken)), []byte(h.ServiceToken)) == 1
}

func (h *HTTP) invoke(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	args := map[string]any{}
	if r.ContentLength != 0 {
		if err := httpx.DecodeJSON(r, &args); err != nil {
			httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "body must be a JSON object")
			return
		}
	}
	resp, err := h.Svc.Invoke(r.Context(), c, auth.TokenFrom(r.Context()), httpx.RequestIDFrom(r.Context()), h.meta(r), r.PathValue("name"), args)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (h *HTTP) confirm(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	var req ConfirmRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "nonce, decision required")
		return
	}
	resp, err := h.Svc.Confirm(r.Context(), c, auth.TokenFrom(r.Context()), httpx.RequestIDFrom(r.Context()), h.meta(r), r.PathValue("name"), req)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	var d *authz.Denied
	if errors.As(err, &d) {
		httpx.WriteProblem(w, r, d.Status, d.Code, d.Detail)
		return
	}
	var f *Failure
	if errors.As(err, &f) {
		fields := make([]httpx.FieldError, 0, len(f.Fields))
		for _, x := range f.Fields {
			fields = append(fields, httpx.FieldError{Field: x.Field, Message: x.Message})
		}
		if f.Status >= 500 {
			slog.ErrorContext(r.Context(), "tool failure", "code", f.Code, "request_id", httpx.RequestIDFrom(r.Context()))
		}
		httpx.WriteProblem(w, r, f.Status, f.Code, f.Detail, fields...)
		return
	}
	slog.ErrorContext(r.Context(), "gateway failure", "err", err, "request_id", httpx.RequestIDFrom(r.Context()))
	httpx.WriteProblem(w, r, http.StatusInternalServerError, "internal.error", "internal error")
}

// traceIDFrom extracts the trace-id from a W3C traceparent header.
func traceIDFrom(tp string) string {
	if len(tp) >= 55 && tp[2] == '-' && tp[35] == '-' {
		return tp[3:35]
	}
	return ""
}
