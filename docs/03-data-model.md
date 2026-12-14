# 03 資料模型與資料字典

> 對應 DESIGN.md §6.2、§8、§9、§12、§14。可執行的 DDL 在 `migrations/`（已於 PostgreSQL 18.7 + pgvector 0.8 以 `migrations/smoke_test.sql` 驗證）。
> 本文件描述「是什麼」；「為什麼」看 DESIGN.md。

## 1. 資料庫一覽

| 資料庫 | 內容 | Schema | 誰連 |
|---|---|---|---|
| **平台 PG**（`platform_db`，RDS PostgreSQL 18 + pgvector） | 權限真實來源、文件 chunks + 向量、對話、確認紀錄、稽核 | `authz`、`kb`、`chat`、`gw`、`audit` | authz、gateway、ingest、bff（各自的 DB 角色） |
| **業務 PG**（`business_db`，既有） | 業務資料（訂單…） | `business`、`audit`（同一套稽核核心） | gateway |
| `litellm_db`、Langfuse PG/ClickHouse、SFTPGo DB | 第三方自管 | — | 各自的服務；**不套用**本文件的規範（§12.9 例外範圍） |

設計上的三個不變量：

1. **權限只有一份**：`authz.*` 是唯一真實來源。`kb.chunks` 不複製 ACL，RLS policy 直接 JOIN `authz.document_acl` 與 `authz.subjects`，所以撤權在 commit 後下一個查詢立即生效。
2. **每張業務表都有五個標準稽核欄位**，由 trigger 填寫，應用程式填的值會被覆蓋。
3. **`audit.*` 只能新增**：應用程式沒有任何直接 DML 權限，只能呼叫 `SECURITY DEFINER` 函式；連 owner 也被 trigger 擋下 UPDATE / DELETE。

---

## 2. 關聯圖（ER Diagram）

### 2.1 平台 PG：authz + kb + chat + gw

