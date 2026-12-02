package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/adk/model"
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
