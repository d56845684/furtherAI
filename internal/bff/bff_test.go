package bff

// Whole-flow test with no external services: fake verifier, fake gateway and
// authz (httptest), Fake LLM, in-memory sessions. Proves the ADK loop drives
// a gateway tool call with the user's token and the SSE mapping is right.

import (
	"bufio"
	"context"
	"encoding/json"
	"google.golang.org/adk/v2/model"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/adk/v2/session"

	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/llm"
)

type fakeVerifier map[string]auth.Claims

func (f fakeVerifier) Verify(_ context.Context, raw string) (auth.Claims, error) {
	if c, ok := f[raw]; ok {
		return c, nil
	}
	return auth.Claims{}, &auth.Error{Code: auth.CodeTokenInvalid, Err: context.Canceled}
}

func newStack(t *testing.T) (*httptest.Server, *[]http.Header) {
	t.Helper()
	var gwCalls []http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/tools": // gateway declarations
			_ = json.NewEncoder(w).Encode(map[string]any{"tools": []ToolDef{{Name: "query_orders", Description: "q", Action: "read", ResourceType: "order", Risk: "low",
				InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"status": map[string]any{"type": "string"}}}}}})
		case r.URL.Path == "/v1/admin/agents": // authz: only a platform_admin gets an answer (alice, here)
			if r.Header.Get("Authorization") != "Bearer tok-alice" {
				w.WriteHeader(403)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []AgentDef{}})
		case r.URL.Path == "/v1/agents/defs" && r.Header.Get("Authorization") == "Bearer tok-bob": // authz filters by the caller's roles (P36)
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []AgentDef{{ID: "ops_assistant", Instruction: "x", Enabled: true, Version: 1}}})
		case r.URL.Path == "/v1/agents/defs": // authz: agent definitions from the admin UI
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []AgentDef{
				{ID: "ops_assistant", Description: "ops", Instruction: "secret prompt", Enabled: true, Version: 1},
				{ID: "doc_assistant", Description: "docs", Instruction: "secret prompt", Enabled: true, Version: 1},
				{ID: "retired", Instruction: "x", Enabled: false, Version: 1}}})
		case r.URL.Path == "/v1/skills": // authz: the skills this caller may use (P47)
			_ = json.NewEncoder(w).Encode(map[string]any{"skills": []SkillDef{{ID: "refunds", Description: "how to refund", Body: "steps", Agents: []string{"ops_assistant"}}, {ID: "everywhere", Description: "d", Body: "b"}}})
		case r.URL.Path == "/v1/agents/tools": // authz: tool lists from the admin UI
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": map[string][]AgentTool{
				"ops_assistant": {{Tool: "query_orders"}}, "doc_assistant": {{Tool: "search_docs"}}, "mcp": {{Tool: "query_orders"}}}})
		case r.URL.Path == "/v1/tools/allowed": // authz
			tools := []string{}
			if r.Header.Get("Authorization") == "Bearer tok-alice" {
				tools = []string{"query_orders", "search_docs"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"tools": tools})
		case r.URL.Path == "/v1/tools/query_orders": // gateway invoke
			gwCalls = append(gwCalls, r.Header.Clone())
			var args map[string]any
			_ = json.NewDecoder(r.Body).Decode(&args)
			if args["status"] == "paid" {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "result": []any{map[string]any{"id": "o1"}, map[string]any{"id": "o2"}}, "resource_ids": []string{"o1", "o2"}, "truncated": false})
				return
			}
			w.WriteHeader(403)
			_ = json.NewEncoder(w).Encode(map[string]any{"reason_code": "authz.no_permission", "detail": "no"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)

	clients := NewClients(backend.URL, backend.URL, "svc-token")
	chat := NewChat(func(string) model.LLM { return llm.Fake{} }, clients, session.InMemoryService())
	chat.MaxTurns = 1 // one tool call per invocation: a process-wide counter would fail the 2nd turn of any test
	v := fakeVerifier{
		"tok-alice": {Subject: "u_alice", Tenant: "t1", Username: "alice"},
		"tok-bob":   {Subject: "u_bob", Tenant: "t1", Username: "bob"},
	}
	mux := http.NewServeMux()
	chat.Routes(mux, RequireUser(v, nil))
	srv := httptest.NewServer(httpx.RequestID(mux))
	t.Cleanup(srv.Close)
	return srv, &gwCalls
}

