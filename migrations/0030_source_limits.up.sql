-- 0030: 資料來源的用量護欄（P67）。自訂來源是別人的資料庫，平台要當個有節制的用戶。
-- max_concurrent：同時最多幾個查詢（每個 gateway 行程各自計算）；timeout_s：單次查詢最長幾秒（取代預設的 5 秒）；
-- daily_queries：每個曆日（UTC）最多幾次查詢，NULL = 不限。
ALTER TABLE authz.sources
  ADD COLUMN max_concurrent int NOT NULL DEFAULT 2 CHECK (max_concurrent BETWEEN 1 AND 16),
  ADD COLUMN timeout_s      int NOT NULL DEFAULT 5 CHECK (timeout_s BETWEEN 1 AND 30)   -- bff 等 gateway 最多 60 秒,
  ADD COLUMN daily_queries  int CHECK (daily_queries BETWEEN 1 AND 1000000);

-- 每日用量計數。gateway 在查詢前以一句 upsert 原子遞增並同時檢查上限，所以多個 gateway 共用同一個額度。
-- 不啟用 audit：這是計數器不是設定，每次查詢本身已有稽核事件。來源刪除後舊計數留著無妨（依日期自然過期）。
CREATE TABLE gw.source_usage (
  tenant_id text NOT NULL,
  source_id text NOT NULL,
  day       date NOT NULL,
  queries   int  NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, source_id, day)
);
GRANT SELECT, INSERT, UPDATE ON gw.source_usage TO agent_gateway;
GRANT USAGE ON SCHEMA gw TO authz_svc;   -- 管理畫面顯示今日用量
GRANT SELECT ON gw.source_usage TO authz_svc;
