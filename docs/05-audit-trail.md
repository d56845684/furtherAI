# 05 稽核軌跡規範

> 本文件是 `DESIGN.md` §12 的正式展開，為企業稽核交付物。DESIGN 為唯一真實來源；名稱、欄位、表結構沿用 DESIGN。
> 目標：平台上**每一筆資料紀錄**都能回答 **誰、何時、從哪裡、透過什麼管道、做了什麼、改了什麼、依據什麼權限或核准、結果如何**，且稽核紀錄**不可竄改、可驗證、依法保存**。

---

## 1. 範圍

| 涵蓋 | 不涵蓋（改由其他機制） |
|---|---|
| 平台 PG：`authz`、`kb`、`chat`、`audit` schema | `litellm_db`、Langfuse 資料庫、SFTPGo 設定 DB → 各自 audit log + pgaudit |
| 業務 PG：所有啟用 `audit.enable` 的表 | 基礎設施層 → CloudTrail、EKS audit log、RDS log、ALB access log |
| 所有服務（bff、gateway、authz、ingest）的應用事件 | Langfuse trace（除錯與品質用，非稽核正本） |
| IdP 登入事件（匯入） | |
| SFTPGo 檔案事件（經 ingest 匯入） | |

---

## 2. 三層模型

```mermaid
flowchart TB
    subgraph APP["應用程式（bff / gateway / authz / ingest）"]
        OP[一次操作：工具呼叫、管理操作、匯入…]
        WAC["WithAuditContext(ctx, pool, ac, fn)<br/>SELECT audit.set_context($1::jsonb)"]
        EV["audit.log_event(...)<br/>SECURITY DEFINER"]
    end
    subgraph PG["PostgreSQL（同一個 transaction）"]
        T1["BEFORE trigger audit_stamp<br/>① created_by / updated_by / row_version"]
        T2["AFTER trigger audit_changes<br/>② audit.record_changes（old_row / new_row）"]
        T3["③ audit.events"]
        BIZ[(業務 / 權限 / 知識庫表)]
    end
    subgraph ARCH["保存與驗證"]
        J1["每日封存 job<br/>前一日 partition → jsonl.gz"]
        S3[("S3 Object Lock<br/>Compliance mode, 獨立帳號")]
        MF["manifest.json<br/>SHA-256 + 前一日 manifest 雜湊<br/>（雜湊鏈）"]
        J2["每週驗證 job<br/>重算 PG 與 S3 雜湊、比對鏈"]
        AL[告警 / SIEM]
        PA["pgaudit → CloudWatch → S3<br/>（DBA 帶外操作）"]
    end

    OP --> WAC
    WAC -->|缺必填欄位 → 報錯，操作失敗| OP
    WAC --> BIZ
    BIZ --> T1 --> T2
    WAC --> EV --> T3
    T2 --> J1
    T3 --> J1
    J1 --> S3
    J1 --> MF --> S3
    S3 --> J2
    T2 --> J2
    T3 --> J2
    J2 -->|不一致| AL
    PG -.-> PA
```

| 層 | 回答 | 機制 | 寫入者 | 存放 |
|---|---|---|---|---|
| ① 紀錄層欄位 | 這一列誰建、誰最後改、第幾版 | `audit_stamp` BEFORE trigger 強制覆寫 | DB | 該表 |
| ② 資料異動軌跡 | 從哪個值改成哪個值、誰、為什麼 | `audit_changes` AFTER trigger | DB | `audit.record_changes` |
| ③ 事件軌跡 | 誰登入、誰**讀取**、誰被拒絕、Agent 呼叫了哪些工具、誰匯出 | 應用程式呼叫 `audit.log_event` | 應用程式 | `audit.events` |

三層以 `request_id`（一次 HTTP 請求）與 `trace_id`（OTel / Langfuse）串接；同一 transaction 內的 ②③ 另可用 `tx_id` 對應。

---

## 3. 稽核上下文規範

### 3.1 設定方式
所有 DB 寫入**只能**透過 `WithAuditContext`；它在 transaction 開頭執行 `SELECT audit.set_context($1::jsonb)`，以 `set_config(key, value, true)`（transaction 範圍）寫入下列 session 變數。`audit.set_context` 驗證必填欄位，缺少即 `RAISE EXCEPTION` → 該操作失敗（fail closed）。

### 3.2 變數字典

| session 變數 | 必填 | 格式 | 說明 | 範例 |
|---|---|---|---|---|
| `app.actor_id` | ✔ | `<actor_type>:<id>` | 實際操作主體 | `user:u_123`、`service:ingest`、`system:migration` |
| `app.actor_type` | ✔ | 列舉 | 見 §3.3 | `user` |
| `app.user_id` | user 時 ✔ | IdP `sub` | RLS 用（DESIGN §8、§9） | `u_123` |
| `app.tenant_id` | ✔ | text | RLS 與事件 | `t1` |
| `app.dept_ids` | user 時 ✔ | 逗號分隔 | RLS 用 | `sales,apac` |
| `app.channel` | ✔ | 列舉 | 見 §3.3 | `agent` |
| `app.agent_id` | agent 時 ✔ | text | ADK agent 名稱 | `doc_assistant` |
| `app.chat_id` | agent 時 ✔ | text | 對話 ID（= Langfuse session） | `c_789` |
| `app.tool` | agent 時 ✔ | text | `tools.yaml` 中的 name | `refund_order` |
| `app.request_id` | ✔ | UUIDv7 | BFF 產生，所有服務以 `X-Request-ID` 傳遞；非 HTTP 情境（batch）由 job 自行產生 | `0193b2f0-…` |
| `app.trace_id` | 建議 | 32 hex | OTel trace id | `4bf92f35…` |
| `app.client_ip` | user 時 ✔ | inet | ALB `X-Forwarded-For` 最後一跳 | `203.0.113.7` |
| `app.user_agent` | user 時建議 | text（≤ 512） | 截斷 | `Mozilla/5.0 …` |
| `app.reason` | 敏感操作 ✔ | text（≤ 1000） | 使用者輸入的理由 | `客訴退款 #4521` |
| `app.approval_id` | 高風險 ✔ | uuid | 確認紀錄 ID（nonce 對應） | |

### 3.3 列舉值

**`actor_type`**

| 值 | 意義 | `actor_id` 格式 |
|---|---|---|
| `user` | 已登入的人 | `user:<sub>` |
| `service` | 平台服務以自身身分操作（ingest、封存 job） | `service:<service_name>` |
| `system` | migration、CI 部署 | `system:migration`、`system:ci` |