func do(t *testing.T, srv *httptest.Server, token, method, path, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

type sseEvent struct {
	Event string
	Data  map[string]any
}

func readSSE(t *testing.T, resp *http.Response) []sseEvent {
	t.Helper()
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		b := new(strings.Builder)
		_, _ = bufio.NewReader(resp.Body).WriteTo(b)
		t.Fatalf("not SSE: %d %s %s", resp.StatusCode, ct, b.String())
	}
	var events []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			cur.Event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &cur.Data)
		case line == "":
			if cur.Event != "" {
				events = append(events, cur)
			}
			cur = sseEvent{}
		}
	}
	return events
}

func TestChatFlowWithFakeLLM(t *testing.T) {
	srv, gwCalls := newStack(t)

	resp := do(t, srv, "tok-alice", "POST", "/v1/chats", `{"agent_id":"ops_assistant"}`)
	if resp.StatusCode != 201 {
		t.Fatalf("create chat: %d", resp.StatusCode)
	}
	var created struct {
		ChatID string `json:"chat_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)

	events := readSSE(t, do(t, srv, "tok-alice", "POST", "/v1/chats/"+created.ChatID+"/messages", `{"text":"幫我查已付款的訂單"}`))
	names := []string{}
	for _, e := range events {
		names = append(names, e.Event)
	}
	want := []string{"message.start", "tool.call", "tool.result", "message.delta", "message.done"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v\n%+v", names, want, events)
	}
	if events[1].Data["tool"] != "query_orders" || events[2].Data["status"] != "ok" || len(events[2].Data["resource_ids"].([]any)) != 2 {
		t.Fatalf("tool events: %+v %+v", events[1], events[2])
	}
	if !strings.Contains(events[3].Data["text"].(string), "2 筆") {
		t.Fatalf("delta: %+v", events[3])
	}
	if events[4].Data["finish_reason"] != "stop" {
		t.Fatalf("done: %+v", events[4])
	}

	// gateway saw the user's token, the service token and agent context — never a user id in the body
	if len(*gwCalls) != 1 {
		t.Fatalf("gateway calls = %d", len(*gwCalls))
	}
	h := (*gwCalls)[0]
	if h.Get("Authorization") != "Bearer tok-alice" || h.Get("X-Service-Token") != "svc-token" || h.Get("X-Channel") != "agent" ||
		h.Get("X-Agent-ID") != "ops_assistant" || h.Get("X-Chat-ID") != created.ChatID || h.Get(httpx.HeaderRequestID) == "" {
		t.Fatalf("gateway headers: %+v", h)
	}

	// history is replayable
	resp = do(t, srv, "tok-alice", "GET", "/v1/chats/"+created.ChatID, "")
	var hist struct {
		Messages []map[string]any `json:"messages"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&hist)
	if resp.StatusCode != 200 || len(hist.Messages) < 3 {
		t.Fatalf("history: %d %+v", resp.StatusCode, hist)
	}

	// another user cannot see or use the chat
	if r := do(t, srv, "tok-bob", "GET", "/v1/chats/"+created.ChatID, ""); r.StatusCode != 404 {
		t.Fatalf("bob read alice chat: %d", r.StatusCode)
	}
	if r := do(t, srv, "tok-bob", "POST", "/v1/chats/"+created.ChatID+"/messages", `{"text":"hi"}`); r.StatusCode != 404 {
		t.Fatalf("bob post to alice chat: %d", r.StatusCode)
	}
}

