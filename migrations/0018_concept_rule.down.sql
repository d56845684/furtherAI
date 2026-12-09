-- 還有 kind = rule 的列時會失敗：先在後台刪掉規則（留稽核紀錄），再降版。
ALTER TABLE kb.concepts DROP CONSTRAINT concepts_kind_check,
  ADD CONSTRAINT concepts_kind_check CHECK (kind IN ('topic','entity','metric'));
