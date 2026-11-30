DROP FUNCTION IF EXISTS audit.log_event(jsonb);
DROP FUNCTION IF EXISTS audit.enable(regclass, text[], text[]);
DROP FUNCTION IF EXISTS audit.log_changes();
DROP FUNCTION IF EXISTS audit.stamp();
DROP FUNCTION IF EXISTS audit._actor();
DROP FUNCTION IF EXISTS audit._caller();
DROP FUNCTION IF EXISTS audit.set_context(jsonb);
DROP FUNCTION IF EXISTS audit.current_context();
DROP FUNCTION IF EXISTS audit.ensure_partitions(int);
DROP TABLE IF EXISTS audit.archive_manifests;
DROP TABLE IF EXISTS audit.events;           -- 含所有 partition
DROP TABLE IF EXISTS audit.record_changes;
DROP FUNCTION IF EXISTS audit._deny_modify();
