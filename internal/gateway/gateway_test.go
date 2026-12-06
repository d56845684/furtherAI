package gateway

// Integration test: real PG (compose), fake authz. Verifies the RLS boundary
// end to end: same tool, same SQL, different subjects → different rows.
//   TEST_GATEWAY_DATABASE_URL=postgres://agent_gateway:dev@localhost:55432/postgres \
//   TEST_ADMIN_DATABASE_URL=postgres://postgres:pg@localhost:55432/postgres go test ./internal/gateway/

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/ikala/agent-platform/internal/tools"
)

type fakeAuthz struct {
	subjects map[string]authz.Subject // token → subject
	deny     map[string]*authz.Denied
	calls    []authz.AuthorizeRequest
}

func (f *fakeAuthz) Authorize(_ context.Context, token, _ string, req authz.AuthorizeRequest) (*authz.AuthorizeResponse, error) {
	f.calls = append(f.calls, req)
	if d := f.deny[token]; d != nil {
		return nil, d
	}
	s, ok := f.subjects[token]
	if !ok {
		return nil, errors.New("authz down")
	}
	return &authz.AuthorizeResponse{Allow: true, Subject: s, DecisionBasis: map[string]string{"role": "r", "perm": req.Tool + ":" + req.Action}, EvaluatedAt: time.Now()}, nil
}

func (f *fakeAuthz) Check(_ context.Context, token, _ string, req authz.CheckRequest) (*authz.CheckResponse, error) {
	if _, ok := f.subjects[token]; !ok {
		return nil, errors.New("authz down")
	}
	return &authz.CheckResponse{Allowed: req.ResourceIDs}, nil
}

