-- 0026: skills（P47）。一份 skill = 名稱 + 一句「什麼時候用」的說明 + 完整作法（Agent Skills 的 SKILL.md 內容）。
-- agent 每次只看到名稱與說明，判斷用得上時才用 load_skill 讀完整作法，所以多掛幾份不會撐大每次的提示詞。
-- agents：哪些 agent 掛這份 skill；空 = 所有 agent。
-- allow_roles：空 = 用得到該 agent 的人都適用；否則只有具備其中任一角色的人（以及 platform_admin）對話時才有這份 skill。
-- ponytail: 與 authz.agents 一樣不分租戶、agents / allow_roles 不設外鍵；不留版本（每次修改的前後內容在 audit.record_changes）。
-- ponytail: 只有文字作法，沒有 references/ assets/ scripts/ 附檔；要附檔時加一張 skill_files。
CREATE TABLE authz.skills (
  id          text PRIMARY KEY CHECK (id ~ '^[a-z][a-z0-9-]{0,63}$'),   -- Agent Skills 規格：小寫英數與連字號
  description text NOT NULL CHECK (length(description) BETWEEN 1 AND 1024),
  body        text NOT NULL CHECK (length(body) BETWEEN 1 AND 20000),
  enabled     boolean NOT NULL DEFAULT true,
  agents      text[] NOT NULL DEFAULT '{}' CHECK (cardinality(agents) <= 50),
  allow_roles text[] NOT NULL DEFAULT '{}' CHECK (cardinality(allow_roles) <= 50),
  created_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by  text NOT NULL DEFAULT '',
  updated_at  timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by  text NOT NULL DEFAULT '',
  row_version bigint NOT NULL DEFAULT 1
);
SELECT audit.enable('authz.skills', '{id}');
GRANT SELECT, INSERT, UPDATE, DELETE ON authz.skills TO authz_svc;
