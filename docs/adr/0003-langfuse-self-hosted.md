# ADR-0003：可觀測性用自架 Langfuse（不用 Langfuse Cloud）

- **狀態**：已採用
- **日期**：2026-11-25
- **相關**：`DESIGN.md` §18；ADR-0002、ADR-0005

## 背景

企業平台需要能完整重播每一個 agent session：使用者問了什麼、Agent 看到哪些工具、每次 LLM 呼叫的輸入／輸出／token／成本／延遲、每次工具呼叫的參數與結果摘要、哪裡失敗；並且要能收集使用者回饋做品質評估。

Langfuse 裡的 prompt 與工具結果是**經過 RLS 過濾後的真實業務資料**（例如訂單、內部文件片段），因此 Langfuse 本身就是一個資料外洩管道。

## 決策

- 採用 **Langfuse v4 自架**於同一個 VPC（Helm chart `langfuse-2.2.6`），**不使用 Langfuse Cloud**：資料不出 AWS。
- 所有服務以 **OpenTelemetry** 匯出到 Langfuse 的 OTLP endpoint（`/api/public/otel/v1/traces`）；adk-go 內建 OTel instrumentation 直接沿用。
- 對應關係：對話 `chat_id` → Session；使用者 `sub` → User；一個 chat turn → Trace；LLM 呼叫 → Generation（由 LiteLLM 單一來源記錄）；工具 / authz / SQL → Span；使用者按讚倒讚 → Score。
- ADK 端設定 `WithGenAICaptureMessageContent(false)`，避免 generation 重複計算。
- 資料保護：接同一個 IdP SSO、只有 `platform_engineer` 群組可登入、依環境分 project；gateway span 只記 `result_ids` / 筆數 / 大小，不記全文；LiteLLM callback 前做 PII 遮罩；prod trace 保留 90 天。
- Langfuse **不是稽核的正式紀錄**：稽核以 PG `audit.*` + S3 Object Lock 為準（ADR-0005）。Langfuse 掛掉不影響服務（OTel 非同步批次，佇列滿即丟棄）。

## 替代方案

| 方案 | 未採用原因 |
|---|---|
| Langfuse Cloud | 業務資料出境到第三方 SaaS；企業資料保護與法遵不易過關 |
| 只用 OTel + Grafana Tempo / Jaeger | 沒有 LLM 專屬的 generation / token / 成本 / session / score / dataset 模型，要自建 UI 與評測流程 |
| 自建：OTel → ClickHouse + 自寫查詢頁 | 重造 Langfuse 已有的 UI 與資料模型 |
| LangSmith / Arize Phoenix 等 | LangSmith 為 SaaS 導向；Phoenix 可自架但 session / score / dataset 與 LiteLLM 整合不如 Langfuse 成熟 |
| 只靠 `audit.events` | 稽核表刻意不存對話內容與 LLM I/O（量大且敏感），無法做除錯與品質分析 |

## 後果

**正面**
- 每個 session 完整可重播，成本可歸因到 Agent / 模型別名 / 使用者。
- 資料留在 VPC；存取受 SSO + 群組控管。
- 使用者回饋與 dataset 直接支撐 P2 之後的離線評測。

**負面 / 代價**
- 多出一組基礎設施：Langfuse web + worker、專用 RDS PG、ClickHouse（26.3.x，跟隨 Langfuse 官方指定版本）、S3 bucket、Redis 相容快取。
- 需要把 Langfuse 當業務資料庫保護：加密、存取審查、保留期限、使用者刪除時依 `user.id` 清除 traces。
- ClickHouse 自架有維運成本；可改用 ClickHouse Cloud on AWS（仍在 AWS 內）。
- P0 第一週需驗證 LiteLLM `otel` callback 的 span 被 Langfuse 辨識為 generation 並帶出成本；否則切換到 LiteLLM 原生 `langfuse` callback。