func TestIntegrationGateway(t *testing.T) {
	gwURL, adminURL := os.Getenv("TEST_GATEWAY_DATABASE_URL"), os.Getenv("TEST_ADMIN_DATABASE_URL")
	if gwURL == "" || adminURL == "" {
		t.Skip("TEST_GATEWAY_DATABASE_URL / TEST_ADMIN_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	tenant, alice, bob := "t_"+run, "alice_"+run, "bob_"+run
	// seed orders as superuser with a system audit context (gateway role has no INSERT)
	seed := audit.ForService("test", httpx.NewUUID())
	err = audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO business.orders (tenant_id, dept_id, owner_id, customer_id, amount, status, card_last4, card_token) VALUES
			 ($1, 'sales', 'someone', 'c1', 100, 'paid',  '4242', 'tok_secret_1'),
			 ($1, 'sales', 'someone', 'c2', 200, 'open',  NULL,   NULL),
			 ($1, 'hr',    $3,        'c3', 300, 'paid',  NULL,   NULL),
			 ($1, 'hr',    'someone', 'c4', 400, 'open',  NULL,   NULL),
			 ($1, 'fin',   $2,        'c5', 500, 'paid',  NULL,   NULL),   -- alice owns it although not her dept
			 ('other_tenant', 'sales', 'someone', 'c6', 600, 'paid', NULL, NULL)`, tenant, alice, bob)
		return err
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), admin, seed, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), `DELETE FROM business.orders WHERE tenant_id IN ($1, 'other_tenant')`, tenant)
			return err
		})
	})

	reg, err := tools.Load("../../tools.yaml")
	if err != nil {
		t.Fatal(err)
	}
	fa := &fakeAuthz{
		subjects: map[string]authz.Subject{
			"tok-alice": {ID: alice, TenantID: tenant, DeptIDs: []string{"sales"}, Roles: []string{"sales_rep"}},
			"tok-bob":   {ID: bob, TenantID: tenant, DeptIDs: []string{"hr"}, Roles: []string{"hr_viewer"}},
		},
		deny: map[string]*authz.Denied{"tok-denied": {Code: authz.CodeNoPermission, Status: 403, Detail: "no"}},
	}
	svc := &Service{DB: pool, BizDB: pool, Tools: reg, Authz: fa, Audit: audit.Logger{Service: "gateway", Version: "test"}}
	svc.Register("query_orders", QueryOrders)
	if err := svc.Check(); err != nil {
		t.Fatal(err)
	}
	meta := CallMeta{Channel: "agent", AgentID: "doc_assistant", ChatID: "chat_" + run}

	invoke := func(token string, args map[string]any) (*InvokeResponse, string, error) {
		rid := httpx.NewUUID()
		resp, err := svc.Invoke(ctx, auth.Claims{Subject: "ignored-by-fake"}, token, rid, meta, "query_orders", args)
		return resp, rid, err
	}

	t.Run("alice sees sales dept + owned rows only", func(t *testing.T) {
		resp, rid, err := invoke("tok-alice", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.ResourceIDs) != 3 { // c1, c2 (sales), c5 (owner)
			t.Fatalf("alice rows = %d, want 3: %+v", len(resp.ResourceIDs), resp.Result)
		}
		var n int
		var ids []string
		if err := admin.QueryRow(ctx, `SELECT count(*), max(resource_ids) FROM audit.events WHERE request_id=$1 AND action='tool.invoke' AND outcome='success' AND channel='agent' AND agent_id='doc_assistant'`, rid).Scan(&n, &ids); err != nil || n != 1 || len(ids) != 3 {
			t.Fatalf("audit event: n=%d ids=%v err=%v", n, ids, err)
		}
	})

	t.Run("bob sees hr only", func(t *testing.T) {
		resp, _, err := invoke("tok-bob", map[string]any{"status": "paid"})
		if err != nil || len(resp.ResourceIDs) != 1 { // c3 only (c4 is open)
			t.Fatalf("bob rows = %+v, err=%v", resp, err)
		}
	})

	t.Run("other tenant never visible", func(t *testing.T) {
		resp, _, err := invoke("tok-alice", map[string]any{"customer_id": "c6"})
		if err != nil || len(resp.ResourceIDs) != 0 {
			t.Fatalf("cross-tenant leak: %+v err=%v", resp, err)
		}
	})

	t.Run("identity field in args rejected before authz", func(t *testing.T) {
		before := len(fa.calls)
		_, _, err := invoke("tok-alice", map[string]any{"user_id": bob})
		var f *Failure
		if !errors.As(err, &f) || f.Code != "validation.identity_field_forbidden" || len(fa.calls) != before {
			t.Fatalf("got %v (authz calls %d→%d)", err, before, len(fa.calls))
		}
	})

	t.Run("authz deny passes through", func(t *testing.T) {
		_, _, err := invoke("tok-denied", nil)
		var d *authz.Denied
		if !errors.As(err, &d) || d.Code != authz.CodeNoPermission {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("authz down fails closed", func(t *testing.T) {
		_, _, err := invoke("tok-unknown", nil)
		var f *Failure
		if !errors.As(err, &f) || f.Code != CodeAuthzUnavailable || f.Status != 503 {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("pool connection does not leak identity", func(t *testing.T) {
		// After alice's transaction returned its connection, a raw query with no
		// context must see nothing (RLS fail closed), not alice's rows.
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM business.orders`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("rows visible without context: %d err=%v", n, err)
		}
	})

	t.Run("truncation", func(t *testing.T) {
		svc.MaxResult = 300
		resp, _, err := invoke("tok-alice", nil)
		svc.MaxResult = 0
		if err != nil || !resp.Truncated || len(resp.Result.([]any)) >= 3 {
			t.Fatalf("got truncated=%v n=%d err=%v", resp.Truncated, len(resp.Result.([]any)), err)
		}
	})
}