**`channel`**

| 值 | 意義 | 典型來源服務 |
|---|---|---|
| `web` | 使用者在 React 直接操作（非 Agent，例如點擊引用下載） | bff |
| `api` | 使用者以 API / 自動化呼叫（P2 之後） | bff |
| `agent` | 透過 Agent 工具呼叫 | gateway |
| `sftp` | SFTP / WebDAV / SFTPGo WebClient | sftpgo → ingest |
| `batch` | 排程 job（封存、驗證、重跑 ingest） | 各 job |
| `admin` | 管理後台 | bff |

**`service`**：`bff` | `gateway` | `authz` | `ingest` | `sftpgo` | `idp` | `ci` | `archiver`

**`category`**：`auth` | `access` | `change` | `permission` | `admin` | `export` | `security` | `system`

**`outcome`**：`success` | `denied` | `failed`

---

## 4. ① 標準紀錄欄位

每張業務、權限、知識庫、對話表必備（DESIGN §12.2）：

| 欄位 | 型別 | 由誰寫 | 規則 |
|---|---|---|---|
| `created_at` | `timestamptz NOT NULL` | `audit_stamp` | INSERT 時 `clock_timestamp()`；UPDATE 時若被改動 → 還原為舊值 |
| `created_by` | `text NOT NULL` | `audit_stamp` | INSERT 時 = `app.actor_id`；UPDATE 時還原為舊值 |
| `updated_at` | `timestamptz NOT NULL` | `audit_stamp` | 每次 UPDATE 覆寫 |
| `updated_by` | `text NOT NULL` | `audit_stamp` | 每次 UPDATE = `app.actor_id` |
| `row_version` | `bigint NOT NULL` | `audit_stamp` | INSERT = 1；UPDATE = OLD + 1；API 以 `If-Match` 做樂觀鎖 |
| `deleted_at` / `deleted_by` | 可空 | 應用程式（透過 helper） | 僅「可復原刪除」的表；其他表實體刪除，內容保留於 ② |

應用程式傳入的值一律被 trigger 覆蓋，無法偽造。

---

## 5. ② 資料異動軌跡：`audit.record_changes`

### 5.1 欄位字典

| 欄位 | 型別 | 來源 | 格式 / 範例 | 遮罩 |
|---|---|---|---|---|
| `id` | bigint identity | DB | | |
| `occurred_at` | timestamptz | `clock_timestamp()` | UTC 微秒 | |
| `tx_id` | xid8 | `pg_current_xact_id()` | 同一 transaction 的多筆異動共用 | |
| `table_name` | text | trigger | `schema.table`，例 `authz.document_acl` | |
| `op` | text | trigger | `INSERT` / `UPDATE` / `DELETE` / `TRUNCATE` | |
| `row_pk` | jsonb | trigger（依 `audit.enable(pk=>…)`） | `{"doc_id":"…"}`、`{"subject_id":"u_1","role_id":"sales"}` | |
| `old_row` | jsonb | trigger | UPDATE / DELETE 時整列 | `redact` 欄位 → `"***"`；`kb.chunks.embedding` 排除、`content` 改存 `content_sha256` |
| `new_row` | jsonb | trigger | INSERT / UPDATE 時整列 | 同上 |
| `changed_cols` | text[] | trigger | UPDATE 時值有變的欄位（含被遮罩者） | |
| `actor_id` | text | `app.actor_id` | `user:u_123` | |
| `actor_type` | text | `app.actor_type` | | |
| `channel` | text | `app.channel` | | |
| `agent_id` | text | `app.agent_id` | | |
| `chat_id` | text | `app.chat_id` | | |
| `tool` | text | `app.tool` | | |
| `request_id` | uuid | `app.request_id` | | |
| `trace_id` | text | `app.trace_id` | | |
| `client_ip` | inet | `app.client_ip` | | |
| `user_agent` | text | `app.user_agent` | ≤ 512 字元 | |
| `reason` | text | `app.reason` | | |
| `approval_id` | uuid | `app.approval_id` | | |
| `db_user` | text | `current_user` | 可辨識 DBA 直接操作（配合 pgaudit） | |

索引：`(table_name, row_pk, occurred_at)`、`(actor_id, occurred_at)`、`(request_id)`。月 partition。

### 5.2 啟用規範
- migration 中每張表一行：`SELECT audit.enable('schema.table', pk => '{…}', redact => '{…}');`
- 建立 `audit_stamp`（BEFORE INSERT OR UPDATE）與 `audit_changes`（AFTER INSERT OR UPDATE OR DELETE；TRUNCATE 為 statement-level）。
- trigger function 為 `SECURITY DEFINER`、owner `audit_owner`。
- `redact` 清單由資料擁有者與資安共同決定，變更需 PR 審核；預設遮罩：卡號、密碼雜湊、身分證字號、銀行帳號。
- 特例：`kb.chunks` 排除 `embedding`，`content` 以 SHA-256 取代。

### 5.3 必須啟用的表（P0 / P1）

| 表 | pk | redact |
|---|---|---|
| `authz.subjects` | `{id}` | |
| `authz.roles` | `{id}` | |
| `authz.subject_roles` | `{subject_id,role_id}` | |
| `authz.role_permissions` | `{role_id,tool,action}` | |
| `authz.document_acl` | `{doc_id}` | |
| `kb.chunks` | `{id}` | `embedding` 排除、`content` 雜湊 |
| `kb.ingest_failures` | `{id}` | |
| `chat.*`（自建 session service） | 各表 pk | 訊息內容依分類決定 |
| `business.orders` 等業務表 | 各表 pk | 依業務（例 `card_number`） |

---

## 6. ③ 事件軌跡：`audit.events`

### 6.1 欄位字典

