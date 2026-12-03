# 02. API 設計規範與總覽

> 真實來源：`DESIGN.md`（§3 請求流程、§4 身分傳遞、§6.1 授權 API、§10 閘道、§11 前端、§12 稽核）。
> 機器可讀規格：`docs/openapi/authz.yaml`、`docs/openapi/gateway.yaml`、`docs/openapi/bff.yaml`（OpenAPI 3.1）。
> 本文件描述跨服務共通的約定；單一端點的欄位細節以 OpenAPI 為準。

---

## 1. 服務與信任邊界

| 服務 | 對外 / 對內 | 呼叫者 | 認證 | Base URL（範例） |
|---|---|---|---|---|
| **bff** | 對外（ALB） | 瀏覽器（React） | `__Host-session` cookie | `https://agent.example.com` |
| **gateway** | 對內 | bff | 使用者 JWT（Bearer）+ 服務身分 | `http://gateway.agent-platform.svc:8080` |
| **authz** | 對內 | bff、gateway | 使用者 JWT（Bearer）+ 服務身分 | `http://authz.agent-platform.svc:8080` |
| **ingest** | 對內 | SFTPGo（webhook）、bff（管理） | HMAC（SFTPGo）/ 服務身分（bff） | `http://ingest.agent-platform.svc:8080` |

- **瀏覽器只跟 bff 講話。** 管理後台與稽核查詢也經由 bff；bff 把使用者的 access token 帶給 authz / gateway，由它們**各自重新驗證 JWT**，不採信 bff 宣稱的身分（DESIGN §4）。
- **內部服務一律需要兩層身分**：
  1. **使用者**：`Authorization: Bearer <access token>`（驗 JWKS 簽章、`exp`、`aud=agent-platform`、`iss`）。沒有使用者的呼叫（例如 bff 取工具定義）用服務身分即可。
  2. **呼叫方服務**：mTLS client 憑證 `CN=bff`（P14；cert-manager／SPIRE 簽發，程式內 `TLS_*` env）；沒有 mTLS 的部署用共享 `X-Service-Token`。
- 稽核上下文（§5）只接受來自**已驗證服務**的 header；直接帶這些 header 但沒有服務身分 → `403 auth.service_identity_required`。

---

## 2. 共通約定

### 2.1 版本與路徑
- 所有 API 以 `/v1/` 開頭。破壞性變更才升 `/v2/`，兩版並行至少 6 個月。
- 資源名稱複數、kebab-case 路徑、snake_case JSON 欄位。
- 時間一律 RFC 3339、UTC、微秒（`2026-11-25T03:04:05.123456Z`）。
- 識別碼：`request_id` / `event_id` / `approval_id` 為 **UUIDv7**；`doc_id` 為 UUID；`chat_id`、`trace_id` 為字串。

### 2.2 關聯識別 header

| Header | 方向 | 規則 |
|---|---|---|
| `X-Request-ID` | 全程 | **由 bff 產生**（UUIDv7），瀏覽器送來的值一律忽略並覆寫；bff 在回應 header 原樣回傳。內部服務收到請求**沒有**此 header → `400 request.id_required`（稽核上下文需要它，DESIGN §12.3）。 |
| `traceparent` / `tracestate` | 全程 | W3C Trace Context。bff 建立 root span；gateway / authz / LiteLLM 接續同一個 trace（DESIGN §18）。回應 header 附 `X-Trace-ID` 方便前端提供給客服。 |
| `Idempotency-Key` | 瀏覽器 → bff → 內部 | 見 §2.6。 |

### 2.3 錯誤格式（RFC 9457）

所有 4xx / 5xx 都回 `Content-Type: application/problem+json`：

```json
{
  "type": "https://agent.example.com/problems/authz.no_permission",
  "title": "Permission denied",
  "status": 403,
  "detail": "Role(s) [sales_rep] do not grant refund_order:write",
  "instance": "/v1/tools/refund_order",
  "reason_code": "authz.no_permission",
  "request_id": "0193b2c4-7a1e-7c3d-9f1a-2b3c4d5e6f70",
  "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
  "errors": [ { "field": "amount", "message": "must be >= 0" } ]
}
```

