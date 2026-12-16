package gateway

import (
	"context"
	"errors"
	"os"
	"strings"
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

// P16: amount caps and the second approver, against real PG. alice (sales)
// requests refunds; boss holds platform_admin (tools.yaml approver_roles for
// refund_order); bob is a bystander.
func TestIntegrationSecondApprover(t *testing.T) {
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
	tenant, alice, boss, bob, refunder := "t_"+run, "alice_"+run, "boss_"+run, "bob_"+run, "refunder_"+run
	seed := audit.ForService("test", httpx.NewUUID())
	orders := map[string]string{} // name → id
	if err := audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO authz.subjects (id, tenant_id, dept_ids) VALUES ($1, $4, '{sales}'), ($2, $4, '{it}'), ($3, $4, '{hr}')`, []any{alice, boss, bob, tenant}},
			{`INSERT INTO authz.roles (id, tenant_id) VALUES ($1, $2), ('platform_admin', $2) ON CONFLICT DO NOTHING`, []any{refunder, tenant}},
			{`INSERT INTO authz.role_permissions (role_id, tool, action) VALUES ($1, 'refund_order', 'write')`, []any{refunder}},
			{`INSERT INTO authz.subject_roles (subject_id, role_id) VALUES ($1, $3), ($1, 'platform_admin'), ($2, 'platform_admin')`, []any{alice, boss, refunder}}, // alice is an approver too: four eyes still bars her own call
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		for name, amount := range map[string]int{"big": 95000, "huge": 150000, "big2": 95000, "big3": 95000, "cap": 95000, "small": 1200, "rev": 20000} {
			var id string
			if err := tx.QueryRow(ctx, `INSERT INTO business.orders (tenant_id, dept_id, owner_id, customer_id, amount, status) VALUES ($1,'sales',$2,$3,$4,'paid') RETURNING id::text`, tenant, alice, name, amount).Scan(&id); err != nil {
				return err
			}
			orders[name] = id
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), admin, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM business.orders WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM gw.approvals WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.roles WHERE id = $1`, refunder)
			return nil
		})
	})

	reg, _ := tools.Load("../../tools.yaml")
	fa := &fakeAuthz{subjects: map[string]authz.Subject{"tok-alice": {ID: alice, TenantID: tenant, DeptIDs: []string{"sales"}, Roles: []string{refunder}}}, deny: map[string]*authz.Denied{}}
	svc := &Service{DB: pool, BizDB: pool, Tools: reg, Authz: fa, Audit: audit.Logger{Service: "gateway", Version: "test"}}
	svc.Register("refund_order", RefundOrder)
	meta := CallMeta{Channel: "agent", AgentID: "ops_assistant", ChatID: httpx.NewUUID()}
	claims := map[string]auth.Claims{alice: {Subject: alice, Tenant: tenant, Depts: []string{"sales"}}, boss: {Subject: boss, Tenant: tenant}, bob: {Subject: bob, Tenant: tenant}}
	expectFailure := func(name string, err error, code string) {
		t.Helper()
		var f *Failure
		if !errors.As(err, &f) || f.Code != code {
			t.Fatalf("%s: want %s, got %v", name, code, err)
		}
	}
	request := func(order string, amount float64) (*InvokeResponse, error) {
		return svc.Invoke(ctx, claims[alice], "tok-alice", httpx.NewUUID(), meta, "refund_order", map[string]any{"order_id": orders[order], "amount": amount})
	}
	confirm := func(nonce string) (*InvokeResponse, error) {
		return svc.Confirm(ctx, claims[alice], "tok-alice", httpx.NewUUID(), CallMeta{Channel: "web"}, "refund_order", ConfirmRequest{Nonce: nonce, Decision: "approve"})
	}
	decide := func(who, id, decision, why string) (*InvokeResponse, error) {
		return svc.Decide(ctx, claims[who], httpx.NewUUID(), CallMeta{Channel: "web", ClientIP: "10.0.0.9"}, id, DecideRequest{Decision: decision, Justification: why})
	}
	orderStatus := func(name string) string {
		var s string
		_ = admin.QueryRow(ctx, `SELECT status FROM business.orders WHERE id = $1`, orders[name]).Scan(&s)
		return s
	}
	approvalStatus := func(id string) string {
		var s string
		_ = admin.QueryRow(ctx, `SELECT status FROM gw.approvals WHERE id = $1`, id).Scan(&s)
		return s
	}

	// 1. per-call cap: refused before any card, audited as a denial
	_, err = request("huge", 150000)
	expectFailure("per-call", err, CodeLimitPerCall)
	var limitEvents int
	_ = admin.QueryRow(ctx, `SELECT count(*) FROM audit.events WHERE action='tool.limit' AND outcome='denied' AND reason_code=$1 AND actor_id=$2`, CodeLimitPerCall, "user:"+alice).Scan(&limitEvents)
	if limitEvents != 1 {
		t.Fatalf("tool.limit events: %d", limitEvents)
	}

	// 2. above the threshold: the requester's confirmation parks the row, nothing executes
	big, err := request("big", 95000)
	if err != nil || big.Status != "confirmation_required" || !strings.Contains(big.Summary, "第二人") {
		t.Fatalf("request big: %+v %v", big, err)
	}
	parked, err := confirm(big.Nonce)
	if err != nil || parked.Status != "awaiting_approver" || parked.ExpiresAt == nil || time.Until(*parked.ExpiresAt) < time.Hour {
		t.Fatalf("confirm big: %+v %v", parked, err)
	}
	if orderStatus("big") != "paid" || approvalStatus(big.ApprovalID) != "awaiting_approver" {
		t.Fatalf("executed without approver: order=%s approval=%s", orderStatus("big"), approvalStatus(big.ApprovalID))
	}

	// 3. inbox: requester sees it but cannot decide; boss can; bob sees nothing
	find := func(items []Approval, id string) *Approval {
		for i := range items {
			if items[i].ID == id {
				return &items[i]
			}
		}
		return nil
	}
	mine, _ := svc.ListApprovals(ctx, claims[alice], 100, 0)
	theirs, _ := svc.ListApprovals(ctx, claims[boss], 100, 0)
	// paging: page 2 continues where page 1 stopped
	if len(mine) >= 2 {
		p1, _ := svc.ListApprovals(ctx, claims[alice], 1, 0)
		p2, _ := svc.ListApprovals(ctx, claims[alice], 1, 1)
		if len(p1) != 1 || len(p2) != 1 || p1[0].ID != mine[0].ID || p2[0].ID != mine[1].ID {
			t.Fatalf("paging: %v / %v, want %s then %s", p1, p2, mine[0].ID, mine[1].ID)
		}
	}
	none, _ := svc.ListApprovals(ctx, claims[bob], 100, 0)
	if a := find(mine, big.ApprovalID); a == nil || a.CanDecide || a.Amount == nil || *a.Amount != 95000 {
		t.Fatalf("alice's view: %+v", a)
	}
	if a := find(theirs, big.ApprovalID); a == nil || !a.CanDecide || a.SubjectID != alice {
		t.Fatalf("boss's view: %+v", a)
	}
	if find(none, big.ApprovalID) != nil {
		t.Fatal("bob sees an approval he cannot decide")
	}

	// 4. who may decide
	_, err = decide(alice, big.ApprovalID, "approve", "me")
	expectFailure("self approval", err, CodeSelfApproval)
	_, err = decide(bob, big.ApprovalID, "approve", "why not")
	expectFailure("not approver", err, CodeNotApprover)
	_, err = decide(boss, big.ApprovalID, "approve", "")
	expectFailure("no justification", err, "validation.invalid_params")
	_, err = decide(boss, httpx.NewUUID(), "approve", "x")
	expectFailure("unknown id", err, CodeApprovalNotFound)

	// 5. boss approves → executed as alice (RLS), actor boss (audit)
	ok, err := decide(boss, big.ApprovalID, "approve", "FIN-42 customer churn")
	if err != nil || ok.Status != "ok" || ok.ApprovalID != big.ApprovalID {
		t.Fatalf("approve: %+v %v", ok, err)
	}
	if m, _ := ok.Result.(map[string]any); m["refunded"] != true {
		t.Fatalf("result: %+v", ok.Result)
	}
	if orderStatus("big") != "refunded" || approvalStatus(big.ApprovalID) != "executed" {
		t.Fatalf("after approve: order=%s approval=%s", orderStatus("big"), approvalStatus(big.ApprovalID))
	}
	var approverID, changeApproval string
	var decided, invoked int
	_ = admin.QueryRow(ctx, `SELECT approver_id FROM gw.approvals WHERE id = $1`, big.ApprovalID).Scan(&approverID)
	_ = admin.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action='tool.approval.approved' AND justification='FIN-42 customer churn'),
	                                count(*) FILTER (WHERE action='tool.invoke' AND details->>'on_behalf_of'=$2 AND details->>'approval_id'=$3)
	                           FROM audit.events WHERE actor_id = $1`, "user:"+boss, alice, big.ApprovalID).Scan(&decided, &invoked)
	_ = admin.QueryRow(ctx, `SELECT approval_id::text FROM audit.record_changes WHERE table_name='business.orders' AND new_row->>'id'=$1 AND op='UPDATE' ORDER BY id DESC LIMIT 1`, orders["big"]).Scan(&changeApproval)
	if approverID != boss || decided != 1 || invoked != 1 || changeApproval != big.ApprovalID {
		t.Fatalf("audit: approver=%s decided=%d invoked=%d change.approval_id=%s", approverID, decided, invoked, changeApproval)
	}
	_, err = decide(boss, big.ApprovalID, "approve", "again")
	expectFailure("decide twice", err, CodeNotAwaiting)

	// 6. rolling daily cap counts executed AND still-awaiting rows (95000 ×3 = 285000; a 4th would pass 300000)
	big2, _ := request("big2", 95000)
	_, _ = confirm(big2.Nonce)
	big3, _ := request("big3", 95000)
	_, _ = confirm(big3.Nonce)
	_, err = request("cap", 95000)
	expectFailure("daily cap", err, CodeLimitPerDay)

	// 7. approver rejects → nothing runs, row rejected with the approver's reason, and it no longer counts toward the cap
	r, err := decide(boss, big2.ApprovalID, "reject", "duplicate claim")
	if err != nil || r.Status != "rejected" || orderStatus("big2") != "paid" || approvalStatus(big2.ApprovalID) != "rejected" {
		t.Fatalf("reject: %+v %v order=%s", r, err, orderStatus("big2"))
	}
	small, _ := request("small", 1200) // below the threshold: runs directly on the requester's confirmation
	if direct, err := confirm(small.Nonce); err != nil || direct.Status != "ok" || orderStatus("small") != "refunded" {
		t.Fatalf("small refund: %+v %v", direct, err)
	}

	// 8. requester lost the grant between confirm and approval → refused, row failed
	rev, _ := request("rev", 20000)
	_, _ = confirm(rev.Nonce)
	_ = audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM authz.subject_roles WHERE subject_id = $1`, alice)
		return err
	})
	_, err = decide(boss, rev.ApprovalID, "approve", "late")
	expectFailure("revoked requester", err, CodeDeniedOnApprove)
	if orderStatus("rev") != "paid" || approvalStatus(rev.ApprovalID) != "failed" {
		t.Fatalf("revoked: order=%s approval=%s", orderStatus("rev"), approvalStatus(rev.ApprovalID))
	}
}
