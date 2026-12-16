package llm

import (
	"context"
	"fmt"
	"iter"
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// Fake is a deterministic model.LLM for tests and local bring-up
// (LLM_PROVIDER=fake). It calls query_orders when the user mentions orders
// and the tool is declared, then summarises the tool result.
type Fake struct{}

var (
	ordersRe = regexp.MustCompile(`(?i)order|訂單`)
	refundRe = regexp.MustCompile(`(?i)refund|退款`)
	uuidRe   = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	numRe    = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
)

func (Fake) Name() string { return "fake" }

// Capabilities: nothing optional — no agent here sets an output schema (ADK v2).
func (Fake) Capabilities() model.Capabilities { return model.Capabilities{} }

func (Fake) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(fakeReply(req), nil)
	}
}

func fakeReply(req *model.LLMRequest) *model.LLMResponse {
	resp := &model.LLMResponse{TurnComplete: true, FinishReason: genai.FinishReasonStop,
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 10, CandidatesTokenCount: 5, TotalTokenCount: 15}}
	if len(req.Contents) == 0 {
		resp.Content = genai.NewContentFromText("（fake）沒有輸入。", genai.RoleModel)
		return resp
	}
	last := req.Contents[len(req.Contents)-1]
	for _, p := range last.Parts {
		if p != nil && p.FunctionResponse != nil {
			resp.Content = genai.NewContentFromText(summarise(p.FunctionResponse), genai.RoleModel)
			return resp
		}
	}
	text := textOf(last)
	if refundRe.MatchString(text) && declared(req, "refund_order") {
		id := uuidRe.FindString(text)
		amount := 0.0
		if m := numRe.FindString(strings.ReplaceAll(text, id, "")); m != "" {
			amount, _ = strconv.ParseFloat(m, 64)
		}
		resp.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "call_fake_refund", Name: "refund_order", Args: map[string]any{"order_id": id, "amount": amount, "reason": "fake"}}}}}
		return resp
	}
	if ordersRe.MatchString(text) && declared(req, "query_orders") {
		args := map[string]any{}
		if strings.Contains(strings.ToLower(text), "paid") || strings.Contains(text, "已付") {
			args["status"] = "paid"
		}
		resp.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "call_fake_1", Name: "query_orders", Args: args}}}}
		return resp
	}
	resp.Content = genai.NewContentFromText("（fake LLM）收到："+text, genai.RoleModel)
	return resp
}

func summarise(fr *genai.FunctionResponse) string {
	status, _ := fr.Response["status"].(string)
	switch status {
	case "ok":
		n := 0
		if rows, ok := fr.Response["result"].([]any); ok {
			n = len(rows)
		}
		return fmt.Sprintf("（fake LLM）工具 %s 回傳 %d 筆資料。", fr.Name, n)
	case "confirmation_required":
		return fmt.Sprintf("（fake LLM）%s 需要你的確認，請在畫面上的確認卡片按下確認。", fr.Name)
	case "":
		return fmt.Sprintf("（fake LLM）工具 %s 回傳：%v", fr.Name, fr.Response)
	default:
		return fmt.Sprintf("（fake LLM）工具 %s 未執行：%s %v", fr.Name, status, fr.Response["reason_code"])
	}
}

func declared(req *model.LLMRequest, name string) bool {
	if req.Config == nil {
		return false
	}
	for _, t := range req.Config.Tools {
		if t == nil {
			continue
		}
		for _, d := range t.FunctionDeclarations {
			if d.Name == name {
				return true
			}
		}
	}
	return false
}