- `reason_code` 是**穩定的機器可讀代碼**，與 `audit.events.reason_code` 使用同一份清單（§7）。前端與測試只依賴 `reason_code`，不依賴 `detail` 文字。
- `errors[]` 只在 `validation.*` 出現。
- `detail` 不得洩漏其他使用者資料、SQL、堆疊；5xx 的 `detail` 固定為通用訊息，細節只在伺服器 log 與 Langfuse。
- 內部服務回傳的 problem，bff **原樣透傳**給前端（status、reason_code 不變，`instance` 改成 bff 路徑）。

### 2.4 分頁
- 一律 **cursor** 分頁：`?limit=50&cursor=<opaque>`；回應 `{ "items": [...], "next_cursor": "..." | null }`。
- `limit` 預設 50、上限 200（稽核匯出走非同步匯出，不走分頁）。
- cursor 是 base64url 的 `(sort_key, id)`，服務端簽章（HMAC）避免被竄改；過期或無效 → `400 pagination.invalid_cursor`。

### 2.5 樂觀鎖（`ETag` / `If-Match` ↔ `row_version`）
- 每個可修改資源的 GET 回應帶 `ETag: "<row_version>"`（DESIGN §12.2）。
- `PUT` / `PATCH` / `DELETE` **必須**帶 `If-Match`：
  - 缺少 → `428 precondition.required`
  - 不符 → `412 conflict.stale_version`（回應附最新 `ETag`，前端重新載入後再送）
- 成功的寫入回傳新的 `ETag`。

### 2.6 冪等
- 所有**非 GET 的寫入**（管理 API、確認、評分、匯出）支援 `Idempotency-Key`（UUID，由呼叫端產生）。
- 服務端以 `(sub, 路徑, Idempotency-Key)` 為 key 存在 Valkey 24 小時，值為 `(body SHA-256, 回應)`：
  - 同 key、同 body → 直接回放原回應（header 加 `Idempotent-Replayed: true`）
  - 同 key、不同 body → `422 idempotency.key_reused`
- 工具呼叫（`POST /v1/tools/{name}`）**不用**此機制：讀取類本來就冪等；寫入類靠 nonce 一次性（§4）。

### 2.7 Rate limit
- 依 DESIGN §10 第 8 點：Valkey `INCR rl:{sub}:{tool}:{minute}`。bff 另有每個 session 的對話頻率限制。
- 回應 header（IETF `draft-ietf-httpapi-ratelimit-headers`）：`RateLimit-Limit`、`RateLimit-Remaining`、`RateLimit-Reset`（秒）。
- 超限 → `429 rate_limited` + `Retry-After`，並寫入 `audit.events`（`category=security`）。

### 2.8 寫入操作的理由（`reason`）
- 管理 API 的每個寫入 body 都有 `reason`（必填，≤ 500 字），對應 `app.reason` → `audit.record_changes.reason`。
- `DELETE` 沒有 body：改用 header `X-Change-Reason`。
- 高風險工具確認用 `justification`（選填，對應 `audit.events.justification`）。

### 2.9 回應大小與截斷
- 工具結果上限 50 KB（DESIGN §10 第 7 點）。超過時 `truncated: true`，並在 `result` 末端附 `{"_truncated": {"original_bytes": N}}`。
- 稽核 `details` 欄位同樣 ≤ 50 KB。

---

## 3. 認證細節

### 3.1 bff（瀏覽器）
- OIDC Authorization Code + PKCE，token 只存伺服器端 session（Valkey，KMS 加密；DESIGN §4）。
- Cookie：`__Host-session=<opaque id>; Path=/; Secure; HttpOnly; SameSite=Lax`。`__Host-` 前綴強制 Secure、無 Domain、Path=/。
- **CSRF**：所有非 GET 請求檢查 `Origin`（必須等於站台 origin）與 `Sec-Fetch-Site`（必須是 `same-origin`），不符 → `403 csrf.origin_mismatch`。不另發 CSRF token。
- Session 過期或 refresh 失敗 → `401 auth.session_expired`，前端導向 `/auth/login?return_to=…`。
- `GET /v1/me` 回傳使用者當下的角色、部門與可用 Agent，**只供顯示**；所有權限判斷在後端。

