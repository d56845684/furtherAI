-- 角色為全 cluster 共用，down 只收回本 DB 的權限，不 DROP ROLE（可能被其他 DB 使用）
REVOKE ALL ON SCHEMA authz, kb, chat, gw, audit FROM authz_svc, agent_gateway, ingest_svc, bff_svc, auditor;
REVOKE audit_owner FROM migrator;
