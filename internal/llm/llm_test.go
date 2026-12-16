package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/ikala/agent-platform/internal/auth"
)

func declaredReq(contents ...*genai.Content) *model.LLMRequest {
	return &model.LLMRequest{
		Contents: contents,
		Config: &genai.GenerateContentConfig{
			SystemInstruction: genai.NewContentFromText("你是訂單助理", genai.RoleUser),
			Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{
				Name: "query_orders", Description: "q",
				ParametersJsonSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"status": map[string]any{"type": "string"}}},
			}}}},
		},
	}
}

func one(t *testing.T, m model.LLM, req *model.LLMRequest) *model.LLMResponse {
	t.Helper()
	for r, err := range m.GenerateContent(context.Background(), req, false) {
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Fatal("no response")
	return nil
}

func TestFakeFlow(t *testing.T) {
	r := one(t, Fake{}, declaredReq(genai.NewContentFromText("幫我查已付款的訂單", genai.RoleUser)))
	fc := r.Content.Parts[0].FunctionCall
	if fc == nil || fc.Name != "query_orders" || fc.Args["status"] != "paid" {
		t.Fatalf("expected query_orders(paid) call, got %+v", r.Content.Parts[0])
	}
	r = one(t, Fake{}, declaredReq(
		genai.NewContentFromText("幫我查訂單", genai.RoleUser),
		&genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: fc}}},
		&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: fc.ID, Name: "query_orders",
			Response: map[string]any{"status": "ok", "result": []any{1, 2, 3}}}}}},
	))
	if got := r.Content.Parts[0].Text; got != "（fake LLM）工具 query_orders 回傳 3 筆資料。" {
		t.Fatalf("summary: %q", got)
	}
	// without the tool declared the fake must not hallucinate a call
	req := declaredReq(genai.NewContentFromText("訂單", genai.RoleUser))
	req.Config.Tools = nil
	if r := one(t, Fake{}, req); r.Content.Parts[0].FunctionCall != nil {
		t.Fatal("called undeclared tool")
	}
}

func TestLiteLLMConversion(t *testing.T) {
	var got oaRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test" || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("bad request: %s %s", r.URL.Path, r.Header.Get("Authorization"))
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "gemini-x",
			"choices": []any{map[string]any{"finish_reason": "tool_calls", "message": map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "query_orders", "arguments": `{"status":"paid"}`},
					"provider_specific_fields": map[string]any{"thought_signature": "c2lnLTE="}}},
			}}},
			"usage": map[string]any{"prompt_tokens": 42, "completion_tokens": 7, "total_tokens": 49},
		})
	}))
	defer srv.Close()

	m := NewLiteLLM(Config{BaseURL: srv.URL, APIKey: "sk-test", Model: "agent-default"})
	ctx := auth.WithClaims(context.Background(), auth.Claims{Subject: "u_alice"}, "tok")
	req := declaredReq(
		genai.NewContentFromText("查訂單", genai.RoleUser),
		&genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "call_0", Name: "query_orders", Args: map[string]any{}}, ThoughtSignature: []byte("sig-0")}}},
		&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "call_0", Name: "query_orders", Response: map[string]any{"status": "ok"}}}}},
	)
	var resp *model.LLMResponse
	for r, err := range m.GenerateContent(ctx, req, false) {
		if err != nil {
			t.Fatal(err)
		}
		resp = r
	}

	// request side
	if got.Model != "agent-default" || got.User != "u_alice" || len(got.Tools) != 1 || got.Tools[0].Function.Name != "query_orders" {
		t.Fatalf("request: %+v", got)
	}
	roles := []string{}
	for _, m := range got.Messages {
		roles = append(roles, m.Role)
	}
	if len(roles) != 4 || roles[0] != "system" || roles[1] != "user" || roles[2] != "assistant" || roles[3] != "tool" {
		t.Fatalf("message roles: %v", roles)
	}
	if got.Messages[2].ToolCalls[0].ID != "call_0" || got.Messages[3].ToolCallID != "call_0" || got.Messages[3].Content != `{"status":"ok"}` {
		t.Fatalf("tool call linkage: %+v / %+v", got.Messages[2], got.Messages[3])
	}
	// Gemini thought_signature echoed back base64 on the assistant tool call
	if got.Messages[2].ToolCalls[0].Extra["thought_signature"] != "c2lnLTA=" {
		t.Fatalf("thought_signature not echoed: %+v", got.Messages[2].ToolCalls[0])
	}
	// response side
	fc := resp.Content.Parts[0].FunctionCall
	if fc == nil || fc.ID != "call_1" || fc.Args["status"] != "paid" || resp.UsageMetadata.PromptTokenCount != 42 || !resp.TurnComplete {
		t.Fatalf("response: %+v", resp)
	}
	if string(resp.Content.Parts[0].ThoughtSignature) != "sig-1" {
		t.Fatalf("thought_signature not kept: %q", resp.Content.Parts[0].ThoughtSignature)
	}
}

func TestLiteLLMErrorSurfaced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
	}))
	defer srv.Close()
	m := NewLiteLLM(Config{BaseURL: srv.URL, Model: "x"})
	for _, err := range m.GenerateContent(context.Background(), declaredReq(genai.NewContentFromText("hi", genai.RoleUser)), false) {
		if err == nil {
			t.Fatal("expected error")
		}
	}
}

