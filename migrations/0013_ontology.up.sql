-- 0013: ontology（概念樹）+ 文件標籤（DESIGN §19 P10）。
-- 概念是分類樹（ltree path），借 NVIDIA auto-ontology 的「機器建議、人認證」：status suggested → certified。
-- 標籤只影響檢索範圍與排序，**不是權限**：kb.chunks 的 RLS 不看這兩張表，ACL 仍是唯一真實來源。
CREATE EXTENSION IF NOT EXISTS ltree;

CREATE TABLE kb.concepts (
  tenant_id    text  NOT NULL,
  id           text  NOT NULL CHECK (id ~ '^[a-z][a-z0-9_]{0,63}$'),
  parent_id    text,
  path         ltree NOT NULL,                                   -- parent.path || id；根節點 = id
  label        text  NOT NULL,
  synonyms     text[] NOT NULL DEFAULT '{}',
  description  text  NOT NULL DEFAULT '',
  kind         text  NOT NULL DEFAULT 'topic' CHECK (kind IN ('topic','entity','metric')),
  mapping      jsonb NOT NULL DEFAULT '{}',                      -- 資料面對應：{"table":"business.orders","columns":["status"]}
  status       text  NOT NULL DEFAULT 'suggested' CHECK (status IN ('suggested','certified')),
  certified_by text,
  certified_at timestamptz,
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (tenant_id, id),
  UNIQUE (tenant_id, path),
  FOREIGN KEY (tenant_id, parent_id) REFERENCES kb.concepts (tenant_id, id) ON DELETE CASCADE,
  CHECK (subpath(path, -1)::text = id),
  CHECK ((parent_id IS NULL) = (nlevel(path) = 1))
);
CREATE INDEX concepts_path_gist ON kb.concepts USING gist (path);

CREATE TABLE kb.doc_labels (
  doc_id       uuid NOT NULL REFERENCES authz.document_acl ON DELETE CASCADE,
  tenant_id    text NOT NULL,
  concept_id   text NOT NULL,
  source       text NOT NULL CHECK (source IN ('manual','suggested')),  -- 檢索只用 manual；suggested 等使用者接受
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (doc_id, concept_id),
  FOREIGN KEY (tenant_id, concept_id) REFERENCES kb.concepts (tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX doc_labels_concept_idx ON kb.doc_labels (tenant_id, concept_id);

SELECT audit.enable('kb.concepts',   '{tenant_id,id}');
SELECT audit.enable('kb.doc_labels', '{doc_id,concept_id}');

-- ponytail: 沒有 RLS。gateway 只透過 kb.chunks（有 RLS）JOIN 過來，不會獨立讀標籤；
-- authz 寫入前在程式檢查文件擁有者。標籤本身不含內容，也不是權限。
GRANT USAGE ON SCHEMA kb TO authz_svc;
GRANT SELECT, INSERT, UPDATE, DELETE ON kb.concepts, kb.doc_labels TO authz_svc;
GRANT SELECT ON kb.concepts, kb.doc_labels TO agent_gateway;
GRANT SELECT ON kb.concepts TO ingest_svc;
GRANT SELECT, INSERT, DELETE ON kb.doc_labels TO ingest_svc;   -- 重新 ingest 時重算 suggested
