# 06. 可觀測性（Langfuse + OpenTelemetry）

> **實作狀態（2026-11-25）**：三個 Go 服務都用 `internal/otelx` 匯出到 Langfuse OTLP；adk-go 自動產生 `invoke_agent` / `generate_content`（GENERATION，含 model 與 token）/ 工具（TOOL）span；bff 每輪對話建根 span 帶 `langfuse.session.id = chat_id`、`langfuse.user.id = sub`、tags。**LiteLLM 的 otel callback 不開**（避免 generation 重複）。Langfuse v4 為 events-only：讀取用 `/api/public/v2/observations`，舊 `/api/public/traces` 不可用。詳見 DESIGN §19.1。

> 依據：`DESIGN.md` §13、§17、§18。本文件展開實作規範；若與 DESIGN.md 衝突，以 DESIGN.md 為準並回報修正。

## 1. 目標與分工

| 需求 | 工具 | 保存 | 可否刪除 |
|---|---|---|---|
| 重播每一個 agent session（prompt、工具、token、成本、延遲） | **Langfuse**（OTLP 匯入） | 90 天 | 可過期、可抽樣 |
| 服務健康、SLO、告警 | **Prometheus + Grafana**（EKS 既有） | 15 個月（Thanos / AMP） | 可降解析度 |
| 結構化 log（錯誤、除錯） | **CloudWatch Logs**（stdout JSON） | 90 天 | 可過期 |
| 稽核（誰讀／改了什麼） | **`audit.*`**（DESIGN §12） | 13 個月熱 + 7 年 WORM | **不可** |

原則：**Langfuse / Prometheus / log 掛掉都不能影響服務，也不能作為稽核依據**。稽核只認 `audit.*`。

## 2. Trace 結構

```mermaid
flowchart TD
    T["trace: chat turn<br/>session=chat_123 · user=u_123<br/>tags=[agent:doc_assistant, env:prod]"]
    T --> A["invoke_agent doc_assistant<br/>(adk-go)"]
    A --> G1["generation agent-default<br/>(LiteLLM otel callback)<br/>tokens · cost · model"]
    A --> X["execute_tool search_docs<br/>(adk-go)"]
    X --> GW["gateway POST /tools/search_docs<br/>(gateway，經 traceparent 接續)"]
    GW --> AZ["authz.authorize<br/>decision=allow"]
    GW --> G2["generation embedding<br/>(LiteLLM)"]
    GW --> PG["pg.vector_search<br/>rows=8"]
    GW --> AU["audit.write<br/>event=document.read"]
    A --> G3["generation agent-default"]
    T -.-> S["score user_feedback=1<br/>(BFF → Langfuse API)"]
```

一個 trace = 使用者的一次提問（一個 ADK invocation）。多輪對話以 `langfuse.session.id = chat_id` 串成 Session。

## 3. Span 命名與屬性規範

### 3.1 所有服務必帶的 resource / span 屬性

| 屬性 | 值 | 設定位置 |
|---|---|---|
| `service.name` | `bff` / `gateway` / `authz` / `ingest` / `litellm` | OTel resource |
| `service.version` | git sha | OTel resource（與 `audit.events.service_version` 同值） |
| `deployment.environment.name` | `dev` / `staging` / `prod` | OTel resource |
| `request.id` | BFF 產生的 UUIDv7（`X-Request-ID`） | 每個 root/entry span |
| `enduser.id` | IdP `sub` | entry span（由 JWT 取得，不從參數） |
| `tenant.id` | | entry span |

### 3.2 Langfuse 專用屬性（只需在 **root span** 設定，Langfuse 會套用到整個 trace）

| 屬性 | 值 | 設定者 |
|---|---|---|
| `langfuse.session.id` | `chat_id` | BFF |
| `langfuse.user.id` | `sub` | BFF |
| `langfuse.trace.name` | `chat turn` | BFF |
| `langfuse.trace.tags` | `agent:<agent_id>`、`env:<env>`、`channel:web` | BFF |
| `langfuse.trace.input` | 使用者訊息（PII 遮罩後） | BFF |
| `langfuse.trace.output` | 最終回答（遮罩後） | BFF（span 結束前設定） |
| `langfuse.trace.metadata.request_id` | | BFF |

### 3.3 各服務的 span

