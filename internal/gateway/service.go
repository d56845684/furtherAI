// Package gateway is the only service that touches data. For every tool call
// it: verifies the user JWT, validates arguments against tools.yaml, asks
// authz, runs the tool inside a transaction whose RLS/audit context is the
// authz subject snapshot, writes the audit event, and truncates the result
// (DESIGN §10).
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/authz"
	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/tools"
)

const (
	DefaultMaxResultBytes = 50 << 10 // DESIGN §10 step 7

	CodeToolUnknown        = "authz.tool_unknown"
	CodeToolNotImplemented = "tool.not_implemented"
	CodeToolFailed         = "tool.failed"
	CodeAuthzUnavailable   = "authz.unavailable"

	actionInvoke = "tool.invoke"
)

// Invocation is what a tool handler receives. Subject is authz's snapshot —
// the transaction's app.* variables are already set from it, so handlers
// just write plain SQL and let RLS do the filtering.
type Invocation struct {
	Tool    *tools.Tool
	Version string // tools.yaml versions id the call runs ("" when the tool has none)
	Subject authz.Subject
	Args    map[string]any
	Audit   audit.Context // the call's identity and request context, for handlers that reach a source of their own (run_metric)
}

// Result is what a handler returns. ResourceIDs go to audit.events so "who
// saw which rows" is answerable; Data must never include redacted columns.
type Result struct {
	Data        any
	ResourceIDs []string
	Masked      int            // P17: tokens the handler already masked (per-document levels)
	Withheld    int            // P17: items whose content the handler withheld (restricted documents)
	Details     map[string]any // handler-specific facts for the audit event (details.run), e.g. what a search spent on scoring
}

type Handler func(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error)

// CallMeta is per-call context supplied by a trusted caller (bff) via
// service headers; untrusted callers get channel=api and nothing else.
type CallMeta struct {
	Channel   string
	AgentID   string
	ChatID    string
	TraceID   string
	ClientIP  string
	UserAgent string
}

type InvokeResponse struct {
	Status      string    `json:"status"` // ok | confirmation_required | awaiting_approver | rejected
	Tool        string    `json:"tool"`
	Result      any       `json:"result"`
	ResourceIDs []string  `json:"resource_ids,omitempty"`
	Truncated   bool      `json:"truncated"`
	EvaluatedAt time.Time `json:"evaluated_at"`
	// confirmation_required only
	Nonce      string         `json:"nonce,omitempty"`
	ApprovalID string         `json:"approval_id,omitempty"`
	Args       map[string]any `json:"args,omitempty"`
	Summary    string         `json:"summary,omitempty"`
	ExpiresAt  *time.Time     `json:"expires_at,omitempty"`
}

// Failure is a non-authz error with a stable code (maps to problem+json).
type Failure struct {
	Code   string
	Detail string
	Status int
	Fields []tools.Field
}

func (f *Failure) Error() string { return f.Code + ": " + f.Detail }

type Service struct {
	// DB is the platform PG (audit.events); BizDB is where tools run. Locally
	// both point at the same instance; in prod BizDB is the business PG.
	DB, BizDB *pgxpool.Pool
	Tools     *tools.Registry
	Authz     Authorizer
	Audit     audit.Logger
	MaxResult int

	handlers map[string]Handler
	platform map[string]bool // tools that run on DB (platform PG) instead of BizDB
}

// RegisterPlatform binds a handler that runs against the platform PG (kb.*).
func (s *Service) RegisterPlatform(name string, h Handler) {
	s.Register(name, h)
	if s.platform == nil {
		s.platform = map[string]bool{}
	}
	s.platform[name] = true
}

// Register binds a handler to a tool declared in tools.yaml; declaring a tool
// without a handler (or vice versa) is a deployment error, caught by Check.
func (s *Service) Register(name string, h Handler) {
	if s.handlers == nil {
		s.handlers = map[string]Handler{}
	}
	s.handlers[name] = h
}

// Check verifies every registered tool exists in tools.yaml. Tools declared
// but not implemented stay visible (LLM can see them) but return 501.
func (s *Service) Check() error {
	for name := range s.handlers {
		if _, ok := s.Tools.Get(name); !ok {
			return fmt.Errorf("handler %q has no entry in tools.yaml", name)
		}
	}
	return nil
}

