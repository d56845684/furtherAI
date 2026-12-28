package bff

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool/skilltoolset/skill"
	"google.golang.org/genai"

	"github.com/ikala/agent-platform/internal/auth"
)

// An agent gets the skills linked to it and the unlinked ones; anything else is "not found".
func TestSkillSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"skills": []SkillDef{
			{ID: "leave", Description: "請假", Body: "作法", Agents: []string{"hr"}}, {ID: "tone", Description: "語氣", Body: "b"}, {ID: "refunds", Description: "退款", Body: "b", Agents: []string{"ops"}}}})
	}))
	defer srv.Close()
	ctx := auth.WithClaims(t.Context(), auth.Claims{}, "tok")
	var loaded []string
	src := skillSource{&Clients{AuthzURL: srv.URL, HTTP: srv.Client(), OnSkillLoad: func(_ context.Context, agent, skill string) { loaded = append(loaded, agent+"/"+skill) }}, "hr"}
	fms, err := src.ListFrontmatters(ctx)
	if err != nil || len(fms) != 2 || fms[0].Name != "leave" || fms[1].Name != "tone" {
		t.Fatalf("frontmatters = %v, err = %v", fms, err)
	}
	if body, err := src.LoadInstructions(ctx, "leave"); err != nil || body != "作法" {
		t.Fatalf("body = %q, err = %v", body, err)
	}
	if _, err := src.LoadInstructions(ctx, "refunds"); !errors.Is(err, skill.ErrSkillNotFound) {
		t.Fatalf("another agent's skill: err = %v", err)
	}
	if len(loaded) != 1 || loaded[0] != "hr/leave" { // the refused load is not reported
		t.Fatalf("reported loads = %v", loaded)
	}
	if _, err := src.ListFrontmatters(t.Context()); err == nil {
		t.Fatal("no token, yet skills were listed")
	}
}

func TestConfirmNote(t *testing.T) {
	ok := confirmNote("run_python", "approve", 200, []byte(`{"status":"ok","result":{"stdout":"42\n"}}`))
	if !strings.HasPrefix(ok, confirmMark) || !strings.Contains(ok, `"stdout":"42\n"`) {
		t.Fatal(ok)
	}
	for _, c := range []struct {
		decision, body, want string
		status               int
	}{
		{"reject", ``, "拒絕", 200},
		{"approve", `{"status":"awaiting_approver"}`, "第二人", 200},
		{"approve", `{"reason_code":"tool.failed"}`, "失敗", 500},
	} {
		if got := confirmNote("t", c.decision, c.status, []byte(c.body)); !strings.Contains(got, c.want) {
			t.Fatalf("%s/%d: %s", c.decision, c.status, got)
		}
	}
	big := confirmNote("t", "approve", 200, []byte(`{"status":"ok","result":"`+strings.Repeat("a", 9000)+`"}`))
	if len(big) > confirmNoteMax+300 || !strings.Contains(big, "已截斷") {
		t.Fatal(len(big))
	}
}

func TestWithCards(t *testing.T) {
	nonce := strings.Repeat("ab", 32)
	body := []byte(`{"status":"ok","result":{"stdout":"42\n"}}`)
	note := &session.Event{}
	note.InvocationID = confirmInv + confirmOutcome("approve", 200, body) + "-" + nonce[:16]
	note.Content = genai.NewContentFromText(confirmNote("run_python", "approve", 200, body), genai.RoleUser)
	card := map[string]any{"nonce": nonce}
	other := map[string]any{"nonce": strings.Repeat("cd", 32)}
	msgs := []map[string]any{{"tool_results": []map[string]any{{"confirmation": card}, {"confirmation": other}, {"status": "ok"}}}}
	withCards([]*session.Event{note, {}}, msgs)
	if res, _ := card["result"].(map[string]any); card["decided"] != "approve" || res["stdout"] != "42\n" {
		t.Fatalf("%v", card)
	}
	if _, ok := other["decided"]; ok {
		t.Fatal("undecided card marked")
	}
	if confirmOutcome("reject", 200, nil) != "reject" || confirmOutcome("approve", 500, nil) != "failed" || confirmOutcome("approve", 200, []byte(`{"status":"awaiting_approver"}`)) != "awaiting" {
		t.Fatal("outcome")
	}
}

func TestApprovalNote(t *testing.T) {
	chat, other, bob := "c1", "c2", "bob"
	for _, c := range []struct {
		a    approvalRow
		want string
	}{
		{approvalRow{Tool: "refund_order", Status: "executed", ChatID: &chat, ApproverID: &bob}, "已執行"},
		{approvalRow{Tool: "refund_order", Status: "rejected", ChatID: &chat, ApproverID: &bob}, "拒絕"},
		{approvalRow{Status: "executed", ChatID: &chat}, ""},                    // confirmed by the user alone: confirm already noted it
		{approvalRow{Status: "executed", ChatID: &other, ApproverID: &bob}, ""}, // another chat
		{approvalRow{Status: "awaiting_approver", ChatID: &chat}, ""},           // not decided yet
		{approvalRow{Status: "executed", ApproverID: &bob}, ""},                 // API call, no chat
	} {
		if got := approvalNote(c.a, chat); (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Fatalf("%+v: %q", c.a, got)
		}
	}
}

func TestSessKeyHashes(t *testing.T) {
	if sessKey("a") == sessKey("b") || strings.Contains(sessKey("cookie-value"), "cookie") {
		t.Fatal("sessKey must hash")
	}
}