| 欄位 | 型別 | 必填 | 來源 | 格式 / 範例 | 遮罩 |
|---|---|---|---|---|---|
| `id` | bigint identity | | DB | | |
| `event_id` | uuid | ✔ | 應用程式（UUIDv7） | 重送時冪等鍵 | |
| `occurred_at` | timestamptz | ✔ | 應用程式 | 事件實際發生時間（UTC 微秒） | |
| `recorded_at` | timestamptz | | DB | 寫入時間；與 `occurred_at` 差距 > 5 分鐘需告警（時鐘或延遲問題） | |
| `actor_id` | text | ✔ | 上下文 | `user:u_123` | |
| `actor_type` | text | ✔ | 上下文 | | |
| `actor_name` | text | | `authz.subjects` / IdP | 當下顯示名稱快照 | |
| `tenant_id` | text | ✔ | 上下文 | | |
| `actor_roles` | text[] | user 時 ✔ | `authz.subject_roles` 即時查詢 | 當下角色快照 | |
| `actor_depts` | text[] | user 時 ✔ | `authz.subjects.dept_ids` | | |
| `auth_method` | text | auth 類 ✔ | bff / sftpgo | `oidc` / `sftp_key` / `sftp_password` / `service_token` / `mtls` | |
| `session_ref` | text | user 時 ✔ | SHA-256(session id) | 64 hex；不存原值 | 單向雜湊 |
| `channel` | text | ✔ | 上下文 | | |
| `agent_id` | text | agent 時 ✔ | 上下文 | | |
| `chat_id` | text | agent 時 ✔ | 上下文 | | |
| `tool` | text | 工具事件 ✔ | 上下文 | | |
| `model_alias` | text | LLM 相關 | bff | `agent-default` | |
| `category` | text | ✔ | 事件目錄 | | |
| `action` | text | ✔ | 事件目錄 | `<資源>.<動作>` | |
| `resource_type` | text | 資源事件 ✔ | | `document` / `order` / `role` / `subject` / `tool` / `chat` / `audit` | |
| `resource_ids` | text[] | 資源事件 ✔ | | 讀取類為**實際回傳**的 id；上限 1000 筆，超過只存前 1000 + `details.resource_count` | |
| `outcome` | text | ✔ | | `success` / `denied` / `failed` | |
| `reason_code` | text | denied/failed ✔ | 見 §6.3 | `authz.no_permission` | |
| `decision_basis` | jsonb | success/denied 的授權事件 ✔ | authz | `{"role":"sales_rep","perm":"search_docs:read"}`、`{"policy":"chunks_read"}` | |
| `approval_id` | uuid | 高風險 ✔ | nonce 對應 | | |
| `justification` | text | 敏感操作 ✔ | 使用者輸入 | ≤ 1000 | |
| `client_ip` | inet | user 時 ✔ | | | |
| `user_agent` | text | | | ≤ 512 | |
| `service` | text | ✔ | 寫入服務 | | |
| `service_version` | text | ✔ | build 注入 | git sha | |
| `request_id` | uuid | HTTP 情境 ✔ | | | |
| `trace_id` | text | 建議 | | | |
| `details` | jsonb | 依事件 | 見事件目錄 | ≤ 16KB | 工具參數依 `tools.yaml` 的 `redact` 遮罩；絕不含 token、cookie、presigned URL、對話全文 |

月 partition；`UNIQUE (event_id, occurred_at)`。建議索引：`(actor_id, occurred_at)`、`(action, occurred_at)`、`(request_id)`、`(resource_type, resource_ids) GIN`、`(outcome, occurred_at) WHERE outcome <> 'success'`。

### 6.2 寫入規則
- 寫入類操作（`change`、`permission` 的變更、`admin`）：與業務異動**同一 transaction**；稽核失敗＝操作 rollback。
- 讀取類、拒絕類、安全類：獨立 insert，但仍同步（回應前完成）；失敗則該請求回錯誤。
- 由 IdP / SFTPGo 匯入的事件：由 bff / ingest 以 `service` 身分寫入，`actor_id` 仍為原使用者；`event_id` 取自來源事件 id 的 UUIDv5 以確保冪等。
- 對話內容不寫入；以 `chat_id` + `trace_id` 連到 `chat` schema 與 Langfuse。

### 6.3 `reason_code` 字典

| code | 意義 | 典型 action |
|---|---|---|
| `authz.no_permission` | 角色沒有該工具 / 動作 | `tool.invoke` denied |
| `authz.subject_disabled` | 主體被停權 | 任何 |
| `authz.subject_unknown` | `sub` 不在 `authz.subjects` | 任何 |
| `authz.tenant_mismatch` | 跨租戶 | `document.read` |
| `authz.resource_denied` | `/check` 不允許該資源 | `document.download_url` |
| `authz.service_unavailable` | 授權服務不可用（fail closed） | 任何 |
| `auth.invalid_credentials` | IdP 登入失敗 | `login.failure` |
| `auth.mfa_failed` | | `login.failure` |
| `auth.token_expired` / `auth.token_invalid` | JWT 驗證失敗 | `security.jwt_invalid` |
| `auth.session_expired` | | `session.expire` |
| `input.schema_invalid` | 參數不符 JSON Schema | `tool.invoke` failed |
| `input.identity_field` | 參數含身分欄位 | `security.identity_injection` |
| `confirm.required` | 高風險需確認（非錯誤） | `tool.invoke` → outcome `denied`? 否：見 §7 `tool.confirm_required` |
| `confirm.nonce_mismatch` / `confirm.nonce_replay` / `confirm.nonce_expired` | | `security.nonce_*` |
| `rate.limited` | | `security.rate_limited` |
| `authz.deny_flood` | 同一 `actor_id + tool` 每分鐘 deny 超過 20 次：每筆 deny 仍各自記錄（法定紀錄），另寫一筆聚合事件 `security.deny_flood`（`details` 含次數、窗口）並告警、觸發 rate limit | `security.deny_flood` |
| `rls.context_missing` | `current_setting` 未設 | `security.rls_error` |
| `audit.context_missing` | `audit.set_context` 必填缺少 | `security.audit_context_missing` |
| `audit.write_failed` | 稽核寫入失敗導致操作失敗 | 任何 |
| `upstream.llm_unavailable` | LiteLLM / 供應商錯誤 | `llm.call` failed |
| `upstream.storage_error` | S3 / PG 錯誤 | 任何 |
| `ingest.parse_failed` / `ingest.hmac_invalid` / `ingest.replay` | | `document.ingest`、`security.webhook_*` |
| `archive.failed` / `archive.hash_mismatch` | | `audit.archive`、`audit.verify` |

---

## 7. 事件目錄

命名規則 `<資源>.<動作>`；每個事件的 `details` 以 jsonb 鍵列出；「必填」指除 §6.1 全域必填之外的額外必填欄位。告警欄依 `docs/04-security.md` §4.8。

### 7.1 auth

