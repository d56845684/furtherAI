package authz

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/httpx"
)

// Admin API (docs/openapi/authz.yaml "管理 API"). Caller must hold RoleAdmin in
// authz.subject_roles (DB, not token). Every write runs under an admin audit
// context carrying the mandatory reason, so audit.record_changes gets
// reason/channel=admin from the triggers and one audit.events row is written
// per operation. All rows are scoped to the caller's tenant.
//
// ponytail: If-Match is honoured when sent (412 on mismatch) but not required
// (no 428); Idempotency-Key ignored (PUTs are idempotent by construction);
// cursor = last id of the previous page (keyset on primary key).

const (
	RoleAdmin   = "platform_admin"
	RoleAuditor = "auditor"

	CodeAdminRequired = "authz.admin_required"
	CodeNotFound      = "not_found"
	CodeExists        = "conflict.already_exists"
	CodeStale         = "conflict.stale_version"
)

var (
	idRe     = regexp.MustCompile(`^[a-zA-Z0-9_:@.\-]{1,128}$`)
	roleIDRe = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
)

type Stamp struct {
	CreatedAt  time.Time `json:"created_at"`
	CreatedBy  string    `json:"created_by"`
	UpdatedAt  time.Time `json:"updated_at"`
	UpdatedBy  string    `json:"updated_by"`
	RowVersion int64     `json:"row_version"`
}

type Role struct {
	ID          string  `json:"id"`
	TenantID    string  `json:"tenant_id"`
	Description *string `json:"description"`
	Stamp
}

type Permission struct {
	Tool   string `json:"tool"`
	Action string `json:"action"`
}

type AdminSubject struct {
	ID          string   `json:"id"`
	TenantID    string   `json:"tenant_id"`
	DisplayName *string  `json:"display_name"`
	DeptIDs     []string `json:"dept_ids"`
	Disabled    bool     `json:"disabled"`
	Roles       []string `json:"roles"`
	Stamp
}

type DocumentACL struct {
	DocID      string   `json:"doc_id"`
	TenantID   string   `json:"tenant_id"`
	S3Key      string   `json:"s3_key"`
	Title      *string  `json:"title"`
	AllowDepts []string `json:"allow_depts"`
	AllowUsers []string `json:"allow_users"`
	Class      string   `json:"classification"` // P17: public | internal | confidential | restricted
	Stamp
}

type page[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// AdminRoutes mounts the admin + audit endpoints.
func (s *Service) AdminRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	h := func(f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, RoleAdmin, f) }))
	}
	mux.Handle("GET /v1/agents/tools", requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, "", s.listAgentTools) })))
	mux.Handle("GET /v1/admin/tools", h(s.adminTools))
	mux.Handle("GET /v1/admin/sources", h(s.listSources))
	mux.Handle("GET /v1/admin/sources/check", h(s.checkSources))
	mux.Handle("GET /v1/admin/sources/health", h(s.sourcesHealth))
	mux.Handle("POST /v1/admin/sources", h(s.createSource))
	mux.Handle("PUT /v1/admin/sources/{id}", h(s.putSource))
	mux.Handle("DELETE /v1/admin/sources/{id}", h(s.deleteSource))
	mux.Handle("PUT /v1/admin/agents/{agent_id}/tools", h(s.putAgentTools))
	mux.Handle("GET /v1/admin/roles", h(s.listRoles))
	mux.Handle("POST /v1/admin/roles", h(s.createRole))
	mux.Handle("GET /v1/admin/roles/{role_id}", h(s.getRole))
	mux.Handle("DELETE /v1/admin/roles/{role_id}", h(s.deleteRole))
	mux.Handle("GET /v1/admin/roles/{role_id}/permissions", h(s.getRolePermissions))
	mux.Handle("PUT /v1/admin/roles/{role_id}/permissions", h(s.putRolePermissions))
	mux.Handle("GET /v1/admin/subjects", h(s.listSubjects))
	mux.Handle("GET /v1/admin/subjects/{subject_id}", h(s.getSubject))
	mux.Handle("PATCH /v1/admin/subjects/{subject_id}", h(s.patchSubject))
	mux.Handle("GET /v1/admin/subjects/{subject_id}/roles", h(s.getSubjectRoles))
	mux.Handle("PUT /v1/admin/subjects/{subject_id}/roles", h(s.putSubjectRoles))
	mux.Handle("GET /v1/admin/documents", h(s.listDocuments))
	mux.Handle("GET /v1/admin/documents/{doc_id}", h(s.getDocument))
	mux.Handle("PATCH /v1/admin/documents/{doc_id}", h(s.patchDocument))
	s.auditRoutes(mux, requireUser)
	s.ontologyRoutes(mux, requireUser)
	s.apiKeyRoutes(mux, requireUser)
	s.evalRoutes(mux, requireUser)
	s.traceRoutes(mux, requireUser)
	s.agentRoutes(mux, requireUser)
	s.skillRoutes(mux, requireUser)
	s.grantRoutes(mux, requireUser)
}

