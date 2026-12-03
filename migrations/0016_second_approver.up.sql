-- 0016: 第二人核准與金額上限（P16，DESIGN §19.2 待決 #1）。
-- 金額超過 tools.yaml limits.second_approver_above 的高風險呼叫，使用者確認後進
-- awaiting_approver，由另一位具 approver_roles 的使用者在 /v1/approvals 核准後才執行。
ALTER TABLE gw.approvals
  ADD COLUMN amount                 numeric(14,2),                      -- limits.amount_field 的值；每日累計用
  ADD COLUMN approver_id            text REFERENCES authz.subjects (id), -- 第二人
  ADD COLUMN approved_at            timestamptz,
  ADD COLUMN approver_justification text,
  DROP CONSTRAINT approvals_status_check,
  ADD CONSTRAINT approvals_status_check
      CHECK (status IN ('pending','confirmed','awaiting_approver','executed','rejected','expired','failed')),
  ADD CONSTRAINT approvals_four_eyes CHECK (approver_id IS NULL OR approver_id <> subject_id);

CREATE INDEX approvals_awaiting_idx ON gw.approvals (tenant_id, expires_at) WHERE status = 'awaiting_approver';

-- 核准人的角色與申請人的授權在 gateway 內以 SQL 複核（申請人的 token 此時已不在手上）
GRANT SELECT ON authz.subject_roles, authz.role_permissions TO agent_gateway;
