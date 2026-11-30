-- 0003: 稽核核心（DESIGN.md §12）。以 migrator 執行；所有物件 owner = audit_owner。
-- 約定：
--   * 應用程式對 audit.* 沒有任何直接 DML 權限，只能呼叫 SECURITY DEFINER 函式。
--   * 寫入前必須呼叫 audit.set_context(jsonb)（同一個 transaction）；沒有上下文的寫入一律失敗，
--     唯一例外是 migrator（記錄為 system:migration）。
--   * audit.enable(table, pk, redact) 為任一張表掛上 audit_stamp / audit_changes / audit_truncate trigger。

-------------------------------------------------------------------------------
-- 稽核表
-------------------------------------------------------------------------------
CREATE TABLE audit.record_changes (
  id             bigint GENERATED ALWAYS AS IDENTITY,
  occurred_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  tx_id          xid8        NOT NULL DEFAULT pg_current_xact_id(),
  table_name     text        NOT NULL,                    -- schema.table
  op             text        NOT NULL CHECK (op IN ('INSERT','UPDATE','DELETE','TRUNCATE')),
  row_pk         jsonb       NOT NULL,                    -- {"id": "..."}；TRUNCATE 為 {}
  old_row        jsonb,                                   -- 已遮罩；embedding 一律排除
  new_row        jsonb,
  changed_cols   text[],                                  -- UPDATE 時有變動的欄位（不含 updated_*/row_version）
  actor_id       text        NOT NULL,                    -- user:u_123 | service:ingest | system:migration
  actor_type     text        NOT NULL,                    -- user | service | system
  channel        text        NOT NULL,                    -- web | api | agent | sftp | batch | admin | migration
  agent_id       text,
  chat_id        text,
  tool           text,
  request_id     uuid        NOT NULL,                    -- system:migration 為 nil UUID
  trace_id       text,
  client_ip      inet,
  user_agent     text,
  reason         text,
  approval_id    uuid,
  db_user        text        NOT NULL DEFAULT session_user,
  PRIMARY KEY (id, occurred_at)
) PARTITION BY RANGE (occurred_at);
ALTER TABLE audit.record_changes OWNER TO audit_owner;
CREATE INDEX record_changes_row_idx     ON audit.record_changes (table_name, row_pk, occurred_at);
CREATE INDEX record_changes_actor_idx   ON audit.record_changes (actor_id, occurred_at);
CREATE INDEX record_changes_request_idx ON audit.record_changes (request_id);
CREATE INDEX record_changes_tx_idx      ON audit.record_changes (tx_id);

CREATE TABLE audit.events (
  id                bigint GENERATED ALWAYS AS IDENTITY,
  event_id          uuid        NOT NULL DEFAULT gen_random_uuid(), -- 建議由服務端產生 UUIDv7，重送時冪等
  occurred_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
  recorded_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
  actor_id          text        NOT NULL,
  actor_type        text        NOT NULL CHECK (actor_type IN ('user','service','system')),
  actor_name        text,
  tenant_id         text        NOT NULL,
  actor_roles       text[],
  actor_depts       text[],
  auth_method       text,                                 -- oidc | sftp_key | sftp_password | service_token
  session_ref       text,                                 -- session id 的 SHA-256
  channel           text        NOT NULL CHECK (channel IN ('web','api','agent','sftp','batch','admin','migration')),
  agent_id          text,
  chat_id           text,
  tool              text,
  model_alias       text,
  category          text        NOT NULL CHECK (category IN ('auth','access','change','permission','admin','export','security','system')),
  action            text        NOT NULL,                 -- login.success / document.read / order.refund / acl.update
  resource_type     text,
  resource_ids      text[],
  outcome           text        NOT NULL CHECK (outcome IN ('success','denied','failed')),
  reason_code       text,
  decision_basis    jsonb,
  approval_id       uuid,
  justification     text,
  client_ip         inet,
  user_agent        text,
  service           text        NOT NULL,                 -- bff | gateway | authz | ingest | sftpgo | idp | ci
  service_version   text        NOT NULL,                 -- git sha
  request_id        uuid,
  trace_id          text,
  details           jsonb,
  db_user           text        NOT NULL DEFAULT session_user,
  PRIMARY KEY (id, occurred_at),
  UNIQUE (event_id, occurred_at)
) PARTITION BY RANGE (occurred_at);
ALTER TABLE audit.events OWNER TO audit_owner;
CREATE INDEX events_actor_idx    ON audit.events (actor_id, occurred_at);
CREATE INDEX events_action_idx   ON audit.events (category, action, occurred_at);
CREATE INDEX events_resource_idx ON audit.events USING gin (resource_ids);
CREATE INDEX events_request_idx  ON audit.events (request_id);
CREATE INDEX events_chat_idx     ON audit.events (chat_id, occurred_at);