### 3.2 gateway / authz（內部）
- `Authorization: Bearer <使用者 access token>`；驗證失敗的 `reason_code`：`auth.token_invalid`、`auth.token_expired`、`auth.token_audience`。
- 主體以 token `sub` 識別；角色、部門、停權狀態**以 `authz` 表為準**（DESIGN §6.1）。停權 → `403 auth.subject_disabled`。
- 服務身分：`X-Service-Token`（P0）或 mTLS。

---

## 4. 端點一覽

### 4.1 bff（`docs/openapi/bff.yaml`）

| 方法 | 路徑 | 說明 | 需要角色 |
|---|---|---|---|
| GET | `/auth/login` | 302 到 IdP | — |
| GET | `/auth/callback` | OIDC callback，建立 session | — |
| POST | `/auth/logout` | 清 session、RP-initiated logout | 已登入 |
| GET | `/v1/me` | 目前使用者（顯示用） | 已登入 |
| GET | `/v1/agents` | 可用的 Agent 清單 | 已登入 |
| POST | `/v1/chats` | 建立對話 | 已登入 |
| GET | `/v1/chats` / `/v1/chats/{chat_id}` | 對話列表 / 對話與訊息 | 擁有者 |
| POST | `/v1/chats/{chat_id}/messages` | 送出訊息，**SSE** 回傳 | 擁有者 |
| POST | `/v1/chats/{chat_id}/confirm` | 確認／拒絕高風險工具，**SSE** 回傳 | 擁有者 |
| GET | `/v1/documents/{doc_id}/url` | 取得原文短效下載 URL | 已登入（授權由 gateway 判斷） |
| POST | `/v1/traces/{trace_id}/score` | 使用者回饋 → Langfuse score | 該 trace 擁有者 |
| * | `/v1/admin/**` | 權限管理，轉發到 authz（同路徑） | `platform_admin` |
| GET | `/v1/admin/ingest/failures`、POST `…/{id}/retry` | 匯入失敗列表 / 重跑 | `platform_admin` |
| GET | `/v1/audit/events`、`/v1/audit/events/{event_id}` | 事件軌跡查詢 | `auditor` |
| GET | `/v1/audit/changes`、`/v1/audit/changes/{id}` | 資料異動查詢（預設遮罩） | `auditor` |
| GET | `/v1/audit/requests/{request_id}` | 以 request_id 還原一次操作的時間軸 | `auditor` |
| POST | `/v1/audit/exports`、GET `…/{export_id}` | 非同步匯出（CSV / JSONL，浮水印） | `auditor` |
| POST | `/v1/audit/reveal-requests`、POST `…/{id}/approve` | 查看未遮罩原值的雙人控管 | `auditor`（申請人 ≠ 核准人） |

稽核查詢與匯出**本身會寫入** `audit.events`（`category=export`，`details` 含查詢條件；DESIGN §12.7）。

### 4.2 gateway（`docs/openapi/gateway.yaml`）

| 方法 | 路徑 | 說明 |
|---|---|---|
| GET | `/v1/tools` | 已註冊工具定義（`tools.yaml`：name、description、input_schema、risk、action）。供 bff 建立 ADK 工具宣告；服務身分即可 |
| POST | `/v1/tools/{name}` | 執行工具。body = **工具參數本身**（禁止身分欄位）。回 `status: ok` 或 `confirmation_required` |
| POST | `/v1/tools/{name}/confirm` | 以 nonce 執行（或拒絕）高風險工具 |
| GET | `/v1/documents/{doc_id}/url` | `/check` 通過後簽發 60 秒 presigned GET |