| 服務 | Span 名稱 | 必帶屬性 | 禁止記錄 |
|---|---|---|---|
| bff | `chat turn` | §3.2 全部、`agent.id` | token、cookie |
| bff（adk-go 自動） | `invoke_agent <name>`、`execute_tool <tool>`、`call_llm` | adk-go 內建 `gen_ai.*`；**`WithGenAICaptureMessageContent(false)`** | prompt 內容（由 LiteLLM 記） |
| bff → litellm | `POST /v1/chat/completions`（otelhttp client） | `gen_ai.request.model`=別名 | request body |
| litellm | generation（otel callback） | `gen_ai.usage.input_tokens` / `output_tokens`、`gen_ai.response.model`、cost | 供應商金鑰 |
| gateway | `gateway <tool>` | `tool.name`、`tool.action`、`tool.risk`、`request.id`、`enduser.id` | 工具參數原文（只記 `tool.args.hash` 與 `tool.args.size`） |
| gateway | `authz.authorize` | `authz.decision`（allow/deny）、`authz.reason_code`、`authz.rule` | |
| gateway | `pg.vector_search` / `pg.query <tool>` | `db.system=postgresql`、`db.rows`、`result.ids.count`、`hnsw.iterative_scan` | SQL 參數值、結果內容 |
| gateway | `s3.presign` | `doc.id`、`ttl_seconds` | presigned URL |
| gateway | `audit.write` | `audit.category`、`audit.action`、`audit.outcome` | |
| gateway | `confirm.required` / `confirm.verify` | `confirm.result`（ok/replay/expired/mismatch） | nonce |
| authz | `authorize` / `tools.allowed` / `check` | `cache.hit`、`decision` | |
| ingest | `ingest <event>` | `s3.key.hash`、`doc.id`、`chunks.count`、`embedding.dim` | 文件內容 |
| ingest → litellm | generation embedding | 同 litellm | |

### 3.4 Context 傳遞

- Propagator 固定 `propagation.TraceContext{}` + `Baggage{}`；**不**用 B3。
- 所有對外 HTTP client 包 `otelhttp.NewTransport`；所有 server handler 包 `otelhttp.NewHandler`。
- Baggage 只放 `request.id`；**不可**放 `sub`、token、tenant（Baggage 會隨 header 外送）。
- `X-Request-ID` 與 `traceparent` 同時傳遞：前者進 `audit.*`，後者進 Langfuse；兩者在 root span 互相記錄，可雙向查詢。

## 4. P0 第一週驗證：LiteLLM ↔ Langfuse 接續

目標：一次 `/chat` 在 Langfuse 是**一個** trace、LLM 呼叫只出現**一筆** generation、含 token 與成本。

### 4.1 檢查清單

| # | 步驟 | 通過條件 |
|---|---|---|
| 1 | LiteLLM `config.yaml` 設 `callbacks: ["otel"]`，環境變數 `OTEL_EXPORTER_OTLP_ENDPOINT=https://<langfuse>/api/public/otel`、`OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic <base64(pk:sk)>`、`OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf` | LiteLLM 啟動 log 出現 otel callback 初始化成功 |
| 2 | 以 `curl` 直接打 LiteLLM，自行帶 `traceparent: 00-<trace_id>-<span_id>-01` | Langfuse 出現 trace，其 `trace_id` 與 curl 帶入的一致 |
| 3 | 檢查該 observation 的類型 | 類型為 **GENERATION**（非 SPAN），有 `model`、`usage.input/output`、`calculatedTotalCost > 0` |
| 4 | 透過 BFF 完整跑一次 `/chat`（含一次工具呼叫） | Langfuse 單一 trace 內同時有 `chat turn` → `invoke_agent` → `execute_tool` → `gateway …` → `pg.*`，以及 LiteLLM generation 掛在 `call_llm` 或 `invoke_agent` 下 |
| 5 | 計數 | 該 trace 的 generation 數 = LiteLLM access log 中該 request_id 的請求數（不多不少） |
| 6 | session / user | Langfuse Sessions 頁可依 `chat_id` 找到，Users 頁可依 `sub` 找到 |
| 7 | 成本 | 模型別名對應的成本在 Langfuse 的 Models 設定中有定價（自訂模型名稱需手動建立 model definition） |
| 8 | 關掉 Langfuse（NetworkPolicy 擋住） | `/chat` 仍成功；bff/gateway 出現 `otel_exporter_dropped_spans_total` 增加，無錯誤回應 |

### 4.2 備案（任一項失敗時）

