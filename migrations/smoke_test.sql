-- 稽核 / RLS smoke test。以 superuser 連線執行（用 SET ROLE 模擬各服務角色）。
-- 任一斷言失敗即中止（psql -v ON_ERROR_STOP=1）。
\set ON_ERROR_STOP on
\set QUIET on
\pset format unaligned
\pset tuples_only on

-- 測試用上下文
\set ctx_alice '''{"actor_id":"user:alice","actor_type":"user","user_id":"alice","tenant_id":"t1","dept_ids":["sales"],"channel":"agent","agent_id":"doc_assistant","chat_id":"c1","tool":"search_docs","request_id":"018f0000-0000-7000-8000-000000000001","trace_id":"abc123"}'''
\set ctx_bob   '''{"actor_id":"user:bob","actor_type":"user","user_id":"bob","tenant_id":"t1","dept_ids":["hr"],"channel":"agent","request_id":"018f0000-0000-7000-8000-000000000002"}'''
\set ctx_carol '''{"actor_id":"user:carol","actor_type":"user","user_id":"carol","tenant_id":"t1","dept_ids":["sales"],"channel":"web","request_id":"018f0000-0000-7000-8000-000000000003"}'''
\set ctx_admin '''{"actor_id":"user:admin","actor_type":"user","user_id":"admin","tenant_id":"t1","channel":"admin","request_id":"018f0000-0000-7000-8000-00000000000a","reason":"smoke test seed"}'''
\set ctx_ingest '''{"actor_id":"service:ingest","actor_type":"service","tenant_id":"t1","channel":"batch","request_id":"018f0000-0000-7000-8000-00000000000b"}'''

-------------------------------------------------------------------------------
-- T1 標準欄位被 trigger 覆蓋；異動軌跡有 old/new
-------------------------------------------------------------------------------
SET ROLE authz_svc;
BEGIN;
SELECT audit.set_context(:ctx_admin::jsonb);
INSERT INTO authz.subjects (id, tenant_id, dept_ids, created_by, updated_by, row_version)
VALUES ('alice', 't1', '{sales}', 'FORGED', 'FORGED', 99),
       ('bob',   't1', '{hr}',    'FORGED', 'FORGED', 99),
       ('carol', 't1', '{sales}', 'FORGED', 'FORGED', 99),
       ('admin', 't1', '{}',      'FORGED', 'FORGED', 99);
INSERT INTO authz.roles (id, tenant_id) VALUES ('sales_rep', 't1');
INSERT INTO authz.role_permissions (role_id, tool, action) VALUES ('sales_rep', 'search_docs', 'read');
INSERT INTO authz.subject_roles VALUES ('alice', 'sales_rep');
UPDATE authz.subjects SET dept_ids = '{sales,apac}' WHERE id = 'alice';
UPDATE authz.subjects SET disabled = true WHERE id = 'carol';
COMMIT;
RESET ROLE;

DO $$
DECLARE r record; n int;
BEGIN
  SELECT * INTO r FROM authz.subjects WHERE id = 'alice';
  IF r.created_by <> 'user:admin' OR r.updated_by <> 'user:admin' OR r.row_version <> 2 THEN
    RAISE EXCEPTION 'T1 FAIL: stamp not applied: %', to_jsonb(r);
  END IF;
  SELECT count(*) INTO n FROM audit.record_changes
   WHERE table_name = 'authz.subjects' AND op = 'UPDATE' AND row_pk = '{"id":"alice"}'
     AND old_row->>'dept_ids' = '["sales"]' AND new_row->>'dept_ids' = '["sales", "apac"]'
     AND changed_cols = '{dept_ids}' AND actor_id = 'user:admin' AND channel = 'admin'
     AND request_id = '018f0000-0000-7000-8000-00000000000a' AND reason = 'smoke test seed';
  IF n <> 1 THEN RAISE EXCEPTION 'T1 FAIL: record_changes UPDATE row missing (n=%)', n; END IF;
  SELECT count(*) INTO n FROM audit.record_changes WHERE table_name = 'authz.subjects' AND op = 'INSERT';
  IF n <> 4 THEN RAISE EXCEPTION 'T1 FAIL: expected 4 INSERT change rows, got %', n; END IF;
  RAISE NOTICE 'T1 PASS: stamp + record_changes';
END $$;

