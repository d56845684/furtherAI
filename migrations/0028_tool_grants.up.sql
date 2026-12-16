-- 0028: 個別授權（P52）。tools.yaml 裡 risk: critical 的工具（跑程式、資料送出平台、外部工具）
-- 不隨角色附帶：除了角色權限與 agent 的工具清單，使用者還要有一筆未過期、未撤銷的授權才能呼叫。
-- 授權由 platform_admin 給別人（不能給自己）、必填理由與到期日；撤銷 = 填 revoked_at，紀錄留著。
CREATE TABLE authz.tool_grants (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id   text NOT NULL,
  subject_id  text NOT NULL REFERENCES authz.subjects (id) ON DELETE CASCADE,
  tool        text NOT NULL CHECK (tool ~ '^[a-z][a-z0-9_]{0,63}$'),
  reason      text NOT NULL CHECK (length(reason) BETWEEN 1 AND 500),
  granted_by  text NOT NULL,
  expires_at  timestamptz NOT NULL,
  revoked_at  timestamptz,
  revoked_by  text,
  created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by  text NOT NULL DEFAULT '',
  updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by  text NOT NULL DEFAULT '',
  row_version bigint NOT NULL DEFAULT 1
);
CREATE INDEX tool_grants_subject_idx ON authz.tool_grants (subject_id, tool) WHERE revoked_at IS NULL;
SELECT audit.enable('authz.tool_grants', '{id}');
GRANT SELECT, INSERT, UPDATE, DELETE ON authz.tool_grants TO authz_svc;   -- DELETE：只有測試清理用