```mermaid
erDiagram

    %% ---------- authz：權限真實來源 ----------
    authz_subjects {
        text   id PK "IdP sub"
        text   tenant_id
        text   display_name
        text_arr dept_ids "GIN"
        bool   disabled
        timestamptz created_at "標準欄位 x5"
        text   created_by
        timestamptz updated_at
        text   updated_by
        bigint row_version
    }
    authz_roles {
        text id PK "sales_rep / platform_admin"
        text tenant_id
        text description
        bigint row_version "＋標準欄位"
    }
    authz_subject_roles {
        text subject_id PK,FK
        text role_id    PK,FK
        bigint row_version "＋標準欄位"
    }
    authz_role_permissions {
        text role_id PK,FK
        text tool    PK "tools.yaml name"
        text action  PK "read | write"
        bigint row_version "＋標準欄位"
    }
    authz_agent_tools {
        text agent_id PK
        text tool     PK "tools.yaml name"
        bigint row_version "＋標準欄位"
    }
    authz_document_acl {
        uuid doc_id PK
        text tenant_id
        text s3_key UK
        text title
        text_arr allow_depts "GIN"
        text_arr allow_users "GIN"
        text classification "P17 分級"
        bigint row_version "＋標準欄位"
    }

    %% ---------- kb：chunks + 向量 ----------
    kb_chunks {
        bigint id PK
        uuid   doc_id FK "ON DELETE CASCADE"
        text   tenant_id
        int    seq "UNIQUE(doc_id, seq)"
        text   content "audit 遮罩"
        bytea  content_sha256 "generated"
        vector embedding "vector(1024) HNSW；audit 排除"
        bigint row_version "＋標準欄位"
    }
    kb_ingest_failures {
        bigint id PK
        text   s3_key
        text   etag
        text   event_type "upload | delete | rename"
        jsonb  payload
        text   error
        int    attempts
        timestamptz resolved_at
        bigint row_version "＋標準欄位"
    }

    %% ---------- chat：ADK session（PG 版） ----------
    chat_chats {
        uuid id PK "= chat_id = Langfuse session.id"
        text tenant_id
        text user_id FK
        text app_name
        text agent_id
        text title
        jsonb state "audit 遮罩"
        timestamptz last_event_at
        timestamptz deleted_at "軟刪除"
        bigint row_version "＋標準欄位"
    }
    chat_events {
        uuid id PK "ADK Event.ID"
        uuid chat_id FK
        text user_id
        text invocation_id
        text author "user | agent name"
        timestamptz event_time
        jsonb content "audit 遮罩"
        jsonb actions "audit 遮罩"
        jsonb usage
        uuid request_id
        text trace_id
        bigint row_version "＋標準欄位"
    }
    chat_user_state {
        text user_id PK,FK
        text app_name PK
        jsonb state "audit 遮罩"
        bigint row_version "＋標準欄位"
    }

    %% ---------- gw：高風險確認 ----------
    gw_approvals {
        uuid id PK "= approval_id"
        text subject_id FK
        text agent_id
        uuid chat_id
        text tool
        text action
        text args_sha256
        jsonb args_redacted
        text nonce_sha256 UK
        text status "pending→confirmed→[awaiting_approver→]executed"
        numeric amount "P16 limits.amount_field"
        text approver_id "P16 第二人 ≠ subject_id"
        timestamptz expires_at
        timestamptz confirmed_at
        timestamptz approved_at
        timestamptz executed_at
        text justification
        uuid request_id
        bigint row_version "＋標準欄位"
    }

    authz_subjects      ||--o{ authz_subject_roles    : has
    authz_roles         ||--o{ authz_subject_roles    : granted_to
    authz_roles         ||--o{ authz_role_permissions : allows
    authz_agent_tools   }o..o{ authz_role_permissions : "authorize: agent ∩ role"
    authz_document_acl  ||--o{ kb_chunks              : "chunks of"
    authz_subjects      }o..o{ authz_document_acl     : "RLS: allow_users / dept_ids && allow_depts"
    authz_subjects      ||--o{ chat_chats             : owns
    chat_chats          ||--o{ chat_events            : contains
    authz_subjects      ||--o{ chat_user_state        : has
    authz_subjects      ||--o{ gw_approvals           : confirms
    chat_chats          |o..o{ gw_approvals           : "chat_id (無 FK)"
```

> 虛線 = 邏輯關聯（RLS policy 或應用層關聯），沒有外鍵。

### 2.2 平台 PG：audit（以 request_id / approval_id 串接所有層）

```mermaid
erDiagram

    audit_record_changes {
        bigint id PK
        timestamptz occurred_at PK "分區鍵（月）"
        xid8   tx_id
        text   table_name "schema.table"
        text   op "INSERT|UPDATE|DELETE|TRUNCATE"
        jsonb  row_pk
        jsonb  old_row "已遮罩"
        jsonb  new_row "已遮罩"
        text_arr changed_cols
        text   actor_id
        text   actor_type
        text   channel
        text   agent_id
        text   chat_id
        text   tool
        uuid   request_id
        text   trace_id
        inet   client_ip
        text   user_agent
        text   reason
        uuid   approval_id
        text   db_user
    }
    audit_events {
        bigint id PK
        timestamptz occurred_at PK "分區鍵（月）"
        uuid   event_id UK "UUIDv7，冪等"
        timestamptz recorded_at
        text   actor_id
        text   actor_type
        text   actor_name
        text   tenant_id
        text_arr actor_roles "當下快照"
        text_arr actor_depts
        text   auth_method
        text   session_ref "sha256(session id)"
        text   channel
        text   agent_id
        text   chat_id
        text   tool
        text   model_alias
        text   category
        text   action
        text   resource_type
        text_arr resource_ids "GIN"
        text   outcome "success|denied|failed"
        text   reason_code
        jsonb  decision_basis
        uuid   approval_id
        text   justification
        inet   client_ip
        text   user_agent
        text   service
        text   service_version "git sha"
        uuid   request_id
        text   trace_id
        jsonb  details
    }
    audit_archive_manifests {
        text table_name PK
        date archive_date PK
        text partition_name
        text s3_key
        text file_sha256
        bigint row_count
        bigint id_min
        bigint id_max
        text prev_sha256 "前一日 manifest_sha256"
        text manifest_sha256 "雜湊鏈"
        timestamptz verified_at
    }
    any_business_table {
        any  pk
        text created_by "trigger audit_stamp"
        text updated_by
        bigint row_version
    }
    gw_approvals {
        uuid id PK
    }
    chat_chats {
        uuid id PK
    }

    any_business_table     ||--o{ audit_record_changes   : "trigger audit_changes"
    gw_approvals           |o..o{ audit_record_changes   : approval_id
    gw_approvals           |o..o{ audit_events           : approval_id
    chat_chats             |o..o{ audit_events           : chat_id
    audit_record_changes   }o..|| audit_events           : "request_id / trace_id"
    audit_record_changes   }o..|| audit_archive_manifests : "每日封存"
    audit_events           }o..|| audit_archive_manifests : "每日封存"
```

