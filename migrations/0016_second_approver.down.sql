REVOKE SELECT ON authz.subject_roles, authz.role_permissions FROM agent_gateway;
DROP INDEX IF EXISTS gw.approvals_awaiting_idx;
UPDATE gw.approvals SET status = 'failed' WHERE status = 'awaiting_approver';
ALTER TABLE gw.approvals
  DROP CONSTRAINT approvals_four_eyes,
  DROP CONSTRAINT approvals_status_check,
  ADD CONSTRAINT approvals_status_check CHECK (status IN ('pending','confirmed','executed','rejected','expired','failed')),
  DROP COLUMN amount, DROP COLUMN approver_id, DROP COLUMN approved_at, DROP COLUMN approver_justification;
