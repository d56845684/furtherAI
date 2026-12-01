DROP TABLE IF EXISTS authz.api_keys;
REVOKE SELECT ON authz.subjects FROM bff_svc;
REVOKE USAGE ON SCHEMA authz FROM bff_svc;