### 2.3 業務 PG（示例）

```mermaid
erDiagram
    business_orders {
        uuid id PK
        text tenant_id "RLS"
        text dept_id "RLS"
        text owner_id "RLS"
        text customer_id
        numeric amount
        text status
        char card_last4
        text card_token "audit 遮罩"
        bigint row_version "＋標準欄位"
    }
    audit_record_changes {
        bigint id PK
    }
    business_orders ||--o{ audit_record_changes : "trigger（同一套 0003）"
```

業務 PG 與平台 PG 是不同 instance，無法 JOIN `authz.subjects`；閘道把 `/authorize` 回傳的 subject 透過 `audit.set_context` 寫進 `app.*` session 變數，RLS policy 讀這些變數。

---

## 3. 標準稽核欄位（所有 authz / kb / chat / gw / business 表）

| 欄位 | 型別 | 由誰填 | 規則 |
|---|---|---|---|
| `created_at` | `timestamptz NOT NULL` | trigger `audit_stamp` | INSERT 時 `clock_timestamp()`；UPDATE 時強制沿用舊值 |
| `created_by` | `text NOT NULL` | trigger | 稽核上下文的 `actor_id`（`user:u_123` / `service:ingest` / `system:migration`）；UPDATE 時沿用舊值 |
| `updated_at` | `timestamptz NOT NULL` | trigger | 每次 INSERT / UPDATE |
| `updated_by` | `text NOT NULL` | trigger | 同上 |
| `row_version` | `bigint NOT NULL` | trigger | INSERT = 1，每次 UPDATE +1；API 以 `If-Match` 做樂觀鎖 |
| `deleted_at` / `deleted_by` | `timestamptz` / `text` | 應用程式 | 只在需要可復原刪除的表（目前只有 `chat.chats`） |

DDL 上這五個欄位仍寫 `DEFAULT`，只是為了讓 INSERT 語法不必列出；實際值一律被 trigger 覆蓋（smoke test T1 驗證 `'FORGED'` 被改寫）。

---

## 4. 資料字典

欄位型別與約束以 `migrations/*.up.sql` 為準，這裡只列語意、遮罩、索引。「audit」欄＝是否進 `audit.record_changes`。

### 4.1 `authz` — 權限真實來源（audit：全部，無遮罩）

**`authz.subjects`** — 使用者 / 服務主體（由 IdP SCIM / webhook 同步）

