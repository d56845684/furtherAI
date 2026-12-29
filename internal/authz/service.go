// Package authz decides what a user may do: which tools they can see, whether
// a tool:action is permitted, and which documents they may read. Roles and
// departments are read from authz.* (the source of truth), never from token
// claims. Every denial is written to audit.events (DESIGN §6, §12.5).
package authz

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/sources"
	"github.com/ikala/agent-platform/internal/tools"
)

// Reason codes (docs/02-api.md §8).
const (
	CodeSubjectUnknown  = "authz.subject_unknown"
	CodeSubjectDisabled = "auth.subject_disabled"
	CodeTenantMismatch  = "authz.tenant_mismatch"
	CodeNoPermission    = "authz.no_permission"
	CodeAgentNotAllowed = "authz.agent_not_allowed"
	CodeScopeDenied     = "authz.scope_denied"
	CodeResourceDenied  = "authz.resource_denied"

	actionDenied = "authz.denied" // audit.events.action for every deny
)

// Subject is the authoritative snapshot gateway uses for RLS session
// variables and audit actor_roles/actor_depts (openapi SubjectSnapshot).
type Subject struct {
	ID       string   `json:"id"`
	TenantID string   `json:"tenant_id"`
	DeptIDs  []string `json:"dept_ids"`
	Roles    []string `json:"roles"`
	Disabled bool     `json:"disabled"`
}

type AuthorizeRequest struct {
	Tool    string `json:"tool"`
	Action  string `json:"action"`
	AgentID string `json:"agent_id,omitempty"`
	// Risk is the tool's risk as the gateway's catalog has it; "critical" asks for a grant (grants.go).
	Risk string `json:"risk,omitempty"`
}

type AuthorizeResponse struct {
	Allow         bool              `json:"allow"`
	Subject       Subject           `json:"subject"`
	DecisionBasis map[string]string `json:"decision_basis"`
	EvaluatedAt   time.Time         `json:"evaluated_at"`
}

type CheckRequest struct {
	Action       string   `json:"action"`
	ResourceType string   `json:"resource_type"`
	ResourceIDs  []string `json:"resource_ids"`
}

type CheckResponse struct {
	Allowed     []string `json:"allowed"`
	DeniedCount int      `json:"denied_count"`
}

// Denied is returned (not panicked) for every policy denial; HTTP maps it to
// a problem+json with the same reason code that was written to audit.
type Denied struct {
	Code   string
	Detail string
	Status int
}

func (d *Denied) Error() string { return d.Code + ": " + d.Detail }

type Service struct {
	// DeptsManagedByIdP: SCIM owns dept_ids; the admin API refuses to edit them (DESIGN §19.2 #4).
	DeptsManagedByIdP bool
	DB                *pgxpool.Pool
	AuditDB           *pgxpool.Pool // auditor role, read-only; nil disables /v1/audit/*
	Audit             audit.Logger
	// Sources resolves the data source a metric names (P63/P65), connecting with
	// gateway's role. authz only plans SQL there when a metric is certified: the
	// plan is the check (P20) and names the tables it reads (P64).
	Sources *sources.Manager
	health  sync.Map // tenant → metricHealth: the last metric health check (P68/P69)
	// EvalBudgetUSD caps a tenant's recorded evaluation cost per calendar month; 0 = no cap.
	EvalBudgetUSD float64
	// Tools is the tool catalog (tools.yaml), used to check the tools a skill declares (P51);
	// nil = names are checked for shape only.
	Tools *tools.Registry
	// Langfuse backs the observability page (traces.go); zero value = page returns 503.
	Langfuse Langfuse
}

// subjectOrDeny loads the subject and applies the checks every endpoint
// shares: exists, not disabled, tenant matches the token.
func (s *Service) subjectOrDeny(ctx context.Context, tx pgx.Tx, c auth.Claims) (Subject, *Denied, error) {
	sub, err := loadSubject(ctx, tx, c.Subject)
	switch {
	case errors.Is(err, errSubjectUnknown):
		// audit.events.tenant_id is NOT NULL; fall back to the token's claim for the deny row
		if sub.TenantID = c.Tenant; sub.TenantID == "" {
			sub.TenantID = "unknown"
		}
		return sub, &Denied{CodeSubjectUnknown, "subject not provisioned", http.StatusForbidden}, nil
	case err != nil:
		return sub, nil, fmt.Errorf("load subject: %w", err)
	case sub.Disabled:
		return sub, &Denied{CodeSubjectDisabled, "subject disabled", http.StatusForbidden}, nil
	case c.Tenant != "" && c.Tenant != sub.TenantID:
		return sub, &Denied{CodeTenantMismatch, "token tenant does not match subject", http.StatusForbidden}, nil
	}
	return sub, nil, nil
}

func (s *Service) logDeny(ctx context.Context, tx pgx.Tx, sub Subject, d *Denied, req AuthorizeRequest, resourceType string, resourceIDs []string) error {
	_, err := s.Audit.Log(ctx, tx, audit.Event{
		Category: audit.CategoryPermission, Action: actionDenied, Outcome: audit.OutcomeDenied,
		ReasonCode: d.Code, Tool: req.Tool, AgentID: req.AgentID,
		ResourceType: resourceType, ResourceIDs: resourceIDs,
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID,
		Details: map[string]any{"action": req.Action},
	})
	return err
}