func (s *Service) Invoke(ctx context.Context, c auth.Claims, token, requestID string, meta CallMeta, name string, args map[string]any) (*InvokeResponse, error) {
	name, asked := tools.SplitName(name) // "search_docs@v2": authz, audit and limits all see the plain name
	tool, ok := s.Tools.Get(name)
	if !ok {
		return nil, &Failure{CodeToolUnknown, "tool not registered", http.StatusNotFound, nil}
	}
	ver, ok := tool.ResolveVersion(asked)
	if !ok {
		return nil, &Failure{CodeToolUnknown, "tool version not registered", http.StatusNotFound, nil}
	}
	h, ok := s.handlers[name]
	if !ok {
		return nil, &Failure{CodeToolNotImplemented, "tool declared but not implemented", http.StatusNotImplemented, nil}
	}
	// 2. parameters — before authz so attempts to smuggle identity are rejected (and auditable) early
	if err := tool.Validate(args); err != nil {
		var ve *tools.ValidationError
		if errors.As(err, &ve) {
			return nil, &Failure{ve.Code, "invalid tool arguments", http.StatusBadRequest, ve.Fields}
		}
		return nil, err
	}
	// 3. authz decides; it writes its own audit row on deny
	ar, err := s.Authz.Authorize(ctx, token, requestID, authz.AuthorizeRequest{Tool: name, Action: tool.Action, AgentID: meta.AgentID, Risk: tool.Risk})
	if err != nil {
		var d *authz.Denied
		if errors.As(err, &d) {
			return nil, d
		}
		return nil, &Failure{CodeAuthzUnavailable, "authorization unavailable", http.StatusServiceUnavailable, nil}
	}
	sub := ar.Subject
	// 5. high-risk: record and hand back a nonce; the user confirms out of band (approvals.go)
	if tool.NeedsConfirmation() {
		return s.requestConfirmation(ctx, sub, requestID, meta, tool, args)
	}

	ac := audit.ForUser(sub.ID, sub.TenantID, sub.DeptIDs, requestID)
	ac.Channel = meta.Channel
	if ac.Channel == "" {
		ac.Channel = audit.ChannelAPI
	}
	ac.AgentID, ac.ChatID, ac.Tool, ac.TraceID, ac.ClientIP, ac.UserAgent = meta.AgentID, meta.ChatID, name, meta.TraceID, meta.ClientIP, meta.UserAgent

	// 4. run the tool under RLS
	var res Result
	db := s.BizDB
	if s.platform[name] {
		db = s.DB
	}
	runErr := audit.WithContext(ctx, db, ac, func(tx pgx.Tx) error {
		var err error
		res, err = h(ctx, tx, Invocation{Tool: tool, Version: ver.ID, Subject: sub, Args: args, Audit: ac})
		return err
	})

	// 4b. DLP (P17): the model never needs national IDs or card numbers, so every
	// read result gets the base mask; per-document levels are applied by the
	// handler (search_docs) and the count lands in the audit event.
	if runErr == nil {
		var n int
		res.Data, n = dlp.MaskAny(res.Data, dlp.Internal)
		res.Masked += n
	}

	// 6. audit (platform PG). Written in its own transaction because BizDB may
	// be another instance; for read tools a lost result is harmless, and a
	// failed audit write still fails the call (fail closed).
	ev := audit.Event{
		Category: audit.CategoryAccess, Action: actionInvoke, Outcome: audit.OutcomeSuccess,
		Tool: name, AgentID: meta.AgentID, ChatID: meta.ChatID,
		ResourceType: tool.ResourceType, ResourceIDs: res.ResourceIDs,
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID,
		DecisionBasis: toAny(ar.DecisionBasis),
		Details:       map[string]any{"action": tool.Action, "arg_keys": keys(args), "row_count": len(res.ResourceIDs)},
	}
	if ver.ID != "" {
		ev.Details["version"] = ver.ID
	}
	if res.Details != nil {
		ev.Details["run"] = res.Details
	}
	if runErr != nil {
		ev.Outcome, ev.ReasonCode = audit.OutcomeFailed, CodeToolFailed
		if f := (*Failure)(nil); errors.As(runErr, &f) && f.Status < http.StatusInternalServerError {
			ev.ReasonCode = f.Code
		}
		ev.Details["error"] = runErr.Error()
	}
	if res.Masked > 0 || res.Withheld > 0 {
		ev.Details["dlp"] = map[string]any{"masked": res.Masked, "withheld": res.Withheld}
	}
	if err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		_, err := s.Audit.Log(ctx, tx, ev)
		return err
	}); err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	if runErr != nil {
		// a handler's own 4xx (bad metric id, wrong parameter) carries a hint the
		// caller can act on; everything else stays opaque
		var f *Failure
		if errors.As(runErr, &f) && f.Status < http.StatusInternalServerError {
			return nil, f
		}
		return nil, &Failure{CodeToolFailed, "tool execution failed", http.StatusInternalServerError, nil}
	}

	// 7. size cap
	data, truncated := truncate(res.Data, s.maxResult())
	return &InvokeResponse{Status: "ok", Tool: name, Result: data, ResourceIDs: res.ResourceIDs, Truncated: truncated, EvaluatedAt: ar.EvaluatedAt}, nil
}

func (s *Service) maxResult() int {
	if s.MaxResult > 0 {
		return s.MaxResult
	}
	return DefaultMaxResultBytes
}

// truncate drops trailing elements of a slice result until its JSON fits.
// Non-slice results that are too large are replaced by a marker.
// ponytail: halving loop; per-element budgeting if results are heterogeneous.
func truncate(data any, max int) (any, bool) {
	b, _ := json.Marshal(data)
	if len(b) <= max {
		return data, false
	}
	items, ok := data.([]any)
	if !ok {
		return map[string]any{"truncated": true, "bytes": len(b)}, true
	}
	for len(items) > 0 {
		items = items[:len(items)/2]
		if b, _ = json.Marshal(items); len(b) <= max {
			break
		}
	}
	return items, true
}

func toAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
