# ADR-0002：所有 LLM / embedding 呼叫經 LiteLLM AI gateway

- **狀態**：已採用
- **日期**：2026-11-25
- **相關**：`DESIGN.md` §17；ADR-0006

## 背景

平台有多個服務需要呼叫模型：bff（對話、規劃）、gateway（查詢 embedding）、ingest（文件 embedding）。模型供應商至少兩家（AWS Bedrock 上的 Claude、Google Gemini），之後可能更多。若各服務直接呼叫供應商 SDK：
- 供應商金鑰分散在多個 Pod。
- 換模型要改程式碼並重新部署。
- 成本、rate limit、fallback 各自實作。
- adk-go v1.10.0 只內建 Gemini 模型，直接接 Bedrock 需要另寫 adapter。

## 決策

- 部署 **LiteLLM Proxy** 作為平台內所有 chat / embedding 呼叫的**唯一出口**；Go 服務只知道 LiteLLM URL、虛擬金鑰、模型別名。
- 模型以**別名**暴露（`agent-default`、`agent-default-fallback`、`agent-fast`、`embedding`），真實模型 ID 只寫在 `deploy/litellm/config.yaml`。
- 每個服務一把虛擬金鑰（`bff`、`gateway`、`ingest`），各自綁定可用別名與預算。
- bff 在 OpenAI `user` 欄位帶入 `sub`，LiteLLM 依使用者統計花費與個人 rate limit。
- fallback 由 LiteLLM router 處理（例如 Bedrock Claude → Gemini）；rate limit 計數透過 Valkey 在多副本間共用。
- LiteLLM 的 `otel` callback 送 generation span 到 Langfuse，是 LLM 呼叫 token / 成本的**唯一來源**。
- LiteLLM 只負責「哪個服務能用哪個模型、花多少錢」，**不負責資料權限**；它看到的 prompt 已是使用者有權限看到的內容。

## 替代方案

| 方案 | 未採用原因 |
|---|---|
| 各服務直接用供應商 SDK（Bedrock SDK、genai SDK） | 金鑰分散、換模型要改碼、fallback / 預算要自己寫三次 |
| Amazon Bedrock 單一供應商，不做 gateway | 鎖定單一供應商；Gemini 備援無法接；仍缺虛擬金鑰與每使用者預算 |
| 自寫 Go 版 AI gateway | 重造 LiteLLM 已有的路由、預算、金鑰管理、callback；維護成本高 |
| Langfuse 內建的 ai-gateway | 剛起步，功能與社群成熟度不及 LiteLLM；且把可觀測性與流量路徑綁在同一元件 |

## 後果

**正面**
- 換模型 = 改一個 YAML；程式碼零改動。
- 供應商金鑰集中在一個服務、一個 Secrets Manager 條目。
- 成本、rate limit、fallback、per-user 用量一次到位。
- 只有 LiteLLM 需要 egress 到模型供應商，NetworkPolicy 更緊。

**負面 / 代價**
- LiteLLM 成為**單點**：掛掉時對話與向量檢索都不可用 → 至少 2 副本 + HPA。
- LiteLLM 握有所有供應商金鑰，是供應鏈上的高價值目標：image 以 digest 鎖定、Admin UI 只在內網 + SSO、升級先過 staging。1.111.0 為 2026-11-25 剛發布，正式環境採用前一個已穩定一週以上的版本。
- 多一跳網路延遲（同 namespace 內通常 < 5 ms）。
- Python 服務混入 Go 為主的平台；由 Helm / image 管理，不進 Go module。
- 需驗證 LiteLLM 是否正確接續 `traceparent`（P0 第一週）；若不行改用其原生 `langfuse` callback 並手動帶 `existing_trace_id`。