| 失敗項 | 備案 |
|---|---|
| #2/#3：LiteLLM otel 不接續 `traceparent` 或不被辨識為 generation | 改用 LiteLLM 原生 `langfuse` callback（`callbacks: ["langfuse"]`）。BFF 在每次請求的 `metadata` 帶：`existing_trace_id`（= 目前 OTel trace_id 轉 Langfuse 格式）、`parent_observation_id`（= 目前 span_id）、`session_id`、`trace_user_id`。ADK 端仍維持 `WithGenAICaptureMessageContent(false)`。 |
| #5：generation 重複 | 確認 adk-go 的 `call_llm` span 沒有被 Langfuse 視為 generation（屬性 `gen_ai.operation.name` 存在時 Langfuse 會判定為 generation）。解法：在 BFF 的 SpanProcessor 中對 adk-go 的 `call_llm` span 移除 `gen_ai.usage.*` 與 `gen_ai.operation.name`，或改名為 `adk.call_llm`。 |
| #7：成本為 0 | 在 Langfuse Project → Models 新增 `agent-default`、`agent-fast`、`embedding` 的 match pattern 與單價；或讓 LiteLLM 回報 `gen_ai.response.model` 為真實模型 ID（LiteLLM 預設會），Langfuse 以該值對價。 |
| #8：Langfuse 掛掉拖慢服務 | 檢查 `BatchSpanProcessor` 設定：`WithMaxQueueSize(2048)`、`WithBatchTimeout(5s)`、`WithExportTimeout(10s)`；exporter 不可阻塞請求執行緒。 |

驗證結果（含截圖與 trace URL）記錄在本文件 §10 的「驗證紀錄」。

## 5. Metrics（Prometheus）

所有 Go 服務以 `otel/sdk/metric` + Prometheus exporter 暴露 `/metrics`（內部 port，NetworkPolicy 只允許 Prometheus 抓取）。

### 5.1 指標清單

| 指標 | 型別 | Labels | 說明 |
|---|---|---|---|
| `http_server_request_duration_seconds` | histogram | `service`, `route`, `method`, `status` | otelhttp 內建 |
| `chat_turn_duration_seconds` | histogram | `agent_id`, `outcome` | 一次提問總延遲 |
| `chat_first_token_seconds` | histogram | `agent_id`, `model_alias` | 第一個 token 延遲 |
| `chat_turns_total` | counter | `agent_id`, `outcome`（success/error/rate_limited） | |
| `tool_calls_total` | counter | `tool`, `decision`（allow/deny/confirm_required/error） | gateway |
| `tool_call_duration_seconds` | histogram | `tool` | gateway |
| `tool_calls_per_turn` | histogram | `agent_id` | 偵測失控迴圈 |
| `authz_decisions_total` | counter | `endpoint`, `decision`, `reason_code` | authz |
| `authz_cache_hits_total` / `authz_cache_misses_total` | counter | `key_type` | Valkey 快取 |
| `authz_cache_degraded` | gauge | | 1 = Valkey 不可用、直接查 PG |
| `vector_search_duration_seconds` | histogram | `tenant_bucket` | gateway |
| `vector_search_rows` | histogram | | 最終回傳筆數（偵測 RLS 過濾過多） |
| `vector_search_retries_total` | counter | | k*2 重試次數 |
| `audit_write_failures_total` | counter | `service`, `category` | **任何 > 0 都告警** |
| `audit_write_duration_seconds` | histogram | `service` | |
| `confirm_nonce_total` | counter | `result`（ok/replay/expired/mismatch） | 安全事件 |
| `jwt_verify_failures_total` | counter | `service`, `reason` | 安全事件 |
| `rate_limited_total` | counter | `service`, `scope`（user/tool） | |
| `ingest_events_total` | counter | `event_type`, `outcome` | ingest |
| `ingest_duration_seconds` | histogram | `stage`（parse/chunk/embed/write） | |
| `ingest_failures_pending` | gauge | | `kb.ingest_failures` 未處理筆數 |
| `ingest_lag_seconds` | gauge | | 最舊未處理事件的年齡 |
| `litellm_*` | — | | LiteLLM 內建 Prometheus callback：`litellm_requests_metric`、`litellm_deployment_failure_responses`、`litellm_deployment_successful_fallbacks`、`litellm_spend_metric`、`litellm_remaining_team_budget_metric` |
| `otel_exporter_dropped_spans_total` | counter | `service` | Langfuse 不可用時上升 |
| `archive_job_last_success_timestamp` | gauge | `job`（export/verify） | 稽核封存與驗證（§12.6） |
| `archive_chain_verify_failures_total` | counter | | **任何 > 0 都是 P1 事件** |
| `pg_partition_oldest_unarchived_days` | gauge | `schema` | 封存落後 |