func TestMetaHeadersRequireServiceToken(t *testing.T) {
	h := &HTTP{ServiceToken: "s3cret"}
	req := httptest.NewRequest(http.MethodPost, "/v1/tools/x", nil)
	req.Header.Set(HeaderChannel, "agent")
	req.Header.Set(HeaderAgentID, "doc_assistant")
	if m := h.meta(req); m.Channel != "api" || m.AgentID != "" {
		t.Fatalf("untrusted headers honoured: %+v", m)
	}
	req.Header.Set(HeaderServiceToken, "s3cret")
	if m := h.meta(req); m.Channel != "agent" || m.AgentID != "doc_assistant" {
		t.Fatalf("trusted headers ignored: %+v", m)
	}
	// mTLS: a verified client cert with CN=bff is proof too; other services are not
	req.Header.Del(HeaderServiceToken)
	peer := func(cn string) *tls.ConnectionState {
		return &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Subject: pkix.Name{CommonName: cn}}}}}
	}
	req.TLS = peer("gateway")
	if m := h.meta(req); m.AgentID != "" {
		t.Fatalf("non-bff peer trusted: %+v", m)
	}
	req.TLS = peer("bff")
	if m := h.meta(req); m.Channel != "agent" || m.AgentID != "doc_assistant" {
		t.Fatalf("bff peer cert not trusted: %+v", m)
	}
	if traceIDFrom("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01") != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatal("traceparent parse")
	}
}

func TestTruncate(t *testing.T) {
	items := make([]any, 100)
	for i := range items {
		items[i] = map[string]any{"i": i, "pad": "xxxxxxxxxxxxxxxxxxxx"}
	}
	out, tr := truncate(items, 500)
	if !tr || len(out.([]any)) == 0 || len(out.([]any)) >= 100 {
		t.Fatalf("truncate: %v %d", tr, len(out.([]any)))
	}
	if _, tr := truncate(items[:2], 500); tr {
		t.Fatal("small result truncated")
	}
}

