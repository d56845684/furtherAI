-- 0021: 全文檢索候選池（P23 混合檢索）。中文沒有空白可斷詞，內建全文檢索切不動；這裡用字元 bigram：
-- 去掉空白與標點後每兩個字一組，存成陣列 + GIN。只用標準 PostgreSQL，不需要額外擴充（RDS 可直接用）。
-- 查詢端用同一個函式切問句，gateway 依稀有度加權算命中比例（internal/gateway/tool_search.go）。
CREATE FUNCTION kb.bigrams(t text) RETURNS text[] LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT coalesce(array_agg(DISTINCT substr(s, i, 2)), '{}')
    FROM (SELECT regexp_replace(lower(t), '[[:space:][:punct:]，。、；：？！「」『』（）【】《》〈〉‧·…—～]+', '', 'g') AS s) n,
         generate_series(1, greatest(length(s) - 1, 0)) i
$$;

ALTER TABLE kb.chunks ADD COLUMN bigrams text[] GENERATED ALWAYS AS (kb.bigrams(content)) STORED;   -- 既有資料在這一步回填
CREATE INDEX chunks_bigrams_gin ON kb.chunks USING gin (bigrams);

SELECT audit.enable('kb.chunks', '{id}', redact => '{content,bigrams}');   -- bigram 可還原內容，稽核同樣遮掉