-------------------------------------------------------------------------------
-- T2 沒有稽核上下文的寫入必須失敗（應用角色）
-------------------------------------------------------------------------------
SET ROLE authz_svc;
DO $$
BEGIN
  INSERT INTO authz.roles (id, tenant_id) VALUES ('no_ctx', 't1');
  RAISE EXCEPTION 'T2 FAIL: insert without audit context succeeded';
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'T2 PASS: insert without context rejected (%)', SQLERRM;
END $$;
RESET ROLE;

-- T2b set_context 缺必填鍵 → 失敗
DO $$
BEGIN
  PERFORM audit.set_context('{"actor_id":"user:x"}'::jsonb);
  RAISE EXCEPTION 'T2b FAIL: set_context accepted incomplete context';
EXCEPTION WHEN invalid_parameter_value THEN
  RAISE NOTICE 'T2b PASS: incomplete context rejected';
END $$;

-------------------------------------------------------------------------------
-- T3 應用角色不能直接碰 audit.*；即使 owner 也不能 UPDATE / DELETE
-------------------------------------------------------------------------------
SET ROLE agent_gateway;
DO $$
BEGIN
  UPDATE audit.events SET outcome = 'success' WHERE false;
  RAISE EXCEPTION 'T3 FAIL: agent_gateway could UPDATE audit.events';
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'T3 PASS: agent_gateway UPDATE audit.events denied';
END $$;
DO $$
BEGIN
  INSERT INTO audit.events (actor_id, actor_type, tenant_id, channel, category, action, outcome, service, service_version)
  VALUES ('user:x','user','t1','web','auth','login.success','success','bff','dead');
  RAISE EXCEPTION 'T3 FAIL: agent_gateway could INSERT audit.events directly';
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'T3 PASS: direct INSERT into audit.events denied';
END $$;
DO $$
BEGIN
  PERFORM count(*) FROM audit.record_changes;
  RAISE EXCEPTION 'T3 FAIL: agent_gateway could SELECT audit.record_changes';
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'T3 PASS: agent_gateway SELECT audit.record_changes denied';
END $$;
RESET ROLE;
SET ROLE migrator;  -- owner 群組
DO $$
BEGIN
  DELETE FROM audit.record_changes WHERE table_name = 'authz.subjects';
  RAISE EXCEPTION 'T3 FAIL: migrator could DELETE audit.record_changes';
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'T3 PASS: DELETE on audit.record_changes blocked by trigger (%)', SQLERRM;
END $$;
RESET ROLE;

-------------------------------------------------------------------------------
-- T4 audit.check_coverage() 必須為空
-------------------------------------------------------------------------------
SET ROLE migrator;
DO $$
DECLARE n int; bad text;
BEGIN
  SELECT count(*), string_agg(table_name || ': ' || problem, '; ') INTO n, bad FROM audit.check_coverage();
  IF n <> 0 THEN RAISE EXCEPTION 'T4 FAIL: coverage gaps: %', bad; END IF;
  RAISE NOTICE 'T4 PASS: audit coverage complete';
END $$;
RESET ROLE;

-------------------------------------------------------------------------------
-- T5 kb.chunks RLS：不同部門看到不同 chunks；停權看不到；無上下文直接報錯
-------------------------------------------------------------------------------
SET ROLE ingest_svc;
BEGIN;
SELECT audit.set_context(:ctx_ingest::jsonb);
INSERT INTO authz.document_acl (doc_id, tenant_id, s3_key, allow_depts)
VALUES ('11111111-1111-1111-1111-111111111111', 't1', 't1/dept/sales/a.pdf', '{sales}'),
       ('22222222-2222-2222-2222-222222222222', 't1', 't1/dept/hr/b.pdf',    '{hr}');
INSERT INTO authz.document_acl (doc_id, tenant_id, s3_key, allow_users)
VALUES ('33333333-3333-3333-3333-333333333333', 't1', 't1/users/bob/c.pdf', '{bob}');
INSERT INTO kb.chunks (doc_id, tenant_id, seq, content, embedding)
SELECT d.doc_id, 't1', g, 'chunk ' || g || ' of ' || d.s3_key, array_fill(0.01, ARRAY[1024])::vector
  FROM authz.document_acl d, generate_series(1, 3) g;
COMMIT;
RESET ROLE;

