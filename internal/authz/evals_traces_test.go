package authz

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
)

// Evaluation API (P21/P22), example suggestions (P20) and the trace endpoints
// over a fake Langfuse (P24), against real PG (#6).
func TestIntegrationEvalsTracesExamples(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	run := httpx.NewUUID()[:8]
	tenant, admin, eva, dev, alice, other := "t_"+run, "adm_"+run, "eva_"+run, "dev_"+run, "alice_"+run, "o_"+run
	seed := audit.ForService("test", httpx.NewUUID())
	if err := audit.WithContext(ctx, pool, seed, func(tx pgx.Tx) error {
		for _, q := range []string{
			`INSERT INTO authz.roles (id, tenant_id) SELECT r, $1 FROM unnest('{platform_admin,evaluator,developer}'::text[]) r ON CONFLICT DO NOTHING`,
			`INSERT INTO authz.subjects (id, tenant_id, dept_ids) SELECT u, $1, '{it}' FROM unnest($2::text[]) u`,
			`INSERT INTO authz.subjects (id, tenant_id, dept_ids) SELECT $3, 'other_' || $1, '{x}' WHERE cardinality($2::text[]) = 0`,
			`INSERT INTO authz.subject_roles (subject_id, role_id) SELECT ($2::text[])[i], r FROM unnest('{platform_admin,evaluator,developer}'::text[]) WITH ORDINALITY x(r, i) WHERE $1 <> ''`,
			`INSERT INTO kb.concepts (tenant_id, id, path, label, kind, mapping, status) VALUES ($1, 'm', 'm', '指標', 'metric', '{"sql":"SELECT 1","examples":["已認證的問句"]}', 'certified')`,
		} {
			args := []any{tenant}
			if strings.Contains(q, "$2") {
				args = append(args, []string{admin, eva, dev, alice})
			}
			if strings.Contains(q, "$3") {
				args = []any{tenant, []string{}, other}
			}
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		// eval_runs is append-only for the service role, so its rows need the superuser connection to go away
		if adminURL := os.Getenv("TEST_ADMIN_DATABASE_URL"); adminURL != "" {
			if admin, err := pgx.Connect(context.Background(), adminURL); err == nil {
				defer admin.Close(context.Background())
				_ = audit.WithContext(context.Background(), admin, seed, func(tx pgx.Tx) error {
					_, err := tx.Exec(context.Background(), `DELETE FROM authz.eval_runs WHERE tenant_id = $1`, tenant)
					return err
				})
			}
		}
		_ = audit.WithContext(context.Background(), pool, seed, func(tx pgx.Tx) error {
			for _, q := range []string{`DELETE FROM authz.eval_suites WHERE tenant_id = $1`,
				`DELETE FROM kb.concepts WHERE tenant_id = $1`, `DELETE FROM authz.subjects WHERE tenant_id IN ($1, 'other_' || $1)`} {
				_, _ = tx.Exec(context.Background(), q, tenant)
			}
			return nil
		})
	})

	// --- a Langfuse that knows two turns: alice's (this tenant) and one of another tenant
	t0 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	at := func(ms int) string { return t0.Add(time.Duration(ms) * time.Millisecond).Format(time.RFC3339Nano) }
	// what the gateway wrote to the audit log for the tool call of that turn (P37): version and the tool's own model cost
	turnReq := httpx.NewUUID()
	if err := audit.WithContext(ctx, pool, audit.ForUser(alice, tenant, nil, turnReq), func(tx pgx.Tx) error {
		_, err := audit.Logger{Service: "gateway", Version: "test"}.Log(ctx, tx, audit.Event{Category: audit.CategoryAccess, Action: "tool.invoke", Outcome: audit.OutcomeFailed,
			Tool: "search_docs", Details: map[string]any{"version": "v2", "run": map[string]any{"cost_usd": 0.004}}})
		if err == nil { // and a high-risk call the gateway held for the user's confirmation
			_, err = audit.Logger{Service: "gateway", Version: "test"}.Log(ctx, tx, audit.Event{Category: audit.CategoryChange, Action: "tool.confirm_required", Outcome: audit.OutcomeSuccess, Tool: "refund"})
		}
		return err
	}); err != nil {
		t.Fatalf("seed audit event: %v", err)
	}
	obs := []map[string]any{
		{"id": "turn1", "traceId": "tr1", "type": "SPAN", "name": "chat turn", "userId": alice, "sessionId": "chat1", "projectId": "p", "startTime": at(0), "latency": 2.0, "input": `窗口電話 0912-345-678 是誰`,
			"metadata": map[string]any{"attributes.request.id": turnReq, "attributes.agent.version": 4, "attributes.instruction_echo": true}},
		{"id": "turn2", "traceId": "tr2", "type": "SPAN", "name": "chat turn", "userId": other, "sessionId": "chat2", "projectId": "p", "startTime": at(0), "latency": 1.0, "input": "別的租戶"},
		{"id": "ag", "traceId": "tr1", "type": "AGENT", "name": "invoke_agent doc_assistant", "startTime": at(50), "latency": 1.9},
		{"id": "g1", "traceId": "tr1", "type": "GENERATION", "model": "litellm/agent-default", "startTime": at(100), "latency": 0.5, "inputUsage": 100, "outputUsage": 10, "totalCost": 0.001},
		{"id": "tool1", "traceId": "tr1", "type": "TOOL", "name": "search_docs", "startTime": at(700), "latency": 0.4, "input": map[string]any{"query": "窗口"}, "output": "abcd"},
		{"id": "g2", "traceId": "tr1", "type": "GENERATION", "model": "litellm/agent-default", "startTime": at(1200), "latency": 0.6, "inputUsage": 200, "outputUsage": 20, "totalCost": 0.002},
		{"id": "tool2", "traceId": "tr1", "type": "TOOL", "name": "refund", "startTime": at(1900), "latency": 0.05, "output": "{}"},
		{"id": "tool3", "traceId": "tr1", "type": "TOOL", "name": "search_docs", "startTime": at(1950), "latency": 0.01, "output": `{"status":"failed","reason_code":"validation.invalid_params"}`}, // refused before authz: no audit row
		{"id": "mt", "traceId": "tr1", "type": "TOOL", "name": "(merged tools)", "startTime": at(690), "latency": 0.5},                                                                              // ADK v2's wrapper around parallel calls: not a step
		{"id": "c1", "traceId": "tr1", "type": "SPAN", "name": "HTTP POST", "parentObservationId": "tool1", "startTime": at(710), "latency": 0.3,
			"metadata": map[string]any{"attributes.url.full": "http://litellm:4000/v1/embeddings", "resourceAttributes.service.name": "gateway"}},
		{"id": "c2", "traceId": "tr1", "type": "SPAN", "name": "db query", "parentObservationId": "c1", "startTime": at(720), "latency": 0.1},
	}
	var lastQuery interface{ Get(string) string } // of the last request for turns
	lf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "pk" || p != "sk" {
			w.WriteHeader(401)
			return
		}
		q := r.URL.Query()
		if q.Get("name") == "chat turn" {
			lastQuery = q
		}
		var data []map[string]any
		for _, o := range obs {
			if (q.Get("type") == "" || q.Get("type") == o["type"]) && (q.Get("name") == "" || q.Get("name") == o["name"]) && (q.Get("traceId") == "" || q.Get("traceId") == o["traceId"]) {
				data = append(data, o)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "meta": map[string]any{}})
	}))
	defer lf.Close()

	svc := &Service{DB: pool, Audit: audit.Logger{Service: "authz", Version: "test"}, Langfuse: Langfuse{URL: lf.URL, PublicKey: "pk", SecretKey: "sk", PublicURL: "http://lf"}}
	if u := os.Getenv("TEST_AUDITOR_DATABASE_URL"); u != "" {
		if svc.AuditDB, err = pgxpool.New(ctx, u); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.AuditDB.Close)
	}
	mux := http.NewServeMux()
	svc.AdminRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sub := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sub:")
			next.ServeHTTP(w, r.WithContext(auth.WithClaims(r.Context(), auth.Claims{Subject: sub, Tenant: tenant}, "")))
		})
	})
	srv := httptest.NewServer(httpx.RequestID(mux))
	defer srv.Close()
	call := func(as, method, path string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = strings.NewReader(string(b))
		}
		req, _ := http.NewRequest(method, srv.URL+path, rd)
		req.Header.Set("Authorization", "Bearer sub:"+as)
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
	want := func(name string, exp int, st int, out map[string]any) map[string]any {
		t.Helper()
		if st != exp {
			t.Fatalf("%s: status %d want %d: %v", name, st, exp, out)
		}
		return out
	}
	expect := func(name string, exp int, as, method, path string, body any) map[string]any {
		t.Helper()
		st, out := call(as, method, path, body)
		return want(name, exp, st, out)
	}

	// --- evaluation API: roles, suite validation, queue → claim → result, baseline, cancel, budget
	expect("alice lists evals", 403, alice, "GET", "/v1/admin/evals", nil)
	expect("suite without a known header", 400, eva, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"csv": "a,b\n1,2\n"})
	expect("suite with a bad name", 400, eva, "PUT", "/v1/admin/eval-suites/bad%20name", map[string]any{"csv": "question,答案\nq,a\n"})
	if out := expect("suite upload", 200, eva, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"csv": "\xef\xbb\xbfquestion,答案\nq1,a1\nq2,a2\n"}); out["cases"] != float64(2) {
		t.Fatalf("cases: %v", out)
	}
	expect("queue an unknown suite", 404, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "nope", "kind": "answer"})
	expect("queue with a bad agent id", 400, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "answer", "agent": "Bad Agent"})
	expect("queue with a bad repeat", 400, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "answer", "repeat": 9})
	id := expect("queue", 201, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "answer", "repeat": 3, "agent": "hr_helper"})["id"].(string)
	expect("baseline before it finished", 409, eva, "POST", "/v1/admin/evals/"+id+"/baseline", map[string]any{"baseline": true})
	job := expect("claim", 200, eva, "POST", "/v1/admin/evals/claim", map[string]any{})
	if job["id"] != id || job["kind"] != "answer" || !strings.Contains(job["csv"].(string), "q2,a2") || job["params"].(map[string]any)["repeat"] != float64(3) || job["params"].(map[string]any)["agent"] != "hr_helper" {
		t.Fatalf("claimed job: %v", job)
	}
	expect("claim with an empty queue", 204, eva, "POST", "/v1/admin/evals/claim", map[string]any{})
	expect("result without a summary", 400, eva, "POST", "/v1/admin/evals/"+id+"/result", map[string]any{})
	expect("result", 204, eva, "POST", "/v1/admin/evals/"+id+"/result", map[string]any{"summary": map[string]any{"mean_score": 90, "cost_usd": 0.05}, "results": []any{map[string]any{"id": "1"}}})
	expect("result twice", 409, eva, "POST", "/v1/admin/evals/"+id+"/result", map[string]any{"error": "x"})
	expect("cancel a finished run", 409, eva, "POST", "/v1/admin/evals/"+id+"/cancel", map[string]any{})
	expect("mark baseline", 204, eva, "POST", "/v1/admin/evals/"+id+"/baseline", map[string]any{"baseline": true})
	got := expect("get", 200, admin, "GET", "/v1/admin/evals/"+id, nil)
	if got["status"] != "done" || got["baseline"] != true || len(got["results"].([]any)) != 1 || got["requested_by"] != "user:"+eva {
		t.Fatalf("finished run: %v", got)
	}
	if list := expect("list", 200, eva, "GET", "/v1/admin/evals", nil); len(list["items"].([]any)) != 1 || list["month_cost_usd"] != 0.05 {
		t.Fatalf("list: %v", list)
	}

	// --- suite settings (P38): linked agents, role scope, and paging of both lists
	suites := func(as string) []any {
		return expect("suites", 200, as, "GET", "/v1/admin/eval-suites", nil)["items"].([]any)
	}
	expect("settings without a csv keep the questions", 200, eva, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"description": "人資題庫", "agents": []string{"hr_helper"}, "allow_roles": []string{"evaluator"}})
	if s := suites(eva); len(s) != 1 || s[0].(map[string]any)["cases"] != float64(2) || s[0].(map[string]any)["description"] != "人資題庫" || s[0].(map[string]any)["agents"].([]any)[0] != "hr_helper" {
		t.Fatalf("suite after settings: %v", s)
	}
	if out := expect("download", 200, eva, "GET", "/v1/admin/eval-suites/s1", nil); !strings.Contains(out["csv"].(string), "q2,a2") {
		t.Fatalf("csv: %v", out)
	}
	expect("settings of a suite that does not exist", 404, eva, "PUT", "/v1/admin/eval-suites/nope", map[string]any{"description": "x"})
	expect("queue for an agent the suite is not linked to", 400, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "answer", "agent": "other_agent"})
	expect("locking yourself out", 400, eva, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"allow_roles": []string{"someone_else"}})
	expect("admin restricts the suite", 200, admin, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"allow_roles": []string{"someone_else"}})
	if len(suites(eva)) != 0 || len(suites(admin)) != 1 || len(expect("runs of a hidden suite", 200, eva, "GET", "/v1/admin/evals", nil)["items"].([]any)) != 0 {
		t.Fatal("a restricted suite or its runs are visible to an evaluator without the role")
	}
	expect("hidden run", 404, eva, "GET", "/v1/admin/evals/"+id, nil)
	expect("hidden suite: download", 404, eva, "GET", "/v1/admin/eval-suites/s1", nil)
	expect("hidden suite: change", 404, eva, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"description": "x"})
	expect("hidden suite: queue", 404, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "retrieval"})
	expect("hidden suite: delete does nothing", 204, eva, "DELETE", "/v1/admin/eval-suites/s1", nil)
	expect("admin opens the suite again", 200, admin, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"allow_roles": []string{}, "agents": []string{}})
	if len(suites(eva)) != 1 {
		t.Fatal("the suite did not come back (or a hidden delete went through)")
	}
	id2 := expect("queue another", 201, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "retrieval"})["id"].(string)
	expect("cancel a queued run", 204, eva, "POST", "/v1/admin/evals/"+id2+"/cancel", map[string]any{})
	expect("claim after cancel", 204, eva, "POST", "/v1/admin/evals/claim", map[string]any{})
	p1 := expect("page 1", 200, eva, "GET", "/v1/admin/evals?limit=1", nil)
	cur, _ := p1["next_cursor"].(string)
	p2 := expect("page 2", 200, eva, "GET", "/v1/admin/evals?limit=1&cursor="+strings.ReplaceAll(cur, "+", "%2B"), nil)
	if len(p1["items"].([]any)) != 1 || cur == "" || len(p2["items"].([]any)) != 1 || p2["items"].([]any)[0].(map[string]any)["id"] == p1["items"].([]any)[0].(map[string]any)["id"] {
		t.Fatalf("paging: %v / %v", p1, p2)
	}
	expect("a made-up cursor", 400, eva, "GET", "/v1/admin/evals?cursor=x", nil)
	if n := len(expect("runs of one agent", 200, eva, "GET", "/v1/admin/evals?agent=hr_helper", nil)["items"].([]any)); n != 1 {
		t.Fatalf("agent filter: %d runs", n)
	}
	// --- guarded save (P46): the new version is evaluated on the agent's sets; a drop of guardDrop puts the old one back
	ga := fmt.Sprintf("guard_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), pool, seed, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), `DELETE FROM authz.agents WHERE id = $1`, ga)
			return err
		})
	})
	finish := func(version int, score float64) map[string]any {
		t.Helper()
		job := expect("claim guard run", 200, eva, "POST", "/v1/admin/evals/claim", map[string]any{})
		rid := job["id"].(string)
		expect("guard result", 204, eva, "POST", "/v1/admin/evals/"+rid+"/result", map[string]any{"meta": map[string]any{"agent": ga, "agent_version": version},
			"summary": map[string]any{"mean_score": score}, "results": []any{}})
		g, _ := expect("guard run", 200, eva, "GET", "/v1/admin/evals/"+rid, nil)["meta"].(map[string]any)["guard"].(map[string]any)
		return g
	}
	expect("agent v1", 200, admin, "PUT", "/v1/admin/agents/"+ga, map[string]any{"instruction": "old", "enabled": true, "reason": "r"})
	expect("link the suite", 200, admin, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"agents": []string{ga}})
	expect("reference run", 201, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "answer", "agent": ga})
	if g := finish(1, 90); g != nil {
		t.Fatalf("an ordinary run was guarded: %v", g)
	}
	if out := expect("guarded save", 200, admin, "PUT", "/v1/admin/agents/"+ga, map[string]any{"instruction": "worse", "enabled": true, "version": 1, "guard": true, "reason": "r"}); out["guard_runs"] != float64(1) || out["version"] != float64(2) {
		t.Fatalf("guarded save: %v", out)
	}
	if g := finish(2, 80); g["result"] != "rolled_back" || g["rolled_back_to"] != float64(3) || g["prev_score"] != float64(90) {
		t.Fatalf("drop of 10 kept: %v", g)
	}
	vs := expect("versions", 200, admin, "GET", "/v1/admin/agents/"+ga+"/versions", nil)["items"].([]any)
	if v := vs[0].(map[string]any); v["instruction"] != "old" || !strings.Contains(v["reason"].(string), "自動退回") {
		t.Fatalf("after the rollback: %v", v)
	}
	expect("reference for v3", 201, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "answer", "agent": ga})
	finish(3, 90)
	expect("guarded save again", 200, admin, "PUT", "/v1/admin/agents/"+ga, map[string]any{"instruction": "fine", "enabled": true, "version": 3, "guard": true, "reason": "r"})
	if g := finish(4, 88); g["result"] != "kept" {
		t.Fatalf("drop of 2 not kept: %v", g)
	}
	expect("unlink the suite", 200, admin, "PUT", "/v1/admin/eval-suites/s1", map[string]any{"agents": []string{}})
	svc.EvalBudgetUSD = 0.01 // this month already cost 0.05
	if out := expect("answer run over budget", 409, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "answer"}); out["reason_code"] != "eval.budget_exceeded" {
		t.Fatalf("budget: %v", out)
	}
	expect("retrieval run costs nothing, still allowed", 201, eva, "POST", "/v1/admin/evals/queue", map[string]any{"suite": "s1", "kind": "retrieval"})

	// --- example suggestions: deduplicated against both lists, masked, capped
	suggest := func(q string) bool {
		t.Helper()
		return expect("suggest "+q, 200, alice, "POST", "/v1/me/metrics/m/examples", map[string]any{"question": q})["added"].(bool)
	}
	if !suggest("上個月有幾張單") || suggest("上個月有幾張單") || suggest("已認證的問句") || suggest(strings.Repeat("長", 101)) {
		t.Fatal("suggestion: want added once, not twice, not a certified example, not an overlong question")
	}
	if !suggest("王小明 0912-345-678 的單") {
		t.Fatal("a question with a phone number should still be kept (masked)")
	}
	for i := 0; i < 30; i++ {
		suggest(fmt.Sprintf("問句 %d", i))
	}
	var stored []string
	if err := pool.QueryRow(ctx, `SELECT ARRAY(SELECT jsonb_array_elements_text(mapping->'suggested_examples')) FROM kb.concepts WHERE tenant_id = $1 AND id = 'm'`, tenant).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 20 || stored[1] != "王小明 *** 的單" {
		t.Fatalf("stored suggestions (%d): %v", len(stored), stored)
	}
	if st, _ := call(alice, "POST", "/v1/me/metrics/no_such/examples", map[string]any{"question": "x"}); st != 200 {
		t.Fatalf("unknown metric: status %d", st)
	}

	// --- traces: role gate, one turn per tenant, steps, totals, masking, step internals
	expect("alice lists traces", 403, alice, "GET", "/v1/admin/traces", nil)
	list := expect("traces", 200, dev, "GET", "/v1/admin/traces", nil)["items"].([]any)
	if len(list) != 1 {
		t.Fatalf("want this tenant's one turn, got %d: %v", len(list), list)
	}
	turn := list[0].(map[string]any)
	steps := turn["steps"].([]any)
	if turn["trace_id"] != "tr1" || turn["agent_id"] != "doc_assistant" || turn["tokens_in"] != float64(300) || turn["tokens_out"] != float64(30) ||
		turn["agent_version"] != float64(4) || turn["instruction_echo"] != true || turn["duration_ms"] != float64(2000) || turn["question"] != "窗口電話 *** 是誰" ||
		turn["trace_url"] != "http://lf/project/p/traces/tr1" || len(steps) != 5 {
		t.Fatalf("turn: %v", turn)
	}
	s0, s1 := steps[0].(map[string]any), steps[1].(map[string]any)
	if s4 := steps[4].(map[string]any); s4["status"] != "failed" {
		t.Fatalf("call refused for its arguments shown as %v", s4["status"])
	}
	wantCost := "0.003"     // the two LLM steps
	if svc.AuditDB != nil { // plus what the audit log says the tool spent, and which version ran
		wantCost = "0.007"
		if s1["status"] != "failed" || s1["version"] != "v2" || fmt.Sprintf("%.3f", turn["tool_cost_usd"]) != "0.004" {
			t.Fatalf("tool step from the audit log: %v / %v", s1, turn)
		}
		if s3 := steps[3].(map[string]any); s3["status"] != "awaiting_confirmation" {
			t.Fatalf("held call shown as %v", s3["status"])
		}
	}
	if got := fmt.Sprintf("%.3f", turn["cost_usd"]); got != wantCost {
		t.Fatalf("cost %s, want %s", got, wantCost)
	}
	if s0["type"] != "llm" || s0["calls"].([]any)[0] != "search_docs" || s1["type"] != "tool" || s1["at_ms"] != float64(700) || s1["ms"] != float64(400) || s1["result_chars"] != float64(6) {
		t.Fatalf("steps: %v", steps)
	}
	// filters go to Langfuse as its own parameters (P40)
	expect("filtered", 200, dev, "GET", "/v1/admin/traces?agent=doc_assistant&user_id="+alice+"&from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z", nil)
	if lastQuery.Get("userId") != alice || !strings.Contains(lastQuery.Get("filter"), `"value":"doc_assistant"`) || lastQuery.Get("fromStartTime") == "" || lastQuery.Get("toStartTime") == "" {
		t.Fatalf("filters sent to Langfuse: %v", lastQuery)
	}
	expect("bad agent filter", 400, dev, "GET", "/v1/admin/traces?agent=Bad+Agent", nil)
	expect("bad time filter", 400, dev, "GET", "/v1/admin/traces?from=yesterday", nil)
	detail := expect("trace detail", 200, dev, "GET", "/v1/admin/traces/tr1", nil)["steps"].(map[string]any)
	kids := detail["tool1"].([]any)
	if len(detail) != 5 || len(kids) != 2 || len(detail["g1"].([]any)) != 0 {
		t.Fatalf("detail: %v", detail)
	}
	k0, k1 := kids[0].(map[string]any), kids[1].(map[string]any)
	if k0["label"] != "POST → litellm:4000/v1/embeddings" || k0["service"] != "gateway" || k0["ms"] != float64(300) || k0["self_ms"] != float64(200) || k0["depth"] != float64(0) ||
		k1["depth"] != float64(1) || k1["self_ms"] != float64(100) || k1["at_ms"] != float64(720) {
		t.Fatalf("step internals: %v", kids)
	}
	expect("another tenant's trace", 404, dev, "GET", "/v1/admin/traces/tr2", nil)
	svc.Langfuse.URL = ""
	expect("not configured", 503, dev, "GET", "/v1/admin/traces", nil)
}