### 5.2 告警規則（摘要；完整 PrometheusRule 放 `deploy/monitoring/`）

| 告警 | 條件 | 嚴重度 | Runbook |
|---|---|---|---|
| `AuditWriteFailing` | `increase(audit_write_failures_total[5m]) > 0` | P1 | 07-operations §8.4 |
| `ArchiveChainVerifyFailed` | `increase(archive_chain_verify_failures_total[1d]) > 0` | P1 | 07 §8.5 |
| `ArchiveJobStale` | `time() - archive_job_last_success_timestamp{job="export"} > 36h` | P2 | 07 §8.5 |
| `AuthzDown` | `up{service="authz"} == 0` 持續 2m，或 `authz 5xx 比例 > 5%` | P1 | 07 §8.1 |
| `AuthzCacheDegraded` | `authz_cache_degraded == 1` 持續 10m | P3 | 07 §8.6 |
| `ToolDenySpike` | deny 比例 5m 內 > 20% 且 > 50 次 | P2（可能是攻擊或權限誤設） | 07 §8.9 |
| `NonceAnomaly` | `increase(confirm_nonce_total{result=~"replay\|mismatch"}[15m]) > 5` | P2（安全） | 07 §8.9 |
| `JwtFailSpike` | `increase(jwt_verify_failures_total[5m]) > 100` | P2（安全） | 07 §8.9 |
| `LiteLLMFallbackHigh` | `rate(litellm_deployment_successful_fallbacks[10m]) / rate(litellm_requests_metric[10m]) > 0.1` | P2 | 07 §8.2 |
| `LiteLLMDown` | `up{service="litellm"} == 0` 或 5xx > 5% | P1 | 07 §8.2 |
| `LiteLLMBudget80` | `litellm_remaining_team_budget_metric / budget < 0.2` | P3 | 07 §8.2 |
| `ChatLatencyHigh` | `histogram_quantile(0.95, chat_turn_duration_seconds) > 20s` 持續 10m | P2 | 07 §8.7 |
| `VectorSearchSlow` | P95 `vector_search_duration_seconds > 0.2` 持續 10m | P2 | 07 §8.7 |
| `VectorSearchStarved` | P50 `vector_search_rows < 4`（請求 k=8） | P3（RLS 過濾過多） | 07 §8.7 |
| `IngestBacklog` | `ingest_lag_seconds > 900` 或 `ingest_failures_pending > 20` | P3 | 07 §8.3 |
| `ValkeyDown` | ElastiCache `CurrConnections == 0` 或 client 錯誤率 > 5% | P2 | 07 §8.6 |
| `LangfuseIngestionLag` | Langfuse worker queue > 10 萬 或 `otel_exporter_dropped_spans_total` 上升 | P3 | 07 §8.8 |
| `ToolLoopSuspect` | `tool_calls_per_turn` P99 ≥ 18（上限 20） | P3 | 檢查 agent instruction |

## 6. Log 規範

### 6.1 格式

所有服務以 `log/slog` JSON handler 輸出到 stdout → CloudWatch Logs（Fluent Bit）。

| 欄位 | 必填 | 說明 |
|---|---|---|
| `time` | ✓ | RFC 3339 UTC，微秒 |
| `level` | ✓ | DEBUG / INFO / WARN / ERROR |
| `msg` | ✓ | 固定字串，不含變數（變數放欄位） |
| `service`、`version`、`env` | ✓ | 與 OTel resource 一致 |
| `request_id` | ✓（請求範圍內） | |
| `trace_id`、`span_id` | ✓（請求範圍內） | 由 slog handler 從 ctx 自動注入 |
| `user_id` | 請求範圍內 | `sub`；**不**記錄 email / 姓名 |
| `tenant_id` | | |
| `agent_id`、`chat_id`、`tool` | 有則記 | |
| `err` | ERROR 時 | 錯誤訊息；**不**含 SQL 參數值 |
| `duration_ms` | 操作結束時 | |

### 6.2 禁止寫入 log

token / cookie / Authorization header、presigned URL、nonce、工具參數原文、查詢結果內容、prompt / completion、供應商金鑰、`old_row` / `new_row`。CI 以 `gitleaks` + 自訂 lint（禁止 `slog.Any("args", ...)`）檢查。

### 6.3 Log 與稽核的分工

