// Package bff is the browser-facing service: OIDC login + cookie session,
// the ADK runner, and the SSE chat API. It holds no data credentials; tools
// are thin proxies to gateway and every call carries the user's own token
// (DESIGN §4, §5).
package bff

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sync"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/otelx"
)

// Clients talks to gateway and authz on behalf of the current user.
type Clients struct {
	GatewayURL   string
	AuthzURL     string
	ServiceToken string
	HTTP         *http.Client

	mu       sync.Mutex
	defs     []ToolDef
	defsTime time.Time

	atMu       sync.Mutex
	agentTools map[string][]AgentTool
	atTime     time.Time
	agentDefs  map[string]cachedDefs // by token: authz returns only the agents that caller may use (P36)
	skills     skillCache
	// OnSkillLoad, when set, is told each time a model reads a skill's body (P49: audit).
	OnSkillLoad func(ctx context.Context, agentID, skill string)
}

type cachedDefs struct {
	defs []AgentDef
	at   time.Time
}

// AgentDefs is the agent definitions this caller may use, as managed in the
// admin UI (authz), disabled ones included. Cached 5 s per token.
func (c *Clients) AgentDefs(ctx context.Context, token string) ([]AgentDef, error) {
	c.atMu.Lock()
	defer c.atMu.Unlock()
	if e, ok := c.agentDefs[token]; ok && time.Since(e.at) < 5*time.Second {
		return e.defs, nil
	}
	var out struct {
		Agents []AgentDef `json:"agents"`
	}
	if err := c.get(ctx, c.AuthzURL+"/v1/agents/defs", token, &out); err != nil {
		return nil, err
	}
	if out.Agents == nil {
		out.Agents = []AgentDef{}
	}
	if c.agentDefs == nil {
		c.agentDefs = map[string]cachedDefs{}
	}
	maps.DeleteFunc(c.agentDefs, func(_ string, e cachedDefs) bool { return time.Since(e.at) >= 5*time.Second }) // keeps the map to the last 5 s of callers
	c.agentDefs[token] = cachedDefs{out.Agents, time.Now()}
	return out.Agents, nil
}

// AgentTool mirrors authz: a tool an agent may call and the version it calls ("" = default).
type AgentTool struct {
	Tool    string `json:"tool"`
	Version string `json:"version"`
}

// AgentTools is every agent's tool list as managed in the admin UI (authz).
// Cached 5 s: a change there reaches running chats almost at once.
func (c *Clients) AgentTools(ctx context.Context, token string) (map[string][]AgentTool, error) {
	c.atMu.Lock()
	defer c.atMu.Unlock()
	if c.agentTools != nil && time.Since(c.atTime) < 5*time.Second {
		return c.agentTools, nil
	}
	var out struct {
		Agents map[string][]AgentTool `json:"agents"`
	}
	if err := c.get(ctx, c.AuthzURL+"/v1/agents/tools", token, &out); err != nil {
		return nil, err
	}
	if out.Agents == nil {
		out.Agents = map[string][]AgentTool{}
	}
	c.agentTools, c.atTime = out.Agents, time.Now()
	return c.agentTools, nil
}

type ToolDef struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resource_type"`
	Risk         string         `json:"risk"`
	InputSchema  map[string]any `json:"input_schema"`
	Versions     []ToolVersion  `json:"versions,omitempty"`
	// I18n: display name and description per locale, for the UI only — the model gets Description
	I18n map[string]ToolText `json:"i18n,omitempty"`
}

type ToolText struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Category    string `json:"category,omitempty"`
}

func NewClients(gatewayURL, authzURL, serviceToken string) *Clients {
	return &Clients{GatewayURL: gatewayURL, AuthzURL: authzURL, ServiceToken: serviceToken, HTTP: &http.Client{Timeout: 60 * time.Second, Transport: otelx.Transport(nil)}}
}

func (c *Clients) get(ctx context.Context, url, token string, out any) error {
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	hr.Header.Set(httpx.HeaderRequestID, httpx.RequestIDFrom(ctx))
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: status %d: %s", url, resp.StatusCode, b)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ToolDefs fetches gateway's tool declarations (cached 30s; they only change on deploy).
func (c *Clients) ToolDefs(ctx context.Context, token string) ([]ToolDef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.defsTime) < 30*time.Second {
		return c.defs, nil
	}
	var out struct {
		Tools []ToolDef `json:"tools"`
	}
	if err := c.get(ctx, c.GatewayURL+"/v1/tools", token, &out); err != nil {
		return nil, err
	}
	c.defs, c.defsTime = out.Tools, time.Now()
	return c.defs, nil
}

