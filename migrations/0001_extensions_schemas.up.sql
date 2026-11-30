-- 0001: 擴充功能與 schema（需 superuser / rds_superuser 執行一次）
CREATE EXTENSION IF NOT EXISTS vector;

CREATE SCHEMA IF NOT EXISTS authz;   -- 權限真實來源
CREATE SCHEMA IF NOT EXISTS kb;      -- 文件 chunks + 向量
CREATE SCHEMA IF NOT EXISTS chat;    -- ADK session（PG 版）
CREATE SCHEMA IF NOT EXISTS gw;      -- 工具閘道自有資料（高風險操作確認紀錄）
CREATE SCHEMA IF NOT EXISTS audit;   -- 稽核軌跡（只能新增）

REVOKE CREATE ON SCHEMA public FROM PUBLIC;
