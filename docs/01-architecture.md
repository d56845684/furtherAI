# Agent Platform 系統架構說明書

| 項目 | 內容 |
|---|---|
| 文件版本 | 1.0（2026-11-25） |
| 依據 | `DESIGN.md`（唯一真實來源）、`agent_rbac_data_permission_architecture.png`（原架構圖） |
| 讀者 | 架構師、後端／前端工程師、資安、維運、法遵 |
| 相關文件 | `02-api.md`、`03-data-model.md`、`04-security.md`、`05-audit.md`、`06-observability.md`、`07-operations.md`、`08-test-plan.md`、`adr/` |

---

## 1. 目的與範圍

本文件描述企業 Agent Platform 的整體架構：多個 LLM Agent 共用一套登入、工具註冊、資料權限、稽核與可觀測性基礎設施，並在**列級（row-level）**粒度上保證使用者只能透過 Agent 看到自己有權限的資料。

**涵蓋**
- 執行路徑：React 前端 → BFF（Google ADK）→ LiteLLM → 工具閘道 → 資料。
- 權限控制：身分提供者、授權服務、權限真實來源（PostgreSQL `authz` schema）、Row-Level Security。
- 資料：平台 PG（pgvector 向量檢索）、業務 PG、SFTPGo + S3 文件儲存與匯入。
- 橫切：Valkey 快取、Langfuse 可觀測性、企業級稽核軌跡。

**不涵蓋（MVP 非目標）**
- 自建 IdP（採用 Keycloak / Entra ID / Okta / Cognito）。
- ReBAC 關係式權限（先 RBAC + 部門 + 資源 ACL；需要時再導入 OpenFGA）。
- 多區域部署。

---

## 2. 原架構圖對照與差異

原架構圖的骨架完整保留：**使用者 → 身分提供者 → Agent 編排層（依角色載入工具）→ 工具閘道（帶入使用者身分）→ 授權服務 → 權限 RDB（真實來源）**，以及業務 RDB 的 Row-Level Security。差異集中在「向量庫副本」這一段：

| 原架構圖 | 本設計 | 原因 |
|---|---|---|
| Milvus（向量 + 屬性**副本**） | **pgvector**，與權限資料放在同一個 PG | 向量與 ACL 同庫 → RLS 直接 JOIN 權限真實來源，沒有副本、沒有最終一致問題 |
| 同步 worker + outbox 事件 | **移除** | 沒有副本就不需要同步；改權限 = 一個 transaction，commit 後立即生效 |
| 授權服務「最終檢查」 | 文件檢索由 RLS 強制；`/check` 保留給非 PG 資源（S3 原文下載） | 查詢結果本身已經過權限過濾 |
| （圖中沒有） | **LiteLLM** AI gateway：所有 LLM / embedding 呼叫的唯一出口 | 模型抽換、金鑰集中、成本與 rate limit 控管 |
| （圖中沒有） | **Langfuse**：每個 agent session 的完整 trace | 除錯、成本、品質評估、稽核補充 |

退場條件：向量量級超過單一 PG 能負荷時（§13），恢復原圖的 Milvus + outbox + 同步 worker + 最終檢查模式。授權 API 不需改動。

決策細節見 `adr/0001-pgvector-over-milvus.md`、`adr/0007-rls-as-final-enforcement.md`。

---

## 3. 設計原則

### 3.1 Agent（LLM）不是權限主體，使用者才是
LLM 只能「提議」呼叫工具。身分來自使用者的 OIDC token，由平台在 LLM 之外強制執行；工具參數的 schema 中**禁止**出現 `user_id`、`dept`、`role`、`tenant` 等身分欄位，因此 prompt injection 無法提權。

### 3.2 三道防線（缺一不可）

| # | 防線 | 位置 | 性質 |
|---|---|---|---|
| 1 | **工具可見性**：LLM 只看到使用者被允許的工具 | BFF（ADK 動態 Toolset） | UX + 減少攻擊面，**不是**安全邊界 |
| 2 | **工具閘道 + 授權服務**：每次呼叫自己驗 JWT、自己問授權，不信任編排層 | gateway + authz | **真正的安全邊界** |
| 3 | **資料層強制**：平台 PG 與業務 PG 的 RLS；S3 bucket 只允許閘道的 IAM role | PostgreSQL / S3 | 兜底：閘道某個工具 SQL 寫錯，RLS 仍擋得住 |

### 3.3 Fail closed
授權服務、平台 PG、稽核寫入任一失敗 → 操作失敗並回錯誤，不允許「先放行、事後補」。唯一的降級例外是 Valkey 的工具清單快取（掛掉時改查 PG，不影響正確性）。

### 3.4 權限真實來源唯一且即時
角色、部門、文件 ACL 只存在平台 PG 的 `authz` schema；token claims 只用來識別人。撤權 commit 後下一個查詢立即生效。

### 3.5 一切可稽核、不可竄改
每筆資料紀錄都能回答「誰、何時、從哪裡、透過什麼管道、做了什麼、改了什麼、依據什麼、結果如何」；稽核紀錄只能新增，並以 S3 Object Lock 封存（詳見 `05-audit.md`）。