| action | 觸發點 / 服務 | 必填 | details | outcome | reason_code | 告警 |
|---|---|---|---|---|---|---|
| `login.success` | IdP 事件 → bff | `auth_method`, `session_ref`, `client_ip` | `{idp_event_id, mfa:boolean, idp}` | success | | |
| `login.failure` | IdP 事件 → bff | `auth_method`, `client_ip`；`actor_id` 可為 `user:unknown:<hash(username)>` | `{idp_event_id, attempted_user_hash}` | denied | `auth.invalid_credentials` / `auth.mfa_failed` | 同來源 10 分鐘 ≥ 10 次 |
| `login.mfa_challenge` | IdP → bff | | `{method}` | success / denied | `auth.mfa_failed` | |
| `logout` | bff | `session_ref` | `{initiated_by: user\|admin\|system}` | success | | |
| `session.create` | bff（OIDC 完成） | `session_ref` | `{expires_at, idp_sid_hash}` | success | | |
| `session.refresh` | bff | `session_ref` | `{old_exp, new_exp}` | success / failed | `auth.token_expired` | |
| `session.expire` | bff | `session_ref` | `{reason: idle\|absolute\|revoked}` | success | | |
| `session.revoke` | bff（admin 強制登出） | `session_ref`, `justification` | `{target_actor_id}` | success | | 每次通知 |
| `sftp.login` | sftpgo → ingest | `auth_method`, `client_ip` | `{sftpgo_event_id, protocol}` | success / denied | `auth.invalid_credentials` | 失敗 ≥ 10 次 |

### 7.2 access

| action | 觸發點 / 服務 | 必填 | details | outcome | reason_code | 告警 |
|---|---|---|---|---|---|---|
| `tool.invoke` | gateway（每次工具呼叫，讀取類） | `tool`, `agent_id`, `chat_id`, `resource_type`, `resource_ids`, `decision_basis` | `{args (redacted), result_count, result_bytes, truncated:boolean, duration_ms, dlp:{masked,withheld}（P17，有動作才出現）}` | success / denied / failed | 見 §6.3 | denied 累計 |
| `document.search` | gateway（`search_docs`） | 同上；`resource_ids` = 回傳的 doc_id | `{query_sha256, top_k, returned, iterative_scan:boolean}` | success / failed | | |
| `document.read` | gateway（工具回傳 chunk 內容） | `resource_ids` | `{chunk_ids, bytes}` | success | | |
| `document.download_url` | gateway（presigned URL 簽發） | `resource_ids`（單一 doc_id）, `decision_basis` | `{s3_key, ttl_seconds:60, check_result}`；**不含 URL** | success / denied | `authz.resource_denied` | |
| `record.read` | gateway（業務 PG 讀取工具） | `resource_type`, `resource_ids` | `{table, row_count, query_name}` | success / failed | | |
| `chat.read` | bff（開啟歷史對話） | `chat_id` | `{message_count}` | success / denied | `authz.no_permission` | |
| `file.upload` | sftpgo → ingest | `resource_type:document`, `resource_ids` | `{path, size, etag, protocol, sftpgo_event_id}` | success / failed | | |
| `file.download` | sftpgo → ingest | `resource_ids` | `{path, size, protocol}` | success / denied | | |
| `file.delete` | sftpgo → ingest | `resource_ids` | `{path, protocol}` | success | | |
| `file.rename` | sftpgo → ingest | `resource_ids` | `{old_path, new_path, acl_reevaluated:boolean}` | success | | |
| `file.list` | sftpgo → ingest（可選、可抽樣） | | `{path}` | success | | |
| `trace.view` | Langfuse（若可取得 audit log，匯入）；否則由反向代理記錄 | `resource_type:trace`, `resource_ids` | `{project}` | success | | 非上班時間 |

### 7.3 change

| action | 觸發點 / 服務 | 必填 | details | outcome | reason_code | 告警 |
|---|---|---|---|---|---|---|
| `tool.confirm_required` | gateway（high-risk 第一次呼叫） | `tool`, `agent_id`, `chat_id` | `{args_sha256, nonce_expires_at}`；`approval_id` 於此產生 | success | | |
| `tool.confirm` | bff/gateway（使用者按確認） | `approval_id`, `justification`（若 UI 要求）, `client_ip` | `{args_sha256, confirmed_via: web}` | success / denied | `confirm.nonce_*` | denied 每次 |
| `tool.execute_write` | gateway（寫入類工具執行，與業務異動同 transaction） | `tool`, `approval_id`（high-risk）, `resource_type`, `resource_ids` | `{args (redacted), affected_rows, duration_ms}` | success / failed | | |
| `order.refund`（範例業務動作） | gateway（`refund_order`） | 同上 + `justification` | `{order_id, amount, currency}` | success / failed | | 金額 > 閾值 |
| `document.ingest` | ingest | `resource_ids` | `{s3_key, etag, chunks, parser, duration_ms, acl_default:{depts,users}}` | success / failed | `ingest.parse_failed` | 失敗率 |
| `document.reingest` | 管理後台 → ingest | `resource_ids`, `justification` | `{failure_id}` | success / failed | | |
| `document.delete` | ingest（SFTPGo delete → cascade） | `resource_ids` | `{s3_key, chunks_removed}` | success | | |
| `chat.create` / `chat.delete` | bff | `chat_id` | `{agent_id}` / `{message_count, reason}` | success | | |
| `feedback.submit` | bff（讚／倒讚） | `chat_id`, `trace_id` | `{score, comment_present:boolean}` | success | | |

### 7.4 permission

| action | 觸發點 / 服務 | 必填 | details | outcome | reason_code | 告警 |
|---|---|---|---|---|---|---|
| `permission.denied` | authz / gateway（每一次 deny） | `tool` 或 `resource_type`, `decision_basis`（評估的規則） | `{requested: {tool, action} \| {resource_ids}, roles_at_time}` | denied | `authz.*` | 同人 10 分鐘 ≥ 30 |
| `tools.list` | authz（`/tools/allowed`） | | `{tools, cache_hit:boolean}` | success | | |
| `subject.create` / `subject.update` | 管理後台 / SCIM → authz | `resource_type:subject`, `resource_ids`, `justification` | `{changed: [field]}`（值在 ②） | success | | |
| `subject.disable` / `subject.enable` | 管理後台 → authz | 同上 | `{reason}` | success | | 每次通知 |
| `subject_role.grant` / `subject_role.revoke` | 管理後台 → authz | `resource_ids`=`[subject_id]`, `justification` | `{role_id}` | success | | 每次通知資安 |
| `role.create` / `role.update` / `role.delete` | 管理後台 → authz | `resource_type:role` | `{role_id}` | success | | |
| `role_permission.grant` / `role_permission.revoke` | 管理後台 → authz | `resource_type:role`, `justification` | `{role_id, tool, action}` | success | | 每次通知資安 |
| `acl.update` | 管理後台 → authz | `resource_type:document`, `resource_ids`, `justification` | `{allow_depts_before, allow_depts_after, allow_users_before, allow_users_after}` | success | | |
| `acl.default_applied` | ingest（首次建立 ACL） | `resource_ids` | `{path, allow_depts, allow_users}` | success | | |
| `cache.invalidate` | authz（權限變更後 `DEL`） | | `{keys}` | success / failed | | failed |

