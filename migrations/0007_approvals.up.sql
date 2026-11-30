-- 0007: 高風險工具的確認紀錄（DESIGN.md §10 步驟 5）。Valkey 的 nonce 是快速路徑；這張表是可稽核的持久紀錄。
-- approval_id 會寫進 audit.record_changes / audit.events 的 approval_id 欄位。
CREATE TABLE gw.approvals (
  id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),   -- = approval_id
  tenant_id      text NOT NULL,
  subject_id     text NOT NULL REFERENCES authz.subjects (id), -- 被要求確認的使用者（必須與執行者相同）
  agent_id       text NOT NULL,
  chat_id        uuid,
  tool           text NOT NULL,
  action         text NOT NULL CHECK (action IN ('read','write')),
  args_sha256    text NOT NULL,                                -- 參數雜湊；確認時必須一致
  args_redacted  jsonb NOT NULL,                               -- 顯示在確認卡片的參數（已遮罩）
  nonce_sha256   text NOT NULL UNIQUE,                         -- 不存原始 nonce
  status         text NOT NULL DEFAULT 'pending'
                 CHECK (status IN ('pending','confirmed','executed','rejected','expired','failed')),
  requested_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  expires_at     timestamptz NOT NULL,                         -- requested_at + 5 分鐘
  confirmed_at   timestamptz,
  confirmed_ip   inet,
  executed_at    timestamptz,
  justification  text,                                         -- 使用者在確認卡片輸入的理由
  request_id     uuid NOT NULL,                                -- 發起的 request
  trace_id       text,
  created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by     text NOT NULL DEFAULT '',
  updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by     text NOT NULL DEFAULT '',
  row_version    bigint NOT NULL DEFAULT 1,
  CHECK (expires_at > requested_at),
  CHECK (status <> 'executed' OR confirmed_at IS NOT NULL)
);
CREATE INDEX approvals_subject_idx ON gw.approvals (subject_id, requested_at DESC);
CREATE INDEX approvals_pending_idx ON gw.approvals (expires_at) WHERE status = 'pending';

SELECT audit.enable('gw.approvals', '{id}');

GRANT SELECT, INSERT, UPDATE ON gw.approvals TO agent_gateway;   -- 狀態只能往前推進（由應用層保證；每次變更都進 record_changes）
