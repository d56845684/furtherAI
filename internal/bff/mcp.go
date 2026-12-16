package bff

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
)

// MCP: a stateless Streamable-HTTP server at POST /mcp (JSON-RPC 2.0, JSON
// responses, no SSE). Clients authenticate with an API key or a session; every
// tool call then goes through the same gateway/authz path as the chat UI, so a
// Claude Code / Cursor session gets exactly the user's own permissions and the
// same audit trail (agent_id = "mcp"). ask_agent runs one agent turn.
// ponytail: initialize / tools.list / tools.call / ping only; no resources,
// prompts, sessions or notifications — add when a client needs them.

const mcpProtocol = "2025-06-18"

type MCP struct {
	Chat *Chat
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (m *MCP) Routes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	mux.Handle("POST /mcp", requireUser(http.HandlerFunc(m.handle)))
	mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusMethodNotAllowed) }) // no server-initiated stream
	mux.HandleFunc("DELETE /mcp", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })     // stateless: nothing to end
}

func (m *MCP) handle(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "unreadable body")
		return
	}
	var batch []rpcReq
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &batch); err != nil {
			httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "bad json-rpc batch")
			return
		}
	} else {
		var one rpcReq
		if err := json.Unmarshal(raw, &one); err != nil {
			httpx.WriteProblem(w, r, http.StatusBadRequest, "validation.invalid_params", "bad json-rpc")
			return
		}
		batch = []rpcReq{one}
	}
	var out []map[string]any
	for _, req := range batch {
		if len(req.ID) == 0 { // notification
			continue
		}
		res, rerr := m.dispatch(r, req)
		msg := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if rerr != nil {
			msg["error"] = rerr
		} else {
			msg["result"] = res
		}
		out = append(out, msg)
	}
	w.Header().Set("MCP-Protocol-Version", mcpProtocol)
	if len(out) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if len(batch) == 1 {
		httpx.WriteJSON(w, 200, out[0])
		return
	}
	httpx.WriteJSON(w, 200, out)
}

func (m *MCP) dispatch(r *http.Request, req rpcReq) (any, *rpcErr) {
	ctx := r.Context()
	token := auth.TokenFrom(ctx)
	switch req.Method {
	case "initialize":
		return map[string]any{
			"protocolVersion": mcpProtocol,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "agent-platform", "version": "1"},
			"instructions":    "工具結果只包含呼叫者有權限的資料。高風險工具（如 refund_order）會回 confirmation_required，必須由使用者在平台網頁按下確認，這裡無法代為確認。",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		tools, err := m.tools(ctx, token)
		if err != nil {
			return nil, &rpcErr{-32603, err.Error()}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var p struct {
			Name string         `json:"name"`
			Args map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return nil, &rpcErr{-32602, "name and arguments required"}
		}
		if p.Args == nil {
			p.Args = map[string]any{}
		}
		if p.Name == "ask_agent" {
			return m.askAgent(ctx, p.Args)
		}
		if at, err := m.Chat.Clients.AgentTools(ctx, token); err == nil && !strings.Contains(p.Name, "@") {
			for _, t := range at["mcp"] { // the version pinned for MCP in the admin UI, unless the caller names one
				if t.Tool == p.Name && t.Version != "" {
					p.Name += "@" + t.Version
				}
			}
		}
		res, err := m.Chat.Clients.Invoke(ctx, token, "mcp", "", p.Name, p.Args)
		if err != nil {
			return nil, &rpcErr{-32603, "gateway unavailable"}
		}
		st, _ := res["status"].(string)
		body, _ := json.MarshalIndent(res, "", " ")
		return map[string]any{"content": []map[string]any{{"type": "text", "text": string(body)}}, "isError": st == "denied" || st == "failed"}, nil
	default:
		return nil, &rpcErr{-32601, "method not found: " + req.Method}
	}
}

// tools = the user's allowed platform tools (same intersection as the chat
// toolset, minus the agent allow-list) + ask_agent.
func (m *MCP) tools(ctx context.Context, token string) ([]map[string]any, error) {
	defs, err := m.Chat.Clients.ToolDefs(ctx, token)
	if err != nil {
		return nil, err
	}
	allowed, err := m.Chat.Clients.AllowedTools(ctx, token)
	if err != nil {
		return nil, err
	}
	at, err := m.Chat.Clients.AgentTools(ctx, token)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, d := range defs {
		if !slices.ContainsFunc(at["mcp"], func(t AgentTool) bool { return t.Tool == d.Name }) {
			continue // not offered over MCP (admin UI → 工具); authz would deny the call anyway
		}
		for _, a := range allowed {
			if a == d.Name {
				out = append(out, map[string]any{"name": d.Name, "description": d.Description, "inputSchema": d.InputSchema})
			}
		}
	}
	var ids []string
	agents, err := m.Chat.agentDefs(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range agents {
		ids = append(ids, a.ID)
	}
	out = append(out, map[string]any{
		"name":        "ask_agent",
		"description": "用平台的 Agent 回答一個問題（它會自己檢索文件或查資料，只用呼叫者有權限的來源），回傳答案與引用來源。agent_id：" + strings.Join(ids, " | "),
		"inputSchema": map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"agent_id": map[string]any{"type": "string", "enum": ids},
				"text":     map[string]any{"type": "string", "maxLength": 8000},
				"chat_id":  map[string]any{"type": "string", "description": "續接既有對話；省略則開新對話"},
			},
			"required": []string{"agent_id", "text"},
		},
	})
	return out, nil
}

