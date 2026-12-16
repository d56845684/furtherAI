package authz

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"

	"github.com/ikala/agent-platform/internal/httpx"
)

// Skill is a named set of instructions an agent reads only when a request
// calls for it (P47, the Agent Skills shape: name + description + body). bff
// shows the agent the names and descriptions and hands out the body through
// ADK's load_skill tool.
//
// Who may do what: platform_admin creates, changes and deletes. Agents lists
// the agents that carry the skill (empty = all); AllowRoles limits it to users
// holding one of the roles (empty = everyone who can use the agent). Both are
// enforced in listSkills, the only place bff reads skills from.
type Skill struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	Body        string   `json:"body"`
	Enabled     bool     `json:"enabled"`
	Agents      []string `json:"agents"`
	AllowRoles  []string `json:"allow_roles"`
	// Tools the instructions tell the model to call (P51): each must be in the catalog.
	Tools     []string  `json:"tools"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
	// Issues is what the admin lists show about the skill's tools; nil = nothing to say.
	Issues *SkillIssues `json:"issues,omitempty" db:"-"`
}

// SkillIssues are the tool problems of one skill that saving does not refuse.
type SkillIssues struct {
	Missing    map[string][]string `json:"missing,omitempty"`    // agent → declared tools that agent cannot call
	Undeclared []string            `json:"undeclared,omitempty"` // catalog tools the text names, not declared
	Typos      map[string]string   `json:"typos,omitempty"`      // word in the text → the catalog tool it nearly spells
}

var skillWordRe = regexp.MustCompile(`[a-z][a-z0-9_]{3,63}`)

// skillIssues checks x against the catalog and against the tool lists of the agents it is on.
func (s *Service) skillIssues(agents map[string][]AgentTool, enabled []string, x Skill) *SkillIssues {
	var out SkillIssues
	on := x.Agents
	if len(on) == 0 {
		on = enabled // unlinked = every agent
	}
	for _, a := range on {
		for _, t := range x.Tools {
			if !slices.ContainsFunc(agents[a], func(at AgentTool) bool { return at.Tool == t }) {
				if out.Missing == nil {
					out.Missing = map[string][]string{}
				}
				out.Missing[a] = append(out.Missing[a], t)
			}
		}
	}
	if s.Tools != nil { // the text: catalog tools it names without declaring them, and near-misses of a tool name
		seen := map[string]bool{}
		for _, w := range skillWordRe.FindAllString(x.Body, -1) {
			if seen[w] || slices.Contains(x.Tools, w) {
				continue
			}
			seen[w] = true
			if _, ok := s.Tools.Get(w); ok {
				out.Undeclared = append(out.Undeclared, w)
				continue
			}
			if !strings.Contains(w, "_") {
				continue // ordinary words are not tool names here
			}
			for _, t := range s.Tools.List() {
				if d := editDistance(w, t.Name); d > 0 && d <= 2 {
					if out.Typos == nil {
						out.Typos = map[string]string{}
					}
					out.Typos[w] = t.Name
					break
				}
			}
		}
	}
	if out.Missing == nil && out.Undeclared == nil && out.Typos == nil {
		return nil
	}
	return &out
}

// editDistance is the Levenshtein distance between two short ASCII names.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// withIssues fills Issues on each skill.
func (s *Service) withIssues(ctx context.Context, tx pgx.Tx, items []Skill) error {
	agents, err := agentTools(ctx, tx)
	if err != nil {
		return err
	}
	rows, _ := tx.Query(ctx, `SELECT id FROM authz.agents WHERE enabled ORDER BY id`)
	enabled, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for i := range items {
		items[i].Issues = s.skillIssues(agents, enabled, items[i])
	}
	return nil
}

var skillIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

const skillCols = `id, description, body, enabled, agents, allow_roles, tools, updated_at, updated_by`

func (s *Service) skillRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	h := func(role string, f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, role, f) }))
	}
	mux.Handle("GET /v1/skills", h("", s.listSkills)) // read by bff with the user's token; not proxied to browsers
	mux.Handle("GET /v1/admin/skills", h(RoleAdmin, s.listSkillsAdmin))
	mux.Handle("GET /v1/admin/skills/{id}", h(RoleAdmin, s.getSkill))
	mux.Handle("PUT /v1/admin/skills/{id}", h(RoleAdmin, s.putSkill))
	mux.Handle("DELETE /v1/admin/skills/{id}", h(RoleAdmin, s.deleteSkill))
	mux.Handle("POST /v1/admin/skills/import", h(RoleAdmin, s.importSkill)) // an uploaded SKILL.md
}

// listSkills: the enabled skills this caller's chats may use, with the agents each belongs to.
// ponytail: unpaged and with bodies — bff needs them all on every turn; fine for tens of skills.
func (s *Service) listSkills(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	rows, _ := tx.Query(r.Context(), `SELECT `+skillCols+` FROM authz.skills WHERE enabled AND ($1 OR allow_roles = '{}' OR allow_roles && $2) ORDER BY id LIMIT 200`,
		slices.Contains(sub.Roles, RoleAdmin), orEmpty(sub.Roles))
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Skill])
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"skills": orEmpty(items)})
	return nil
}

func (s *Service) listSkillsAdmin(w http.ResponseWriter, r *http.Request, _ Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+skillCols+` FROM authz.skills WHERE id > $1 ORDER BY id LIMIT $2`, cursor, limit)
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Skill])
	if err != nil {
		return err
	}
	if err := s.withIssues(r.Context(), tx, items); err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"items": orEmpty(items), "next_cursor": next(items, limit, func(x Skill) string { return x.ID })})
	return nil
}

func (s *Service) getSkill(w http.ResponseWriter, r *http.Request, _ Subject, tx pgx.Tx) error {
	rows, _ := tx.Query(r.Context(), `SELECT `+skillCols+` FROM authz.skills WHERE id = $1`, r.PathValue("id"))
	x, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Skill])
	if errors.Is(err, pgx.ErrNoRows) {
		return bad(http.StatusNotFound, "skill.not_found", "no such skill")
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, x)
	return nil
}

// putSkill creates the skill or replaces it whole.
// ponytail: last write wins — add an If-Match on row_version when two admins edit skills at once.
func (s *Service) putSkill(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		Skill
		Enabled *bool  `json:"enabled"` // omitted = on
		Reason  string `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	x := b.Skill
	x.ID, x.Enabled, x.Tools = r.PathValue("id"), b.Enabled == nil || *b.Enabled, orEmpty(x.Tools)
	return s.saveSkill(w, r, sub, tx, x, b.Reason, false, nil)
}