-- 每日封存 manifest（雜湊鏈）
CREATE TABLE audit.archive_manifests (
  table_name      text        NOT NULL CHECK (table_name IN ('record_changes','events')),
  archive_date    date        NOT NULL,
  partition_name  text        NOT NULL,
  s3_key          text        NOT NULL,
  file_sha256     text        NOT NULL,
  row_count       bigint      NOT NULL,
  id_min          bigint,
  id_max          bigint,
  prev_sha256     text,                                   -- 前一日 manifest_sha256
  manifest_sha256 text        NOT NULL,                   -- sha256(table_name|archive_date|file_sha256|row_count|id_min|id_max|prev_sha256)
  verified_at     timestamptz,                            -- 每週驗證 job 最後成功時間
  created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by      text        NOT NULL DEFAULT session_user,
  PRIMARY KEY (table_name, archive_date)
);
ALTER TABLE audit.archive_manifests OWNER TO audit_owner;

-- 稽核表禁止 UPDATE / DELETE（連 owner 也擋；superuser 的帶外操作由 pgaudit 記錄）
CREATE FUNCTION audit._deny_modify() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $$
BEGIN
  RAISE EXCEPTION 'audit tables are append-only (% on %.%)', TG_OP, TG_TABLE_SCHEMA, TG_TABLE_NAME
    USING ERRCODE = 'insufficient_privilege';
END $$;
ALTER FUNCTION audit._deny_modify() OWNER TO audit_owner;
CREATE TRIGGER deny_modify BEFORE UPDATE OR DELETE ON audit.record_changes FOR EACH ROW EXECUTE FUNCTION audit._deny_modify();
CREATE TRIGGER deny_modify BEFORE UPDATE OR DELETE ON audit.events         FOR EACH ROW EXECUTE FUNCTION audit._deny_modify();
CREATE TRIGGER deny_modify BEFORE DELETE           ON audit.archive_manifests FOR EACH ROW EXECUTE FUNCTION audit._deny_modify();

-------------------------------------------------------------------------------
-- Partition 管理：月分區 + DEFAULT 分區兜底（分區漏建時稽核寫入不會失敗 → 服務不中斷）
-------------------------------------------------------------------------------
CREATE FUNCTION audit.ensure_partitions(p_months_ahead int DEFAULT 1) RETURNS int
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
  t text; m date; created int := 0; pname text;
BEGIN
  FOREACH t IN ARRAY ARRAY['record_changes','events'] LOOP
    FOR i IN 0..p_months_ahead LOOP
      m := (date_trunc('month', now()) + make_interval(months => i))::date;
      pname := format('%s_%s', t, to_char(m, 'YYYYMM'));
      IF to_regclass('audit.' || pname) IS NULL THEN
        EXECUTE format('CREATE TABLE audit.%I PARTITION OF audit.%I FOR VALUES FROM (%L) TO (%L)',
                       pname, t, m, m + interval '1 month');
        EXECUTE format('ALTER TABLE audit.%I OWNER TO audit_owner', pname);
        created := created + 1;
      END IF;
    END LOOP;
  END LOOP;
  RETURN created;
END $$;
ALTER FUNCTION audit.ensure_partitions(int) OWNER TO audit_owner;

CREATE TABLE audit.record_changes_default PARTITION OF audit.record_changes DEFAULT;
CREATE TABLE audit.events_default         PARTITION OF audit.events         DEFAULT;
ALTER TABLE audit.record_changes_default OWNER TO audit_owner;
ALTER TABLE audit.events_default         OWNER TO audit_owner;
SELECT audit.ensure_partitions(2);

-------------------------------------------------------------------------------
-- 稽核上下文
-------------------------------------------------------------------------------
-- 回傳目前 transaction 的稽核上下文；未設定回傳 NULL
CREATE FUNCTION audit.current_context() RETURNS jsonb
LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
  SELECT nullif(current_setting('audit.ctx', true), '')::jsonb
$$;
ALTER FUNCTION audit.current_context() OWNER TO audit_owner;

