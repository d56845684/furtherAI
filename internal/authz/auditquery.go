package authz

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/httpx"
)

// Audit read API (docs/openapi/bff.yaml "稽核"; bff proxies here). Reads go
// through AuditDB, a pool connected as the `auditor` PG role — the only role
// with SELECT on audit.*. Caller must hold RoleAuditor. Each query is itself
// an audit.events row (category=export, action=audit.query) written via the
// service pool in the same request.
//
// ponytail: rows are returned as stored. PII columns are redacted at write
// time by the triggers (audit.enable redact list), so there is nothing extra
// to mask and the reveal-request flow is not implemented; `masked` is always
// true. Cursor = events/record_changes.id (identity, descending).

func (s *Service) auditRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	h := func(f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.AuditDB == nil {
				httpx.WriteProblem(w, r, http.StatusServiceUnavailable, "audit.unavailable", "audit read pool not configured")
				return
			}
			s.admin(w, r, RoleAuditor, f)
		}))
	}
	mux.Handle("GET /v1/audit/events", h(s.queryEvents))
	mux.Handle("GET /v1/audit/events/{event_id}", h(s.getEvent))
	mux.Handle("GET /v1/audit/changes", h(s.queryChanges))
}

func timeRange(r *http.Request) (time.Time, time.Time, error) {
	q := r.URL.Query()
	from, err1 := time.Parse(time.RFC3339, q.Get("from"))
	to, err2 := time.Parse(time.RFC3339, q.Get("to"))
	if err1 != nil || err2 != nil || !to.After(from) || to.Sub(from) > 92*24*time.Hour {
		return from, to, bad(http.StatusBadRequest, "validation.invalid_params", "from/to required (RFC3339), to > from, range ≤ 92 days")
	}
	return from, to, nil
}

func cursorID(cursor string) (int64, error) {
	if cursor == "" {
		return 1 << 62, nil
	}
	id, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return 0, bad(http.StatusBadRequest, "validation.invalid_params", "bad cursor")
	}
	return id, nil
}

type auditRow struct {
	ID  int64
	Row json.RawMessage
}

func (s *Service) collect(ctx context.Context, sql string, args ...any) ([]auditRow, error) {
	rows, _ := s.AuditDB.Query(ctx, sql, args...)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[auditRow])
}

func (s *Service) logQuery(ctx context.Context, tx pgx.Tx, sub Subject, queryType string, filters map[string]string, n int) error {
	_, err := s.Audit.Log(ctx, tx, audit.Event{
		Category: audit.CategoryExport, Action: "audit.query", Outcome: audit.OutcomeSuccess, ResourceType: "audit",
		Details:    map[string]any{"query_type": queryType, "filters": filters, "row_count": n},
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID,
	})
	return err
}

func writeRows(w http.ResponseWriter, items []auditRow, limit int, extra map[string]any) {
	out := map[string]any{"items": rawRows(items), "next_cursor": nil}
	if len(items) == limit {
		out["next_cursor"] = strconv.FormatInt(items[len(items)-1].ID, 10)
	}
	for k, v := range extra {
		out[k] = v
	}
	httpx.WriteJSON(w, 200, out)
}

func rawRows(items []auditRow) []json.RawMessage {
	out := make([]json.RawMessage, len(items))
	for i, it := range items {
		out[i] = it.Row
	}
	return out
}

func filters(r *http.Request, keys ...string) map[string]string {
	m := map[string]string{}
	for _, k := range keys {
		if v := r.URL.Query().Get(k); v != "" {
			m[k] = v
		}
	}
	return m
}

func (s *Service) queryEvents(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	from, to, err := timeRange(r)
	if err != nil {
		return err
	}
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	cid, err := cursorID(cursor)
	if err != nil {
		return err
	}
	f := filters(r, "actor_id", "category", "action", "outcome", "resource_type", "resource_id", "request_id", "chat_id", "tool", "service")
	items, err := s.collect(r.Context(), `
		SELECT id, to_jsonb(e) - 'id' - 'db_user' FROM audit.events e
		 WHERE tenant_id = $1 AND occurred_at >= $2 AND occurred_at < $3 AND id < $4
		   AND ($6 = '' OR actor_id = $6) AND ($7 = '' OR category = $7) AND ($8 = '' OR action = $8)
		   AND ($9 = '' OR outcome = $9) AND ($10 = '' OR resource_type = $10) AND ($11 = '' OR $11 = ANY (resource_ids))
		   AND ($12 = '' OR request_id::text = $12) AND ($13 = '' OR chat_id = $13) AND ($14 = '' OR tool = $14) AND ($15 = '' OR service = $15)
		 ORDER BY id DESC LIMIT $5`,
		sub.TenantID, from, to, cid, limit,
		f["actor_id"], f["category"], f["action"], f["outcome"], f["resource_type"], f["resource_id"], f["request_id"], f["chat_id"], f["tool"], f["service"])
	if err != nil {
		return err
	}
	if err := s.logQuery(r.Context(), tx, sub, "events", f, len(items)); err != nil {
		return err
	}
	writeRows(w, items, limit, nil)
	return nil
}

func (s *Service) getEvent(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	id := r.PathValue("event_id")
	if !uuidRe.MatchString(id) {
		return bad(http.StatusNotFound, CodeNotFound, "event not found")
	}
	items, err := s.collect(r.Context(), `SELECT id, to_jsonb(e) - 'id' - 'db_user' FROM audit.events e WHERE tenant_id = $1 AND event_id = $2`, sub.TenantID, id)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return bad(http.StatusNotFound, CodeNotFound, "event not found")
	}
	if err := s.logQuery(r.Context(), tx, sub, "event", map[string]string{"event_id": id}, 1); err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, items[0].Row)
	return nil
}

func (s *Service) queryChanges(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	from, to, err := timeRange(r)
	if err != nil {
		return err
	}
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	cid, err := cursorID(cursor)
	if err != nil {
		return err
	}
	f := filters(r, "table_name", "row_pk", "actor_id", "request_id", "approval_id", "op")
	if pk := f["row_pk"]; pk != "" && !json.Valid([]byte(pk)) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "row_pk must be JSON")
	}
	// ponytail: record_changes has no tenant column; scope by the row's own
	// tenant_id when it has one. Add a tenant_id column before multi-tenant use.
	items, err := s.collect(r.Context(), `
		SELECT id, to_jsonb(c) - 'id' - 'db_user' FROM audit.record_changes c
		 WHERE occurred_at >= $2 AND occurred_at < $3 AND id < $4
		   AND coalesce(new_row->>'tenant_id', old_row->>'tenant_id', $1) = $1
		   AND ($6 = '' OR table_name = $6) AND ($7 = '' OR row_pk @> $7::jsonb) AND ($8 = '' OR actor_id = $8)
		   AND ($9 = '' OR request_id::text = $9) AND ($10 = '' OR approval_id::text = $10) AND ($11 = '' OR op = $11)
		 ORDER BY id DESC LIMIT $5`,
		sub.TenantID, from, to, cid, limit, f["table_name"], f["row_pk"], f["actor_id"], f["request_id"], f["approval_id"], f["op"])
	if err != nil {
		return err
	}
	if err := s.logQuery(r.Context(), tx, sub, "changes", f, len(items)); err != nil {
		return err
	}
	writeRows(w, items, limit, map[string]any{"masked": true})
	return nil
}