### 4.3 authz（`docs/openapi/authz.yaml`）

| 方法 | 路徑 | 說明 |
|---|---|---|
| GET | `/v1/tools/allowed` | 使用者允許的工具（Valkey 快取 30 s） |
| POST | `/v1/authorize` | 工具 + action 授權判斷，回即時 subject（**不快取**） |
| POST | `/v1/check` | 非 PG 資源（S3 文件）的資源級檢查 |
| GET/POST/DELETE | `/v1/admin/roles`、`/{role_id}` | 角色 |
| GET/PUT | `/v1/admin/roles/{role_id}/permissions` | 角色 ↔ 工具（整組取代） |
| GET/PATCH | `/v1/admin/subjects`、`/{subject_id}` | 使用者（部門、停權） |
| GET/PUT | `/v1/admin/subjects/{subject_id}/roles` | 使用者 ↔ 角色（整組取代） |
| GET/PATCH | `/v1/admin/documents`、`/{doc_id}` | 文件 ACL（建立／刪除由 ingest 負責，API 不提供） |

管理 API 的寫入會自動進入 `audit.record_changes`（trigger）並寫一筆 `audit.events`（`category=permission`）。權限變更 commit 後 `DEL authz:tools:{sub}`。

### 4.4 ingest（本文件不附 OpenAPI）

| 方法 | 路徑 | 說明 |
|---|---|---|
| POST | `/v1/sftpgo/events` | SFTPGo Event Manager webhook（`upload` / `delete` / `rename`），`X-Signature` HMAC-SHA256 驗證，以 `s3_key + ETag` 冪等 |
| GET | `/v1/failures`、POST `/v1/failures/{id}/retry` | 給 bff 管理後台使用 |

---

## 5. 服務間的稽核上下文 header

gateway / authz 在 `WithAuditContext`（DESIGN §12.3）需要使用者端來源與 Agent 上下文，這些資訊 token 裡沒有，由 bff 透過 header 傳遞。**只有通過服務身分驗證的呼叫方**送來的值才採信。

| Header | 對應 session 變數 | 必填 | 說明 |
|---|---|---|---|
| `X-Request-ID` | `app.request_id` | 是 | UUIDv7 |
| `traceparent` | `app.trace_id` | 是 | |
| `X-Channel` | `app.channel` | 是 | `web` / `agent` / `admin` / `api` |
| `X-Client-IP` | `app.client_ip` | 是 | bff 從 ALB `X-Forwarded-For` 取**最後一跳**後填入 |
| `X-Client-User-Agent` | `app.user_agent` | 否 | |
| `X-Agent-ID` | `app.agent_id` | channel=agent 時必填 | |
| `X-Chat-ID` | `app.chat_id` | channel=agent 時必填 | |

工具呼叫的 **body 永遠只有工具參數**，上述資訊不得出現在 body；body 出現 `user_id` / `tenant` / `dept` / `role` 等欄位 → `400 validation.identity_field_forbidden`（DESIGN §4）。

---

## 6. 高風險工具確認流程（nonce）

對應 DESIGN §10 第 5 點。設計重點：**LLM 只能提議，確認動作必須由使用者的瀏覽器直接發起**；nonce 一次性、5 分鐘、綁定使用者與參數雜湊；執行時**重新授權**（權限可能在等待期間被撤銷）。

