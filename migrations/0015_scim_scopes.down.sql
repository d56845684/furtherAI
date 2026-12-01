ALTER TABLE authz.api_keys DROP COLUMN IF EXISTS scopes, DROP COLUMN IF EXISTS ip_allow;
DROP INDEX IF EXISTS authz.subjects_tenant_user_name_idx;
ALTER TABLE authz.subjects DROP COLUMN IF EXISTS user_name, DROP COLUMN IF EXISTS email;
