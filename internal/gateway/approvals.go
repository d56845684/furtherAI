package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/authz"
)

// High-risk tools (tools.yaml risk: high) never run on the LLM's say-so. The
// first call records a pending approval and returns a one-time nonce; the
// user — through the UI, not the model — approves or rejects it. Approval
// state lives in gw.approvals; consuming the nonce is a single conditional
// UPDATE, so it cannot be replayed (DESIGN §10 step 5, §19.1).
// ponytail: PG is the one-time gate; the Valkey confirm:{nonce} key from the
// design is redundant with the row and omitted.

const (
	approvalTTL = 5 * time.Minute

	CodeNonceInvalid   = "confirmation.nonce_invalid"
	CodeArgsMismatch   = "confirmation.args_mismatch"
	CodeRejectedByUser = "confirmation.rejected_by_user"
)

type ConfirmRequest struct {
	Nonce         string         `json:"nonce"`
	Decision      string         `json:"decision"` // approve | reject
	Args          map[string]any `json:"args,omitempty"`
	Justification string         `json:"justification,omitempty"`
}

var nonceRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func argsHash(args map[string]any) (string, []byte) {
	b, _ := json.Marshal(args) // map keys are sorted → canonical enough for equality
	return sha(b), b
}

// requestConfirmation records the pending call and tells the caller what the
// user must approve. The nonce is returned once and stored only hashed.
func (s *Service) requestConfirmation(ctx context.Context, sub authz.Subject, requestID string, meta CallMeta, name string, action string, args map[string]any) (*InvokeResponse, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(raw)
	hash, argsJSON := argsHash(args)
	expires := time.Now().Add(approvalTTL)

	ac := s.auditCtx(sub, requestID, meta, name)
	var approvalID string
	err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		var chatID any
		if uuidRe.MatchString(meta.ChatID) {
			chatID = meta.ChatID
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO gw.approvals (tenant_id, subject_id, agent_id, chat_id, tool, action, args_sha256, args_redacted, nonce_sha256, expires_at, request_id, trace_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, nullif($12,''))
			RETURNING id::text`,
			sub.TenantID, sub.ID, nvl(meta.AgentID, "api"), chatID, name, action, hash, string(argsJSON), sha([]byte(nonce)), expires, requestID, meta.TraceID,
		).Scan(&approvalID); err != nil {
			return fmt.Errorf("approvals: %w", err)
		}
		_, err := s.Audit.Log(ctx, tx, audit.Event{
			Category: audit.CategoryChange, Action: "tool.confirm_required", Outcome: audit.OutcomeSuccess,
			Tool: name, AgentID: meta.AgentID, ChatID: meta.ChatID, ResourceType: s.resourceType(name),
			ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID,
			Details: map[string]any{"approval_id": approvalID, "arg_keys": keys(args), "expires_at": expires},
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &InvokeResponse{
		Status: "confirmation_required", Tool: name, Nonce: nonce, ApprovalID: approvalID, Args: args,
		Summary: fmt.Sprintf("執行 %s：%s", name, summarizeArgs(args)), ExpiresAt: &expires, EvaluatedAt: time.Now().UTC(),
	}, nil
}

// Confirm consumes the nonce and either rejects or (after re-authorizing)
// executes the stored call with approval_id in the audit/RLS context.
func (s *Service) Confirm(ctx context.Context, c auth.Claims, token, requestID string, meta CallMeta, name string, req ConfirmRequest) (*InvokeResponse, error) {
	if !nonceRe.MatchString(req.Nonce) || (req.Decision != "approve" && req.Decision != "reject") {
		return nil, &Failure{"validation.invalid_params", "nonce and decision (approve|reject) required", http.StatusBadRequest, nil}
	}
	tool, ok := s.Tools.Get(name)
	if !ok {
		return nil, &Failure{CodeToolUnknown, "tool not registered", http.StatusNotFound, nil}
	}
	h := s.handlers[name]
	if h == nil {
		return nil, &Failure{CodeToolNotImplemented, "tool declared but not implemented", http.StatusNotImplemented, nil}
	}

	// 1. consume the nonce atomically: only the pending, unexpired row of THIS user for THIS tool
	ac := audit.ForUser(c.Subject, c.Tenant, c.Depts, requestID)
	ac.Channel, ac.AgentID, ac.ChatID, ac.Tool, ac.TraceID, ac.ClientIP, ac.UserAgent, ac.Reason = nvl(meta.Channel, audit.ChannelWeb), meta.AgentID, meta.ChatID, name, meta.TraceID, meta.ClientIP, meta.UserAgent, req.Justification
	newStatus := "confirmed"
	if req.Decision == "reject" {
		newStatus = "rejected"
	}
	var approvalID, storedHash, tenant, agentID string
	var argsJSON []byte
	var chatID *string
	err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		var ip any
		if meta.ClientIP != "" {
			ip = meta.ClientIP
		}
		err := tx.QueryRow(ctx, `
			UPDATE gw.approvals SET status = $4, confirmed_at = clock_timestamp(), confirmed_ip = $5, justification = nullif($6,'')
			 WHERE nonce_sha256 = $1 AND subject_id = $2 AND tool = $3 AND status = 'pending' AND expires_at > clock_timestamp()
			 RETURNING id::text, args_sha256, args_redacted, tenant_id, agent_id, chat_id::text`,
			sha([]byte(req.Nonce)), c.Subject, name, newStatus, ip, req.Justification,
		).Scan(&approvalID, &storedHash, &argsJSON, &tenant, &agentID, &chatID)
		if errors.Is(err, pgx.ErrNoRows) {
			_, _ = s.Audit.Log(ctx, tx, audit.Event{Category: audit.CategorySecurity, Action: "tool.confirm.invalid", Outcome: audit.OutcomeDenied,
				ReasonCode: CodeNonceInvalid, Tool: name, TenantID: nvl(c.Tenant, "unknown"), Details: map[string]any{"decision": req.Decision}})
			return &Failure{CodeNonceInvalid, "nonce unknown, expired, already used, or not yours", http.StatusConflict, nil}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	var args map[string]any
	_ = json.Unmarshal(argsJSON, &args)
	if args == nil {
		args = map[string]any{}
	}
	ac.ApprovalID, ac.AgentID, ac.TenantID = approvalID, nvl(meta.AgentID, agentID), tenant
	if chatID != nil && ac.ChatID == "" {
		ac.ChatID = *chatID
	}

	// 2. the UI echoes args for display only; the stored hash is authoritative
	if req.Args != nil {
		if h, _ := argsHash(req.Args); h != storedHash {
			s.finish(ctx, ac, approvalID, "failed", audit.Event{Category: audit.CategorySecurity, Action: "tool.confirm.invalid", Outcome: audit.OutcomeDenied, ReasonCode: CodeArgsMismatch, Tool: name})
			return nil, &Failure{CodeArgsMismatch, "arguments differ from the pending call", http.StatusConflict, nil}
		}
	}

	if req.Decision == "reject" {
		s.finish(ctx, ac, approvalID, "", audit.Event{Category: audit.CategoryChange, Action: "tool.confirm.rejected", Outcome: audit.OutcomeDenied, ReasonCode: CodeRejectedByUser, Tool: name, ResourceType: tool.ResourceType})
		return &InvokeResponse{Status: "rejected", Tool: name, ApprovalID: approvalID, EvaluatedAt: time.Now().UTC()}, nil
	}

	// 3. re-authorize: grants may have changed while the card was on screen
	ar, err := s.Authz.Authorize(ctx, token, requestID, authz.AuthorizeRequest{Tool: name, Action: tool.Action, AgentID: ac.AgentID})
	if err != nil {
		s.finish(ctx, ac, approvalID, "failed", audit.Event{Category: audit.CategoryPermission, Action: "tool.confirm.approved", Outcome: audit.OutcomeDenied, ReasonCode: "authz.denied_on_confirm", Tool: name})
		var d *authz.Denied
		if errors.As(err, &d) {
			return nil, d
		}
		return nil, &Failure{CodeAuthzUnavailable, "authorization unavailable", http.StatusServiceUnavailable, nil}
	}
	sub := ar.Subject
	ac.UserID, ac.TenantID, ac.DeptIDs = sub.ID, sub.TenantID, sub.DeptIDs
	s.finish(ctx, ac, approvalID, "", audit.Event{Category: audit.CategoryChange, Action: "tool.confirm.approved", Outcome: audit.OutcomeSuccess, Tool: name, ResourceType: tool.ResourceType,
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, Details: map[string]any{"approval_id": approvalID}})

	// 4. execute with approval_id in the tx context (RLS WITH CHECK requires it)
	db := s.BizDB
	if s.platform[name] {
		db = s.DB
	}
	var res Result
	runErr := audit.WithContext(ctx, db, ac, func(tx pgx.Tx) error {
		var err error
		res, err = h(ctx, tx, Invocation{Tool: tool, Subject: sub, Args: args})
		return err
	})
	ev := audit.Event{
		Category: audit.CategoryChange, Action: actionInvoke, Outcome: audit.OutcomeSuccess,
		Tool: name, AgentID: ac.AgentID, ChatID: ac.ChatID, ResourceType: tool.ResourceType, ResourceIDs: res.ResourceIDs,
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID, DecisionBasis: toAny(ar.DecisionBasis),
		Details: map[string]any{"action": tool.Action, "approval_id": approvalID, "arg_keys": keys(args)},
	}
	status := "executed"
	if runErr != nil {
		ev.Outcome, ev.ReasonCode, status = audit.OutcomeFailed, CodeToolFailed, "failed"
		ev.Details["error"] = runErr.Error()
	}
	if err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE gw.approvals SET status = $2, executed_at = clock_timestamp() WHERE id = $1`, approvalID, status); err != nil {
			return err
		}
		_, err := s.Audit.Log(ctx, tx, ev)
		return err
	}); err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	if runErr != nil {
		return nil, &Failure{CodeToolFailed, "tool execution failed", http.StatusInternalServerError, nil}
	}
	data, truncated := truncate(res.Data, s.maxResult())
	return &InvokeResponse{Status: "ok", Tool: name, Result: data, ResourceIDs: res.ResourceIDs, Truncated: truncated, ApprovalID: approvalID, EvaluatedAt: ar.EvaluatedAt}, nil
}

