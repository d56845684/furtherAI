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
	"github.com/ikala/agent-platform/internal/tools"
)

// Admin + audit API over HTTP against real PG: role gate, reason → record_changes,
// set-replace diffs, If-Match, tenant scoping, audit.query self-logging.
func TestIntegrationAdmin(t *testing.T) {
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
	tenant, admin, alice, other := "t_"+run, "adm_"+run, "alice_"+run, "o_"+run
	seed := audit.ForService("test", httpx.NewUUID())
	if err := audit.WithContext(ctx, pool, seed, func(tx pgx.Tx) error {
		for _, q := range []string{
			`INSERT INTO authz.roles (id, tenant_id) SELECT r, $1 FROM unnest('{platform_admin,auditor}'::text[]) r WHERE $2 <> '' AND $3 <> '' AND $4 <> '' ON CONFLICT DO NOTHING`,
			`INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ($2, $1, '{it}'), ($3, $1, '{sales}'), ($4, 'other_' || $1, '{x}')`,
			`INSERT INTO authz.subject_roles (subject_id, role_id) SELECT $2, r FROM unnest('{platform_admin,auditor}'::text[]) r WHERE $1 <> '' AND $3 <> '' AND $4 <> ''`,
		} {
			if _, err := tx.Exec(ctx, q, tenant, admin, alice, other); err != nil {
				return fmt.Errorf("%s: %w", q, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), pool, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE id = ANY($1)`, []string{admin, alice, other})
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.roles WHERE tenant_id = $1 AND id <> 'platform_admin' AND id <> 'auditor'`, tenant)
			return nil
		})
	})

	svc := &Service{DB: pool, AuditDB: auditDB, Audit: audit.Logger{Service: "authz", Version: "test"}}
	mux := http.NewServeMux()
	// stub verifier: token "sub:<id>" → claims
	svc.AdminRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sub := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sub:")
			ten := tenant
			if sub == other {
				ten = "other_" + tenant
			}
			next.ServeHTTP(w, r.WithContext(auth.WithClaims(r.Context(), auth.Claims{Subject: sub, Tenant: ten}, "")))
		})
	})
	srv := httptest.NewServer(httpx.RequestID(mux))
	defer srv.Close()

	call := func(as, method, path string, body any, hdr ...string) (int, map[string]any, http.Header) {
		t.Helper()
		var rd io.Reader
		if body != nil {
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
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out, res.Header
	}
	want := func(name string, got, exp int, out map[string]any) {
		t.Helper()
		if got != exp {
			t.Fatalf("%s: status %d want %d: %v", name, got, exp, out)
		}
	}

	// non-admin → 403 admin_required, audited as a deny
	st, out, _ := call(alice, "GET", "/v1/admin/roles", nil)
	want("alice list roles", st, 403, out)
	if out["reason_code"] != CodeAdminRequired {
		t.Fatalf("reason %v", out["reason_code"])
	}

	// agent tool lists (P28): admin only to change, reason required, set-replace with versions
	ag := "ag_" + run
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), pool, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.agent_tools WHERE agent_id = $1`, ag)
			return nil
		})
	})
	put := func(as string, body map[string]any) (int, map[string]any) {
		st, out, _ := call(as, "PUT", "/v1/admin/agents/"+ag+"/tools", body)
		return st, out
	}
	st, out = put(alice, map[string]any{"tools": []any{}, "reason": "x"})
	want("alice put agent tools", st, 403, out)
	st, out = put(admin, map[string]any{"tools": []any{map[string]any{"tool": "search_docs"}}})
	want("agent tools without reason", st, 400, out)
	st, out = put(admin, map[string]any{"tools": []any{map[string]any{"tool": "search_docs", "version": "latest"}}, "reason": "OPS-2"})
	want("agent tools bad version", st, 400, out)
	st, out = put(admin, map[string]any{"tools": []any{map[string]any{"tool": "search_docs"}, map[string]any{"tool": "search_terms"}}, "reason": "OPS-2"})
	want("agent tools grant", st, 200, out)
	st, out = put(admin, map[string]any{"tools": []any{map[string]any{"tool": "search_docs", "version": "v2"}}, "reason": "OPS-3"})
	want("agent tools pin + revoke", st, 200, out)
	st, out, _ = call(alice, "GET", "/v1/agents/tools", nil) // any user may read the lists
	want("alice reads agent tools", st, 200, out)
	if got, _ := json.Marshal(out["agents"].(map[string]any)[ag]); string(got) != `[{"tool":"search_docs","version":"v2"}]` {
		t.Fatalf("agent tools = %s", got)
	}

	// agent definitions (P29): create → update → stale save refused → rollback makes a new version
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), pool, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.agents WHERE id = $1`, ag)
			return nil
		})
	})
	agent := func(as string, body map[string]any) (int, map[string]any) {
		st, out, _ := call(as, "PUT", "/v1/admin/agents/"+ag, body)
		return st, out
	}
	st, out = agent(alice, map[string]any{"instruction": "x", "reason": "r"})
	want("alice saves an agent", st, 403, out)
	st, out = agent(admin, map[string]any{"instruction": "第一版提示詞", "enabled": true})
	want("agent without reason", st, 400, out)
	st, out = agent(admin, map[string]any{"instruction": "", "reason": "r"})
	want("agent without instruction", st, 400, out)
	st, out = agent(admin, map[string]any{"instruction": "x", "model": "bad model!", "reason": "r"})
	want("agent with a bad model alias", st, 400, out)
	st, out = agent(admin, map[string]any{"description": "測試", "instruction": "第一版提示詞", "enabled": true, "reason": "建立"})
	want("agent create", st, 200, out)
	st, out = agent(admin, map[string]any{"instruction": "第二版提示詞", "model": "agent-fast", "max_turns": 5, "enabled": true, "version": 1, "reason": "調整"})
	want("agent update", st, 200, out)
	if out["version"] != float64(2) {
		t.Fatalf("version after update: %v", out)
	}
	st, out = agent(admin, map[string]any{"instruction": "過期的編輯", "enabled": true, "version": 1, "reason": "x"})
	want("stale agent save", st, 409, out)
	st, out, _ = call(admin, "POST", "/v1/admin/agents/"+ag+"/rollback", map[string]any{"version": 9, "reason": "x"})
	want("rollback to a missing version", st, 404, out)
	st, out, _ = call(admin, "POST", "/v1/admin/agents/"+ag+"/rollback", map[string]any{"version": 1, "reason": "新版答得比較差"})
	want("rollback", st, 200, out)
	if out["version"] != float64(3) || out["instruction"] != "第一版提示詞" || out["model"] != "" {
		t.Fatalf("after rollback: %v", out)
	}
	st, out, _ = call(admin, "GET", "/v1/admin/agents/"+ag+"/versions", nil)
	want("agent versions", st, 200, out)
	if vs := out["versions"].([]any); len(vs) != 3 || vs[0].(map[string]any)["reason"] != "新版答得比較差" || vs[1].(map[string]any)["instruction"] != "第二版提示詞" {
		t.Fatalf("versions: %v", out)
	}
	// visibility (P36): defs is filtered by the caller's roles; platform_admin sees everything; a rollback leaves it alone
	sees := func(as string) bool {
		st, out, _ := call(as, "GET", "/v1/agents/defs", nil) // bff reads definitions with the user's token
		want("defs", st, 200, out)
		return slices.ContainsFunc(out["agents"].([]any), func(a any) bool { return a.(map[string]any)["id"] == ag })
	}
	if !sees(alice) {
		t.Fatal("an agent without allow_roles is hidden from alice")
	}
	st, out = agent(admin, map[string]any{"instruction": "第一版提示詞", "enabled": true, "version": 3, "allow_roles": []string{"no_such_role"}, "reason": "限縮"})
	want("restrict agent", st, 200, out)
	st, out, _ = call(admin, "POST", "/v1/admin/agents/"+ag+"/rollback", map[string]any{"version": 2, "reason": "退回不改可見範圍"})
	want("rollback keeps allow_roles", st, 200, out)
	if sees(alice) || !sees(admin) || len(out["allow_roles"].([]any)) != 1 {
		t.Fatalf("restricted agent: alice sees it = %v, admin sees it = %v, after rollback %v", sees(alice), sees(admin), out["allow_roles"])
	}
	st, out = agent(admin, map[string]any{"instruction": "x", "enabled": true, "version": 5, "allow_roles": []string{}, "reason": "開放"})
	want("open agent", st, 200, out)
	if !sees(alice) {
		t.Fatal("an agent opened to everyone is still hidden")
	}
	st, out, _ = call(admin, "PUT", "/v1/admin/agents/mcp", map[string]any{"instruction": "x", "reason": "r"})
	want("reserved agent id", st, 400, out)

	// skills (P47): admin-only CRUD with a reason; /v1/skills hands a caller the enabled skills their roles allow
	sk := "sk-" + strings.ToLower(strings.ReplaceAll(run, "_", "-"))
	skill := func(as string, body map[string]any) (int, map[string]any) {
		st, out, _ := call(as, "PUT", "/v1/admin/skills/"+sk, body)
		return st, out
	}
	has := func(as string) bool {
		st, out, _ := call(as, "GET", "/v1/skills", nil)
		want("usable skills", st, 200, out)
		return slices.ContainsFunc(out["skills"].([]any), func(x any) bool { return x.(map[string]any)["id"] == sk })
	}
	st, out = skill(alice, map[string]any{"description": "d", "body": "b", "reason": "r"})
	want("skill by a non-admin", st, 403, out)
	st, out = skill(admin, map[string]any{"description": "d", "body": "b"})
	want("skill without a reason", st, 400, out)
	st, out = skill(admin, map[string]any{"description": "d", "body": "", "reason": "r"})
	want("skill without a body", st, 400, out)
	st, out, _ = call(admin, "PUT", "/v1/admin/skills/Bad_Name", map[string]any{"description": "d", "body": "b", "reason": "r"})
	want("skill with a bad id", st, 400, out)
	st, out = skill(admin, map[string]any{"description": "請假怎麼算", "body": "第一版作法", "agents": []string{ag}, "reason": "建立"})
	want("create skill", st, 200, out)
	if out["enabled"] != true || !has(alice) {
		t.Fatalf("a new skill is off or hidden: %v", out)
	}
	st, out = skill(admin, map[string]any{"description": "請假怎麼算", "body": "第二版作法", "agents": []string{ag}, "allow_roles": []string{"no_such_role"}, "reason": "限縮"})
	want("update skill", st, 200, out)
	if has(alice) || !has(admin) {
		t.Fatalf("restricted skill: alice has it = %v, admin has it = %v", has(alice), has(admin))
	}
	st, out, _ = call(admin, "GET", "/v1/admin/skills/"+sk, nil)
	want("read skill", st, 200, out)
	if out["body"] != "第二版作法" {
		t.Fatalf("skill after update: %v", out)
	}
	st, out, _ = call(alice, "GET", "/v1/admin/skills", nil)
	want("skill list by a non-admin", st, 403, out)
	st, out, _ = call(admin, "GET", "/v1/admin/skills?limit=500", nil)
	want("skill list", st, 200, out)
	st, out = skill(admin, map[string]any{"description": "d", "body": "b", "enabled": false, "reason": "停用"})
	want("disable skill", st, 200, out)
	if has(admin) {
		t.Fatal("a disabled skill is still handed out")
	}
	// upload (P50): a SKILL.md replaces the text and leaves reach and on/off alone; a new one arrives switched off
	md := "---\nname: " + sk + "\ndescription: >\n  上傳的說明\n  第二行\n---\n\n# 作法\n上傳的內容\n"
	st, out, _ = call(admin, "POST", "/v1/admin/skills/import", map[string]any{"skill_md": md, "reason": "上傳"})
	want("import over an existing skill", st, 200, out)
	if out["created"] != false || out["enabled"] != false || out["body"] != "# 作法\n上傳的內容" || out["description"] != "上傳的說明 第二行" {
		t.Fatalf("imported skill: %v", out)
	}
	st, out, _ = call(admin, "POST", "/v1/admin/skills/import", map[string]any{"skill_md": "no frontmatter", "reason": "r"})
	want("import without frontmatter", st, 400, out)
	st, out, _ = call(admin, "POST", "/v1/admin/skills/import", map[string]any{"skill_md": "---\nname: Bad Name\ndescription: d\n---\nb", "reason": "r"})
	want("import with a bad name", st, 400, out)
	st, out, _ = call(alice, "POST", "/v1/admin/skills/import", map[string]any{"skill_md": md, "reason": "r"})
	want("import by a non-admin", st, 403, out)
	st, out, _ = call(admin, "DELETE", "/v1/admin/skills/"+sk, nil, "X-Change-Reason", "重來")
	want("delete before a fresh import", st, 204, out)
	st, out, _ = call(admin, "POST", "/v1/admin/skills/import", map[string]any{"skill_md": md, "reason": "上傳"})
	want("import a new skill", st, 200, out)
	if out["created"] != true || out["enabled"] != false || has(admin) {
		t.Fatalf("a newly imported skill is live: %v", out)
	}
	// tools (P51): declared tools must be in the catalog; what saving lets through comes back as issues
	if svc.Tools, err = tools.Load("../../tools.yaml"); err != nil {
		t.Fatal(err)
	}
	st, out = skill(admin, map[string]any{"description": "d", "body": "b", "tools": []string{"no_such_tool"}, "reason": "r"})
	want("skill with a tool that is not in the catalog", st, 400, out)
	if out["reason_code"] != "skill.tool_unknown" {
		t.Fatalf("unknown tool: %v", out)
	}
	st, out = skill(admin, map[string]any{"description": "d", "body": "先用 search_terms 找概念，再用 serch_docs 查文件，欄位 order_id 照填", "tools": []string{"search_evidence"}, "agents": []string{ag}, "reason": "r"})
	want("skill with tools", st, 200, out)
	iss, _ := out["issues"].(map[string]any)
	if fmt.Sprint(iss["missing"]) != "map["+ag+":[search_evidence]]" || fmt.Sprint(iss["undeclared"]) != "[search_terms]" || fmt.Sprint(iss["typos"]) != "map[serch_docs:search_docs]" {
		t.Fatalf("issues: %v", iss)
	}
	st, out, _ = call(admin, "GET", "/v1/admin/skills?limit=500", nil)
	want("skill list with issues", st, 200, out)
	if !slices.ContainsFunc(out["items"].([]any), func(x any) bool { k := x.(map[string]any); return k["id"] == sk && k["issues"] != nil }) {
		t.Fatal("the list does not carry the skill's issues")
	}
	st, out, _ = call(admin, "POST", "/v1/admin/skills/import", map[string]any{"skill_md": "---\nname: " + sk + "\ndescription: d\nallowed-tools: search_docs Bash(git:*)\n---\n用 search_docs 查", "reason": "r"})
	want("import with allowed-tools", st, 200, out)
	if fmt.Sprint(out["tools"]) != "[search_docs]" || fmt.Sprint(out["unknown_tools"]) != "[Bash]" {
		t.Fatalf("allowed-tools: tools %v, unknown %v", out["tools"], out["unknown_tools"])
	}
	st, out, _ = call(admin, "POST", "/v1/admin/skills/import", map[string]any{"skill_md": md, "reason": "r"})
	want("import without allowed-tools", st, 200, out)
	if fmt.Sprint(out["tools"]) != "[search_docs]" {
		t.Fatalf("an upload that states no tools dropped the list: %v", out["tools"])
	}
	svc.Tools = nil
	st, out, _ = call(admin, "DELETE", "/v1/admin/skills/"+sk, nil)
	want("delete skill without a reason", st, 400, out)
	st, out, _ = call(admin, "DELETE", "/v1/admin/skills/"+sk, nil, "X-Change-Reason", "不用了")
	want("delete skill", st, 204, out)
	st, out, _ = call(admin, "GET", "/v1/admin/skills/"+sk, nil)
	want("deleted skill", st, 404, out)

	// create role, missing reason → 400; with reason → 201 + ETag
	role := "r_" + run
	st, out, _ = call(admin, "POST", "/v1/admin/roles", map[string]any{"id": role})
	want("create without reason", st, 400, out)
	st, out, h := call(admin, "POST", "/v1/admin/roles", map[string]any{"id": role, "description": "test", "reason": "OPS-1"})
	want("create", st, 201, out)
	if h.Get("ETag") != `"1"` || out["created_by"] != "user:"+admin {
		t.Fatalf("etag %q created_by %v", h.Get("ETag"), out["created_by"])
	}
	st, out, _ = call(admin, "POST", "/v1/admin/roles", map[string]any{"id": role, "reason": "again"})
	want("duplicate", st, 409, out)

	// permissions: replace, stale If-Match, record_changes carries reason/channel
	perms := []map[string]any{{"tool": "search_docs", "action": "read"}, {"tool": "query_orders", "action": "read"}}
	st, out, h = call(admin, "PUT", "/v1/admin/roles/"+role+"/permissions", map[string]any{"permissions": perms, "reason": "grant read"}, "If-Match", `"1"`)
	want("put perms", st, 200, out)
	if h.Get("ETag") != `"2"` || len(out["permissions"].([]any)) != 2 {
		t.Fatalf("after put: etag %q %v", h.Get("ETag"), out)
	}
	st, out, _ = call(admin, "PUT", "/v1/admin/roles/"+role+"/permissions", map[string]any{"permissions": perms[:1], "reason": "stale"}, "If-Match", `"1"`)
	want("stale if-match", st, 412, out)
	st, out, _ = call(admin, "PUT", "/v1/admin/roles/"+role+"/permissions", map[string]any{"permissions": perms[:1], "reason": "revoke orders"})
	want("revoke", st, 200, out)
	var n int
	var reason, channel string
	if err := auditDB.QueryRow(ctx, `SELECT count(*), max(reason), max(channel) FROM audit.record_changes WHERE table_name = 'authz.role_permissions' AND row_pk->>'role_id' = $1 AND op = 'DELETE'`, role).Scan(&n, &reason, &channel); err != nil || n != 1 || reason != "revoke orders" || channel != "admin" {
		t.Fatalf("record_changes: n=%d reason=%q channel=%q err=%v", n, reason, channel, err)
	}

	// subject roles: unknown role → 400; replace → alice gets the role; tenant scoping
	st, out, _ = call(admin, "PUT", "/v1/admin/subjects/"+alice+"/roles", map[string]any{"role_ids": []string{"nope_" + run}, "reason": "x"})
	want("unknown role", st, 400, out)
	st, out, _ = call(admin, "PUT", "/v1/admin/subjects/"+alice+"/roles", map[string]any{"role_ids": []string{role}, "reason": "HR-1"})
	want("grant role", st, 200, out)
	st, out, _ = call(admin, "GET", "/v1/admin/subjects/"+other, nil)
	want("other tenant subject", st, 404, out)
	st, out, _ = call(admin, "GET", "/v1/admin/subjects?role_id="+role, nil)
	want("list by role", st, 200, out)
	if items := out["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != alice {
		t.Fatalf("list by role: %v", out)
	}
	// authz decision reflects the grant immediately
	if resp, err := svc.Authorize(ctx, auth.Claims{Subject: alice, Tenant: tenant}, audit.ForUser(alice, tenant, nil, httpx.NewUUID()), AuthorizeRequest{Tool: "search_docs", Action: "read"}); err != nil || !resp.Allow {
		t.Fatalf("authorize after grant: %+v %v", resp, err)
	}

	// disable → subject.disable event; authorize now denies
	st, out, _ = call(admin, "PATCH", "/v1/admin/subjects/"+alice, map[string]any{"disabled": true, "reason": "HR-2"})
	want("disable", st, 200, out)
	if _, err := svc.Authorize(ctx, auth.Claims{Subject: alice, Tenant: tenant}, audit.ForUser(alice, tenant, nil, httpx.NewUUID()), AuthorizeRequest{Tool: "search_docs", Action: "read"}); err == nil {
		t.Fatal("disabled subject still authorized")
	}

	// audit query: events for this run, by actor; the query itself is logged
	from, to := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	st, out, _ = call(admin, "GET", "/v1/audit/events?from="+from+"&to="+to+"&actor_id=user:"+admin+"&limit=3", nil)
	want("audit events", st, 200, out)
	items := out["items"].([]any)
	if len(items) != 3 || out["next_cursor"] == nil {
		t.Fatalf("page: %d items cursor %v", len(items), out["next_cursor"])
	}
	actions := map[string]bool{}
	for cur := ""; ; {
		st, out, _ = call(admin, "GET", "/v1/audit/events?from="+from+"&to="+to+"&actor_id=user:"+admin+"&limit=3&cursor="+cur, nil)
		want("audit page", st, 200, out)
		for _, it := range out["items"].([]any) {
			actions[it.(map[string]any)["action"].(string)] = true
		}
		if out["next_cursor"] == nil {
			break
		}
		cur = out["next_cursor"].(string)
	}
	for _, a := range []string{"role.create", "role_permission.grant", "role_permission.revoke", "subject_role.grant", "subject.disable", "audit.query"} {
		if !actions[a] {
			t.Fatalf("missing action %s in %v", a, actions)
		}
	}
	st, out, _ = call(admin, "GET", "/v1/audit/changes?from="+from+"&to="+to+"&table_name=authz.roles&row_pk="+`{"id":"`+role+`"}`, nil)
	want("audit changes", st, 200, out)
	if len(out["items"].([]any)) < 1 || out["masked"] != true {
		t.Fatalf("changes: %v", out)
	}
	st, out, _ = call(admin, "GET", "/v1/audit/events?from=bad&to="+to, nil)
	want("bad range", st, 400, out)
	st, out, _ = call(alice, "GET", "/v1/audit/events?from="+from+"&to="+to, nil)
	want("alice audit", st, 403, out)

	// grants (P52): a critical tool needs the caller's own grant on top of the role — no role stands in for it
	if svc.Tools, err = tools.Parse([]byte("- name: run_code\n  description: d\n  action: write\n  resource_type: sandbox\n  risk: critical\n  input_schema: {type: object, additionalProperties: false, properties: {}}\n" +
		"- name: search_docs\n  description: d\n  action: read\n  resource_type: document\n  risk: low\n  input_schema: {type: object, additionalProperties: false, properties: {}}\n")); err != nil {
		t.Fatal(err)
	}
	st, out, _ = call(admin, "PUT", "/v1/admin/roles/"+role+"/permissions", map[string]any{"permissions": []map[string]string{{"tool": "run_code", "action": "write"}}, "reason": "r"})
	want("role with the critical tool", st, 200, out)
	st, out, _ = call(admin, "PUT", "/v1/admin/subjects/"+alice+"/roles", map[string]any{"role_ids": []string{role}, "reason": "r"})
	want("alice gets the role", st, 200, out)
	st, out, _ = call(admin, "PATCH", "/v1/admin/subjects/"+alice, map[string]any{"disabled": false, "reason": "r"}) // disabled earlier in this test
	want("alice enabled", st, 200, out)
	if err := audit.WithContext(ctx, pool, seed, func(tx pgx.Tx) error { // the admin too, next to the seeded roles
		_, err := tx.Exec(ctx, `INSERT INTO authz.subject_roles (subject_id, role_id) VALUES ($1, $2)`, admin, role)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// the decision itself, as gateway asks for it: "" = allowed, otherwise the denial's code; and the grant it rested on
	runCode := func(as string) (code, grant string) {
		t.Helper()
		resp, err := svc.Authorize(ctx, auth.Claims{Subject: as, Tenant: tenant}, audit.ForUser(as, tenant, nil, httpx.NewUUID()), AuthorizeRequest{Tool: "run_code", Action: "write"})
		var d *Denied
		if errors.As(err, &d) {
			return d.Code, ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return "", resp.DecisionBasis["grant"]
	}
	offered := func(as string) bool {
		t.Helper()
		list, err := svc.AllowedTools(ctx, auth.Claims{Subject: as, Tenant: tenant}, audit.ForUser(as, tenant, nil, httpx.NewUUID()))
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(list, "run_code")
	}
	if code, _ := runCode(alice); code != CodeGrantRequired || offered(alice) {
		t.Fatalf("critical tool without a grant: %q, offered = %v", code, offered(alice))
	}
	if code, _ := runCode(admin); code != CodeGrantRequired {
		t.Fatalf("platform_admin passed without a grant: %q", code)
	}
	grant := func(as string, body map[string]any) (int, map[string]any) {
		st, out, _ := call(as, "POST", "/v1/admin/tool-grants", body)
		return st, out
	}
	st, out = grant(alice, map[string]any{"subject_id": admin, "tool": "run_code", "days": 7, "reason": "r"})
	want("grant by a non-admin", st, 403, out)
	st, out = grant(admin, map[string]any{"subject_id": admin, "tool": "run_code", "days": 7, "reason": "r"})
	want("grant to yourself", st, 403, out)
	st, out = grant(admin, map[string]any{"subject_id": alice, "tool": "search_docs", "days": 7, "reason": "r"})
	want("grant for an ordinary tool", st, 400, out)
	st, out = grant(admin, map[string]any{"subject_id": alice, "tool": "run_code", "days": 7})
	want("grant without a reason", st, 400, out)
	st, out = grant(admin, map[string]any{"subject_id": alice, "tool": "run_code", "days": 400, "reason": "r"})
	want("grant for too long", st, 400, out)
	st, out = grant(admin, map[string]any{"subject_id": other, "tool": "run_code", "days": 7, "reason": "r"})
	want("grant across tenants", st, 404, out)
	st, out = grant(admin, map[string]any{"subject_id": alice, "tool": "run_code", "days": 7, "reason": "資料分析專案"})
	want("grant", st, 201, out)
	gid := out["id"].(string)
	if code, g := runCode(alice); code != "" || g != gid || !offered(alice) {
		t.Fatalf("critical tool with a grant: %q, grant %q, offered = %v", code, g, offered(alice))
	}
	st, out, _ = call(admin, "GET", "/v1/admin/tool-grants", nil)
	want("grant list", st, 200, out)
	if len(out["items"].([]any)) != 1 {
		t.Fatalf("grant list: %v", out)
	}
	st, out, _ = call(admin, "DELETE", "/v1/admin/tool-grants/"+gid, nil)
	want("revoke without a reason", st, 400, out)
	st, out, _ = call(admin, "DELETE", "/v1/admin/tool-grants/"+gid, nil, "X-Change-Reason", "專案結束")
	want("revoke", st, 204, out)
	if code, _ := runCode(alice); code != CodeGrantRequired {
		t.Fatalf("revoked grant still works: %q", code)
	}
	st, out, _ = call(admin, "DELETE", "/v1/admin/tool-grants/"+gid, nil, "X-Change-Reason", "again")
	want("revoke twice", st, 404, out)
	st, out = grant(admin, map[string]any{"subject_id": alice, "tool": "run_code", "days": 1, "reason": "過期測試"})
	want("second grant", st, 201, out)
	if err := audit.WithContext(ctx, pool, seed, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE authz.tool_grants SET expires_at = now() - interval '1 minute' WHERE id = $1::uuid`, out["id"])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code, _ := runCode(alice); code != CodeGrantRequired {
		t.Fatalf("expired grant still works: %q", code)
	}
	svc.Tools = nil

	// delete role: reason via header; cascades
	st, out, _ = call(admin, "DELETE", "/v1/admin/roles/"+role, nil)
	want("delete without reason", st, 400, out)
	st, out, _ = call(admin, "DELETE", "/v1/admin/roles/"+role, nil, "X-Change-Reason", "cleanup")
	want("delete", st, 204, out)
	st, out, _ = call(admin, "GET", "/v1/admin/roles/"+role, nil)
	want("gone", st, 404, out)
}
