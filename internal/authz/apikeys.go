package authz

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
)

// API keys (P12): users issue personal keys for machine clients (MCP, skills,
// scripts); admins see every key in the tenant and can revoke with a reason.
// Rows never change after creation except for revocation; usage comes from
// audit.events (auth_method = apikey:<key_id>) written by bff on every use.

type APIKey struct {
	ID        string     `json:"id"`
	KeyID     string     `json:"key_id"`
	Name      string     `json:"name"`
	SubjectID string     `json:"subject_id"`
	Owner     *string    `json:"owner"`
	CreatedAt time.Time  `json:"created_at"`
	CreatedBy string     `json:"created_by"`
	ExpiresAt *time.Time `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
	RevokedBy *string    `json:"revoked_by"`
	Scopes    []string   `json:"scopes"`   // tool names; empty = owner's full permissions
	IPAllow   []string   `json:"ip_allow"` // CIDRs; empty = any
	// usage, last 30 days (from audit.events; zero when the audit pool is not configured)
	Calls30d   int64      `json:"calls_30d"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

func (s *Service) apiKeyRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	adm := func(f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, RoleAdmin, f) }))
	}
	usr := func(f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, "", f) }))
	}
	mux.Handle("GET /v1/me/api-keys", usr(s.listMyKeys))
	mux.Handle("POST /v1/me/api-keys", usr(s.createKey))
	mux.Handle("DELETE /v1/me/api-keys/{id}", usr(s.revokeMyKey))
	mux.Handle("GET /v1/admin/api-keys", adm(s.listAllKeys))
	mux.Handle("DELETE /v1/admin/api-keys/{id}", adm(s.revokeAnyKey))
}

const keyCols = `k.id::text, k.key_id, k.name, k.subject_id, s.display_name, k.created_at, k.created_by, k.expires_at, k.revoked_at, k.revoked_by, k.scopes, k.ip_allow
	FROM authz.api_keys k JOIN authz.subjects s ON s.id = k.subject_id`

func scanKey(row pgx.CollectableRow) (APIKey, error) {
	var k APIKey
	err := row.Scan(&k.ID, &k.KeyID, &k.Name, &k.SubjectID, &k.Owner, &k.CreatedAt, &k.CreatedBy, &k.ExpiresAt, &k.RevokedAt, &k.RevokedBy, &k.Scopes, &k.IPAllow)
	return k, err
}

// usage fills calls_30d / last_used_at from audit.events via the auditor pool.
func (s *Service) usage(ctx context.Context, tenant string, keys []APIKey) {
	if s.AuditDB == nil || len(keys) == 0 {
		return
	}
	methods := make([]string, len(keys))
	for i, k := range keys {
		methods[i] = "apikey:" + k.KeyID
	}
	rows, err := s.AuditDB.Query(ctx, `SELECT auth_method, count(*), max(occurred_at) FROM audit.events
		WHERE tenant_id = $1 AND action = 'apikey.use' AND auth_method = ANY ($2) AND occurred_at > now() - interval '30 days' GROUP BY 1`, tenant, methods)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var m string
		var n int64
		var last time.Time
		if rows.Scan(&m, &n, &last) == nil {
			for i := range keys {
				if "apikey:"+keys[i].KeyID == m {
					keys[i].Calls30d, keys[i].LastUsedAt = n, &last
				}
			}
		}
	}
}

func (s *Service) listMyKeys(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, offset, ok := httpx.PageParams(r)
	if !ok {
		return bad(http.StatusBadRequest, "validation.invalid_params", "limit must be 1..500; cursor is not one this endpoint returned")
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+keyCols+` WHERE k.tenant_id = $1 AND k.subject_id = $2 ORDER BY k.created_at DESC, k.id LIMIT $3 OFFSET $4`, sub.TenantID, sub.ID, limit, offset)
	items, err := pgx.CollectRows(rows, scanKey)
	if err != nil {
		return err
	}
	s.usage(r.Context(), sub.TenantID, items)
	httpx.WriteJSON(w, 200, map[string]any{"items": orEmpty(items), "next_cursor": httpx.NextOffset(len(items), limit, offset)})
	return nil
}

func (s *Service) listAllKeys(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, offset, ok := httpx.PageParams(r)
	if !ok {
		return bad(http.StatusBadRequest, "validation.invalid_params", "limit must be 1..500; cursor is not one this endpoint returned")
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+keyCols+` WHERE k.tenant_id = $1 ORDER BY k.revoked_at IS NOT NULL, k.created_at DESC, k.id LIMIT $2 OFFSET $3`, sub.TenantID, limit, offset)
	items, err := pgx.CollectRows(rows, scanKey)
	if err != nil {
		return err
	}
	s.usage(r.Context(), sub.TenantID, items)
	httpx.WriteJSON(w, 200, map[string]any{"items": orEmpty(items), "next_cursor": httpx.NextOffset(len(items), limit, offset)})
	return nil
}

