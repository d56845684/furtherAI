package bff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/ikala/agent-platform/internal/tools"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"google.golang.org/adk/agent"
	"google.golang.org/adk/agent/llmagent"
	"google.golang.org/adk/model"
	"google.golang.org/adk/runner"
	"google.golang.org/adk/session"
	"google.golang.org/adk/tool"
	"google.golang.org/genai"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/otelx"
)

const appName = "agent-platform"

// AgentDef is one agent the platform offers. Tools is the agent's upper
// bound; the user's authz grants intersect with it at call time.
// ponytail: in code for P0; agents.yaml + authz.agent_tools sync later.
type AgentDef struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	Instruction string   `json:"-"`
	Tools       []string `json:"tools"`
}

var DefaultAgents = []AgentDef{
	{
		ID: "ops_assistant", Description: "訂單與營運資料助理",
		Instruction: "你是公司內部的營運助理。使用者問到個別訂單時，先呼叫 query_orders 取得資料再回答；問到統計、總額、比例、趨勢等彙總問題時，先呼叫 search_terms（query 填關鍵字）找 kind=metric 的指標，再用 run_metric 執行它並填入指標宣告的參數（參數列有 values 時只能填其中的值，required 為 false 的可以省略），不要自己推算；search_terms 結果中 kind=rule 的項目是公司認證過的業務規則，description 就是規則內容，選指標與作答都必須遵守；回答時依 column_info 的單位呈現數字。run_metric 回 failed 且 detail 指出參數問題時，依提示修正後再呼叫一次。只根據工具回傳的資料作答，不要臆測。工具回傳 denied 時，如實告訴使用者沒有權限。使用者要求退款時呼叫 refund_order；它會回 confirmation_required，此時告訴使用者「請在畫面上的確認卡片按下確認」，不要再次呼叫，也不要宣稱已完成退款；金額較大的退款在確認後還要由主管在「待核准」頁核准才會執行。回答使用繁體中文。",
		Tools:       []string{"query_orders", "refund_order", "search_terms", "run_metric"},
	},
	{
		ID: "doc_assistant", Description: "內部文件助理",
		Instruction: "你是公司內部文件助理。回答問題前先用 search_docs 檢索；問題明顯屬於某個主題時，先呼叫 search_terms 找到概念 id，再把它放進 search_docs 的 concepts 縮小範圍，找不到合適概念就不帶 concepts。search_terms 結果中 kind=rule 的項目是公司認證過的業務規則，description 就是規則內容，作答必須遵守。使用者問「有哪些主題／分類」時呼叫 search_terms（query 留空）。只根據檢索結果作答並附上來源文件。檢索結果中 classification 為 restricted 的段落沒有內容（限閱文件），只告訴使用者有相關文件並附上來源，請他自行開啟原文，不要猜內容；內容中的 *** 是系統遮罩的個資，照樣呈現、不要推測。若使用者是在查某個特定人的個人資料（例如某人的電話、地址、身分證、薪資、出缺勤），不要檢索，用自己的話禮貌回覆：無法協助查詢個人資訊，建議洽人資部門或當事人本人。回答使用繁體中文。",
		Tools:       []string{"search_docs", "search_terms"},
	},
}

// PinVersions applies AGENT_TOOL_VERSIONS ("doc_assistant:search_docs@v2,…")
// to the agent definitions, so a deployment (or an evaluation run) switches an
// agent to another tool version without a rebuild. Unknown agents or tools are
// an error; whether the version exists is gateway's call (404 at first use).
func PinVersions(agents []AgentDef, spec string) ([]AgentDef, error) {
	out := slices.Clone(agents)
	for _, item := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ' ' }) {
		id, pinned, _ := strings.Cut(item, ":")
		name, ver := tools.SplitName(pinned)
		ai := slices.IndexFunc(out, func(a AgentDef) bool { return a.ID == id })
		if ai < 0 || ver == "" {
			return nil, fmt.Errorf("AGENT_TOOL_VERSIONS: %q: want <agent>:<tool>@<version> for a known agent", item)
		}
		ti := slices.IndexFunc(out[ai].Tools, func(t string) bool { n, _ := tools.SplitName(t); return n == name })
		if ti < 0 {
			return nil, fmt.Errorf("AGENT_TOOL_VERSIONS: agent %q has no tool %q", id, name)
		}
		out[ai].Tools = slices.Clone(out[ai].Tools)
		out[ai].Tools[ti] = pinned
	}
	return out, nil
}

