-- 0027: 技能宣告它會用到的工具（P51）。存檔時每個都要在工具目錄（tools.yaml）裡；
-- 掛到的 agent 沒有其中某個工具時，後台會警告（不擋：agent 的工具清單會獨立變動）。
-- 對應 Agent Skills 規格 frontmatter 的 allowed-tools。
ALTER TABLE authz.skills ADD COLUMN tools text[] NOT NULL DEFAULT '{}' CHECK (cardinality(tools) <= 100);