// admin runs f inside one audited transaction after verifying the caller
// holds `role` (empty role = any provisioned, enabled user; channel=web).
// Denials are logged like every other authz deny.
func (s *Service) admin(w http.ResponseWriter, r *http.Request, role string, f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) {
	c, _ := auth.ClaimsFrom(r.Context())
	ac := auditContext(r, c)
	ac.Channel = audit.ChannelAdmin
	if role == "" {
		ac.Channel = audit.ChannelWeb
	}
	ac.Reason = httpx.ChangeReason(r)
	var denied *Denied
	err := audit.WithContext(r.Context(), s.DB, ac, func(tx pgx.Tx) error {
		sub, d, err := s.subjectOrDeny(r.Context(), tx, c)
		if err != nil {
			return err
		}
		// role may list alternatives: "platform_admin|evaluator"
		if d == nil && role != "" && !slices.ContainsFunc(strings.Split(role, "|"), func(x string) bool { return slices.Contains(sub.Roles, x) }) {
			d = &Denied{CodeAdminRequired, "role " + role + " required", http.StatusForbidden}
		}
		if d != nil {
			denied = d
			return s.logDeny(r.Context(), tx, sub, d, AuthorizeRequest{Tool: r.Method + " " + r.URL.Path}, "", nil)
		}
		return f(w, r, sub, tx)
	})
	switch {
	case err == nil && denied != nil:
		writeErr(w, r, denied)
	case err != nil:
		writeErr(w, r, err)
	}
}

// bad is a client error raised inside the transaction: it rolls back and
// writeErr maps it to problem+json like a policy denial.
func bad(status int, code, detail string) error { return &Denied{code, detail, status} }

func limitCursor(r *http.Request) (int, string, error) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			return 0, "", bad(http.StatusBadRequest, "validation.invalid_params", "limit must be 1..500")
		}
		limit = n
	}
	return limit, r.URL.Query().Get("cursor"), nil
}

func next[T any](items []T, limit int, last func(T) string) *string {
	if len(items) < limit {
		return nil
	}
	c := last(items[len(items)-1])
	return &c
}

// ifMatch enforces the optimistic-lock header when present.
func ifMatch(r *http.Request, rowVersion int64) error {
	if v := strings.Trim(r.Header.Get("If-Match"), `"`); v != "" && v != strconv.FormatInt(rowVersion, 10) {
		return bad(http.StatusPreconditionFailed, CodeStale, "row_version is "+strconv.FormatInt(rowVersion, 10))
	}
	return nil
}

// reason sets the change reason for the triggers (audit.record_changes.reason)
// mid-transaction; bodies carry it, so it cannot be set before set_context.
func reason(ctx context.Context, tx pgx.Tx, reason string) error {
	if l := len(strings.TrimSpace(reason)); l == 0 || l > 500 {
		return bad(http.StatusBadRequest, "validation.invalid_params", "reason is required (1..500 chars)")
	}
	_, err := tx.Exec(ctx, `SELECT audit.set_context(audit.current_context() || jsonb_build_object('reason', $1::text))`, reason)
	return err
}

