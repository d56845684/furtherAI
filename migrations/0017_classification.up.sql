-- 0017: 文件分級（P17 DLP）。ACL 決定「誰能讀」，分級決定「內容能不能送給模型」：
--   public / internal   → 內容照送（身分證字號、卡號一律遮罩）
--   confidential        → 另遮罩手機、Email
--   restricted          → 只回標題與來源，內容不送模型（使用者自行開啟原文）
ALTER TABLE authz.document_acl
  ADD COLUMN classification text NOT NULL DEFAULT 'internal'
    CONSTRAINT document_acl_classification_check CHECK (classification IN ('public','internal','confidential','restricted'));
