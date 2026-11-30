# 架構決策紀錄（ADR）

每個檔案記錄一個已定案的架構決策。格式：**狀態 / 日期 / 背景 / 決策 / 替代方案 / 後果**。
新增決策時以下一個流水號命名；推翻既有決策時不要修改原檔，新增一筆並在舊檔狀態改為「已被 ADR-xxxx 取代」。

| 編號 | 決策 | 狀態 |
|---|---|---|
| [0001](0001-pgvector-over-milvus.md) | 向量檢索用 pgvector（與權限同庫），不用 Milvus 副本 | 已採用 |
| [0002](0002-litellm-as-ai-gateway.md) | 所有 LLM / embedding 呼叫經 LiteLLM AI gateway | 已採用 |
| [0003](0003-langfuse-self-hosted.md) | 可觀測性用自架 Langfuse（不用 Cloud） | 已採用 |
| [0004](0004-bff-cookie-session-no-token-in-browser.md) | BFF 伺服器端 session，瀏覽器與 LLM 都拿不到 token | 已採用 |
| [0005](0005-audit-daily-manifest-hash-chain-not-per-row.md) | 稽核防竄改採每日 manifest 雜湊鏈 + Object Lock，不做逐筆雜湊鏈 | 已採用 |
| [0006](0006-google-adk-go-with-custom-openai-adapter.md) | Agent 框架用 Google ADK（Go），自寫 OpenAI 相容轉接層接 LiteLLM | 已採用 |
| [0007](0007-rls-as-final-enforcement.md) | Row-Level Security 作為資料權限的最終強制點 | 已採用 |

相關：`../01-architecture.md` §2、§3；`../../DESIGN.md`。
