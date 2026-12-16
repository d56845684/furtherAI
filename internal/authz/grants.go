package authz

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/httpx"
)

// Grants (P52): a tool marked risk: critical in tools.yaml — running code,
// sending data out of the platform, an external tool — is not something a role
// carries. On top of the role permission and the agent's tool list, the caller
// needs a grant of their own: given by a platform_admin to someone else, with a
// reason, for a limited time. No role bypasses it, platform_admin included.
//
// Which tools are critical comes from the catalog authz loads (Service.Tools),
// or from the gateway's request when authz runs without one.

const (
	CodeGrantRequired = "authz.grant_required"
	RiskCritical      = "critical"
	maxGrantDays      = 90
)

type ToolGrant struct {
	ID        string     `json:"id"`
	SubjectID string     `json:"subject_id"`
	Tool      string     `json:"tool"`
	Reason    string     `json:"reason"`
	GrantedBy string     `json:"granted_by"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
	CreatedAt time.Time  `json:"created_at"`
}

const grantCols = `id::text, subject_id, tool, reason, granted_by, expires_at, revoked_at, created_at`

// critical reports whether the tool needs a grant.
func (s *Service) critical(tool, risk string) bool {
	if s.Tools != nil {
		if t, ok := s.Tools.Get(tool); ok && t.Risk == RiskCritical {
			return true
		}
	}
	return risk == RiskCritical
}

// activeGrant is the id of the caller's live grant for the tool, "" when there is none.
func activeGrant(ctx context.Context, q querier, subjectID, tool string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT id::text FROM authz.tool_grants WHERE subject_id = $1 AND tool = $2 AND revoked_at IS NULL AND expires_at > now()
		ORDER BY expires_at DESC LIMIT 1`, subjectID, tool).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *Service) grantRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	h := func(f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, RoleAdmin, f) }))
	}
	mux.Handle("GET /v1/admin/tool-grants", h(s.listGrants))
	mux.Handle("POST /v1/admin/tool-grants", h(s.createGrant))
	mux.Handle("DELETE /v1/admin/tool-grants/{id}", h(s.revokeGrant))
}

// listGrants: newest first, paged (?limit=&cursor=, cursor = created_at of the last row), revoked and expired included.
func (s *Service) listGrants(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	before := time.Now().Add(24 * time.Hour)
	if cursor != "" {
		if before, err = time.Parse(time.RFC3339Nano, cursor); err != nil {
			return bad(http.StatusBadRequest, "validation.invalid_params", "cursor is not one this endpoint returned")
		}
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+grantCols+` FROM authz.tool_grants WHERE tenant_id = $1 AND created_at < $2 ORDER BY created_at DESC LIMIT $3`, sub.TenantID, before, limit)
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ToolGrant])
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"items": orEmpty(items), "next_cursor": next(items, limit, func(g ToolGrant) string { return g.CreatedAt.Format(time.RFC3339Nano) })})
	return nil
}

func (s *Service) createGrant(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		SubjectID string `json:"subject_id"`
		Tool      string `json:"tool"`
		Days      int    `json:"days"`
		Reason    string `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	switch {
	case !toolNameRe.MatchString(b.Tool) || b.SubjectID == "" || b.Days < 1 || b.Days > maxGrantDays:
		return bad(http.StatusBadRequest, "validation.invalid_params", "subject_id, tool and days (1..90) are required")
	case b.SubjectID == sub.ID: // two people: the one who decides is not the one who gets it
		return bad(http.StatusForbidden, "grant.self", "a grant cannot be given to yourself")
	case s.Tools != nil && !s.critical(b.Tool, ""):
		return bad(http.StatusBadRequest, "grant.tool_not_critical", "only tools marked risk: critical take grants")
	}
	if err := reason(r.Context(), tx, b.Reason); err != nil {
		return err
	}
	rows, _ := tx.Query(r.Context(), `INSERT INTO authz.tool_grants (tenant_id, subject_id, tool, reason, granted_by, expires_at)
		SELECT tenant_id, id, $3, $4, $5, now() + make_interval(days => $6) FROM authz.subjects WHERE id = $2 AND tenant_id = $1
		RETURNING `+grantCols, sub.TenantID, b.SubjectID, b.Tool, b.Reason, "user:"+sub.ID, b.Days)
	g, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[ToolGrant])
	if errors.Is(err, pgx.ErrNoRows) {
		return bad(http.StatusNotFound, CodeSubjectUnknown, "no such user in this tenant")
	}
	if err != nil {
		return err
	}
	if err := s.event(r.Context(), tx, sub, "grant.create", "tool_grant", []string{g.ID}, map[string]any{"subject_id": g.SubjectID, "tool": g.Tool, "expires_at": g.ExpiresAt}, b.Reason); err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, g)
	return nil
}

func (s *Service) revokeGrant(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	if err := reason(r.Context(), tx, httpx.ChangeReason(r)); err != nil {
		return err
	}
	if !uuidRe.MatchString(r.PathValue("id")) {
		return bad(http.StatusNotFound, "grant.not_found", "no such grant")
	}
	rows, _ := tx.Query(r.Context(), `UPDATE authz.tool_grants SET revoked_at = now(), revoked_by = $3 WHERE tenant_id = $1 AND id = $2::uuid AND revoked_at IS NULL
		RETURNING `+grantCols, sub.TenantID, r.PathValue("id"), "user:"+sub.ID)
	g, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[ToolGrant])
	if errors.Is(err, pgx.ErrNoRows) {
		return bad(http.StatusNotFound, "grant.not_found", "no such grant, or already revoked")
	}
	if err != nil {
		return err
	}
	if err := s.event(r.Context(), tx, sub, "grant.revoke", "tool_grant", []string{g.ID}, map[string]any{"subject_id": g.SubjectID, "tool": g.Tool}, ""); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
