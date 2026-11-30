# ADR-0006：Agent 框架用 Google ADK（Go），自寫 OpenAI 相容轉接層接 LiteLLM

- **狀態**：已採用
- **日期**：2026-11-25
- **相關**：`DESIGN.md` §5、§16；ADR-0002

## 背景

後端技術棧為 Go。需要一個 Agent 框架提供：工具呼叫迴圈、動態工具集、多 Agent（sub-agents）、session 管理、串流、OpenTelemetry instrumentation。使用者指定採用 **Google ADK**。

已對照 adk-go **v1.10.0** 原始碼確認：
- `tool.Toolset` 介面為 `Name() string` + `Tools(agent.ReadonlyContext) ([]Tool, error)`，可依 `ReadonlyContext.UserID()` 動態決定工具。
- `llmagent.New`、`runner.New`、`telemetry.New(WithSpanProcessors, WithGenAICaptureMessageContent)` 存在。
- `model/` 目錄只有 `gemini` 與 `apigee`；**沒有 OpenAI 相容模型**（main branch 已有 `openaimodel`，尚未發布）。
- 依賴樹較大（GCP、A2A、MCP SDK）。

所有模型呼叫依 ADR-0002 必須經 LiteLLM（OpenAI 相容 API）。

## 決策

- 採用 **adk-go v1.10.0** 作為 bff 的 Agent 編排框架。
- 以**動態 Toolset**（`userToolset`）在每次 invocation 計算「Agent 白名單 ∩ authz 允許的工具」；工具本體為 `RemoteTool`，把 LLM 產生的參數原封不動 POST 到 gateway。
- **自寫 `internal/llm`**：實作 ADK 的 `model.LLM` 介面，內部用 `openai-go/v3` 呼叫 LiteLLM（約 200 行）。Agent 設定只寫 LiteLLM 模型別名。
- 待 adk-go 正式發布 `openaimodel` 後，刪除自寫轉接層改用官方版本。
- adk-go **只在 `cmd/bff` 匯入**，gateway / authz / ingest 只用 otel SDK，保持 binary 精簡。
- ADK session service **自行實作 PG 版**（`chat` schema），而非用內建 DB session service：內建表沒有平台要求的稽核標準欄位。
- 護欄：`BeforeToolCallback` 限制每輪 ≤ 20 次工具呼叫；sub-agents 各自套用同一個 userToolset。

## 替代方案

| 方案 | 未採用原因 |
|---|---|
| 不用框架，自寫 tool-use 迴圈 | 要自建 session、串流、sub-agent、OTel instrumentation；ADK 已提供且有維護 |
| ADK Python 版 + Go 後端分離 | 多一種語言的服務與部署流程；身分與 context 跨語言傳遞更複雜 |
| 等 adk-go 發布 `openaimodel` 再開工 | 時程不可控；轉接層只有約 200 行，可拋棄 |
| 直接用 ADK 內建 `gemini` 模型繞過 LiteLLM | 違反 ADR-0002（金鑰集中、fallback、預算、單一 generation 來源） |
| 用 ADK 內建 DB session service | 建立的表無 `created_by` / `row_version` 等欄位，無法通過稽核 CI 檢查 |

## 後果

**正面**
- 工具可見性（第一道防線）、sub-agent、串流、OTel 都由框架提供。
- 模型抽換完全交給 LiteLLM；bff 程式碼不含任何供應商 SDK。
- 轉接層薄、可拋棄，升級路徑明確。

**負面 / 代價**
- 自寫轉接層需對齊 ADK `model.LLM` 的串流與 function-call 語意，並在 P0 以真實對話驗證。
- adk-go 仍在快速演進（v1.10.0 為 2026-11-19 發布），API 可能變動；`DESIGN.md` §5 的程式碼為示意，以 godoc 為準。
- bff binary 帶入較大的依賴樹；以 Dependabot 月度更新並關注安全公告。
- 自行實作 session service 需維護；換來 `chat` schema 可完整受稽核規範。