func (s *Service) createKey(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var req struct {
		Name          string   `json:"name"`
		ExpiresInDays int      `json:"expires_in_days"`
		Scopes        []string `json:"scopes"`
		IPAllow       []string `json:"ip_allow"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 80 || req.ExpiresInDays < 0 || req.ExpiresInDays > 365 {
		return bad(http.StatusBadRequest, "validation.invalid_params", "name (1..80) required; expires_in_days 0..365 (0 = no expiry)")
	}
	if !allMatch(req.Scopes, toolNameRe, 50) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "scopes: tool names")
	}
	for i, c := range req.IPAllow {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			if a, err2 := netip.ParseAddr(c); err2 == nil {
				p = netip.PrefixFrom(a, a.BitLen())
			} else {
				return bad(http.StatusBadRequest, "validation.invalid_params", "ip_allow: CIDR or IP: "+c)
			}
		}
		req.IPAllow[i] = p.String()
	}
	req.Scopes, req.IPAllow = dedupe(req.Scopes), dedupe(req.IPAllow)
	var n int
	if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM authz.api_keys WHERE subject_id = $1 AND revoked_at IS NULL`, sub.ID).Scan(&n); err != nil {
		return err
	}
	if n >= 10 {
		return bad(http.StatusConflict, "apikey.limit", "at most 10 active keys per user")
	}
	full, keyID, hash, err := auth.NewAPIKey()
	if err != nil {
		return err
	}
	var expires *time.Time
	if req.ExpiresInDays > 0 {
		t := time.Now().Add(time.Duration(req.ExpiresInDays) * 24 * time.Hour)
		expires = &t
	}
	var id string
	if err := tx.QueryRow(r.Context(), `INSERT INTO authz.api_keys (tenant_id, subject_id, name, key_id, secret_sha256, expires_at, scopes, ip_allow) VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id::text`,
		sub.TenantID, sub.ID, req.Name, keyID, hash, expires, orEmpty(req.Scopes), orEmpty(req.IPAllow)).Scan(&id); err != nil {
		return err
	}
	if _, err := s.Audit.Log(r.Context(), tx, audit.Event{Category: audit.CategoryAuth, Action: "apikey.create", Outcome: audit.OutcomeSuccess,
		ResourceType: "api_key", ResourceIDs: []string{keyID}, TenantID: sub.TenantID, ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs,
		Details: map[string]any{"name": req.Name, "expires_at": expires, "scopes": req.Scopes, "ip_allow": req.IPAllow}}); err != nil {
		return err
	}
	// the full key is returned exactly once
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": id, "key_id": keyID, "name": req.Name, "expires_at": expires, "scopes": orEmpty(req.Scopes), "ip_allow": orEmpty(req.IPAllow), "key": full})
	return nil
}

func (s *Service) revoke(ctx context.Context, tx pgx.Tx, sub Subject, id string, ownerOnly bool, reasonText string) error {
	if !uuidRe.MatchString(id) {
		return bad(http.StatusNotFound, CodeNotFound, "key not found")
	}
	if reasonText != "" {
		if err := reason(ctx, tx, reasonText); err != nil {
			return err
		}
	}
	var keyID string
	err := tx.QueryRow(ctx, `UPDATE authz.api_keys SET revoked_at = clock_timestamp(), revoked_by = $3
		 WHERE id = $1 AND tenant_id = $2 AND revoked_at IS NULL AND ($4 = '' OR subject_id = $4) RETURNING key_id`,
		id, sub.TenantID, "user:"+sub.ID, map[bool]string{true: sub.ID, false: ""}[ownerOnly]).Scan(&keyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return bad(http.StatusNotFound, CodeNotFound, "key not found or already revoked")
	}
	if err != nil {
		return err
	}
	_, err = s.Audit.Log(ctx, tx, audit.Event{Category: audit.CategoryAuth, Action: "apikey.revoke", Outcome: audit.OutcomeSuccess,
		ResourceType: "api_key", ResourceIDs: []string{keyID}, TenantID: sub.TenantID, ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, Justification: reasonText})
	return err
}

func (s *Service) revokeMyKey(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	if err := s.revoke(r.Context(), tx, sub, r.PathValue("id"), true, strings.TrimSpace(r.Header.Get("X-Change-Reason"))); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) revokeAnyKey(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	why := strings.TrimSpace(r.Header.Get("X-Change-Reason"))
	if why == "" {
		return bad(http.StatusBadRequest, "validation.invalid_params", "X-Change-Reason required")
	}
	if err := s.revoke(r.Context(), tx, sub, r.PathValue("id"), false, why); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