```mermaid
sequenceDiagram
    autonumber
    participant U as 使用者 (React)
    participant B as bff / ADK
    participant L as LiteLLM
    participant G as gateway
    participant Z as authz
    participant V as Valkey
    participant D as 業務 PG
    participant A as audit.*

    U->>B: POST /v1/chats/{id}/messages {content:"退 1200 元給訂單 o_1"}
    B->>L: run agent
    L-->>B: function_call refund_order {order_id:"o_1", amount:1200}
    B->>G: POST /v1/tools/refund_order<br/>Bearer + X-Request-ID + X-Chat-ID …
    G->>G: 驗 JWT、JSON Schema、禁止身分欄位
    G->>Z: POST /v1/authorize {tool:"refund_order", action:"write"}
    Z-->>G: allow + subject
    Note over G: risk = high → 不執行
    G->>V: SET confirm:{nonce} {sub}:{sha256(args)} NX EX 300
    G->>A: events: tool.confirm.requested (outcome=success, reason_code=confirmation_required)
    G-->>B: 200 {status:"confirmation_required", nonce, expires_at, args}
    B-->>U: SSE event: confirmation.required {nonce, tool, args, expires_at}
    B->>L: function_response {status:"pending_user_confirmation"}
    L-->>B: 「已送出確認卡片，請在 5 分鐘內確認」
    B-->>U: SSE message.delta … message.done

    U->>B: POST /v1/chats/{id}/confirm {nonce, decision:"approve", justification}
    B->>B: 檢查 Origin、session、chat 擁有者
    B->>G: POST /v1/tools/refund_order/confirm {nonce, args, decision, justification}
    G->>V: GETDEL confirm:{nonce}
    alt nonce 不存在 / 過期 / 已用
        G->>A: events: tool.confirm.replayed (outcome=denied, reason_code=confirmation.nonce_invalid)
        G-->>B: 409 confirmation.nonce_invalid
    else sub 或 sha256(args) 不符
        G->>A: events: security (reason_code=confirmation.args_mismatch)
        G-->>B: 409 confirmation.args_mismatch
    else 通過
        G->>Z: POST /v1/authorize（重新授權）
        Z-->>G: allow
        G->>D: BEGIN; audit.set_context(approval_id, justification …); UPDATE orders …
        D->>A: trigger → record_changes (old_row/new_row)
        G->>A: events: order.refund (category=change, approval_id) ― 同一 transaction
        D-->>G: COMMIT
        G-->>B: 200 {status:"ok", result, approval_id}
    end
    B->>L: function_response {result}
    L-->>B: 「已完成退款 …」
    B-->>U: SSE tool.result → message.delta → message.done
```

規則：
- `decision: "reject"` 同樣消耗 nonce，寫入 `tool.confirm.rejected`（`outcome=denied`、`reason_code=confirmation.rejected_by_user`），並把拒絕結果回給 LLM 讓它告知使用者。
- `approval_id` = `gw.approvals.id`（建立確認請求時產生；見 03-data-model §gw.approvals）。gateway 在確認時更新該列 `status`（pending → confirmed → executed），並把 `approval_id` 寫入稽核上下文 `app.approval_id` 與 `tool.confirm.approved` 事件，因此 `record_changes.approval_id`、`events.approval_id`、`gw.approvals.id` 三者可對上。Valkey 的 `confirm:{nonce}` 只是一次性消耗閘門；`gw.approvals` 是可重新整理頁面後續接（`pending_confirmation`）與稽核的持久紀錄。
- 確認請求的 `args` 由前端回送**只為了防呆**；伺服器以 Valkey 中的雜湊為準，不採信前端的 args。
- bff 的 `/confirm` 回應是 SSE（與 `/messages` 相同格式），因為確認後 Agent 要接著把工具結果講給使用者聽。
- nonce 在 Valkey 不可用時無法建立 → `503 upstream.cache_unavailable`，高風險操作暫停（DESIGN §13）。

### 6.1 金額上限與第二人核准（P16）

`tools.yaml` 的 `limits` 讓高風險工具多三道閘（`refund_order` 以 `amount` 為金額欄）：

| 設定 | 檢查點 | 超過時 |
|---|---|---|
| `max_per_call` | 建立確認卡片**之前** | `403 limits.per_call_exceeded`，事件 `tool.limit`（permission / denied） |
| `max_per_day` | 同上；以同一使用者、同一工具、**過去 24 小時**內 `pending / confirmed / awaiting_approver / executed` 列的 `amount` 總和計（還沒被確認的卡片也算，避免一次開很多張繞過） | `403 limits.per_day_exceeded` |
| `second_approver_above` + `approver_roles` | 申請人在卡片按下確認、重新授權通過**之後** | 不執行，列進 `awaiting_approver`（有效 24 小時），`/confirm` 回 `{status:"awaiting_approver", approval_id, expires_at}` |