func (c *Clients) AllowedTools(ctx context.Context, token string) ([]string, error) {
	var out struct {
		Tools []string `json:"tools"`
	}
	if err := c.get(ctx, c.AuthzURL+"/v1/tools/allowed", token, &out); err != nil {
		return nil, err
	}
	return out.Tools, nil
}

// SuggestExample offers the user's question to authz as a candidate example
// for a metric that just answered it (P20). Best effort: an admin decides.
func (c *Clients) SuggestExample(ctx context.Context, token, metric, question string) {
	body, _ := json.Marshal(map[string]string{"question": question})
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.AuthzURL+"/v1/me/metrics/"+url.PathEscape(metric)+"/examples", bytes.NewReader(body))
	if err != nil {
		return
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set(httpx.HeaderRequestID, httpx.RequestIDFrom(ctx))
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		slog.WarnContext(ctx, "suggest example", "metric", metric, "err", err)
		return
	}
	resp.Body.Close()
}

// Invoke runs a tool at gateway. Policy denials and tool failures are returned
// as a result map (status denied/failed) so the LLM can explain them to the
// user; only transport errors are Go errors.
func (c *Clients) Invoke(ctx context.Context, token, agentID, chatID, name string, args map[string]any) (map[string]any, error) {
	body, _ := json.Marshal(args)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.GatewayURL+"/v1/tools/"+name, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set(httpx.HeaderRequestID, httpx.RequestIDFrom(ctx))
	hr.Header.Set("X-Service-Token", c.ServiceToken)
	hr.Header.Set("X-Channel", "agent")
	hr.Header.Set("X-Agent-ID", agentID)
	hr.Header.Set("X-Chat-ID", chatID)
	if cl := clientFrom(ctx); cl.IP != "" {
		hr.Header.Set("X-Client-IP", cl.IP)
		hr.Header.Set("X-Client-User-Agent", cl.UserAgent)
	}
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("gateway: decode %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode == http.StatusOK {
		return out, nil
	}
	status := "failed"
	if resp.StatusCode < 500 && resp.StatusCode != http.StatusBadRequest { // 400 = fixable arguments, not a policy denial
		status = "denied"
	}
	return map[string]any{"status": status, "reason_code": out["reason_code"], "detail": out["detail"]}, nil
}

// DocumentURL forwards the presigned-URL request with the user's token and
// returns gateway's status and JSON body verbatim (404 for unknown/denied).
func (c *Clients) DocumentURL(ctx context.Context, token, docID string) (int, []byte, error) {
	if !docIDShape.MatchString(docID) {
		return http.StatusNotFound, []byte(`{"type":"https://agent-platform/problems/document.not_found","title":"Not Found","status":404,"reason_code":"document.not_found"}`), nil
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodGet, c.GatewayURL+"/v1/documents/"+docID+"/url", nil)
	if err != nil {
		return 0, nil, err
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	hr.Header.Set(httpx.HeaderRequestID, httpx.RequestIDFrom(ctx))
	hr.Header.Set("X-Service-Token", c.ServiceToken)
	hr.Header.Set("X-Channel", "web")
	if cl := clientFrom(ctx); cl.IP != "" {
		hr.Header.Set("X-Client-IP", cl.IP)
		hr.Header.Set("X-Client-User-Agent", cl.UserAgent)
	}
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, body, err
}

var docIDShape = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

// Confirm forwards a user's approve/reject for a pending high-risk call.
func (c *Clients) Confirm(ctx context.Context, token, agentID, chatID, tool string, body map[string]any) (int, []byte, error) {
	b, _ := json.Marshal(body)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.GatewayURL+"/v1/tools/"+tool+"/confirm", bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set(httpx.HeaderRequestID, httpx.RequestIDFrom(ctx))
	hr.Header.Set("X-Service-Token", c.ServiceToken)
	hr.Header.Set("X-Channel", "web") // the human decided, not the agent
	hr.Header.Set("X-Agent-ID", agentID)
	hr.Header.Set("X-Chat-ID", chatID)
	if cl := clientFrom(ctx); cl.IP != "" {
		hr.Header.Set("X-Client-IP", cl.IP)
		hr.Header.Set("X-Client-User-Agent", cl.UserAgent)
	}
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, err
}

type ToolVersion struct {
	ID          string `json:"id"`
	Description string `json:"description,omitempty"`
}

// remoteTool is an ADK tool whose execution is a gateway call. It carries no
// identity itself: the user's token comes from the request context.
type remoteTool struct {
	def     ToolDef
	c       *Clients
	agentID string
	version string // pinned in the agent's tool list (admin UI); "" = gateway's default
}

func (t *remoteTool) Name() string        { return t.def.Name }
func (t *remoteTool) Description() string { return t.def.Description }
func (t *remoteTool) IsLongRunning() bool { return false }

func (t *remoteTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: t.def.Name, Description: t.def.Description, ParametersJsonSchema: t.def.InputSchema}
}