| 欄位 | 說明 |
|---|---|
| `id` PK | IdP `sub`；`app.user_id` 的值 |
| `tenant_id` | 租戶 |
| `display_name` | 顯示名稱快照（`audit.events.actor_name` 來源） |
| `dept_ids text[]` | 所屬部門；RLS 用 `allow_depts && dept_ids`；GIN 索引 |
| `disabled` | 停權 → `kb.chunks` RLS 立即 0 列；`/authorize` 拒絕 |

**`authz.roles`** — 角色（`id` 為可讀代碼如 `sales_rep`、`platform_admin`、`auditor`）

**`authz.subject_roles`** — 主體 ↔ 角色（PK 複合；`ON DELETE CASCADE`；每次指派 / 移除都在 `record_changes`）

**`authz.agent_tools`** — Agent ↔ 工具白名單（PK `(agent_id, tool)`）。由管理後台「Agent」分頁維護（P28），`version` 欄指定該 agent 用工具的哪個版本（空字串 = 預設版）；`/v1/authorize` 帶 `agent_id` 時檢查，不在白名單回 `authz.agent_not_allowed`。讓「實際可用工具 = Agent 白名單 ∩ 使用者允許」在安全邊界內強制，而非只在 bff。

**`authz.role_permissions`** — 角色 ↔ 工具 × 動作（`tool` 對應 `tools.yaml` 的 `name`；`action ∈ {read, write}`）。`/tools/allowed` 與 `/authorize` 查這張表。

**`authz.document_acl`** — 文件 ACL

| 欄位 | 說明 |
|---|---|
| `doc_id` PK | 文件 ID；`kb.chunks.doc_id`、`audit.events.resource_ids` 用它 |
| `s3_key` UK | S3 物件鍵；ingest 冪等鍵的一部分 |
| `allow_depts text[]` / `allow_users text[]` | ACL；由路徑慣例給初值，之後以此表為準；GIN 索引 |
| `classification` | P17 資料分級 `public / internal / confidential / restricted`（CHECK）；ingest 由路徑中的資料夾名給初值（預設 `internal`），只決定內容能否送模型，不影響可見性（migrations/0017） |

### 4.2 `kb` — 知識庫（audit：`chunks` 遮罩 `content`、排除 `embedding`）

**`kb.chunks`**

| 欄位 | 說明 |
|---|---|
| `id` PK | identity |
| `doc_id` FK → `document_acl` | `ON DELETE CASCADE`：刪 ACL 即刪 chunks |
| `seq` | 文件內順序；`UNIQUE(doc_id, seq)` |
| `content` | chunk 原文（給 LLM）；**audit 遮罩為 `***`** |
| `content_sha256` | generated（`kb.sha256_text`）；稽核軌跡保留雜湊可證明內容未變 |
| `embedding vector(1024)` | HNSW cosine；**audit 一律排除**（`log_changes` 硬編碼 `- 'embedding'`） |

RLS：`FORCE`，只有 `chunks_read`（SELECT）policy；寫入只有 `ingest_svc`（`BYPASSRLS`）。

**`kb.ingest_failures`** — SFTPGo 事件處理失敗（`resolved_at IS NULL` 的 partial index 供管理後台列表；`bff_svc` 可 UPDATE 標記重跑 / 解決）。

### 4.3 `chat` — ADK session（audit：遮罩 `state` / `content` / `actions`）

| 表 | ADK 對應 | 重點 |
|---|---|---|
| `chat.chats` | `Session` | `id` = chat_id = Langfuse `session.id`；`state` 不得含 token；軟刪除 |
| `chat.events` | `Event` | **append-only**（`bff_svc` 只有 SELECT / INSERT）；`content` 為 `genai.Content` JSON；`request_id` / `trace_id` 連到稽核與 Langfuse |
| `chat.user_state` | user-scoped state | 跨對話的使用者偏好 |

RLS：三張表 `FORCE`，`bff_svc` 只能存取 `user_id = app.user_id`（含 `WITH CHECK`，無法替別人建對話）；`migrator` 有 ops policy 供保留期限清理。
對話內容本體只存在 `chat` schema；`record_changes` 中遮罩，`audit.events` 不含內容（以 `chat_id` + `trace_id` 連結）。

