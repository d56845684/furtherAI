SELECT audit.enable('kb.chunks', '{id}', redact => '{content}');
DROP INDEX kb.chunks_bigrams_gin;
ALTER TABLE kb.chunks DROP COLUMN bigrams;
DROP FUNCTION kb.bigrams(text);
