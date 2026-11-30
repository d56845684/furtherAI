REVOKE INSERT, UPDATE ON audit.archive_manifests FROM archiver;
REVOKE SELECT ON ALL TABLES IN SCHEMA audit FROM archiver;
ALTER DEFAULT PRIVILEGES FOR ROLE audit_owner IN SCHEMA audit REVOKE SELECT ON TABLES FROM archiver;
REVOKE EXECUTE ON FUNCTION audit.set_context(jsonb), audit.current_context(), audit.log_event(jsonb) FROM archiver;
REVOKE USAGE ON SCHEMA audit FROM archiver;
