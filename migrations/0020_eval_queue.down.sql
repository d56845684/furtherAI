REVOKE UPDATE ON authz.eval_runs FROM authz_svc;
DROP INDEX authz.eval_runs_queue_idx;
ALTER TABLE authz.eval_runs DROP COLUMN status, DROP COLUMN params, DROP COLUMN error, DROP COLUMN requested_by,
  ALTER COLUMN summary DROP DEFAULT, ALTER COLUMN results DROP DEFAULT;
DROP TABLE authz.eval_suites;