第二人流程（瀏覽器直接呼叫，bff 轉發 gateway，LLM 不在路徑上）：

| 端點 | 說明 |
|---|---|
| `GET /v1/approvals` | 本人最近 100 筆申請 + 租戶內等待自己持有的 `approver_roles` 的列；每列帶 `can_decide` |
| `POST /v1/approvals/{id}/decide` `{decision: approve\|reject, justification}` | `justification` 必填（成為他人寫入的稽核理由）。核准人必須與申請人不同（`approval.self_approval`，DB 另有 CHECK）、持有該工具的核准角色（`approval.not_approver`）、列仍在 `awaiting_approver` 且未過期（`approval.not_awaiting`；兩位核准人搶同一列時只有一人成功）。核准時 gateway 以 SQL 複核申請人**此刻**仍有該工具授權且未停用（申請人的 token 已不在手上；不符 → `403 authz.denied_on_approve`，列 `failed`），然後以**申請人的 RLS 上下文**執行、**核准人為稽核 actor**（`tool.invoke` 的 `details.on_behalf_of` = 申請人，`decision_basis.approved_by` = 核准人）。 |

事件：`tool.approval.approved`（change / success，`justification` = 核准理由）、`tool.approval.rejected`（change / denied，`approval.rejected_by_approver`）、`tool.approval.decide`（permission / denied，身分不符時）。

---

### 6.2 資料分級與 DLP（P17）

`authz.document_acl.classification` 決定 `search_docs` 回傳的每一段內容能不能送給模型（ACL 仍決定誰能讀）。gateway 在把結果交給 bff／模型**之前**處理，所有讀取類工具都先過基礎遮罩。

| 分級 | `search_docs` 段落內容 | 其他讀取工具 |
|---|---|---|
| `public` / `internal` | 原文；身分證字號、通過 Luhn 的卡號 → `***` | 同左（基礎遮罩） |
| `confidential` | 另遮手機（09xx）、Email | — |
| `restricted` | 內容換成固定提示「（限閱文件：內容不提供給模型…）」，`title`／`doc_id` 照回，引用仍可點開原文 | — |

- 每段多一個欄位 `classification`；`citation` SSE 事件也帶它，前端把限閱來源畫成鎖頭。
- 稽核：`tool.invoke.details.dlp = {"masked": n, "withheld": n}`（只在有動作時出現）。
- 設定：ingest 看路徑中是否有名為 `public` / `confidential` / `restricted` 的資料夾（如 `t1/dept/hr/restricted/salary.xlsx`），否則 `internal`；之後 `PATCH /v1/admin/documents/{doc_id}` 帶 `classification` 改，需 `reason`，事件 `acl.update` 的 details 有前後值。

## 7. SSE 事件格式（bff → 前端）

`POST /v1/chats/{chat_id}/messages` 與 `/confirm` 回 `Content-Type: text/event-stream`。每個事件：

```
id: 17
event: tool.call
data: {"tool_call_id":"tc_01","tool":"search_docs","summary":"搜尋：第三季營收"}

```

- `id` 為本次串流內遞增序號；MVP **不支援** `Last-Event-ID` 續傳，斷線後前端重新 `GET /v1/chats/{chat_id}` 取得已落地的訊息。
- 每 15 秒送一個註解行 `: ping` 保持連線。
- `data` 一律是單行 JSON。

