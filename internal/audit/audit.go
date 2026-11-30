// Package audit owns the audit context and event logging: every DB write goes
// through WithContext so audit.set_context() runs in the same transaction
// (DESIGN §12.3), and every recordable event goes through Logger.Log
// (DESIGN §12.5). The SQL functions are SECURITY DEFINER; app roles have no
// direct access to audit.* tables.
package audit

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Enumerations accepted by audit.set_context / audit.log_event.
const (
	ActorUser    = "user"
	ActorService = "service"
	ActorSystem  = "system"

	ChannelWeb   = "web"
	ChannelAPI   = "api"
	ChannelAgent = "agent"
	ChannelSFTP  = "sftp"
	ChannelBatch = "batch"
	ChannelAdmin = "admin"

	OutcomeSuccess = "success"
	OutcomeDenied  = "denied"
	OutcomeFailed  = "failed"

	CategoryAuth       = "auth"
	CategoryAccess     = "access"
	CategoryChange     = "change"
	CategoryPermission = "permission"
	CategoryAdmin      = "admin"
	CategoryExport     = "export"
	CategorySecurity   = "security"
	CategorySystem     = "system"
)

// Context is what audit.set_context(jsonb) accepts. ActorID, ActorType,
// Channel and RequestID (uuid) are required by the DB function.
type Context struct {
	ActorID   string `json:"actor_id"`
	ActorType string `json:"actor_type"`
	Channel   string `json:"channel"`
	RequestID string `json:"request_id"`

	// RLS inputs (app.user_id / app.tenant_id / app.dept_ids)
	UserID   string   `json:"user_id,omitempty"`
	TenantID string   `json:"tenant_id,omitempty"`
	DeptIDs  []string `json:"dept_ids,omitempty"`

	AgentID    string `json:"agent_id,omitempty"`
	ChatID     string `json:"chat_id,omitempty"`
	Tool       string `json:"tool,omitempty"`
	TraceID    string `json:"trace_id,omitempty"`
	ClientIP   string `json:"client_ip,omitempty"`
	UserAgent  string `json:"user_agent,omitempty"`
	Reason     string `json:"reason,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
}

// ForUser builds the context for a request made by an authenticated user.
func ForUser(sub, tenant string, depts []string, requestID string) Context {
	return Context{
		ActorID: "user:" + sub, ActorType: ActorUser, Channel: ChannelAPI, RequestID: requestID,
		UserID: sub, TenantID: tenant, DeptIDs: depts,
	}
}

// ForService builds the context for work a service does on its own behalf
// (ingest, batch jobs, tests).
func ForService(name, requestID string) Context {
	return Context{ActorID: "service:" + name, ActorType: ActorService, Channel: ChannelBatch, RequestID: requestID}
}

type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// WithContext runs fn inside a transaction whose audit context is set. If fn
// returns an error the transaction (including any logged events) is rolled
// back — so log denials and return nil, carrying the decision out via closure.
func WithContext(ctx context.Context, db Beginner, ac Context, fn func(tx pgx.Tx) error) error {
	b, err := json.Marshal(ac)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT audit.set_context($1::jsonb)`, string(b)); err != nil {
			return fmt.Errorf("audit.set_context: %w", err)
		}
		return fn(tx)
	})
}

// Event mirrors audit.log_event(jsonb). Fields left empty are filled from the
// transaction's audit context by the DB function; Category, Action, Outcome,
// Service and ServiceVersion are always required.
type Event struct {
	EventID        string         `json:"event_id,omitempty"`
	Category       string         `json:"category"`
	Action         string         `json:"action"`
	Outcome        string         `json:"outcome"`
	ReasonCode     string         `json:"reason_code,omitempty"`
	ResourceType   string         `json:"resource_type,omitempty"`
	ResourceIDs    []string       `json:"resource_ids,omitempty"`
	DecisionBasis  map[string]any `json:"decision_basis,omitempty"`
	Justification  string         `json:"justification,omitempty"`
	Details        map[string]any `json:"details,omitempty"`
	ActorRoles     []string       `json:"actor_roles,omitempty"`
	ActorDepts     []string       `json:"actor_depts,omitempty"`
	ActorName      string         `json:"actor_name,omitempty"`
	TenantID       string         `json:"tenant_id,omitempty"`
	Tool           string         `json:"tool,omitempty"`
	AgentID        string         `json:"agent_id,omitempty"`
	ChatID         string         `json:"chat_id,omitempty"`
	ModelAlias     string         `json:"model_alias,omitempty"`
	AuthMethod     string         `json:"auth_method,omitempty"`
	Service        string         `json:"service"`
	ServiceVersion string         `json:"service_version"`
}

type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Logger stamps events with the writing service's identity.
type Logger struct {
	Service string
	Version string
}

// Log writes one event inside the caller's transaction and returns event_id.
// A failure here must fail the business operation (fail closed, DESIGN §12.5).
func (l Logger) Log(ctx context.Context, q Querier, e Event) (string, error) {
	e.Service, e.ServiceVersion = l.Service, l.Version
	b, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	var id string
	if err := q.QueryRow(ctx, `SELECT audit.log_event($1::jsonb)::text`, string(b)).Scan(&id); err != nil {
		return "", fmt.Errorf("audit.log_event: %w", err)
	}
	return id, nil
}