### 7.5 admin

| action | 觸發點 / 服務 | 必填 | details | outcome | reason_code | 告警 |
|---|---|---|---|---|---|---|
| `admin.login` | bff（進入管理後台） | | `{}` | success / denied | `authz.no_permission` | denied |
| `admin.view` | bff（開啟任一管理頁） | `resource_type` | `{page, filters}` | success | | |
| `tools.registry.deploy` | CI | `actor_id=system:ci` | `{git_sha, added[], removed[], changed[]}` | success | | 每次通知 |
| `agent.config.deploy` | CI | | `{agent_id, git_sha, instruction_sha256, tool_allowlist}` | success | | 每次通知 |
| `llm.routing.deploy` | CI（LiteLLM config） | | `{git_sha, aliases:{alias: model}}` | success | | 每次通知 |
| `ingest_failure.retry` | 管理後台 | `justification` | `{failure_id}` | success | | |
| `subject.erase` | 管理後台（個資刪除請求） | `resource_ids`, `justification`, `approval_id`（法務核准） | `{scopes: [chat, trace, business], ticket}` | success / failed | | 每次通知 |
| `admin.break_glass` | 人工（DBA master 帳號使用） | `justification`, `approval_id` | `{ticket, expected_duration}` | success | | 每次通知 + 事後審查 |

### 7.6 export

| action | 觸發點 / 服務 | 必填 | details | outcome | reason_code | 告警 |
|---|---|---|---|---|---|---|
| `audit.query` | bff（auditor 查詢） | `resource_type:audit` | `{query_type, filters, row_count}` | success / denied | `authz.no_permission` | |
| `audit.view_raw` | bff（查看遮罩前原值） | `approval_id`（第二人）, `justification` | `{record_change_ids}` | success / denied | | 每次通知；非上班時間 |
| `audit.approve_raw` | bff（第二人核准） | `justification` | `{request_actor_id, record_change_ids, decision}` | success | | |
| `audit.export` | bff | `justification` | `{format, filters, row_count, file_sha256, watermark_id}` | success | | 每次通知 |
| `report.export` | bff（業務報表） | `resource_type`, `justification` | `{report, filters, row_count, file_sha256}` | success | | |
| `chat.export` | bff | `chat_id` | `{format, message_count}` | success | | |

### 7.7 security

| action | 觸發點 / 服務 | 必填 | details | outcome | reason_code | 告警 |
|---|---|---|---|---|---|---|
| `security.jwt_invalid` | gateway / authz | `client_ip`；`actor_id` 可為 `user:unknown` | `{error_class, kid, caller_service}` | denied | `auth.token_invalid` / `auth.token_expired` | 同來源 5 分鐘 ≥ 20 |
| `security.identity_injection` | gateway（參數含身分欄位）/ CI（tools.yaml） | `tool` | `{field_names}` | denied | `input.identity_field` | 每次 |
| `security.schema_invalid` | gateway | `tool` | `{errors[]}` | denied | `input.schema_invalid` | 高頻 |
| `security.nonce_mismatch` | gateway | `approval_id` | `{expected_sha256_prefix, got_sha256_prefix}` | denied | `confirm.nonce_mismatch` | 每次 |
| `security.nonce_replay` | gateway | `approval_id` | `{}` | denied | `confirm.nonce_replay` | 每次 |
| `security.nonce_expired` | gateway | `approval_id` | `{}` | denied | `confirm.nonce_expired` | |
| `security.rate_limited` | gateway / bff | `tool`（若有） | `{limit, window, count}` | denied | `rate.limited` | 同人 1 小時 ≥ 10 |
| `security.rls_error` | gateway | | `{sqlstate, query_name}` | failed | `rls.context_missing` | 每次（程式繞過 helper） |
| `security.audit_context_missing` | 任一服務 | | `{missing_fields}` | failed | `audit.context_missing` | 每次 |
| `security.webhook_hmac_invalid` | ingest | `client_ip` | `{}` | denied | `ingest.hmac_invalid` | 每次 |
| `security.webhook_replay` | ingest | | `{event_ts}` | denied | `ingest.replay` | 每次 |
| `security.csrf_rejected` | bff | `client_ip` | `{origin}` | denied | | 高頻 |
| `security.tool_loop_limit` | bff（20 次上限） | `agent_id`, `chat_id` | `{count}` | failed | | |
| `security.result_truncated` | gateway（> 50KB） | `tool` | `{bytes, limit}` | success | | |

### 7.8 system

| action | 觸發點 / 服務 | 必填 | details | outcome | reason_code | 告警 |
|---|---|---|---|---|---|---|
| `service.start` / `service.stop` | 各服務 | `actor_id=service:<name>` | `{version, config_sha256}` | success | | 異常重啟頻率 |
| `config.change` | 各服務（runtime 設定變更） | | `{key, old_sha256, new_sha256}` | success | | |
| `migration.apply` | CI / migrate | `actor_id=system:migration` | `{version, direction, checksum}` | success / failed | | failed |
| `llm.call` | bff / gateway / ingest（可抽樣或彙總；完整記錄在 Langfuse）。**跨供應商 fallback 的每次決定必寫**（P18，bff；`model_alias` = 邊界外別名） | `model_alias` | `{tokens_in, tokens_out, cost, latency_ms, fallback:boolean, external:boolean, data_class}` | success / failed / denied（外送被擋） | `upstream.llm_unavailable`、`llm.external_tenant_not_allowed`、`llm.external_classification` | fallback 率 |
| `audit.archive` | archiver（每日） | `actor_id=service:archiver` | `{date, partition, files[], rows, sha256, manifest_sha256, prev_manifest_sha256}` | success / failed | `archive.failed` | failed 嚴重 |
| `audit.verify` | archiver（每週） | | `{range, checked_days, mismatches[]}` | success / failed | `archive.hash_mismatch` | failed 嚴重 |
| `audit.partition.create` / `audit.partition.detach` | archiver / migration | | `{partition, archived_manifest}` | success / failed | | detach 未封存 → 阻擋 |
| `authz.degraded` | authz（Valkey 不可用改直查 PG） | | `{component}` | success | | 持續 > 5 分鐘 |
| `audit.write_failed` | 任一服務（稽核寫入失敗導致操作失敗） | | `{target_action, error_class}` | failed | `audit.write_failed` | 每次 |