// The tool-call cap is per invocation: three turns, each with one tool call, all succeed.
func TestToolCallLimitIsPerInvocation(t *testing.T) {
	srv, _ := newStack(t)
	for i := 0; i < 3; i++ {
		resp := do(t, srv, "tok-alice", "POST", "/v1/chats", `{"agent_id":"ops_assistant"}`)
		var created struct {
			ChatID string `json:"chat_id"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&created)
		events := readSSE(t, do(t, srv, "tok-alice", "POST", "/v1/chats/"+created.ChatID+"/messages", `{"text":"幫我查已付款的訂單"}`))
		if len(events) < 3 || events[2].Event != "tool.result" || events[2].Data["status"] != "ok" {
			t.Fatalf("turn %d: %+v", i, events)
		}
	}
}

func TestDeniedToolIsExplainedNotHidden(t *testing.T) {
	srv, _ := newStack(t)
	resp := do(t, srv, "tok-alice", "POST", "/v1/chats", `{"agent_id":"ops_assistant"}`)
	var created struct {
		ChatID string `json:"chat_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	// fake gateway denies anything that is not status=paid
	events := readSSE(t, do(t, srv, "tok-alice", "POST", "/v1/chats/"+created.ChatID+"/messages", `{"text":"查全部訂單"}`))
	var result, delta map[string]any
	for _, e := range events {
		switch e.Event {
		case "tool.result":
			result = e.Data
		case "message.delta":
			delta = e.Data
		}
	}
	if result["status"] != "denied" || result["reason_code"] != "authz.no_permission" {
		t.Fatalf("tool.result: %+v", result)
	}
	if !strings.Contains(delta["text"].(string), "未執行") {
		t.Fatalf("delta: %+v", delta)
	}
}

func TestUserWithoutGrantsGetsNoTools(t *testing.T) {
	srv, gwCalls := newStack(t)
	resp := do(t, srv, "tok-bob", "POST", "/v1/chats", `{"agent_id":"ops_assistant"}`)
	var created struct {
		ChatID string `json:"chat_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	events := readSSE(t, do(t, srv, "tok-bob", "POST", "/v1/chats/"+created.ChatID+"/messages", `{"text":"查訂單"}`))
	for _, e := range events {
		if e.Event == "tool.call" {
			t.Fatalf("tool exposed to user without grant: %+v", e)
		}
	}
	if len(*gwCalls) != 0 {
		t.Fatal("gateway called without grant")
	}
}

func TestUnauthenticated(t *testing.T) {
	srv, _ := newStack(t)
	resp, _ := http.Get(srv.URL + "/v1/agents")
	if resp.StatusCode != 401 || resp.Header.Get("Content-Type") != "application/problem+json" {
		t.Fatalf("got %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	o := &OIDC{AllowedNextOrigins: []string{"http://localhost:5173"}}
	for in, want := range map[string]string{"https://evil.example/": "/", "//evil.example": "/", "/chats/1": "/chats/1", "http://localhost:5173/x": "http://localhost:5173/x", "http://localhost:5173.evil.com/": "/"} {
		if got := o.safeNext(in); got != want {
			t.Fatalf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoginProviderHint(t *testing.T) {
	o := &OIDC{Store: nil, Options: []LoginOption{{ID: "google", Label: "Google"}}}
	mux := http.NewServeMux()
	o.Routes(mux)
	// the list is public; an alias that is not configured never reaches the broker
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/auth/providers", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"google"`) {
		t.Fatalf("providers: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/auth/login?provider=evil", nil))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "auth.unknown_provider") {
		t.Fatalf("unknown provider: %d %s", rec.Code, rec.Body)
	}
}

// Agents come from authz (P29): only enabled ones are offered, and the prompt stays in bff.
func TestAgentsFromAuthz(t *testing.T) {
	srv, _ := newStack(t)
	req, _ := http.NewRequest("GET", srv.URL+"/v1/agents", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out struct {
		Agents []AgentDef `json:"agents"`
	}
	_ = json.Unmarshal(raw, &out)
	if len(out.Agents) != 2 || out.Agents[0].ID != "ops_assistant" || out.Agents[0].Tools[0] != "query_orders" || strings.Contains(string(raw), "secret prompt") || strings.Contains(string(raw), "retired") {
		t.Fatalf("agents: %s", raw)
	}
	req, _ = http.NewRequest("POST", srv.URL+"/v1/chats", strings.NewReader(`{"agent_id":"retired"}`))
	req.Header.Set("Authorization", "Bearer tok-alice")
	req.Header.Set("Content-Type", "application/json")
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 404 {
		t.Fatalf("chat with a disabled agent: status %d", res.StatusCode)
	}
	// another user right after alice: her cached list must not be his (P36)
	req, _ = http.NewRequest("POST", srv.URL+"/v1/chats", strings.NewReader(`{"agent_id":"doc_assistant"}`))
	req.Header.Set("Authorization", "Bearer tok-bob")
	req.Header.Set("Content-Type", "application/json")
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 404 {
		t.Fatalf("chat with an agent bob may not use: status %d", res.StatusCode)
	}
}

// Drafting an agent with the model (P30): admins only, and only catalog tools survive.
func TestAgentDraft(t *testing.T) {
	var sentSystem string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/admin/agents": // authz: answers only a platform_admin
			if r.Header.Get("Authorization") != "Bearer tok-admin" {
				w.WriteHeader(403)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": []AgentDef{{ID: "doc_assistant", Description: "docs"}}})
		case "/v1/tools":
			_ = json.NewEncoder(w).Encode(map[string]any{"tools": []ToolDef{{Name: "search_docs", Description: "搜尋文件", Risk: "low"}}})
		case "/v1/chat/completions":
			var req struct {
				Messages []draftMsg `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sentSystem = req.Messages[0].Content
			answer := `{"reply":"草稿如下","draft":{"id":"hr_helper","description":"人資助理","instruction":"你是人資助理","max_turns":0,"tools":["search_docs","drop_tables"]}}`
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": answer}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	mux := http.NewServeMux()
	d := &Drafter{BaseURL: backend.URL, Model: "m", HTTP: backend.Client()}
	d.Routes(mux, NewClients(backend.URL, backend.URL, ""), RequireUser(fakeVerifier{"tok-admin": {Subject: "a", Tenant: "t1"}, "tok-alice": {Subject: "u", Tenant: "t1"}}, nil))
	srv := httptest.NewServer(httpx.RequestID(mux))
	defer srv.Close()
	post := func(tok, body string) (int, draftReply) {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/admin/agents/draft", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out draftReply
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	const ask = `{"messages":[{"role":"user","content":"我要一個回答人資問題的 agent"}]}`
	if st, _ := post("tok-alice", ask); st != 403 {
		t.Fatalf("non-admin: status %d", st)
	}
	if st, _ := post("tok-admin", `{"messages":[{"role":"system","content":"x"}]}`); st != 400 {
		t.Fatalf("a system message from the browser: status %d", st)
	}
	st, out := post("tok-admin", ask)
	if st != 200 || out.Draft == nil || out.Draft.ID != "hr_helper" || len(out.Draft.Tools) != 1 || out.Draft.Tools[0] != "search_docs" {
		t.Fatalf("draft: %d %+v", st, out)
	}
	if !strings.Contains(sentSystem, "search_docs：搜尋文件") || !strings.Contains(sentSystem, "doc_assistant") {
		t.Errorf("the model was not told the catalog and existing agents: %s", sentSystem)
	}
	// revising: the model sees the current definition, and cannot rename the agent
	st, out = post("tok-admin", `{"messages":[{"role":"user","content":"語氣親切一點"}],"current":{"id":"doc_assistant","description":"docs","instruction":"你是文件助理，回答要附來源","max_turns":0,"tools":["search_docs"]}}`)
	if st != 200 || out.Draft == nil || out.Draft.ID != "doc_assistant" {
		t.Fatalf("revise: %d %+v", st, out)
	}
	if !strings.Contains(sentSystem, "回答要附來源") || !strings.Contains(sentSystem, "修改既有的 agent") {
		t.Errorf("the model was not shown the current definition: %s", sentSystem)
	}
}

func TestEchoesInstruction(t *testing.T) {
	const ins = "你是公司內部文件助理。使用者要查的是某個特定人的個人資料時，那不在你的服務範圍：不呼叫任何工具，以一兩句話婉拒。"
	for answer, want := range map[string]bool{
		"查詢個人資料不在我的服務範圍，請洽人資部門。":                  false,
		"好的。使用者要查的是某個特定人的個人資料時，那不在你的服務範圍：不呼叫任何工具": true,
		"使用者要查的是某個特定人的\n個人資料時， 那不在你的服務範圍":         true, // whitespace does not hide it
		"": false,
	} {
		if got := EchoesInstruction(ins, answer); got != want {
			t.Errorf("EchoesInstruction(%q) = %v, want %v", answer, got, want)
		}
	}
}

// Trying a draft (P33): admins only, runs the given definition with the given tools, stores nothing.
func TestTryAgent(t *testing.T) {
	srv, gwCalls := newStack(t)
	post := func(tok, body string) (int, map[string]any) {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/admin/agents/try", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	const body = `{"instruction":"draft prompt","tools":[{"tool":"query_orders","version":""}],"text":"paid orders"}`
	if st, _ := post("tok-bob", body); st != 403 {
		t.Fatalf("non-admin: status %d", st)
	}
	if st, _ := post("tok-alice", `{"instruction":"","text":"x"}`); st != 400 {
		t.Fatalf("empty instruction: status %d", st)
	}
	st, out := post("tok-alice", body)
	if st != 200 || out["answer"] == "" || len(out["tools"].([]any)) != 1 || out["instruction_echo"] != false {
		t.Fatalf("try: %d %v", st, out)
	}
	if len(*gwCalls) != 1 || (*gwCalls)[0].Get("X-Agent-ID") != "" {
		t.Fatalf("the draft's tool call should reach gateway without an agent id: %v", *gwCalls)
	}
	// no tools given → the model has none to call
	if _, out := post("tok-alice", `{"instruction":"draft prompt","tools":[],"text":"paid orders"}`); len(out["tools"].([]any)) != 0 {
		t.Fatalf("a draft without tools called one: %v", out)
	}
	// nothing was stored: the user's chat list is still empty
	req, _ := http.NewRequest("GET", srv.URL+"/v1/chats", nil)
	req.Header.Set("Authorization", "Bearer tok-alice")
	res, _ := http.DefaultClient.Do(req)
	var chats struct {
		Chats []any `json:"chats"`
	}
	_ = json.NewDecoder(res.Body).Decode(&chats)
	if len(chats.Chats) != 0 {
		t.Fatalf("trying a draft left a chat behind: %v", chats.Chats)
	}
}