func (s *Service) event(ctx context.Context, tx pgx.Tx, sub Subject, action, resourceType string, ids []string, details map[string]any, justification string) error {
	_, err := s.Audit.Log(ctx, tx, audit.Event{
		Category: audit.CategoryPermission, Action: action, Outcome: audit.OutcomeSuccess,
		ResourceType: resourceType, ResourceIDs: ids, Details: details, Justification: justification,
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID,
	})
	return err
}

func etag(w http.ResponseWriter, v int64) { w.Header().Set("ETag", `"`+strconv.FormatInt(v, 10)+`"`) }

// ───────────────────────── roles ─────────────────────────

const roleCols = `id, tenant_id, description, created_at, created_by, updated_at, updated_by, row_version`

func scanRole(row pgx.CollectableRow) (Role, error) {
	var x Role
	err := row.Scan(&x.ID, &x.TenantID, &x.Description, &x.CreatedAt, &x.CreatedBy, &x.UpdatedAt, &x.UpdatedBy, &x.RowVersion)
	return x, err
}

func (s *Service) loadRole(ctx context.Context, tx pgx.Tx, tenant, id string) (Role, error) {
	rows, _ := tx.Query(ctx, `SELECT `+roleCols+` FROM authz.roles WHERE tenant_id = $1 AND id = $2`, tenant, id)
	x, err := pgx.CollectExactlyOneRow(rows, scanRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, bad(http.StatusNotFound, CodeNotFound, "role not found")
	}
	return x, err
}

func (s *Service) listRoles(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+roleCols+` FROM authz.roles WHERE tenant_id = $1 AND id > $2 ORDER BY id LIMIT $3`, sub.TenantID, cursor, limit)
	items, err := pgx.CollectRows(rows, scanRole)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, page[Role]{Items: orEmpty(items), NextCursor: next(items, limit, func(x Role) string { return x.ID })})
	return nil
}

func (s *Service) createRole(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var req struct {
		ID          string  `json:"id"`
		Description *string `json:"description"`
		Reason      string  `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	if !roleIDRe.MatchString(req.ID) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "id must match ^[a-z0-9_]{1,64}$")
	}
	if err := reason(r.Context(), tx, req.Reason); err != nil {
		return err
	}
	tag, err := tx.Exec(r.Context(), `INSERT INTO authz.roles (id, tenant_id, description) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, req.ID, sub.TenantID, req.Description)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return bad(http.StatusConflict, CodeExists, "role already exists")
	}
	if err := s.event(r.Context(), tx, sub, "role.create", "role", []string{req.ID}, map[string]any{"role_id": req.ID}, req.Reason); err != nil {
		return err
	}
	x, err := s.loadRole(r.Context(), tx, sub.TenantID, req.ID)
	if err != nil {
		return err
	}
	etag(w, x.RowVersion)
	w.Header().Set("Location", "/v1/admin/roles/"+x.ID)
	httpx.WriteJSON(w, http.StatusCreated, x)
	return nil
}

func (s *Service) getRole(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	x, err := s.loadRole(r.Context(), tx, sub.TenantID, r.PathValue("role_id"))
	if err != nil {
		return err
	}
	etag(w, x.RowVersion)
	httpx.WriteJSON(w, 200, x)
	return nil
}