---

## 4. 系統全景

```mermaid
flowchart TB
    classDef exec fill:#eeedfd,stroke:#5b4fcf,stroke-width:2px,color:#2d2770
    classDef authz fill:#e3f3ec,stroke:#1e7a4e,stroke-width:2px,color:#0f4a2e
    classDef data fill:#f7f7f5,stroke:#8a8a8a,stroke-width:1.5px,color:#333
    classDef cross fill:#fff4e0,stroke:#c47f00,stroke-width:1.5px,color:#5a3a00
    classDef ext fill:#ffffff,stroke:#999,stroke-dasharray:4 3,color:#333

    User(["使用者<br/>瀏覽器 / SFTP 客戶端"]):::ext
    IdP["身分提供者 (OIDC)<br/>Keycloak / Entra ID / Cognito"]:::authz

    subgraph EXEC["執行路徑"]
        direction TB
        Web["React 前端<br/>對話 / 確認卡片 / 管理後台"]:::exec
        BFF["bff<br/>OIDC cookie session<br/>ADK runner + 動態 Toolset<br/>SSE 串流"]:::exec
        LiteLLM["litellm (AI gateway)<br/>模型別名 / fallback<br/>虛擬金鑰 / 預算 / rate limit"]:::exec
        GW["gateway (工具閘道)<br/>驗 JWT → 授權 → 執行 → 稽核<br/>唯一能碰資料的服務"]:::exec
    end

    subgraph AUTHZ["權限控制"]
        direction TB
        AZ["authz (授權服務)<br/>/tools/allowed · /authorize · /check"]:::authz
        AuthzDB[("平台 PG · authz schema<br/>subjects / roles / role_permissions<br/>document_acl<br/><b>權限唯一真實來源</b>")]:::authz
    end

    subgraph DATA["資料"]
        direction TB
        KB[("平台 PG · kb schema<br/>chunks + pgvector<br/>RLS JOIN authz")]:::data
        Chat[("平台 PG · chat schema<br/>ADK session")]:::data
        BizDB[("業務 PG<br/>Row-Level Security")]:::data
        SFTPGo["sftpgo<br/>SFTP / WebDAV / WebClient"]:::data
        S3[("S3 docs bucket<br/>private · SSE-KMS · versioning")]:::data
        Ingest["ingest<br/>HMAC 驗證 → 解析 → 切塊<br/>→ embedding → 單一 transaction 寫入"]:::data
    end

    subgraph CROSS["橫切"]
        direction TB
        Valkey[("Valkey<br/>session / 工具清單快取<br/>confirm nonce / rate limit")]:::cross
        Audit[("平台 PG · audit schema<br/>record_changes / events<br/>只能新增")]:::cross
        AuditS3[("S3 稽核封存<br/>Object Lock Compliance<br/>獨立 AWS 帳號")]:::cross
        LF["langfuse (+ ClickHouse)<br/>trace / generation / score"]:::cross
    end

    Providers["模型供應商<br/>Bedrock (VPC endpoint) / Gemini"]:::ext

    User -->|HTTPS| Web
    User -->|SFTP / HTTPS| SFTPGo
    Web -->|httpOnly cookie| BFF
    BFF <-->|Authorization Code + PKCE| IdP
    SFTPGo -.->|OIDC 登入| IdP
    BFF -->|OpenAI 相容 API<br/>+ traceparent| LiteLLM
    LiteLLM --> Providers
    BFF -->|Bearer 使用者 token<br/>+ traceparent| GW
    BFF -->|允許的工具?| AZ
    GW -->|/authorize · /check| AZ
    AZ --> AuthzDB
    GW -->|embedding| LiteLLM
    GW -->|set_config(app.*) → RLS| KB
    GW -->|set_config(app.*) → RLS| BizDB
    GW -->|presigned GET 60s| S3
    BFF --> Chat
    SFTPGo -->|S3 backend| S3
    SFTPGo -->|Event Manager| Ingest
    Ingest -->|GetObject| S3
    Ingest -->|embedding| LiteLLM
    Ingest -->|document_acl + chunks| KB
    Ingest --> AuthzDB
    BFF & AZ & LiteLLM --> Valkey
    GW & AZ & Ingest & BFF -->|SECURITY DEFINER 函式| Audit
    Audit -->|每日 jsonl.gz + manifest| AuditS3
    BFF & GW & AZ & LiteLLM -.->|OTLP 非同步| LF
```

> 顏色對應原架構圖：紫色＝執行路徑、綠色＝權限控制、灰色＝資料；橘色為本設計新增的橫切元件。

---

## 5. 元件職責