// finish records an audit event and optionally moves the approval to a terminal status.
func (s *Service) finish(ctx context.Context, ac audit.Context, approvalID, status string, ev audit.Event) {
	ev.TenantID = nvl(ev.TenantID, nvl(ac.TenantID, "unknown"))
	if ev.Details == nil {
		ev.Details = map[string]any{}
	}
	ev.Details["approval_id"] = approvalID
	_ = audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		if status != "" {
			if _, err := tx.Exec(ctx, `UPDATE gw.approvals SET status = $2 WHERE id = $1`, approvalID, status); err != nil {
				return err
			}
		}
		_, err := s.Audit.Log(ctx, tx, ev)
		return err
	})
}

func (s *Service) auditCtx(sub authz.Subject, requestID string, meta CallMeta, tool string) audit.Context {
	ac := audit.ForUser(sub.ID, sub.TenantID, sub.DeptIDs, requestID)
	ac.Channel = nvl(meta.Channel, audit.ChannelAPI)
	ac.AgentID, ac.ChatID, ac.Tool, ac.TraceID, ac.ClientIP, ac.UserAgent = meta.AgentID, meta.ChatID, tool, meta.TraceID, meta.ClientIP, meta.UserAgent
	return ac
}

func (s *Service) resourceType(name string) string {
	if t, ok := s.Tools.Get(name); ok {
		return t.ResourceType
	}
	return ""
}

func summarizeArgs(args map[string]any) string {
	b, _ := json.Marshal(args)
	if len(b) > 200 {
		return string(b[:200]) + "…"
	}
	return string(b)
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)
