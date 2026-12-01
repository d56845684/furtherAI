-- 0014: 個人 API 金鑰（DESIGN §19 P12）。機器用戶端（MCP、skills、腳本）以金鑰呼叫 bff，
-- bff 驗證後**自己簽一張短效 JWT**（sub = 金鑰擁有者）交給下游，所以 authz / gateway 仍只認 JWT，
-- 身分與權限來源不變。金鑰只存雜湊；使用紀錄走 audit.events（auth_method = apikey:<key_id>），
-- 這張表除了撤銷之外不更新，避免每次呼叫都產生 record_changes。
CREATE TABLE authz.api_keys (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id      text NOT NULL,
  subject_id     text NOT NULL REFERENCES authz.subjects (id),
  name           text NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
  key_id         text NOT NULL UNIQUE,            -- 公開部分：ak_<key_id>_<secret>
  secret_sha256  bytea NOT NULL,
  expires_at     timestamptz,
  revoked_at     timestamptz,
  revoked_by     text,
  created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by     text NOT NULL DEFAULT '',
  updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by     text NOT NULL DEFAULT '',
  row_version    bigint NOT NULL DEFAULT 1
);
CREATE INDEX api_keys_subject_idx ON authz.api_keys (subject_id);

SELECT audit.enable('authz.api_keys', '{id}', redact => '{secret_sha256}');

GRANT SELECT, INSERT, UPDATE ON authz.api_keys TO authz_svc;
GRANT USAGE ON SCHEMA authz TO bff_svc;
GRANT SELECT ON authz.api_keys, authz.subjects TO bff_svc;   -- 驗證金鑰、取擁有者名稱；寫入都在 authz
