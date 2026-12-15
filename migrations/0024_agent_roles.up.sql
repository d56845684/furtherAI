-- 0024: agent 可見範圍（P36）。allow_roles 為空 = 所有人都看得到、用得到；否則只有具備其中任一角色的人
-- （以及 platform_admin）。和工具清單一樣不隨版本走：這是「誰能用」，不是 agent 的行為，退回舊版不會改動它。
-- ponytail: 角色 id 不設外鍵（角色分租戶、agent 不分）；打錯的角色只會讓 agent 沒人看得到，後台用勾選避免。
ALTER TABLE authz.agents ADD COLUMN allow_roles text[] NOT NULL DEFAULT '{}' CHECK (cardinality(allow_roles) <= 50);