func (m *MCP) askAgent(ctx context.Context, args map[string]any) (any, *rpcErr) {
	cl, _ := auth.ClaimsFrom(ctx)
	agentID, _ := args["agent_id"].(string)
	text, _ := args["text"].(string)
	chatID, _ := args["chat_id"].(string)
	run, ok := m.Chat.runnerFor(ctx, agentID)
	if !ok || strings.TrimSpace(text) == "" {
		return nil, &rpcErr{-32602, "agent_id and text required"}
	}
	var sess session.Session
	if chatID != "" {
		resp, err := m.Chat.Sessions.Get(ctx, &session.GetRequest{AppName: appName, UserID: cl.Subject, SessionID: chatID})
		if err != nil {
			return nil, &rpcErr{-32602, "no such chat"}
		}
		sess = resp.Session
	} else {
		title := text
		if r := []rune(title); len(r) > 40 {
			title = string(r[:40])
		}
		resp, err := m.Chat.Sessions.Create(ctx, &session.CreateRequest{AppName: appName, UserID: cl.Subject, State: map[string]any{"agent_id": agentID, StateKeyTitle: "MCP · " + title}})
		if err != nil {
			return nil, &rpcErr{-32603, "could not create chat"}
		}
		sess = resp.Session
	}
	var answer strings.Builder
	var cites []map[string]any
	var tools []map[string]any
	var confirm map[string]any
	for ev, err := range run.Run(withToolBudget(ctx), cl.Subject, sess.ID(), genai.NewContentFromText(text, genai.RoleUser), agent.RunConfig{StreamingMode: agent.StreamingModeNone}) {
		if err != nil {
			return nil, &rpcErr{-32603, "agent failed: " + publicError(err)}
		}
		if ev.Content == nil || ev.Author == "user" {
			continue
		}
		for _, p := range ev.Content.Parts {
			switch {
			case p == nil:
			case p.Text != "":
				answer.WriteString(p.Text)
			case p.FunctionResponse != nil:
				if st, _ := p.FunctionResponse.Response["status"].(string); st == "confirmation_required" {
					r := p.FunctionResponse.Response
					confirm = map[string]any{"tool": p.FunctionResponse.Name, "summary": r["summary"], "expires_at": r["expires_at"], "chat_id": sess.ID()}
					continue
				}
				tools = append(tools, toolResult(p.FunctionResponse))
				cites = append(cites, citations(p.FunctionResponse)...)
			}
		}
	}
	content := []map[string]any{{"type": "text", "text": answer.String()}}
	if len(cites) > 0 {
		var b strings.Builder
		b.WriteString("來源：")
		for i, c := range cites {
			if i > 0 {
				b.WriteString("；")
			}
			fmt.Fprintf(&b, "%v (doc_id %v)", c["title"], c["doc_id"])
		}
		content = append(content, map[string]any{"type": "text", "text": b.String()})
	}
	if confirm != nil {
		content = append(content, map[string]any{"type": "text", "text": fmt.Sprintf("需要使用者在平台網頁確認：%v（對話 %v）", confirm["summary"], confirm["chat_id"])})
	}
	return map[string]any{"content": content, "structuredContent": map[string]any{"chat_id": sess.ID(), "answer": answer.String(), "citations": cites, "tools": tools, "confirmation": confirm}}, nil
}