-- 設定稽核上下文（transaction 範圍）。必填：actor_id, actor_type, channel, request_id。
-- 同時把 RLS 用的 app.user_id / app.tenant_id / app.dept_ids 設好（只設有提供的鍵）。
CREATE FUNCTION audit.set_context(p jsonb) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE k text;
BEGIN
  IF p IS NULL OR jsonb_typeof(p) <> 'object' THEN
    RAISE EXCEPTION 'audit.set_context: context must be a JSON object' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  FOREACH k IN ARRAY ARRAY['actor_id','actor_type','channel','request_id'] LOOP
    IF coalesce(p->>k, '') = '' THEN
      RAISE EXCEPTION 'audit.set_context: missing required key "%"', k USING ERRCODE = 'invalid_parameter_value';
    END IF;
  END LOOP;
  IF p->>'actor_type' NOT IN ('user','service','system') THEN
    RAISE EXCEPTION 'audit.set_context: invalid actor_type "%"', p->>'actor_type' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF p->>'channel' NOT IN ('web','api','agent','sftp','batch','admin','migration') THEN
    RAISE EXCEPTION 'audit.set_context: invalid channel "%"', p->>'channel' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  PERFORM (p->>'request_id')::uuid;                       -- 型別驗證
  IF p ? 'approval_id' THEN PERFORM (p->>'approval_id')::uuid; END IF;
  IF p ? 'client_ip'   THEN PERFORM (p->>'client_ip')::inet;   END IF;

  PERFORM set_config('audit.ctx', p::text, true);
  IF p ? 'user_id'   THEN PERFORM set_config('app.user_id',   p->>'user_id',   true); END IF;
  IF p ? 'tenant_id' THEN PERFORM set_config('app.tenant_id', p->>'tenant_id', true); END IF;
  IF p ? 'dept_ids'  THEN
    PERFORM set_config('app.dept_ids',
      (SELECT string_agg(x, ',') FROM jsonb_array_elements_text(p->'dept_ids') x), true);
  END IF;
END $$;
ALTER FUNCTION audit.set_context(jsonb) OWNER TO audit_owner;

-- 實際呼叫者（SECURITY DEFINER 內 current_user 會變成 owner，所以用 role 設定 / session_user 判斷）
CREATE FUNCTION audit._caller() RETURNS text
LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
  SELECT CASE WHEN coalesce(current_setting('role', true), 'none') IN ('none', '') THEN session_user::text
              ELSE current_setting('role', true) END
$$;
ALTER FUNCTION audit._caller() OWNER TO audit_owner;

-- 解析 actor；無上下文時只有 migrator 允許（system:migration），其餘 RAISE → 寫入失敗（fail closed）
CREATE FUNCTION audit._actor() RETURNS text
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, pg_temp AS $$
DECLARE ctx jsonb := audit.current_context();
BEGIN
  IF ctx IS NOT NULL THEN
    RETURN ctx->>'actor_id';
  END IF;
  IF pg_has_role(audit._caller(), 'migrator', 'MEMBER') THEN
    RETURN 'system:migration';
  END IF;
  RAISE EXCEPTION 'audit context not set: call audit.set_context(jsonb) in this transaction before writing'
    USING ERRCODE = 'insufficient_privilege', HINT = 'see DESIGN.md §12.3';
END $$;
ALTER FUNCTION audit._actor() OWNER TO audit_owner;

-------------------------------------------------------------------------------
-- ① 標準欄位 BEFORE trigger：應用程式填的值一律被覆蓋
-------------------------------------------------------------------------------
CREATE FUNCTION audit.stamp() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE v_actor text := audit._actor(); v_now timestamptz := clock_timestamp();
BEGIN
  IF TG_OP = 'INSERT' THEN
    NEW.created_at  := v_now;  NEW.created_by := v_actor;
    NEW.updated_at  := v_now;  NEW.updated_by := v_actor;
    NEW.row_version := 1;
  ELSE
    NEW.created_at  := OLD.created_at; NEW.created_by := OLD.created_by;   -- 不可修改
    NEW.updated_at  := v_now;          NEW.updated_by := v_actor;
    NEW.row_version := OLD.row_version + 1;
  END IF;
  RETURN NEW;
END $$;
ALTER FUNCTION audit.stamp() OWNER TO audit_owner;

-------------------------------------------------------------------------------
-- ② 異動軌跡 AFTER trigger。TG_ARGV[0] = pk 欄位（逗號分隔）、TG_ARGV[1] = 遮罩欄位（逗號分隔）
-------------------------------------------------------------------------------
CREATE FUNCTION audit.log_changes() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
  pk_cols  text[] := string_to_array(coalesce(TG_ARGV[0], ''), ',');
  redact   text[] := coalesce(string_to_array(nullif(TG_ARGV[1], ''), ','), '{}');
  ctx      jsonb  := coalesce(audit.current_context(), '{}'::jsonb);
  v_actor  text   := audit._actor();
  v_old jsonb; v_new jsonb; v_pk jsonb := '{}'::jsonb; v_changed text[]; c text;