| `event` | `data` 欄位 | 說明 |
|---|---|---|
| `message.start` | `message_id`, `trace_id` | 回合開始；`trace_id` 供回饋評分與客服 |
| `message.delta` | `message_id`, `text` | 文字增量 |
| `tool.call` | `tool_call_id`, `tool`, `summary` | Agent 呼叫工具；**不含完整參數**（參數可能含敏感內容），只給摘要 |
| `tool.result` | `tool_call_id`, `status` (`ok`/`denied`/`failed`), `reason_code?`, `truncated`, `resource_ids?` | 工具結果摘要 |
| `confirmation.required` | `nonce`, `tool`, `args`, `summary`, `expires_at` | 顯示確認卡片；`args` 是使用者本人即將執行的參數，可顯示。超過 `second_approver_above` 時 `summary` 會註明還需第二人核准，`/confirm` 回 `awaiting_approver` |
| `citation` | `doc_id`, `title`, `seq`, `classification` | 引用來源；前端點擊時再呼叫 `GET /v1/documents/{doc_id}/url`；`restricted` 顯示鎖頭 |
| `message.done` | `message_id`, `finish_reason`, `usage` (`input_tokens`, `output_tokens`) | 回合結束 |
| `error` | Problem（§2.3） | 發生錯誤；之後串流關閉 |

---

## 8. `reason_code` 清單

與 `audit.events.reason_code`（DESIGN §12.5）共用。格式 `<領域>.<原因>`；DESIGN 已點名的 `authz.no_permission`、`rate_limited`、`confirmation_required` 保留原樣。

| reason_code | HTTP | 稽核 category | 說明 |
|---|---|---|---|
| `auth.unauthenticated` | 401 | auth | 無 cookie / 無 Bearer |
| `auth.session_expired` | 401 | auth | bff session 逾時或 refresh 失敗 |
| `auth.token_invalid` | 401 | security | 簽章 / `iss` 不符 |
| `auth.token_expired` | 401 | auth | `exp` 已過 |
| `auth.token_audience` | 401 | security | `aud` 不符 |
| `auth.subject_disabled` | 403 | permission | `subjects.disabled = true` |
| `auth.service_identity_required` | 403 | security | 內部 API 缺服務身分 |
| `csrf.origin_mismatch` | 403 | security | `Origin` / `Sec-Fetch-Site` 檢查失敗 |
| `authz.no_permission` | 403 | permission | 角色未授權 tool:action |
| `authz.role_required` | 403 | permission | 需要 `platform_admin` / `auditor` |
| `authz.resource_denied` | 403 | permission | `/check` 拒絕（文件 ACL） |
| `authz.tool_unknown` | 404 | permission | 工具未註冊 |
| `authz.agent_not_allowed` | 403 | permission | 工具不在該 Agent 白名單 |
| `authz.unavailable` | 503 | system | authz 無法回應 → fail closed |
| `request.id_required` | 400 | security | 內部 API 缺 `X-Request-ID` |
| `validation.invalid_params` | 400 | — | JSON Schema 失敗，`errors[]` 列欄位 |
| `validation.identity_field_forbidden` | 400 | security | 工具參數夾帶身分欄位 |
| `validation.unknown_field` | 400 | — | `additionalProperties: false` 違反 |
| `confirmation_required` | 200 | change | 非錯誤；`status=confirmation_required` 的對應代碼 |
| `confirmation.nonce_invalid` | 409 | security | nonce 不存在 / 過期 / 已使用 |
| `confirmation.args_mismatch` | 409 | security | 參數雜湊不符 |
| `confirmation.actor_mismatch` | 403 | security | 確認者 ≠ 發起者 |
| `confirmation.rejected_by_user` | 200 | change | 使用者拒絕（`outcome=denied`） |
| `limits.per_call_exceeded` | 403 | permission | 單筆金額超過 `tools.yaml limits.max_per_call`（P16） |
| `limits.per_day_exceeded` | 403 | permission | 24 小時累計超過 `limits.max_per_day` |
| `approval.not_approver` | 403 | permission | 非該工具 `approver_roles` 成員 |
| `approval.self_approval` | 403 | permission | 申請人不能核准自己的呼叫 |
| `approval.not_awaiting` | 409 | permission | 該列不在 `awaiting_approver`（已被決定 / 過期） |
| `approval.not_found` | 404 | — | 不存在或不同租戶 |
| `approval.rejected_by_approver` | 200 | change | 核准人拒絕（`outcome=denied`） |
| `authz.denied_on_approve` | 403 | permission | 核准當下申請人已無授權或被停用 |
| `rate_limited` | 429 | security | 超過每分鐘上限 |
| `conflict.stale_version` | 412 | — | `If-Match` 與 `row_version` 不符 |
| `precondition.required` | 428 | — | 缺 `If-Match` |
| `idempotency.key_reused` | 422 | — | 同 key 不同 body |
| `pagination.invalid_cursor` | 400 | — | |
| `not_found` | 404 | — | 資源不存在**或無權知道其存在**（不區分，避免列舉） |
| `conflict.already_exists` | 409 | — | 建立重複資源 |
| `result.too_large` | 200 | — | 非錯誤；`truncated=true` 時的標註 |
| `audit_write_failed` | 500 | system | 稽核寫入失敗 → 操作回滾（fail closed） |
| `audit.reveal_not_approved` | 403 | export | 查看原值未經第二人核准 |
| `audit.self_approval_forbidden` | 403 | export | 申請人不得核准自己的 reveal request |
| `upstream.llm_unavailable` | 503 | system | LiteLLM 無回應 / fallback 用盡 |
| `upstream.db_unavailable` | 503 | system | 平台 PG / 業務 PG 無法連線 |
| `upstream.cache_unavailable` | 503 | system | Valkey 不可用且該操作無法降級（session、nonce） |
| `upstream.storage_unavailable` | 503 | system | S3 簽章失敗 |
| `internal` | 500 | system | 其他未分類錯誤 |