| 元件 | 層 | 職責 | 技術 | 持有的憑證 |
|---|---|---|---|---|
| React 前端 | UI | 對話、SSE 串流、高風險操作確認卡片、管理後台；只做顯示控制 | React 19 + Vite | 無（只有 httpOnly cookie） |
| **bff** | 執行路徑 | OIDC code flow、伺服器端 session、ADK runner、依角色載入工具、SSE、Langfuse root span | Go + adk-go | LiteLLM 虛擬金鑰 `bff`、Valkey、平台 PG `bff_svc`（只有 `chat.*`） |
| **litellm** | 執行路徑 | 所有 chat / embedding 的唯一出口；模型別名、fallback、虛擬金鑰、預算、rate limit | LiteLLM Proxy | **所有模型供應商金鑰**、`litellm_db`、Valkey |
| **gateway** | 執行路徑 | 驗 JWT → schema 驗證 → `/authorize` → 執行工具（RLS）→ 稽核；高風險工具的確認 nonce；rate limit | Go | 平台 PG `agent_gateway`、業務 PG `agent_gateway`、S3 唯讀 IAM role、LiteLLM 虛擬金鑰 `gateway` |
| **authz** | 權限控制 | 工具授權、即時 subject 解析、非 PG 資源檢查、權限管理 API | Go | 平台 PG `authz_svc`、Valkey |
| 身分提供者 | 權限控制 | OIDC；token 帶 `sub`、`roles`、`dept`、`tenant`；SCIM / webhook 同步到 `authz.subjects` | Keycloak / Entra / Cognito | — |
| 平台 PG | 權限控制 + 資料 + 橫切 | `authz`（真實來源）、`kb`（chunks + pgvector）、`chat`（ADK session）、`audit`（稽核） | PostgreSQL 18 + pgvector 0.8 | — |
| 業務 PG | 資料 | 既有業務資料，RLS 強制列級權限 | PostgreSQL（RDS） | — |
| **sftpgo** | 資料 | 人透過 SFTP / WebDAV / Web 上傳與瀏覽；S3 backend；Event Manager 觸發 ingest | SFTPGo 2.7 | S3 讀寫 IAM role |
| **ingest** | 資料 | HMAC 驗證事件 → 冪等（`s3_key + ETag`）→ 解析 → 切塊 → embedding → 單一 transaction 寫入 | Go | S3 唯讀 IAM role、平台 PG `ingest_svc`、LiteLLM 虛擬金鑰 `ingest` |
| Valkey | 橫切 | BFF session、`authz:tools:{sub}` 快取、`confirm:{nonce}`、`rl:*`、LiteLLM rate limit | ElastiCache for Valkey 9.1 | — |
| **langfuse** | 橫切 | 每個 agent session 的 trace；SSO；資料保護比照業務 DB | Langfuse v4（自架）+ ClickHouse | 自己的 PG / ClickHouse / S3 bucket |
| 稽核軌跡 | 橫切 | 標準欄位 + 異動前後值 + 事件；只能新增；每日封存到 Object Lock | PG `audit` schema + pgaudit + S3 | — |

**Repo 結構**（單一 Go module，多個 binary）：

```
agent-platform/
├── cmd/{bff,gateway,authz,ingest}/
├── internal/         # auth、db、audit、tools、llm（ADK ↔ LiteLLM 轉接）、otel
├── migrations/       # golang-migrate SQL
├── tools.yaml        # 工具註冊（PR 審核即變更流程）
├── deploy/litellm/config.yaml
└── web/              # React
```

---

## 6. 信任邊界與憑證

