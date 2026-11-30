-- 0010: ingest 需要的文件中繼資料（冪等依 s3_key + etag）
ALTER TABLE authz.document_acl
  ADD COLUMN IF NOT EXISTS etag         text,
  ADD COLUMN IF NOT EXISTS size_bytes   bigint,
  ADD COLUMN IF NOT EXISTS content_type text,
  ADD COLUMN IF NOT EXISTS ingested_at  timestamptz;