BEGIN
  IF TG_OP IN ('UPDATE','DELETE') THEN v_old := to_jsonb(OLD) - 'embedding'; END IF;
  IF TG_OP IN ('INSERT','UPDATE') THEN v_new := to_jsonb(NEW) - 'embedding'; END IF;

  IF TG_OP = 'UPDATE' THEN
    SELECT coalesce(array_agg(key ORDER BY key), '{}') INTO v_changed
      FROM jsonb_each(v_new) n
     WHERE v_old -> n.key IS DISTINCT FROM n.value
       AND n.key NOT IN ('updated_at','updated_by','row_version');
  END IF;

  IF TG_OP <> 'TRUNCATE' THEN
    FOREACH c IN ARRAY pk_cols LOOP
      v_pk := v_pk || jsonb_build_object(c, coalesce(v_new, v_old) -> c);
    END LOOP;
  END IF;

  FOREACH c IN ARRAY redact LOOP
    IF v_old ? c THEN v_old := jsonb_set(v_old, ARRAY[c], '"***"'); END IF;
    IF v_new ? c THEN v_new := jsonb_set(v_new, ARRAY[c], '"***"'); END IF;
  END LOOP;

  INSERT INTO audit.record_changes
        (table_name, op, row_pk, old_row, new_row, changed_cols,
         actor_id, actor_type, channel, agent_id, chat_id, tool,
         request_id, trace_id, client_ip, user_agent, reason, approval_id)
  VALUES (TG_TABLE_SCHEMA || '.' || TG_TABLE_NAME, TG_OP, v_pk, v_old, v_new, v_changed,
          v_actor, coalesce(ctx->>'actor_type', 'system'), coalesce(ctx->>'channel', 'migration'),
          ctx->>'agent_id', ctx->>'chat_id', ctx->>'tool',
          coalesce((ctx->>'request_id')::uuid, '00000000-0000-0000-0000-000000000000'::uuid),
          ctx->>'trace_id', (ctx->>'client_ip')::inet, ctx->>'user_agent', ctx->>'reason',
          (ctx->>'approval_id')::uuid);
  RETURN NULL;
END $$;
ALTER FUNCTION audit.log_changes() OWNER TO audit_owner;

-------------------------------------------------------------------------------
-- 為一張表掛上稽核 trigger（由 migrator 以表 owner 身分執行；SECURITY INVOKER）
-------------------------------------------------------------------------------
CREATE FUNCTION audit.enable(p_table regclass, pk text[], redact text[] DEFAULT '{}')
RETURNS void LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $$
DECLARE missing text[]; bad_pk text[]; t text;
BEGIN
  SELECT array_agg(c) INTO missing
    FROM unnest(ARRAY['created_at','created_by','updated_at','updated_by','row_version']) c
   WHERE NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = p_table AND attname = c AND NOT attisdropped);
  IF missing IS NOT NULL THEN
    RAISE EXCEPTION 'audit.enable(%): missing standard columns %', p_table, missing;
  END IF;
  SELECT array_agg(c) INTO bad_pk FROM unnest(pk) c
   WHERE NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = p_table AND attname = c AND NOT attisdropped);
  IF bad_pk IS NOT NULL OR cardinality(pk) = 0 THEN
    RAISE EXCEPTION 'audit.enable(%): invalid pk columns %', p_table, bad_pk;
  END IF;

  -- 重跑安全：先移除既有同名 trigger
  FOR t IN SELECT tgname FROM pg_trigger WHERE tgrelid = p_table AND tgname IN ('audit_stamp','audit_changes','audit_truncate') LOOP
    EXECUTE format('DROP TRIGGER %I ON %s', t, p_table);
  END LOOP;
  EXECUTE format('CREATE TRIGGER audit_stamp BEFORE INSERT OR UPDATE ON %s FOR EACH ROW EXECUTE FUNCTION audit.stamp()', p_table);
  EXECUTE format('CREATE TRIGGER audit_changes AFTER INSERT OR UPDATE OR DELETE ON %s FOR EACH ROW EXECUTE FUNCTION audit.log_changes(%L, %L)',
                 p_table, array_to_string(pk, ','), array_to_string(redact, ','));
  EXECUTE format('CREATE TRIGGER audit_truncate AFTER TRUNCATE ON %s FOR EACH STATEMENT EXECUTE FUNCTION audit.log_changes(%L, %L)',
                 p_table, array_to_string(pk, ','), array_to_string(redact, ','));
END $$;
ALTER FUNCTION audit.enable(regclass, text[], text[]) OWNER TO audit_owner;

