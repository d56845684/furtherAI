package authz

import (
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/httpx"
)

// Agent is one agent definition (P29): what bff builds its runner from. The
// tool list lives next to it in authz.agent_tools (agenttools.go). Every save
// keeps a full copy in authz.agent_versions; rolling back saves an old copy
// as a new version, so history only ever grows.
type Agent struct {
	ID          string    `json:"id"`
	Description string    `json:"description"`
	Instruction string    `json:"instruction"`
	Model       string    `json:"model"`     // LiteLLM alias; "" = platform default
	MaxTurns    int       `json:"max_turns"` // tool calls per answer; 0 = platform default
	Enabled     bool      `json:"enabled"`
	Version     int       `json:"version"`
	Reason      string    `json:"reason,omitempty"` // versions only
	UpdatedAt   time.Time `json:"updated_at"`
	UpdatedBy   string    `json:"updated_by"`
	// who sees and may use the agent (P36): empty = everyone, otherwise holders of any of these roles
	// (and platform_admin). Not versioned, like the tool list. nil in a save = leave as it is.
	AllowRoles []string `json:"allow_roles"`
}

var agentModelRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{0,100}$`)

const agentCols = `id, description, instruction, model, max_turns, enabled, version, '' AS reason, updated_at, updated_by, allow_roles`

func (s *Service) agentRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	h := func(role string, f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, role, f) }))
	}
	// read by bff with the user's token to build runners; not proxied to browsers
	// only the agents the caller may use: this is where visibility is enforced
	mux.Handle("GET /v1/agents/defs", h("", s.listAgents))
	mux.Handle("GET /v1/admin/agents", h(RoleAdmin, s.listAgentsAdmin))
	mux.Handle("PUT /v1/admin/agents/{agent_id}", h(RoleAdmin, s.putAgent))
	mux.Handle("GET /v1/admin/agents/{agent_id}/versions", h(RoleAdmin, s.listAgentVersions))
	mux.Handle("POST /v1/admin/agents/{agent_id}/rollback", h(RoleAdmin, s.rollbackAgent))
}

func (s *Service) listAgents(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	rows, _ := tx.Query(r.Context(), `SELECT `+agentCols+` FROM authz.agents WHERE $1 OR allow_roles = '{}' OR allow_roles && $2 ORDER BY created_at, id`,
		slices.Contains(sub.Roles, RoleAdmin), orEmpty(sub.Roles))
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Agent])
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"agents": orEmpty(items)})
	return nil
}

// listAgentsAdmin: every agent, by id, paged (?limit=&cursor=). Both keys are sent: "agents" is what
// earlier clients read, "items"/"next_cursor" is the paging convention of the other admin lists.
func (s *Service) listAgentsAdmin(w http.ResponseWriter, r *http.Request, _ Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+agentCols+` FROM authz.agents WHERE id > $1 ORDER BY id LIMIT $2`, cursor, limit)
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Agent])
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"agents": orEmpty(items), "items": orEmpty(items), "next_cursor": next(items, limit, func(a Agent) string { return a.ID })})
	return nil
}

// listAgentVersions: newest first, paged (?limit=&cursor=, cursor = the last version returned).
func (s *Service) listAgentVersions(w http.ResponseWriter, r *http.Request, _ Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	before := math.MaxInt32
	if cursor != "" {
		if before, err = strconv.Atoi(cursor); err != nil {
			return bad(http.StatusBadRequest, "validation.invalid_params", "cursor is not one this endpoint returned")
		}
	}
	rows, _ := tx.Query(r.Context(), `SELECT agent_id, description, instruction, model, max_turns, enabled, version, reason, created_at, created_by, '{}'::text[]
		FROM authz.agent_versions WHERE agent_id = $1 AND version < $2 ORDER BY version DESC LIMIT $3`, r.PathValue("agent_id"), before, limit)
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Agent])
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"versions": orEmpty(items), "items": orEmpty(items), "next_cursor": next(items, limit, func(a Agent) string { return strconv.Itoa(a.Version) })})
	return nil
}

// putAgent creates the agent or saves a new version of it. `version` in the
// body is the version the editor started from: a stale one is refused, so two
// admins cannot silently overwrite each other's prompt.
func (s *Service) putAgent(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		Agent
		Reason string `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	b.ID = r.PathValue("agent_id")
	return s.saveAgent(w, r, sub, tx, b.Agent, b.Reason, "")
}