func (s *Service) deleteRole(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	x, err := s.loadRole(r.Context(), tx, sub.TenantID, r.PathValue("role_id"))
	if err != nil {
		return err
	}
	if err := ifMatch(r, x.RowVersion); err != nil {
		return err
	}
	if err := reason(r.Context(), tx, httpx.ChangeReason(r)); err != nil {
		return err
	}
	// ON DELETE CASCADE removes subject_roles / role_permissions; each row is in record_changes
	if _, err := tx.Exec(r.Context(), `DELETE FROM authz.roles WHERE tenant_id = $1 AND id = $2`, sub.TenantID, x.ID); err != nil {
		return err
	}
	if err := s.event(r.Context(), tx, sub, "role.delete", "role", []string{x.ID}, map[string]any{"role_id": x.ID}, ""); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func rolePermissions(ctx context.Context, tx pgx.Tx, roleID string) ([]Permission, error) {
	rows, _ := tx.Query(ctx, `SELECT tool, action FROM authz.role_permissions WHERE role_id = $1 ORDER BY tool, action`, roleID)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Permission])
}

func (s *Service) getRolePermissions(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	x, err := s.loadRole(r.Context(), tx, sub.TenantID, r.PathValue("role_id"))
	if err != nil {
		return err
	}
	perms, err := rolePermissions(r.Context(), tx, x.ID)
	if err != nil {
		return err
	}
	etag(w, x.RowVersion)
	httpx.WriteJSON(w, 200, map[string]any{"role_id": x.ID, "permissions": orEmpty(perms), "row_version": x.RowVersion})
	return nil
}

func (s *Service) putRolePermissions(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var req struct {
		Permissions []Permission `json:"permissions"`
		Reason      string       `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	if len(req.Permissions) > 500 {
		return bad(http.StatusBadRequest, "validation.invalid_params", "at most 500 permissions")
	}
	for _, p := range req.Permissions {
		// ponytail: name shape only; tools.yaml lookup (authz.tool_unknown) when authz gets a copy of the registry
		if !toolNameRe.MatchString(p.Tool) || !slices.Contains(actions, p.Action) {
			return bad(http.StatusBadRequest, "validation.invalid_params", "bad permission "+p.Tool+":"+p.Action)
		}
	}
	x, err := s.loadRole(r.Context(), tx, sub.TenantID, r.PathValue("role_id"))
	if err != nil {
		return err
	}
	if err := ifMatch(r, x.RowVersion); err != nil {
		return err
	}
	if err := reason(r.Context(), tx, req.Reason); err != nil {
		return err
	}
	cur, err := rolePermissions(r.Context(), tx, x.ID)
	if err != nil {
		return err
	}
	// set semantics as INSERT/DELETE diffs so record_changes shows each grant/revoke
	var granted, revoked []string
	for _, p := range cur {
		if !slices.Contains(req.Permissions, p) {
			if _, err := tx.Exec(r.Context(), `DELETE FROM authz.role_permissions WHERE role_id = $1 AND tool = $2 AND action = $3`, x.ID, p.Tool, p.Action); err != nil {
				return err
			}
			revoked = append(revoked, p.Tool+":"+p.Action)
		}
	}
	for _, p := range req.Permissions {
		if !slices.Contains(cur, p) {
			if _, err := tx.Exec(r.Context(), `INSERT INTO authz.role_permissions (role_id, tool, action) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, x.ID, p.Tool, p.Action); err != nil {
				return err
			}
			granted = append(granted, p.Tool+":"+p.Action)
		}
	}
	// bump the role's row_version (stamp trigger) so ETag changes
	if _, err := tx.Exec(r.Context(), `UPDATE authz.roles SET updated_at = clock_timestamp() WHERE id = $1`, x.ID); err != nil {
		return err
	}
	for action, list := range map[string][]string{"role_permission.grant": granted, "role_permission.revoke": revoked} {
		if len(list) > 0 {
			if err := s.event(r.Context(), tx, sub, action, "role", []string{x.ID}, map[string]any{"role_id": x.ID, "permissions": list}, req.Reason); err != nil {
				return err
			}
		}
	}
	return s.getRolePermissions(w, r, sub, tx)
}

// ───────────────────────── subjects ─────────────────────────