### 4.4 `gw` — 高風險工具確認（audit：全部）

**`gw.approvals`** — Valkey nonce 是 5 分鐘快速路徑；這張表是持久、可稽核的紀錄。

| 欄位 | 說明 |
|---|---|
| `id` PK | **= `approval_id`**，寫進 `record_changes` / `events` 的 `approval_id` |
| `amount`、`approver_id`、`approved_at`、`approver_justification`（P16，0016） | `amount` = `tools.yaml limits.amount_field` 的值，每日累計以它加總；`approver_id` 是第二人（CHECK ≠ `subject_id`），狀態多一個 `awaiting_approver`（`expires_at` 此時改為確認後 24 小時）。`agent_gateway` 同時取得 `authz.subject_roles`、`authz.role_permissions` 的 SELECT，核准時複核申請人授權 |
| `subject_id` FK | 被要求確認的人；執行時必須等於目前 actor |
| `args_sha256` / `args_redacted` | 參數雜湊（確認時比對）/ 顯示在確認卡片的遮罩參數 |
| `nonce_sha256` UK | 不存原始 nonce |
| `status` | `pending → confirmed → executed`；或 `rejected / expired / failed`；每次轉移都進 `record_changes` |
| `expires_at` | `requested_at + 5 min`；`CHECK (expires_at > requested_at)` |
| `justification` | 使用者在確認卡片輸入的理由 |

### 4.5 `audit` — 稽核（只能新增）

**`audit.record_changes`**（②資料異動）欄位語意見 §2.2 圖；補充：

- `row_pk`：`{"id": ...}` 或複合鍵 `{"subject_id": ..., "role_id": ...}`；TRUNCATE 為 `{}`。
- `changed_cols`：UPDATE 時實際變動的欄位，**排除** `updated_at` / `updated_by` / `row_version`。
- `request_id`：`system:migration` 的寫入為 nil UUID `00000000-0000-0000-0000-000000000000`。
- `db_user`：`session_user`（實際登入的 DB 帳號；pgaudit 可對照）。

**`audit.events`**（③事件）必填：`actor_id`、`actor_type`、`tenant_id`、`channel`、`category`、`action`、`outcome`、`service`、`service_version`。其餘關聯欄位未提供時由 `audit.log_event` 從上下文補齊。`UNIQUE (event_id, occurred_at)` + `ON CONFLICT DO NOTHING` → 重送冪等。

**`audit.archive_manifests`** — 每日封存清單與雜湊鏈：`manifest_sha256 = sha256(table_name|archive_date|file_sha256|row_count|id_min|id_max|prev_sha256)`；`verified_at` 由每週驗證 job 更新（允許 UPDATE，禁止 DELETE）。

### 4.6 稽核函式

| 函式 | 誰可呼叫 | 作用 |
|---|---|---|
| `audit.set_context(jsonb)` | 所有服務角色 | transaction 範圍設定稽核上下文 + `app.user_id` / `app.tenant_id` / `app.dept_ids`；驗證必填與格式 |
| `audit.current_context()` | 所有服務角色 | 讀回上下文（RLS policy 也可用，例如 `orders_write` 要求有 `approval_id`） |
| `audit.log_event(jsonb) → uuid` | 所有服務角色 | 寫 `events`，從上下文補齊欄位，回傳 `event_id` |
| `audit.enable(regclass, pk[], redact[])` | `migrator` | 掛上 `audit_stamp` / `audit_changes` / `audit_truncate`；缺標準欄位直接 RAISE |
| `audit.ensure_partitions(n)` | `migrator`（排程） | 預建 n 個月的分區 |
| `audit.check_coverage(schemas[])` | `migrator`、`auditor`（CI） | 回傳缺欄位 / 缺 trigger 的表；**非空即 CI 失敗** |
| `audit.stamp()` / `audit.log_changes()` / `audit._deny_modify()` | trigger | ①標準欄位 / ②異動軌跡 / 稽核表拒改 |