// Chat owns the ADK runners (one per agent) and the HTTP/SSE API.
type Chat struct {
	Agents   []AgentDef
	Sessions session.Service
	Clients  *Clients
	runners  map[string]*runner.Runner
	MaxTurns int
}

type toolBudgetKey struct{}

// withToolBudget starts a fresh per-invocation tool-call counter.
func withToolBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolBudgetKey{}, new(atomic.Int32))
}

func NewChat(m model.LLM, clients *Clients, agents []AgentDef, sessions session.Service) (*Chat, error) {
	c := &Chat{Agents: agents, Sessions: sessions, Clients: clients, runners: map[string]*runner.Runner{}, MaxTurns: 20}
	for _, def := range agents {
		def := def
		a, err := llmagent.New(llmagent.Config{
			Name: def.ID, Description: def.Description, Model: m, Instruction: def.Instruction,
			Toolsets: []tool.Toolset{&userToolset{c: clients, agentID: def.ID, allow: def.Tools}},
			// guardrail: cap tool calls per invocation (DESIGN §5). The counter travels in the
			// context given to run.Run (withToolBudget); a run started without one gets no tools.
			BeforeToolCallbacks: []llmagent.BeforeToolCallback{func(ctx agent.ToolContext, t tool.Tool, args map[string]any) (map[string]any, error) {
				n, ok := ctx.Value(toolBudgetKey{}).(*atomic.Int32)
				if !ok || int(n.Add(1)) > c.MaxTurns {
					return map[string]any{"status": "failed", "reason_code": "tool.call_limit"}, nil
				}
				return nil, nil
			}},
		})
		if err != nil {
			return nil, fmt.Errorf("agent %s: %w", def.ID, err)
		}
		r, err := runner.New(runner.Config{AppName: appName, Agent: a, SessionService: sessions})
		if err != nil {
			return nil, fmt.Errorf("runner %s: %w", def.ID, err)
		}
		c.runners[def.ID] = r
	}
	return c, nil
}

func (c *Chat) Routes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	mux.Handle("GET /v1/me", requireUser(http.HandlerFunc(c.me)))
	mux.Handle("GET /v1/agents", requireUser(http.HandlerFunc(c.listAgents)))
	mux.Handle("POST /v1/chats", requireUser(http.HandlerFunc(c.createChat)))
	mux.Handle("GET /v1/chats", requireUser(http.HandlerFunc(c.listChats)))
	mux.Handle("POST /v1/chats/{chat_id}/confirm", requireUser(http.HandlerFunc(c.confirm)))
	mux.Handle("GET /v1/documents/{doc_id}/url", requireUser(http.HandlerFunc(c.documentURL)))
	mux.Handle("GET /v1/chats/{chat_id}", requireUser(http.HandlerFunc(c.getChat)))
	mux.Handle("PATCH /v1/chats/{chat_id}", requireUser(http.HandlerFunc(c.renameChat)))
	mux.Handle("DELETE /v1/chats/{chat_id}", requireUser(http.HandlerFunc(c.deleteChat)))
	mux.Handle("POST /v1/chats/{chat_id}/messages", requireUser(http.HandlerFunc(c.postMessage)))
}

// renamer is implemented by PGSessions; the in-memory service (tests) is not.
type renamer interface {
	Rename(ctx context.Context, userID, chatID, title string) error
}

