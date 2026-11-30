-- 0004: 權限真實來源（DESIGN.md §6.2）+ 標準稽核欄位
CREATE TABLE authz.subjects (
  id           text PRIMARY KEY,                 -- IdP sub
  tenant_id    text NOT NULL,
  display_name text,
  dept_ids     text[] NOT NULL DEFAULT '{}',
  disabled     boolean NOT NULL DEFAULT false,
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1
);
CREATE INDEX subjects_tenant_idx ON authz.subjects (tenant_id);
CREATE INDEX subjects_depts_idx  ON authz.subjects USING gin (dept_ids);

CREATE TABLE authz.roles (
  id           text PRIMARY KEY,                 -- 例如 sales_rep、platform_admin、auditor
  tenant_id    text NOT NULL,
  description  text,
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1
);

CREATE TABLE authz.subject_roles (
  subject_id   text NOT NULL REFERENCES authz.subjects ON DELETE CASCADE,
  role_id      text NOT NULL REFERENCES authz.roles    ON DELETE CASCADE,
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (subject_id, role_id)
);
CREATE INDEX subject_roles_role_idx ON authz.subject_roles (role_id);

CREATE TABLE authz.role_permissions (
  role_id      text NOT NULL REFERENCES authz.roles ON DELETE CASCADE,
  tool         text NOT NULL,                     -- tools.yaml 的 name
  action       text NOT NULL CHECK (action IN ('read','write')),
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (role_id, tool, action)
);

-- Agent ↔ 工具白名單（由 CI 從 tools.yaml / agents.yaml 同步；/v1/authorize 帶 agent_id 時檢查）
CREATE TABLE authz.agent_tools (
  agent_id     text NOT NULL,
  tool         text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (agent_id, tool)
);

-- 文件 ACL：權限的真實來源（kb.chunks 的 RLS 直接 JOIN 這張表）
CREATE TABLE authz.document_acl (
  doc_id       uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id    text NOT NULL,
  s3_key       text NOT NULL UNIQUE,
  title        text,
  allow_depts  text[] NOT NULL DEFAULT '{}',
  allow_users  text[] NOT NULL DEFAULT '{}',
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1
);
CREATE INDEX document_acl_tenant_idx ON authz.document_acl (tenant_id);
CREATE INDEX document_acl_depts_idx  ON authz.document_acl USING gin (allow_depts);
CREATE INDEX document_acl_users_idx  ON authz.document_acl USING gin (allow_users);

-- 稽核 trigger
SELECT audit.enable('authz.subjects',         '{id}');
SELECT audit.enable('authz.roles',            '{id}');
SELECT audit.enable('authz.subject_roles',    '{subject_id,role_id}');
SELECT audit.enable('authz.role_permissions', '{role_id,tool,action}');
SELECT audit.enable('authz.agent_tools', '{agent_id,tool}');
SELECT audit.enable('authz.document_acl',     '{doc_id}');

-- 權限
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA authz TO authz_svc;
GRANT SELECT ON authz.subjects, authz.document_acl TO agent_gateway;           -- RLS policy 子查詢需要
GRANT SELECT, INSERT, UPDATE, DELETE ON authz.document_acl TO ingest_svc;
GRANT SELECT ON authz.subjects TO ingest_svc;
