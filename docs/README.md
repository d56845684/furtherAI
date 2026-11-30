# Agent Platform 文件集

> 來源設計：[`../DESIGN.md`](../DESIGN.md)（單一真實來源；本目錄各文件由它展開，衝突時以 DESIGN.md 為準並回頭修正）
> 原始架構圖：[`../agent_rbac_data_permission_architecture.png`](../agent_rbac_data_permission_architecture.png)
> 基準日期：2026-11-25

| # | 文件 | 內容 | 主要讀者 |
|---|---|---|---|
| 01 | [系統架構](01-architecture.md) | 全景架構圖、信任邊界、請求時序、匯入流程、AWS 部署圖、設計原則、失敗模式 | 全員 |
| 02 | [API 規範](02-api.md) | 通用約定、認證、端點總覽、確認流程、SSE、錯誤碼；OpenAPI 於 [`openapi/`](openapi/) | 後端、前端 |
| 03 | [資料模型](03-data-model.md) | ER 圖、資料字典、索引/分區、DB 角色權限矩陣、RLS；migration 於 [`../migrations/`](../migrations/) | 後端、DBA |
| 04 | [安全設計](04-security.md) | 信任邊界、STRIDE 威脅表、控制措施、資料分類 | 資安、架構 |
| 05 | [稽核軌跡規範](05-audit-trail.md) | 三層稽核、事件目錄、欄位字典、封存與驗證、存取程序、法規對應 | 稽核、法遵、資安 |
| 06 | [可觀測性](06-observability.md) | Langfuse/OTel trace 結構、span 規範、metrics、告警、日誌 | 後端、SRE |
| 07 | [維運手冊](07-operations.md) | 環境、密鑰、部署、備份、封存 job、告警處置 runbook、變更管理 | SRE、DevOps |
| 08 | [測試計畫](08-test-plan.md) | 越權矩陣、RLS、撤權、稽核、trace、確認流程、效能；P0–P2 驗收 | QA、後端 |
| 09 | [架構決策紀錄 (ADR)](adr/README.md) | pgvector、LiteLLM、Langfuse、BFF session、稽核雜湊鏈、ADK 轉接、RLS 強制 | 架構 |
| 10 | [版本基準](10-versions.md) | 執行環境、函式庫、前端版本；相容性矩陣；升級政策；查核指令 | 全員 |
| 11 | [SSO 整合](11-sso.md) | Keycloak broker vs 直接多 issuer、Entra / Google / AWS / Okta 設定、claim 對應、安全規則 | 架構、IT |

## 圖表

所有圖以 Mermaid 寫在文件內（GitHub 直接渲染）。需要 PNG/SVG 時：

```sh
npx -y @mermaid-js/mermaid-cli@11 -i docs/01-architecture.md -o docs/img/01-architecture.md
```

## 閱讀順序

- 第一次接觸：01 → 03 → 05
- 要開工寫程式：02 → 03 → 08 → 10
- 稽核/法遵審查：05 → 04 → 07（封存與存取程序）