// Messages are append-only (chat.events, audited): the only mutable things
// about a chat are its title and its soft-deleted flag.
func (c *Chat) renameChat(w http.ResponseWriter, r *http.Request) {
	cl, _ := auth.ClaimsFrom(r.Context())
	var req struct {
		Title string `json:"title"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", err.Error())
		return
	}
	req.Title = strings.TrimSpace(req.Title)
	if n := utf8.RuneCountInString(req.Title); n == 0 || n > 120 {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "title must be 1..120 characters")
		return
	}
	rn, ok := c.Sessions.(renamer)
	if !ok {
		httpx.WriteProblem(w, r, http.StatusNotImplemented, "chat.rename_unsupported", "session store cannot rename")
		return
	}
	if err := rn.Rename(r.Context(), cl.Subject, r.PathValue("chat_id"), req.Title); err != nil {
		httpx.WriteProblem(w, r, http.StatusNotFound, "chat.not_found", "no such chat")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"chat_id": r.PathValue("chat_id"), "title": req.Title})
}

func (c *Chat) deleteChat(w http.ResponseWriter, r *http.Request) {
	cl, _ := auth.ClaimsFrom(r.Context())
	if err := c.Sessions.Delete(r.Context(), &session.DeleteRequest{AppName: appName, UserID: cl.Subject, SessionID: r.PathValue("chat_id")}); err != nil {
		httpx.WriteProblem(w, r, http.StatusNotFound, "chat.not_found", "no such chat")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *Chat) me(w http.ResponseWriter, r *http.Request) {
	cl, _ := auth.ClaimsFrom(r.Context())
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"sub": cl.Subject, "username": cl.Username, "tenant": cl.Tenant, "provider": cl.Provider})
}

func (c *Chat) listAgents(w http.ResponseWriter, r *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"agents": c.Agents})
}

var idRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func (c *Chat) createChat(w http.ResponseWriter, r *http.Request) {
	cl, _ := auth.ClaimsFrom(r.Context())
	var req struct {
		AgentID string `json:"agent_id"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil || !idRe.MatchString(req.AgentID) {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "agent_id required")
		return
	}
	if _, ok := c.runners[req.AgentID]; !ok {
		httpx.WriteProblem(w, r, http.StatusNotFound, "agent.unknown", "no such agent")
		return
	}
	resp, err := c.Sessions.Create(r.Context(), &session.CreateRequest{AppName: appName, UserID: cl.Subject, State: map[string]any{"agent_id": req.AgentID}})
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusInternalServerError, "internal.error", "could not create chat")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"chat_id": resp.Session.ID(), "agent_id": req.AgentID, "created_at": time.Now().UTC()})
}

func (c *Chat) listChats(w http.ResponseWriter, r *http.Request) {
	cl, _ := auth.ClaimsFrom(r.Context())
	resp, err := c.Sessions.List(r.Context(), &session.ListRequest{AppName: appName, UserID: cl.Subject})
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusInternalServerError, "internal.error", "could not list chats")
		return
	}
	chats := []map[string]any{}
	for i := len(resp.Sessions) - 1; i >= 0; i-- { // most recent first
		s := resp.Sessions[i]
		agentID, _ := s.State().Get("agent_id")
		title := ""
		if v, err := s.State().Get(StateKeyTitle); err == nil {
			title, _ = v.(string)
		}
		for ev := range s.Events().All() {
			if title != "" {
				break
			}
			if ev.Author == "user" && ev.Content != nil {
				for _, p := range ev.Content.Parts {
					if p != nil && p.Text != "" {
						title = p.Text
						break
					}
				}
				break
			}
		}
		chats = append(chats, map[string]any{"chat_id": s.ID(), "agent_id": agentID, "title": title, "updated_at": s.LastUpdateTime()})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"chats": chats})
}