func TestIntegrationSearchDocsRLS(t *testing.T) {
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
	tenant, alice, bob := "t_"+run, "alice_"+run, "bob_"+run
	emb := llm.FakeEmbedder{D: 1024}
	seed := audit.ForService("test", httpx.NewUUID())
	docs := []struct{ key, dept, text string }{
		{tenant + "/dept/sales/travel.md", "sales", "出差 報支 高鐵 商務艙 規定"},
		{tenant + "/dept/hr/leave.md", "hr", "特休 請假 流程 人資"},
	}
	var ids []string
	err = audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ($1, $3, '{sales}'), ($2, $3, '{hr}')`, alice, bob, tenant); err != nil {
			return err
		}
		for _, d := range docs {
			var id string
			if err := tx.QueryRow(ctx, `INSERT INTO authz.document_acl (tenant_id, s3_key, title, allow_depts) VALUES ($1, $2, $3, $4) RETURNING doc_id::text`,
				tenant, d.key, d.key, []string{d.dept}).Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
			v, _ := emb.Embed(ctx, []string{d.text})
			if _, err := tx.Exec(ctx, `INSERT INTO kb.chunks (doc_id, tenant_id, seq, content, embedding) VALUES ($1, $2, 0, $3, $4::vector)`, id, tenant, d.text, pgvector.NewVector(v[0])); err != nil {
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
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.document_acl WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE tenant_id = $1`, tenant)
			return nil
		})
	})

	reg, _ := tools.Load("../../tools.yaml")
	fa := &fakeAuthz{subjects: map[string]authz.Subject{
		"tok-alice": {ID: alice, TenantID: tenant, DeptIDs: []string{"sales"}},
		"tok-bob":   {ID: bob, TenantID: tenant, DeptIDs: []string{"hr"}},
	}}
	svc := &Service{DB: pool, BizDB: pool, Tools: reg, Authz: fa, Audit: audit.Logger{Service: "gateway", Version: "test"}}
	svc.RegisterPlatform("search_docs", SearchDocs(emb))

	search := func(token, q string) *InvokeResponse {
		resp, err := svc.Invoke(ctx, auth.Claims{}, token, httpx.NewUUID(), CallMeta{Channel: "agent"}, "search_docs", map[string]any{"query": q, "top_k": float64(5)})
		if err != nil {
			t.Fatalf("search as %s: %v", token, err)
		}
		return resp
	}
	// both users ask the same thing; RLS gives each only their department's document
	if r := search("tok-alice", "出差 報支 規定"); len(r.ResourceIDs) != 1 || r.ResourceIDs[0] != ids[0] {
		t.Fatalf("alice: %+v", r.ResourceIDs)
	}
	if r := search("tok-bob", "出差 報支 規定"); len(r.ResourceIDs) != 1 || r.ResourceIDs[0] != ids[1] {
		t.Fatalf("bob sees %v, want only hr doc %s", r.ResourceIDs, ids[1])
	}
	// revoke sales access → alice sees nothing, immediately
	_ = audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE authz.document_acl SET allow_depts = '{finance}' WHERE doc_id = $1`, ids[0])
		return err
	})
	if r := search("tok-alice", "出差"); len(r.ResourceIDs) != 0 {
		t.Fatalf("revocation not immediate: %v", r.ResourceIDs)
	}
}

// P17: classification drives what the model may see. Same reader, three
// documents: internal keeps the phone but loses the national id, confidential
// loses both, restricted loses the content entirely — and the audit row counts it.
func TestIntegrationDLP(t *testing.T) {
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
	docs := []struct{ key, class, text string }{
		{tenant + "/dept/hr/contacts.md", "internal", "薪資窗口 王小明 0912-345-678 身分證 A123456789"},
		{tenant + "/dept/hr/confidential/payroll.md", "confidential", "員工 李四 0987-654-321 li@example.com 卡號 4111 1111 1111 1111"},
		{tenant + "/dept/hr/restricted/board.md", "restricted", "董事會 併購 代號 鳳凰 機密"},
	}
	ids := map[string]string{}
	err = audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ($1, $2, '{hr}')`, alice, tenant); err != nil {
			return err
		}
		for _, d := range docs {
			var id string
			if err := tx.QueryRow(ctx, `INSERT INTO authz.document_acl (tenant_id, s3_key, title, allow_depts, classification) VALUES ($1, $2, $2, '{hr}', $3) RETURNING doc_id::text`,
				tenant, d.key, d.class).Scan(&id); err != nil {
				return err
			}
			ids[d.class] = id
			v, _ := emb.Embed(ctx, []string{d.text})
			if _, err := tx.Exec(ctx, `INSERT INTO kb.chunks (doc_id, tenant_id, seq, content, embedding) VALUES ($1, $2, 0, $3, $4::vector)`, id, tenant, d.text, pgvector.NewVector(v[0])); err != nil {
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
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.document_acl WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE tenant_id = $1`, tenant)
			return nil
		})
	})
	if _, err := admin.Exec(ctx, `INSERT INTO authz.document_acl (tenant_id, s3_key, allow_depts, classification) VALUES ($1, $1 || '/dept/hr/x.md', '{hr}', 'secret')`, tenant); err == nil {
		t.Fatal("unknown classification accepted")
	}

	reg, _ := tools.Load("../../tools.yaml")
	fa := &fakeAuthz{subjects: map[string]authz.Subject{"tok": {ID: alice, TenantID: tenant, DeptIDs: []string{"hr"}}}}
	svc := &Service{DB: pool, BizDB: pool, Tools: reg, Authz: fa, Audit: audit.Logger{Service: "gateway", Version: "test"}}
	svc.RegisterPlatform("search_docs", SearchDocs(emb))

	rid := httpx.NewUUID()
	resp, err := svc.Invoke(ctx, auth.Claims{}, "tok", rid, CallMeta{Channel: "agent"}, "search_docs", map[string]any{"query": "窗口 電話", "top_k": float64(5)})
	if err != nil {
		t.Fatal(err)
	}
	byDoc := map[string]map[string]any{}
	for _, h := range resp.Result.([]any) {
		m := h.(map[string]any)
		byDoc[m["doc_id"].(string)] = m
	}
	if len(byDoc) != 3 || len(resp.ResourceIDs) != 3 {
		t.Fatalf("expected all three documents (ACL allows), got %v", resp.ResourceIDs)
	}
	internal, conf, restr := byDoc[ids["internal"]]["content"].(string), byDoc[ids["confidential"]]["content"].(string), byDoc[ids["restricted"]]["content"].(string)
	if internal != "薪資窗口 王小明 0912-345-678 身分證 ***" {
		t.Errorf("internal: %q", internal)
	}
	if conf != "員工 李四 *** *** 卡號 ***" {
		t.Errorf("confidential: %q", conf)
	}
	if restr != withheldNote || byDoc[ids["restricted"]]["classification"] != "restricted" || byDoc[ids["restricted"]]["title"] == "" {
		t.Errorf("restricted: %v", byDoc[ids["restricted"]])
	}
	var masked, withheld int
	if err := admin.QueryRow(ctx, `SELECT (details->'dlp'->>'masked')::int, (details->'dlp'->>'withheld')::int FROM audit.events WHERE action='tool.invoke' AND request_id=$1::uuid`, rid).Scan(&masked, &withheld); err != nil {
		t.Fatalf("audit dlp details: %v", err)
	}
	if masked != 4 || withheld != 1 {
		t.Fatalf("audit dlp: masked=%d withheld=%d", masked, withheld)
	}
}

// Concepts boost, never filter: a document the LLM's concept guess missed must
// still come back, and an unknown concept id must not empty the result.
func TestIntegrationSearchConcepts(t *testing.T) {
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
	var rules, form string
	err = audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ($1, $2, '{hr}')`, alice, tenant); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO kb.concepts (tenant_id, id, path, label, status) VALUES ($1, 'retirement', 'retirement', '退休', 'certified')`, tenant); err != nil {
			return err
		}
		for _, d := range []struct {
			key, text string
			id        *string
		}{{"rules.pdf", "退職金 發給 任職 滿五年 舊制 辭職", &rules}, {"form.pdf", "退休 申請 表單 流程", &form}} {
			if err := tx.QueryRow(ctx, `INSERT INTO authz.document_acl (tenant_id, s3_key, title, allow_depts) VALUES ($1, $2, $2, '{hr}') RETURNING doc_id::text`, tenant, tenant+"/dept/hr/"+d.key).Scan(d.id); err != nil {
				return err
			}
			v, _ := emb.Embed(ctx, []string{d.text})
			if _, err := tx.Exec(ctx, `INSERT INTO kb.chunks (doc_id, tenant_id, seq, content, embedding) VALUES ($1, $2, 0, $3, $4::vector)`, *d.id, tenant, d.text, pgvector.NewVector(v[0])); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO kb.doc_labels (doc_id, tenant_id, concept_id, source) VALUES ($1, $2, 'retirement', 'manual')`, form, tenant)
		return err
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), admin, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.document_acl WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM kb.concepts WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE tenant_id = $1`, tenant)
			return nil
		})
	})

	reg, _ := tools.Load("../../tools.yaml")
	fa := &fakeAuthz{subjects: map[string]authz.Subject{"tok": {ID: alice, TenantID: tenant, DeptIDs: []string{"hr"}}}}
	svc := &Service{DB: pool, BizDB: pool, Tools: reg, Authz: fa, Audit: audit.Logger{Service: "gateway", Version: "test"}}
	svc.RegisterPlatform("search_docs", SearchDocs(emb))
	search := func(concepts ...string) []string {
		args := map[string]any{"query": "退職金 發給 任職 滿五年 舊制 辭職", "top_k": float64(5)}
		if concepts != nil {
			cs := make([]any, len(concepts))
			for i, c := range concepts {
				cs[i] = c
			}
			args["concepts"] = cs
		}
		resp, err := svc.Invoke(ctx, auth.Claims{}, "tok", httpx.NewUUID(), CallMeta{Channel: "agent"}, "search_docs", args)
		if err != nil {
			t.Fatal(err)
		}
		return resp.ResourceIDs
	}
	has := func(ids []string, want string) bool {
		for _, id := range ids {
			if id == want {
				return true
			}
		}
		return false
	}
	// the unlabeled rules document is the best match; a concept the LLM picked must not hide it
	if ids := search("retirement"); !has(ids, rules) || !has(ids, form) {
		t.Fatalf("concept filter hid a document: %v (rules=%s form=%s)", ids, rules, form)
	}
	if ids := search("no_such_concept"); !has(ids, rules) {
		t.Fatalf("unknown concept emptied the result: %v", ids)
	}
	if ids := search(); !has(ids, rules) {
		t.Fatalf("plain search: %v", ids)
	}
}