無上下文時只有 `migrator`（成員判定用 `current_setting('role')` 回推實際呼叫者）可寫入，記錄為 `system:migration`；其他角色一律 `insufficient_privilege`。

---

## 5. 索引與分區

| 表 | 索引 | 用途 |
|---|---|---|
| `authz.subjects` | `(tenant_id)`、GIN `(dept_ids)` | 管理後台、部門查詢 |
| `authz.document_acl` | `(tenant_id)`、GIN `(allow_depts)`、GIN `(allow_users)` | RLS 子查詢、「哪些文件開放給部門 X」 |
| `kb.chunks` | HNSW `(embedding vector_cosine_ops)`、`(doc_id)`、`(tenant_id)`、UNIQUE `(doc_id, seq)` | 向量檢索（搭配 `hnsw.iterative_scan = relaxed_order`）、刪文件、依租戶分區的退場路徑 |
| `chat.chats` | `(user_id, last_event_at DESC) WHERE deleted_at IS NULL` | 對話列表 |
| `chat.events` | `(chat_id, event_time)`、`(invocation_id)` | 重建對話、對應一次提問 |
| `gw.approvals` | `(subject_id, requested_at DESC)`、`(expires_at) WHERE status='pending'`、`(tenant_id, expires_at) WHERE status='awaiting_approver'` | 使用者的待確認、24 小時累計、核准收件匣、過期清理 |
| `audit.record_changes` | `(table_name, row_pk, occurred_at)`、`(actor_id, occurred_at)`、`(request_id)`、`(tx_id)` | 「這一列的歷史」、「這個人改過什麼」、還原一次請求、同一 transaction 的所有異動 |
| `audit.events` | `(actor_id, occurred_at)`、`(category, action, occurred_at)`、GIN `(resource_ids)`、`(request_id)`、`(chat_id, occurred_at)` | 「這份文件被誰讀過」、拒絕率、對話的事件 |

**分區**：`audit.record_changes`、`audit.events` 以 `occurred_at` 按月 RANGE 分區（`record_changes_202611` …）+ `*_default` 兜底分區。`audit.ensure_partitions(2)` 每月排程預建；index 定義在母表，自動套到子分區。PK 含分區鍵 `(id, occurred_at)`。

向量維度 1024 綁定 embedding 模型；換模型 = 新增欄位 / 新表重灌，不是 `ALTER TYPE`。超過 2000 維改 `halfvec`。

---

## 6. DB 角色與權限矩陣（平台 PG）

| 角色 | 屬性 | `authz` | `kb` | `chat` | `gw` | `audit` |
|---|---|---|---|---|---|---|
| `migrator` | LOGIN；owner of authz/kb/chat/gw；member of `audit_owner` | DDL | DDL | DDL + ops policy | DDL | DDL、`enable`、`ensure_partitions`、`check_coverage`；**仍不能 UPDATE/DELETE 稽核列** |
| `audit_owner` | NOLOGIN；owner of `audit` schema 與所有稽核函式 | — | — | — | — | 全部（透過 SECURITY DEFINER 函式代行） |
| `authz_svc` | LOGIN | SELECT/INSERT/UPDATE/DELETE 全部表 | — | — | — | `set_context`、`log_event` |
| `agent_gateway` | LOGIN、NOBYPASSRLS | SELECT `subjects`、`document_acl`、`subject_roles`、`role_permissions`（P16 複核） | SELECT `chunks`（RLS） | — | SELECT/INSERT/UPDATE `approvals` | `set_context`、`log_event` |
| `ingest_svc` | LOGIN、**BYPASSRLS** | SELECT `subjects`；RW `document_acl` | RW `chunks`、`ingest_failures` | — | — | `set_context`、`log_event` |
| `bff_svc` | LOGIN、NOBYPASSRLS | SELECT `subjects`（FK） | SELECT/UPDATE `ingest_failures` | `chats` S/I/U、`events` S/I、`user_state` RW（RLS 本人） | — | `set_context`、`log_event` |
| `auditor` | LOGIN | — | — | — | — | SELECT 全部稽核表、`check_coverage` |

