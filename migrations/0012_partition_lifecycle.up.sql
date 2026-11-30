-- 0012: 稽核月分區生命週期（docs/07-operations §6.3）
-- detach 只允許「該月每一天都在 archive_manifests 且 verified_at IS NOT NULL」的分區；
-- detach 後保留一段時間再 drop。兩個動作都是 SECURITY DEFINER（archiver 不擁有分區）。
CREATE TABLE audit.partition_lifecycle (
  partition_name text PRIMARY KEY,                       -- events_202510
  table_name     text NOT NULL CHECK (table_name IN ('record_changes','events')),
  month          date NOT NULL,
  detached_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  detached_by    text NOT NULL DEFAULT session_user,
  dropped_at     timestamptz
);
ALTER TABLE audit.partition_lifecycle OWNER TO audit_owner;
CREATE TRIGGER deny_modify BEFORE DELETE ON audit.partition_lifecycle FOR EACH ROW EXECUTE FUNCTION audit._deny_modify();

-- 回傳分區名稱；任何前提不成立都 RAISE（呼叫端把它記成 audit.partition.detach failed）
CREATE FUNCTION audit.detach_partition(p_table text, p_month date, p_min_age interval DEFAULT '13 months') RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE
  pname text := format('%s_%s', p_table, to_char(p_month, 'YYYYMM'));
  days_in_month int := extract(day FROM (p_month + interval '1 month' - interval '1 day'))::int;
  verified_days int;
BEGIN
  IF p_table NOT IN ('record_changes','events') THEN RAISE EXCEPTION 'unknown audit table %', p_table; END IF;
  IF p_month <> date_trunc('month', p_month)::date THEN RAISE EXCEPTION 'p_month must be the first of a month'; END IF;
  IF p_month + interval '1 month' > now() - p_min_age THEN
    RAISE EXCEPTION 'partition % is younger than % (hot retention)', pname, p_min_age USING ERRCODE = 'check_violation';
  END IF;
  IF to_regclass('audit.' || pname) IS NULL THEN RAISE EXCEPTION 'partition audit.% does not exist', pname; END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_inherits WHERE inhrelid = ('audit.' || pname)::regclass) THEN
    RAISE EXCEPTION 'audit.% is already detached', pname;
  END IF;
  SELECT count(DISTINCT archive_date) INTO verified_days
    FROM audit.archive_manifests
   WHERE table_name = p_table AND archive_date >= p_month AND archive_date < p_month + interval '1 month' AND verified_at IS NOT NULL;
  IF verified_days <> days_in_month THEN
    RAISE EXCEPTION 'partition %: only % of % days have a verified archive', pname, verified_days, days_in_month USING ERRCODE = 'check_violation';
  END IF;
  -- 非 CONCURRENTLY：函式內不能用；短暫 ACCESS EXCLUSIVE 鎖，排在離峰
  EXECUTE format('ALTER TABLE audit.%I DETACH PARTITION audit.%I', p_table, pname);
  INSERT INTO audit.partition_lifecycle (partition_name, table_name, month) VALUES (pname, p_table, p_month);
  RETURN pname;
END $$;
ALTER FUNCTION audit.detach_partition(text, date, interval) OWNER TO audit_owner;

-- drop 已 detach 超過 p_keep 的分區；回傳被 drop 的名稱
CREATE FUNCTION audit.drop_detached(p_keep interval DEFAULT '7 days') RETURNS SETOF text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
DECLARE r record;
BEGIN
  FOR r IN SELECT partition_name FROM audit.partition_lifecycle
            WHERE dropped_at IS NULL AND detached_at < now() - p_keep ORDER BY partition_name LOOP
    EXECUTE format('DROP TABLE IF EXISTS audit.%I', r.partition_name);
    UPDATE audit.partition_lifecycle SET dropped_at = clock_timestamp() WHERE partition_name = r.partition_name;
    RETURN NEXT r.partition_name;
  END LOOP;
END $$;
ALTER FUNCTION audit.drop_detached(interval) OWNER TO audit_owner;

GRANT EXECUTE ON FUNCTION audit.detach_partition(text, date, interval), audit.drop_detached(interval) TO archiver;
GRANT SELECT ON audit.partition_lifecycle TO archiver, auditor;