```mermaid
flowchart LR
    classDef exec fill:#eeedfd,stroke:#5b4fcf,stroke-width:2px,color:#2d2770
    classDef authz fill:#e3f3ec,stroke:#1e7a4e,stroke-width:2px,color:#0f4a2e
    classDef data fill:#f7f7f5,stroke:#8a8a8a,stroke-width:1.5px,color:#333
    classDef cross fill:#fff4e0,stroke:#c47f00,stroke-width:1.5px,color:#5a3a00
    classDef ext fill:#ffffff,stroke:#999,stroke-dasharray:4 3,color:#333

    subgraph Internet["不受信任：網際網路"]
        Browser(["瀏覽器<br/>只有 httpOnly cookie"]):::ext
        SFTPClient(["SFTP 客戶端"]):::ext
    end

    subgraph Edge["邊界"]
        ALB["ALB (HTTPS)"]:::ext
        NLB["NLB (SFTP)"]:::ext
    end

    subgraph NS["EKS namespace: agent-platform（NetworkPolicy 預設拒絕）"]
        direction TB
        bff["bff<br/>憑證：LiteLLM key(bff)、Valkey、PG bff_svc<br/><b>沒有任何業務資料憑證</b>"]:::exec
        gateway["gateway<br/>憑證：PG agent_gateway ×2、S3 唯讀、LiteLLM key(gateway)"]:::exec
        authz["authz<br/>憑證：PG authz_svc、Valkey"]:::authz
        ingest["ingest<br/>憑證：PG ingest_svc、S3 唯讀、LiteLLM key(ingest)"]:::data
        sftpgo["sftpgo<br/>憑證：S3 讀寫"]:::data
        litellm["litellm<br/>憑證：<b>所有供應商金鑰</b>、litellm_db、Valkey<br/>唯一可 egress 到模型供應商"]:::exec
        langfuse["langfuse<br/>只收 OTLP，不能主動連任何業務服務"]:::cross
    end

    subgraph Managed["AWS 託管服務（VPC 內）"]
        PlatformPG[("platform_db<br/>authz / kb / chat / audit")]:::data
        BizPG[("business_db")]:::data
        Valkey[("Valkey")]:::cross
        S3docs[("S3 docs")]:::data
        Bedrock["Bedrock<br/>VPC endpoint"]:::ext
    end

    subgraph AuditAcct["獨立 AWS 帳號"]
        S3audit[("S3 稽核封存<br/>Object Lock Compliance")]:::cross
    end

    IdP["IdP"]:::authz
    Gemini["Gemini API"]:::ext

    Browser --> ALB --> bff
    SFTPClient --> NLB --> sftpgo
    bff <-->|OIDC| IdP
    bff -->|mTLS / service token<br/>+ 使用者 Bearer| gateway
    bff --> authz
    bff --> litellm
    bff --> Valkey
    bff -->|chat.*| PlatformPG
    gateway -->|JWKS 自驗 JWT| IdP
    gateway --> authz
    gateway --> litellm
    gateway -->|RLS| PlatformPG
    gateway -->|RLS| BizPG
    gateway -->|presigned 60s| S3docs
    gateway --> Valkey
    authz --> PlatformPG
    authz --> Valkey
    ingest --> litellm
    ingest --> PlatformPG
    ingest --> S3docs
    sftpgo --> S3docs
    sftpgo -->|HMAC 簽章事件| ingest
    litellm --> Bedrock
    litellm --> Gemini
    litellm --> Valkey
    bff & gateway & authz & litellm -.->|OTLP| langfuse
    PlatformPG -->|每日封存 job| S3audit
```

**NetworkPolicy 允許清單**（其餘一律拒絕）：

| 來源 → 目的 | 允許 |
|---|---|
| ALB → bff；NLB → sftpgo | 對外入口只有這兩個 |
| bff → authz、gateway、litellm、Valkey、platform_db(`bff_svc`)、IdP | |
| gateway → authz、litellm、Valkey、platform_db(`agent_gateway`)、business_db(`agent_gateway`)、S3 docs、IdP(JWKS) | **只有 gateway 能連業務 PG** |
| authz → platform_db(`authz_svc`)、Valkey | |
| ingest → litellm、platform_db(`ingest_svc`)、S3 docs | |
| sftpgo → S3 docs、ingest | |
| litellm → Bedrock(VPC endpoint)、Gemini、Valkey、litellm_db | **只有 litellm 能 egress 到模型供應商** |
| 所有服務 → langfuse(OTLP) | langfuse **不得**主動連任何業務服務 |

憑證存放：AWS Secrets Manager + IRSA，每個 Pod 各自的 IAM role。詳見 `04-security.md`。

---

## 7. 資料流

### 7.1 一次對話（含 traceparent 與稽核寫入）

```mermaid
sequenceDiagram
    autonumber
    participant U as 使用者 (React)
    participant IdP as 身分提供者
    participant B as bff (ADK)
    participant V as Valkey
    participant Z as authz
    participant L as litellm
    participant G as gateway
    participant P as 平台 PG<br/>(authz + kb + audit)
    participant D as 業務 PG
    participant LF as langfuse

    rect rgb(240,240,250)
    note over U,B: 登入
    U->>B: GET /login
    B->>IdP: Authorization Code + PKCE
    IdP-->>B: id/access/refresh token
    B->>V: SET sess:{id}（token 以 KMS data key 加密）
    B-->>U: Set-Cookie: HttpOnly → Secure → SameSite=Lax
    end

    rect rgb(240,248,244)
    note over U,LF: 一個 chat turn = 一個 trace
    U->>B: POST /chat (cookie)
    B->>B: 產生 request_id (UUIDv7)、root span<br/>langfuse.session.id=chat_id, user.id=sub
    B->>Z: GET /v1/tools/allowed (Bearer)
    Z->>V: GET authz:tools:{sub}
    alt 快取未命中 / Valkey 掛掉
        Z->>P: 查 subject_roles × role_permissions
    end
    Z-->>B: ["search_docs", ...]
    B->>L: chat.completions（model=agent-default, user=sub,<br/>只有允許的工具, traceparent, X-Request-ID）
    L-->>B: function_call search_docs{query}
    B->>G: POST /tools/search_docs<br/>Authorization: Bearer <使用者 token><br/>traceparent, X-Request-ID
    G->>G: 驗 JWT (JWKS) → JSON Schema 驗證參數
    G->>Z: POST /v1/authorize {tool, action}
    Z->>P: 即時查 subjects / roles（不走快取）
    Z-->>G: allow + subject{id, tenant, dept_ids}
    G->>L: embeddings(query)（traceparent）
    G->>P: BEGIN → audit.set_context(...)<br/>SET LOCAL hnsw.iterative_scan<br/>SELECT ... FROM kb.chunks ORDER BY embedding <=> $1 LIMIT 8<br/>（RLS JOIN authz.document_acl）
    G->>P: INSERT audit.events (category=access, resource_ids=[doc_id...])
    P-->>G: COMMIT → 有權限的 chunks
    G-->>B: 結果（≤ 50KB）
    B->>L: function_response
    L-->>B: 回答（含引用 doc_id）
    B-->>U: SSE 串流
    end

    par 非同步
        B--)LF: OTLP spans
        G--)LF: OTLP spans（authz.authorize, pg.vector_search）
        L--)LF: OTLP generation（tokens、cost）
    end

    rect rgb(255,248,235)
    note over U,D: 高風險工具（risk: high）
    L-->>B: function_call refund_order{order_id, amount}
    B->>G: POST /tools/refund_order
    G->>Z: /authorize → allow
    G->>V: SET confirm:{nonce} {sub}:{args_sha256} NX EX 300
    G-->>B: {status: confirmation_required, nonce}
    B-->>U: 確認卡片（工具、參數）
    U->>B: 使用者按下確認 + nonce（前端直接送，LLM 無法代為）
    B->>G: POST /tools/refund_order/confirm {nonce}
    G->>V: GETDEL confirm:{nonce} → 比對 sub + 參數雜湊
    G->>D: BEGIN → audit.set_context(approval_id, reason)<br/>set_config(app.*) → UPDATE orders（RLS）<br/>trigger → audit.record_changes
    G->>P: INSERT audit.events (category=change) 同一 request_id
    G-->>B: 成功
    end
```

