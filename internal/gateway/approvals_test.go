package gateway

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/authz"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/tools"
)

// The whole high-risk path against real PG: nonce issuance, one-time
// consumption, subject/args binding, re-authorization, RLS WITH CHECK via
// app.approval_id, audit trail.
func TestIntegrationApprovals(t *testing.T) {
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
	seed := audit.ForService("test", httpx.NewUUID())
	var paidID, hrID string
	if err := audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ($1, $3, '{sales}'), ($2, $3, '{hr}')`, alice, bob, tenant); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO business.orders (tenant_id, dept_id, owner_id, customer_id, amount, status) VALUES ($1,'sales',$2,'c1',1200,'paid') RETURNING id::text`, tenant, alice).Scan(&paidID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO business.orders (tenant_id, dept_id, owner_id, customer_id, amount, status) VALUES ($1,'hr',$2,'c2',500,'paid') RETURNING id::text`, tenant, bob).Scan(&hrID)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), admin, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM business.orders WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM gw.approvals WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE tenant_id = $1`, tenant)
			return nil
		})
	})

	reg, _ := tools.Load("../../tools.yaml")
	fa := &fakeAuthz{subjects: map[string]authz.Subject{
		"tok-alice": {ID: alice, TenantID: tenant, DeptIDs: []string{"sales"}, Roles: []string{"sales_rep"}},
		"tok-bob":   {ID: bob, TenantID: tenant, DeptIDs: []string{"hr"}},
	}, deny: map[string]*authz.Denied{}}
	svc := &Service{DB: pool, BizDB: pool, Tools: reg, Authz: fa, Audit: audit.Logger{Service: "gateway", Version: "test"}}
	svc.Register("refund_order", RefundOrder)
	meta := CallMeta{Channel: "agent", AgentID: "ops_assistant", ChatID: httpx.NewUUID(), ClientIP: "10.0.0.1"}
	aliceClaims := auth.Claims{Subject: alice, Tenant: tenant, Depts: []string{"sales"}}
	args := map[string]any{"order_id": paidID, "amount": float64(1200), "reason": "customer request"}

	// 1. invoke → confirmation_required, nothing executed
	req, err := svc.Invoke(ctx, aliceClaims, "tok-alice", httpx.NewUUID(), meta, "refund_order", args)
	if err != nil || req.Status != "confirmation_required" || req.Nonce == "" || req.ApprovalID == "" || req.ExpiresAt == nil {
		t.Fatalf("invoke: %+v %v", req, err)
	}
	var status string
	_ = admin.QueryRow(ctx, `SELECT status FROM business.orders WHERE id = $1`, paidID).Scan(&status)
	if status != "paid" {
		t.Fatalf("order changed before confirmation: %s", status)
	}
	var pending int
	_ = admin.QueryRow(ctx, `SELECT count(*) FROM gw.approvals WHERE id = $1 AND status='pending' AND nonce_sha256 <> $2`, req.ApprovalID, req.Nonce).Scan(&pending)
	if pending != 1 {
		t.Fatal("approval row missing or stores the raw nonce")
	}

	confirm := func(claims auth.Claims, token, nonce, decision string, echo map[string]any) (*InvokeResponse, error) {
		return svc.Confirm(ctx, claims, token, httpx.NewUUID(), CallMeta{Channel: "web", ClientIP: "10.0.0.1"}, "refund_order", ConfirmRequest{Nonce: nonce, Decision: decision, Args: echo})
	}
	expectFailure := func(name string, err error, code string) {
		t.Helper()
		var f *Failure
		if !errors.As(err, &f) || f.Code != code {
			t.Fatalf("%s: want %s, got %v", name, code, err)
		}
	}

	// 2. wrong user, garbage nonce, wrong tool name: all 409 nonce_invalid; the real nonce survives
	_, err = confirm(auth.Claims{Subject: bob, Tenant: tenant}, "tok-bob", req.Nonce, "approve", nil)
	expectFailure("bob with alice nonce", err, CodeNonceInvalid)
	_, err = confirm(aliceClaims, "tok-alice", "deadbeef"+req.Nonce[8:], "approve", nil)
	expectFailure("garbage nonce", err, CodeNonceInvalid)
	_, err = svc.Confirm(ctx, aliceClaims, "tok-alice", httpx.NewUUID(), CallMeta{}, "query_orders", ConfirmRequest{Nonce: req.Nonce, Decision: "approve"})
	if err == nil {
		t.Fatal("nonce accepted for a different tool")
	}

	// 3. echoed args that differ from the pending call → consumed + failed, never executed
	_, err = confirm(aliceClaims, "tok-alice", req.Nonce, "approve", map[string]any{"order_id": paidID, "amount": float64(1), "reason": "customer request"})
	expectFailure("args mismatch", err, CodeArgsMismatch)
	_ = admin.QueryRow(ctx, `SELECT status FROM gw.approvals WHERE id = $1`, req.ApprovalID).Scan(&status)
	if status != "failed" {
		t.Fatalf("approval after mismatch: %s", status)
	}
	_, err = confirm(aliceClaims, "tok-alice", req.Nonce, "approve", nil)
	expectFailure("replay after mismatch", err, CodeNonceInvalid)

	// 4. fresh request → reject
	req2, _ := svc.Invoke(ctx, aliceClaims, "tok-alice", httpx.NewUUID(), meta, "refund_order", args)
	rej, err := confirm(aliceClaims, "tok-alice", req2.Nonce, "reject", nil)
	if err != nil || rej.Status != "rejected" {
		t.Fatalf("reject: %+v %v", rej, err)
	}

	// 5. fresh request → approve → executed under RLS with approval_id; replay fails
	req3, _ := svc.Invoke(ctx, aliceClaims, "tok-alice", httpx.NewUUID(), meta, "refund_order", args)
	ok, err := confirm(aliceClaims, "tok-alice", req3.Nonce, "approve", args)
	if err != nil || ok.Status != "ok" || ok.ApprovalID != req3.ApprovalID {
		t.Fatalf("approve: %+v %v", ok, err)
	}
	if m, _ := ok.Result.(map[string]any); m["refunded"] != true {
		t.Fatalf("result: %+v", ok.Result)
	}
	_ = admin.QueryRow(ctx, `SELECT status FROM business.orders WHERE id = $1`, paidID).Scan(&status)
	if status != "refunded" {
		t.Fatalf("order not refunded: %s", status)
	}
	_, err = confirm(aliceClaims, "tok-alice", req3.Nonce, "approve", nil)
	expectFailure("replay", err, CodeNonceInvalid)
	var appr, execd int
	_ = admin.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action='tool.confirm.approved'), count(*) FILTER (WHERE action='tool.invoke' AND details->>'approval_id'=$1) FROM audit.events WHERE tool='refund_order' AND actor_id = $2`, req3.ApprovalID, "user:"+alice).Scan(&appr, &execd)
	if appr < 1 || execd != 1 {
		t.Fatalf("audit: approved=%d invoke-with-approval=%d", appr, execd)
	}
	var changeApproval string
	_ = admin.QueryRow(ctx, `SELECT approval_id::text FROM audit.record_changes WHERE table_name='business.orders' AND new_row->>'id'=$1 AND op='UPDATE' ORDER BY id DESC LIMIT 1`, paidID).Scan(&changeApproval)
	if changeApproval != req3.ApprovalID {
		t.Fatalf("record_changes.approval_id = %q, want %s", changeApproval, req3.ApprovalID)
	}

	// 6. expired nonce
	req4, _ := svc.Invoke(ctx, aliceClaims, "tok-alice", httpx.NewUUID(), meta, "refund_order", map[string]any{"order_id": paidID, "amount": float64(1)})
	_ = audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE gw.approvals SET expires_at = requested_at + interval '1 ms' WHERE id = $1`, req4.ApprovalID)
		return err
	})
	_, err = confirm(aliceClaims, "tok-alice", req4.Nonce, "approve", nil)
	expectFailure("expired", err, CodeNonceInvalid)

	// 7. another department's order: approval goes through, RLS makes the row invisible → not refunded, explained
	req5, _ := svc.Invoke(ctx, aliceClaims, "tok-alice", httpx.NewUUID(), meta, "refund_order", map[string]any{"order_id": hrID, "amount": float64(500)})
	res, err := confirm(aliceClaims, "tok-alice", req5.Nonce, "approve", nil)
	if err != nil || res.Status != "ok" {
		t.Fatalf("cross-dept: %+v %v", res, err)
	}
	if m, _ := res.Result.(map[string]any); m["refunded"] != false {
		t.Fatalf("cross-dept refund went through: %+v", res.Result)
	}
	_ = admin.QueryRow(ctx, `SELECT status FROM business.orders WHERE id = $1`, hrID).Scan(&status)
	if status != "paid" {
		t.Fatalf("hr order touched: %s", status)
	}

	// 8. revoked grant between request and confirm → denied
	req6, _ := svc.Invoke(ctx, aliceClaims, "tok-alice", httpx.NewUUID(), meta, "refund_order", map[string]any{"order_id": paidID, "amount": float64(1)})
	fa.deny["tok-alice"] = &authz.Denied{Code: authz.CodeNoPermission, Status: 403}
	_, err = confirm(aliceClaims, "tok-alice", req6.Nonce, "approve", nil)
	var d *authz.Denied
	if !errors.As(err, &d) {
		t.Fatalf("revoked grant: %v", err)
	}
}