- 沒有任何角色對 `audit.*` 有 INSERT / UPDATE / DELETE 的直接授權。
- 應用程式角色不擁有任何表 → 無法 `ALTER TABLE … DISABLE TRIGGER`。
- `ingest_svc` 的 `BYPASSRLS` 是唯一例外，因為 `kb.chunks` 只有 SELECT policy；它沒有 `chat` / `gw` 的任何權限。
- 業務 PG 另有 `agent_gateway`（SELECT/UPDATE `business.orders`，RLS）與 `migrator`。

---

## 7. RLS Policy 一覽

| 表 | Policy | 適用角色 | 條件 |
|---|---|---|---|
| `kb.chunks` | `chunks_read` (SELECT) | 所有非 BYPASSRLS | `EXISTS (document_acl a JOIN subjects s ON s.id = app.user_id WHERE a.doc_id = chunks.doc_id AND a.tenant_id = s.tenant_id AND NOT s.disabled AND (s.id = ANY(a.allow_users) OR a.allow_depts && s.dept_ids))` |
| `chat.chats` / `chat.events` / `chat.user_state` | `*_owner` (ALL) | `bff_svc` | `user_id = app.user_id`（USING + WITH CHECK） |
| 同上 | `*_ops` (ALL) | `migrator` | `true`（保留期限清理） |
| `business.orders` | `orders_read` (SELECT) | `agent_gateway` | `tenant_id = app.tenant_id AND (dept_id = ANY(app.dept_ids) OR owner_id = app.user_id)` |
| `business.orders` | `orders_write` (UPDATE) | `agent_gateway` | USING 同部門；WITH CHECK 需有 `approval_id`（高風險工具必經確認） |

所有表皆 `ENABLE` + `FORCE ROW LEVEL SECURITY`。`app.*` 變數只能透過 `audit.set_context` 設定（`is_local = true`，transaction 結束即失效，連線還回 pool 不殘留）。

**Fail-closed 行為**：全新連線沒有 `app.user_id` 時 `current_setting` 直接報錯；連線被 pool 重用時 placeholder 已存在、值為 `''`，查詢回傳 0 列。兩者都不會外洩（smoke test T5 兩種情況都接受）。

---

## 8. 保存與封存流程

```mermaid
flowchart LR
    W[應用程式寫入] -->|同一 transaction| RC[(audit.record_changes<br/>月分區)]
    W -->|audit.log_event| EV[(audit.events<br/>月分區)]
    CRON1[每月 1 日<br/>ensure_partitions 2] --> RC
    CRON1 --> EV
    RC --> D[每日 02:00 封存 job<br/>角色 migrator]
    EV --> D
    D -->|jsonl.gz| S3[(S3 Object Lock<br/>Compliance, 7 年<br/>獨立 AWS 帳號)]
    D -->|file_sha256, row_count,<br/>prev_sha256 → manifest_sha256| MF[(audit.archive_manifests)]
    WK[每週驗證 job] -->|重算 PG vs S3| MF
    WK -->|不一致| AL[告警]
    WK -->|一致| MF
    RET[每月保留 job] -->|13 個月前的分區<br/>且當月每日 manifest 皆 verified| DROP[DETACH + DROP 分區]
    DROP -.->|未達條件| HOLD[保留並告警]
```

