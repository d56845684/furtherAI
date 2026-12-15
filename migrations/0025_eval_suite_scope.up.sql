-- 0025: 題庫的說明、適用 agent 與權限（P38）。
-- agents：這份題庫是為哪些 agent 準備的；空 = 任何 agent 都能用它評測。
-- allow_roles：空 = 所有能進「問答品質」的人（evaluator / platform_admin）；否則只有具備其中任一角色的人
-- （以及 platform_admin）看得到這份題庫與它的評測結果、能跑、能改。
-- ponytail: 和 authz.agents.allow_roles 一樣不設外鍵；agent 改名或刪除不會連動（後台以勾選避免打錯）。
ALTER TABLE authz.eval_suites
  ADD COLUMN description text   NOT NULL DEFAULT '' CHECK (length(description) <= 500),
  ADD COLUMN agents      text[] NOT NULL DEFAULT '{}' CHECK (cardinality(agents) <= 50),
  ADD COLUMN allow_roles text[] NOT NULL DEFAULT '{}' CHECK (cardinality(allow_roles) <= 50);