### 7.2 文件匯入

```mermaid
flowchart LR
    classDef data fill:#f7f7f5,stroke:#8a8a8a,stroke-width:1.5px,color:#333
    classDef exec fill:#eeedfd,stroke:#5b4fcf,stroke-width:2px,color:#2d2770
    classDef authz fill:#e3f3ec,stroke:#1e7a4e,stroke-width:2px,color:#0f4a2e
    classDef cross fill:#fff4e0,stroke:#c47f00,stroke-width:1.5px,color:#5a3a00

    U(["使用者<br/>SFTP / WebDAV / WebClient(OIDC)"]):::data
    SG["sftpgo"]:::data
    S3[("S3 docs bucket<br/>/{tenant}/dept/{dept_id}/...<br/>/{tenant}/users/{sub}/...")]:::data
    IN["ingest"]:::data
    L["litellm<br/>embedding 別名"]:::exec
    PG[("平台 PG")]:::authz
    AUD[("audit.events<br/>category=access<br/>action=file.upload")]:::cross
    FAIL[("kb.ingest_failures")]:::data

    U -->|上傳 / 刪除 / 改名| SG
    SG -->|S3 backend 寫入| S3
    SG -->|Event Manager HTTP action<br/>HMAC 簽章| IN
    IN -->|驗 HMAC| IN
    IN -->|冪等鍵 s3_key + ETag| IN
    IN -->|GetObject| S3
    IN -->|解析 PDF / DOCX / TXT → 切塊| IN
    IN -->|embeddings| L
    IN -->|單一 transaction：<br/>upsert authz.document_acl<br/>（首次依路徑推導 ACL，之後不覆蓋）<br/>DELETE 舊 kb.chunks → INSERT 新 chunks| PG
    IN -->|同一 transaction| AUD
    IN -.->|重試仍失敗| FAIL
```

- 刪除事件：刪除 `authz.document_acl` → `kb.chunks` 透過 `ON DELETE CASCADE` 一併刪除。
- 改名事件：更新 `s3_key`；ACL 不變（管理後台改的 ACL 以 DB 為準）。
- SFTPGo 資料夾權限只管「人能不能上傳／瀏覽」；Agent 讀取權限由 `authz.document_acl` 決定，兩者共用同一套路徑慣例。

### 7.3 原文下載（非 PG 資源）

使用者點擊引用 → bff → gateway → `authz /v1/check {resource_ids:[doc_id]}` → 通過後簽發 **60 秒** S3 presigned GET → 寫入 `audit.events (action=document.download)`。Agent 路徑完全不經過 sftpgo。

---

## 8. 身分傳遞

```mermaid
flowchart LR
    classDef ok fill:#e3f3ec,stroke:#1e7a4e,color:#0f4a2e
    classDef no fill:#fde8e8,stroke:#c0392b,color:#6b1a12

    T["使用者 token<br/>(IdP 簽發)"]:::ok
    V[("Valkey session<br/>KMS 加密")]:::ok
    Ctx["Go context.Context<br/>(HTTP middleware → 工具函式)"]:::ok
    Hdr["Authorization: Bearer<br/>(bff → gateway)"]:::ok
    JWKS["gateway 自驗 JWKS"]:::ok
    Sub["authz 即時解析 subject<br/>(roles/depts 以 PG 為準)"]:::ok
    RLS["set_config(app.*, true)<br/>→ RLS"]:::ok

    Browser["瀏覽器"]:::no
    Prompt["LLM context / prompt"]:::no
    State["ADK session state"]:::no
    Args["工具參數<br/>(user_id / dept / role / tenant)"]:::no
    Body["request body 的 userID"]:::no

    T --> V --> Ctx --> Hdr --> JWKS --> Sub --> RLS
    T -. 絕不出現在 .-> Browser
    T -. 絕不出現在 .-> Prompt
    T -. 絕不出現在 .-> State
    Sub -. 絕不來自 .-> Args
    Sub -. 絕不來自 .-> Body
```

