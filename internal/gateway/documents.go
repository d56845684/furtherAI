package gateway

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/authz"
	"github.com/ikala/agent-platform/internal/httpx"
)

// Presigner issues short-lived download URLs for the docs bucket.
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (url string, expires time.Time, err error)
}

const presignTTL = 60 * time.Second

var docIDRe = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

// documentURL: authz /v1/check decides (document ACL is not PG-enforced for
// S3 objects), then a 60s presigned GET. Denied → 404, never 403, so the
// endpoint does not confirm a document exists (DESIGN §19.1).
func (h *HTTP) documentURL(w http.ResponseWriter, r *http.Request) {
	if h.Presign == nil {
		httpx.WriteProblem(w, r, http.StatusNotImplemented, "documents.storage_unconfigured", "document storage not configured")
		return
	}
	id := r.PathValue("doc_id")
	if !docIDRe.MatchString(id) {
		httpx.WriteProblem(w, r, http.StatusNotFound, "document.not_found", "no such document")
		return
	}
	c, _ := auth.ClaimsFrom(r.Context())
	rid := httpx.RequestIDFrom(r.Context())
	checker, ok := h.Svc.Authz.(interface {
		Check(ctx context.Context, token, requestID string, req authz.CheckRequest) (*authz.CheckResponse, error)
	})
	if !ok {
		httpx.WriteProblem(w, r, http.StatusNotImplemented, "documents.storage_unconfigured", "authz check unavailable")
		return
	}
	chk, err := checker.Check(r.Context(), auth.TokenFrom(r.Context()), rid, authz.CheckRequest{Action: "read", ResourceType: "document", ResourceIDs: []string{id}})
	if err != nil {
		var d *authz.Denied
		if errors.As(err, &d) {
			httpx.WriteProblem(w, r, http.StatusNotFound, "document.not_found", "no such document")
			return
		}
		httpx.WriteProblem(w, r, http.StatusServiceUnavailable, CodeAuthzUnavailable, "authorization unavailable")
		return
	}
	if len(chk.Allowed) != 1 {
		httpx.WriteProblem(w, r, http.StatusNotFound, "document.not_found", "no such document") // audited as deny by authz
		return
	}

	meta := h.meta(r)
	ac := audit.ForUser(c.Subject, c.Tenant, c.Depts, rid)
	ac.Channel, ac.AgentID, ac.ChatID, ac.TraceID, ac.ClientIP, ac.UserAgent = meta.Channel, meta.AgentID, meta.ChatID, meta.TraceID, meta.ClientIP, meta.UserAgent
	var key, title, url string
	var expires time.Time
	err = audit.WithContext(r.Context(), h.Svc.DB, ac, func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), `SELECT s3_key, coalesce(title, s3_key) FROM authz.document_acl WHERE doc_id = $1`, id).Scan(&key, &title); err != nil {
			return err
		}
		var err error
		if url, expires, err = h.Presign.PresignGet(r.Context(), key, presignTTL); err != nil {
			return err
		}
		_, err = h.Svc.Audit.Log(r.Context(), tx, audit.Event{
			Category: audit.CategoryAccess, Action: "document.download_url", Outcome: audit.OutcomeSuccess,
			ResourceType: "document", ResourceIDs: []string{id}, TenantID: c.Tenant,
			Details: map[string]any{"ttl_seconds": int(presignTTL.Seconds())}, // never the URL itself (docs/04)
		})
		return err
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.WriteProblem(w, r, http.StatusNotFound, "document.not_found", "no such document")
			return
		}
		httpx.WriteProblem(w, r, http.StatusInternalServerError, "internal.error", "could not issue url")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"doc_id": id, "title": title, "url": url, "expires_at": expires.UTC()})
}
