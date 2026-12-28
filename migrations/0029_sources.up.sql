-- 0029: 管理員自訂的資料來源（P65）。指標的 mapping.source 指到這裡的 id；內建的 default（業務資料庫）不在表裡，由部署設定決定。
-- url_sealed：連線字串以 AES-256-GCM 加密後存放（internal/secretbox，金鑰在 SOURCE_ENC_KEYS，AAD 綁 tenant 與 id），
-- 任何 API 都不回傳；audit.record_changes 裡看到的也只是密文。
-- gateway 要讀（執行指標時開連線），所以給 agent_gateway SELECT。
CREATE TABLE authz.sources (
  tenant_id   text NOT NULL,
  id          text NOT NULL CHECK (id ~ '^[a-z][a-z0-9_]{0,63}$' AND id <> 'default'),
  kind        text NOT NULL CHECK (kind IN ('postgres', 'mysql', 'clickhouse')),
  label       text NOT NULL CHECK (length(label) BETWEEN 1 AND 100),
  url_sealed  text NOT NULL,
  enabled     boolean NOT NULL DEFAULT true,
  created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by  text NOT NULL DEFAULT '',
  updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by  text NOT NULL DEFAULT '',
  row_version bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (tenant_id, id)
);
SELECT audit.enable('authz.sources', '{tenant_id,id}');
GRANT SELECT, INSERT, UPDATE, DELETE ON authz.sources TO authz_svc;
GRANT SELECT ON authz.sources TO agent_gateway;
