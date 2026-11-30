ALTER TABLE authz.document_acl DROP COLUMN IF EXISTS etag, DROP COLUMN IF EXISTS size_bytes, DROP COLUMN IF EXISTS content_type, DROP COLUMN IF EXISTS ingested_at;