const subjectCols = `s.id, s.tenant_id, s.display_name, s.dept_ids, s.disabled,
	coalesce(array_agg(sr.role_id ORDER BY sr.role_id) FILTER (WHERE sr.role_id IS NOT NULL), '{}'),
	s.created_at, s.created_by, s.updated_at, s.updated_by, s.row_version
	FROM authz.subjects s LEFT JOIN authz.subject_roles sr ON sr.subject_id = s.id`

func scanSubject(row pgx.CollectableRow) (AdminSubject, error) {
	var x AdminSubject
	err := row.Scan(&x.ID, &x.TenantID, &x.DisplayName, &x.DeptIDs, &x.Disabled, &x.Roles, &x.CreatedAt, &x.CreatedBy, &x.UpdatedAt, &x.UpdatedBy, &x.RowVersion)
	return x, err
}

func (s *Service) loadAdminSubject(ctx context.Context, tx pgx.Tx, tenant, id string) (AdminSubject, error) {
	rows, _ := tx.Query(ctx, `SELECT `+subjectCols+` WHERE s.tenant_id = $1 AND s.id = $2 GROUP BY s.id`, tenant, id)
	x, err := pgx.CollectExactlyOneRow(rows, scanSubject)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, bad(http.StatusNotFound, CodeNotFound, "subject not found")
	}
	return x, err
}

func (s *Service) listSubjects(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	var disabled *bool
	if v := q.Get("disabled"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return bad(http.StatusBadRequest, "validation.invalid_params", "disabled must be boolean")
		}
		disabled = &b
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+subjectCols+`
		WHERE s.tenant_id = $1 AND s.id > $2
		  AND ($4 = '' OR s.id LIKE $4 || '%')
		  AND ($5 = '' OR $5 = ANY (s.dept_ids))
		  AND ($6 = '' OR EXISTS (SELECT 1 FROM authz.subject_roles x WHERE x.subject_id = s.id AND x.role_id = $6))
		  AND ($7::boolean IS NULL OR s.disabled = $7)
		GROUP BY s.id ORDER BY s.id LIMIT $3`,
		sub.TenantID, cursor, limit, q.Get("q"), q.Get("dept_id"), q.Get("role_id"), disabled)
	items, err := pgx.CollectRows(rows, scanSubject)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, page[AdminSubject]{Items: orEmpty(items), NextCursor: next(items, limit, func(x AdminSubject) string { return x.ID })})
	return nil
}

func (s *Service) getSubject(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	x, err := s.loadAdminSubject(r.Context(), tx, sub.TenantID, r.PathValue("subject_id"))
	if err != nil {
		return err
	}
	etag(w, x.RowVersion)
	httpx.WriteJSON(w, 200, x)
	return nil
}