規則：
1. **瀏覽器拿不到 token**：bff 跑 OIDC code flow，token 存 Valkey（`sess:{id}`，TTL 與 refresh token 一致，KMS data key 加密），前端只有 `HttpOnly; Secure; SameSite=Lax` cookie。
2. **LLM context 裡沒有 token**，也不放進 ADK session state；只透過 `context.Context` 傳遞。
3. ADK runner 的 `userID` 一律取自已驗證的 session，絕不從 request body 讀取。
4. gateway **自己驗 JWT**（JWKS），不採信 bff 宣稱的身分；bff ↔ gateway 之間另以 mTLS 或 service token 確認呼叫方。
5. 角色與部門以 `authz` 表為準，token claims 只用來識別人；token 未過期但人已降權也立即生效。
6. 工具 input schema 禁止身分欄位，載入 `tools.yaml` 時直接拒絕。
7. P2：gateway 往下游改用 Token Exchange（RFC 8693）換成短效、限定 audience 的 token。

---

## 9. Agent 編排（Google ADK + LiteLLM）

```mermaid
flowchart TB
    classDef exec fill:#eeedfd,stroke:#5b4fcf,stroke-width:2px,color:#2d2770
    classDef authz fill:#e3f3ec,stroke:#1e7a4e,stroke-width:2px,color:#0f4a2e

    subgraph BFF["bff 程序內"]
        Runner["ADK runner<br/>userID = session.UserID<br/>sessionID = chat_id"]:::exec
        Agent["llmagent doc_assistant<br/>instruction + agentAllow 白名單<br/>model = agent-default（別名）"]:::exec
        TS["userToolset（動態）<br/>Tools(ctx) = agentAllow ∩ authz.AllowedTools(token)"]:::exec
        RT["RemoteTool<br/>參數原封不動 POST 到 gateway"]:::exec
        Adapter["internal/llm<br/>實作 model.LLM<br/>openai-go/v3 → LiteLLM"]:::exec
        Guard["BeforeToolCallback<br/>每輪 ≤ 20 次工具呼叫"]:::exec
        Sess["PG session.Service<br/>chat schema（自行實作，含稽核欄位）"]:::exec
    end
    AZ["authz"]:::authz
    L["litellm"]:::exec
    G["gateway"]:::exec

    Runner --> Agent --> TS
    TS -->|每次 invocation| AZ
    TS --> RT --> G
    Agent --> Adapter --> L
    Agent --> Guard
    Runner --> Sess
```

- **每個 Agent** = `instruction + 工具上限白名單 + 模型別名`。實際可用工具 = Agent 白名單 ∩ 使用者被允許的工具，每次呼叫重新計算。
- **ADK 工具只負責轉送**：bff 沒有任何資料庫（除 `chat.*`）或 S3 憑證。
- **模型一律經 LiteLLM**：adk-go v1.10.0 只內建 `gemini`、`apigee`；自寫約 200 行的 `model.LLM` 轉接層，待官方 `openaimodel` 發布後替換（`adr/0006`）。換模型 = 改 `deploy/litellm/config.yaml`，不改程式碼。
- **多 Agent**：ADK sub-agents 各自套用同一個 userToolset，權限不因委派而擴大。
- 檢索內容只放在 function response，絕不拼進 instruction。
- `telemetry.WithGenAICaptureMessageContent(false)`：generation 內容由 LiteLLM 記錄，避免 Langfuse 重複計算。

---

## 10. 失敗模式

