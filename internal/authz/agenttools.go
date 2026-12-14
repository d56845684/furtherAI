package authz

import (
	"context"
	"net/http"
	"regexp"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/httpx"
)

// AgentTool is one entry of an agent's tool list: the tool it may call and
// the tools.yaml version it calls ("" = the tool's default). The list is the
// agent's upper bound; the user's own role permissions still apply per call.
type AgentTool struct {
	Tool    string `json:"tool"`
	Version string `json:"version"`
}

var toolVersionRe = regexp.MustCompile(`^(v[0-9]+)?$`)

func agentTools(ctx context.Context, tx pgx.Tx) (map[string][]AgentTool, error) {
	rows, err := tx.Query(ctx, `SELECT agent_id, tool, version FROM authz.agent_tools ORDER BY agent_id, tool`)
	if err != nil {
		return nil, err
	}
	out := map[string][]AgentTool{}
	var id string
	var t AgentTool
	_, err = pgx.ForEachRow(rows, []any{&id, &t.Tool, &t.Version}, func() error { out[id] = append(out[id], t); return nil })
	return out, err
}

// listAgentTools: what every agent may call. Any signed-in user (bff builds
// the chat toolset from it); it names tools, not data.
func (s *Service) listAgentTools(w http.ResponseWriter, r *http.Request, _ Subject, tx pgx.Tx) error {
	agents, err := agentTools(r.Context(), tx)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"agents": agents})
	return nil
}

// adminTools: the tool-management view — agent tool lists plus, per tool,
// the roles of this tenant that grant it.
func (s *Service) adminTools(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	agents, err := agentTools(r.Context(), tx)
	if err != nil {
		return err
	}
	rows, err := tx.Query(r.Context(), `SELECT rp.tool, rp.role_id FROM authz.role_permissions rp JOIN authz.roles ro ON ro.id = rp.role_id
		 WHERE ro.tenant_id = $1 GROUP BY 1, 2 ORDER BY 1, 2`, sub.TenantID)
	if err != nil {
		return err
	}
	roles := map[string][]string{}
	var tool, role string
	if _, err := pgx.ForEachRow(rows, []any{&tool, &role}, func() error { roles[tool] = append(roles[tool], role); return nil }); err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"agents": agents, "roles": roles})
	return nil
}

// putAgentTools replaces one agent's tool list. Written as per-row diffs so
// record_changes and the audit events show each grant, revoke and version change.
// ponytail: no If-Match — there is no parent row to version; last write wins.
func (s *Service) putAgentTools(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var req struct {
		Tools  []AgentTool `json:"tools"`
		Reason string      `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	agent := r.PathValue("agent_id")
	if !toolNameRe.MatchString(agent) || len(req.Tools) > 100 {
		return bad(http.StatusBadRequest, "validation.invalid_params", "bad agent id, or more than 100 tools")
	}
	want := map[string]string{}
	for _, t := range req.Tools {
		// ponytail: shape only — authz has no copy of tools.yaml; an unknown tool or
		// version fails at gateway (authz.tool_unknown) the first time it is called
		if _, dup := want[t.Tool]; dup || !toolNameRe.MatchString(t.Tool) || !toolVersionRe.MatchString(t.Version) {
			return bad(http.StatusBadRequest, "validation.invalid_params", "bad or repeated tool "+t.Tool+"@"+t.Version)
		}
		want[t.Tool] = t.Version
	}
	if err := reason(r.Context(), tx, req.Reason); err != nil {
		return err
	}
	all, err := agentTools(r.Context(), tx)
	if err != nil {
		return err
	}
	changes := map[string][]string{}
	for _, cur := range all[agent] {
		v, keep := want[cur.Tool]
		switch {
		case !keep:
			_, err = tx.Exec(r.Context(), `DELETE FROM authz.agent_tools WHERE agent_id = $1 AND tool = $2`, agent, cur.Tool)
			changes["agent_tool.revoke"] = append(changes["agent_tool.revoke"], cur.Tool)
		case v != cur.Version:
			_, err = tx.Exec(r.Context(), `UPDATE authz.agent_tools SET version = $3 WHERE agent_id = $1 AND tool = $2`, agent, cur.Tool, v)
			changes["agent_tool.version"] = append(changes["agent_tool.version"], cur.Tool+"@"+v)
		}
		if err != nil {
			return err
		}
		delete(want, cur.Tool)
	}
	for _, tool := range slices.Sorted(func(yield func(string) bool) {
		for t := range want {
			if !yield(t) {
				return
			}
		}
	}) {
		if _, err := tx.Exec(r.Context(), `INSERT INTO authz.agent_tools (agent_id, tool, version) VALUES ($1, $2, $3)`, agent, tool, want[tool]); err != nil {
			return err
		}
		changes["agent_tool.grant"] = append(changes["agent_tool.grant"], tool+"@"+want[tool])
	}
	for action, list := range changes {
		if err := s.event(r.Context(), tx, sub, action, "agent", []string{agent}, map[string]any{"agent_id": agent, "tools": list}, req.Reason); err != nil {
			return err
		}
	}
	all, err = agentTools(r.Context(), tx)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"agent_id": agent, "tools": orEmpty(all[agent])})
	return nil
}
