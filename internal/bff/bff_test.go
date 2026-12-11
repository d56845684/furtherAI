package bff

// Whole-flow test with no external services: fake verifier, fake gateway and
// authz (httptest), Fake LLM, in-memory sessions. Proves the ADK loop drives
// a gateway tool call with the user's token and the SSE mapping is right.

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"google.golang.org/adk/session"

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
	chat, err := NewChat(llm.Fake{}, clients, DefaultAgents, session.InMemoryService())
	if err != nil {
		t.Fatal(err)
	}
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

func TestPinVersions(t *testing.T) {
	got, err := PinVersions(DefaultAgents, "doc_assistant:search_docs@v2")
	if err != nil || !slices.Contains(got[1].Tools, "search_docs@v2") || slices.Contains(got[1].Tools, "search_docs") {
		t.Fatalf("pinned = %v, %v", got[1].Tools, err)
	}
	if !slices.Contains(DefaultAgents[1].Tools, "search_docs") {
		t.Error("PinVersions changed DefaultAgents")
	}
	for _, bad := range []string{"nobody:search_docs@v2", "doc_assistant:query_orders@v2", "doc_assistant:search_docs"} {
		if _, err := PinVersions(DefaultAgents, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
