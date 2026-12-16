package ingest

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/httpx"
)

// HTTP exposes the SFTPGo webhook and the failure list/retry used by bff's
// admin UI. Callers authenticate with a shared token (docs/02-api §4.4;
// ponytail: static token instead of HMAC+timestamp — SFTPGo cannot compute an
// HMAC; replay is bounded by idempotency on s3_key+etag).
type HTTP struct {
	Svc   *Service
	Token string
}

// ingestSem caps concurrent ingests (PDF extraction, embedding, one LLM call each).
var ingestSem = make(chan struct{}, 4)

func (h *HTTP) Routes(mux *http.ServeMux) {
	mux.Handle("POST /v1/sftpgo/events", h.auth(http.HandlerFunc(h.sftpgoEvent)))
	mux.Handle("POST /v1/ingest", h.auth(http.HandlerFunc(h.manual)))
	mux.Handle("GET /v1/failures", h.auth(http.HandlerFunc(h.failures)))
	mux.Handle("POST /v1/failures/{id}/retry", h.auth(http.HandlerFunc(h.retry)))
}

func (h *HTTP) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Ingest-Token")), []byte(h.Token)) != 1 {
			httpx.WriteProblem(w, r, http.StatusUnauthorized, "auth.service_identity_required", "missing or invalid X-Ingest-Token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sftpgoPayload is what deploy/compose/sftpgo-setup (the event action body
// template) sends. FsPath is the object key for S3-backed users.
type sftpgoPayload struct {
	Event        string `json:"event"`
	Username     string `json:"username"`
	VirtualPath  string `json:"virtual_path"`
	FsPath       string `json:"fs_path"`
	FsTargetPath string `json:"fs_target_path"`
	FileSize     int64  `json:"file_size"`
	Status       int    `json:"status"`
}

func (h *HTTP) sftpgoEvent(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "unreadable body")
		return
	}
	var p sftpgoPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.Event == "" || p.FsPath == "" {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "event and fs_path required")
		return
	}
	if p.Status != 0 && p.Status != 1 { // SFTPGo: 1 = ok, 2 = failed, 3 = quota exceeded
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"ignored": "status " + strconv.Itoa(p.Status)})
		return
	}
	ev := Event{Type: p.Event, Key: strings.TrimPrefix(p.FsPath, "/"), TargetKey: strings.TrimPrefix(p.FsTargetPath, "/"), Username: p.Username, Size: p.FileSize, Raw: raw}
	// SFTPGo gives the hook ~170s and drops the connection after; a bulk upload
	// must not turn that into "context canceled" half-way through embedding.
	// ponytail: in-process semaphore + detached context; a queue (SQS) if ingest ever runs more than one replica.
	ingestSem <- struct{}{}
	defer func() { <-ingestSem }()
	if err := h.Svc.Handle(context.WithoutCancel(r.Context()), ev); err != nil {
		// recorded in kb.ingest_failures; tell SFTPGo so it shows the action as failed
		httpx.WriteProblem(w, r, http.StatusUnprocessableEntity, "ingest.failed", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": ev.Key})
}

// manual (re)ingests a key directly: backfills, tests, ops.
func (h *HTTP) manual(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key   string `json:"key"`
		Event string `json:"event"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil || req.Key == "" {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "key required")
		return
	}
	if req.Event == "" {
		req.Event = "upload"
	}
	ev := Event{Type: req.Event, Key: strings.TrimPrefix(req.Key, "/"), Username: "manual"}
	ingestSem <- struct{}{}
	defer func() { <-ingestSem }()
	if err := h.Svc.Handle(context.WithoutCancel(r.Context()), ev); err != nil {
		httpx.WriteProblem(w, r, http.StatusUnprocessableEntity, "ingest.failed", err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "key": ev.Key})
}

func (h *HTTP) failures(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := httpx.PageParams(r)
	if !ok {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "limit must be 1..500; cursor is not one this endpoint returned")
		return
	}
	rows, err := h.Svc.DB.Query(r.Context(), `
		SELECT id, coalesce(tenant_id,''), s3_key, event_type, error, attempts, last_attempt_at, resolved_at
		  FROM kb.ingest_failures ORDER BY (resolved_at IS NULL) DESC, last_attempt_at DESC, id LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusInternalServerError, "internal.error", "query failed")
		return
	}
	type failure struct {
		ID         int64      `json:"id"`
		TenantID   string     `json:"tenant_id"`
		S3Key      string     `json:"s3_key"`
		EventType  string     `json:"event_type"`
		Error      string     `json:"error"`
		Attempts   int        `json:"attempts"`
		LastAt     time.Time  `json:"last_attempt_at"`
		ResolvedAt *time.Time `json:"resolved_at"`
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (failure, error) {
		var f failure
		err := row.Scan(&f.ID, &f.TenantID, &f.S3Key, &f.EventType, &f.Error, &f.Attempts, &f.LastAt, &f.ResolvedAt)
		return f, err
	})
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusInternalServerError, "internal.error", "scan failed")
		return
	}
	if list == nil {
		list = []failure{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"failures": list, "next_cursor": httpx.NextOffset(len(list), limit, offset)})
}

func (h *HTTP) retry(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "id must be an integer")
		return
	}
	ingestSem <- struct{}{}
	defer func() { <-ingestSem }()
	if err := h.Svc.Retry(context.WithoutCancel(r.Context()), id); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.WriteProblem(w, r, http.StatusNotFound, "ingest.failure_not_found", "no open failure with that id")
			return
		}
		httpx.WriteProblem(w, r, http.StatusUnprocessableEntity, "ingest.failed", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
