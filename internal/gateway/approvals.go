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
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/authz"
	"github.com/ikala/agent-platform/internal/tools"
)

// High-risk tools (tools.yaml risk: high) never run on the LLM's say-so. The
// first call records a pending approval and returns a one-time nonce; the
// user — through the UI, not the model — approves or rejects it. Approval
// state lives in gw.approvals; consuming the nonce is a single conditional
// UPDATE, so it cannot be replayed (DESIGN §10 step 5, §19.1).
// ponytail: PG is the one-time gate; the Valkey confirm:{nonce} key from the
// design is redundant with the row and omitted.
//
// P16 adds tools.yaml `limits`: a per-call cap and a rolling 24 h cap are
// checked before the card is shown; above `second_approver_above` the
// requester's confirmation parks the row in awaiting_approver and another
// user holding one of `approver_roles` decides through /v1/approvals.

const (
	approvalTTL = 5 * time.Minute
	approverTTL = 24 * time.Hour // how long an awaiting_approver row stays decidable

	CodeNonceInvalid       = "confirmation.nonce_invalid"
	CodeArgsMismatch       = "confirmation.args_mismatch"
	CodeRejectedByUser     = "confirmation.rejected_by_user"
	CodeLimitPerCall       = "limits.per_call_exceeded"
	CodeLimitPerDay        = "limits.per_day_exceeded"
	CodeApprovalNotFound   = "approval.not_found"
	CodeNotApprover        = "approval.not_approver"
	CodeSelfApproval       = "approval.self_approval"
	CodeNotAwaiting        = "approval.not_awaiting"
	CodeRejectedByApprover = "approval.rejected_by_approver"
	CodeDeniedOnApprove    = "authz.denied_on_approve"
)

type ConfirmRequest struct {
	Nonce         string         `json:"nonce"`
	Decision      string         `json:"decision"` // approve | reject
	Args          map[string]any `json:"args,omitempty"`
	Justification string         `json:"justification,omitempty"`
}

// DecideRequest is the second approver's verdict; the justification is
// mandatory because it is the reason of record for someone else's write.
type DecideRequest struct {
	Decision      string `json:"decision"` // approve | reject
	Justification string `json:"justification"`
}

// Approval is one gw.approvals row as shown to the requester or an approver.
type Approval struct {
	ID            string         `json:"id"`
	Tool          string         `json:"tool"`
	Status        string         `json:"status"`
	Amount        *float64       `json:"amount,omitempty"`
	Args          map[string]any `json:"args"`
	SubjectID     string         `json:"subject_id"`
	SubjectName   string         `json:"subject_name"`
	ChatID        *string        `json:"chat_id,omitempty"`
	RequestedAt   time.Time      `json:"requested_at"`
	ExpiresAt     time.Time      `json:"expires_at"`
	ConfirmedAt   *time.Time     `json:"confirmed_at,omitempty"`
	Justification *string        `json:"justification,omitempty"`
	ApproverID    *string        `json:"approver_id,omitempty"`
	ApprovedAt    *time.Time     `json:"approved_at,omitempty"`
	ApproverNote  *string        `json:"approver_justification,omitempty"`
	CanDecide     bool           `json:"can_decide"`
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

// deny writes a denial event in its own transaction: audit.WithContext rolls
// back on error, so a denial logged inside the failing transaction is lost.
func (s *Service) deny(ctx context.Context, ac audit.Context, ev audit.Event) {
	ev.TenantID = nvl(ev.TenantID, nvl(ac.TenantID, "unknown"))
	_ = audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		_, err := s.Audit.Log(ctx, tx, ev)
		return err
	})
}