事件總數：auth 9、access 12、change 10、permission 12、admin 8、export 6、security 14、system 10 → **81**。

---

## 8. 不可竄改與保存

### 8.1 權限模型

| 角色 | `audit.*` 權限 |
|---|---|
| `audit_owner` | schema owner；trigger / 函式 owner；無人持有密碼（僅 migration 透過 break-glass） |
| 應用角色（`agent_gateway`、`authz_svc`、`ingest_svc`、`bff_svc`） | 無直接 DML；只能 `EXECUTE audit.set_context`、`audit.log_event`（SECURITY DEFINER）；trigger 以 definer 身分寫入 |
| `auditor` | `SELECT`（透過管理後台，查詢本身記錄） |
| `archiver` | `SELECT`、`ALTER TABLE … DETACH PARTITION`（僅限已確認封存） |
| 任何角色 | 無 `UPDATE` / `DELETE` / `TRUNCATE`；`REVOKE ALL ... FROM PUBLIC` |

RDS master 帳號的操作由 pgaudit 記錄（`pgaudit.log = 'ddl, role, write'`，另對 `audit` schema 設 object-level 記錄 `read`）。

### 8.2 每日封存 job（archiver）

```mermaid
sequenceDiagram
    participant CR as EventBridge (02:00 UTC)
    participant AR as archiver
    participant PG as 平台 PG (audit)
    participant S3 as S3 稽核帳號 (Object Lock)
    CR->>AR: 觸發 date = 昨天
    AR->>PG: SELECT ... WHERE occurred_at in [date, date+1) ORDER BY id（events 與 record_changes）
    AR->>AR: 串流寫成 jsonl.gz，計算 SHA-256、筆數、id 範圍
    AR->>S3: GetObject manifest/{date-1}.json → prev_manifest_sha256
    AR->>S3: PutObject data/events/{date}.jsonl.gz（Object Lock retain until = date + 7y）
    AR->>S3: PutObject data/record_changes/{date}.jsonl.gz
    AR->>S3: PutObject manifest/{date}.json（同樣 Object Lock）
    AR->>PG: 寫入 audit.events：audit.archive success（含 manifest_sha256）
    AR-->>CR: 任一步失敗 → audit.archive failed + 告警，次日重跑；不得 detach partition
```

manifest 格式：

```json
{
  "schema_version": 1,
  "date": "2026-11-24",
  "generated_at": "2026-11-25T02:03:11.482Z",
  "archiver_version": "a1b2c3d",
  "files": [
    {
      "path": "data/events/2026-11-24.jsonl.gz",
      "table": "audit.events",
      "rows": 184233,
      "id_min": 90211003,
      "id_max": 90395235,
      "sha256": "3f8e…",
      "bytes": 51233120
    },
    {
      "path": "data/record_changes/2026-11-24.jsonl.gz",
      "table": "audit.record_changes",
      "rows": 42110,
      "id_min": 5520011,
      "id_max": 5562120,
      "sha256": "9ac1…",
      "bytes": 20012233
    }
  ],
  "prev_manifest": { "date": "2026-11-23", "sha256": "77d0…" },
  "manifest_sha256": "<本檔案除此欄位外之正規化 JSON 的 SHA-256>"
}
```

- 雜湊鏈：`manifest_sha256(d) = SHA256(canonical(manifest(d) without manifest_sha256))`，且 `manifest(d).prev_manifest.sha256 = manifest_sha256(d-1)`。
- 可選強化：以 RFC 3161 時間戳服務對 `manifest_sha256` 取得時間戳並一併存放。
- 匯出口徑：以 `occurred_at` 分日；`recorded_at` 落後跨日的紀錄會出現在次日補檔 `data/events/{date}.late.jsonl.gz`，manifest 一併列出。

### 8.3 每週驗證 job
1. 對過去 8 天（含重疊）每一天：從 S3 讀 manifest，驗證 `manifest_sha256` 與 `prev_manifest` 鏈結。
2. 下載資料檔，重算 SHA-256 與 manifest 比對。
3. 對仍在 PG 的日期：重新匯出並比對 SHA-256（確認 PG 未被竄改）。
4. 任一不符 → `audit.verify failed` + 嚴重告警 + 凍結 partition detach。
5. 每季：對隨機抽樣的 10 個歷史日期全量驗證。

### 8.4 partition 生命週期

| 階段 | 動作 | 條件 |
|---|---|---|
| 建立 | 月初前 7 天預建下月 partition（`audit.partition.create`） | 自動 |
| 熱資料 | 可查詢 | ≤ 13 個月 |
| detach | `DETACH PARTITION CONCURRENTLY` → 保留為獨立表 30 天 → drop | 該月所有日期的 `audit.archive` 皆 success **且**最近一次 `audit.verify` 涵蓋該月且 success |
| 冷資料 | S3 Object Lock Compliance，retain 7 年（可調） | 到期由 lifecycle 刪除 |

### 8.5 時間
所有節點 AWS Time Sync；DB `timestamptz` UTC；`occurred_at` 由應用程式取自單調時鐘校正後的系統時間；`recorded_at - occurred_at > 5 分鐘` 告警。UI 顯示 Asia/Taipei 並標示時區。

---

## 9. 稽核資料存取程序

### 9.1 角色
- `auditor`：IdP 群組 → `authz.roles` 中的 `auditor`；可查詢遮罩後資料、匯出。
- `auditor_approver`：第二人核准者（不得與請求者同一人）。
- `platform_admin` **不**具稽核查詢權（職責分離）。

### 9.2 查詢
- 僅透過管理後台的稽核頁；後端以 `auditor` DB 角色執行。
- 每次查詢寫入 `audit.query`（含 `query_type`、`filters`、`row_count`）。
- 預設遮罩：`old_row` / `new_row` 中 `redact` 欄位、`details` 中的個資欄位。

### 9.3 雙人控管（查看原值）

