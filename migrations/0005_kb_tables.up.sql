-- 0005: 知識庫 chunks + 向量（DESIGN.md §8.1）；ACL 不複製，RLS 直接 JOIN authz 真實來源

-- ponytail: convert_to() 是 STABLE（依 server_encoding），generated column 需要 IMMUTABLE；DB 編碼固定為 UTF8 不會變，包一層即可
CREATE FUNCTION kb.sha256_text(t text) RETURNS bytea
LANGUAGE sql IMMUTABLE PARALLEL SAFE STRICT SET search_path = pg_catalog, pg_temp AS $$
  SELECT sha256(convert_to(t, 'UTF8'))
$$;
CREATE TABLE kb.chunks (
  id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  doc_id         uuid NOT NULL REFERENCES authz.document_acl ON DELETE CASCADE,
  tenant_id      text NOT NULL,
  seq            int  NOT NULL,                                  -- 在文件中的順序
  content        text NOT NULL,
  content_sha256 bytea GENERATED ALWAYS AS (kb.sha256_text(content)) STORED,                    -- 稽核只記雜湊
  embedding      vector(1024) NOT NULL,                          -- 維度依 embedding 模型；HNSW 上限 2000 維
  created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by     text NOT NULL DEFAULT '',
  updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by     text NOT NULL DEFAULT '',
  row_version    bigint NOT NULL DEFAULT 1,
  UNIQUE (doc_id, seq)
);
CREATE INDEX chunks_embedding_hnsw ON kb.chunks USING hnsw (embedding vector_cosine_ops);
CREATE INDEX chunks_doc_idx        ON kb.chunks (doc_id);
CREATE INDEX chunks_tenant_idx     ON kb.chunks (tenant_id);

ALTER TABLE kb.chunks ENABLE ROW LEVEL SECURITY;
ALTER TABLE kb.chunks FORCE ROW LEVEL SECURITY;

-- 讀取：呼叫者（app.user_id）必須在 document_acl 的 allow_users，或其部門與 allow_depts 有交集；停權立即無效
CREATE POLICY chunks_read ON kb.chunks FOR SELECT USING (
  EXISTS (
    SELECT 1
      FROM authz.document_acl a
      JOIN authz.subjects s ON s.id = current_setting('app.user_id')
     WHERE a.doc_id = kb.chunks.doc_id
       AND a.tenant_id = s.tenant_id
       AND NOT s.disabled
       AND (s.id = ANY (a.allow_users) OR a.allow_depts && s.dept_ids)
  )
);
-- 寫入只有 ingest_svc（BYPASSRLS）；沒有 INSERT/UPDATE/DELETE policy → 其他角色一律拒絕

-- ingest 失敗紀錄（管理後台可重跑）
CREATE TABLE kb.ingest_failures (
  id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  tenant_id       text,
  s3_key          text NOT NULL,
  etag            text,
  event_type      text NOT NULL CHECK (event_type IN ('upload','delete','rename')),
  payload         jsonb NOT NULL,                                -- SFTPGo 事件原文（已去除憑證）
  error           text NOT NULL,
  attempts        int  NOT NULL DEFAULT 1,
  last_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  resolved_at     timestamptz,
  resolved_by     text,
  created_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by      text NOT NULL DEFAULT '',
  updated_at      timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by      text NOT NULL DEFAULT '',
  row_version     bigint NOT NULL DEFAULT 1
);
CREATE INDEX ingest_failures_open_idx ON kb.ingest_failures (last_attempt_at) WHERE resolved_at IS NULL;

SELECT audit.enable('kb.chunks',          '{id}', redact => '{content}');  -- content 遮罩，embedding 由 trigger 排除
SELECT audit.enable('kb.ingest_failures', '{id}');

GRANT SELECT ON kb.chunks TO agent_gateway;
GRANT SELECT, INSERT, UPDATE, DELETE ON kb.chunks, kb.ingest_failures TO ingest_svc;
GRANT SELECT, UPDATE ON kb.ingest_failures TO bff_svc;                      -- 管理後台標記重跑 / 已解決