// AllowedTools lists the tools the subject's roles grant (any action).
func (s *Service) AllowedTools(ctx context.Context, c auth.Claims, ac audit.Context) ([]string, error) {
	var tools []string
	var denied *Denied
	err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		sub, d, err := s.subjectOrDeny(ctx, tx, c)
		if err != nil {
			return err
		}
		if d != nil {
			denied = d
			return s.logDeny(ctx, tx, sub, d, AuthorizeRequest{}, "", nil)
		}
		tools, err = allowedTools(ctx, tx, sub.ID)
		if err == nil { // a critical tool is offered only to someone holding a grant for it
			var gerr error
			tools = slices.DeleteFunc(tools, func(t string) bool {
				if gerr != nil || !s.critical(t, "") {
					return false
				}
				var id string
				id, gerr = activeGrant(ctx, tx, sub.ID, t)
				return id == ""
			})
			err = gerr
		}
		if len(c.Scopes) > 0 {
			tools = slices.DeleteFunc(tools, func(t string) bool { return !slices.Contains(c.Scopes, t) })
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if denied != nil {
		return nil, denied
	}
	return tools, nil
}

// Authorize answers "may this subject run tool:action (as agent)?". Allow is
// returned with the subject snapshot; deny is returned as *Denied after the
// audit event is committed.
func (s *Service) Authorize(ctx context.Context, c auth.Claims, ac audit.Context, req AuthorizeRequest) (*AuthorizeResponse, error) {
	var resp *AuthorizeResponse
	var denied *Denied
	err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		sub, d, err := s.subjectOrDeny(ctx, tx, c)
		if err != nil {
			return err
		}
		if d == nil {
			role, err := grantingRole(ctx, tx, sub.ID, req.Tool, req.Action)
			if err != nil {
				return err
			}
			switch {
			case role == "":
				d = &Denied{CodeNoPermission, fmt.Sprintf("roles %v do not grant %s:%s", sub.Roles, req.Tool, req.Action), http.StatusForbidden}
			case len(c.Scopes) > 0 && !slices.Contains(c.Scopes, req.Tool):
				// API-key scope: narrower than the owner's roles, never wider
				d = &Denied{CodeScopeDenied, fmt.Sprintf("token scope %v does not include %s", c.Scopes, req.Tool), http.StatusForbidden}
			case req.AgentID != "":
				ok, err := agentAllows(ctx, tx, req.AgentID, req.Tool)
				if err != nil {
					return err
				}
				if !ok {
					d = &Denied{CodeAgentNotAllowed, fmt.Sprintf("tool %s is not in agent %s allow-list", req.Tool, req.AgentID), http.StatusForbidden}
				}
			}
			basis := map[string]string{"role": role, "perm": req.Tool + ":" + req.Action}
			if d == nil && s.critical(req.Tool, req.Risk) { // P52: a critical tool also needs the caller's own grant
				grant, err := activeGrant(ctx, tx, sub.ID, req.Tool)
				if err != nil {
					return err
				}
				if grant == "" {
					d = &Denied{CodeGrantRequired, fmt.Sprintf("tool %s needs an individual grant, and %s has none in force", req.Tool, sub.ID), http.StatusForbidden}
				}
				basis["grant"] = grant
			}
			if d == nil {
				resp = &AuthorizeResponse{Allow: true, Subject: sub, EvaluatedAt: time.Now().UTC(), DecisionBasis: basis}
				return nil
			}
		}
		denied = d
		return s.logDeny(ctx, tx, sub, d, req, "", nil)
	})
	if err != nil {
		return nil, err
	}
	if denied != nil {
		return nil, denied
	}
	return resp, nil
}

// Check filters resource ids down to those the subject may access. Only
// resource_type=document is supported (S3 originals); PG data is enforced by
// RLS instead.
func (s *Service) Check(ctx context.Context, c auth.Claims, ac audit.Context, req CheckRequest) (*CheckResponse, error) {
	var resp *CheckResponse
	var denied *Denied
	err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		sub, d, err := s.subjectOrDeny(ctx, tx, c)
		if err != nil {
			return err
		}
		if d != nil {
			denied = d
			return s.logDeny(ctx, tx, sub, d, AuthorizeRequest{Action: req.Action}, req.ResourceType, nil)
		}
		allowed, err := allowedDocuments(ctx, tx, sub, req.ResourceIDs)
		if err != nil {
			return err
		}
		resp = &CheckResponse{Allowed: allowed, DeniedCount: len(req.ResourceIDs) - len(allowed)}
		if resp.DeniedCount > 0 {
			deniedIDs := difference(req.ResourceIDs, allowed)
			return s.logDeny(ctx, tx, sub, &Denied{Code: CodeResourceDenied}, AuthorizeRequest{Action: req.Action}, req.ResourceType, deniedIDs)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if denied != nil {
		return nil, denied
	}
	return resp, nil
}

func difference(all, keep []string) []string {
	set := make(map[string]struct{}, len(keep))
	for _, k := range keep {
		set[k] = struct{}{}
	}
	var out []string
	for _, a := range all {
		if _, ok := set[a]; !ok {
			out = append(out, a)
		}
	}
	return out
}