func (s *Service) rollbackAgent(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		Version int    `json:"version"`
		Reason  string `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	var a Agent
	err := tx.QueryRow(r.Context(), `SELECT v.description, v.instruction, v.model, v.max_turns, v.enabled, a.version FROM authz.agent_versions v JOIN authz.agents a ON a.id = v.agent_id
		WHERE v.agent_id = $1 AND v.version = $2`, r.PathValue("agent_id"), b.Version).Scan(&a.Description, &a.Instruction, &a.Model, &a.MaxTurns, &a.Enabled, &a.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return bad(http.StatusNotFound, "agent.version_not_found", "no such agent version")
	}
	if err != nil {
		return err
	}
	a.ID = r.PathValue("agent_id")
	return s.saveAgent(w, r, sub, tx, a, b.Reason, "agent.rollback")
}

func (s *Service) saveAgent(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx, a Agent, why, action string) error {
	ctx := r.Context()
	a.Description, a.Instruction = strings.TrimSpace(a.Description), strings.TrimSpace(a.Instruction)
	switch {
	case !toolNameRe.MatchString(a.ID) || a.ID == "mcp":
		return bad(http.StatusBadRequest, "validation.invalid_params", "agent id: lower-case letters, digits, _ (and not the reserved name mcp)")
	case a.Instruction == "" || len(a.Instruction) > 20000 || len(a.Description) > 200:
		return bad(http.StatusBadRequest, "validation.invalid_params", "instruction is required (≤ 20000 bytes); description ≤ 200")
	// ponytail: shape only — whether LiteLLM knows the alias shows at the first chat turn
	case !agentModelRe.MatchString(a.Model) || a.MaxTurns < 0 || a.MaxTurns > 50:
		return bad(http.StatusBadRequest, "validation.invalid_params", "model: a LiteLLM alias or empty; max_turns 0..50")
	case len(a.AllowRoles) > 50 || slices.ContainsFunc(a.AllowRoles, func(x string) bool { return x == "" || len(x) > 100 }):
		return bad(http.StatusBadRequest, "validation.invalid_params", "allow_roles: at most 50 role ids")
	}
	if err := reason(ctx, tx, why); err != nil {
		return err
	}
	var cur int
	err := tx.QueryRow(ctx, `SELECT version FROM authz.agents WHERE id = $1 FOR UPDATE`, a.ID).Scan(&cur)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if a.Version != 0 {
			return bad(http.StatusNotFound, "agent.unknown", "no such agent")
		}
		if action == "" {
			action = "agent.create"
		}
		_, err = tx.Exec(ctx, `INSERT INTO authz.agents (id, description, instruction, model, max_turns, enabled, version, allow_roles) VALUES ($1, $2, $3, $4, $5, $6, 1, COALESCE($7::text[], '{}'))`,
			a.ID, a.Description, a.Instruction, a.Model, a.MaxTurns, a.Enabled, a.AllowRoles)
	case err != nil:
		return err
	case a.Version != cur:
		return bad(http.StatusConflict, CodeStale, "the agent was changed meanwhile; reload and try again")
	default:
		if action == "" {
			action = "agent.update"
		}
		_, err = tx.Exec(ctx, `UPDATE authz.agents SET description = $2, instruction = $3, model = $4, max_turns = $5, enabled = $6, version = version + 1, allow_roles = COALESCE($7::text[], allow_roles) WHERE id = $1`,
			a.ID, a.Description, a.Instruction, a.Model, a.MaxTurns, a.Enabled, a.AllowRoles)
	}
	if err == nil {
		err = tx.QueryRow(ctx, `SELECT allow_roles FROM authz.agents WHERE id = $1`, a.ID).Scan(&a.AllowRoles)
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO authz.agent_versions (agent_id, version, description, instruction, model, max_turns, enabled, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, a.ID, cur+1, a.Description, a.Instruction, a.Model, a.MaxTurns, a.Enabled, strings.TrimSpace(why)); err != nil {
		return err
	}
	// the prompt itself is in record_changes; the event says who moved which agent to which version
	if err := s.event(ctx, tx, sub, action, "agent", []string{a.ID}, map[string]any{"agent_id": a.ID, "version": cur + 1, "model": a.Model, "enabled": a.Enabled, "allow_roles": a.AllowRoles}, why); err != nil {
		return err
	}
	a.Version = cur + 1
	httpx.WriteJSON(w, 200, a)
	return nil
}