| 情境 | 行為 | 類型 |
|---|---|---|
| authz 掛掉 | gateway fail closed；ADK Toolset 回錯誤，Agent 告知暫時無法存取 | fail closed |
| 平台 PG 掛掉 | 權限、檢索、稽核都無法使用 → 全部 fail closed（RDS Multi-AZ 自動切換） | fail closed |
| 稽核寫入失敗 | 該操作失敗並回錯誤；不允許無稽核的資料存取或異動 | fail closed |
| 每日封存 job 失敗 | 熱資料仍在 PG，不影響服務；告警重跑；partition 未確認封存前不得 drop | 降級 |
| Valkey 掛掉 | 工具清單改查 PG（不影響正確性）；session 與 nonce 不可用 → 重新登入、高風險操作暫停 | 部分降級 / fail closed |
| LiteLLM 掛掉 | 對話與向量檢索都不可用 → 「AI 服務暫時無法使用」；≥ 2 副本 + 每個別名設 fallback | 不可用 |
| 上游模型供應商故障 | LiteLLM 依 fallback 切換（Bedrock Claude → Gemini） | 自動切換 |
| Langfuse 掛掉 | **不影響服務**：OTel 非同步批次，佇列滿就丟棄並記 metric；稽核以 `audit.*` 為準 | 無影響 |
| SFTPGo 掛掉 | 只影響上傳／瀏覽；Agent 檢索與原文下載不受影響 | 局部 |
| ingest 失敗 | SFTPGo event 重試；仍失敗寫入 `kb.ingest_failures`，管理後台手動重跑 | 可重試 |
| token 過期 | bff 用 refresh token 自動換發；失敗導回登入 | 自動 |
| 使用者被停權 | `subjects.disabled=true` → 下一次查詢 RLS 立即拒絕 | 即時 |
| Prompt injection（「用 admin 身分查」） | 參數 schema 沒有身分欄位；gateway 只認 JWT | 設計免疫 |
| 工具 SQL 漏寫 WHERE | RLS 擋住 | 第三道防線 |
| 連線池殘留身分 | 一律 `set_config(..., is_local=true)`，transaction 結束即清除 | 設計免疫 |

---

## 11. 部署架構（AWS）

```mermaid
flowchart TB
    classDef exec fill:#eeedfd,stroke:#5b4fcf,stroke-width:2px,color:#2d2770
    classDef authz fill:#e3f3ec,stroke:#1e7a4e,stroke-width:2px,color:#0f4a2e
    classDef data fill:#f7f7f5,stroke:#8a8a8a,stroke-width:1.5px,color:#333
    classDef cross fill:#fff4e0,stroke:#c47f00,stroke-width:1.5px,color:#5a3a00
    classDef aws fill:#fdf6ec,stroke:#e08a00,stroke-width:1px,color:#333

    Internet(["Internet"])

    subgraph Acct["AWS 主帳號 · ap-northeast-1"]
        subgraph VPC["VPC"]
            ALB["ALB (HTTPS, WAF)"]:::aws
            NLB["NLB (SFTP :22)"]:::aws
            subgraph EKS["EKS · namespace agent-platform"]
                bff["bff<br/>Deployment + HPA"]:::exec
                gw["gateway<br/>Deployment + HPA"]:::exec
                az["authz<br/>Deployment ≥2"]:::authz
                ing["ingest<br/>Deployment + HPA"]:::data
                sg["sftpgo<br/>Deployment"]:::data
                ll["litellm<br/>Deployment ≥2 + HPA<br/>image 以 digest 鎖定"]:::exec
                lfw["langfuse web + worker<br/>Helm langfuse-2.2.6"]:::cross
            end
            subgraph RDS["RDS PostgreSQL 18（Multi-AZ, pgaudit）"]
                pdb[("platform_db<br/>authz / kb / chat / audit<br/>pgvector 0.8<br/>r7g.2xlarge 起")]:::data
                bdb[("business_db<br/>既有")]:::data
                ldb[("litellm_db")]:::data
            end
            lfpg[("RDS PG<br/>langfuse 專用")]:::cross
            ch[("ClickHouse<br/>EKS 自架 or ClickHouse Cloud")]:::cross
            vk[("ElastiCache Valkey 9.1<br/>Multi-AZ · TLS + AUTH")]:::cross
            vpce["VPC endpoints<br/>Bedrock · S3 · Secrets Manager · KMS"]:::aws
        end
        s3docs[("S3 docs<br/>private · SSE-KMS · versioning")]:::data
        s3lf[("S3 langfuse<br/>lifecycle 90d")]:::cross
        sm["Secrets Manager + KMS<br/>IRSA：每個 Pod 各自 IAM role"]:::aws
        cw["CloudWatch Logs<br/>pgaudit · EKS audit · ALB access"]:::aws
    end

    subgraph AuditAcct["AWS 稽核帳號（獨立）"]
        s3audit[("S3 稽核封存<br/>Object Lock Compliance · 7 年")]:::cross
        ct[("CloudTrail org trail<br/>Object Lock")]:::cross
    end

    IdP["IdP<br/>Keycloak / Entra / Cognito"]:::authz
    Gemini["Gemini API"]

    Internet --> ALB --> bff
    Internet --> NLB --> sg
    bff & gw & az & ing --> pdb
    gw --> bdb
    ll --> ldb
    bff & gw & az & ll --> vk
    ll --> vpce --> Gemini
    gw & ing & sg --> s3docs
    lfw --> lfpg & ch & s3lf
    bff & gw & az & ll -.->|OTLP| lfw
    pdb -->|每日封存 job| s3audit
    cw --> s3audit
    Acct -.-> ct
    bff <-.-> IdP
    EKS -.-> sm
```

**平台 PG 的 DB 角色**（最小權限）：