SET ROLE agent_gateway;
BEGIN;
SELECT audit.set_context(:ctx_alice::jsonb);
SELECT 'T5 alice sees ' || count(*) || ' chunks (expect 3)' FROM kb.chunks;
DO $$ BEGIN IF (SELECT count(*) FROM kb.chunks) <> 3 THEN RAISE EXCEPTION 'T5 FAIL: alice count'; END IF; END $$;
-- 向量查詢走 RLS
SET LOCAL hnsw.iterative_scan = relaxed_order;
DO $$
DECLARE n int;
BEGIN
  SELECT count(*) INTO n FROM (SELECT doc_id FROM kb.chunks ORDER BY embedding <=> array_fill(0.01, ARRAY[1024])::vector LIMIT 8) q
   WHERE doc_id <> '11111111-1111-1111-1111-111111111111';
  IF n <> 0 THEN RAISE EXCEPTION 'T5 FAIL: vector search leaked % foreign chunks', n; END IF;
END $$;
COMMIT;
BEGIN;
SELECT audit.set_context(:ctx_bob::jsonb);
SELECT 'T5 bob sees ' || count(*) || ' chunks (expect 6: hr dept + personal doc)' FROM kb.chunks;
DO $$ BEGIN IF (SELECT count(*) FROM kb.chunks) <> 6 THEN RAISE EXCEPTION 'T5 FAIL: bob count'; END IF; END $$;
COMMIT;
BEGIN;
SELECT audit.set_context(:ctx_carol::jsonb);   -- sales 部門但已停權
DO $$ BEGIN IF (SELECT count(*) FROM kb.chunks) <> 0 THEN RAISE EXCEPTION 'T5 FAIL: disabled user sees chunks'; END IF; END $$;
COMMIT;
-- 無上下文：新連線 current_setting('app.user_id') 會報錯；連線重用時（placeholder 已存在）回傳 ''，兩者都看不到任何列
DO $$
DECLARE n int;
BEGIN
  SELECT count(*) INTO n FROM kb.chunks;
  IF n <> 0 THEN RAISE EXCEPTION 'T5 FAIL: query without context returned % rows', n; END IF;
  RAISE NOTICE 'T5 PASS: query without app.user_id returns 0 rows (fail closed)';
EXCEPTION WHEN undefined_object THEN
  RAISE NOTICE 'T5 PASS: query without app.user_id errors (fail closed)';
END $$;
-- agent_gateway 不能寫 chunks（無 INSERT policy）
DO $$
BEGIN
  PERFORM audit.set_context('{"actor_id":"user:alice","actor_type":"user","user_id":"alice","channel":"agent","request_id":"018f0000-0000-7000-8000-0000000000ff"}'::jsonb);
  INSERT INTO kb.chunks (doc_id, tenant_id, seq, content, embedding)
  VALUES ('11111111-1111-1111-1111-111111111111', 't1', 99, 'x', array_fill(0.0, ARRAY[1024])::vector);
  RAISE EXCEPTION 'T5 FAIL: agent_gateway could insert chunks';
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'T5 PASS: agent_gateway cannot write chunks (%)', SQLERRM;
END $$;
RESET ROLE;
\echo T5 PASS: RLS by dept / user / disabled

-- T5c 撤權立即生效：把 alice 移出 sales → 看不到
SET ROLE authz_svc;
BEGIN; SELECT audit.set_context(:ctx_admin::jsonb); UPDATE authz.subjects SET dept_ids = '{apac}' WHERE id = 'alice'; COMMIT;
RESET ROLE;
SET ROLE agent_gateway;
BEGIN;
SELECT audit.set_context(:ctx_alice::jsonb);
DO $$ BEGIN IF (SELECT count(*) FROM kb.chunks) <> 0 THEN RAISE EXCEPTION 'T5c FAIL: revoked user still sees chunks'; END IF; END $$;
COMMIT;
RESET ROLE;
\echo T5c PASS: revocation effective immediately

-- T5d chunks 異動軌跡：content 遮罩、embedding 排除、content_sha256 保留
DO $$
DECLARE r record;
BEGIN
  SELECT * INTO r FROM audit.record_changes WHERE table_name = 'kb.chunks' AND op = 'INSERT' LIMIT 1;
  IF r.new_row->>'content' <> '***' OR r.new_row ? 'embedding' OR NOT (r.new_row ? 'content_sha256') THEN
    RAISE EXCEPTION 'T5d FAIL: chunk change row not redacted: %', r.new_row;
  END IF;
  IF r.actor_id <> 'service:ingest' THEN RAISE EXCEPTION 'T5d FAIL: actor %', r.actor_id; END IF;
  RAISE NOTICE 'T5d PASS: chunk changes redacted (content=***, no embedding)';
