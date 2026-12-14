-- 0022: agent 的工具清單可以指定版本（P28 工具管理）。空字串 = 用工具的預設版（tools.yaml versions 的第一個）。
-- 版本不是權限：authz 仍只檢查 agent 能不能用這個工具，版本由 bff 帶給 gateway。
ALTER TABLE authz.agent_tools ADD COLUMN version text NOT NULL DEFAULT '' CHECK (version ~ '^(v[0-9]+)?$');