// requestConfirmation enforces the amount caps, records the pending call and
// tells the caller what the user must approve. The nonce is returned once and
// stored only hashed.
func (s *Service) requestConfirmation(ctx context.Context, sub authz.Subject, requestID string, meta CallMeta, tool *tools.Tool, args map[string]any) (*InvokeResponse, error) {
	name, amount := tool.Name, tool.Amount(args)
	ac := s.auditCtx(sub, requestID, meta, name)
	if l := tool.Limits; l != nil {
		code, detail := "", ""
		if l.MaxPerCall > 0 && amount > l.MaxPerCall {
			code, detail = CodeLimitPerCall, fmt.Sprintf("%s %.2f exceeds the per-call limit %.2f", l.AmountField, amount, l.MaxPerCall)
		} else if l.MaxPerDay > 0 {
			var used float64
			// pending/confirmed/awaiting rows count too: a cap that only sees executed rows is bypassed by firing many cards at once
			if err := s.DB.QueryRow(ctx, `SELECT coalesce(sum(amount),0)::float8 FROM gw.approvals WHERE subject_id = $1 AND tool = $2
				AND status IN ('pending','confirmed','awaiting_approver','executed') AND requested_at > clock_timestamp() - interval '24 hours'`, sub.ID, name).Scan(&used); err != nil {
				return nil, fmt.Errorf("approvals: %w", err)
			}
			if used+amount > l.MaxPerDay {
				code, detail = CodeLimitPerDay, fmt.Sprintf("%s %.2f plus %.2f already requested in the last 24 h exceeds the daily limit %.2f", l.AmountField, amount, used, l.MaxPerDay)
			}
		}
		if code != "" {
			s.deny(ctx, ac, audit.Event{Category: audit.CategoryPermission, Action: "tool.limit", Outcome: audit.OutcomeDenied, ReasonCode: code,
				Tool: name, AgentID: meta.AgentID, ChatID: meta.ChatID, ResourceType: tool.ResourceType, ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID,
				Details: map[string]any{"amount": amount, "max_per_call": l.MaxPerCall, "max_per_day": l.MaxPerDay}})
			return nil, &Failure{code, detail, http.StatusForbidden, nil}
		}
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	nonce := hex.EncodeToString(raw)
	hash, argsJSON := argsHash(args)
	expires := time.Now().Add(approvalTTL)
	var amt any
	if tool.Limits != nil {
		amt = amount
	}

	var approvalID string
	err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		var chatID any
		if uuidRe.MatchString(meta.ChatID) {
			chatID = meta.ChatID
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO gw.approvals (tenant_id, subject_id, agent_id, chat_id, tool, action, args_sha256, args_redacted, nonce_sha256, expires_at, request_id, trace_id, amount)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, nullif($12,''), $13)
			RETURNING id::text`,
			sub.TenantID, sub.ID, nvl(meta.AgentID, "api"), chatID, name, tool.Action, hash, string(argsJSON), sha([]byte(nonce)), expires, requestID, meta.TraceID, amt,
		).Scan(&approvalID); err != nil {
			return fmt.Errorf("approvals: %w", err)
		}
		_, err := s.Audit.Log(ctx, tx, audit.Event{
			Category: audit.CategoryChange, Action: "tool.confirm_required", Outcome: audit.OutcomeSuccess,
			Tool: name, AgentID: meta.AgentID, ChatID: meta.ChatID, ResourceType: tool.ResourceType,
			ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID,
			Details: map[string]any{"approval_id": approvalID, "arg_keys": keys(args), "expires_at": expires, "second_approver": tool.NeedsSecondApprover(amount)},
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	summary := fmt.Sprintf("執行 %s：%s", name, summarizeArgs(args))
	if tool.NeedsSecondApprover(amount) {
		summary += "（確認後還需要第二人核准）"
	}
	return &InvokeResponse{
		Status: "confirmation_required", Tool: name, Nonce: nonce, ApprovalID: approvalID, Args: args,
		Summary: summary, ExpiresAt: &expires, EvaluatedAt: time.Now().UTC(),
	}, nil
}

// Confirm consumes the nonce and either rejects or (after re-authorizing)
// executes the stored call with approval_id in the audit/RLS context — or,
// above the second-approver threshold, parks it for another user.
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
	var amount *float64
	err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		var ip any
		if meta.ClientIP != "" {
			ip = meta.ClientIP
		}
		return tx.QueryRow(ctx, `
			UPDATE gw.approvals SET status = $4, confirmed_at = clock_timestamp(), confirmed_ip = $5, justification = nullif($6,'')
			 WHERE nonce_sha256 = $1 AND subject_id = $2 AND tool = $3 AND status = 'pending' AND expires_at > clock_timestamp()
			 RETURNING id::text, args_sha256, args_redacted, tenant_id, agent_id, chat_id::text, amount::float8`,
			sha([]byte(req.Nonce)), c.Subject, name, newStatus, ip, req.Justification,
		).Scan(&approvalID, &storedHash, &argsJSON, &tenant, &agentID, &chatID, &amount)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		s.deny(ctx, ac, audit.Event{Category: audit.CategorySecurity, Action: "tool.confirm.invalid", Outcome: audit.OutcomeDenied,
			ReasonCode: CodeNonceInvalid, Tool: name, TenantID: nvl(c.Tenant, "unknown"), Details: map[string]any{"decision": req.Decision}})
		return nil, &Failure{CodeNonceInvalid, "nonce unknown, expired, already used, or not yours", http.StatusConflict, nil}
	}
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

	// 3. re-authorize: grants may have changed while the card was on screen.
	// "api" is the stored placeholder for a call without an agent (direct API / MCP), not an agent id.
	authzAgent := ac.AgentID
	if authzAgent == "api" {
		authzAgent = ""
	}
	ar, err := s.Authz.Authorize(ctx, token, requestID, authz.AuthorizeRequest{Tool: name, Action: tool.Action, AgentID: authzAgent, Risk: tool.Risk})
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
	approved := audit.Event{Category: audit.CategoryChange, Action: "tool.confirm.approved", Outcome: audit.OutcomeSuccess, Tool: name, ResourceType: tool.ResourceType,
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, Details: map[string]any{"approval_id": approvalID}}

	// 3b. above the threshold the requester's confirmation is not enough: park for a second approver
	if amount != nil && tool.NeedsSecondApprover(*amount) {
		approved.Details["awaiting_approver"] = true
		expires := time.Now().Add(approverTTL)
		err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE gw.approvals SET status = 'awaiting_approver', expires_at = $2 WHERE id = $1`, approvalID, expires); err != nil {
				return err
			}
			_, err := s.Audit.Log(ctx, tx, approved)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("approvals: %w", err)
		}
		return &InvokeResponse{Status: "awaiting_approver", Tool: name, ApprovalID: approvalID, ExpiresAt: &expires, EvaluatedAt: ar.EvaluatedAt}, nil
	}
	s.finish(ctx, ac, approvalID, "", approved)

	// 4. execute with approval_id in the tx context (RLS WITH CHECK requires it)
	return s.execute(ctx, ac, tool, h, sub, args, approvalID, toAny(ar.DecisionBasis), ar.EvaluatedAt)
}

