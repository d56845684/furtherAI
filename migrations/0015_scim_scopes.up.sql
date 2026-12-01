-- 0015: SCIM 佈建欄位 + API 金鑰 scope（DESIGN §19 P13）
ALTER TABLE authz.subjects
  ADD COLUMN IF NOT EXISTS user_name text,          -- SCIM userName（UPN / email），IdP 的登入識別
  ADD COLUMN IF NOT EXISTS email     text;
CREATE UNIQUE INDEX IF NOT EXISTS subjects_tenant_user_name_idx ON authz.subjects (tenant_id, lower(user_name)) WHERE user_name IS NOT NULL;

ALTER TABLE authz.api_keys
  ADD COLUMN IF NOT EXISTS scopes   text[] NOT NULL DEFAULT '{}',   -- 允許的工具名；空 = 擁有者全部權限
  ADD COLUMN IF NOT EXISTS ip_allow text[] NOT NULL DEFAULT '{}';   -- CIDR；空 = 不限
