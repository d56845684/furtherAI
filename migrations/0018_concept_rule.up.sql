-- 0018: 概念多一種 kind = rule（P20 業務規則庫）。規則是一段認證過的文字（description），
-- 掛在它管的概念底下；search_terms 連同子樹一起帶給模型，根層規則每次都帶。規則不是權限，也不改 SQL。
ALTER TABLE kb.concepts DROP CONSTRAINT concepts_kind_check,
  ADD CONSTRAINT concepts_kind_check CHECK (kind IN ('topic','entity','metric','rule'));