| 步驟 | 規則 |
|---|---|
| 熱資料 | 平台 PG 保留 **13 個月**；查詢走管理後台（`auditor` 角色），查詢本身寫入 `events(category=export)` |
| 每日封存 | 依 `occurred_at` 日界（UTC）匯出前一日 → `s3://audit-archive/<db>/<table>/<yyyy>/<mm>/<dd>.jsonl.gz`；寫 `archive_manifests`，`prev_sha256` 取前一日同表 manifest |
| 驗證 | 每週：重算 S3 檔案 SHA-256 與 PG 的筆數 / id 範圍，核對雜湊鏈；成功更新 `verified_at`，失敗告警 |
| 清理 | 分區最後一日 + 13 個月後，且該分區範圍內**每一天**都有 `verified_at` 的 manifest，才 `DETACH` → `DROP` |
| 落入 default 分區 | 代表分區漏建：封存 job 告警並補建分區，資料用 `INSERT … SELECT` 搬移後清空 default（唯一允許從 audit 表刪除的操作，由 DBA 以 superuser 執行、pgaudit 記錄） |
| 冷資料 | S3 Object Lock Compliance mode **7 年**（法務確認後調整）；到期由 lifecycle 刪除 |
| 個資刪除請求 | 不刪稽核紀錄（法定保存）；`chat.*` 與 `authz.subjects` 可刪，刪除本身留在 `record_changes` |

---

## 9. 寫入範例（Go，pgx）

```go
// 每個 transaction 第一句：set_context；之後的 INSERT/UPDATE 自動帶稽核欄位與異動軌跡
err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SELECT audit.set_context($1)`, auditCtx.JSON()); err != nil {
		return err // 缺必填鍵 → invalid_parameter_value
	}
	if _, err := tx.Exec(ctx, `UPDATE authz.document_acl SET allow_depts = $1 WHERE doc_id = $2 AND row_version = $3`,
		depts, docID, ifMatch); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT audit.log_event($1)`, map[string]any{
		"category": "permission", "action": "acl.update", "resource_type": "document",
		"resource_ids": []string{docID}, "outcome": "success", "service": "authz", "service_version": build.SHA,
	})
	return err
})
```

---

## 10. 驗證狀態

`migrations/smoke_test.sql` 於 `pgvector/pgvector:pg18`（PostgreSQL 18.7）全部通過：

| 測試 | 結果 |
|---|---|
| T1 標準欄位覆寫（`'FORGED'` → 真實 actor）、old/new、`changed_cols`、`reason`、`request_id` | PASS |
| T2 無上下文寫入 → `insufficient_privilege`；缺必填鍵 → `invalid_parameter_value` | PASS |
| T3 `agent_gateway` 無法 SELECT/INSERT/UPDATE `audit.*`；`migrator` DELETE 被 trigger 擋下 | PASS |
| T4 `audit.check_coverage()` 為空 | PASS |
| T5 chunks RLS：部門 3 列 / 個人 + 部門 6 列 / 停權 0 列 / 無上下文 0 列；向量 top-k 不外洩；gateway 不能寫 | PASS |
| T5c 移出部門後立即 0 列 | PASS |
| T5d chunk 軌跡：`content=***`、無 `embedding`、有 `content_sha256`、actor=`service:ingest` | PASS |
| T6 `log_event` 從上下文補齊 9 個欄位；同 `event_id` 重送只存一筆；無 actor 拒絕 | PASS |
| T7 chat RLS：看不到他人對話、不能替他人建對話、events 不能 DELETE、content 遮罩 | PASS |
| T8 approvals：兩次狀態轉移都帶 `approval_id` 與 `reason`，`row_version = 3` | PASS |
| T9 DELETE 保留整列 old_row；當月分區存在；default 分區為空 | PASS |
| down migrations 0008 → 0001 | PASS |

未驗證：`migrations/examples/business_orders.sql`（業務 PG 範例，未在容器內執行）；大量資料下 HNSW + RLS 的效能（DESIGN.md §16 註明 P1 壓測）。