```mermaid
sequenceDiagram
    actor A as auditor
    participant UI as 管理後台 (bff)
    actor B as auditor_approver
    participant DB as audit
    A->>UI: 請求查看 record_change #123 原值 + 理由
    UI->>DB: audit.events: audit.view_raw (outcome=denied, reason_code=approval.pending, approval_id=new)
    UI-->>B: 通知待核准（含請求者、紀錄、理由）
    B->>UI: 核准 / 駁回 + 理由
    UI->>DB: audit.events: audit.approve_raw (decision)
    alt 核准（且 B ≠ A，且 4 小時內）
        A->>UI: 開啟原值（approval_id）
        UI->>DB: SELECT 原值（SECURITY DEFINER 函式驗證 approval 有效且未使用）
        UI->>DB: audit.events: audit.view_raw (outcome=success, approval_id)
        UI-->>A: 顯示原值（畫面浮水印：姓名、時間、approval_id）
    else 駁回 / 逾時
        UI-->>A: 拒絕
    end
```

### 9.4 匯出
- 僅 CSV / JSONL；檔名含 `watermark_id`；檔尾附匯出人、時間、filters、`file_sha256`。
- 匯出事件 `audit.export` 含 `file_sha256`；匯出檔本身視為機密資料。
- 原值匯出需另一次雙人核准。

### 9.5 個資刪除請求與保存義務
1. 法務確認請求適用範圍。
2. 刪除 `chat`、Langfuse trace、業務資料中的個資（依業務規則）。
3. `audit.events` 與 `audit.record_changes` 中已存在的紀錄**不刪除、不修改**（法定保存義務；Object Lock 亦不允許）。
4. 事後查詢時，該主體的 `actor_name` 等顯示欄位可由 UI 層以「已刪除使用者」呈現（不改資料）。
5. 整個流程寫入 `subject.erase`，附法務 ticket 與 `approval_id`。
6. 保存期限屆滿後由 lifecycle 一併銷毀。

---

## 10. 法規對應矩陣

| 要求 | 條文 / 控制點 | 對應控制 | 證據位置 | 負責 |
|---|---|---|---|---|
| 個資法施行細則 §12 ①–⑪ 安全維護事項之「使用紀錄、軌跡資料及證據保存」 | 細則 §12 第 2 項第 9 款 | ②③ 全部事件、`access` 類記錄讀取、保存 7 年 | `audit.*`、S3 稽核帳號、manifest | 法遵 / 平台工程 |
| 個資法 §27 安全維護措施 | | 存取控制（RLS）、稽核、加密 | DESIGN §8、§9、§12；`docs/04-security.md` | 資安 |
| 個資法 §11 當事人刪除請求 vs 法定保存 | | §9.5 流程 | `subject.erase` 事件 | 法務 |
| ISO/IEC 27001:2022 A.8.15 Logging | 事件記錄內容、保護、保存 | §6、§7、§8.1 | `audit.events`、pgaudit | 資安 |
| A.8.16 Monitoring activities | 異常偵測與告警 | §7 告警欄、`docs/04-security.md` §4.8 | CloudWatch / SIEM 規則 | SOC / 資安 |
| A.8.17 Clock synchronization | | §8.5 | Time Sync 設定、`recorded_at` 告警 | 平台工程 |
| A.5.15 Access control / A.5.18 Access rights | 權限授予與撤銷可追溯 | 權限表進 ②、`permission` 類事件 | `record_changes`（`authz.*`）、`subject_role.*` | 資安 / 資料擁有者 |
| A.8.3 Information access restriction | 存取限制與拒絕記錄 | RLS、`permission.denied` | 越權矩陣測試報告、事件 | 資安 |
| A.5.33 Protection of records | 記錄不可竄改、保存 | §8 | Object Lock 設定、`audit.verify` | 平台工程 |
| A.8.10 Information deletion | 可控刪除 | §9.5、資料分類表 | 事件 | 法務 |
| A.5.3 Segregation of duties | | `auditor` ≠ `platform_admin`；雙人控管 | 角色設定、`audit.approve_raw` | 資安 |
| SOC 2 CC6.1 邏輯存取 | | RLS、authz、`permission.denied` | 同上 | 資安 |
| SOC 2 CC6.2 / CC6.3 存取授權與移除 | | `subject_role.*`、`subject.disable`、即時生效測試 | 事件 + 測試報告 | 資安 |
| SOC 2 CC7.2 異常監控 | | 告警規則 | SIEM | SOC |
| SOC 2 CC7.3 / CC7.4 事件回應 | | 告警 → 事件處理流程（另文件） | 事件單 | SOC |
| SOC 2 CC8.1 變更管理 | | `tools.registry.deploy`、`llm.routing.deploy`、`migration.apply` | 事件 + Git | 平台工程 |
| SOC 2 A1.2（可用性）備份與恢復 | | RDS 備份、封存 | 備份設定 | 平台工程 |
| 金融業（若適用）：金管會電子銀行業務安全控管作業基準、個資安全維護計畫 | 保存年限 ≥ 5 年、交易軌跡 | 7 年保存、`order.refund` 等含 `approval_id`、`client_ip` | 事件 | 法遵 |
| 醫療（若適用）：醫療機構電子病歷製作及管理辦法 | 存取紀錄、不可否認 | 同上 + RFC 3161 時間戳（選配） | manifest 時間戳 | 法遵 |

---

## 11. 稽核報表範例 SQL

以 `auditor` 角色執行；時間參數皆為 `timestamptz`。

### 11.1 某使用者某期間的所有行為
```sql
SELECT occurred_at, channel, category, action, tool, resource_type,
       cardinality(resource_ids) AS n_resources, outcome, reason_code, client_ip, request_id
  FROM audit.events
 WHERE actor_id = 'user:u_123'
   AND occurred_at >= $1 AND occurred_at < $2
 ORDER BY occurred_at;
```

### 11.2 某文件被誰讀過（含搜尋命中、內容讀取、下載）
```sql
SELECT occurred_at, actor_id, actor_name, actor_depts, channel, agent_id, action, decision_basis
  FROM audit.events
 WHERE resource_type = 'document'
   AND resource_ids @> ARRAY[$1::text]
   AND action IN ('document.search','document.read','document.download_url','file.download')
   AND outcome = 'success'
 ORDER BY occurred_at DESC;
```

### 11.3 以 request_id 完整還原一次操作
```sql
-- 事件
SELECT 'event' AS kind, occurred_at, service, action, outcome, reason_code, approval_id, details
  FROM audit.events WHERE request_id = $1
UNION ALL
-- 資料異動
SELECT 'change', occurred_at, table_name, op, NULL, NULL, approval_id,
       jsonb_build_object('pk', row_pk, 'changed', changed_cols, 'old', old_row, 'new', new_row)
  FROM audit.record_changes WHERE request_id = $1
 ORDER BY occurred_at;
-- 再以 trace_id 到 Langfuse 查看 LLM 輸入輸出
```

