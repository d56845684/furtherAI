-- 0011: archiver 角色（每日封存 job，docs/05-audit-trail §8.2）
-- 只讀稽核表 + 寫 archive_manifests；沒有任何 UPDATE/DELETE 稽核資料的能力。
GRANT USAGE ON SCHEMA audit TO archiver;
GRANT SELECT ON ALL TABLES IN SCHEMA audit TO archiver;
ALTER DEFAULT PRIVILEGES FOR ROLE audit_owner IN SCHEMA audit GRANT SELECT ON TABLES TO archiver;  -- 新 partition
GRANT INSERT, UPDATE (verified_at) ON audit.archive_manifests TO archiver;                         -- UPDATE 只為每週驗證戳記
GRANT EXECUTE ON FUNCTION audit.set_context(jsonb), audit.current_context(), audit.log_event(jsonb) TO archiver;