-------------------------------------------------------------------------------
-- ③ 事件軌跡：應用程式唯一的寫入入口。缺少的關聯欄位從稽核上下文補齊。回傳 event_id。
-------------------------------------------------------------------------------
CREATE FUNCTION audit.log_event(p jsonb) RETURNS uuid
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
  ctx jsonb := coalesce(audit.current_context(), '{}'::jsonb);
  e   jsonb;
  v_event_id uuid;
  k text;
BEGIN
  IF p IS NULL OR jsonb_typeof(p) <> 'object' THEN
    RAISE EXCEPTION 'audit.log_event: event must be a JSON object' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  -- 上下文為預設值，事件本身的欄位優先
  e := jsonb_strip_nulls(
         jsonb_build_object(
           'actor_id',   ctx->>'actor_id',   'actor_type', ctx->>'actor_type',
           'tenant_id',  ctx->>'tenant_id',  'channel',    ctx->>'channel',
           'agent_id',   ctx->>'agent_id',   'chat_id',    ctx->>'chat_id',
           'tool',       ctx->>'tool',       'request_id', ctx->>'request_id',
           'trace_id',   ctx->>'trace_id',   'client_ip',  ctx->>'client_ip',
           'user_agent', ctx->>'user_agent', 'approval_id', ctx->>'approval_id',
           'justification', ctx->>'reason')
       ) || p;
  FOREACH k IN ARRAY ARRAY['actor_id','actor_type','tenant_id','channel','category','action','outcome','service','service_version'] LOOP
    IF coalesce(e->>k, '') = '' THEN
      RAISE EXCEPTION 'audit.log_event: missing required key "%"', k USING ERRCODE = 'invalid_parameter_value';
    END IF;
  END LOOP;

  v_event_id := coalesce((e->>'event_id')::uuid, gen_random_uuid());
  INSERT INTO audit.events
        (event_id, occurred_at, actor_id, actor_type, actor_name, tenant_id, actor_roles, actor_depts,
         auth_method, session_ref, channel, agent_id, chat_id, tool, model_alias,
         category, action, resource_type, resource_ids, outcome, reason_code, decision_basis,
         approval_id, justification, client_ip, user_agent, service, service_version,
         request_id, trace_id, details)
  VALUES (v_event_id,
          coalesce((e->>'occurred_at')::timestamptz, clock_timestamp()),
          e->>'actor_id', e->>'actor_type', e->>'actor_name', e->>'tenant_id',
          (SELECT array_agg(x) FROM jsonb_array_elements_text(e->'actor_roles') x),
          (SELECT array_agg(x) FROM jsonb_array_elements_text(e->'actor_depts') x),
          e->>'auth_method', e->>'session_ref', e->>'channel', e->>'agent_id', e->>'chat_id', e->>'tool', e->>'model_alias',
          e->>'category', e->>'action', e->>'resource_type',
          (SELECT array_agg(x) FROM jsonb_array_elements_text(e->'resource_ids') x),
          e->>'outcome', e->>'reason_code', e->'decision_basis',
          (e->>'approval_id')::uuid, e->>'justification', (e->>'client_ip')::inet, e->>'user_agent',
          e->>'service', e->>'service_version',
          (e->>'request_id')::uuid, e->>'trace_id', e->'details')
  ON CONFLICT (event_id, occurred_at) DO NOTHING;
  RETURN v_event_id;
END $$;
ALTER FUNCTION audit.log_event(jsonb) OWNER TO audit_owner;

-------------------------------------------------------------------------------
-- 權限：只開函式
-------------------------------------------------------------------------------
REVOKE ALL ON ALL TABLES    IN SCHEMA audit FROM PUBLIC;
REVOKE ALL ON ALL FUNCTIONS IN SCHEMA audit FROM PUBLIC;
GRANT EXECUTE ON FUNCTION audit.set_context(jsonb), audit.current_context(), audit.log_event(jsonb)
  TO authz_svc, agent_gateway, ingest_svc, bff_svc, migrator;
GRANT EXECUTE ON FUNCTION audit.stamp(), audit.log_changes(), audit._actor(), audit._caller(), audit._deny_modify()
  TO authz_svc, agent_gateway, ingest_svc, bff_svc, migrator;
GRANT EXECUTE ON FUNCTION audit.enable(regclass, text[], text[]), audit.ensure_partitions(int) TO migrator;
GRANT SELECT ON ALL TABLES IN SCHEMA audit TO auditor;
ALTER DEFAULT PRIVILEGES FOR ROLE audit_owner IN SCHEMA audit GRANT SELECT ON TABLES TO auditor;  -- 新 partition 自動可讀
