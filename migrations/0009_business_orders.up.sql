-- 0009: 業務資料範例 orders（DESIGN.md §9）。正式環境業務 PG 是另一個 instance：
-- 在該 DB 套用 0001～0003 後套用本檔；本機 compose 與平台 PG 同一個 instance。
CREATE SCHEMA IF NOT EXISTS business;
GRANT USAGE ON SCHEMA business TO agent_gateway;

CREATE TABLE business.orders (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id    text NOT NULL,
  dept_id      text NOT NULL,
  owner_id     text NOT NULL,                       -- 業務負責人（IdP sub）
  customer_id  text NOT NULL,
  amount       numeric(14,2) NOT NULL CHECK (amount >= 0),
  currency     char(3) NOT NULL DEFAULT 'TWD',
  status       text NOT NULL CHECK (status IN ('open','paid','refunded','cancelled')),
  card_last4   char(4),
  card_token   text,                                -- 遮罩欄位（不得出現在稽核軌跡或工具結果）
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1
);
CREATE INDEX orders_dept_idx  ON business.orders (tenant_id, dept_id);
CREATE INDEX orders_owner_idx ON business.orders (owner_id);

ALTER TABLE business.orders ENABLE ROW LEVEL SECURITY;
ALTER TABLE business.orders FORCE ROW LEVEL SECURITY;         -- table owner 也受限

-- 業務 PG 無法 JOIN authz.subjects：閘道把 /authorize 回傳的 subject 經 audit.set_context 寫進 app.*
CREATE POLICY orders_read ON business.orders FOR SELECT TO agent_gateway USING (
  tenant_id = current_setting('app.tenant_id', true)
  AND (dept_id = ANY (string_to_array(current_setting('app.dept_ids', true), ','))
       OR owner_id = current_setting('app.user_id', true))
);
-- 寫入（P2 refund_order）：只能改自己部門，且必須有 approval_id
CREATE POLICY orders_write ON business.orders FOR UPDATE TO agent_gateway
  USING (tenant_id = current_setting('app.tenant_id', true)
         AND dept_id = ANY (string_to_array(current_setting('app.dept_ids', true), ',')))
  WITH CHECK (tenant_id = current_setting('app.tenant_id', true)
         AND (audit.current_context() ->> 'approval_id') IS NOT NULL);

SELECT audit.enable('business.orders', '{id}', '{card_token}');

GRANT SELECT, UPDATE ON business.orders TO agent_gateway;      -- 無 INSERT / DELETE：Agent 不建立、不刪除訂單