| 角色 | 權限 |
|---|---|
| `authz_svc` | `authz.*` 讀寫 |
| `agent_gateway` | `kb.chunks` SELECT（受 RLS）、`authz.document_acl` / `authz.subjects` SELECT；`audit.*` 僅能透過 `SECURITY DEFINER` 函式寫入；`NOSUPERUSER NOBYPASSRLS` |
| `ingest_svc` | `kb.*` 讀寫、`authz.document_acl` 讀寫（BYPASSRLS，僅限寫入路徑） |
| `bff_svc` | `chat.*` 讀寫 |
| `audit_owner` | 擁有 `audit` schema 與 trigger function；應用程式角色無直接權限 |
| `auditor` | `audit.*` SELECT |

維運程序（備份、封存 job、升級、事故處理）見 `07-operations.md`。

---

## 12. 容量假設與效能

| 項目 | 假設 / 目標 | 依據 |
|---|---|---|
| 向量量級 | 1000 萬 chunks × 1024 維 ≈ 40 GB 向量 + 同等大小 HNSW 索引 | RDS `r7g.2xlarge`（64 GB）起跳 |
| 檢索延遲 | P95 < 200 ms（含 RLS） | 超過且調校無效 → §13 退場 |
| RLS + HNSW | `hnsw.iterative_scan = relaxed_order`，確保可見比例 1% 時 top-8 仍回滿 | pgvector ≥ 0.8 |
| 讀寫分離 | 檢索可走 read replica（ACL 複製延遲通常 < 1 s）；嚴格一致時讀 primary | |
| 每輪工具呼叫 | ≤ 20 次 | `BeforeToolCallback` |
| 工具結果 | ≤ 50 KB，超過截斷並標註 | gateway |
| 使用者 rate limit | 例：每分鐘 20 次 LLM 請求（LiteLLM）；每工具每分鐘 N 次（gateway + Valkey） | |
| 稽核熱資料 | PG 保留 13 個月（月 partition） | 封存確認後才 detach |
| Langfuse | prod trace 保留 90 天 | ClickHouse TTL + S3 lifecycle |

P1 壓測計畫：100 萬 chunks，可見比例 1% / 10% / 100%，量測 P50 / P95 與 `EXPLAIN ANALYZE` 是否走 HNSW。

---

## 13. 未來演進

| 觸發條件 | 演進 | 影響範圍 |
|---|---|---|
| chunks > ~5000 萬，或 P95 > 200 ms 且調校無效 | 向量拆到獨立 instance（Milvus 等），ACL 複製到 chunks，**恢復原圖的 outbox + 同步 worker + 授權服務最終檢查** | 只動 gateway 的檢索實作與 ingest 寫入；authz API 不變 |
| 需要「文件分享給某人的主管」等關係式權限 | 導入 OpenFGA（ReBAC），`/authorize`、`/check` 改查 OpenFGA；RLS policy 改為查快取的關係表 | authz、RLS policy |
| ingest 事件量大 / 需要重試佇列 | SFTPGo → SQS → ingest | ingest |
| adk-go 正式發布 `openaimodel` | 刪除 `internal/llm` 自寫轉接層 | bff |
| 需要混合檢索 | pgvector + PG 全文搜尋（`tsvector`）RRF 融合，同一 RLS | gateway、kb schema |
| 多 Agent 協作 | ADK sub-agents，每個 sub-agent 套同一 userToolset | bff |
| 法規要求逐筆不可否認 | RFC 3161 可信時間戳對每日 manifest 簽章 | 封存 job |
| 多區域 | 平台 PG 跨區 read replica + 區域性 Valkey；稽核封存帳號不變 | 全部 |

---

## 附錄 A：分階段交付摘要

| 階段 | 範圍 | 驗收 |
|---|---|---|
| P0（2 週） | OIDC + bff session、ADK 單一 Agent + 動態 Toolset、LiteLLM + 轉接層、Langfuse + OTel、authz、gateway、一個業務 PG 工具 + RLS、稽核三層 + CI 檢查、React 對話頁 | 不同部門問同一問題拿到不同資料；SQL 漏 WHERE 仍被 RLS 擋；Langfuse 看到完整 LLM → 工具 → DB 樹且 generation 不重複 |
| P1（2 週） | SFTPGo + S3 + ingest、pgvector 檢索 + chunks RLS、引用連結 + presigned URL | 改 ACL 後下一次搜尋立即反映 |
| P2（2 週） | 高風險工具 + 確認卡片、Token Exchange、管理後台（稽核查詢 + 雙人控管）、S3 Object Lock 封存 + 雜湊鏈、pgaudit、Langfuse score + dataset | LLM 無法自行完成退款 |
| 之後 | 多 Agent、ReBAC、混合檢索、SQS、評測 | 依需求 |

## 附錄 B：版本基準（2026-11-25）

Go 1.27.4 · PostgreSQL 18.6（RDS）· pgvector 0.8.x · Valkey 9.1（ElastiCache）· SFTPGo 2.7.6 · LiteLLM 1.111.0 · Langfuse v4.86.0 · adk-go v1.10.0 · React 19.3.1。完整清單與注意事項見 `DESIGN.md` §16。