// ProcessRequest packs the declaration into the LLM request (adk-go requires
// every tool to do this itself; mirrors internal toolutils.PackTool).
func (t *remoteTool) ProcessRequest(_ agent.Context, req *model.LLMRequest) error {
	if req.Tools == nil {
		req.Tools = map[string]any{}
	}
	if _, dup := req.Tools[t.def.Name]; dup {
		return fmt.Errorf("duplicate tool %q", t.def.Name)
	}
	req.Tools[t.def.Name] = t
	if req.Config == nil {
		req.Config = &genai.GenerateContentConfig{}
	}
	for _, gt := range req.Config.Tools {
		if gt != nil && gt.FunctionDeclarations != nil {
			gt.FunctionDeclarations = append(gt.FunctionDeclarations, t.Declaration())
			return nil
		}
	}
	req.Config.Tools = append(req.Config.Tools, &genai.Tool{FunctionDeclarations: []*genai.FunctionDeclaration{t.Declaration()}})
	return nil
}

func (t *remoteTool) Run(ctx agent.Context, args any) (map[string]any, error) {
	m, _ := args.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	token := auth.TokenFrom(ctx)
	if token == "" {
		return nil, fmt.Errorf("no user token in context")
	}
	name := t.def.Name // the model only ever sees the plain name; the version rides on the gateway call
	if t.version != "" {
		name += "@" + t.version
	}
	return t.c.Invoke(ctx, token, t.agentID, ctx.SessionID(), name, m)
}

// userToolset computes, per LLM call, the tools this agent may expose to this
// user: gateway declarations ∩ the agent's tool list (authz, admin UI) ∩ authz /v1/tools/allowed.
// Visibility only — gateway and authz enforce again on every call.
type userToolset struct {
	c       *Clients
	agentID string
	// fixed, when set, is the tool list itself (tool → version) instead of the
	// saved one in authz: a draft being tried out before it is saved (P33).
	fixed map[string]string
}

func (s *userToolset) Name() string { return "user-tools:" + s.agentID }

func (s *userToolset) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	token := auth.TokenFrom(ctx)
	if token == "" {
		return nil, fmt.Errorf("no user token in context")
	}
	defs, err := s.c.ToolDefs(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("tool definitions: %w", err) // fail closed: no tools, agent says so
	}
	allowed, err := s.c.AllowedTools(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("allowed tools: %w", err)
	}
	var out []tool.Tool
	pin := s.fixed // tool → pinned version ("" = default)
	if pin == nil {
		agents, err := s.c.AgentTools(ctx, token)
		if err != nil {
			return nil, fmt.Errorf("agent tools: %w", err)
		}
		pin = map[string]string{}
		for _, a := range agents[s.agentID] {
			pin[a.Tool] = a.Version
		}
	}
	for _, d := range defs {
		v, ok := pin[d.Name]
		if !ok || !slices.Contains(allowed, d.Name) {
			continue
		}
		for _, x := range d.Versions { // a version may describe itself differently to the model
			if x.ID == v && x.Description != "" {
				d.Description = x.Description
			}
		}
		out = append(out, &remoteTool{def: d, c: s.c, agentID: s.agentID, version: v})
	}
	return out, nil
}

// client info travels in context from the HTTP handler to tool calls.
type clientInfo struct{ IP, UserAgent string }
type clientKey struct{}

func withClient(ctx context.Context, ip, ua string) context.Context {
	return context.WithValue(ctx, clientKey{}, clientInfo{ip, ua})
}

func clientFrom(ctx context.Context) clientInfo {
	ci, _ := ctx.Value(clientKey{}).(clientInfo)
	return ci
}