END $$;

-------------------------------------------------------------------------------
-- T6 事件軌跡：log_event 從上下文補齊欄位；重送冪等
-------------------------------------------------------------------------------
SET ROLE agent_gateway;
BEGIN;
SELECT audit.set_context(:ctx_alice::jsonb);
SELECT audit.log_event('{"event_id":"018f0000-0000-7000-8000-0000000000e1","occurred_at":"2026-11-25T01:02:03Z","category":"access","action":"document.read","resource_type":"document","resource_ids":["11111111-1111-1111-1111-111111111111"],"outcome":"success","service":"gateway","service_version":"abc1234","decision_basis":{"role":"sales_rep","perm":"search_docs:read"}}'::jsonb);
SELECT audit.log_event('{"event_id":"018f0000-0000-7000-8000-0000000000e1","occurred_at":"2026-11-25T01:02:03Z","category":"access","action":"document.read","outcome":"success","service":"gateway","service_version":"abc1234"}'::jsonb);
SELECT audit.log_event('{"category":"permission","action":"tool.authorize","tool":"refund_order","outcome":"denied","reason_code":"authz.no_permission","service":"authz","service_version":"abc1234"}'::jsonb);
COMMIT;
DO $$
BEGIN
  PERFORM audit.log_event('{"category":"access","action":"x","outcome":"success","service":"gateway","service_version":"v"}'::jsonb); -- 無上下文 → 缺 actor_id
  RAISE EXCEPTION 'T6 FAIL: log_event without actor accepted';
EXCEPTION WHEN invalid_parameter_value THEN
  RAISE NOTICE 'T6 PASS: log_event requires actor (%)', SQLERRM;
END $$;
RESET ROLE;
DO $$
DECLARE r record; n int;
BEGIN
  SELECT count(*) INTO n FROM audit.events WHERE event_id = '018f0000-0000-7000-8000-0000000000e1';
  IF n <> 1 THEN RAISE EXCEPTION 'T6 FAIL: duplicate event_id stored % times', n; END IF;
  SELECT * INTO r FROM audit.events WHERE event_id = '018f0000-0000-7000-8000-0000000000e1';
  IF r.actor_id <> 'user:alice' OR r.tenant_id <> 't1' OR r.channel <> 'agent' OR r.agent_id <> 'doc_assistant'
     OR r.chat_id <> 'c1' OR r.request_id <> '018f0000-0000-7000-8000-000000000001' OR r.trace_id <> 'abc123'
     OR r.resource_ids <> '{11111111-1111-1111-1111-111111111111}' OR r.decision_basis->>'role' <> 'sales_rep' THEN
    RAISE EXCEPTION 'T6 FAIL: event not enriched from context: %', to_jsonb(r);
  END IF;
  SELECT count(*) INTO n FROM audit.events WHERE outcome = 'denied' AND tool = 'refund_order' AND actor_id = 'user:alice';
  IF n <> 1 THEN RAISE EXCEPTION 'T6 FAIL: denied event missing'; END IF;
  RAISE NOTICE 'T6 PASS: log_event enrichment + idempotency';
END $$;

-------------------------------------------------------------------------------
-- T7 chat RLS：bff 只看得到本人的對話；events append-only
-------------------------------------------------------------------------------
SET ROLE bff_svc;
BEGIN;
SELECT audit.set_context(:ctx_alice::jsonb);
INSERT INTO chat.chats (id, tenant_id, user_id, app_name, agent_id) VALUES ('aaaaaaaa-0000-0000-0000-000000000001', 't1', 'alice', 'agent-platform', 'doc_assistant');
INSERT INTO chat.events (id, chat_id, tenant_id, user_id, invocation_id, author, event_time, content)
VALUES (gen_random_uuid(), 'aaaaaaaa-0000-0000-0000-000000000001', 't1', 'alice', 'inv1', 'user', now(), '{"parts":[{"text":"hi"}]}');
COMMIT;
BEGIN;
SELECT audit.set_context(:ctx_bob::jsonb);
DO $$ BEGIN IF (SELECT count(*) FROM chat.chats) <> 0 THEN RAISE EXCEPTION 'T7 FAIL: bob sees alice chat'; END IF; END $$;
DO $$
BEGIN
  INSERT INTO chat.chats (tenant_id, user_id, app_name, agent_id) VALUES ('t1', 'alice', 'agent-platform', 'doc_assistant'); -- 偽造 user_id
  RAISE EXCEPTION 'T7 FAIL: bob could create chat as alice';
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'T7 PASS: cannot create chat for another user';
END $$;
COMMIT;
DO $$
BEGIN
  PERFORM audit.set_context('{"actor_id":"user:alice","actor_type":"user","user_id":"alice","channel":"web","request_id":"018f0000-0000-7000-8000-0000000000c1"}'::jsonb);
  DELETE FROM chat.events;
  RAISE EXCEPTION 'T7 FAIL: bff could delete chat events';