// execute runs an approved call as sub, moves the row to executed/failed and
// writes the tool.invoke event. Shared by Confirm and Decide.
func (s *Service) execute(ctx context.Context, ac audit.Context, tool *tools.Tool, h Handler, sub authz.Subject, args map[string]any, approvalID string, basis map[string]any, evaluatedAt time.Time) (*InvokeResponse, error) {
	db := s.BizDB
	if s.platform[tool.Name] {
		db = s.DB
	}
	var res Result
	runErr := audit.WithContext(ctx, db, ac, func(tx pgx.Tx) error {
		var err error
		res, err = h(ctx, tx, Invocation{Tool: tool, Subject: sub, Args: args, Audit: ac})
		return err
	})
	ev := audit.Event{
		Category: audit.CategoryChange, Action: actionInvoke, Outcome: audit.OutcomeSuccess,
		Tool: tool.Name, AgentID: ac.AgentID, ChatID: ac.ChatID, ResourceType: tool.ResourceType, ResourceIDs: res.ResourceIDs,
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID, DecisionBasis: basis,
		Details: map[string]any{"action": tool.Action, "approval_id": approvalID, "arg_keys": keys(args)},
	}
	if ac.ActorID != "user:"+sub.ID {
		ev.Details["on_behalf_of"] = sub.ID
	}
	if res.Details != nil {
		ev.Details["run"] = res.Details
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
	return &InvokeResponse{Status: "ok", Tool: tool.Name, Result: data, ResourceIDs: res.ResourceIDs, Truncated: truncated, ApprovalID: approvalID, EvaluatedAt: evaluatedAt}, nil
}

// subjectRow is what gateway reads straight from authz.* for the approver and,
// at decision time, for the requester whose token is long gone. ponytail: the
// policy of record stays in authz; this is the third line of defence re-read
// from the same tables (grant: migration 0016).
type subjectRow struct {
	TenantID string
	DeptIDs  []string
	Roles    []string
	Disabled bool
	Granted  bool // has tool/action via some role
}

func (s *Service) subject(ctx context.Context, id, tool, action string) (*subjectRow, error) {
	var r subjectRow
	err := s.DB.QueryRow(ctx, `
		SELECT s.tenant_id, s.dept_ids, s.disabled,
		       coalesce(array_agg(sr.role_id) FILTER (WHERE sr.role_id IS NOT NULL), '{}'),
		       EXISTS (SELECT 1 FROM authz.subject_roles x JOIN authz.role_permissions rp ON rp.role_id = x.role_id
		               WHERE x.subject_id = s.id AND rp.tool = $2 AND rp.action = $3)
		  FROM authz.subjects s LEFT JOIN authz.subject_roles sr ON sr.subject_id = s.id
		 WHERE s.id = $1 GROUP BY s.id`, id, tool, action).Scan(&r.TenantID, &r.DeptIDs, &r.Disabled, &r.Roles, &r.Granted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &Failure{authz.CodeNoPermission, "unknown subject", http.StatusForbidden, nil}
	}
	if err != nil {
		return nil, fmt.Errorf("authz tables: %w", err)
	}
	return &r, nil
}

// approverFor lists the tools whose limits.approver_roles intersect roles.
func (s *Service) approverFor(roles []string) []string {
	var out []string
	for _, t := range s.Tools.List() {
		if t.Limits != nil && slices.ContainsFunc(t.Limits.ApproverRoles, func(r string) bool { return slices.Contains(roles, r) }) {
			out = append(out, t.Name)
		}
	}
	if out == nil {
		out = []string{}
	}
	return out
}

// ListApprovals returns the caller's own recent requests plus every row in the
// tenant that is waiting for an approver role the caller holds, newest first, one page.
func (s *Service) ListApprovals(ctx context.Context, c auth.Claims, limit, offset int) ([]Approval, error) {
	me, err := s.subject(ctx, c.Subject, "", "")
	if err != nil {
		return nil, err
	}
	decidable := s.approverFor(me.Roles)
	rows, err := s.DB.Query(ctx, `
		SELECT a.id::text, a.tool, a.status, a.amount::float8, a.args_redacted, a.subject_id, coalesce(s.display_name, a.subject_id), a.chat_id::text,
		       a.requested_at, a.expires_at, a.confirmed_at, a.justification, a.approver_id, a.approved_at, a.approver_justification
		  FROM gw.approvals a JOIN authz.subjects s ON s.id = a.subject_id
		 WHERE a.tenant_id = $1 AND (a.subject_id = $2 OR (a.status = 'awaiting_approver' AND a.expires_at > clock_timestamp() AND a.tool = ANY($3)))
		 ORDER BY a.requested_at DESC, a.id LIMIT $4 OFFSET $5`, me.TenantID, c.Subject, decidable, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Approval{}
	for rows.Next() {
		var a Approval
		var args []byte
		if err := rows.Scan(&a.ID, &a.Tool, &a.Status, &a.Amount, &args, &a.SubjectID, &a.SubjectName, &a.ChatID, &a.RequestedAt, &a.ExpiresAt, &a.ConfirmedAt, &a.Justification, &a.ApproverID, &a.ApprovedAt, &a.ApproverNote); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(args, &a.Args)
		a.CanDecide = a.Status == "awaiting_approver" && a.SubjectID != c.Subject && slices.Contains(decidable, a.Tool) && a.ExpiresAt.After(time.Now())
		out = append(out, a)
	}
	return out, rows.Err()
}

// Decide is the second approver's verdict on an awaiting_approver row. The
// approver must hold one of the tool's approver_roles, be in the same tenant
// and not be the requester (four eyes, also a CHECK constraint). Approval
// re-checks the requester's grant in SQL and executes on their behalf: RLS
// context (app.user_id / dept_ids) is the requester's, the audit actor is the
// approver.
func (s *Service) Decide(ctx context.Context, c auth.Claims, requestID string, meta CallMeta, approvalID string, req DecideRequest) (*InvokeResponse, error) {
	if !uuidRe.MatchString(approvalID) || (req.Decision != "approve" && req.Decision != "reject") || req.Justification == "" {
		return nil, &Failure{"validation.invalid_params", "decision (approve|reject) and justification required", http.StatusBadRequest, nil}
	}
	me, err := s.subject(ctx, c.Subject, "", "")
	if err != nil {
		return nil, err
	}
	var tenant, requester, name, status string
	var amount *float64
	var expires time.Time
	err = s.DB.QueryRow(ctx, `SELECT tenant_id, subject_id, tool, status, amount::float8, expires_at FROM gw.approvals WHERE id = $1`, approvalID).
		Scan(&tenant, &requester, &name, &status, &amount, &expires)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (tenant != me.TenantID || me.Disabled)) {
		return nil, &Failure{CodeApprovalNotFound, "no such approval", http.StatusNotFound, nil}
	}
	if err != nil {
		return nil, err
	}
	tool, _ := s.Tools.Get(name)
	h := s.handlers[name]
	ac := audit.ForUser(c.Subject, me.TenantID, me.DeptIDs, requestID)
	ac.Channel, ac.Tool, ac.TraceID, ac.ClientIP, ac.UserAgent, ac.Reason, ac.ApprovalID = nvl(meta.Channel, audit.ChannelWeb), name, meta.TraceID, meta.ClientIP, meta.UserAgent, req.Justification, approvalID
	details := map[string]any{"approval_id": approvalID, "requested_by": requester, "amount": amount, "decision": req.Decision}
	denyf := func(code, detail string, st int) (*InvokeResponse, error) {
		s.deny(ctx, ac, audit.Event{Category: audit.CategoryPermission, Action: "tool.approval.decide", Outcome: audit.OutcomeDenied, ReasonCode: code, Tool: name, ActorRoles: me.Roles, Details: details})
		return nil, &Failure{code, detail, st, nil}
	}
	switch {
	case tool == nil || h == nil || !slices.Contains(s.approverFor(me.Roles), name):
		return denyf(CodeNotApprover, "you are not an approver for this tool", http.StatusForbidden)
	case requester == c.Subject:
		return denyf(CodeSelfApproval, "the requester cannot approve their own call", http.StatusForbidden)
	case status != "awaiting_approver" || !expires.After(time.Now()):
		return denyf(CodeNotAwaiting, "approval is not awaiting a decision (status "+status+")", http.StatusConflict)
	}

	// 1. record the verdict atomically (status guard again: two approvers may race)
	newStatus := "confirmed"
	if req.Decision == "reject" {
		newStatus = "rejected"
	}
	var argsJSON []byte
	var agentID string
	var chatID *string
	err = audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			UPDATE gw.approvals SET status = $3, approver_id = $2, approved_at = clock_timestamp(), approver_justification = $4
			 WHERE id = $1 AND status = 'awaiting_approver' AND expires_at > clock_timestamp() AND subject_id <> $2
			 RETURNING args_redacted, agent_id, chat_id::text`, approvalID, c.Subject, newStatus, req.Justification).Scan(&argsJSON, &agentID, &chatID); err != nil {
			return err
		}
		ev := audit.Event{Category: audit.CategoryChange, Action: "tool.approval.approved", Outcome: audit.OutcomeSuccess, Tool: name, ResourceType: tool.ResourceType, ActorRoles: me.Roles, Justification: req.Justification, Details: details}
		if req.Decision == "reject" {
			ev.Action, ev.Outcome, ev.ReasonCode = "tool.approval.rejected", audit.OutcomeDenied, CodeRejectedByApprover
		}
		_, err := s.Audit.Log(ctx, tx, ev)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return denyf(CodeNotAwaiting, "approval was decided by someone else or expired", http.StatusConflict)
	}
	if err != nil {
		return nil, fmt.Errorf("approvals: %w", err)
	}
	if req.Decision == "reject" {
		return &InvokeResponse{Status: "rejected", Tool: name, ApprovalID: approvalID, EvaluatedAt: time.Now().UTC()}, nil
	}

	// 2. the requester must still be allowed to do this (grant revoked / user disabled since they confirmed)
	rq, err := s.subject(ctx, requester, name, tool.Action)
	if err == nil && (rq.Disabled || !rq.Granted || rq.TenantID != tenant) {
		err = &Failure{CodeDeniedOnApprove, "requester no longer allowed to run this tool", http.StatusForbidden, nil}
	}
	if err != nil {
		s.finish(ctx, ac, approvalID, "failed", audit.Event{Category: audit.CategoryPermission, Action: "tool.approval.approved", Outcome: audit.OutcomeDenied, ReasonCode: CodeDeniedOnApprove, Tool: name, Details: details})
		return nil, err
	}
	var args map[string]any
	_ = json.Unmarshal(argsJSON, &args)
	if args == nil {
		args = map[string]any{}
	}
	sub := authz.Subject{ID: requester, TenantID: rq.TenantID, DeptIDs: rq.DeptIDs, Roles: rq.Roles}

	// 3. execute as the requester (RLS), actor = approver (audit)
	ac.UserID, ac.DeptIDs, ac.AgentID = requester, rq.DeptIDs, agentID
	if chatID != nil {
		ac.ChatID = *chatID
	}
	return s.execute(ctx, ac, tool, h, sub, args, approvalID, map[string]any{"approved_by": c.Subject, "approver_roles": me.Roles}, time.Now().UTC())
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
