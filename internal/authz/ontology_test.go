package authz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/sources"
)

// Ontology over HTTP against real PG: tree build (path), certify gate for users,
// label set-replace on a readable document, 404 on an unreadable one, YAML
// round trip, cascade delete.
func TestIntegrationOntology(t *testing.T) {
	url, auditorURL := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_AUDITOR_DATABASE_URL")
	if url == "" || auditorURL == "" {
		t.Skip("TEST_DATABASE_URL / TEST_AUDITOR_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	auditDB, err := pgxpool.New(ctx, auditorURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(auditDB.Close)

	run := httpx.NewUUID()[:8]
	tenant, admin, alice, bob := "t_"+run, "adm_"+run, "alice_"+run, "bob_"+run
	var docSales, docHR string
	seed := audit.ForService("test", httpx.NewUUID())
	if err := audit.WithContext(ctx, pool, seed, func(tx pgx.Tx) error {
		for _, q := range []string{
			`INSERT INTO authz.roles (id, tenant_id) SELECT 'platform_admin', $1 WHERE $2 <> '' AND $3 <> '' AND $4 <> '' ON CONFLICT DO NOTHING`,
			`INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ($2, $1, '{it}'), ($3, $1, '{sales}'), ($4, $1, '{hr}')`,
			`INSERT INTO authz.subject_roles (subject_id, role_id) SELECT $2, 'platform_admin' WHERE $1 <> '' AND $3 <> '' AND $4 <> ''`,
		} {
			if _, err := tx.Exec(ctx, q, tenant, admin, alice, bob); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		if err := tx.QueryRow(ctx, `INSERT INTO authz.document_acl (tenant_id, s3_key, title, allow_depts) VALUES ($1, $1 || '/dept/sales/a.md', 'a', '{sales}') RETURNING doc_id::text`, tenant).Scan(&docSales); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO authz.document_acl (tenant_id, s3_key, title, allow_depts) VALUES ($1, $1 || '/dept/hr/b.md', 'b', '{hr}') RETURNING doc_id::text`, tenant).Scan(&docHR)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), pool, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM kb.concepts WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.document_acl WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE id = ANY($1)`, []string{admin, alice, bob})
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.roles WHERE tenant_id = $1`, tenant)
			return nil
		})
	})

	svc := &Service{DB: pool, Audit: audit.Logger{Service: "authz", Version: "test"}}
	mux := http.NewServeMux()
	svc.AdminRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sub := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sub:")
			next.ServeHTTP(w, r.WithContext(auth.WithClaims(r.Context(), auth.Claims{Subject: sub, Tenant: tenant}, "")))
		})
	})
	srv := httptest.NewServer(httpx.RequestID(mux))
	defer srv.Close()

	call := func(as, method, path string, body any, hdr ...string) (int, map[string]any, []byte) {
		t.Helper()
		var rd io.Reader
		if s, ok := body.(string); ok {
			rd = strings.NewReader(s)
		} else if body != nil {
			b, _ := json.Marshal(body)
			rd = strings.NewReader(string(b))
		}
		req, _ := http.NewRequest(method, srv.URL+path, rd)
		req.Header.Set("Authorization", "Bearer sub:"+as)
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return res.StatusCode, out, raw
	}
	want := func(name string, got, exp int, out map[string]any) {
		t.Helper()
		if got != exp {
			t.Fatalf("%s: status %d want %d: %v", name, got, exp, out)
		}
	}
	items := func(out map[string]any) []any { return out["items"].([]any) }

	// tree: hr → hr.leave ; bad parent → 409 ; user cannot create
	st, out, _ := call(alice, "POST", "/v1/admin/concepts", map[string]any{"id": "hr", "label": "人資", "reason": "x"})
	want("alice create", st, 403, out)
	st, out, _ = call(admin, "POST", "/v1/admin/concepts", map[string]any{"id": "hr", "label": "人資", "synonyms": []string{"HR"}, "reason": "ONT-1"})
	want("create hr", st, 201, out)
	st, out, _ = call(admin, "POST", "/v1/admin/concepts", map[string]any{"id": "leave", "parent_id": "hr", "label": "請假", "status": "certified", "reason": "ONT-1"})
	want("create hr.leave", st, 201, out)
	if out["path"] != "hr.leave" || out["status"] != "certified" || out["certified_by"] != "user:"+admin {
		t.Fatalf("leave: %v", out)
	}
	st, out, _ = call(admin, "POST", "/v1/admin/concepts", map[string]any{"id": "x", "parent_id": "nope", "label": "x", "reason": "r"})
	want("bad parent", st, 409, out)

	// users see certified only; hr itself is still suggested
	st, out, _ = call(alice, "GET", "/v1/concepts", nil)
	want("alice concepts", st, 200, out)
	if n := len(items(out)); n != 1 {
		t.Fatalf("certified visible: %d want 1", n)
	}
	st, out, _ = call(admin, "GET", "/v1/admin/concepts", nil)
	want("admin concepts", st, 200, out)
	if n := len(items(out)); n != 2 {
		t.Fatalf("admin sees: %d want 2", n)
	}

	// labels: alice reads the sales doc → may label with a certified concept only
	st, out, _ = call(alice, "PUT", "/v1/me/documents/"+docSales+"/labels", map[string]any{"concept_ids": []string{"hr"}})
	want("uncertified label", st, 400, out)
	st, out, _ = call(alice, "PUT", "/v1/me/documents/"+docSales+"/labels", map[string]any{"concept_ids": []string{"leave"}})
	want("label sales doc", st, 200, out)
	st, out, _ = call(alice, "PUT", "/v1/me/documents/"+docHR+"/labels", map[string]any{"concept_ids": []string{"leave"}})
	want("label hr doc as alice", st, 404, out)
	st, out, _ = call(alice, "GET", "/v1/me/documents", nil)
	want("my documents", st, 200, out)
	docs := items(out)
	if len(docs) != 1 || len(docs[0].(map[string]any)["labels"].([]any)) != 1 {
		t.Fatalf("my documents: %v", docs)
	}
	// a model suggestion survives a manual set-replace, is accepted by listing it, and removed only via dismiss
	if err := audit.WithContext(ctx, pool, seed, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO kb.doc_labels (doc_id, tenant_id, concept_id, source) VALUES ($1, $2, 'leave', 'suggested') ON CONFLICT (doc_id, concept_id) DO UPDATE SET source = 'suggested'`, docSales, tenant)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	st, out, _ = call(alice, "PUT", "/v1/me/documents/"+docSales+"/labels", map[string]any{"concept_ids": []string{}})
	want("clear manual", st, 200, out)
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM kb.doc_labels WHERE doc_id = $1 AND source = 'suggested'`, docSales).Scan(&n); err != nil || n != 1 {
		t.Fatalf("suggestion after clear: %d %v (want 1)", n, err)
	}
	st, out, _ = call(alice, "PUT", "/v1/me/documents/"+docSales+"/labels", map[string]any{"concept_ids": []string{}, "dismiss": []string{"leave"}})
	want("dismiss", st, 200, out)
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM kb.doc_labels WHERE doc_id = $1`, docSales).Scan(&n); err != nil || n != 0 {
		t.Fatalf("labels after dismiss: %d %v", n, err)
	}

	// YAML export → import under a fresh id set is idempotent (2 upserts, no dupes)
	st, _, raw := call(admin, "GET", "/v1/admin/ontology/export", nil)
	if st != 200 || !strings.Contains(string(raw), "id: leave") || !strings.Contains(string(raw), "parent: hr") {
		t.Fatalf("export: %d %s", st, raw)
	}
	st, out, _ = call(admin, "PUT", "/v1/admin/ontology/import", string(raw), "X-Change-Reason", "re-import")
	want("import", st, 200, out)
	if out["imported"] != float64(2) {
		t.Fatalf("imported %v", out["imported"])
	}

	// certify via PATCH, then delete the root cascades to the child
	st, out, _ = call(admin, "PATCH", "/v1/admin/concepts/hr", map[string]any{"status": "certified", "reason": "ok"})
	want("certify hr", st, 200, out)
	st, out, _ = call(admin, "DELETE", "/v1/admin/concepts/hr", nil, "X-Change-Reason", "cleanup")
	want("delete hr", st, 204, out)
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM kb.concepts WHERE tenant_id = $1`, tenant).Scan(&n); err != nil || n != 0 {
		t.Fatalf("concepts after cascade: %d %v", n, err)
	}
	// audit trail: concept.certify + document.label events exist
	if err := auditDB.QueryRow(ctx, `SELECT count(*) FROM audit.events WHERE tenant_id = $1 AND action IN ('concept.certify','document.label','ontology.import')`, tenant).Scan(&n); err == nil && n < 3 {
		t.Fatalf("events: %d", n)
	}
}

// Certify-time dry plan (P20): needs TEST_GATEWAY_DATABASE_URL (gateway's role on the business PG).
func TestIntegrationPlanMetric(t *testing.T) {
	u := os.Getenv("TEST_GATEWAY_DATABASE_URL")
	if u == "" {
		t.Skip("TEST_GATEWAY_DATABASE_URL not set")
	}
	ctx := context.Background()
	def, err := sources.OpenPlatform(ctx, os.Getenv("TEST_GATEWAY_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Sources: &sources.Manager{Default: def}}
	t.Cleanup(svc.Sources.Close)
	metric := func(status, sql string) Concept {
		return Concept{ID: "m", Kind: "metric", Status: status, Mapping: map[string]any{"sql": sql}}
	}
	tables, ok, err := svc.metricTables(ctx, "t1", metric("certified", "SELECT count(*) FROM business.orders WHERE status = :status AND amount > :min::numeric"))
	if err != nil || !ok || !slices.Equal(tables, []string{"business.orders"}) {
		t.Fatalf("good metric: %v %v %v", tables, ok, err)
	}
	_, _, err = svc.metricTables(ctx, "t1", metric("certified", "SELECT sum(amout) FROM business.orders"))
	var d *Denied
	if !errors.As(err, &d) || d.Status != 400 || !strings.Contains(d.Detail, "amout") {
		t.Fatalf("misspelled column: %v", err)
	}
	if _, _, err := svc.metricTables(ctx, "t1", metric("certified", "SELECT 1 FROM business.no_such_table")); err == nil {
		t.Fatal("missing table accepted")
	}
	bad := Concept{ID: "m", Kind: "metric", Status: "certified", Mapping: map[string]any{"sql": "SELECT 1", "freshness_sql": "SELECT max(nope) FROM business.orders"}}
	if _, _, err := svc.metricTables(ctx, "t1", bad); err == nil {
		t.Fatal("freshness_sql not checked")
	}
	other := Concept{ID: "m", Kind: "metric", Status: "certified", Mapping: map[string]any{"sql": "SELECT 1", "source": "warehouse"}}
	if _, _, err := svc.metricTables(ctx, "t1", other); !errors.As(err, &d) || !strings.Contains(d.Detail, "warehouse") {
		t.Fatalf("unknown source: %v", err)
	}
	// a draft may be wrong; the check runs when it is certified
	if _, ok, err := svc.metricTables(ctx, "t1", metric("suggested", "SELECT sum(amout) FROM business.orders")); err != nil || ok {
		t.Fatalf("draft checked: %v", err)
	}
}