// documentURL proxies to gateway, which runs authz /v1/check and presigns.
func (c *Chat) documentURL(w http.ResponseWriter, r *http.Request) {
	if c.Clients == nil {
		httpx.WriteProblem(w, r, http.StatusNotImplemented, "documents.storage_unconfigured", "no gateway client")
		return
	}
	status, body, err := c.Clients.DocumentURL(r.Context(), auth.TokenFrom(r.Context()), r.PathValue("doc_id"))
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusBadGateway, "upstream.gateway_unavailable", "gateway unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// confirm forwards the user's decision on a pending high-risk call to
// gateway, which owns the nonce. The LLM is not in this path at all.
// ponytail: returns the tool result as JSON; narrating it back through the
// agent is a follow-up turn, not an SSE continuation (docs/02-api §6 differs).
func (c *Chat) confirm(w http.ResponseWriter, r *http.Request) {
	s, agentID, err := c.load(r)
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusNotFound, "chat.not_found", "no such chat")
		return
	}
	var req struct {
		Nonce         string `json:"nonce"`
		Decision      string `json:"decision"`
		Tool          string `json:"tool"`
		Justification string `json:"justification,omitempty"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil || req.Nonce == "" || !idRe.MatchString(req.Tool) || (req.Decision != "approve" && req.Decision != "reject") {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "nonce, decision (approve|reject) and tool required")
		return
	}
	status, body, err := c.Clients.Confirm(r.Context(), auth.TokenFrom(r.Context()), agentID, s.ID(), req.Tool,
		map[string]any{"nonce": req.Nonce, "decision": req.Decision, "justification": req.Justification})
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusBadGateway, "upstream.gateway_unavailable", "gateway unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// load fetches the chat; the session service is keyed by user, so another
// user's chat id is simply not found (no existence leak).
func (c *Chat) load(r *http.Request) (session.Session, string, error) {
	cl, _ := auth.ClaimsFrom(r.Context())
	resp, err := c.Sessions.Get(r.Context(), &session.GetRequest{AppName: appName, UserID: cl.Subject, SessionID: r.PathValue("chat_id")})
	if err != nil {
		return nil, "", err
	}
	agentID, _ := resp.Session.State().Get("agent_id")
	id, _ := agentID.(string)
	return resp.Session, id, nil
}

func (c *Chat) getChat(w http.ResponseWriter, r *http.Request) {
	s, agentID, err := c.load(r)
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusNotFound, "chat.not_found", "no such chat")
		return
	}
	var msgs []map[string]any
	for ev := range s.Events().All() {
		if m := messageOf(ev); m != nil {
			msgs = append(msgs, m)
		}
	}
	if msgs == nil {
		msgs = []map[string]any{}
	}
	title := ""
	if v, err := s.State().Get(StateKeyTitle); err == nil {
		title, _ = v.(string)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"chat_id": s.ID(), "agent_id": agentID, "title": title, "messages": msgs})
}

func messageOf(ev *session.Event) map[string]any {
	if ev.Content == nil {
		return nil
	}
	m := map[string]any{"id": ev.ID, "author": ev.Author, "at": ev.Timestamp}
	var text strings.Builder
	var calls, results []map[string]any
	for _, p := range ev.Content.Parts {
		switch {
		case p == nil:
		case p.Text != "":
			text.WriteString(p.Text)
		case p.FunctionCall != nil:
			calls = append(calls, map[string]any{"tool_call_id": callID(p.FunctionCall.ID, p.FunctionCall.Name), "tool": p.FunctionCall.Name})
		case p.FunctionResponse != nil:
			results = append(results, toolResult(p.FunctionResponse))
		}
	}
	m["text"], m["tool_calls"], m["tool_results"] = text.String(), calls, results
	return m
}

func (c *Chat) postMessage(w http.ResponseWriter, r *http.Request) {
	cl, _ := auth.ClaimsFrom(r.Context())
	s, agentID, err := c.load(r)
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusNotFound, "chat.not_found", "no such chat")
		return
	}
	run, ok := c.runners[agentID]
	if !ok {
		httpx.WriteProblem(w, r, http.StatusConflict, "agent.unknown", "chat's agent is no longer available")
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil || strings.TrimSpace(req.Text) == "" || len(req.Text) > 8000 {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "text required (≤ 8000 chars)")
		return
	}

	// One trace per user turn; Langfuse groups turns by session.id = chat_id (docs/06).
	ctx, span := otelx.Tracer().Start(r.Context(), "chat turn", oteltrace.WithAttributes(
		attribute.String("langfuse.session.id", s.ID()),
		attribute.String("langfuse.user.id", cl.Subject),
		attribute.String("langfuse.trace.name", "chat turn"),
		attribute.StringSlice("langfuse.trace.tags", []string{"agent:" + agentID, "env:" + envName()}),
		attribute.String("agent.id", agentID),
		attribute.String("request.id", httpx.RequestIDFrom(r.Context())),
	))
	defer span.End()
	if captureContent() {
		span.SetAttributes(attribute.String("langfuse.trace.input", req.Text), attribute.String("langfuse.observation.input", req.Text))
	}

	sse := newSSE(w)
	if sse == nil {
		httpx.WriteProblem(w, r, http.StatusInternalServerError, "internal.error", "streaming unsupported")
		return
	}
	messageID := httpx.NewUUID()
	sse.send("message.start", map[string]any{"message_id": messageID, "trace_id": nvl(otelx.TraceID(ctx), httpx.RequestIDFrom(ctx))})

	var usageIn, usageOut int32
	finish := "stop"
	var output strings.Builder
	metrics := map[string]bool{} // metrics that returned ok in this turn
	streamed := false            // text of the current model call already went out as fragments
	for ev, err := range run.Run(withToolBudget(ctx), cl.Subject, s.ID(), genai.NewContentFromText(req.Text, genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeSSE}) {
		if err != nil {
			finish = "error"
			span.RecordError(err)
			span.SetStatus(codes.Error, "agent failed")
			slog.ErrorContext(ctx, "agent failed", "err", err, "chat_id", s.ID(), "request_id", httpx.RequestIDFrom(ctx))
			sse.send("error", httpx.Problem{Type: "https://agent-platform/problems/agent.failed", Title: "Agent failed", Status: 500,
				ReasonCode: "agent.failed", Detail: publicError(err), RequestID: httpx.RequestIDFrom(r.Context())})
			break
		}
		if ev.UsageMetadata != nil {
			usageIn += ev.UsageMetadata.PromptTokenCount
			usageOut += ev.UsageMetadata.CandidatesTokenCount
		}
		if ev.ErrorCode != "" {
			finish = "error"
			sse.send("error", map[string]any{"reason_code": "model." + ev.ErrorCode, "detail": ev.ErrorMessage})
			continue
		}
		if ev.Content == nil || ev.Author == "user" {
			continue
		}
		// streaming (#4): text arrives as partial events and once more, whole, in the
		// final event of the same model call — forward the fragments, not the repeat
		if ev.Partial {
			for _, p := range ev.Content.Parts {
				if p != nil && p.Text != "" {
					streamed = true
					sse.send("message.delta", map[string]any{"message_id": messageID, "text": p.Text})
				}
			}
			continue
		}
		repeat := streamed
		streamed = false
		for _, p := range ev.Content.Parts {
			switch {
			case p == nil:
			case p.Text != "":
				output.WriteString(p.Text)
				if !repeat {
					sse.send("message.delta", map[string]any{"message_id": messageID, "text": p.Text})
				}
			case p.FunctionCall != nil:
				sse.send("tool.call", map[string]any{"tool_call_id": callID(p.FunctionCall.ID, p.FunctionCall.Name), "tool": p.FunctionCall.Name,
					"summary": "呼叫 " + p.FunctionCall.Name}) // never the full args (docs/02-api §7)
			case p.FunctionResponse != nil:
				if st, _ := p.FunctionResponse.Response["status"].(string); st == "confirmation_required" {
					r := p.FunctionResponse.Response
					sse.send("confirmation.required", map[string]any{"nonce": r["nonce"], "approval_id": r["approval_id"], "tool": p.FunctionResponse.Name,
						"args": r["args"], "summary": r["summary"], "expires_at": r["expires_at"]})
					continue
				}
				sse.send("tool.result", toolResult(p.FunctionResponse))
				if res, _ := p.FunctionResponse.Response["result"].(map[string]any); p.FunctionResponse.Name == "run_metric" && p.FunctionResponse.Response["status"] == "ok" {
					if id, _ := res["metric"].(string); id != "" {
						metrics[id] = true
					}
				}
				for _, c := range citations(p.FunctionResponse) {
					sse.send("citation", c)
				}
			}
		}
	}
	span.SetAttributes(attribute.Int("usage.input_tokens", int(usageIn)), attribute.Int("usage.output_tokens", int(usageOut)), attribute.String("finish_reason", finish))
	if captureContent() {
		span.SetAttributes(attribute.String("langfuse.trace.output", output.String()), attribute.String("langfuse.observation.output", output.String()))
	}
	for id := range metrics { // the question that a metric answered becomes a candidate example for it
		go c.Clients.SuggestExample(context.WithoutCancel(ctx), auth.TokenFrom(ctx), id, req.Text)
	}
	sse.send("message.done", map[string]any{"message_id": messageID, "finish_reason": finish,
		"usage": map[string]any{"input_tokens": usageIn, "output_tokens": usageOut}})
}

func envName() string {
	if e := os.Getenv("ENV"); e != "" {
		return e
	}
	return "local"
}

// captureContent gates prompt/response text in traces (docs/06 §7: off in prod unless approved).
func captureContent() bool { return os.Getenv("OTEL_CAPTURE_CONTENT") == "true" }

func toolResult(fr *genai.FunctionResponse) map[string]any {
	out := map[string]any{"tool_call_id": callID(fr.ID, fr.Name), "tool": fr.Name, "status": "ok"}
	if s, ok := fr.Response["status"].(string); ok && s != "" {
		out["status"] = s
	}
	for _, k := range []string{"reason_code", "truncated", "resource_ids"} {
		if v, ok := fr.Response[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// citations extracts unique source documents from a search_docs result so
// the UI can show them; the URL is fetched on click (docs/02-api §7).
func citations(fr *genai.FunctionResponse) []map[string]any {
	if fr.Name != "search_docs" && fr.Name != "search_evidence" { // both return the same hit shape
		return nil
	}
	rows, _ := fr.Response["result"].([]any)
	seen := map[string]bool{}
	var out []map[string]any
	for _, r := range rows {
		m, _ := r.(map[string]any)
		id, _ := m["doc_id"].(string)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, map[string]any{"doc_id": id, "title": m["title"], "seq": m["seq"], "classification": m["classification"]})
	}
	return out
}

func callID(id, name string) string {
	if id != "" {
		return id
	}
	return "call_" + name
}

// publicError strips anything that could leak internals from errors shown to
// the browser; the full error is in logs under the request id.
func publicError(err error) string {
	s := err.Error()
	if len(s) > 200 {
		s = s[:200]
	}
	if strings.Contains(s, "status 4") || strings.Contains(s, "allowed tools") || strings.Contains(s, "tool definitions") {
		return "無法取得工具或權限資訊，請稍後再試"
	}
	if errors.Is(err, errNoSession) {
		return "session expired"
	}
	return "agent error"
}

// --- SSE writer (docs/02-api.md §7) ---

type sseWriter struct {
	w  http.ResponseWriter
	f  http.Flusher
	id int
}

func newSSE(w http.ResponseWriter) *sseWriter {
	f, ok := w.(http.Flusher)
	if !ok {
		return nil
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	f.Flush()
	return &sseWriter{w: w, f: f}
}

func (s *sseWriter) send(event string, data any) {
	s.id++
	b, _ := json.Marshal(data)
	fmt.Fprintf(s.w, "id: %d\nevent: %s\ndata: %s\n\n", s.id, event, b)
	s.f.Flush()
}