| 事件 | log | `audit.events` | Langfuse |
|---|---|---|---|
| 工具呼叫允許 | INFO 一行（無參數） | ✓（含 `resource_ids`） | ✓ span |
| 工具呼叫拒絕 | WARN | ✓ | ✓ span（decision=deny） |
| JWT 驗證失敗 | WARN | ✓（security） | ✗（沒有 trace） |
| DB 錯誤 | ERROR | 若導致操作失敗，`outcome=failed` | span status=error |
| 稽核寫入失敗 | ERROR + metric | （寫不進去）→ **同時**寫 CloudWatch 專用 log group `audit-fallback`，供事後補登與調查 | |

`audit-fallback` log group：KMS 加密、保留 7 年、只有 auditor 角色可讀。它不是正式稽核，只是失敗時的證據。

## 7. 儀表板

| 儀表板 | 位置 | 內容 | 受眾 |
|---|---|---|---|
| Agent 總覽 | Grafana | turns/min、成功率、P50/P95 延遲、first token、每 Agent 分拆 | 平台團隊 |
| 工具與授權 | Grafana | 每工具呼叫量、deny 率、reason_code 分布、confirm 流程漏斗 | 平台 + 資安 |
| 檢索 | Grafana | vector_search P95、rows 分布、retries、ingest lag、failures | 平台 |
| 稽核健康 | Grafana | audit_write_failures、封存 job 狀態、最舊未封存 partition、chain verify | 資安 + auditor |
| 安全事件 | Grafana | JWT 失敗、nonce 異常、rate limit、deny spike（含來源 IP top N） | 資安 |
| LiteLLM | Grafana（LiteLLM Prometheus） | 每別名 QPS、錯誤、fallback、每金鑰花費、預算剩餘 | 平台 + 財務 |
| 成本與用量 | Langfuse | 每 Agent / 模型 / 使用者 token 與成本、每日趨勢 | 平台 + 財務 |
| 品質 | Langfuse | 使用者回饋分數、倒讚 trace 列表、dataset 覆蓋 | 產品 |
| 基礎設施 | Grafana（既有） | RDS CPU / IOPS / 連線數 / replica lag、ElastiCache、EKS | SRE |

## 8. 資料保護（對應 DESIGN §18.4）

| 控制 | 實作 | 驗證方式 |
|---|---|---|
| 不出 AWS | Langfuse 自架於同 VPC；Langfuse 無 egress（NetworkPolicy + SG） | 每季檢視 NetworkPolicy |
| 存取控制 | Langfuse OIDC（同 IdP）；`platform_engineer` 群組才可登入；prod project 另設成員名單；關閉 Langfuse 自行註冊 | IdP 群組審查（每季） |
| 最小內容 | gateway / ingest span **不記**結果全文；adk-go `GenAICaptureMessageContent(false)`；只有 LiteLLM generation 含 prompt | 測試案例 TC-OBS-03（08-test-plan） |
| PII 遮罩 | LiteLLM `guardrails`：regex（身分證、手機、Email、信用卡）於 `pre_call` 遮罩 **log 副本**（不改送給模型的內容）；高敏感 Agent 以 `litellm_settings.turn_off_message_logging: true` 只記 metadata | 測試案例 TC-OBS-04 |
| 保留 | ClickHouse TTL 90 天；langfuse S3 bucket lifecycle 90 天；Langfuse PG 只存 metadata | 每月檢查 TTL 設定 |
| 刪除 | 使用者刪除請求 → Langfuse API `DELETE /api/public/traces?userId=` + ClickHouse 確認 | runbook 07 §11 |
| 金鑰 | Langfuse pk/sk 每服務一組，存 Secrets Manager，90 天輪替 | 07 §4 |
| 稽核 Langfuse 本身 | Langfuse 的登入與查詢紀錄（其自身 audit log）送 CloudWatch；查看 prod trace 視同查看業務資料 | 資安抽查 |

## 9. 取樣策略

| 環境 | Trace | Generation 內容 | 理由 |
|---|---|---|---|
| dev / staging | 100% | 100% | 除錯 |
| prod | **100% head sampling**（trace 結構小，量 = 對話數） | 預設 100%；高敏感 Agent 0%（只 metadata） | 每個 session 都要能重播 |
| prod（超過 ClickHouse 容量時） | tail sampling：`error`、`deny`、`latency > P95`、有回饋分數者 100%；其餘 20% | 同上 | 依 §5 告警 `LangfuseIngestionLag` 觸發時啟用 |

取樣只影響 Langfuse，**不**影響 `audit.*`（永遠 100%）與 Prometheus（聚合）。

## 10. 驗證紀錄

| 日期 | 項目 | 結果 | 證據 |
|---|---|---|---|
| （P0 第一週填寫） | §4.1 #1–#8 | | trace URL / 截圖 |
