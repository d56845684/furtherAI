package authz

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/otelx"
)

var (
	toolNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	uuidRe     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	actions    = []string{"read", "write"}
)

// Routes mounts the three decision endpoints (docs/openapi/authz.yaml).
// requireUser is auth.Require(verifier); injected so tests can stub it.
func (s *Service) Routes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	mux.Handle("GET /v1/tools/allowed", requireUser(http.HandlerFunc(s.handleAllowedTools)))
	mux.Handle("POST /v1/authorize", requireUser(http.HandlerFunc(s.handleAuthorize)))
	mux.Handle("POST /v1/check", requireUser(http.HandlerFunc(s.handleCheck)))
}

func auditContext(r *http.Request, c auth.Claims) audit.Context {
	ac := audit.ForUser(c.Subject, c.Tenant, c.Depts, httpx.RequestIDFrom(r.Context()))
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		ac.ClientIP = host
	}
	ac.UserAgent = r.UserAgent()
	ac.TraceID = otelx.TraceID(r.Context())
	return ac
}

func (s *Service) handleAllowedTools(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	tools, err := s.AllowedTools(r.Context(), c, auditContext(r, c))
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"subject_id": c.Subject, "tools": tools})
}

func (s *Service) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	var req AuthorizeRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", err.Error())
		return
	}
	var fields []httpx.FieldError
	if !toolNameRe.MatchString(req.Tool) {
		fields = append(fields, httpx.FieldError{Field: "tool", Message: "must match ^[a-z][a-z0-9_]{0,63}$"})
	}
	if !slices.Contains(actions, req.Action) {
		fields = append(fields, httpx.FieldError{Field: "action", Message: "must be read or write"})
	}
	if req.AgentID != "" && !toolNameRe.MatchString(req.AgentID) {
		fields = append(fields, httpx.FieldError{Field: "agent_id", Message: "must match ^[a-z][a-z0-9_]{0,63}$"})
	}
	if fields != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "invalid request", fields...)
		return
	}
	resp, err := s.Authorize(r.Context(), c, auditContext(r, c), req)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Service) handleCheck(w http.ResponseWriter, r *http.Request) {
	c, _ := auth.ClaimsFrom(r.Context())
	var req CheckRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", err.Error())
		return
	}
	var fields []httpx.FieldError
	if req.ResourceType != "document" {
		fields = append(fields, httpx.FieldError{Field: "resource_type", Message: "must be document"})
	}
	if !slices.Contains(actions, req.Action) {
		fields = append(fields, httpx.FieldError{Field: "action", Message: "must be read or write"})
	}
	if n := len(req.ResourceIDs); n < 1 || n > 100 {
		fields = append(fields, httpx.FieldError{Field: "resource_ids", Message: "1..100 items"})
	}
	for _, id := range req.ResourceIDs {
		if !uuidRe.MatchString(id) {
			fields = append(fields, httpx.FieldError{Field: "resource_ids", Message: "must be uuids"})
			break
		}
	}
	if fields != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "invalid request", fields...)
		return
	}
	resp, err := s.Check(r.Context(), c, auditContext(r, c), req)
	if err != nil {
		writeErr(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	var d *Denied
	if errors.As(err, &d) {
		httpx.WriteProblem(w, r, d.Status, d.Code, d.Detail)
		return
	}
	slog.ErrorContext(r.Context(), "authz failure", "err", err, "request_id", httpx.RequestIDFrom(r.Context()))
	// fail closed: callers treat anything but 200 as deny (DESIGN §13)
	httpx.WriteProblem(w, r, http.StatusServiceUnavailable, "authz.unavailable", "authorization service error")
}
