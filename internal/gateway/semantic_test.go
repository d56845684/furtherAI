package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/authz"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/llm"
	"github.com/ikala/agent-platform/internal/sources"
	"github.com/ikala/agent-platform/internal/tools"
)

// The semantic layer against real PG (#6): search_terms matching and what a
// hit brings along (P19/P20), run_metric's parameter contract (P19), and the
// lexical half of search_docs (P23).
func TestIntegrationSemanticLayer(t *testing.T) {
	gwURL, adminURL := os.Getenv("TEST_GATEWAY_DATABASE_URL"), os.Getenv("TEST_ADMIN_DATABASE_URL")
	if gwURL == "" || adminURL == "" {
		t.Skip("TEST_GATEWAY_DATABASE_URL / TEST_ADMIN_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, gwURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })

	run := httpx.NewUUID()[:8]
	tenant, alice := "t_"+run, "alice_"+run
	emb := llm.FakeEmbedder{D: 1024}
	seed := audit.ForService("test", httpx.NewUUID())
	const metric = `{"sql":"SELECT status, count(*) AS n FROM business.orders WHERE status = :status GROUP BY status",
		"params":{"status":{"description":"訂單狀態","values":{"paid":"已付款","open":"未付款"},"default":"paid"}},
		"columns":{"n":{"description":"筆數","unit":"筆"}},"examples":["這個月成交幾張單"],"suggested_examples":["還沒審核的問句"]}`
	// FakeEmbedder is word based: "多少" pulls the unrelated chunk next to the query,
	// while the chunk that holds the answer shares only characters with it.
	var lexDoc, vecDoc string
	err = audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		for _, q := range []string{
			`INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ('` + alice + `', $1, '{sales}')`,
			`INSERT INTO kb.concepts (tenant_id, id, parent_id, path, label, synonyms, description, kind, mapping, status) VALUES
			  ($1, 'orders',      NULL,     'orders',             '訂單',     '{order,單子}', '',                         'entity', '{}', 'certified'),
			  ($1, 'order_count', 'orders', 'orders.order_count', '訂單筆數', '{}',           '',                         'metric', $2,   'certified'),
			  ($1, 'refund_rule', 'orders', 'orders.refund_rule', '退款規則', '{}',           '退款只算已付款的訂單',     'rule',   '{}', 'certified'),
			  ($1, 'tone',        NULL,     'tone',               '語氣規則', '{}',           '金額一律以新台幣表示',     'rule',   '{}', 'certified'),
			  ($1, 'leave',       NULL,     'leave',              '請假',     '{}',           '',                         'topic',  '{}', 'certified'),
			  ($1, 'draft',       NULL,     'draft',              '訂單草稿', '{}',           '',                         'topic',  '{}', 'suggested')`,
			`INSERT INTO business.orders (tenant_id, dept_id, owner_id, customer_id, amount, status) VALUES ($1, 'sales', 'x', 'c1', 1, 'paid'), ($1, 'sales', 'x', 'c2', 1, 'paid'), ($1, 'sales', 'x', 'c3', 1, 'open')`,
		} {
			args := []any{tenant}
			if strings.Contains(q, "$2") {
				args = append(args, metric)
			}
			if _, err := tx.Exec(ctx, q, args...); err != nil {
				return err
			}
		}
		for _, d := range []struct {
			text string
			id   *string
		}{{"中秋禮金發放標準為每人三千元", &lexDoc}, {"多少 停車位 可以 申請 月租 費用 登記 表格 位置 期限", &vecDoc}} {
			if err := tx.QueryRow(ctx, `INSERT INTO authz.document_acl (tenant_id, s3_key, title, allow_depts) VALUES ($1, $2, $2, '{sales}') RETURNING doc_id::text`, tenant, tenant+"/"+d.text).Scan(d.id); err != nil {
				return err
			}
			v, _ := emb.Embed(ctx, []string{d.text})
			if _, err := tx.Exec(ctx, `INSERT INTO kb.chunks (doc_id, tenant_id, seq, content, embedding) VALUES ($1, $2, 0, $3, $4::vector)`, *d.id, tenant, d.text, pgvector.NewVector(v[0])); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), admin, seed, func(tx pgx.Tx) error {
			for _, q := range []string{`DELETE FROM authz.document_acl WHERE tenant_id = $1`, `DELETE FROM kb.concepts WHERE tenant_id = $1`,
				`DELETE FROM business.orders WHERE tenant_id = $1`, `DELETE FROM authz.subjects WHERE tenant_id = $1`} {
				_, _ = tx.Exec(context.Background(), q, tenant)
			}
			return nil
		})
	})

	reg, _ := tools.Load("../../tools.yaml")
	fa := &fakeAuthz{subjects: map[string]authz.Subject{"tok": {ID: alice, TenantID: tenant, DeptIDs: []string{"sales"}}}}
	svc := &Service{DB: pool, BizDB: pool, Tools: reg, Authz: fa, Audit: audit.Logger{Service: "gateway", Version: "test"}}
	svc.RegisterPlatform("search_docs", SearchDocs(emb))
	svc.RegisterPlatform("search_terms", SearchTerms)
	def, err := sources.OpenPlatform(ctx, os.Getenv("TEST_GATEWAY_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	srcs := &sources.Manager{Default: def}
	t.Cleanup(srcs.Close)
	svc.Register("run_metric", RunMetric(pool, srcs))
	invoke := func(tool string, args map[string]any) (*InvokeResponse, error) {
		return svc.Invoke(ctx, auth.Claims{}, "tok", httpx.NewUUID(), CallMeta{Channel: "agent"}, tool, args)
	}

	// --- search_terms
	terms := func(q string) (bool, map[string]map[string]any) {
		t.Helper()
		resp, err := invoke("search_terms", map[string]any{"query": q})
		if err != nil {
			t.Fatalf("search_terms %q: %v", q, err)
		}
		data := resp.Result.(map[string]any)
		out := map[string]map[string]any{}
		for _, x := range data["terms"].([]any) {
			m := x.(map[string]any)
			out[m["id"].(string)] = m
		}
		return data["matched"].(bool), out
	}
	ids := func(m map[string]map[string]any) []string {
		out := make([]string, 0, len(m))
		for id := range m {
			out = append(out, id)
		}
		slices.Sort(out)
		return out
	}
	subtree := []string{"order_count", "orders", "refund_rule", "tone"} // the entity, what hangs under it, and the root rule
	for _, q := range []string{
		"訂單",          // the query is part of a label
		"請問上個月的單子有多少", // a synonym is part of the query
		"這個月成交幾張單",    // an example question of the metric → its own node… plus root rule
		"退款規則",        // a rule → the subtree of the concept it governs
	} {
		matched, got := terms(q)
		want := subtree
		if q == "這個月成交幾張單" {
			want = []string{"order_count", "tone"}
		}
		if !matched || !slices.Equal(ids(got), want) {
			t.Errorf("search_terms %q: matched=%v ids=%v, want %v", q, matched, ids(got), want)
		}
	}
	_, got := terms("訂單")
	m := got["order_count"]
	if p := m["params"].([]any)[0].(map[string]any); p["name"] != "status" || p["required"] != false || m["examples"].([]any)[0] != "這個月成交幾張單" {
		t.Errorf("metric contract: %v", m)
	}
	if strings.Contains(strings.Join(ids(got), ","), "draft") {
		t.Error("an uncertified concept was returned")
	}
	if matched, _ := terms("還沒審核的問句"); matched {
		t.Error("a suggested example matched before an admin accepted it")
	}
	// no match → the whole certified tree as a pick-list: topics/entities shrink, metrics and rules keep their text
	matched, got := terms("完全不相干的句子")
	if matched || !slices.Equal(ids(got), []string{"leave", "order_count", "orders", "refund_rule", "tone"}) {
		t.Fatalf("no-match list: matched=%v ids=%v", matched, ids(got))
	}
	if _, full := got["orders"]["synonyms"]; full || got["refund_rule"]["description"] != "退款只算已付款的訂單" || got["order_count"]["params"] == nil {
		t.Errorf("no-match list shape: %v", got)
	}

	// --- run_metric
	rows := func(args map[string]any) []string { // "status=n" per row
		t.Helper()
		resp, err := invoke("run_metric", args)
		if err != nil {
			t.Fatalf("run_metric %v: %v", args, err)
		}
		var out []string
		for _, r := range resp.Result.(map[string]any)["rows"].([]any) {
			m := r.(map[string]any)
			out = append(out, fmt.Sprintf("%v=%v", m["status"], m["n"]))
		}
		return out
	}
	param := func(name, value string) []any { return []any{map[string]any{"name": name, "value": value}} }
	if r := rows(map[string]any{"metric": "order_count"}); !slices.Equal(r, []string{"paid=2"}) {
		t.Errorf("default parameter: %v", r)
	}
	if r := rows(map[string]any{"metric": "order_count", "params": param("status", "open")}); !slices.Equal(r, []string{"open=1"}) {
		t.Errorf("explicit parameter: %v", r)
	}
	for name, c := range map[string]struct {
		args map[string]any
		hint string
	}{
		"value not allowed": {map[string]any{"metric": "order_count", "params": param("status", "shipped")}, "已付款"},
		"unknown parameter": {map[string]any{"metric": "order_count", "params": param("region", "tw")}, "status"},
		"unknown metric":    {map[string]any{"metric": "no_such_metric"}, "search_terms"},
		"not a metric":      {map[string]any{"metric": "orders"}, "search_terms"},
	} {
		_, err := invoke("run_metric", c.args)
		var f *Failure
		if !errors.As(err, &f) || f.Status != 400 || !strings.Contains(f.Detail, c.hint) {
			t.Errorf("%s: want a 400 whose detail mentions %q, got %v", name, c.hint, err)
		}
	}

	// --- search_docs: the lexical pool decides the order when vectors point elsewhere
	first := func() string {
		t.Helper()
		resp, err := invoke("search_docs", map[string]any{"query": "中秋禮金 多少", "top_k": float64(2)})
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.ResourceIDs) != 2 {
			t.Fatalf("both documents expected, got %v", resp.ResourceIDs)
		}
		return resp.ResourceIDs[0]
	}
	defer func(w float64) { LexWeight = w }(LexWeight)
	LexWeight = 0
	if first() != vecDoc {
		t.Error("LexWeight 0 should rank by vectors only")
	}
	LexWeight = 1
	if first() != lexDoc {
		t.Error("a lexical match should outrank the vector neighbour")
	}
}
