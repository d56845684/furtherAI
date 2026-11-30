-- 0008: CI 稽核覆蓋率檢查（DESIGN.md §12.9）。回傳空集合才算通過。
-- 用法：SELECT * FROM audit.check_coverage();            -- 預設 schema
--       SELECT * FROM audit.check_coverage('{authz,kb}'); -- 指定 schema
CREATE FUNCTION audit.check_coverage(p_schemas text[] DEFAULT '{authz,kb,chat,gw,business}')
RETURNS TABLE (table_name text, problem text)
LANGUAGE sql STABLE SET search_path = pg_catalog, pg_temp AS $$
  WITH tbl AS (
    SELECT c.oid, n.nspname || '.' || c.relname AS tname
      FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = ANY (p_schemas)
       AND c.relkind IN ('r','p')              -- 一般表 + 分區母表
       AND NOT c.relispartition               -- 子分區繼承母表 trigger，不重複檢查
  ),
  missing_cols AS (
    SELECT t.tname, 'missing column ' || req.col AS problem
      FROM tbl t
      CROSS JOIN unnest(ARRAY['created_at','created_by','updated_at','updated_by','row_version']) AS req(col)
     WHERE NOT EXISTS (SELECT 1 FROM pg_attribute a
                        WHERE a.attrelid = t.oid AND a.attname = req.col AND NOT a.attisdropped AND a.attnum > 0)
  ),
  missing_trg AS (
    SELECT t.tname, 'missing trigger ' || req.trg AS problem
      FROM tbl t
      CROSS JOIN unnest(ARRAY['audit_stamp','audit_changes','audit_truncate']) AS req(trg)
     WHERE NOT EXISTS (SELECT 1 FROM pg_trigger g
                        WHERE g.tgrelid = t.oid AND g.tgname = req.trg AND NOT g.tgisinternal AND g.tgenabled <> 'D')
  )
  SELECT * FROM missing_cols
  UNION ALL
  SELECT * FROM missing_trg
  ORDER BY 1, 2
$$;
ALTER FUNCTION audit.check_coverage(text[]) OWNER TO audit_owner;
REVOKE ALL ON FUNCTION audit.check_coverage(text[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION audit.check_coverage(text[]) TO migrator, auditor;
