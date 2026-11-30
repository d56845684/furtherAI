package authz

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// ponytail: five hand-written queries; move to sqlc when this file passes ~10.

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

var errSubjectUnknown = errors.New("subject not found")

// loadSubject reads the authoritative subject record (roles/depts come from
// here, never from token claims).
func loadSubject(ctx context.Context, q querier, id string) (Subject, error) {
	s := Subject{ID: id}
	err := q.QueryRow(ctx, `
		SELECT s.tenant_id, s.dept_ids, s.disabled,
		       coalesce(array_agg(sr.role_id ORDER BY sr.role_id) FILTER (WHERE sr.role_id IS NOT NULL), '{}')
		  FROM authz.subjects s
		  LEFT JOIN authz.subject_roles sr ON sr.subject_id = s.id
		 WHERE s.id = $1
		 GROUP BY s.id`, id).Scan(&s.TenantID, &s.DeptIDs, &s.Disabled, &s.Roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, errSubjectUnknown
	}
	return s, err
}

func allowedTools(ctx context.Context, q querier, subjectID string) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT DISTINCT rp.tool
		  FROM authz.role_permissions rp
		  JOIN authz.subject_roles sr ON sr.role_id = rp.role_id
		 WHERE sr.subject_id = $1
		 ORDER BY rp.tool`, subjectID)
	if err != nil {
		return nil, err
	}
	tools, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if tools == nil {
		tools = []string{}
	}
	return tools, err
}

// grantingRole returns the first role that grants tool:action, or "" if none.
func grantingRole(ctx context.Context, q querier, subjectID, tool, action string) (string, error) {
	var role string
	err := q.QueryRow(ctx, `
		SELECT rp.role_id
		  FROM authz.role_permissions rp
		  JOIN authz.subject_roles sr ON sr.role_id = rp.role_id
		 WHERE sr.subject_id = $1 AND rp.tool = $2 AND rp.action = $3
		 ORDER BY rp.role_id
		 LIMIT 1`, subjectID, tool, action).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return role, err
}

func agentAllows(ctx context.Context, q querier, agentID, tool string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM authz.agent_tools WHERE agent_id = $1 AND tool = $2)`, agentID, tool).Scan(&ok)
	return ok, err
}

// allowedDocuments returns the subset of ids the subject may read, per
// authz.document_acl (same rule as the kb.chunks RLS policy).
func allowedDocuments(ctx context.Context, q querier, s Subject, ids []string) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT doc_id::text
		  FROM authz.document_acl
		 WHERE doc_id = ANY ($1::uuid[])
		   AND tenant_id = $2
		   AND ($3 = ANY (allow_users) OR allow_depts && $4::text[])`, ids, s.TenantID, s.ID, s.DeptIDs)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if out == nil {
		out = []string{}
	}
	return out, err
}
