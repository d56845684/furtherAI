-- 0002: DB 角色（最小權限）。密碼 / IAM 認證在 migration 之外設定（Secrets Manager / RDS IAM）。
DO $$
DECLARE r text;
BEGIN
  -- 擁有 audit schema 與所有 SECURITY DEFINER 稽核函式；不可登入
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'audit_owner') THEN
    CREATE ROLE audit_owner NOLOGIN NOINHERIT;
  END IF;
  -- 執行 migration 的角色；擁有業務 schema；無稽核上下文的寫入以 system:migration 記錄
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'migrator') THEN
    CREATE ROLE migrator LOGIN NOSUPERUSER NOBYPASSRLS;
  END IF;
  -- 應用程式服務角色
  FOREACH r IN ARRAY ARRAY['authz_svc','agent_gateway','bff_svc'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE', r);
    END IF;
  END LOOP;
  -- ingest 只走寫入路徑，需要 BYPASSRLS 才能寫入 kb.chunks（FORCE RLS 且只有 SELECT policy）
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'ingest_svc') THEN
    CREATE ROLE ingest_svc LOGIN NOSUPERUSER BYPASSRLS NOCREATEDB NOCREATEROLE;
  END IF;
  -- 稽核查詢（管理後台稽核端點專用連線）；只能 SELECT audit.*
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'auditor') THEN
    CREATE ROLE auditor LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
  END IF;
  -- 每日封存 job；SELECT audit.* + 寫 archive_manifests（物件權限在 0011）
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'archiver') THEN
    CREATE ROLE archiver LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
  END IF;
END $$;

-- schema 擁有者
ALTER SCHEMA authz OWNER TO migrator;
ALTER SCHEMA kb    OWNER TO migrator;
ALTER SCHEMA chat  OWNER TO migrator;
ALTER SCHEMA gw    OWNER TO migrator;
ALTER SCHEMA audit OWNER TO audit_owner;
GRANT audit_owner TO migrator;             -- migrator 才能建立/變更 audit 物件並指定 owner
DO $$ BEGIN EXECUTE format('GRANT CREATE ON DATABASE %I TO migrator', current_database()); END $$;  -- 之後的 migration 可自行建 schema（0009 business）

-- schema USAGE（物件層級的 GRANT 放在各表的 migration）
GRANT USAGE ON SCHEMA authz TO authz_svc, agent_gateway, ingest_svc;
GRANT USAGE ON SCHEMA kb    TO agent_gateway, ingest_svc, bff_svc;
GRANT USAGE ON SCHEMA chat  TO bff_svc;
GRANT USAGE ON SCHEMA gw    TO agent_gateway;
GRANT USAGE ON SCHEMA audit TO authz_svc, agent_gateway, ingest_svc, bff_svc, auditor, migrator;

-- 預設：任何人都不能直接碰 audit 物件；之後只對函式 GRANT EXECUTE
ALTER DEFAULT PRIVILEGES FOR ROLE audit_owner IN SCHEMA audit REVOKE ALL ON TABLES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE audit_owner IN SCHEMA audit REVOKE ALL ON FUNCTIONS FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator   IN SCHEMA audit REVOKE ALL ON TABLES FROM PUBLIC;
ALTER DEFAULT PRIVILEGES FOR ROLE migrator   IN SCHEMA audit REVOKE ALL ON FUNCTIONS FROM PUBLIC;
