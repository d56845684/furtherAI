-- 0019: 評測結果（P21）。scripts/eval.py --publish 把一次評測的摘要與逐題結果存進來，
-- 管理後台「問答品質」tab 讀它。只新增、不更新；逐題結果含題目與回答原文，只有平台管理員讀得到，
-- 異動稽核不複製 results（redact），避免每次評測在 record_changes 多存一份。
CREATE TABLE authz.eval_runs (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id   text NOT NULL,
  suite       text NOT NULL CHECK (length(suite) BETWEEN 1 AND 120),     -- 題庫名（CSV 檔名）
  kind        text NOT NULL CHECK (kind IN ('answer','retrieval')),      -- 回答品質（LLM 評審）／檢索召回
  ran_at      timestamptz NOT NULL,
  baseline    boolean NOT NULL DEFAULT false,
  meta        jsonb NOT NULL DEFAULT '{}',                                -- agent / judge / repeat
  summary     jsonb NOT NULL,
  results     jsonb NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by  text NOT NULL DEFAULT '',
  updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by  text NOT NULL DEFAULT '',
  row_version bigint NOT NULL DEFAULT 1
);
CREATE INDEX eval_runs_suite_idx ON authz.eval_runs (tenant_id, suite, kind, ran_at DESC);

SELECT audit.enable('authz.eval_runs', '{id}', redact => '{results}');

GRANT SELECT, INSERT ON authz.eval_runs TO authz_svc;
