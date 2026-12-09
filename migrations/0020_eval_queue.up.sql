-- 0020: 從後台發動評測（P22）。題庫存進平台、評測排隊由 eval worker（scripts/eval.py --worker）領取執行。
CREATE TABLE authz.eval_suites (
  tenant_id   text NOT NULL,
  name        text NOT NULL CHECK (name ~ '^[A-Za-z0-9._-]{1,120}$'),
  csv         text NOT NULL CHECK (length(csv) <= 1000000),               -- 題目與參考答案原文
  cases       integer NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by  text NOT NULL DEFAULT '',
  updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by  text NOT NULL DEFAULT '',
  row_version bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (tenant_id, name)
);
SELECT audit.enable('authz.eval_suites', '{tenant_id,name}', redact => '{csv}');
GRANT SELECT, INSERT, UPDATE, DELETE ON authz.eval_suites TO authz_svc;

ALTER TABLE authz.eval_runs
  ADD COLUMN status       text NOT NULL DEFAULT 'done' CHECK (status IN ('queued','running','done','failed')),
  ADD COLUMN params       jsonb NOT NULL DEFAULT '{}',                    -- {repeat}
  ADD COLUMN error        text,
  ADD COLUMN requested_by text NOT NULL DEFAULT '',
  ALTER COLUMN summary SET DEFAULT '{}',
  ALTER COLUMN results SET DEFAULT '[]';
CREATE INDEX eval_runs_queue_idx ON authz.eval_runs (tenant_id, created_at) WHERE status = 'queued';
GRANT UPDATE ON authz.eval_runs TO authz_svc;
