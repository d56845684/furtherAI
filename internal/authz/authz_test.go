package authz

// Integration test against a real platform PG (migrations applied), connecting
// as authz_svc exactly like production. Skipped unless TEST_DATABASE_URL is
// set, e.g. with the compose stack:
//   TEST_DATABASE_URL=postgres://authz_svc:dev@localhost:55432/postgres go test ./internal/authz/
// Set TEST_ADMIN_DATABASE_URL (postgres superuser) to also assert audit rows.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
)

func TestIntegrationAuthz(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	svc := &Service{DB: pool, Audit: audit.Logger{Service: "authz", Version: "test"}}
	run := httpx.NewUUID()[:8]
	tenant, role, alice, bob := "t_"+run, "r_"+run, "u_alice_"+run, "u_bob_"+run
	docOK, docNo := httpx.NewUUID(), httpx.NewUUID()
	seedCtx := audit.ForService("test", httpx.NewUUID())

	// seed as service actor (exercises audit.set_context + stamp trigger)
	err = audit.WithContext(ctx, pool, seedCtx, func(tx pgx.Tx) error {
		stmts := []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO authz.roles (id, tenant_id) VALUES ($1, $2)`, []any{role, tenant}},
			{`INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ($1, $2, '{sales}')`, []any{alice, tenant}},
			{`INSERT INTO authz.subjects (id, tenant_id, dept_ids, disabled) VALUES ($1, $2, '{hr}', true)`, []any{bob, tenant}},
			{`INSERT INTO authz.subject_roles VALUES ($1, $2)`, []any{alice, role}},
			{`INSERT INTO authz.subject_roles VALUES ($1, $2)`, []any{bob, role}},
			{`INSERT INTO authz.role_permissions (role_id, tool, action) VALUES ($1, 'search_docs', 'read'), ($1, 'query_orders', 'read')`, []any{role}},
			{`INSERT INTO authz.agent_tools (agent_id, tool) VALUES ($1, 'search_docs')`, []any{"agent_" + run}},
			{`INSERT INTO authz.document_acl (doc_id, tenant_id, s3_key, allow_depts) VALUES ($1, $2, $3, '{sales}')`, []any{docOK, tenant, "k1_" + run}},
			{`INSERT INTO authz.document_acl (doc_id, tenant_id, s3_key, allow_depts) VALUES ($1, $2, $3, '{finance}')`, []any{docNo, tenant, "k2_" + run}},
		}
		for _, st := range stmts {
			if _, err := tx.Exec(ctx, st.sql, st.args...); err != nil {
				return fmt.Errorf("%s: %w", st.sql, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), pool, seedCtx, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.document_acl WHERE doc_id = ANY($1::uuid[])`, []string{docOK, docNo})
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.agent_tools WHERE agent_id = $1`, "agent_"+run)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE id = ANY($1)`, []string{alice, bob})
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.roles WHERE id = $1`, role)
			return nil
		})
	})

	// stamp trigger must have overwritten created_by with the audit actor
	var createdBy string
	if err := pool.QueryRow(ctx, `SELECT created_by FROM authz.roles WHERE id = $1`, role).Scan(&createdBy); err != nil || createdBy != "service:test" {
		t.Fatalf("created_by = %q, err=%v; want service:test", createdBy, err)
	}

	aliceClaims := auth.Claims{Subject: alice, Tenant: tenant, Depts: []string{"sales"}}
	ac := func() audit.Context { return audit.ForUser(alice, tenant, []string{"sales"}, httpx.NewUUID()) }

	t.Run("allowed tools", func(t *testing.T) {
		tools, err := svc.AllowedTools(ctx, aliceClaims, ac())
		if err != nil || len(tools) != 2 || tools[0] != "query_orders" || tools[1] != "search_docs" {
			t.Fatalf("got %v, %v", tools, err)
		}
	})

	t.Run("authorize allow with agent", func(t *testing.T) {
		resp, err := svc.Authorize(ctx, aliceClaims, ac(), AuthorizeRequest{Tool: "search_docs", Action: "read", AgentID: "agent_" + run})
		if err != nil || !resp.Allow || resp.DecisionBasis["role"] != role || resp.Subject.TenantID != tenant || resp.Subject.DeptIDs[0] != "sales" {
			t.Fatalf("got %+v, %v", resp, err)
		}
	})

	denyReq := httpx.NewUUID()
	denies := []struct {
		name   string
		claims auth.Claims
		ac     audit.Context
		req    AuthorizeRequest
		code   string
	}{
		{"no permission (write)", aliceClaims, audit.ForUser(alice, tenant, nil, denyReq), AuthorizeRequest{Tool: "search_docs", Action: "write"}, CodeNoPermission},
		{"unknown tool", aliceClaims, ac(), AuthorizeRequest{Tool: "refund_order", Action: "write"}, CodeNoPermission},
		{"agent not allowed", aliceClaims, ac(), AuthorizeRequest{Tool: "query_orders", Action: "read", AgentID: "agent_" + run}, CodeAgentNotAllowed},
		{"disabled subject", auth.Claims{Subject: bob, Tenant: tenant}, audit.ForUser(bob, tenant, nil, httpx.NewUUID()), AuthorizeRequest{Tool: "search_docs", Action: "read"}, CodeSubjectDisabled},
		{"unknown subject", auth.Claims{Subject: "nobody_" + run}, audit.ForUser("nobody_"+run, "", nil, httpx.NewUUID()), AuthorizeRequest{Tool: "search_docs", Action: "read"}, CodeSubjectUnknown},
		{"tenant mismatch", auth.Claims{Subject: alice, Tenant: "other"}, ac(), AuthorizeRequest{Tool: "search_docs", Action: "read"}, CodeTenantMismatch},
	}
	for _, tc := range denies {
		t.Run("deny: "+tc.name, func(t *testing.T) {
			_, err := svc.Authorize(ctx, tc.claims, tc.ac, tc.req)
			var d *Denied
			if !errors.As(err, &d) || d.Code != tc.code {
				t.Fatalf("want %s, got %v", tc.code, err)
			}
		})
	}

	t.Run("check documents", func(t *testing.T) {
		resp, err := svc.Check(ctx, aliceClaims, ac(), CheckRequest{Action: "read", ResourceType: "document", ResourceIDs: []string{docOK, docNo, httpx.NewUUID()}})
		if err != nil || len(resp.Allowed) != 1 || resp.Allowed[0] != docOK || resp.DeniedCount != 2 {
			t.Fatalf("got %+v, %v", resp, err)
		}
	})

	if admin := os.Getenv("TEST_ADMIN_DATABASE_URL"); admin != "" {
		t.Run("deny was audited", func(t *testing.T) {
			conn, err := pgx.Connect(ctx, admin)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)
			var n int
			var reason, actor string
			err = conn.QueryRow(ctx, `
				SELECT count(*), max(reason_code), max(actor_id) FROM audit.events
				 WHERE request_id = $1 AND action = $2`, denyReq, actionDenied).Scan(&n, &reason, &actor)
			if err != nil || n != 1 || reason != CodeNoPermission || actor != "user:"+alice {
				t.Fatalf("audit row: n=%d reason=%q actor=%q err=%v", n, reason, actor, err)
			}
		})
	}
}