func TestExternalFallbackGate(t *testing.T) {
	var models []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in oaRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		models = append(models, in.Model)
		if in.Model != "agent-external" {
			http.Error(w, "bedrock down", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "gemini-x", "choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}}})
	}))
	defer srv.Close()

	var seen []ExternalDecision
	m := NewLiteLLM(Config{BaseURL: srv.URL, Model: "agent-default", External: "agent-external", ExternalTenants: []string{"t1"},
		OnExternal: func(_ context.Context, d ExternalDecision) error { seen = append(seen, d); return nil }})
	hits := func(class string) *genai.Content {
		// typed struct on purpose: in-memory sessions keep what the tool returned
		type hit struct {
			Class string `json:"classification"`
		}
		return &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: "search_docs",
			Response: map[string]any{"status": "ok", "result": []hit{{"public"}, {class}}}}}}}
	}
	for _, tc := range []struct {
		tenant, class, reason string
	}{
		{"t1", "internal", ""},
		{"t2", "internal", "tenant_not_allowed"},
		{"", "internal", "tenant_not_allowed"},
		{"t1", "confidential", "classification"},
		{"t1", "restricted", "classification"},
		{"t1", "top-secret", "classification"}, // unknown label fails closed
	} {
		models, seen = nil, nil
		ctx := auth.WithClaims(context.Background(), auth.Claims{Subject: "u", Tenant: tc.tenant}, "tok")
		var err error
		for _, e := range m.GenerateContent(ctx, declaredReq(genai.NewContentFromText("q", genai.RoleUser), hits(tc.class)), false) {
			err = e
		}
		wantModels := 2
		if tc.reason != "" {
			wantModels = 1
		}
		if (err == nil) != (tc.reason == "") || len(models) != wantModels || len(seen) != 1 || seen[0].Reason != tc.reason || seen[0].Class != tc.class {
			t.Fatalf("%+v: err=%v models=%v decision=%+v", tc, err, models, seen)
		}
	}

	// no External configured: the primary's error stands, nothing else is called
	models = nil
	plain := NewLiteLLM(Config{BaseURL: srv.URL, Model: "agent-default", ExternalTenants: []string{"t1"}})
	ctx := auth.WithClaims(context.Background(), auth.Claims{Subject: "u", Tenant: "t1"}, "tok")
	for _, err := range plain.GenerateContent(ctx, declaredReq(genai.NewContentFromText("q", genai.RoleUser)), false) {
		if err == nil || len(models) != 1 {
			t.Fatalf("default must not fall back: err=%v models=%v", err, models)
		}
	}
}

func TestLiteLLMStream(t *testing.T) {
	var got oaRequest
	chunks := []string{
		`{"model":"gemini-x","choices":[{"delta":{"role":"assistant","content":"特休"}}]}`,
		`{"choices":[{"delta":{"content":"七天"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"query_orders","arguments":"{\"sta"},"provider_specific_fields":{"thought_signature":"c2lnLTE="}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"tus\":\"paid\"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":42,"completion_tokens":7,"total_tokens":49}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			_, _ = w.Write([]byte("data: " + c + "\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	m := NewLiteLLM(Config{BaseURL: srv.URL, Model: "agent-default"})
	var parts []string
	var final *model.LLMResponse
	for r, err := range m.GenerateContent(context.Background(), declaredReq(genai.NewContentFromText("q", genai.RoleUser)), true) {
		if err != nil {
			t.Fatal(err)
		}
		if r.Partial {
			parts = append(parts, r.Content.Parts[0].Text)
		} else {
			final = r
		}
	}
	if !got.Stream || len(parts) != 2 || parts[0]+parts[1] != "特休七天" {
		t.Fatalf("stream=%v partials=%v", got.Stream, parts)
	}
	if final == nil || !final.TurnComplete || final.Content.Parts[0].Text != "特休七天" || final.UsageMetadata.PromptTokenCount != 42 {
		t.Fatalf("final: %+v", final)
	}
	fc := final.Content.Parts[1].FunctionCall
	if fc == nil || fc.ID != "call_1" || fc.Name != "query_orders" || fc.Args["status"] != "paid" || string(final.Content.Parts[1].ThoughtSignature) != "sig-1" {
		t.Fatalf("tool call assembled wrong: %+v", final.Content.Parts[1])
	}

	// an error before any text falls back (P18); after text has been sent it must not
	for _, tc := range []struct {
		body      string
		wantModel int
	}{{`data: {"error":{"message":"overloaded"}}` + "\n\n", 2}, {`data: {"choices":[{"delta":{"content":"半句"}}]}` + "\n\n" + `data: {"error":{"message":"overloaded"}}` + "\n\n", 1}} {
		var models []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in oaRequest
			_ = json.NewDecoder(r.Body).Decode(&in)
			models = append(models, in.Model)
			if in.Model == "agent-external" {
				_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n"))
				return
			}
			_, _ = w.Write([]byte(tc.body))
		}))
		m := NewLiteLLM(Config{BaseURL: srv.URL, Model: "agent-default", External: "agent-external", ExternalTenants: []string{"t1"}})
		ctx := auth.WithClaims(context.Background(), auth.Claims{Subject: "u", Tenant: "t1"}, "tok")
		var err error
		for _, e := range m.GenerateContent(ctx, declaredReq(genai.NewContentFromText("q", genai.RoleUser)), true) {
			err = e
		}
		srv.Close()
		if len(models) != tc.wantModel || (err == nil) != (tc.wantModel == 2) {
			t.Fatalf("models=%v err=%v", models, err)
		}
	}
}