func (s *Service) patchSubject(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var req struct {
		DeptIDs  *[]string `json:"dept_ids"`
		Disabled *bool     `json:"disabled"`
		Reason   string    `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	if req.DeptIDs == nil && req.Disabled == nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", "nothing to change")
	}
	if req.DeptIDs != nil && !allMatch(*req.DeptIDs, idRe, 50) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "dept_ids: at most 50 ids of [a-zA-Z0-9_:@.-]")
	}
	if req.DeptIDs != nil && s.DeptsManagedByIdP {
		return bad(http.StatusConflict, "subject.managed_by_idp", "departments are provisioned by the IdP (SCIM); change them there")
	}
	x, err := s.loadAdminSubject(r.Context(), tx, sub.TenantID, r.PathValue("subject_id"))
	if err != nil {
		return err
	}
	if err := ifMatch(r, x.RowVersion); err != nil {
		return err
	}
	if err := reason(r.Context(), tx, req.Reason); err != nil {
		return err
	}
	if _, err := tx.Exec(r.Context(), `UPDATE authz.subjects SET dept_ids = coalesce($3, dept_ids), disabled = coalesce($4, disabled) WHERE tenant_id = $1 AND id = $2`,
		sub.TenantID, x.ID, req.DeptIDs, req.Disabled); err != nil {
		return err
	}
	action, changed := "subject.update", []string{}
	if req.DeptIDs != nil {
		changed = append(changed, "dept_ids")
	}
	if req.Disabled != nil && *req.Disabled != x.Disabled {
		changed = append(changed, "disabled")
		action = map[bool]string{true: "subject.disable", false: "subject.enable"}[*req.Disabled]
	}
	if err := s.event(r.Context(), tx, sub, action, "subject", []string{x.ID}, map[string]any{"changed": changed}, req.Reason); err != nil {
		return err
	}
	return s.getSubject(w, r, sub, tx)
}

func (s *Service) getSubjectRoles(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	x, err := s.loadAdminSubject(r.Context(), tx, sub.TenantID, r.PathValue("subject_id"))
	if err != nil {
		return err
	}
	etag(w, x.RowVersion)
	httpx.WriteJSON(w, 200, map[string]any{"subject_id": x.ID, "role_ids": x.Roles, "row_version": x.RowVersion})
	return nil
}

func (s *Service) putSubjectRoles(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var req struct {
		RoleIDs []string `json:"role_ids"`
		Reason  string   `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	if !allMatch(req.RoleIDs, idRe, 50) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "role_ids: at most 50 ids")
	}
	x, err := s.loadAdminSubject(r.Context(), tx, sub.TenantID, r.PathValue("subject_id"))
	if err != nil {
		return err
	}
	if err := ifMatch(r, x.RowVersion); err != nil {
		return err
	}
	// roles must exist in the same tenant
	var n int
	if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM authz.roles WHERE tenant_id = $1 AND id = ANY ($2)`, sub.TenantID, req.RoleIDs).Scan(&n); err != nil {
		return err
	}
	if n != len(dedupe(req.RoleIDs)) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "unknown role in role_ids")
	}
	if err := reason(r.Context(), tx, req.Reason); err != nil {
		return err
	}
	var granted, revoked []string
	for _, role := range x.Roles {
		if !slices.Contains(req.RoleIDs, role) {
			if _, err := tx.Exec(r.Context(), `DELETE FROM authz.subject_roles WHERE subject_id = $1 AND role_id = $2`, x.ID, role); err != nil {
				return err
			}
			revoked = append(revoked, role)
		}
	}
	for _, role := range dedupe(req.RoleIDs) {
		if !slices.Contains(x.Roles, role) {
			if _, err := tx.Exec(r.Context(), `INSERT INTO authz.subject_roles (subject_id, role_id) VALUES ($1, $2)`, x.ID, role); err != nil {
				return err
			}
			granted = append(granted, role)
		}
	}
	if _, err := tx.Exec(r.Context(), `UPDATE authz.subjects SET updated_at = clock_timestamp() WHERE id = $1`, x.ID); err != nil {
		return err
	}
	for action, list := range map[string][]string{"subject_role.grant": granted, "subject_role.revoke": revoked} {
		if len(list) > 0 {
			if err := s.event(r.Context(), tx, sub, action, "subject", []string{x.ID}, map[string]any{"role_ids": list}, req.Reason); err != nil {
				return err
			}
		}
	}
	return s.getSubjectRoles(w, r, sub, tx)
}

// ───────────────────────── documents ─────────────────────────

const docCols = `doc_id::text, tenant_id, s3_key, title, allow_depts, allow_users, classification, created_at, created_by, updated_at, updated_by, row_version`

func scanDoc(row pgx.CollectableRow) (DocumentACL, error) {
	var x DocumentACL
	err := row.Scan(&x.DocID, &x.TenantID, &x.S3Key, &x.Title, &x.AllowDepts, &x.AllowUsers, &x.Class, &x.CreatedAt, &x.CreatedBy, &x.UpdatedAt, &x.UpdatedBy, &x.RowVersion)
	return x, err
}

func (s *Service) loadDoc(ctx context.Context, tx pgx.Tx, tenant, id string) (DocumentACL, error) {
	if !uuidRe.MatchString(id) {
		return DocumentACL{}, bad(http.StatusNotFound, CodeNotFound, "document not found")
	}
	rows, _ := tx.Query(ctx, `SELECT `+docCols+` FROM authz.document_acl WHERE tenant_id = $1 AND doc_id = $2`, tenant, id)
	x, err := pgx.CollectExactlyOneRow(rows, scanDoc)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, bad(http.StatusNotFound, CodeNotFound, "document not found")
	}
	return x, err
}

func (s *Service) listDocuments(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	rows, _ := tx.Query(r.Context(), `SELECT `+docCols+` FROM authz.document_acl
		WHERE tenant_id = $1 AND s3_key > $2
		  AND ($4 = '' OR s3_key LIKE $4 || '%')
		  AND ($5 = '' OR $5 = ANY (allow_depts))
		  AND ($6 = '' OR $6 = ANY (allow_users))
		ORDER BY s3_key LIMIT $3`, sub.TenantID, cursor, limit, q.Get("prefix"), q.Get("dept_id"), q.Get("user_id"))
	items, err := pgx.CollectRows(rows, scanDoc)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, page[DocumentACL]{Items: orEmpty(items), NextCursor: next(items, limit, func(x DocumentACL) string { return x.S3Key })})
	return nil
}

func (s *Service) getDocument(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	x, err := s.loadDoc(r.Context(), tx, sub.TenantID, r.PathValue("doc_id"))
	if err != nil {
		return err
	}
	etag(w, x.RowVersion)
	httpx.WriteJSON(w, 200, x)
	return nil
}

func (s *Service) patchDocument(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var req struct {
		AllowDepts *[]string `json:"allow_depts"`
		AllowUsers *[]string `json:"allow_users"`
		Class      *string   `json:"classification"`
		Reason     string    `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	if req.AllowDepts == nil && req.AllowUsers == nil && req.Class == nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", "nothing to change")
	}
	if req.Class != nil && !dlp.ValidLevel(*req.Class) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "classification: "+strings.Join(dlp.Levels, " | "))
	}
	if (req.AllowDepts != nil && !allMatch(*req.AllowDepts, idRe, 200)) || (req.AllowUsers != nil && !allMatch(*req.AllowUsers, idRe, 1000)) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "allow_depts (≤200) / allow_users (≤1000): ids of [a-zA-Z0-9_:@.-]")
	}
	x, err := s.loadDoc(r.Context(), tx, sub.TenantID, r.PathValue("doc_id"))
	if err != nil {
		return err
	}
	if err := ifMatch(r, x.RowVersion); err != nil {
		return err
	}
	if err := reason(r.Context(), tx, req.Reason); err != nil {
		return err
	}
	if _, err := tx.Exec(r.Context(), `UPDATE authz.document_acl SET allow_depts = coalesce($3, allow_depts), allow_users = coalesce($4, allow_users), classification = coalesce($5, classification) WHERE tenant_id = $1 AND doc_id = $2`,
		sub.TenantID, x.DocID, req.AllowDepts, req.AllowUsers, req.Class); err != nil {
		return err
	}
	after, err := s.loadDoc(r.Context(), tx, sub.TenantID, x.DocID)
	if err != nil {
		return err
	}
	if err := s.event(r.Context(), tx, sub, "acl.update", "document", []string{x.DocID}, map[string]any{
		"allow_depts_before": x.AllowDepts, "allow_depts_after": after.AllowDepts,
		"allow_users_before": x.AllowUsers, "allow_users_after": after.AllowUsers,
		"classification_before": x.Class, "classification_after": after.Class,
	}, req.Reason); err != nil {
		return err
	}
	etag(w, after.RowVersion)
	httpx.WriteJSON(w, 200, after)
	return nil
}

// ───────────────────────── helpers ─────────────────────────

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func allMatch(ids []string, re *regexp.Regexp, max int) bool {
	if len(ids) > max {
		return false
	}
	for _, id := range ids {
		if !re.MatchString(id) {
			return false
		}
	}
	return true
}

func dedupe(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return slices.Compact(out)
}