### 11.4 權限變更歷史（某使用者為何能看到某文件）
```sql
-- 角色指派歷史
SELECT occurred_at, op, new_row->>'role_id' AS role_id, actor_id, reason, approval_id
  FROM audit.record_changes
 WHERE table_name = 'authz.subject_roles'
   AND row_pk->>'subject_id' = $1
 ORDER BY occurred_at;

-- 部門異動
SELECT occurred_at, old_row->'dept_ids' AS before, new_row->'dept_ids' AS after, actor_id, reason
  FROM audit.record_changes
 WHERE table_name = 'authz.subjects' AND row_pk->>'id' = $1 AND 'dept_ids' = ANY(changed_cols)
 ORDER BY occurred_at;

-- 文件 ACL 在某時點的值
SELECT new_row->'allow_depts' AS allow_depts, new_row->'allow_users' AS allow_users, occurred_at, actor_id
  FROM audit.record_changes
 WHERE table_name = 'authz.document_acl' AND row_pk->>'doc_id' = $2
   AND occurred_at <= $3
 ORDER BY occurred_at DESC LIMIT 1;
```

### 11.5 拒絕統計
```sql
SELECT date_trunc('day', occurred_at) AS day, reason_code, tool, count(*) AS denials,
       count(DISTINCT actor_id) AS actors
  FROM audit.events
 WHERE outcome = 'denied' AND occurred_at >= now() - interval '30 days'
 GROUP BY 1, 2, 3
 ORDER BY 1 DESC, denials DESC;

-- 單一使用者高頻拒絕
SELECT actor_id, count(*) FROM audit.events
 WHERE outcome = 'denied' AND occurred_at >= now() - interval '10 minutes'
 GROUP BY actor_id HAVING count(*) >= 30;
```

### 11.6 高風險操作與其核准
```sql
SELECT e.occurred_at, e.actor_id, e.tool, e.details->>'amount' AS amount, e.justification,
       c.occurred_at AS confirmed_at, c.client_ip AS confirmed_from
  FROM audit.events e
  JOIN audit.events c ON c.approval_id = e.approval_id AND c.action = 'tool.confirm' AND c.outcome = 'success'
 WHERE e.action = 'tool.execute_write' AND e.approval_id IS NOT NULL
   AND e.occurred_at >= $1
 ORDER BY e.occurred_at DESC;
```

### 11.7 稽核資料本身的存取
```sql
SELECT occurred_at, actor_id, action, outcome, approval_id, details->>'query_type' AS q, details->>'row_count' AS rows
  FROM audit.events
 WHERE category = 'export' AND occurred_at >= $1
 ORDER BY occurred_at DESC;
```

---

## 12. 驗收清單

### 12.1 CI（每次 migration 後自動執行）
- [ ] DESIGN §12.9 SQL：`authz`、`kb`、`chat`、`business` 中每張 BASE TABLE 皆有 5 個標準欄位與 `audit_changes` trigger；白名單表需有資安核可紀錄。
- [ ] 每張啟用的表同時有 `audit_stamp` trigger。
- [ ] `audit.*` 對 PUBLIC 與所有應用角色無 `UPDATE/DELETE/TRUNCATE`。
- [ ] 所有應用 DB 角色 `NOSUPERUSER NOBYPASSRLS`（`ingest_svc` 例外需列白名單）。
- [ ] 事件目錄 §7 的每個 `action` 在程式碼中有對應常數；程式碼中出現但目錄沒有的 action → 失敗。
- [ ] `tools.yaml` 每個 `risk: high` 工具在測試中有 `tool.confirm_required` → `tool.confirm` → `tool.execute_write` 事件序列。

### 12.2 整合測試
- [ ] 無稽核上下文寫入 → 失敗。
- [ ] 缺任一必填上下文欄位 → `audit.set_context` 報錯。
- [ ] 應用程式填寫 `created_by` / `created_at` → 被覆蓋；UPDATE 嘗試改 `created_*` → 還原。
- [ ] `row_version` 每次 UPDATE +1；`If-Match` 不符 → 409。
- [ ] `redact` 欄位在 `old_row` / `new_row` 為 `"***"`，`changed_cols` 仍列出。
- [ ] `kb.chunks` 異動不含 `embedding`，`content` 為 sha256。
- [ ] 一次 Agent 退款：以 `request_id` 查到 `tool.confirm_required`、`tool.confirm`、`tool.execute_write`、`orders` 前後值、`approval_id` 一致、`trace_id` 可在 Langfuse 開啟。
- [ ] 每次 `permission.denied` 含 `decision_basis` 與 `actor_roles` 快照。
- [ ] `document.download_url` 的 `details` 不含 URL；應用 log 與 trace 亦無。
- [ ] 稽核寫入失敗（模擬 `audit.events` 不可寫）→ 業務操作 rollback、回錯誤。
- [ ] 封存 job：產生檔案與 manifest，`prev_manifest` 鏈結正確；重跑同一天冪等。
- [ ] 驗證 job：竄改測試資料（PG 或 S3 任一側）後能偵測並告警。
- [ ] 未封存的 partition 無法 detach。
- [ ] 雙人控管：同一人請求並核准 → 拒絕；逾時 → 拒絕；核准後原值查看寫入 `audit.view_raw success`。
- [ ] IdP 登入事件匯入冪等（重送同一 idp_event_id 不重複）。
- [ ] SFTPGo 事件匯入冪等。

### 12.3 營運
- [ ] pgaudit 已啟用並送 CloudWatch → S3（Object Lock）。
- [ ] 稽核 S3 bucket：Object Lock Compliance、獨立帳號、無人持有長期金鑰、刪除需 MFA（lifecycle 以外不可刪）。
- [ ] 告警規則（§7 告警欄）已上線並演練。
- [ ] 保存年限由法務簽核；`retain until` 設定與簽核一致。
- [ ] 季度抽樣驗證紀錄。
- [ ] 稽核單位能獨立完成 §11 全部查詢。

---

## 13. 與 DESIGN 的對應索引

| 本文件 | DESIGN |
|---|---|
| §2 三層 | §12.1 |
| §3 上下文 | §12.3 |
| §4 標準欄位 | §12.2 |
| §5 異動 | §12.4 |
| §6–§7 事件 | §12.5 |
| §8 保存 | §12.6、§13、§14 |
| §9 存取 | §12.7 |
| §10 法規 | §12.8 |
| §12 驗收 | §12.9、§15 |
