package authz

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/httpx"
)

// SCIM over HTTP against real PG: token gate, user create/filter/patch
// active/delete=disable, group create/patch add+remove → dept_ids.
func TestIntegrationSCIM(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	run := httpx.NewUUID()[:8]
	tenant := "t_" + run
	seed := audit.ForService("test", httpx.NewUUID())
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), pool, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE tenant_id = $1`, tenant)
			return nil
		})
	})

	svc := &Service{DB: pool, Audit: audit.Logger{Service: "authz", Version: "test"}}
	mux := http.NewServeMux()
	(&SCIM{Svc: svc, Token: "tok-" + run, Tenant: tenant, Base: "http://x/scim/v2"}).Routes(mux)
	srv := httptest.NewServer(httpx.RequestID(mux))
	defer srv.Close()

	call := func(method, path string, body any, token string) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = strings.NewReader(string(b))
		}
		req, _ := http.NewRequest(method, srv.URL+path, rd)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/scim+json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	tok := "tok-" + run
	want := func(name string, got, exp int, out map[string]any) {
		t.Helper()
		if got != exp {
			t.Fatalf("%s: status %d want %d: %v", name, got, exp, out)
		}
	}

	st, out := call("GET", "/scim/v2/Users", nil, "wrong")
	want("bad token", st, 401, out)

	// create with externalId = the IdP sub
	ext := "u_" + run
	st, out = call("POST", "/scim/v2/Users", map[string]any{"schemas": []string{userSchem}, "externalId": ext, "userName": "carol@example.com", "name": map[string]any{"givenName": "Carol", "familyName": "Chen"},
		"emails": []map[string]any{{"value": "carol@example.com", "primary": true}}, "active": true}, tok)
	want("create", st, 201, out)
	if out["id"] != ext || out["displayName"] != "Carol Chen" || out["active"] != true {
		t.Fatalf("created: %v", out)
	}
	st, out = call("POST", "/scim/v2/Users", map[string]any{"userName": "carol@example.com"}, tok)
	want("duplicate", st, 409, out)

	// filter by userName (case-insensitive)
	st, out = call("GET", "/scim/v2/Users?filter="+url.QueryEscape(`userName eq "CAROL@example.com"`), nil, tok)
	want("filter", st, 200, out)
	if out["totalResults"] != float64(1) {
		t.Fatalf("filter total %v", out["totalResults"])
	}

	// group add → dept_ids; patch remove → gone
	st, out = call("POST", "/scim/v2/Groups", map[string]any{"schemas": []string{grpSchema}, "displayName": "Sales Team", "members": []map[string]any{{"value": ext}}}, tok)
	want("group create", st, 201, out)
	if out["id"] != "sales_team" {
		t.Fatalf("group id %v", out["id"])
	}
	var depts []string
	if err := pool.QueryRow(ctx, `SELECT dept_ids FROM authz.subjects WHERE id = $1`, ext).Scan(&depts); err != nil || len(depts) != 1 || depts[0] != "sales_team" {
		t.Fatalf("depts after add: %v %v", depts, err)
	}
	st, out = call("PATCH", "/scim/v2/Groups/sales_team", map[string]any{"schemas": []string{scimPatch}, "Operations": []map[string]any{{"op": "remove", "path": `members[value eq "` + ext + `"]`}}}, tok)
	want("group remove", st, 200, out)
	if err := pool.QueryRow(ctx, `SELECT dept_ids FROM authz.subjects WHERE id = $1`, ext).Scan(&depts); err != nil || len(depts) != 0 {
		t.Fatalf("depts after remove: %v %v", depts, err)
	}

	// deactivate via PATCH, reactivate via PUT, disable via DELETE
	st, out = call("PATCH", "/scim/v2/Users/"+ext, map[string]any{"schemas": []string{scimPatch}, "Operations": []map[string]any{{"op": "Replace", "path": "active", "value": false}}}, tok)
	want("deactivate", st, 200, out)
	if out["active"] != false {
		t.Fatalf("active after patch: %v", out["active"])
	}
	st, out = call("PUT", "/scim/v2/Users/"+ext, map[string]any{"userName": "carol@example.com", "displayName": "Carol C.", "active": true}, tok)
	want("put", st, 200, out)
	if out["active"] != true || out["displayName"] != "Carol C." {
		t.Fatalf("after put: %v", out)
	}
	st, out = call("DELETE", "/scim/v2/Users/"+ext, nil, tok)
	want("delete", st, 204, out)
	var disabled bool
	if err := pool.QueryRow(ctx, `SELECT disabled FROM authz.subjects WHERE id = $1`, ext).Scan(&disabled); err != nil || !disabled {
		t.Fatalf("delete should disable, got disabled=%v err=%v", disabled, err)
	}
}