EXCEPTION WHEN insufficient_privilege THEN
  RAISE NOTICE 'T7 PASS: chat.events append-only';
END $$;
RESET ROLE;
DO $$
DECLARE r record;
BEGIN
  SELECT * INTO r FROM audit.record_changes WHERE table_name = 'chat.events' AND op = 'INSERT' LIMIT 1;
  IF r.new_row->>'content' <> '***' THEN RAISE EXCEPTION 'T7 FAIL: chat content leaked into audit'; END IF;
  RAISE NOTICE 'T7 PASS: chat content redacted in record_changes';
END $$;

-------------------------------------------------------------------------------
-- T8 approvals：建立 → 確認 → 執行，異動軌跡帶 approval_id
-------------------------------------------------------------------------------
SET ROLE agent_gateway;
BEGIN;
SELECT audit.set_context(:ctx_alice::jsonb);
INSERT INTO gw.approvals (id, tenant_id, subject_id, agent_id, tool, action, args_sha256, args_redacted, nonce_sha256, expires_at, request_id)
VALUES ('bbbbbbbb-0000-0000-0000-000000000001', 't1', 'alice', 'doc_assistant', 'refund_order', 'write', 'h1', '{"order_id":"o1","amount":100}', 'n1', now() + interval '5 min', '018f0000-0000-7000-8000-000000000001');
COMMIT;
BEGIN;
SELECT audit.set_context((:ctx_alice::jsonb) || '{"approval_id":"bbbbbbbb-0000-0000-0000-000000000001","reason":"customer request"}');
UPDATE gw.approvals SET status = 'confirmed', confirmed_at = now() WHERE id = 'bbbbbbbb-0000-0000-0000-000000000001';
UPDATE gw.approvals SET status = 'executed',  executed_at  = now() WHERE id = 'bbbbbbbb-0000-0000-0000-000000000001';
COMMIT;
RESET ROLE;
DO $$
DECLARE n int;
BEGIN
  SELECT count(*) INTO n FROM audit.record_changes
   WHERE table_name = 'gw.approvals' AND op = 'UPDATE' AND approval_id = 'bbbbbbbb-0000-0000-0000-000000000001' AND reason = 'customer request';
  IF n <> 2 THEN RAISE EXCEPTION 'T8 FAIL: approval trail rows = %', n; END IF;
  IF (SELECT row_version FROM gw.approvals WHERE id = 'bbbbbbbb-0000-0000-0000-000000000001') <> 3 THEN RAISE EXCEPTION 'T8 FAIL: row_version'; END IF;
  RAISE NOTICE 'T8 PASS: approval trail with approval_id';
END $$;

-------------------------------------------------------------------------------
-- T9 DELETE 保留整列；TRUNCATE 被記錄；分區存在
-------------------------------------------------------------------------------
SET ROLE authz_svc;
BEGIN; SELECT audit.set_context(:ctx_admin::jsonb); DELETE FROM authz.subject_roles WHERE subject_id = 'alice'; COMMIT;
RESET ROLE;
DO $$
DECLARE r record;
BEGIN
  SELECT * INTO r FROM audit.record_changes WHERE table_name = 'authz.subject_roles' AND op = 'DELETE';
  IF r.old_row->>'role_id' <> 'sales_rep' OR r.new_row IS NOT NULL THEN RAISE EXCEPTION 'T9 FAIL: delete trail %', to_jsonb(r); END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_class WHERE relname = 'record_changes_' || to_char(now(), 'YYYYMM')) THEN
    RAISE EXCEPTION 'T9 FAIL: current month partition missing';
  END IF;
  IF EXISTS (SELECT 1 FROM audit.record_changes_default) THEN RAISE EXCEPTION 'T9 FAIL: rows landed in default partition'; END IF;
  RAISE NOTICE 'T9 PASS: delete trail + partitions';
END $$;

\echo ALL SMOKE TESTS PASSED