新增代碼的流程：先加進此表與 `internal/problem/codes.go`（單一來源），CI 比對 OpenAPI 的 `x-reason-codes` 與程式碼常數一致。

---

## 9. 稽核對應（API → `audit.events.action`）

| API | `category` | `action` | 備註 |
|---|---|---|---|
| `/auth/callback` 成功 / 失敗 | auth | `login.success` / `login.failed` | |
| `/auth/logout` | auth | `logout` | |
| `POST /v1/tools/{name}`（讀取類） | access | `<resource_type>.read`（如 `document.read`） | `resource_ids` = 回傳的 id |
| `POST /v1/tools/{name}`（寫入類，low risk） | change | 依工具定義（如 `order.note.add`） | 與業務寫入同 transaction |
| `POST /v1/tools/{name}` → confirmation_required | change | `tool.confirm.requested` | `reason_code=confirmation_required` |
| `POST /v1/tools/{name}/confirm` approve | change | `tool.confirm.approved` + 業務 action（如 `order.refund`） | `approval_id` = approved 事件 id |
| `POST /v1/tools/{name}/confirm` reject | change | `tool.confirm.rejected` | `outcome=denied` |
| 任何 `authz` deny | permission | `authz.denied` | 每一次 deny 都記 |
| `GET /v1/documents/{doc_id}/url` | access | `document.download_url` | |
| `/v1/admin/**` 寫入 | permission | `role.create` / `role.permissions.update` / `subject.roles.update` / `subject.update` / `acl.update` | 另有 trigger 寫 `record_changes` |
| `GET /v1/audit/**`、`POST /v1/audit/exports` | export | `audit.query` / `audit.export` | `details` 含查詢條件 |
| `POST /v1/audit/reveal-requests` / `approve` | export | `audit.reveal.requested` / `audit.reveal.approved` | |
| 429 / nonce 異常 / JWT 失敗 | security | `rate_limit.exceeded` / `confirmation.replay` / `token.invalid` | |

---

## 10. 版本相容與棄用
- 回應**可以新增欄位**，前端必須忽略未知欄位；移除或改語意才算破壞性變更。
- 棄用端點回 `Deprecation: true` 與 `Sunset: <RFC 1123 date>` header，至少提前 90 天。
- `tools.yaml` 的工具 `input_schema` 變更視為 API 變更，走 PR 審核並記錄 `audit.events`（`category=admin`，`action=tools.registry.deploy`，`details` 含 git sha）。
