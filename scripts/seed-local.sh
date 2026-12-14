#!/bin/sh
# Provision the Keycloak demo users into authz.* (local dev only).
# Usage: scripts/seed-local.sh   (compose stack must be up)
set -eu
KC=${KC_URL:-http://localhost:20180}
sub_of() {
  curl -sf -X POST "$KC/realms/agent-platform/protocol/openid-connect/token" \
    -d grant_type=password -d client_id=bff -d client_secret=bff-local-secret -d username="$1" -d password="$1" \
  | python3 -c 'import json,sys,base64;t=json.load(sys.stdin)["access_token"].split(".")[1];t+="="*(-len(t)%4);print(json.loads(base64.urlsafe_b64decode(t))["sub"])'
}
ALICE=$(sub_of alice); BOB=$(sub_of bob); ADMIN=$(sub_of admin)
docker compose exec -T postgres psql -U authz_svc -d postgres -v ON_ERROR_STOP=1 -q <<SQL
BEGIN;
SELECT audit.set_context('{"actor_id":"system:seed-local","actor_type":"system","channel":"admin","request_id":"00000000-0000-0000-0000-00000000c0de","reason":"local seed"}');
INSERT INTO authz.roles (id, tenant_id, description) VALUES
  ('sales_rep','t1','Sales representative'), ('hr_viewer','t1','HR read-only'),
  ('platform_admin','t1','Platform admin'), ('auditor','t1','Audit read access'), ('evaluator','t1','Run and read answer-quality evaluations'), ('developer','t1','Read per-turn traces (observability page)')
  ON CONFLICT DO NOTHING;
INSERT INTO authz.subjects (id, tenant_id, display_name, dept_ids) VALUES
  ('$ALICE','t1','alice','{sales}'), ('$BOB','t1','bob','{hr}'), ('$ADMIN','t1','admin','{it}')
  ON CONFLICT DO NOTHING;
INSERT INTO authz.subject_roles VALUES ('$ALICE','sales_rep'), ('$BOB','hr_viewer'), ('$ADMIN','platform_admin'), ('$ADMIN','auditor')
  ON CONFLICT DO NOTHING;
INSERT INTO authz.role_permissions (role_id, tool, action) VALUES
  ('sales_rep','search_docs','read'), ('sales_rep','search_terms','read'), ('sales_rep','query_orders','read'), ('sales_rep','run_metric','read'), ('sales_rep','refund_order','write'),
  ('hr_viewer','search_docs','read'), ('hr_viewer','search_terms','read'),
  ('sales_rep','search_evidence','read'), ('hr_viewer','search_evidence','read'), ('platform_admin','search_evidence','read'),
  ('platform_admin','search_docs','read'), ('platform_admin','search_terms','read'), ('platform_admin','query_orders','read'), ('platform_admin','run_metric','read')
  ON CONFLICT DO NOTHING;
-- 'mcp' is the agent id bff uses for direct tool calls from MCP clients: what it declares is what MCP exposes
INSERT INTO authz.agent_tools (agent_id, tool) VALUES ('doc_assistant','search_docs'), ('doc_assistant','search_terms'), ('ops_assistant','query_orders'), ('ops_assistant','refund_order'), ('ops_assistant','search_terms'), ('ops_assistant','run_metric'),
  ('mcp','search_docs'), ('mcp','search_terms'), ('mcp','search_evidence'), ('mcp','query_orders'), ('mcp','run_metric'), ('mcp','refund_order')
  ON CONFLICT DO NOTHING;
-- ontology: an entity node with two certified metrics over business.orders (RLS still applies when they run)
INSERT INTO kb.concepts (tenant_id, id, parent_id, path, label, synonyms, description, kind, mapping, status, certified_by, certified_at) VALUES
  ('t1','orders',NULL,'orders','訂單','{order,訂單資料}','業務訂單（business.orders）','entity','{"table":"business.orders"}','certified','system:seed-local',now()),
  ('t1','orders_by_status','orders','orders.orders_by_status','各狀態訂單數與金額','{訂單統計,狀態分布}','依狀態彙總我看得到的訂單：筆數與總金額','metric',
     '{"sql":"SELECT status, count(*) AS orders, sum(amount)::float8 AS amount FROM business.orders GROUP BY status ORDER BY status"}','certified','system:seed-local',now()),
  ('t1','orders_total_by_status','orders','orders.orders_total_by_status','指定狀態的訂單總額','{總額,某狀態金額}','某一個狀態的訂單筆數與總金額','metric',
     '{"sql":"SELECT count(*) AS orders, coalesce(sum(amount),0)::float8 AS amount FROM business.orders WHERE status = :status",
       "params":{"status":{"description":"訂單狀態","values":{"open":"未付款","paid":"已付款","refunded":"已退款","cancelled":"已取消"},"default":"paid"}},
       "columns":{"orders":{"description":"訂單筆數","unit":"筆"},"amount":{"description":"訂單總金額","unit":"TWD"}},
       "examples":["已付款的訂單總金額是多少","退款的訂單有幾筆"]}','certified','system:seed-local',now())
  ,('t1','orders_amount_rule','orders','orders.orders_amount_rule','訂單金額口徑','{營收,金額定義}','金額一律是新台幣（TWD）。使用者問「營收」時只算已付款（paid）的訂單，不含已退款與已取消。','rule','{}','certified','system:seed-local',now())
  ON CONFLICT (tenant_id, id) DO UPDATE SET mapping = EXCLUDED.mapping   -- re-running the seed delivers a changed contract
    WHERE kb.concepts.mapping IS DISTINCT FROM EXCLUDED.mapping AND kb.concepts.certified_by = 'system:seed-local';
COMMIT;
SQL
# demo orders (business.orders has no INSERT grant for app roles → superuser with a system audit context)
docker compose exec -T postgres psql -U postgres -d postgres -v ON_ERROR_STOP=1 -q <<SQL
BEGIN;
SELECT audit.set_context('{"actor_id":"system:seed-local","actor_type":"system","channel":"admin","request_id":"00000000-0000-0000-0000-00000000c0de"}');
INSERT INTO business.orders (tenant_id, dept_id, owner_id, customer_id, amount, status, card_last4, card_token)
SELECT * FROM (
SELECT 't1','sales','$ALICE','cust-'||g, 1000*g, (ARRAY['open','paid','paid','refunded'])[1+g%4], '4242', 'tok_secret_'||g FROM generate_series(1,6) g
UNION ALL
SELECT 't1','hr','$BOB','cust-hr-'||g, 500*g, 'paid', NULL, NULL FROM generate_series(1,3) g
UNION ALL
SELECT 't1','finance','someone-else','cust-fin-'||g, 9999, 'paid', NULL, NULL FROM generate_series(1,2) g
) demo WHERE NOT EXISTS (SELECT 1 FROM business.orders WHERE tenant_id = 't1' AND customer_id = 'cust-1');   -- re-runnable
COMMIT;
SQL
echo "seeded: alice=$ALICE bob=$BOB admin=$ADMIN; orders: sales×6 hr×3 finance×2"