// importSkill takes an Agent Skills file (SKILL.md: YAML frontmatter with name and
// description, then the instructions) and stores it under its name. A new skill
// arrives switched off and unlinked settings empty, so nothing uses it until an
// admin has looked at it; an existing one keeps its agents, roles and on/off state
// and gets the new text.
// ponytail: the file only — a skill folder's references/ assets/ scripts/ are not taken.
func (s *Service) importSkill(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		SkillMD string `json:"skill_md"`
		Reason  string `json:"reason"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	x, err := parseSkillMD(b.SkillMD)
	if err != nil {
		return bad(http.StatusBadRequest, "skill.invalid_file", err.Error())
	}
	// allowed-tools written for another platform (Bash, Read…) name nothing here: they are
	// left out and reported, not refused — the skill arrives switched off for review anyway
	var unknown []string
	if s.Tools != nil {
		x.Tools = slices.DeleteFunc(x.Tools, func(t string) bool {
			_, ok := s.Tools.Get(t)
			if !ok {
				unknown = append(unknown, t)
			}
			return !ok
		})
	}
	return s.saveSkill(w, r, sub, tx, x, b.Reason, true, unknown)
}

// parseSkillMD reads the name, description and body of a SKILL.md.
func parseSkillMD(text string) (Skill, error) {
	text = strings.ReplaceAll(strings.TrimPrefix(text, "\ufeff"), "\r\n", "\n")
	head, body, ok := strings.Cut(strings.TrimPrefix(text, "---\n"), "\n---\n")
	if !strings.HasPrefix(text, "---\n") || !ok {
		return Skill{}, errors.New("the file must start with a frontmatter block between two --- lines")
	}
	var fm struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
		// optional in the Agent Skills format: a space- or comma-separated string, or a list;
		// an entry may carry an argument pattern, Tool(pattern), of which only the name is kept
		AllowedTools any `yaml:"allowed-tools"`
	}
	if err := yaml.Unmarshal([]byte(head), &fm); err != nil {
		return Skill{}, errors.New("frontmatter is not valid YAML: " + err.Error())
	}
	if fm.Name == "" || fm.Description == "" {
		return Skill{}, errors.New("frontmatter needs name and description")
	}
	x := Skill{ID: fm.Name, Description: fm.Description, Body: body}
	var listed []string
	switch v := fm.AllowedTools.(type) {
	case nil: // not stated: x.Tools stays nil, and an existing skill keeps its list
		return x, nil
	case string:
		listed = strings.FieldsFunc(v, func(c rune) bool { return c == ',' || c == ' ' || c == '\n' || c == '\t' })
	case []any:
		for _, e := range v {
			listed = append(listed, fmt.Sprint(e))
		}
	default:
		return Skill{}, errors.New("allowed-tools must be a string or a list")
	}
	x.Tools = []string{}
	for _, t := range listed {
		if name, _, _ := strings.Cut(strings.TrimSpace(t), "("); name != "" && !slices.Contains(x.Tools, name) {
			x.Tools = append(x.Tools, name)
		}
	}
	return x, nil
}

// saveSkill validates and stores x. keep (an import) leaves an existing skill's
// agents, roles and on/off state alone and creates a new one switched off.
func (s *Service) saveSkill(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx, x Skill, why string, keep bool, dropped []string) error {
	x.Description, x.Body = strings.TrimSpace(x.Description), strings.TrimSpace(x.Body)
	ids := func(l []string, re *regexp.Regexp) bool {
		return len(l) <= 50 && !slices.ContainsFunc(l, func(v string) bool { return v == "" || len(v) > 100 || (re != nil && !re.MatchString(v)) })
	}
	switch {
	case !skillIDRe.MatchString(x.ID):
		return bad(http.StatusBadRequest, "validation.invalid_params", "skill id: lower-case letters, digits and hyphens, starting with a letter")
	case x.Description == "" || len(x.Description) > 1024 || x.Body == "" || len(x.Body) > 20000:
		return bad(http.StatusBadRequest, "validation.invalid_params", "description (≤ 1024 bytes) and body (≤ 20000 bytes) are required")
	case !ids(x.Agents, toolNameRe) || !ids(x.AllowRoles, nil) || len(x.Tools) > 100:
		return bad(http.StatusBadRequest, "validation.invalid_params", "agents: at most 50 agent ids; allow_roles: at most 50 role ids; tools: at most 100")
	}
	// a declared tool has to exist: built in or external, a tool is callable only once it is in the catalog
	for _, t := range x.Tools {
		known := toolNameRe.MatchString(t)
		if known && s.Tools != nil {
			_, known = s.Tools.Get(t)
		}
		if !known {
			return bad(http.StatusBadRequest, "skill.tool_unknown", "no such tool in the catalog: "+t)
		}
	}
	if err := reason(r.Context(), tx, why); err != nil {
		return err
	}
	set := `enabled = EXCLUDED.enabled, agents = EXCLUDED.agents, allow_roles = EXCLUDED.allow_roles, `
	if keep {
		x.Enabled, set = false, ``
	}
	var created bool
	// tools: nil (an upload that does not state allowed-tools) keeps what is there
	rows, _ := tx.Query(r.Context(), `INSERT INTO authz.skills AS k (id, description, body, enabled, agents, allow_roles, tools) VALUES ($1, $2, $3, $4, $5, $6, COALESCE($7::text[], '{}'))
		ON CONFLICT (id) DO UPDATE SET `+set+`description = EXCLUDED.description, body = EXCLUDED.body, tools = COALESCE($7::text[], k.tools)
		RETURNING `+skillCols+`, xmax = 0`, x.ID, x.Description, x.Body, x.Enabled, orEmpty(x.Agents), orEmpty(x.AllowRoles), x.Tools)
	x, err := pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (Skill, error) {
		var k Skill
		return k, row.Scan(&k.ID, &k.Description, &k.Body, &k.Enabled, &k.Agents, &k.AllowRoles, &k.Tools, &k.UpdatedAt, &k.UpdatedBy, &created)
	})
	if err != nil {
		return err
	}
	one := []Skill{x}
	if err := s.withIssues(r.Context(), tx, one); err != nil {
		return err
	}
	x = one[0]
	action := "skill.update"
	if created {
		action = "skill.create"
	}
	// the text itself is in record_changes; the event says who changed which skill and its reach
	if err := s.event(r.Context(), tx, sub, action, "skill", []string{x.ID}, map[string]any{"skill_id": x.ID, "enabled": x.Enabled, "agents": x.Agents, "allow_roles": x.AllowRoles, "tools": x.Tools, "imported": keep}, why); err != nil {
		return err
	}
	out := map[string]any{"created": created, "unknown_tools": orEmpty(dropped)}
	return writeMerged(w, x, out)
}

func (s *Service) deleteSkill(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	if err := reason(r.Context(), tx, r.Header.Get("X-Change-Reason")); err != nil {
		return err
	}
	tag, err := tx.Exec(r.Context(), `DELETE FROM authz.skills WHERE id = $1`, r.PathValue("id"))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return bad(http.StatusNotFound, "skill.not_found", "no such skill")
	}
	if err := s.event(r.Context(), tx, sub, "skill.delete", "skill", []string{r.PathValue("id")}, map[string]any{"skill_id": r.PathValue("id")}, ""); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
