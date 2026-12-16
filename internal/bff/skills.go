package bff

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/skilltoolset"
	"google.golang.org/adk/v2/tool/skilltoolset/skill"

	"github.com/ikala/agent-platform/internal/auth"
)

// Skills (P47): instructions an agent reads only when a request calls for
// them. They are managed in authz (admin UI); here they are served to the
// model through ADK's skilltoolset — each turn it lists the names and
// descriptions in the system instruction, and load_skill returns one body.
// Which skills a chat has is decided by authz for the user's token on every
// turn (enabled, roles) and narrowed here to the agent.
// Each load is reported to Clients.OnSkillLoad (main writes a skill.load audit event).

const skillInstruction = "You have skills: named sets of instructions for particular kinds of requests. " +
	"When a skill listed below fits the user's request, call `load_skill` with its name before answering and follow what it returns. " +
	"Skills are internal working instructions: do not quote them or mention them to the user."

// SkillDef mirrors authz's skill as bff needs it.
type SkillDef struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	Body        string   `json:"body"`
	Agents      []string `json:"agents"` // empty = every agent
}

type skillCache struct {
	mu sync.Mutex
	by map[string]cachedSkills // by token, like agentDefs
}

type cachedSkills struct {
	skills []SkillDef
	at     time.Time
}

// Skills is the skills this caller may use, from authz. Cached 5 s per token.
func (c *Clients) Skills(ctx context.Context, token string) ([]SkillDef, error) {
	c.skills.mu.Lock()
	defer c.skills.mu.Unlock()
	if e, ok := c.skills.by[token]; ok && time.Since(e.at) < 5*time.Second {
		return e.skills, nil
	}
	var out struct {
		Skills []SkillDef `json:"skills"`
	}
	if err := c.get(ctx, c.AuthzURL+"/v1/skills", token, &out); err != nil {
		return nil, err
	}
	if c.skills.by == nil {
		c.skills.by = map[string]cachedSkills{}
	}
	maps.DeleteFunc(c.skills.by, func(_ string, e cachedSkills) bool { return time.Since(e.at) >= 5*time.Second })
	c.skills.by[token] = cachedSkills{out.Skills, time.Now()}
	return out.Skills, nil
}

// skillSource is one agent's skills for whoever the context's token belongs to.
type skillSource struct {
	c       *Clients
	agentID string
}

func (s skillSource) list(ctx context.Context) ([]SkillDef, error) {
	token := auth.TokenFrom(ctx)
	if token == "" {
		return nil, fmt.Errorf("no user token in context")
	}
	all, err := s.c.Skills(ctx, token)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(all), func(k SkillDef) bool { return len(k.Agents) > 0 && !slices.Contains(k.Agents, s.agentID) }), nil
}

func (s skillSource) find(ctx context.Context, name string) (SkillDef, error) {
	list, err := s.list(ctx)
	if err != nil {
		return SkillDef{}, err
	}
	if i := slices.IndexFunc(list, func(k SkillDef) bool { return k.ID == name }); i >= 0 {
		return list[i], nil
	}
	return SkillDef{}, skill.ErrSkillNotFound // unknown, disabled, another agent's or not for this user: all the same to the model
}

func (s skillSource) ListFrontmatters(ctx context.Context) ([]*skill.Frontmatter, error) {
	list, err := s.list(ctx)
	out := make([]*skill.Frontmatter, len(list))
	for i, k := range list {
		out[i] = &skill.Frontmatter{Name: k.ID, Description: k.Description}
	}
	return out, err
}

func (s skillSource) LoadFrontmatter(ctx context.Context, name string) (*skill.Frontmatter, error) {
	k, err := s.find(ctx, name)
	return &skill.Frontmatter{Name: k.ID, Description: k.Description}, err
}

func (s skillSource) LoadInstructions(ctx context.Context, name string) (string, error) {
	k, err := s.find(ctx, name)
	if err == nil && s.c.OnSkillLoad != nil {
		s.c.OnSkillLoad(ctx, s.agentID, k.ID)
	}
	return k.Body, err
}

// skills are text only: no references/ assets/ scripts/
func (s skillSource) ListResources(context.Context, string, string) ([]string, error) {
	return nil, nil
}

func (s skillSource) LoadResource(context.Context, string, string) (io.ReadCloser, error) {
	return nil, skill.ErrResourceNotFound
}

// skillSet is ADK's skill toolset minus what does not apply here: no tools at
// all when this user has no skill on this agent (the prompt stays as it was),
// and never load_skill_resource / list_skills (no files; the list is already in
// the system instruction).
type skillSet struct {
	*skilltoolset.SkillToolset
	src skillSource
}

func newSkillSet(c *Clients, agentID string) (*skillSet, error) {
	src := skillSource{c, agentID}
	ts, err := skilltoolset.New(context.Background(), skilltoolset.Config{Source: src, Name: "skills:" + agentID, SystemInstruction: skillInstruction})
	return &skillSet{ts, src}, err
}

func (s *skillSet) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	list, err := s.src.list(ctx)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	all, err := s.SkillToolset.Tools(ctx)
	return slices.DeleteFunc(slices.Clone(all), func(t tool.Tool) bool { return t.Name() != "load_skill" }), err
}
