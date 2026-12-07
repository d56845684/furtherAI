// Package llm adapts LiteLLM's OpenAI-compatible chat API to adk-go's
// model.LLM (DESIGN §5, ADR-0006), plus a scripted Fake for tests and
// bring-up. Delete the adapter when adk-go ships openaimodel.
package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"
	"time"

	"google.golang.org/adk/model"
	"google.golang.org/genai"

	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/otelx"
)

type Config struct {
	BaseURL string // http://litellm:4000
	APIKey  string // LiteLLM virtual key for bff
	Model   string // alias from deploy/litellm/config.yaml, e.g. agent-default
	HTTP    *http.Client

	// Cross-provider fallback (P18). External is an alias whose provider sits
	// outside the data boundary (Gemini when the primary is Bedrock); empty =
	// data never leaves. Keep LiteLLM's own router fallbacks within one
	// provider: the router cannot see classification, so this decision is here.
	External         string
	ExternalTenants  []string // tenants that opted in
	ExternalMaxClass string   // highest classification allowed to leave; "" = internal
	// OnExternal records every decision (taken or blocked); an error blocks the fallback.
	OnExternal func(ctx context.Context, d ExternalDecision) error
}

// ExternalDecision is what OnExternal sees when the primary model failed.
type ExternalDecision struct {
	To, Tenant, Class string // Class = highest classification in the request
	Allowed           bool
	Reason            string // why not, when !Allowed
}

// LiteLLM is a non-streaming model.LLM. ponytail: one response per call;
// token streaming (stream=true) when the UI needs it.
type LiteLLM struct{ cfg Config }

func NewLiteLLM(cfg Config) *LiteLLM {
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 120 * time.Second, Transport: otelx.Transport(nil)}
	}
	return &LiteLLM{cfg: cfg}
}

func (m *LiteLLM) Name() string { return "litellm/" + m.cfg.Model }

func (m *LiteLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		resp, err := m.call(ctx, req, "")
		if err != nil && m.cfg.External != "" && ctx.Err() == nil {
			resp, err = m.external(ctx, req, err)
		}
		yield(resp, err)
	}
}

// --- OpenAI chat completions wire format (only what we use) ---

type oaMessage struct {
	Role       string       `json:"role"`
	Content    any          `json:"content,omitempty"`
	ToolCalls  []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
	Name       string       `json:"name,omitempty"`
}

type oaToolCall struct {
	ID       string     `json:"id"`
	Type     string     `json:"type"`
	Function oaFunction `json:"function"`
	// Gemini (via LiteLLM) returns a thought_signature here and rejects the
	// follow-up turn unless the call is echoed back with it. Kept opaque.
	Extra map[string]any `json:"provider_specific_fields,omitempty"`
}

type oaFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type oaTool struct {
	Type     string    `json:"type"`
	Function oaFuncDef `json:"function"`
}

type oaFuncDef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type oaRequest struct {
	Model       string      `json:"model"`
	Messages    []oaMessage `json:"messages"`
	Tools       []oaTool    `json:"tools,omitempty"`
	Temperature *float32    `json:"temperature,omitempty"`
	MaxTokens   *int32      `json:"max_tokens,omitempty"`
	User        string      `json:"user,omitempty"`
}

type oaResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message      oaMessage `json:"message"`
		FinishReason string    `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int32 `json:"prompt_tokens"`
		CompletionTokens int32 `json:"completion_tokens"`
		TotalTokens      int32 `json:"total_tokens"`
	} `json:"usage"`
}

// external retries on the out-of-boundary alias, only for opted-in tenants and
// only when nothing in the request is classified above ExternalMaxClass.
// Otherwise the primary's error stands.
func (m *LiteLLM) external(ctx context.Context, req *model.LLMRequest, cause error) (*model.LLMResponse, error) {
	c, _ := auth.ClaimsFrom(ctx)
	limit := m.cfg.ExternalMaxClass
	if limit == "" {
		limit = dlp.Internal
	}
	d := ExternalDecision{To: m.cfg.External, Tenant: c.Tenant, Class: maxClass(req.Contents)}
	switch {
	case c.Tenant == "" || !slices.Contains(m.cfg.ExternalTenants, c.Tenant):
		d.Reason = "tenant_not_allowed"
	case dlp.Rank(d.Class) > dlp.Rank(limit):
		d.Reason = "classification"
	default:
		d.Allowed = true
	}
	if m.cfg.OnExternal != nil {
		if err := m.cfg.OnExternal(ctx, d); err != nil {
			return nil, fmt.Errorf("%w (external fallback not recorded: %v)", cause, err)
		}
	}
	if !d.Allowed {
		return nil, cause
	}
	return m.call(ctx, req, m.cfg.External)
}

// maxClass is the highest `classification` label on any tool result in the
// request — exactly what would be sent. ponytail: unlabeled content (user
// text, business tools like query_orders) counts as internal; give tools a
// classification in tools.yaml if some business data must never leave.
func maxClass(contents []*genai.Content) string {
	top := dlp.Internal
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				if s, ok := e.(string); ok && k == "classification" && dlp.Rank(s) > dlp.Rank(top) {
					top = s
				}
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	for _, c := range contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p == nil || p.FunctionResponse == nil {
				continue
			}
			// round-trip: in-memory sessions hold the tool's typed structs
			var g any
			if b, err := json.Marshal(p.FunctionResponse.Response); err != nil || json.Unmarshal(b, &g) != nil {
				return dlp.Restricted // unreadable = assume the worst
			}
			walk(g)
		}
	}
	return top
}

// call sends the request to alias, or to the configured model when alias is "".
func (m *LiteLLM) call(ctx context.Context, req *model.LLMRequest, alias string) (*model.LLMResponse, error) {
	oa := oaRequest{Model: m.cfg.Model}
	if alias != "" {
		oa.Model = alias
	} else if req.Model != "" && req.Model != m.Name() {
		oa.Model = req.Model
	}
	if c, ok := auth.ClaimsFrom(ctx); ok {
		oa.User = c.Subject // per-user spend & rate limit in LiteLLM (DESIGN §17)
	}
	if req.Config != nil {
		if req.Config.SystemInstruction != nil {
			oa.Messages = append(oa.Messages, oaMessage{Role: "system", Content: textOf(req.Config.SystemInstruction)})
		}
		oa.Temperature = req.Config.Temperature
		if req.Config.MaxOutputTokens > 0 {
			v := req.Config.MaxOutputTokens
			oa.MaxTokens = &v
		}
		for _, t := range req.Config.Tools {
			if t == nil {
				continue
			}
			for _, d := range t.FunctionDeclarations {
				params := d.ParametersJsonSchema
				if params == nil && d.Parameters != nil {
					params = d.Parameters
				}
				oa.Tools = append(oa.Tools, oaTool{Type: "function", Function: oaFuncDef{Name: d.Name, Description: d.Description, Parameters: params}})
			}
		}
	}
	oa.Messages = append(oa.Messages, toMessages(req.Contents)...)

	body, err := json.Marshal(oa)
	if err != nil {
		return nil, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.BaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if m.cfg.APIKey != "" {
		hr.Header.Set("Authorization", "Bearer "+m.cfg.APIKey)
	}
	if rid := httpx.RequestIDFrom(ctx); rid != "" {
		hr.Header.Set(httpx.HeaderRequestID, rid)
	}
	resp, err := m.cfg.HTTP.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("litellm: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("litellm: status %d: %s", resp.StatusCode, snippet(raw))
	}
	var out oaResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("litellm: decode: %w", err)
	}
	if len(out.Choices) == 0 {
		return nil, fmt.Errorf("litellm: no choices")
	}
	return fromChoice(out), nil
}

// toMessages flattens genai contents to OpenAI messages, keeping tool call
// ids aligned between assistant tool_calls and the tool messages that answer them.
func toMessages(contents []*genai.Content) []oaMessage {
	var msgs []oaMessage
	lastCallID := map[string]string{} // function name → last call id
	for i, c := range contents {
		if c == nil {
			continue
		}
		var text strings.Builder
		var calls []oaToolCall
		for j, p := range c.Parts {
			switch {
			case p == nil:
			case p.FunctionCall != nil:
				id := p.FunctionCall.ID
				if id == "" {
					id = fmt.Sprintf("call_%d_%d_%s", i, j, p.FunctionCall.Name)
				}
				lastCallID[p.FunctionCall.Name] = id
				args, _ := json.Marshal(p.FunctionCall.Args)
				tc := oaToolCall{ID: id, Type: "function", Function: oaFunction{Name: p.FunctionCall.Name, Arguments: string(args)}}
				if len(p.ThoughtSignature) > 0 {
					tc.Extra = map[string]any{"thought_signature": base64.StdEncoding.EncodeToString(p.ThoughtSignature)}
				}
				calls = append(calls, tc)
			case p.FunctionResponse != nil:
				id := p.FunctionResponse.ID
				if id == "" {
					id = lastCallID[p.FunctionResponse.Name]
				}
				payload, _ := json.Marshal(p.FunctionResponse.Response)
				msgs = append(msgs, oaMessage{Role: "tool", ToolCallID: id, Name: p.FunctionResponse.Name, Content: string(payload)})
			case p.Text != "":
				text.WriteString(p.Text)
			}
		}
		if text.Len() == 0 && len(calls) == 0 {
			continue
		}
		role := "user"
		if c.Role == genai.RoleModel {
			role = "assistant"
		}
		msg := oaMessage{Role: role, ToolCalls: calls}
		if text.Len() > 0 {
			msg.Content = text.String()
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

func fromChoice(out oaResponse) *model.LLMResponse {
	ch := out.Choices[0]
	content := &genai.Content{Role: genai.RoleModel}
	if s, ok := ch.Message.Content.(string); ok && s != "" {
		content.Parts = append(content.Parts, genai.NewPartFromText(s))
	}
	for _, tc := range ch.Message.ToolCalls {
		args := map[string]any{}
		if tc.Function.Arguments != "" {
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
		}
		part := &genai.Part{FunctionCall: &genai.FunctionCall{ID: tc.ID, Name: tc.Function.Name, Args: args}}
		if sig, ok := tc.Extra["thought_signature"].(string); ok && sig != "" {
			if b, err := base64.StdEncoding.DecodeString(sig); err == nil {
				part.ThoughtSignature = b // round-trips through the ADK session as bytes
			} else {
				part.ThoughtSignature = []byte(sig)
			}
		}
		content.Parts = append(content.Parts, part)
	}
	fr := genai.FinishReasonStop
	if ch.FinishReason == "length" {
		fr = genai.FinishReasonMaxTokens
	}
	return &model.LLMResponse{
		Content: content, TurnComplete: true, FinishReason: fr, ModelVersion: out.Model,
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: out.Usage.PromptTokens, CandidatesTokenCount: out.Usage.CompletionTokens, TotalTokenCount: out.Usage.TotalTokens,
		},
	}
}

func textOf(c *genai.Content) string {
	var b strings.Builder
	for _, p := range c.Parts {
		if p != nil {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
