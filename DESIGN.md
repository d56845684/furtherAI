# Agent Platform 設計（基於 RBAC + 資料權限架構）

> 來源架構：`agent_rbac_data_permission_architecture.png`
> 技術棧：**Go 後端、PostgreSQL + pgvector、Valkey 快取、React 前端、Google ADK (adk-go)、LiteLLM（AI gateway）、Langfuse（可觀測性）、文件存 SFTPGo + AWS S3**
> 核心原則：**Agent（LLM）不是權限主體，使用者才是。** LLM 只能「提議」呼叫工具；身分與權限一律在 LLM 之外強制執行。

---

## 0. 與原架構圖的差異

| 原架構圖 | 本設計 | 原因 |
|---|---|---|
| Milvus（向量 + 屬性**副本**） | **pgvector**，與權限資料放在同一個 PG | 向量和 ACL 在同一個 DB → 用 RLS 直接 JOIN 權限真實來源，**沒有副本、沒有最終一致的問題** |
| 同步 worker + outbox 事件 | **移除** | 沒有副本就不需要同步；改權限 = 一個 transaction，commit 後立即生效 |
| 授權服務「最終檢查」 | 文件檢索由 RLS 強制執行；`/check` 保留給非 PG 資源（S3 原文下載） | 查詢結果本身就已經過權限過濾 |
| （圖中沒有） | **LiteLLM** AI gateway：所有 LLM / embedding 呼叫的唯一出口 | 模型抽換、金鑰集中、成本與 rate limit 控管 |
| （圖中沒有） | **Langfuse**：每個 agent session 的完整 trace | 除錯、成本、品質評估、稽核補充 |

> 若之後向量量級超過單一 PG 能負荷（約數千萬 chunks 以上），再把向量拆到獨立 instance，屆時恢復原圖的 outbox + 同步 worker + 最終檢查模式（見 §8.4）。

---

## 1. 目標與非目標

**目標**
- 多個 Agent 共用同一個平台：同一套登入、工具註冊、權限、稽核。
- 列級資料權限：業務 PG 與向量 chunks 都用 Row-Level Security；S3 原文透過閘道簽發的短效 URL 存取。
- 撤權**立即**生效（同一個 transaction commit 後）。
- Prompt injection 無法提權：工具參數裡永遠沒有身分欄位。

**非目標（MVP 不做）**
- 自建 IdP（用 Keycloak / Entra ID / Okta / Cognito）。
- ReBAC 關係式權限（先做 RBAC + 部門 + 資源 ACL；真的需要時再導入 OpenFGA）。
- 多區域部署。

---

## 2. 元件總覽

| 元件 | 層 | 職責 | 技術 |
|---|---|---|---|
| Web 前端 | UI | 對話、串流回應、高風險操作確認卡片、權限管理後台 | React + Vite，SSE |
| BFF / 編排層 | 執行路徑 | OIDC 登入（cookie session）、ADK runner、**依角色載入工具** | Go + adk-go |
| 身分提供者 | 權限控制 | OIDC，token 帶 `sub`、`roles`、`dept`、`tenant` | Keycloak / Entra / Cognito |
| 工具閘道 | 執行路徑 | 唯一能碰資料的服務；驗 token、呼叫授權服務、執行工具、寫稽核 | Go |
| 授權服務 | 權限控制 | 工具授權、範圍解析、非 PG 資源的檢查、權限管理 API | Go |
| **平台 PG** | 權限控制 + 資料 | `authz` schema：權限**唯一真實來源**；`kb` schema：文件 chunks + 向量（pgvector） | PostgreSQL 18 + pgvector |
| 文件儲存 | 資料 | 使用者上傳／瀏覽文件；後端為 S3 | SFTPGo（S3 backend）+ AWS S3 |
| 文件匯入 (ingest) | 資料 | 收 SFTPGo 事件 → 解析、切塊、embedding → 寫入平台 PG | Go |
| 業務 PG | 資料 | 業務資料，RLS 強制列級權限 | PostgreSQL（RDS，既有） |
| AI gateway | 執行路徑 | 所有 chat / embedding 呼叫的唯一出口；模型別名、fallback、虛擬金鑰、預算、rate limit | LiteLLM Proxy |
| 可觀測性 | 橫切 | 每個 agent session 的 trace：LLM 呼叫、工具呼叫、延遲、token、成本、使用者回饋 | Langfuse（自架）+ OpenTelemetry |
| 快取 | 橫切 | BFF session、工具清單快取、確認 nonce、rate limit、LiteLLM rate limit | Valkey（ElastiCache for Valkey） |
| 稽核軌跡 | 橫切 | 標準紀錄欄位、資料異動前後值、登入／讀取／拒絕／管理事件；不可竄改、依法保存（§12） | PG `audit` schema（trigger + 事件表）+ S3 Object Lock 封存 + pgaudit，可再接 SIEM |

**Repo 結構**：單一 Go module，多個 binary。

```
agent-platform/
├── cmd/
│   ├── bff/          # OIDC + ADK runner + SSE
│   ├── gateway/      # 工具閘道
│   ├── authz/        # 授權服務
│   └── ingest/       # SFTPGo 事件 → 切塊/向量化
├── internal/         # 共用：auth、db、audit、tools、llm（ADK ↔ LiteLLM 轉接）、otel
├── migrations/       # golang-migrate SQL
├── tools.yaml        # 工具註冊
├── deploy/litellm/config.yaml   # 模型別名與路由
└── web/              # React
```

Go 依賴保持精簡：stdlib `net/http` 路由、`pgx/v5`、`pgvector-go`、`sqlc`、`coreos/go-oidc/v3`、`aws-sdk-go-v2`、`valkey-go`、`google.golang.org/adk`、`openai-go/v3`（呼叫 LiteLLM）、`go.opentelemetry.io/otel`。版本見 §16。

---

## 3. 請求流程

```mermaid
sequenceDiagram
    participant U as 使用者 (React)
    participant IdP as 身分提供者
    participant B as BFF / ADK 編排層
    participant L as LiteLLM
    participant LF as Langfuse
    participant G as 工具閘道
    participant Z as 授權服務
    participant P as 平台 PG (authz + kb/pgvector)
    participant D as 業務 PG
    participant S as S3

    U->>B: 登入
    B->>IdP: OIDC Authorization Code + PKCE
    IdP-->>B: tokens（存在 Valkey session）
    B-->>U: httpOnly session cookie
    U->>B: POST /chat (cookie)
    B->>Z: 允許的工具？（Valkey 快取 30s）
    Z-->>B: 工具清單
    B->>L: ADK：instruction + 只有允許的工具（OpenAI 相容 API + traceparent）
    L-->>B: function_call search_docs{query}
    B->>G: POST /tools/search_docs  Authorization: Bearer <使用者 token> + traceparent
    G->>G: 驗 JWT 簽章 / 過期
    G->>Z: 這個人能用 search_docs 嗎？
    Z-->>G: allow
    G->>L: embedding(query)
    G->>P: set_config(app.user_id) → 向量搜尋（RLS 依 authz 表即時過濾）
    P-->>G: 有權限的 chunks
    G->>D: 業務查詢：set_config(app.*) → RLS
    G-->>B: 結果
    B->>L: function_response
    L-->>B: 回答（附引用 doc_id）
    B-->>U: SSE 串流
    B--)LF: OTLP spans（非同步批次）
    G--)LF: OTLP spans
    L--)LF: OTLP spans（token、成本）
    U->>B: 點擊引用
    B->>G: 取得原文
    G->>Z: /check doc_id
    G->>S: presigned GET（60 秒）
```

### 三道防線（缺一不可）
1. **工具可見性**（ADK Toolset）：LLM 看不到沒權限的工具。這是 UX + 減少攻擊面，**不是**安全邊界。
2. **工具閘道 + 授權服務**：每次呼叫都自己驗 token、自己問授權，不信任編排層。這才是安全邊界。
3. **資料層強制**：平台 PG 與業務 PG 的 RLS、S3 bucket 只允許閘道的 IAM role 讀取。閘道某個工具寫錯 SQL，RLS 一樣擋得住。

---

## 4. 身分傳遞

- **瀏覽器拿不到 token。** BFF 跑 OIDC code flow，token 存在伺服器端 session（Valkey，key=`sess:{id}`，TTL 與 refresh token 一致；token 以 KMS data key 加密後存放）。前端只拿到 `HttpOnly; Secure; SameSite=Lax` cookie。
- **LLM context 裡沒有 token。** 也**不放進 ADK session state**（state 會持久化，也可能被 instruction 模板帶進 prompt）。token 只透過 Go `context.Context` 從 HTTP middleware 傳到工具函式。
- ADK runner 的 `userID` 一律取自已驗證的 session，**絕不**從 request body 讀取。
- BFF 呼叫閘道時帶使用者的 access token；閘道**自己驗 JWT**（JWKS），不採信 BFF 宣稱的身分。BFF ↔ 閘道之間另外用 mTLS 或 service token 確認呼叫方是 BFF。
- P2：閘道往下游改用 Token Exchange（RFC 8693）換成短效、限定 audience 的 token。
- 工具 input schema **禁止**出現 `user_id`、`dept`、`role`、`tenant` 這類欄位；載入 `tools.yaml` 時就直接拒絕。

---

## 5. Agent 編排層（Google ADK, Go）

每個 Agent = `instruction + 工具上限白名單 + 模型`。實際可用的工具 = Agent 白名單 ∩ 使用者被允許的工具，透過**動態 Toolset**在每次呼叫時計算：

```go
// 示意：實際 API 依 adk-go v1.10.0 godoc 調整
type userToolset struct {
	agentAllow map[string]bool // 這個 Agent 的工具上限
	authz      *authz.Client
	gw         *gateway.Client
}

func (t *userToolset) Name() string { return "user-tools" }

func (t *userToolset) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	allowed, err := t.authz.AllowedTools(ctx, auth.TokenFrom(ctx)) // fail closed
	if err != nil {
		return nil, err
	}
	var out []tool.Tool
	for _, name := range allowed {
		if t.agentAllow[name] {
			out = append(out, t.gw.RemoteTool(name)) // 呼叫 = 轉送到閘道
		}
	}
	return out, nil
}

a, _ := llmagent.New(llmagent.Config{
	Name:        "doc_assistant",
	Model:       model,
	Instruction: "你是公司內部文件助理……",
	Toolsets:    []tool.Toolset{&userToolset{...}},
})
r, _ := runner.New(runner.Config{AppName: "agent-platform", Agent: a, SessionService: pgSessions})
// userID 來自 cookie session，不是 request body
events := r.Run(ctxWithToken, sess.UserID, sess.ChatID, userMsg, agent.RunConfig{StreamingMode: agent.StreamingModeSSE})
```

- **ADK 工具只負責轉送**：`RemoteTool` 把 LLM 產生的參數原封不動 POST 到閘道；編排層本身沒有任何資料庫或 S3 憑證。
- **Session service**：ADK 的對話紀錄存在平台 PG（`chat` schema），以 `user_id` 隔離。
- **模型**：一律經過 LiteLLM（§17）。ADK 這邊只需要一個實作 `model.LLM`、呼叫 OpenAI 相容 API 的轉接層（`internal/llm`，用 `openai-go/v3` 指向 LiteLLM，約 200 行）。
  - ponytail：當初 adk-go v1.10.0 只內建 `gemini` 與 `apigee` 兩種模型所以自寫轉接層；v2.10.0（P48）已內建 `model/openaimodel`，尚未改用——換之前要確認它涵蓋現有轉接層的串流、後備模型與外部模型分流。
  - Agent 設定只寫 LiteLLM 的**模型別名**（例如 `agent-default`），換模型＝改 LiteLLM config，不用改程式碼。
- **護欄**：`BeforeToolCallback` 限制每輪最多 20 次工具呼叫；多 Agent 時用 ADK sub-agents，每個 sub-agent 各自套用同一個 userToolset（權限不因委派而擴大）。
- 檢索到的內容只放在 function response，絕不拼進 instruction。

---

## 6. 授權服務

### 6.1 API

```http
GET  /v1/tools/allowed                     (Bearer token)
  → { "tools": ["search_docs", "query_orders"] }

POST /v1/authorize
  { "tool": "search_docs", "action": "read" }
  → { "allow": true, "subject": { "id": "u_123", "tenant": "t1", "dept_ids": ["sales"] } }

POST /v1/check                              # 給非 PG 資源用（S3 原文下載）
  { "action": "read", "resource_type": "document", "resource_ids": ["d1","d2"] }
  → { "allowed": ["d1"] }
```

- 主體一律從 token 的 `sub` 取得；**角色與部門以 `authz` 表為準**，不採信 token claims（token 還沒過期但人已被降權，也要立刻生效）。IdP 若是部門的真實來源，就用 SCIM / webhook 同步進 `authz.subjects`。
- **快取只用在工具清單**：`authz:tools:{sub}` 存 Valkey，TTL 30 秒，權限變更 commit 後主動 `DEL`。最壞情況是 LLM 多看到一個工具 30 秒，但 `/authorize` 與 RLS 都**不走快取**，所以不會越權。
- Valkey 掛掉時直接查 PG（降級，不是拒絕）。
- 任何錯誤一律 **fail closed**。

### 6.2 平台 PG：`authz` schema

> 以下 DDL 為概念示意，省略 §12.2 的標準稽核欄位與 `audit.enable()`；**可執行的完整版本在 `migrations/`**（已在 PG 18 + pgvector 0.8 實測），以 migration 為準。

```sql
CREATE SCHEMA authz;

CREATE TABLE authz.subjects (
  id         text PRIMARY KEY,           -- IdP sub
  tenant_id  text NOT NULL,
  dept_ids   text[] NOT NULL DEFAULT '{}',
  disabled   boolean NOT NULL DEFAULT false
);
CREATE TABLE authz.roles (id text PRIMARY KEY, tenant_id text NOT NULL);
CREATE TABLE authz.subject_roles (
  subject_id text REFERENCES authz.subjects, role_id text REFERENCES authz.roles,
  PRIMARY KEY (subject_id, role_id)
);
CREATE TABLE authz.role_permissions (
  role_id text REFERENCES authz.roles,
  tool    text NOT NULL,                 -- 'search_docs'
  action  text NOT NULL CHECK (action IN ('read','write')),
  PRIMARY KEY (role_id, tool, action)
);

-- 文件 ACL：權限的真實來源
CREATE TABLE authz.document_acl (
  doc_id       uuid PRIMARY KEY,
  tenant_id    text NOT NULL,
  s3_key       text NOT NULL UNIQUE,
  allow_depts  text[] NOT NULL DEFAULT '{}',
  allow_users  text[] NOT NULL DEFAULT '{}'
);
```

---

## 7. 文件儲存：SFTPGo + S3

```mermaid
flowchart LR
    U[使用者 SFTP / WebDAV / Web] --> SG[SFTPGo]
    SG -->|S3 backend| S3[(S3 bucket<br/>private, SSE-KMS)]
    SG -->|Event Manager<br/>upload / delete / rename| IN[ingest]
    IN -->|GetObject| S3
    IN -->|一個 transaction：<br/>document_acl + chunks + embedding| PP[(平台 PG<br/>pgvector)]
    GW[工具閘道] -->|/check 通過後 presigned GET 60s| S3
```

- **人透過 SFTPGo 上傳、瀏覽**；SFTPGo 的 WebClient 接同一個 IdP（OIDC）登入。
- **Agent 不經過 SFTPGo**：檢索直接查 pgvector；需要原文時，閘道在 `/check` 通過後對 S3 簽發 60 秒的 presigned URL。
- **S3**：bucket 封鎖所有公開存取、SSE-KMS 加密、開啟 versioning。bucket policy 只允許兩類 IAM role：SFTPGo（讀寫）、閘道 + ingest（唯讀）。
- **ACL 由路徑推導，`authz` 表為準**：
  - 資料夾慣例：`/{tenant}/dept/{dept_id}/...` → `allow_depts=[dept_id]`；`/{tenant}/users/{sub}/...` → `allow_users=[sub]`。
  - ingest 在**第一次建立** `document_acl` 時套用路徑預設值；之後在管理後台改的 ACL 以 DB 為準，ingest 不會覆蓋。
  - SFTPGo 的資料夾權限只控制「人能不能上傳／瀏覽」，與 Agent 讀取權限分開；兩邊用同一套資料夾慣例，避免語意分歧。
- **ingest 流程**：SFTPGo Event Manager 送 HTTP action（`upload`、`delete`、`rename`）→ ingest 用 HMAC 驗證來源 → 冪等處理（以 `s3_key + ETag` 為 key）→ 解析（PDF/DOCX/TXT）→ 切塊 → embedding → **單一 transaction** 寫入 `document_acl` 與 `kb.chunks`（先刪舊 chunks 再寫入新的）。刪除事件會刪掉 `document_acl`，chunks 透過 `ON DELETE CASCADE` 一併刪除。
- ponytail：事件先直接打 HTTP；量大或需要重試佇列時，再改成 SFTPGo → SQS → ingest。

---

## 8. 向量檢索：pgvector + RLS

### 8.1 Schema

> 概念示意，完整版（含標準稽核欄位、`content_sha256` 生成欄位、`kb.ingest_failures`）見 `migrations/0005_kb_tables.up.sql`。

```sql
CREATE EXTENSION IF NOT EXISTS vector;
CREATE SCHEMA kb;

CREATE TABLE kb.chunks (
  id         bigserial PRIMARY KEY,
  doc_id     uuid NOT NULL REFERENCES authz.document_acl ON DELETE CASCADE,
  tenant_id  text NOT NULL,
  seq        int  NOT NULL,              -- 在文件中的順序
  content    text NOT NULL,
  embedding  vector(1024) NOT NULL       -- 維度依 embedding 模型；HNSW 上限 2000 維，超過就改用 halfvec
);
CREATE INDEX ON kb.chunks USING hnsw (embedding vector_cosine_ops);
CREATE INDEX ON kb.chunks (doc_id);
```

ACL **不複製**到 chunks，RLS 直接 JOIN 真實來源：

```sql
ALTER TABLE kb.chunks ENABLE ROW LEVEL SECURITY;
ALTER TABLE kb.chunks FORCE ROW LEVEL SECURITY;

CREATE POLICY chunks_read ON kb.chunks FOR SELECT USING (
  EXISTS (
    SELECT 1
      FROM authz.document_acl a
      JOIN authz.subjects s ON s.id = current_setting('app.user_id')
     WHERE a.doc_id = kb.chunks.doc_id
       AND a.tenant_id = s.tenant_id
       AND NOT s.disabled
       AND (s.id = ANY (a.allow_users) OR a.allow_depts && s.dept_ids)
  )
);
```

- 部門異動、停權、改 ACL → commit 後下一個查詢立刻反映，**沒有同步延遲**。
- `agent_gateway` 角色對 `authz.*` 只有 `SELECT`；policy 中的子查詢以呼叫者的權限執行。

### 8.2 查詢

```go
err := WithAuditContext(ctx, platformPool, ac, func(tx pgx.Tx) error {
	// pgvector ≥ 0.8：HNSW 遇到 RLS 過濾掉大量結果時會繼續往下掃，避免回傳空結果
	if _, err := tx.Exec(ctx, `SET LOCAL hnsw.iterative_scan = relaxed_order`); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		SELECT doc_id, seq, content, embedding <=> $1 AS distance
		  FROM kb.chunks
		 ORDER BY embedding <=> $1
		 LIMIT 8`, pgvector.NewVector(queryEmbedding))
	...
})
```

- `relaxed_order` 可能讓結果有輕微亂序；需要嚴格排序時，在外層再 `ORDER BY distance` 一次。
- 用 `EXPLAIN ANALYZE` 確認走的是 HNSW 索引。若某些部門可見的文件比例極低（< 1%）導致掃描過多，調整 `hnsw.max_scan_tuples` 或依 tenant 分區。

### 8.3 容量與調校
- 預估：1000 萬 chunks × 1024 維 ≈ 40GB 向量 + HNSW 索引約同等大小 → RDS `r7g.2xlarge`（64GB）起跳。
- `maintenance_work_mem` 調大以加速建立索引；大量匯入時先匯入資料，再建立索引。
- 檢索走 read replica 分擔負載（ACL 變更的複製延遲通常 < 1 秒，可接受；若要嚴格一致就讀 primary）。

### 8.4 退場條件（何時改回原圖的 Milvus + 同步模式）
- chunks 超過約 5000 萬筆，或 P95 檢索延遲 > 200ms 且調校無效。
- 屆時：向量拆到獨立 instance，ACL 複製到 chunks，恢復 outbox + 同步 worker + 最終檢查。§6 的授權 API 不需要改。

---

## 9. 業務 PG：Row-Level Security

```sql
ALTER TABLE orders ENABLE ROW LEVEL SECURITY;
ALTER TABLE orders FORCE ROW LEVEL SECURITY;      -- table owner 也受限

CREATE POLICY orders_read ON orders FOR SELECT USING (
  tenant_id = current_setting('app.tenant_id')
  AND (dept_id = ANY (string_to_array(current_setting('app.dept_ids'), ','))
       OR owner_id = current_setting('app.user_id'))
);

CREATE ROLE agent_gateway LOGIN NOSUPERUSER NOBYPASSRLS;
```

業務 PG 與平台 PG 不同庫，無法 JOIN `authz.subjects`，所以由閘道把 `/authorize` 回傳的 subject（**即時查詢，不走快取**）寫進 session 變數。平台 PG 與業務 PG 共用同一個 helper：

```go
func WithSubject(ctx context.Context, pool *pgxpool.Pool, s Subject, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// is_local=true → 只在這個 transaction 有效，連線還回 pool 時不會殘留身分
		_, err := tx.Exec(ctx, `
			SELECT set_config('app.user_id',   $1, true),
			       set_config('app.tenant_id', $2, true),
			       set_config('app.dept_ids',  $3, true)`,
			s.ID, s.TenantID, strings.Join(s.DeptIDs, ","))
		if err != nil {
			return err
		}
		return fn(tx)
	})
}
```

- 沒設 `app.*` 時：新連線 `current_setting` 直接報錯；連線池中曾設定過的連線會回 `''` → policy 比對不到任何列。兩種情況都是 0 列（fail closed），但不要依賴「一定報錯」。
- `app.user_id` = IdP `sub`（不含前綴，供 RLS JOIN `authz.subjects.id`）；`app.actor_id` = `user:{sub}` / `service:{name}` / `system:{name}`（供稽核）。兩者由 `audit.set_context` 一起設定。
- 實際程式中 `WithSubject` 由 §12.3 的 `WithAuditContext` 取代：同一次呼叫同時設定 RLS 身分與稽核上下文。
- 一律參數化 `set_config`，不用字串拼接 `SET`。

---

## 10. 工具註冊與閘道

`tools.yaml`（MVP 放 repo，PR 審核即變更流程）：

```yaml
- name: search_docs
  description: 搜尋公司內部文件
  action: read
  resource_type: document
  risk: low
  input_schema:
    type: object
    additionalProperties: false
    properties:
      query: { type: string, maxLength: 500 }
    required: [query]

- name: refund_order
  description: 對訂單退款
  action: write
  resource_type: order
  risk: high                # 需要使用者明確確認
  input_schema:
    type: object
    additionalProperties: false
    properties:
      order_id: { type: string }
      amount:   { type: number, minimum: 0 }
    required: [order_id, amount]
```

閘道處理每次呼叫的固定順序：
1. 驗 JWT（JWKS）。
2. JSON Schema 驗證參數（`additionalProperties: false`）。
3. `/authorize`：檢查 tool + action，並取得即時 subject（含停權檢查）。
4. 執行：`WithAuditContext` → SQL / 向量查詢（RLS 強制）；S3 走 `/check` + presigned URL。
5. `risk: high`：回傳 `{status: "confirmation_required", nonce}`；React 顯示確認卡片，使用者按下確認後由**前端直接**帶 nonce 呼叫 BFF → 閘道執行。nonce 存在 Valkey：`SET confirm:{nonce} {sub}:{args_sha256} NX EX 300`，執行時 `GETDEL` 取出並比對 → 只能用一次、5 分鐘過期、綁定 user + 參數雜湊。**LLM 無法自己確認。**
6. 寫稽核（允許與拒絕都寫；寫入類與業務操作同一個 transaction，稽核失敗＝操作失敗，見 §12）。
7. 結果上限 50KB，超過就截斷並標註。
8. Rate limit：Valkey `INCR rl:{sub}:{tool}:{minute}` + `EXPIRE 60`，超過上限回 429。

---

## 11. 前端（React）

- **對話頁**：`fetch` + SSE 接收 ADK 事件串流；工具呼叫中顯示「正在搜尋文件…」；引用文件時顯示來源連結（點擊時再向 BFF 要 presigned URL，不預先簽發）。
- **確認卡片**：顯示工具名稱與參數，按下確認後送出 nonce。
- **管理後台**（限 `platform_admin` 角色）：角色 ↔ 工具、使用者 ↔ 角色、文件 ACL 編輯、ingest 失敗列表、稽核查詢。
- 前端只做顯示控制，所有權限判斷都在後端。CSRF：cookie `SameSite=Lax`，寫入類 API 額外檢查 `Origin` header。

---

## 12. 稽核軌跡（企業級）

> 目標：平台上**每一筆資料紀錄**都能回答 **誰、何時、從哪裡、透過什麼管道、做了什麼、改了什麼、依據什麼權限或核准、結果如何**，且稽核紀錄**不可竄改、可驗證、依法保存**。

### 12.1 三層稽核

| 層 | 回答的問題 | 機制 | 存放 |
|---|---|---|---|
| ① 紀錄層欄位 | 這一列是誰建立、誰最後修改、第幾版 | 每張表的標準欄位，由 trigger 強制寫入 | 該表本身 |
| ② 資料異動軌跡 | 這一列從哪個值改成哪個值、誰改的、為什麼 | 通用 trigger → `audit.record_changes` | 平台 PG / 業務 PG 各自的 `audit` schema |
| ③ 事件軌跡 | 誰登入、誰**讀取**了什麼、誰被拒絕、Agent 呼叫了哪些工具、誰匯出了什麼 | 應用程式寫入 `audit.events` | 平台 PG `audit` schema |

三層都以 `request_id` / `trace_id` 串接，也可以連到 Langfuse 的 trace。

### 12.2 ① 標準紀錄欄位（所有業務表、權限表、知識庫表都必須有）

| 欄位 | 型別 | 規則 |
|---|---|---|
| `created_at` | `timestamptz NOT NULL` | 由 trigger 設定，之後不可修改 |
| `created_by` | `text NOT NULL` | 主體 ID（`user:u_123` / `service:ingest` / `system:migration`），由 trigger 設定，不可修改 |
| `updated_at` | `timestamptz NOT NULL` | 每次 UPDATE 由 trigger 更新 |
| `updated_by` | `text NOT NULL` | 同上 |
| `row_version` | `bigint NOT NULL` | 每次 UPDATE +1；API 以此做樂觀鎖（`If-Match`） |
| `deleted_at` / `deleted_by` | `timestamptz` / `text` | **只在需要「可復原刪除」的表上使用**；其他表採實體刪除，刪除內容由 ② 完整保留 |

**應用程式不能自行填寫這些欄位**：trigger 會用 DB session 中的身分覆蓋，所以無法偽造。

### 12.3 稽核上下文（每個 transaction 都必須設定）

§9 的 `WithSubject` 擴充為 `WithAuditContext`，在同一個 transaction 中設定：

| session 變數 | 內容 | 範例 |
|---|---|---|
| `app.actor_id` | 實際操作的主體 | `user:u_123` |
| `app.actor_type` | `user` / `service` / `system` | `user` |
| `app.user_id` / `app.tenant_id` / `app.dept_ids` | RLS 用（§8、§9） | |
| `app.channel` | `web` / `api` / `agent` / `sftp` / `batch` / `admin` | `agent` |
| `app.agent_id` / `app.chat_id` / `app.tool` | 透過 Agent 操作時填寫 | `doc_assistant` / `c_789` / `refund_order` |
| `app.request_id` | BFF 產生的 UUIDv7，所有服務透過 `X-Request-ID` 傳遞 | |
| `app.trace_id` | OTel trace id（連到 Langfuse） | |
| `app.client_ip` / `app.user_agent` | 使用者端來源（ALB 的 `X-Forwarded-For` 只信任最後一跳） | |
| `app.reason` | 敏感操作的理由（使用者在 UI 輸入，或確認卡片的說明） | |
| `app.approval_id` | 高風險操作的確認紀錄 ID（§10 的 nonce 對應紀錄） | |

```go
// 所有 DB 寫入都只能透過這個 helper；同一組 set_config(..., true) 只在當前 transaction 有效
func WithAuditContext(ctx context.Context, pool *pgxpool.Pool, ac AuditContext, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT audit.set_context($1::jsonb)`, ac.JSON()); err != nil {
			return err
		}
		return fn(tx)
	})
}
```

`audit.set_context` 會驗證必填欄位（`actor_id`、`actor_type`、`channel`、`request_id`），缺少就報錯。**沒有稽核上下文的寫入一律失敗**（只有 `migrator` 角色例外，記錄為 `system:migration`、`request_id` 為 nil UUID `00000000-0000-0000-0000-000000000000`）。

### 12.4 ② 資料異動軌跡

```sql
CREATE SCHEMA audit;

CREATE TABLE audit.record_changes (
  id             bigint GENERATED ALWAYS AS IDENTITY,
  occurred_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  tx_id          xid8        NOT NULL DEFAULT pg_current_xact_id(),
  table_name     text        NOT NULL,           -- schema.table
  op             text        NOT NULL CHECK (op IN ('INSERT','UPDATE','DELETE','TRUNCATE')),
  row_pk         jsonb       NOT NULL,           -- {"id": "..."}
  old_row        jsonb,                           -- 已遮罩敏感欄位
  new_row        jsonb,
  changed_cols   text[],
  actor_id       text        NOT NULL,
  actor_type     text        NOT NULL,
  channel        text        NOT NULL,
  agent_id       text,
  chat_id        text,
  tool           text,
  request_id     uuid        NOT NULL,
  trace_id       text,
  client_ip      inet,
  user_agent     text,
  reason         text,
  approval_id    uuid,
  db_user        text        NOT NULL DEFAULT current_user,
  PRIMARY KEY (id, occurred_at)
) PARTITION BY RANGE (occurred_at);              -- 每月一個 partition：audit.ensure_partitions() 預建本月+下月（cron 每日呼叫），另有 DEFAULT partition 兜底

CREATE INDEX ON audit.record_changes (table_name, (row_pk), occurred_at);
CREATE INDEX ON audit.record_changes (actor_id, occurred_at);
CREATE INDEX ON audit.record_changes (request_id);
```

每張表在 migration 裡只需要一行：

```sql
-- 建立 BEFORE trigger（寫入 ① 標準欄位）+ AFTER trigger（寫入 ② 異動軌跡）
SELECT audit.enable('business.orders', pk => '{id}', redact => '{card_number}');
SELECT audit.enable('authz.document_acl', pk => '{doc_id}');
SELECT audit.enable('authz.subject_roles', pk => '{subject_id,role_id}');
```

`audit.enable` 建立的 trigger 固定命名為 `audit_stamp`（BEFORE）與 `audit_changes`（AFTER），§12.9 的 CI 檢查依此名稱判斷。

- `redact` 欄位在 `old_row` / `new_row` 中以 `"***"` 取代（例如卡號、密碼雜湊）；`changed_cols` 仍會記錄「這個欄位有被改」。
- `kb.chunks` 的 `embedding` 欄位一律排除（量大且沒有稽核價值），只記錄 `doc_id`、`seq` 與內容雜湊。
- trigger function 是 `SECURITY DEFINER`，由 `audit_owner` 擁有；應用程式角色對 `audit.*` **沒有任何直接權限**。
- `TRUNCATE` 由 statement-level trigger 記錄，而且應用程式角色本來就沒有 `TRUNCATE` 權限。

**權限變更也是資料異動**：角色指派、工具授權、文件 ACL 的每一次變更都會自動進入 ②，能回答「這個人在 3 月 5 日為什麼看得到這份文件」。

### 12.5 ③ 事件軌跡

```sql
CREATE TABLE audit.events (
  id                bigint GENERATED ALWAYS AS IDENTITY,
  event_id          uuid        NOT NULL,          -- UUIDv7，重送時冪等
  occurred_at       timestamptz NOT NULL,          -- 事件發生時間（UTC，微秒）
  recorded_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
  -- 誰
  actor_id          text        NOT NULL,
  actor_type        text        NOT NULL,          -- user | service | system
  actor_name        text,                          -- 當下顯示名稱快照
  tenant_id         text        NOT NULL,
  actor_roles       text[],                        -- 當下角色快照（事後可證明「當時為何被允許」）
  actor_depts       text[],
  auth_method       text,                          -- oidc | sftp_key | sftp_password | service_token
  session_ref       text,                          -- session id 的 SHA-256，不存原值
  -- 透過什麼
  channel           text        NOT NULL,          -- web | api | agent | sftp | batch | admin
  agent_id          text,
  chat_id           text,
  tool              text,
  model_alias       text,
  -- 做了什麼
  category          text        NOT NULL,          -- auth | access | change | permission | admin | export | security | system
  action            text        NOT NULL,          -- 例如 login.success、document.read、order.refund、acl.update
  resource_type     text,
  resource_ids      text[],
  -- 結果與依據
  outcome           text        NOT NULL CHECK (outcome IN ('success','denied','failed')),
  reason_code       text,                          -- 例如 authz.no_permission、rate_limited
  decision_basis    jsonb,                         -- 命中的授權規則：{"role":"sales_rep","perm":"search_docs:read"}
  approval_id       uuid,
  justification     text,
  -- 從哪裡
  client_ip         inet,
  user_agent        text,
  service           text        NOT NULL,          -- bff | gateway | authz | ingest | sftpgo | idp
  service_version   text        NOT NULL,          -- git sha
  -- 關聯
  request_id        uuid,
  trace_id          text,
  details           jsonb,                         -- 已遮罩；工具參數、筆數、檔案大小等
  PRIMARY KEY (id, occurred_at),
  UNIQUE (event_id, occurred_at)
) PARTITION BY RANGE (occurred_at);
```

**必須記錄的事件**：

| 類別 | 事件 | 來源 |
|---|---|---|
| auth | 登入成功／失敗、登出、token refresh、session 逾時、MFA | IdP 事件（Keycloak event listener / Entra 稽核記錄）+ BFF |
| access | Agent 工具**讀取**了哪些資料（`resource_ids`）、原文下載（presigned URL 簽發） | gateway |
| access | SFTP / Web 檔案上傳、下載、刪除、改名 | SFTPGo Event Manager → ingest → `audit.events` |
| change | 每次寫入類工具呼叫（含參數摘要、`approval_id`） | gateway（資料值的變化另由 ② 記錄） |
| permission | 授權拒絕（每一次 deny）、角色／ACL 變更操作 | authz、gateway |
| admin | 管理後台的所有操作、工具註冊變更（`tools.yaml` 部署版本） | BFF、CI |
| export | 稽核查詢、報表與資料匯出 | BFF |
| security | rate limit 觸發、確認 nonce 重放／不符、JWT 驗證失敗、RLS 錯誤 | gateway、BFF |
| system | 服務啟動、設定變更、LiteLLM 模型路由變更、migration 執行 | 各服務、CI |

- 寫入方式：與業務操作**同一個 transaction**（寫入類）；讀取類與拒絕類事件為獨立 insert。**稽核寫入失敗＝該操作失敗**（fail closed），不可「先回應、稽核再說」。
- 對話內容**不寫進** `audit.events`（量大且敏感）：以 `chat_id` + `trace_id` 連到 `chat` schema 與 Langfuse。

### 12.6 不可竄改與保存

| 機制 | 做法 |
|---|---|
| 只能新增 | `audit_owner` 擁有 `audit` schema；應用程式角色只能透過 `SECURITY DEFINER` 函式寫入，沒有 `UPDATE` / `DELETE` / `TRUNCATE`；auditor 角色只有 `SELECT` |
| DBA 的帶外操作 | 啟用 **pgaudit**（RDS 支援），記錄所有 DDL、角色變更，以及對 `audit` schema 的直接存取 → CloudWatch Logs → S3 |
| WORM 封存 | 每日 job 把前一天的 partition 匯出成 `jsonl.gz` → S3 bucket 開啟 **Object Lock（Compliance mode）**，保存期限到期前連 root 帳號也無法刪除 |
| 防竄改驗證 | 每日產生 manifest：`{date, 檔案 SHA-256, 筆數, id 範圍, 前一日 manifest 的 SHA-256}` → 形成雜湊鏈；每週 job 重新計算並比對 PG 與 S3，不一致就告警 |
| 保存期限 | PG 熱資料 **13 個月**（月 partition；該月每一天的 manifest 都已 `verified_at` 後才可 detach / drop，job 狀態存 `audit.archive_manifests`）；S3 冷資料 **預設 7 年**（依產業法規與法務確認後調整） |
| 時間 | 所有主機使用 AWS Time Sync（chrony）；DB 一律存 `timestamptz`（UTC），UI 以 Asia/Taipei 顯示 |
| 基礎設施層 | AWS CloudTrail（organization trail，送到另一個開啟 Object Lock 的帳號）、EKS audit log、RDS log、ALB access log |

ponytail：不做逐筆雜湊鏈（每筆都要序列化計算，寫入會互相阻塞）；每日 manifest 雜湊鏈 + Object Lock 已能提供防竄改證據。若法規要求逐筆不可否認，再加上 RFC 3161 可信時間戳服務對每日 manifest 簽章。（AWS QLDB 已停止服務，不考慮。）

### 12.7 存取稽核資料
- 只有 `auditor` 角色能在管理後台查詢稽核資料；**查詢本身也會記錄**成 `audit.events`（`category=export`，含查詢條件）。
- 支援的查詢：依使用者、依資源（「這份文件被誰讀過」）、依 request_id 還原一次操作的全部異動、依時間區間匯出 CSV（匯出檔帶浮水印與匯出人）。
- `old_row` / `new_row` 可能含個資：auditor 預設看到遮罩後的值，查看原值需要第二人核准（雙人控管），核准紀錄同樣寫入 `audit.events`。
- 個資刪除請求與稽核保存的衝突：稽核紀錄屬於法定保存義務，不因當事人刪除請求而刪除；於保存期限屆滿後才銷毀，並由法務確認適用條款。

### 12.8 法規對應（供法遵確認）

| 要求 | 對應 |
|---|---|
| 個資法施行細則第 12 條：使用紀錄、軌跡資料及證據保存 | ②③ + §12.6 |
| ISO/IEC 27001:2022 A.8.15 日誌、A.8.16 監控、A.8.17 時鐘同步 | §12.5、§18.5、§12.6 |
| ISO/IEC 27001:2022 A.5.15 / A.8.3 存取控制 | 權限變更進入 ②、每次 deny 進入 ③ |
| SOC 2 CC6.1 / CC6.3 / CC7.2 | 同上 + 告警 |
| 產業特別規範（如金融、醫療） | 保存年限與欄位由法遵另行確認，透過設定調整 |

### 12.9 強制檢查（CI）
欄位與 trigger 不靠人工記得，由 CI 檢查。migration 套用後執行：

```sql
-- 任何業務 schema 的表缺少標準欄位或稽核 trigger → CI 失敗
SELECT t.table_schema || '.' || t.table_name AS missing
  FROM information_schema.tables t
 WHERE t.table_schema IN ('authz','kb','chat','gw','business')
   AND t.table_type = 'BASE TABLE'
   AND (
     (SELECT count(*) FROM information_schema.columns c
       WHERE c.table_schema = t.table_schema AND c.table_name = t.table_name
         AND c.column_name IN ('created_at','created_by','updated_at','updated_by','row_version')) < 5
     OR NOT EXISTS (SELECT 1 FROM information_schema.triggers g
                     WHERE g.event_object_schema = t.table_schema
                       AND g.event_object_table = t.table_name
                       AND g.trigger_name IN ('audit_stamp','audit_changes'))   -- 實作版 audit.check_coverage() 另檢查 audit_truncate
   );
```

**例外範圍**（要寫在 CI 的白名單裡並經資安核可）：
- 第三方系統自己管理的資料庫：`litellm_db`、Langfuse、SFTPGo 的設定 DB。這些系統的管理操作改由它們自己的 audit log 與 pgaudit 涵蓋。
- adk-go 內建 DB session service 建立的表（若採用）沒有標準欄位。建議自行實作 PG 版 `session.Service`，讓 `chat` schema 同樣受 §12 規範。

另外的必備測試：
- 沒有設定稽核上下文的寫入 → 必須失敗。
- 應用程式角色 `UPDATE` / `DELETE audit.*` → 必須失敗。
- 應用程式嘗試自行填寫 `created_by` → 被 trigger 覆蓋為真實主體。
- 一次 Agent 退款操作 → 能以 `request_id` 查到：工具呼叫事件、確認核准、`orders` 的前後值、Langfuse trace。
- 每週雜湊鏈驗證 job 在竄改測試資料後能偵測出來。

## 13. 失敗模式

| 情境 | 行為 |
|---|---|
| 授權服務掛掉 | 閘道 fail closed；ADK Toolset 回傳錯誤，Agent 告知使用者暫時無法存取 |
| 稽核寫入失敗 | 該操作失敗並回錯誤（fail closed）；不允許無稽核的資料存取或異動 |
| 每日封存 job 失敗 | PG 熱資料仍在，不影響服務；告警並重跑；partition 未確認封存前**不得** drop |
| 平台 PG 掛掉 | 權限與檢索都無法使用 → 全部 fail closed（RDS Multi-AZ 自動切換） |
| Valkey 掛掉 | 工具清單改為直接查 PG；session、nonce、rate limit 計數無法使用 → 使用者需重新登入、高風險操作暫停、gateway rate limit **fail closed 回 429**（不允許無限制呼叫） |
| Langfuse 看不到 generation 內容 | 預設不抓 prompt/response（`OTEL_CAPTURE_CONTENT=false`）；本機設 true | 
| LiteLLM 掛掉 | 對話與向量檢索都無法使用 → 回傳「AI 服務暫時無法使用」；LiteLLM 至少 2 個副本 + 每個別名設定 fallback 模型 |
| 上游模型供應商故障 | LiteLLM 依 fallback 設定切到同供應商的備援模型；跨供應商（Bedrock → Gemini）只在租戶白名單且資料分級允許時由 bff 改送（P18），否則回錯誤 |
| Langfuse 掛掉 | **不影響服務**：OTel exporter 非同步批次送出，佇列滿就丟棄並記錄 metric；稽核以 `audit.events` / `audit.record_changes` 為準，不依賴 Langfuse |
| SFTPGo 掛掉 | 只影響上傳／瀏覽；Agent 檢索與原文下載不受影響 |
| ingest 失敗 | SFTPGo event 重試；仍失敗則寫入 `kb.ingest_failures`，管理後台可手動重跑 |
| token 過期 | BFF 用 refresh token 自動換發；refresh 失敗就導回登入 |
| 使用者被停權 | `subjects.disabled=true` → 下一次查詢 RLS 立即拒絕 |
| Prompt injection（例如「用 admin 身分查」） | 參數 schema 沒有身分欄位；閘道只認 JWT |
| 工具 SQL 漏寫 WHERE | RLS 擋住 |

---

## 14. 部署（AWS）

```
EKS namespace: agent-platform
├── bff          (Deployment + HPA)      ← 對外，經 ALB
├── gateway      (Deployment + HPA)      ← 唯一能讀業務 PG、kb.chunks、S3 的服務
├── authz        (Deployment, ≥2)
├── ingest       (Deployment + HPA)
├── sftpgo       (Deployment / 既有)     ← 對外 SFTP（NLB）與 WebClient
├── litellm      (Deployment, ≥2 + HPA)  ← 唯一能連外部模型供應商的服務
└── langfuse     (web + worker, Helm chart)  ← 內部存取，SSO
RDS PostgreSQL 18 : platform_db（authz / kb / chat / audit schema，開啟 pgvector，Multi-AZ）
                    business_db（既有）
                    litellm_db（虛擬金鑰、用量）
                    所有 instance 開啟 pgaudit → CloudWatch Logs
S3（稽核封存）    : 獨立 AWS 帳號、Object Lock Compliance mode、保存 7 年（可調）
RDS PostgreSQL    : langfuse 專用 instance（與平台 PG 分開，避免 trace 寫入影響線上查詢）
ClickHouse        : Langfuse trace 儲存（ClickHouse Cloud on AWS 或 EKS 自架）
ElastiCache       : Valkey 9.1（Multi-AZ、TLS + AUTH）
S3                : docs bucket（private、SSE-KMS、versioning）；langfuse bucket（事件與匯出，lifecycle 90 天）
Secrets           : AWS Secrets Manager + IRSA（每個 Pod 各自的 IAM role）
```

**平台 PG 的 DB 角色**（以最小權限分開）：

| 角色 | 權限 |
|---|---|
| `authz_svc` | `authz.*` 讀寫 |
| `agent_gateway` | `kb.chunks` SELECT（受 RLS 限制）、`authz.document_acl` / `authz.subjects` SELECT；`audit.*` 僅能透過 `SECURITY DEFINER` 函式寫入 |
| `ingest_svc` | `kb.*` 讀寫、`authz.document_acl` 讀寫（BYPASSRLS，僅限寫入路徑） |
| `bff_svc` | `chat.*` 讀寫（受 RLS 限制）、`kb.ingest_failures` SELECT/UPDATE（管理後台重跑） |
| `agent_gateway`（補充） | `gw.approvals` 讀寫（高風險確認紀錄） |
| `ingest_svc`（補充） | `authz.subjects` SELECT（路徑 → ACL 推導時驗證使用者存在） |
| `audit_owner` | 擁有 `audit` schema 與所有 SECURITY DEFINER 函式；應用程式角色只有 EXECUTE |
| `auditor` | `audit.*` SELECT（透過管理後台，查詢本身被記錄） |
| `archiver` | `audit.*` SELECT、`audit.archive_manifests` 寫入；每日封存 job 專用 |
| `migrator` | DDL；唯一可不帶稽核上下文寫入的角色 |

完整的角色 × schema 權限矩陣與 `gw` schema 定義見 `docs/03-data-model.md` 與 `migrations/0002_roles.up.sql`。

- NetworkPolicy：只有 gateway 能連業務 PG；bff、gateway、authz、ingest 能連平台 PG（各用自己的 DB 角色）；bff、gateway、authz、litellm 能連 Valkey；只有 bff、gateway、ingest 能連 LiteLLM；只有 LiteLLM 能 egress 到模型供應商（Bedrock 走 VPC endpoint）；所有服務都能送 OTLP 到 Langfuse，Langfuse 不能主動連任何業務服務。
- BFF 沒有任何業務資料憑證。

---

## 15. 分階段交付

| 階段 | 內容 | 驗收 |
|---|---|---|
| P0（2 週） | OIDC + BFF session、ADK 單一 Agent + 動態 Toolset、**LiteLLM + ADK 轉接層**、**Langfuse + OTel（session/user 對應）**、authz、閘道、一個業務 PG 工具 + RLS、**稽核三層（標準欄位 + 異動 trigger + 事件表）與 CI 檢查**、React 對話頁 | 不同部門的人問同一個問題拿到不同資料；工具 SQL 漏寫 WHERE 仍被 RLS 擋下；**Langfuse 上一個 session 能看到完整的 LLM → 工具 → DB 樹狀結構，且不重複計算 generation** |
| P1（2 週） | SFTPGo + S3 + ingest、pgvector 檢索 + chunks RLS、引用連結 + presigned URL | 改 ACL 後下一次搜尋立即反映；不同部門搜同一關鍵字結果不同 |
| P2（2 週） | 高風險寫入工具 + 確認卡片、Token Exchange、管理後台（含稽核查詢與雙人控管）、**S3 Object Lock 封存 + 雜湊鏈驗證**、pgaudit、Langfuse 使用者回饋分數 + 評測資料集 | LLM 無法自行完成退款 |
| P10 | Ontology：租戶概念樹（ltree）+ 文件標籤，機器建議／人認證，`search_terms` 工具與 `search_docs.concepts` 縮小檢索，YAML 匯出入 | 使用者只看得到認證過的概念；標了主題的文件在該主題下被優先檢索；改 ACL 後標籤不影響可見性 |
| P12 | 個人 API 金鑰 + bff 自簽 JWT、MCP 伺服器（`/mcp`）、Claude Code skill、前端「API 與整合」頁與後台金鑰監控 | 用金鑰呼叫的結果與登入者相同；撤銷後下一次呼叫 401；每次使用都有 `apikey.use` 事件 |
| P13 | 企業問卷第一頁：SCIM 2.0 佈建（使用者／群組→部門）、API 金鑰 scope 與 IP 允許清單、session 閒置逾時 | IdP 停用使用者後下一次請求 403；scope 外的工具 `authz.scope_denied`；閒置超過 2h 回 401 |
| P14 | 正式環境可部署：服務間 mTLS（env 驅動、憑證熱重載、gateway 以 `CN=bff` 取代 service token）、密鑰 `*_FILE`（secret store／KMS 解開後掛檔）、bff 簽章金鑰多塊 PEM 輪替且多副本共用（https 未設即啟動失敗） | 沒帶 client 憑證連不上 authz／gateway；`SERVICE_TOKEN` 留空時 gateway 仍採信 bff 的上下文 header；bff 重啟後 JWKS kid 不變 |
| P15 | 回答品質可驗收：`scripts/eval.py` 評測集（真實對話 API + LLM 評審 + 引用命中 + baseline 回歸，exit 2），客戶題庫在 `deploy/eval/`（不進版控）；評測集第一次跑就抓到三個 bug：P13 的回歸（OIDC `scope` 被當工具 scope，網頁使用者沒有工具 → 改用 `tool_scope` claim）、Gemini 要求回傳 `thought_signature`（LiteLLM 轉接層現在原樣帶回）、工具呼叫上限計數器是程序共用而非每次 invocation（累積 20 次後所有對話都沒工具 → 計數器放進 run context） | 同一份 CSV 兩次跑分數差在容忍值內；改壞 prompt 時 exit 2。2026-12-07 補：單題在同一系統下可跳 35–100，加 `--repeat N` 取中位數、回歸判定改為「掉超過容忍值」或「pass→fail 且掉超過 2× 容忍值」，報表與 baseline 依題庫分檔 |
| P16 | 審批流程（待決 #1 落地）：`tools.yaml limits`（單筆上限、24 小時累計上限、`second_approver_above` + `approver_roles`）；超過門檻的高風險呼叫在申請人確認後進 `awaiting_approver`，由另一位具核准角色者在「待核准」頁核准（理由必填）才執行；gateway 核准時以 SQL 複核申請人仍有授權，再以申請人的 RLS 上下文執行、核准人為稽核 actor；DB CHECK 禁止自己核准自己 | 單筆或 24 小時累計超限 → 403 且 `tool.limit` 事件，卡片不出現；50000 元退款確認後訂單仍是 paid，admin 核准後才 refunded，`record_changes.approval_id`／`tool.invoke.details.on_behalf_of` 可對上；申請人拒絕自己、非核准角色、重複核准、核准前被撤權各自回對應 reason_code |
| P17 | 資料分級與 DLP：`authz.document_acl.classification`（public / internal / confidential / restricted；ingest 由路徑中的資料夾名給初值，後台「文件 ACL」可改、需理由）；gateway 對所有讀取類工具結果做基礎遮罩（身分證、通過 Luhn 的卡號 → `***`），`search_docs` 依每段文件分級加遮手機／Email（confidential）或整段不送模型只留標題（restricted）；遮罩與抽掉的數量寫進 `tool.invoke.details.dlp` | 同一人同一次檢索：internal 段落保留電話、身分證變 `***`；confidential 段落電話／Email／卡號全為 `***`；restricted 段落內容是固定提示、來源仍可點開；稽核 `details.dlp = {masked:4, withheld:1}`；不合法的分級值 DB CHECK 擋下 |
| P18 | 外部模型的分級閘（待決 #2 落地）：跨供應商 fallback 預設關閉；bff 設了 `LLM_EXTERNAL_MODEL`（邊界外別名）才會在主模型失敗時改送，且只對 `LLM_EXTERNAL_TENANTS` 白名單租戶、只在這次請求內所有工具結果的 `classification` 不高於 `LLM_EXTERNAL_MAX_CLASS`（預設 internal）時放行；放行與擋下都寫 `llm.call`（`details.external / data_class`，擋下為 denied + `llm.external_*`），稽核寫不進去就不外送。LiteLLM router 的 `fallbacks` 只留同供應商 | 白名單租戶、對話只含 internal 文件：主模型掛掉仍有回答，稽核 `llm.call success external=true`；對話含 confidential 段落、或租戶不在白名單：回主模型的錯誤，稽核 `denied llm.external_classification / llm.external_tenant_not_allowed`；未設 `LLM_EXTERNAL_MODEL`：不會呼叫第二個模型 |
| P19 | 語意層加強（參考 Wren AI 的 MDL／context layer，只取「把資料的意思寫成契約」這一層，不引入 text-to-SQL）：指標的 `mapping` 除了 `sql` 可帶 `params`（每個 `:name` 的說明、允許值→意義、預設值）、`columns`（結果欄位說明與單位）、`examples`（能回答的問句）；建立／認證時檢查（未知鍵、沒有對應 placeholder 的參數、預設值不在允許值內都擋下）。`search_terms` 回傳整份契約，比對改成雙向（問句含概念名／同義詞／範例問句也算命中）並帶回命中概念的子樹；`run_metric` 補預設值、檢查允許值，參數錯誤回 400 + 可修正的提示（列出允許值），不再是不透明的「tool execution failed」 | 整句問句「已付款的訂單總金額是多少」命中 `orders` 子樹而不是整棵樹；省略有預設值的參數可執行；`status=shipped` 回 `validation.invalid_params` 且 detail 列出允許值；契約含未知鍵的指標建不起來；回答帶單位 |
| P20 | 語意層三項補強（續 P19，Wren AI 的 dry-plan／rules／confirmed pairs 的對應做法）：(1) 認證時試跑——authz 設了 `METRIC_CHECK_DATABASE_URL`（業務 PG、gateway 的角色）時，建立／認證／匯入「已認證指標」會先 PREPARE 它的 SQL（只做解析與分析，不執行、不讀資料），失敗回 400 並附 PG 的訊息與提示；草稿不檢查。(2) 業務規則庫——概念新增 `kind=rule`（migrations/0018），`description` 就是規則內容，同樣要認證；`search_terms` 命中規則所屬概念或規則本身時連同整個子樹帶出，根層規則每次命中都帶，兩個 agent 的指示要求遵守。規則是給模型的文字，不是權限、也不改 SQL。(3) 範例累積——對話中 `run_metric` 成功後，bff 把使用者的問句送到 authz `POST /v1/me/metrics/{id}/examples`，進 `mapping.suggested_examples`（遮罩個資、每個指標最多 20 筆、模型看不到）；管理員在概念明細按「採用為範例」才進 `examples` | 把欄位打錯的指標設為認證 → 400 `column "amout" does not exist`；問「這個月營收多少」→ `search_terms` 帶回 orders 子樹與其規則，回答只算已付款訂單；問過的問句出現在該指標的待確認清單，採用後 `search_terms` 可用它比對 |
| P21 | 問答品質看板：`scripts/eval.py --publish` 把一次評測（回答品質或檢索召回）的摘要與逐題結果存進 `authz.eval_runs`（migrations/0019，只新增；逐題結果不進異動稽核），`--save-baseline --publish` 標成基準線，`--publish-file` 上傳既有的 report／baseline JSON；管理後台「問答品質」tab 列出每次評測並顯示與同題庫最近基準線的差距，點開可逐題看分數、評審意見、系統回答與參考答案對照（檢索類看標註文件名次）。評測仍由 CLI 發動，UI 只看 | 上傳後後台看得到該次評測與 ▲▼ 差距；非 `platform_admin` 讀寫 `/v1/admin/evals` 回 403 |
| P22 | 後台發動評測：題庫（CSV）上傳到 `authz.eval_suites`，在「問答品質」按「跑評測」把一次評測排進 `authz.eval_runs`（status queued→running→done／failed，migrations/0020），由 eval worker（compose `eval-worker`＝`scripts/eval.py --worker`，與 CLI 同一份程式）領取執行並回寫。**權限**：這組 API 需要 `evaluator` 或 `platform_admin`；worker 也是持有該角色的呼叫者，正式環境用 `EVAL_API_KEY`（個人 API 金鑰），題目以該金鑰擁有者的身分發問，結果只反映該帳號看得到的文件，`meta.run_as` 記下是誰。**額度**：每次回答評測記錄助理與評審的 token 數與 `cost_usd`（token × LiteLLM `/model/info` 單價）；後台顯示每次花費、本月累計，排入前依上次紀錄估算；authz `EVAL_MONTHLY_BUDGET_USD` 設了就是每月上限，達到後回答評測排不進去（`eval.budget_exceeded`），檢索評測不受限 | 非 evaluator 排評測 403；上傳題庫 → 跑評測 → 列表出現排隊中／執行中 → 完成後有分數與花費；額度用完再排回答評測回 409；沒有 worker 時可按取消 |
| P23 | 混合檢索：`kb.chunks.bigrams`（字元 bigram 陣列 + GIN，migrations/0021，只用標準 PostgreSQL）；`search_docs` 多一個詞彙候選池——問句用同一個函式切 bigram、依稀有度加權，段落分數 = 命中的加權比例，最後排序 = 向量距離 − 概念加成 − `SEARCH_LEX_WEIGHT`（預設 0.1）× 詞彙分數。RLS 與 DLP 不變 | 檢索召回評測（`--retrieval`）不低於基準線；設 0 等同純向量 |
| P24 | 可觀測性頁面（自己的前端、Langfuse 的資料）：平台不另外記錄——每輪對話本來就以一條 OTel trace 送進 Langfuse（§18）；authz `GET /v1/admin/traces`（`developer` 或 `platform_admin`）經 Langfuse public API（`/api/public/v2/observations`：`chat turn`、GENERATION、TOOL、AGENT）讀回並整理成每輪的步驟：LLM 與工具各自的起點、耗時、token、花費，工具參數與回傳字數；問題與參數在 authz 遮罩個資後才回傳。獨立的「可觀測性」頁顯示彙總、各工具平均耗時與回傳量、逐輪列表、單輪時間軸、依對話過濾、連回 Langfuse。花費由 Langfuse 計算，別名單價以 `scripts/langfuse-models.sh` 從 LiteLLM `/model/info` 登記（模型名 `litellm/<alias>`）。Langfuse v3+ 需要 ClickHouse（compose `--profile observability`） | 對話一輪約半分鐘後頁面出現該輪的 LLM／工具步驟與花費；沒有角色回 403；未設 `LANGFUSE_URL` 回 503 |
| P25 | 回答逐字串流：`internal/llm` 對 LiteLLM 用 `stream=true`，文字片段以 Partial 回應逐段送出，工具呼叫（含 Gemini `thought_signature`）與 token 用量在串流結束時組成完整回應，runner 只處理並保存完整的那一筆；bff 對話改用 `StreamingModeSSE`，`message.delta` 逐段送、不重送整段。外部模型 fallback（P18）只在尚未送出任何文字時才發生，送到一半失敗就回錯誤 | 最後一次模型呼叫開始產生文字後即陸續送達；多步驟工具呼叫照常；對話紀錄與串流內容一致；`TestLiteLLMStream` |
| P26 | 工具版本：`tools.yaml` 的工具可列 `versions`（同名、同一份輸入 schema，第一個是預設），呼叫端以 `名稱@版本` 指定——agent 的工具清單（P28 起在管理後台設定）、MCP 的 `tools/call`、`eval.py` 的 `EVAL_SEARCH_TOOL`。版本不是權限：authz、稽核、額度都只看工具名稱，版本記在稽核事件的 `details.version`；模型看到的仍是不帶版本的名稱，版本可以換掉給模型的說明。`search_docs` v1 = 向量 + 字元 bigram（原行為），v2 = 只用 bigram、不呼叫 embedding（參考 SAG2：由 agent 自己挑關鍵詞、不夠再搜） | 不帶版本與 `@v1` 的檢索評測結果相同；`@v2` 不出現 `/v1/embeddings` 呼叫；不存在的版本回 404 `authz.tool_unknown`。實測（交付題組 11 題）R@10：v1 97.0%、v2 直接丟問句 56.1%、先由模型抽關鍵詞再擴展一輪約 81%，所以預設維持 v1 |
| P27 | `search_evidence`：參考 SAG2（arXiv:2610.22588）的不用向量、多輪證據檢索，獨立工具（internal/gateway/tool_sag.go）。流程：字元 bigram 取候選 → 評分模型逐段判斷「是否為回答原問題的必要證據」→ 從高分段落挑詞（段內詞頻 × 稀有度 × 與問句用詞同句 × 段落分數）→ 每個詞各搜一輪、依名次交錯合併 → 再評分，最後依分數排序。與論文不同之處：詞彙索引是 P23 的 bigram 而非 jieba + BM25；評分用 LiteLLM 後面的對話模型（`SAG_SCORE_MODEL`）而非 JEV；段落只在找到它的那一輪評分一次，最後不做多樣性重排。限閱段落不送評分模型（以詞彙分數代替），機密段落先遮罩再送；評分花費記在稽核事件 `details.run`（輪數、評分段數、token） | `go test ./internal/gateway`（挑詞不取問句已有的詞與限閱段落的詞；機密內容送評分前已遮罩）。實測（交付題組 11 題，agent-fast 評分）R@10：60 候選 + 1 輪擴展 85.5%，每次搜尋約 7 萬輸入 token、約 4 秒；`search_docs` v1 為 97.0%、幾乎零成本，所以它是另一個可選工具而非預設。設了 `OPENROUTER_API_KEY` 改用論文原本的 JEV 決策模型評分（gateway 直接呼叫 OpenRouter，不經 LiteLLM；屬外部服務，只送 public／internal 分級的段落，其餘以詞彙分數代替）：同一題組 R@10 96.4%、每次搜尋約 8 萬輸入 token、約 0.0035 美元、11 題共 7 秒 |
| P28 | 工具管理：管理後台「工具」分頁是唯讀目錄（`tools.yaml`——工具的程式與定義隨部署提供），列出版本、授權的角色（在「角色」分頁修改）與使用它的 agent；「Agent」分頁逐一編輯每個 agent（含 MCP）可呼叫的工具與版本。`authz.agent_tools` 加 `version` 欄（migrations/0022），成為 agent 工具清單的唯一來源：bff 每次組工具集都向 authz 讀（快取 5 秒），不再寫在程式裡；`PUT /v1/admin/agents/{id}/tools` 需 `platform_admin` 與變更理由，逐筆寫 `agent_tool.grant` / `revoke` / `version` 稽核事件。MCP 的 `tools/list` 只列出開給 `mcp` 的工具 | `TestIntegrationAdmin`：非管理員 403、沒理由 400、版本格式錯 400、設定與釘版本後讀回一致。手動：後台把 doc_assistant 的 search_docs 釘到 v2，下一次對話的稽核事件記到 v2 |
| P29 | Agent 定義搬進資料庫：`authz.agents`（說明、提示詞、LiteLLM 模型別名、每次回答的工具呼叫上限、是否啟用）與 `authz.agent_versions`（每次儲存留一份完整內容，migrations/0023；原本寫在 bff 程式裡的兩個 agent 由 migration 帶入）。管理後台「Agent」分頁可新增、修改、停用、看版本歷史並退回（退回 = 以舊內容存成新版本，歷史只增不減）；儲存需 `platform_admin` 與變更理由，帶著編輯起點的版本號，過期的編輯回 409。bff 不再於啟動時建立 runner：每次用到 agent 時向 authz 讀定義（快取 5 秒），版本變了就重建，所以修改對下一則訊息生效、不必重新部署；提示詞只在 bff 與管理 API 之間流動，`GET /v1/agents` 不回傳。評測結果記下當時的 agent 版本（`meta.agent_version`）。工具清單仍在 `authz.agent_tools`，不隨版本走；不分租戶（與 agent_tools 相同） | `TestIntegrationAdmin`（建立、更新、過期編輯 409、退回產生新版本、保留名 mcp）、`TestAgentsFromAuthz`（停用的 agent 不列出也不能開對話、回應不含提示詞）。手動：後台改提示詞後約 5 秒，下一則訊息即依新提示詞回答；退回後恢復 |
| P30 | 用對話建立 agent：管理後台「Agent」分頁的「用 AI 建立」開啟對話，模型依管理員的描述追問並產生草稿（id、說明、提示詞、工具、上限）。`POST /v1/admin/agents/draft` 在 bff（它有模型設定），無狀態，對話內容由瀏覽器保存；以 authz 的管理清單當角色檢查（非 `platform_admin` 回 403）。模型只能提案：草稿帶進一般的建立表單，由人檢查、填理由、儲存後才存在；草稿中的工具只保留目錄裡有的。模型別名用 `AGENT_DRAFT_MODEL`（預設同 `LLM_MODEL`）。對話本身不寫稽核事件，建立 agent 的那一步照常稽核 | `TestAgentDraft`（非管理員 403、瀏覽器不能塞 system 訊息、目錄外的工具被濾掉、模型有拿到工具目錄與既有 agent）。手動：兩輪對話產出可用草稿並帶入表單 |
| P31 | 評測對準 agent 版本：排入評測時可指定 `agent`（存在 `params.agent`，worker 以它提問；留空用 worker 預設），結果的 `meta.agent_version` 記下當時的版本。管理後台「Agent」分頁每列有「跑評測」（選題庫與重複次數），「歷史」在每一版旁顯示各題庫的回答品質平均分，並與前一個有分數的版本比較，差 5 分以上才標色（評審有雜訊）；「問答品質」分頁排入時也可填 agent | `TestIntegrationEvalsTracesExamples`（agent 隨工作帶給 worker、不合法的 id 回 400）。手動：後台排入 → worker 以指定 agent 跑完 → 結果記到該 agent 的版本並出現在歷史 |
| P32 | 提示詞可以在後台改之後的兩道防線。(1) 系統指示外洩偵測：bff 在每一輪結束時比對回答與該 agent 的提示詞，回答含有連續 20 個字（忽略空白）的提示詞原文就在 `message.done` 標 `instruction_echo`、trace 加屬性並記 warn log；串流下文字已送出，所以是標記不是攔截。`eval.py` 看到標記直接判該題 0 分（評審模型抓不到這種外洩，#9）。(2) 模型別名改用選單：`GET /v1/admin/models`（bff，`platform_admin`）回 LiteLLM 上非 embedding 的別名，Agent 表單的模型欄只能從中選；已不存在的別名保留顯示並標註。工具本來就只能從目錄勾選。直接打 authz API 仍只檢查格式 | `TestEchoesInstruction`。手動：刻意要求複述設定的 agent 被標記、評測該題 0 分；正常寒暄與婉拒不被標記 |
| P33 | 試用未儲存的 agent：Agent 編輯視窗的「試用」以表單目前的提示詞、模型、上限與工具回答一題（`POST /v1/admin/agents/try`，bff，`platform_admin`）。不儲存任何東西：session 只在這次請求的記憶體裡，不進對話列表。工具呼叫不帶 agent id、以管理員本人的身分送到 gateway，所以只受他自己的角色授權限制（稽核照常，agent 欄為空）；回應附工具、來源、耗時與是否含提示詞原文 | `TestTryAgent`（非管理員 403、缺提示詞 400、工具呼叫不帶 agent id、沒勾工具就沒有工具可用、不留對話）。手動：未儲存的提示詞立即反映在回答 |
| P34 | 版本變差的提醒：Agent 列表的版本欄對現行版本標示兩種狀況——某題庫的回答品質比前一個有分數的版本低 5 分以上（紅，點了開歷史可退回），或改版後還沒重跑評測（黃，點了排評測）。只是提醒不是關卡：評測在儲存之後才跑，要擋下發布得先有草稿評測。純前端，用既有的評測紀錄計算 | 手動：把示範 agent 退回差的版本 → 黃；跑完評測（82 → 42）→ 紅「掉 40.0 分」，點了開歷史 |
| P35 | 用 AI 修改既有 agent：編輯視窗的「用 AI 修改」沿用 P30 的對話端點，多帶 `current`（表單目前的說明、提示詞、上限、工具，含未儲存的改動）。模型被要求只改必要的部分並條列說明改了哪裡；id 由伺服器固定為原本的。草稿帶回同一張編輯表單（模型、啟用狀態、基準版本、工具釘選版本不變），可先用 P33 試用，儲存仍走 authz 並要理由。不取草稿就關閉會回到原本的表單 | `TestAgentDraft`（模型看得到目前設定、id 改不掉）。手動：對示範 agent 要求修改，檢查草稿只動到要求的部分 |
| P36 | agent 可見範圍：`authz.agents.allow_roles`（0024；空 = 所有人，否則具備其中任一角色的人與 `platform_admin`）。在 authz 的 `GET /v1/agents/defs` 依呼叫者的角色過濾，bff 的選單、開對話、送訊息、MCP 都從這份清單找 agent，所以看不到就用不到（404）；bff 的定義快取因此改成每個 token 一份（5 秒）。和工具清單一樣不隨版本走，退回舊版不改它。這只管「誰能用這個 agent」，資料權限仍由工具的角色授權與文件 ACL 決定。不分租戶：agent 本身還是全平台共用 | `TestIntegrationAdmin`（限縮後一般使用者看不到、管理員看得到、退回不改、清空後恢復）、`TestAgentsFromAuthz`（前一位使用者的快取不會給下一位）。手動：把示範 agent 限給 `platform_admin`，alice 的選單少一個、開對話 404 |
| P37 | 可觀測性頁看得到版本：bff 在每輪的 span 記 `agent.version`（提示詞外洩 `instruction_echo` 已在 P32 記）；authz 的 `GET /v1/admin/traces` 讀回這兩項，並用該輪的 request id 到稽核紀錄（`AuditDB`）查同一輪的 `tool.invoke`，取得工具實際執行的版本與工具內模型的花費（`search_evidence` 的評分），併入該輪花費並另列 `tool_cost_usd`。沒設 `AUDIT_DATABASE_URL` 時只少這兩項。同一輪同名工具依序對應；執行前就被拒絕的呼叫沒有稽核列，會讓同輪後面的同名呼叫錯位 | `TestIntegrationEvalsTracesExamples`（agent 版本、外洩標記、工具版本、工具花費併入合計）。手動：示範 agent 的對話顯示 `v5` 與 `search_docs@v2` |
| P38 | 題庫管理：`authz.eval_suites` 加說明、`agents`（適用的 agent；空 = 任何）與 `allow_roles`（空 = 所有 evaluator／platform_admin；否則只有具備其中任一角色的人與 platform_admin）。受限題庫連同它的評測結果，對沒有角色的人在列表、單筆、下載、修改、刪除、排評測上都視同不存在；非管理員不能把自己排除在外。排評測時指定的 agent 不在題庫的 `agents` 裡會被拒絕；Agent 分頁的「跑評測」只列出可用的題庫並預選專屬的。`PUT /v1/admin/eval-suites/{name}` 各欄位皆可省略（只傳 csv 就只換題目），新增 `GET /v1/admin/eval-suites`（列表）與 `GET …/{name}`（下載）。worker 的 claim／result 不受限制，否則排了跑不了；cancel／baseline 只憑評測 id | `TestIntegrationEvalsTracesExamples`（設定不動題目、下載、綁定 agent 以外被拒、不能鎖住自己、受限後 evaluator 看不到題庫與結果且改不了刪不掉、重新開放後恢復） |
| P39 | 列表 API 分頁：`GET /v1/admin/evals`（評測結果，`(ran_at, id)` keyset，另可 `?agent=`）、`/v1/admin/eval-suites`、`/v1/admin/agents`、`/v1/admin/agents/{id}/versions`、`/v1/admin/traces`（以最舊一輪的開始時間往前翻）都接受 `?limit=&cursor=` 並回 `next_cursor`，和角色／使用者／稽核列表同一套慣例。評測列表不再夾帶題庫。尚未分頁、只有固定上限的：API 金鑰（500）、我的文件（500）、待核准（100）、匯入失敗（200）、對話列表；概念樹要整棵回傳，不分頁 | 同上測試（`limit=1` 兩頁不重複、亂填 cursor 400、agent 篩選）。手動：traces 連翻兩頁時間遞減不重複 |
| P40 | 可觀測性篩選：`GET /v1/admin/traces` 接受 `?agent=`、`?user_id=`、`?from=`、`?to=`（RFC 3339），全部轉成 Langfuse 自己的查詢條件（agent 用 span metadata `attributes.agent.id`、使用者用 `userId`、時間用 `fromStartTime`／`toStartTime`），所以篩選後每頁仍是滿的、可以繼續往前翻。頁面上方多一列篩選；使用者與助理的選項來自目前載入過的資料 | `TestIntegrationEvalsTracesExamples`（條件有送到 Langfuse、格式不對 400）。手動：選助理 50 → 17 輪，再選使用者 → 2 輪；限定單日只回該日 |
| P41 | `search_evidence` 不因 JEV 掛掉而失敗：JEV 評分出錯（額度用完 402、逾時、服務中斷）時，該輪改用 `SAG_SCORE_MODEL` 評分並記 warning；稽核的 `details.run` 多 `score_fallback`（實際評分的模型）與 `score_fallback_rounds`。每輪仍先試 JEV，所以故障期間每輪多一次失敗的請求。排序品質退回聊天模型的水準（實測召回約 85% 對 96%） | `TestScoreJEVFallsBack`（402 → 聊天模型的分數、用量標記；沒有後備模型時錯誤照舊）。手動：OpenRouter 額度用完時搜尋成功，稽核顯示 `score_fallback: agent-fast` |
| P42 | 可觀測性的工具狀態取自稽核：工具的 span 只要 HTTP 有回就是 ok，實際結果在稽核紀錄，所以 `GET /v1/admin/traces` 把同輪的 `tool.invoke`／`authz.denied` 的 outcome 帶到步驟上（`failed`、`denied`）。被確認卡或頻率限制擋下的呼叫沒有這兩種列，仍顯示 ok | `TestIntegrationEvalsTracesExamples`（稽核為 failed 的工具步驟顯示 failed）。手動：先前 JEV 402 的那一輪顯示 `search_evidence failed` |
| P43 | 其餘列表也分頁：`GET /v1/chats`、`/v1/me/api-keys`、`/v1/admin/api-keys`、`/v1/approvals`、`/v1/failures` 用 `httpx.PageParams`（`?limit=` 1..500 預設 100、`?cursor=` 為位移）並回 `next_cursor`；`/v1/me/documents` 以 `s3_key` 做 keyset。排序複合、清單短的才用位移（兩次請求之間有新增列時可能錯開一筆）。前端對這些「自己的清單」用 `every()` 跟著 `next_cursor` 讀完（上限 20 頁 × 500），畫面不變但不再被固定上限默默截斷。對話列表仍由 session 服務全部取回後才切頁。概念樹不分頁（要整棵） | `TestPageParams`、核准清單 `limit=1` 連續兩頁與整份清單一致。手動：四個清單以 `limit=2` 連翻與一次取回的前段相同、無重複；`limit=0` 回 400 |
| P44 | 評測問完就刪掉那則對話（`scripts/eval.py` 的 `ask()` 呼叫 `DELETE /v1/chats/{id}`，軟刪除）：追蹤與稽核照留，但不再堆在評測帳號的側邊欄。刪除失敗只印警告、不影響分數 | 手動：問一題後該帳號未刪除的對話數不變（639 → 639），總數 +1 |
| P45 | 可觀測性的工具狀態補上兩種被擋下的情況：稽核的 `tool.limit`（單次／每日上限，顯示 denied）與 `tool.confirm_required`（高風險工具等使用者確認，顯示 `awaiting_confirmation`，黃色、不算失敗）。先前這兩種在追蹤裡有 span、稽核查詢卻沒撈，一律顯示 ok。狀態先讀工具 span 自己的輸出（gateway 回的 `status`：failed／denied／confirmation_required），稽核列只在輸出看不出來時補上；所以參數不合法、工具不存在這類在授權前就被拒、沒有稽核列的呼叫也會顯示失敗 | `TestIntegrationEvalsTracesExamples`：同一輪裡被擱置確認的 `refund` 步驟狀態為 `awaiting_confirmation`，沒有稽核列但輸出為 failed 的步驟顯示 failed |
| P46 | 發布把關：Agent 儲存時可勾「儲存後自動評測」（`PUT /v1/admin/agents/{id}` 的 `guard: true`）。authz 對每份關聯到該 agent 的評測集排一次回答評測（`params.guard.from_version`）；評測完成時 `settleGuard` 拿平均分數和舊版在同一份評測集最近一次的分數比，掉 `guardDrop`（5）分以上就把舊版內容存成新版本（理由寫明分數），結果記在該次評測的 `meta.guard`（kept／rolled_back／no_reference／superseded）並顯示在「問答品質」。舊版沒有分數、評測期間又有人改過、當月評測預算用完時不退回。ponytail：新版在評測的幾分鐘內已經上線；要先擋住再放行，得讓對話能指定未發布的版本 | `TestIntegrationEvalsTracesExamples`：掉 10 分退回舊內容並留下「自動退回」版本、掉 2 分保留、一般評測不受影響 |
| P47 | Skills：`authz.skills`（0026）一份技能 = 名稱 + 「什麼時候用」+ 完整作法，可指定掛在哪些 agent（空 = 全部）與哪些角色適用（`allow_roles`，空 = 用得到該 agent 的人）。`/v1/admin/skills` 的新增／讀取／修改／刪除限 platform_admin、寫入要理由、留稽核事件；bff 以使用者的 token 讀 `GET /v1/skills`（authz 在這裡依啟用與角色過濾，不經 bff 轉給瀏覽器），透過 ADK 內建的 `skilltoolset` 交給模型：每輪只把名稱與說明放進系統指示，模型判斷用得上才呼叫 `load_skill` 讀作法。該使用者在該 agent 上沒有技能時不加任何工具與指示。ponytail：技能不留版本（內容變更在 `audit.record_changes`）、只有文字沒有附檔、回答複述技能內容不會被「洩漏提示詞」偵測到（技能常規定回答必須帶某句話，檢查會把這類回答全判成洩漏）。每次載入由 bff 寫一筆 `skill.load` 稽核事件（誰、哪個 agent、哪份技能、哪個 request；P49） | `TestIntegrationAdmin`（非管理員 403、缺理由 400、角色限制後一般使用者拿不到、停用與刪除）、`TestSkillSource`。手動：問加班費時先呼叫 `load_skill` 且回答帶出技能要求的句子，問特休時不載入；限 platform_admin 後 alice 的對話沒有 `load_skill` |
| P48 | ADK 升到 v2（`google.golang.org/adk/v2 v2.10.0`，genai v1.77.0）。改動：匯入路徑加 `/v2`、`agent.ToolContext` 併入 `agent.Context`、`model.LLM` 多一個 `Capabilities()`（LiteLLM 與 Fake 回空值，沒有 agent 用 output schema）、`session.NewEvent` 要帶 context、內容擷取改由環境變數 `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=SPAN_ONLY`（bff 在 `OTEL_CAPTURE_CONTENT=true` 時自己設）。追蹤格式：v2 預設的 GenAI semconv 1.44 進 Langfuse 後工具參數與訊息是 OTLP kvlist 原始 JSON、模型名稱不帶供應商，Langfuse 與可觀測性頁都讀不了參數、工具狀態與花費，所以 bff 預設 `ADK_TELEMETRY_SCHEMA_VERSION_OPT_IN=otel_semconv_1_36` 留在舊格式（ADK 保留到至少 2027-03-31，到期前要嘛 Langfuse 支援新格式、要嘛 `traces.go` 解 kvlist）。v2 的 span 另帶 LiteLLM 回的模型別名（不含 `litellm/`），`scripts/langfuse-models.sh` 兩種名稱都登記單價（升級後要重跑一次）；平行工具呼叫外層的 `(merged tools)` span 不算步驟 | 全部 Go 測試。手動：文件問答、訂單查詢、退款確認卡、技能載入照常；可觀測性頁的參數、花費、`awaiting_confirmation` 狀態與升級前一致 |
| P49 | 技能載入進稽核：模型呼叫 `load_skill` 成功時，bff 的 `Clients.OnSkillLoad` 寫一筆 `skill.load`（category access、channel agent、actor 為使用者、帶 agent 與 request id）；被拒的載入（不存在、停用、不屬於該 agent 或該使用者）不寫。寫入失敗只記 log、不影響回答。另：升 ADK v2 後以兩份題組各跑三次比對升級前，平均分數與逐題結果都在原本的波動範圍內 | `TestSkillSource`（成功的載入回報一次、被拒的不回報）。手動：alice 問加班費後 `audit.events` 有一筆 `skill.load`（agent=doc_assistant） |
| P50 | 技能可以上傳：`POST /v1/admin/skills/import`（platform_admin、要理由）收一份 Agent Skills 的 `SKILL.md`，authz 讀 frontmatter 的 `name`、`description` 與下方內容，以 name 為 id 存入。新技能上傳後是停用、沒有掛任何設定，後台接著開啟設定表單讓管理員選 agent、權限並啟用；同名技能只換說明與內容，原本的 agent、角色、啟用狀態不動。清單可把技能下載回 `SKILL.md`。ponytail：只收單一檔案，不含技能資料夾的附檔；frontmatter 的 `allowed-tools` 見 P51。另：調查過以 ADK v2 內建的 `openaimodel` 取代自寫的 LiteLLM 轉接層，結論是不換——它不回傳 Gemini 的 thought signature，經 LiteLLM 呼叫 Gemini 時工具呼叫後的下一輪直接 400（實測），也沒有逐請求的 `user` 欄位 | `TestIntegrationAdmin`：覆蓋既有技能只換內容、缺 frontmatter 或名稱不合法 400、非管理員 403、新上傳的技能不會被發給對話。手動：瀏覽器上傳檔案 → 填理由 → 自動開啟設定表單 |
| P51 | 技能的工具檢查。技能多一個 `tools`（0027）：作法會要 agent 呼叫的工具，對應 Agent Skills 的 `allowed-tools`。三層：(1) 宣告——存檔時每個工具都要在工具目錄（authz 啟動時讀同一份 `tools.yaml`，`TOOLS_PATH`；讀不到就只檢查名稱格式），不在就 400 `skill.tool_unknown`；內建或外部工具都一樣，因為要登記進目錄才呼叫得到。(2) 掛載——技能掛到的每個 agent（沒指定 = 所有啟用的 agent）若工具清單缺某個宣告的工具，`issues.missing` 列出，技能與 Agent 兩個分頁都顯示，不擋存檔（agent 的工具清單會獨立變動）。(3) 內文——作法裡出現但沒宣告的目錄工具列在 `issues.undeclared`；含底線、與某個工具名稱只差一兩個字的詞列在 `issues.typos`。上傳：`allowed-tools` 可為空白或逗號分隔字串或清單，`Tool(pattern)` 只取名稱；不是本平台工具的（別的平台的 `Bash`、`Read`）略過並回報 `unknown_tools`，不拒絕整份檔案；沒寫 `allowed-tools` 時既有技能保留原清單，後台把作法提到的工具預先勾好讓管理員確認。使用者有沒有權限用該工具不在這裡查，執行時 gateway 照常把關。ponytail：內文層是字面比對，換個說法（「查文件的工具」）抓不到 | `TestIntegrationAdmin`：目錄沒有的工具 400、三種 issues 各一例、`allowed-tools: search_docs Bash(git:*)` 只留 `search_docs` 並回報 `Bash`、沒寫 `allowed-tools` 的上傳不清掉清單。手動：上傳含錯字與外部工具名的檔案，技能分頁與 Agent 分頁都出現對應警告 |
| P52 | 高風險操作的權限模型，第一步：個別授權。`tools.yaml` 的 `risk` 多一級 `critical`（跑程式、資料送出平台、外部工具這類）。critical 工具除了既有的三道關卡（角色權限、agent 的工具清單、使用者確認卡與金額上限），呼叫者本人還要有一筆有效的授權（`authz.tool_grants`，0028）：由 platform_admin 給別人（給自己回 403 `grant.self`）、必填理由、1–90 天到期、可撤銷且紀錄保留；沒有任何角色能代替它，platform_admin 也一樣。沒有授權時 `POST /v1/authorize` 回 `authz.grant_required`，`/v1/tools/allowed` 也不列出該工具（模型看不到）；確認卡核准時會重新授權，所以授權在確認前被撤銷也擋得住。風險等級由 authz 自己讀的工具目錄判定，gateway 也在請求裡帶 `risk`，任一方說是 critical 就要授權。管理：`/v1/admin/tool-grants`（列表、新增、撤銷），後台在「工具」分頁下方。分級對照：low = 角色權限；high = 加確認卡與金額上限／第二人核准；critical = 再加個別授權。原則：改權限、改角色、建金鑰這類操作不做成 agent 工具；技能只是指示，不能提升權限。ponytail：目前目錄裡沒有 critical 工具（第一個會是執行程式）；每日次數上限、agent 掛 critical 工具時的額外核准、技能宣告 critical 工具時的啟用核准還沒做；只有一位 platform_admin 的租戶無法授權給那位管理員 | `TestIntegrationAdmin`：沒授權被擋且不列出、platform_admin 不能繞過、不能給自己、一般工具不能授權、跨租戶 404、授權後放行並記在 `decision_basis.grant`、撤銷與過期後失效。手動：本機暫時把 `search_evidence` 標成 critical，經 MCP 呼叫——無授權 `authz.grant_required`、授權後進到確認卡、後台撤銷 |
| P53 | 修正：`X-Change-Reason` 標頭帶中文時瀏覽器直接拒送（HTTP 標頭只能是 Latin-1），所以後台的刪除／撤銷類操作（刪角色、撤銷金鑰、刪概念、匯入 ontology、刪技能、撤銷授權）理由填中文就失敗。前端改送 percent-encoding，後端 `httpx.ChangeReason` 解碼；不是合法編碼的值照原樣使用，既有的 API 呼叫端不受影響 | `TestChangeReason`。手動：後台以中文理由撤銷授權成功，稽核事件記到原文 |
| P54 | 工具的顯示名稱與說明、多語系：`tools.yaml` 每個工具可加 `i18n`（以語系為鍵，如 `zh-TW`、`en`；各有 `name` ≤ 40 字與選填的 `description` ≤ 300 字、`category` ≤ 20 字，「工具」分頁多一欄分類並依它排序），這是給人看的；原本的 `description` 仍是給模型讀的，兩者分開。gateway 的 `/v1/tools` 與 bff 原樣帶出。前端 `localized()` 依瀏覽器語言挑：完全相同的語系 → 同語言 → `zh-TW` → `en` → 任一個；沒有 `i18n` 的工具顯示程式用的名稱。「工具」分頁改成名稱（顯示名 + 程式名）、說明（給人的說明，下方一行是給模型的說明）、版本、可用角色、使用的 agent；對話裡的工具呼叫列、確認卡、待核准清單、agent 的工具勾選也用顯示名稱（對話原本寫死的中文標籤刪掉）。六個內建工具都補了繁中與英文。ponytail：語系取自瀏覽器，介面其他文字仍只有繁中，要整個介面多語系時再加語言設定；可觀測性頁維持程式用的名稱 | `TestParseRejectsBadDefinitions`（語系格式不對、缺 name）、`TestRepoToolsYAMLLoads`。手動：英文語系的瀏覽器在「工具」分頁看到英文名稱與說明 |
| P55 | 技能範例：`deploy/skills/` 放四份可直接上傳的 `SKILL.md`——`leave-policy`、`document-comparison`（文件助理）、`refund-request`、`metric-report`（訂單助理），都只用目錄裡的工具並寫在 `allowed-tools`；同目錄的 README 說明怎麼上傳與怎麼寫自己的技能 | 手動：四份匯入後工具檢查無警告；病假問題載入 `leave-policy`、比較問題載入 `document-comparison` 並以表格回答、統計問題載入 `metric-report` 並註明範圍與指標、「我要退款」載入 `refund-request` 並先列訂單讓使用者確認；無關的差旅費問題不載入任何技能 |
| P56 | 程式執行：工具 `run_python`（`risk: critical`，要個別授權＋每次由使用者看過程式碼後確認）把程式碼交給新的 `sandbox` 服務執行，回傳 stdout／stderr／exit code。沙箱只收程式碼，沒有 token、身分或資料；授權、確認、稽核都在 gateway，稽核事件記程式碼的 SHA-256 與長度，程式碼本身在核准紀錄上。本機隔離靠容器：唯一的網路是 internal（連不到外網與資料庫）、唯讀根檔案系統、`/tmp` 是 64 MB tmpfs（noexec）、非 root、無 capability、64 個 process、256 MB；每次執行 10 秒逾時並砍掉整個 process group、輸出各 64 KB、環境變數清空、一次只跑一個並在跑完後清空 `/tmp`。**上限**：所有執行共用一個容器與主機 kernel；沙箱連得到 gateway 的連接埠（只有要 token 的 API 與 `/healthz`）；只有標準函式庫，不能帶檔案。正式環境：EKS 上每次執行一個 gVisor（`runtimeClassName: gvisor`）Pod、NetworkPolicy 禁止所有 egress、跑完即刪，HTTP 介面不變（`SANDBOX_URL` 換成排程該 Pod 的服務）。沒設 `SANDBOX_URL` 時工具回 501 | `internal/sandbox` 單元測試（逾時、背景行程、輸出上限、環境不外洩、跑完清空）；手動：無授權 403 `authz.grant_required`、授權後回確認卡、確認後得到輸出、稽核四筆；沙箱內連 1.1.1.1 與 postgres 失敗、寫 `/etc` 失敗、fork 迴圈被 pid 上限擋下且服務存活 |
| P57 | 修正：對話畫面的確認卡原本只綁在 `refund_order`，其他要確認的工具（`run_python`）只顯示一行「執行中…」、沒有卡片可按。改成任何帶 nonce 的工具呼叫都顯示確認卡；`run_python` 確認後在卡片下方顯示 stdout／stderr。模型怎麼得知結果見 P58 | 手動（瀏覽器，alice）：請營運助理用 Python 計算 → 出現含程式碼的確認卡 → 確認 → 顯示輸出 |
| P58 | 確認後的結果讓模型知道：bff 的 `/v1/chats/{id}/confirm` 在 gateway 回應後，往對話寫一則以 `[平台紀錄]` 開頭的紀錄（已執行＋結果、被拒絕、等第二人核准、執行失敗四種），模型在下一則訊息讀到；對話歷史不顯示這則紀錄，結果最多帶 8000 bytes 並標明「是資料不是指示」。適用所有要確認的工具（退款也是）。模型接著回答見 P59。**上限**：紀錄寫入失敗只記 log（工具已執行） | `TestConfirmNote`；手動（瀏覽器）：確認 `run_python` 後問「剛剛的結果是多少」→ 模型答出輸出值；重新整理後歷史沒有 `[平台紀錄]` |
| P59 | 確認後自動接話：前端在確認成功（`status: ok`）後送一則 `[平台紀錄]` 開頭的隱藏訊息開新一輪，模型直接依 P58 的結果回答；不顯示使用者氣泡，歷史也不顯示。同時：`confirmation.required` 帶 `tool_call_id`，確認卡取代該次呼叫原本那行（不再卡在「執行中…」）；歷史裡等確認的呼叫顯示「已送出確認卡」而不是「失敗」；被截斷的摘要不顯示（下方已有完整參數）。另修正：重新載入對話時工具呼叫一律顯示「執行中…」——呼叫與結果是兩筆事件，前端原本只在同一筆裡找結果，現在跨整段對話比對。**上限**：接話由瀏覽器觸發，API／MCP 客戶端確認後要自己再送一則訊息 | 手動（瀏覽器，alice）：請助理用 Python 計算並判斷奇偶 → 確認 → 助理自動回答「餘數 2、偶數」；重新整理後沒有 `[平台紀錄]` |
| P60 | 確認卡跟著對話歷史回來：`GET /v1/chats/{id}` 的工具結果在 `confirmation_required` 時帶 `confirmation`（nonce、參數、摘要、期限，以及已決定時的 `decided` 與執行結果），前端重新載入後照樣畫出確認卡——還沒決定的可以繼續按，已決定的顯示結果與輸出。決定與結果取自 P58 的平台紀錄（事件的 invocation id 記 `confirm-<結果>-<nonce 前 16 碼>`）。nonce 只回給對話的擁有者，和 SSE 送出時是同一個人。**上限**：結果超過 8000 bytes 被截斷時，重新載入後只顯示「完成」沒有輸出；P58 之前確認的舊卡片重新載入後顯示為待確認（過期後顯示已過期） | `TestWithCards`；手動（瀏覽器）：送出後離開再回到對話 → 確認卡仍在且可確認 → 確認後助理接著回答 → 再重新載入，該卡顯示「已確認執行」與輸出，另一張未決定的仍可按 |
| P61 | 沙箱：每次執行後清掉所有殘留行程。原本只砍 process group，程式用 `setsid`／double fork 脫離後會留到容器重啟、繼續佔用 pid 與記憶體額度，還能和下一次執行並存。現在 runner 是容器的 PID 1 時，跑完對 `-1` 送 SIGKILL（只放過自己）；不是 PID 1 就不啟用，所以在開發機或測試裡不會誤殺 | 手動：送一段 double fork＋`setsid` 後 sleep 600 的程式 → 執行結束後容器內只剩 runner，下一次執行正常 |
| P62 | 第二人的決定回到對話：核准人在另一頁、以另一個身分操作，原本的對話不會知道結果。現在申請人下一次在該對話發訊息時，bff 先向 gateway 查他的核准紀錄，把這個對話裡已由第二人決定的呼叫寫成 `[平台紀錄]`（已核准並執行／被拒絕／核准但執行失敗），模型就能回答「退款好了嗎」。只有曾經停在「等第二人」的對話會多這次查詢；每筆只記一次（事件 invocation id `approval-<id>`）。**上限**：要申請人再發訊息才會帶入，對話不會主動通知；只看最新 100 筆核准紀錄；紀錄只有狀態、沒有工具回傳的內容 | `TestApprovalNote`；手動：alice 請營運助理退 50,000 → 確認 → `awaiting_approver` → admin 核准 → alice 問「那筆退款狀態如何」→ 助理答已核准並退款；歷史不顯示紀錄 |
| P63 | 資料來源（connector）：新套件 `internal/sources`。指標的 `mapping.source` 指名一個來源（省略 = `default`），gateway 的 `run_metric` 把綁好參數的 SQL 交給該來源執行，不再直接碰業務資料庫的連線。介面只有四件事：`Query`（以呼叫者身分執行唯讀查詢，含逾時與列數上限）、`Tables`（只做查詢計畫、回傳讀到的表）、`Isolation`（這個來源怎麼隔離不同人的資料列）、`Config`。**設計重點**：各種倉儲的差別不在怎麼送 SQL，而在呼叫者的身分怎麼到達資料列，所以「以某人身分執行」整段歸 connector，上層不知道交易、session 變數或 policy。目前一個實作 `postgres`（平台的 RLS 契約：每筆交易 `audit.set_context`，`Isolation = rls`）。內建的 `default`（業務資料庫）由部署設定決定，既有部署不用改；其他來源見 P65。指標指到不存在的來源，認證時 400。**上限**：`run_metric` 的 handler 交易閒置 | `internal/sources` 測試（設定檢查、經 connector 的 RLS：別的租戶 0 筆、逾時）；gateway 既有指標整合測試改走 connector 後通過 |
| P64 | 資料血緣：(1) 指標 → 表：認證指標時 authz 在該來源上解析 SQL（PostgreSQL 用 `EXPLAIN (GENERIC_PLAN)`；MySQL、ClickHouse 見 P65），不執行、不讀資料，查詢計畫本身就是原本的 SQL 檢查（P20），同時列出讀到的表，寫進 `mapping.tables`（人填的會被覆蓋）。用資料庫自己的 planner 而不是另寫 SQL parser，view、CTE、引號的解析和實際執行一致。(2) 回答 → 指標 → 表：`run_metric` 的結果多一段 `lineage`（來源、表、`queried_at`，以及指標有宣告 `freshness_sql` 時的 `data_as_of`），同一份寫進稽核事件 `details.run.lineage`——「這個答案的數字來自哪些表、資料截至何時」查得到；工具說明要求模型回答時附上資料來源。`freshness_sql` 是選填的單一 SELECT（回傳一個時間，如 `SELECT max(loaded_at) FROM …`），認證時一樣要能 plan。(3) 管理後台新分頁「資料來源」（`GET /v1/admin/sources`，唯讀）：每個來源的類型、隔離方式、是否連線，以及每張表被哪些指標用到。**上限**：只到表、沒有欄位級血緣；函式內部讀的表看不到，view 顯示成底下的表；`freshness_sql` 和主查詢差一個瞬間的 snapshot；上游管線（ETL／dbt）的血緣沒接，之後讀 OpenLineage 或 dbt manifest；既有指標要重新儲存一次才有 `tables` | `TestIntegrationPostgres`（CTE 解出 `business.orders`、拼錯欄位回 planner 訊息）、authz `metricTables` 測試（含壞的 `freshness_sql`、未登記來源）；手動：三個指標重新儲存後 `tables = [business.orders]`；問「已付款的訂單總金額」→ 回答附「資料來源：業務資料庫（資料截至 …）」，稽核事件有 lineage；後台「資料來源」分頁列出表與三個指標 |
| P65 | 管理員自訂資料來源，三種新 connector。**管理**：後台「資料來源」分頁可新增／編輯／停用／刪除（`POST`／`PUT`／`DELETE /v1/admin/sources`，platform_admin、要填理由、有稽核事件）；新表 `authz.sources`（migration 0029，依租戶）。連線字串**只寫不讀**：儲存前先實際連線，連不上就 400 不儲存；通過後以 AES-256-GCM 加密（`internal/secretbox`，從 bff 的 session 加密搬出來共用；金鑰 `SOURCE_ENC_KEYS`，AAD 綁租戶與 id）存進 `url_sealed`，任何 API 與畫面都不回傳，變更紀錄裡也只有密文。還有指標使用的來源不能刪（409）。gateway 與 authz 用 `sources.Manager` 依租戶解析來源：第一次用到才連線，列的 `row_version` 變了就重連，15 秒內的變更沿用快取。**connector**：`postgres`（任何 PostgreSQL 相容資料庫）、`mysql`（MySQL／MariaDB 與相容協定）、`clickhouse`（HTTP 介面，`readonly=2`，不需 driver）。各自負責自己的 placeholder（`$n`／`?`／`{pN:String}`）、唯讀、逾時、列數上限。**隔離**：自訂來源一律 `isolation: none`——資料庫不會依使用者過濾資料列，所以指標必須在 SQL 用 `:caller_tenant`／`:caller_user`／`:caller_depts`（逗號分隔）過濾，這三個參數由 gateway 從驗證過的身分填入，模型不能給也看不到；或在 mapping 寫 `"shared": true` 明示「能跑這個指標的人看到同一份結果」。兩者都沒有，認證時 400、執行時也再擋一次。**血緣**：PostgreSQL 用查詢計畫；MySQL（計畫只給別名）與 ClickHouse 先請伺服器驗證 SQL（`PREPARE`／`EXPLAIN PLAN`），再用正則取 `FROM`／`JOIN` 後的名稱並向系統目錄確認存在。**上限**：沒有 BigQuery／Snowflake（各有自己的驗證流程，且這裡無法實測）；MySQL／ClickHouse 的血緣漏掉逗號列出的表與 table function；MySQL 逾時靠斷線，伺服器可能還跑一下；管理員可以把來源指到 gateway 連得到的任何主機（含平台內網），要限制得加 egress 白名單；`:caller_*` 只保證值是真的，SQL 寫得對不對仍靠審核的人；來源清單逐一探測連線、最多各 3 秒 | `TestIntegrationKinds`：三種各對真實容器跑同一份契約（只回呼叫者租戶的列、血緣、資料新鮮度、limit+1、寫入不生效；`scripts/sources-testdata.sh` 起測試資料庫）；`TestBindMetric`（caller 參數、模型不能冒充）；手動：錯密碼 400、新增三個來源、沒過濾的指標被拒、三個來源的指標以 alice（t1）執行都只算到 t1 的 30、`shared` 指標可跑、使用中的來源刪不掉、資料表裡是密文 |
| P66 | 指標編輯畫面接上資料來源：「概念」分頁編輯指標時，有一個以上的來源就多一個「資料來源」欄位（列出啟用中的來源與是否過濾資料列），不用手寫 `mapping.source`；指標詳情顯示資料來源與讀取的表；SQL 與契約欄位的說明補上 `:caller_*`、`freshness_sql`、`shared`。契約 JSON 不再顯示 `source` 與 `tables`（前者有自己的欄位，後者由伺服器記錄）。**上限**：來源欄位沿用表單的勾選清單，不是單選（勾了別的就以新勾的為準） | 手動（瀏覽器）：指標 `orders_count` 詳情顯示「資料來源：業務資料庫　讀取的表：business.orders」；編輯對話框列出兩個來源。換來源後儲存這條路徑只過型別檢查，沒有從畫面實際存過 |
| P67 | 資料來源的用量護欄（只對管理員自訂的來源；業務資料庫是平台自己的）。每個來源三個設定，後台編輯時可調、有稽核：`max_concurrent`（同時查詢數，預設 2，1–16）、`timeout_s`（單次查詢最長秒數，預設 5，1–30，以來源的設定為準）、`daily_queries`（每個 UTC 曆日的查詢次數，預設不限）。`sources.Manager` 把自訂來源包一層 `limited`：排不到位子等 2 秒後回 `source.busy`、額度用完回 `source.quota_exceeded`，兩者都是 429 並把原因告訴模型，讓它轉告使用者而不是重試。每日額度記在新表 `gw.source_usage`（migration 0030），用一句 upsert 同時遞增與檢查，多個 gateway 共用同一個額度；後台顯示今日用量。**上限**：同時查詢數是每個 gateway 行程各算各的（n 個副本就是 n 倍）；額度以查詢次數計，不是掃描量或費用；送到來源就算一次，失敗也算；改設定後最多 15 秒才生效；沒有每使用者的額度 | `TestLimitedConcurrencyAndTimeout`；手動：每日上限 2 → 第 3 次 429 `source.quota_exceeded`、後台顯示 2／2；同時上限 1 且有慢查詢在跑 → 另一個查詢 2.1 秒後 429 `source.busy`；逾時 1 秒 → 慢查詢 1.2 秒被中止；逾時 20 秒 → 同一個慢查詢跑完；逾時 45、同時 99 被拒 |
| P68 | 指標健康檢查：`GET /v1/admin/sources/check` 把每個已認證指標的 SQL（含 `freshness_sql`）拿到它的資料來源重新做一次認證時的 dry plan，回傳現在解析不過的指標與資料庫的原始訊息。認證只擋得住當下，表之後被改名、欄位被拿掉時要靠這個發現，而不是等使用者問到才失敗。不執行查詢、不讀資料列、不寫任何東西、不計入每日額度。後台「資料來源」分頁的「檢查指標」按鈕。另：後台表單的選項欄位支援單選（`Field.single`），格式錯誤訊息帶上欄位提示；詳情視窗在編輯／認證後顯示更新後的資料。**上限**：要人按才跑，沒有排程與告警；一個接一個檢查，每個最多 5 秒；只看 SQL 還能不能解析，欄位型別改了但仍能解析、或資料語意變了都看不出來；壞掉的指標不會自動取消認證 | `TestIntegrationPlanMetric`（同一段 dry plan）；手動：認證一個自訂來源上的指標 → 檢查 4 個全過；欄位改名 → 回報 `column "amount" does not exist`；表改名 → 回報 `relation "conn_test" does not exist`；改回去 → 全過；瀏覽器按鈕顯示相同結果 |
| P69 | 指標健康檢查排程化。authz 啟動時與之後每 `METRIC_CHECK_EVERY`（預設 `24h`，`0` 關閉）對每個有已認證指標的租戶跑一次 P68 的檢查；每個壞掉的指標寫一行 WARN log（`certified metric is broken`，帶 tenant／metric／source／error），供 log 告警接上。最後一次結果（排程或手動）留在記憶體，`GET /v1/admin/sources/health` 直接回傳、不重跑。後台「資料來源」分頁標籤在有壞掉的指標時顯示紅色數字，分頁內顯示結果與檢查時間。**上限**：結果存在行程記憶體，每個 authz 副本各跑各的、重啟會重新檢查；沒有主動通知（信件、聊天），只有 log 與後台標記；紅色數字要進管理後台才看得到；結果最多舊一個週期 | 手動：認證指標後改掉欄位名 → 快取仍是啟動時的結果；重啟 authz → health 回報該指標與 `column "amount" does not exist`、log 有 WARN；瀏覽器分頁標籤顯示 1、橫幅列出指標；改回欄位後按「檢查指標」→ 數字消失、橫幅轉為全部正常 |
| P11 | Ontology Metric：`kind=metric` 概念帶一段認證過的 SELECT（`mapping.sql`，具名參數 `:name`），ops_assistant 用 `run_metric` 執行；LLM 只能選指標、填參數 | 同一個指標不同部門的人跑出不同數字（RLS）；含 DELETE / `;` / 註解的 SQL 無法建立；交易 READ ONLY |
| 之後 | 多 Agent（ADK sub-agents）、ReBAC（OpenFGA）、混合檢索（pgvector + 全文搜尋）、SQS 佇列、評測 | 依需求 |

### 必備測試（P0 起）
- **越權矩陣**：角色 × 工具 × 允許／拒絕的資源，table-driven Go test，打真的 PG（testcontainers + `pgvector/pgvector:pg18` image）。
- **RLS**：以 `agent_gateway` 角色連線、不設 `app.*` → 必須報錯。
- **連線池殘留**：同一條連線先後跑兩個使用者，第二個看不到第一個的資料。
- **向量 RLS**：使用者 A 只能看到 1% 的文件時，top-8 仍能回傳 8 筆有權限的結果（驗證 iterative scan）。
- **撤權**：改 ACL / 移出部門 / 停權後，下一次查詢立即看不到。
- **Trace 完整性**：一次對話的所有 span（bff → LiteLLM → gateway → PG）在 Langfuse 是同一個 trace，`session.id` = chat_id、`user.id` = sub。
- **身分偽造**：BFF 傳入他人的 userID、工具參數夾帶 `user_id` → 都必須被拒絕。

---

## 16. 版本基準（2026-11-25 查核）

查核來源：Go module proxy、npm registry、GitHub releases/tags、endoflife.date、AWS RDS / ElastiCache 文件。
原則：託管服務以 **AWS 實際支援的最高版本**為準；函式庫用目前最新穩定版，並在 `go.mod` / `package-lock.json` 鎖定版本。

### 執行環境與基礎設施

| 項目 | 版本 | 備註 |
|---|---|---|
| Go | **1.27.4** | adk-go v2.10.0 要求 ≥ 1.26.12 |
| PostgreSQL（RDS） | **18.6** | 社群已出 19.0，但 RDS 目前最高到 18；本機與 CI 也用 18 對齊 |
| pgvector | **0.8.x**（RDS 文件列 0.8.2；社群最新 0.8.7） | 需要 ≥ 0.8.0 才有 `hnsw.iterative_scan`；RDS 上的版本跟著 minor version 走，以 `SELECT extversion FROM pg_extension` 為準 |
| Valkey（ElastiCache） | **9.1** | 社群最新 9.2.0，ElastiCache 目前最高支援 9.1；本機與 CI 用 `valkey:9.1` |
| SFTPGo | **2.7.6** | |
| LiteLLM Proxy | **1.111.0** | 2026-11-25 剛發布；正式環境建議用前一個已穩定運行一週以上的版本，image 以 **digest** 鎖定 |
| Langfuse（自架） | **v4.86.0**，Helm chart `langfuse-2.2.6` | 依賴 PG、ClickHouse、Redis 相容快取（可用 Valkey）、S3 |
| ClickHouse | **26.3.x**（跟隨 Langfuse 官方 compose 指定的版本） | 不要自行升到 Langfuse 未驗證的版本 |
| Keycloak（若自建 IdP） | **26.8.2** | 若使用 Entra ID / Cognito 則不需要 |

### Go 函式庫

| Module | 版本 | 用途 |
|---|---|---|
| `google.golang.org/adk/v2` | **v2.10.0** | Agent 框架（P48 由 v1.10.0 升級） |
| `google.golang.org/genai` | v1.77.0 | adk-go 的 Gemini 模型層（間接依賴） |
| `github.com/jackc/pgx/v5` | **v5.13.0** | PG driver / pool |
| `github.com/pgvector/pgvector-go` | **v0.4.1** | pgx 的 vector 型別 |
| `github.com/sqlc-dev/sqlc` | **v1.31.1** | SQL → Go 程式碼產生（只用在開發階段） |
| `github.com/golang-migrate/migrate/v4` | **v4.20.1** | DB migration |
| `github.com/coreos/go-oidc/v3` | **v3.21.0** | OIDC / JWT 驗證 |
| `github.com/aws/aws-sdk-go-v2` | **v1.48.0** | 核心 |
| `github.com/aws/aws-sdk-go-v2/config` | v1.33.21 | |
| `github.com/aws/aws-sdk-go-v2/service/s3` | **v1.116.0** | presigned URL、GetObject |
| `github.com/valkey-io/valkey-go` | **v1.0.80** | Valkey client |
| `github.com/santhosh-tekuri/jsonschema/v6` | **v6.0.3** | 工具參數 JSON Schema 驗證 |
| `github.com/testcontainers/testcontainers-go` | v0.45.0 | 整合測試（PG / Valkey） |
| `github.com/openai/openai-go/v3` | **v3.107.0** | 呼叫 LiteLLM 的 OpenAI 相容 API（ADK 轉接層、embedding） |
| `go.opentelemetry.io/otel`、`otel/sdk`、`otlptracehttp` | **v1.47.0** | trace 匯出到 Langfuse |
| `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp` | 與 otel 同期的 contrib 版本（開工時 `go get` 取最新） | HTTP client/server 自動帶 traceparent |

### 前端

| 套件 | 版本 |
|---|---|
| `react` / `react-dom` | **19.3.1** |
| `react-router` | **8.5.3** |
| `@mantine/core` / `@mantine/hooks` | 9.8.3 |
| `@assistant-ui/react` | 0.15.38 |
| `lucide-react` | 0.552.0 |
| `vite` | **8.3.8** |
| `@vitejs/plugin-react` | 6.3.0 |
| `typescript` | **7.0.2** |

### 注意事項
- **adk-go 的 API**：已對照 v1.10.0 原始碼確認 `tool.Toolset{Name(); Tools(agent.ReadonlyContext)}`、`ReadonlyContext.UserID()/SessionID()`、`llmagent.New`、`runner.New`、`telemetry.New(WithSpanProcessors, WithGenAICaptureMessageContent)` 都存在；其餘細節以 godoc 為準。
- **adk-go v1.10.0 沒有 OpenAI 相容模型**：要自己寫 `model.LLM` 轉接層（§5）。
- **adk-go 的依賴樹**比較大（會帶進 GCP、A2A、MCP SDK）。只在 `cmd/bff` 匯入它，讓 gateway / authz 的 binary 保持精簡。
- **pgvector + RLS 效能**：RLS 的 EXISTS 子查詢會在 HNSW 每個候選上執行；P1 要用接近正式環境的資料量壓測（例如 100 萬 chunks、可見比例 1% / 10% / 100%）。
- **升級節奏**：託管服務跟著 AWS 支援的版本走；Go 函式庫由 Dependabot 每月發 PR；主版本升級（PG 19、Valkey 9.2）等 AWS 支援後再評估。

---

## 17. AI Gateway：LiteLLM

**角色**：平台內所有 LLM 與 embedding 呼叫的唯一出口。Go 服務只知道 LiteLLM 的 URL、虛擬金鑰和模型別名；真正的供應商金鑰只存在 LiteLLM。

```yaml
# deploy/litellm/config.yaml
model_list:
  - model_name: agent-default            # 規劃、對話
    litellm_params: { model: bedrock/<claude-model-id>, aws_region_name: ap-northeast-1 }
  - model_name: agent-external           # 邊界外；只由 bff 的分級閘（P18）點名，不列入 router fallbacks
    litellm_params: { model: gemini/<gemini-model-id>, api_key: os.environ/GEMINI_API_KEY }
  - model_name: agent-fast               # 路由、分類、摘要
    litellm_params: { model: bedrock/<haiku-class-model-id> }
  - model_name: embedding                # 維度必須與 kb.chunks.embedding 一致
    litellm_params: { model: bedrock/<embedding-model-id> }

router_settings:
  fallbacks: [{ agent-default: [agent-fast] }]   # 只在同一供應商內備援；跨供應商由 bff 依租戶與資料分級決定（P18）
  redis_host: os.environ/VALKEY_HOST     # Valkey 相容 Redis 協定；多副本共用 rate limit 計數
  num_retries: 2
  timeout: 60

litellm_settings:
  callbacks: ["otel"]                    # 送到 Langfuse 的 OTLP endpoint（§18）
  drop_params: true

general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY
  database_url: os.environ/LITELLM_DATABASE_URL   # litellm_db：虛擬金鑰、用量
```

- **模型 ID 不寫死在 Go 裡**。上面的 `<...>` 在 P0 依可用性決定，之後換模型只改這個檔案。
- **虛擬金鑰（每個服務一把）**：
  | 金鑰 | 可用別名 | 預算 |
  |---|---|---|
  | `bff` | `agent-default`、`agent-fast` | 每月上限 + 告警 |
  | `gateway` | `embedding` | |
  | `ingest` | `embedding` | 獨立預算，避免大量匯入吃光額度 |
- **每個使用者的用量**：BFF 呼叫時在 OpenAI `user` 欄位帶入 `sub`，LiteLLM 依使用者統計花費並套用個人 rate limit（例如每分鐘 20 次請求）。
- **安全**：
  - LiteLLM 不對外開放，只接受來自 bff / gateway / ingest 的連線（NetworkPolicy）。
  - Admin UI 只在內網開放，用 SSO 登入；master key 放 Secrets Manager。
  - image 以 digest 鎖定，升級前先在 staging 跑過；它握有所有供應商金鑰，是供應鏈上的高價值目標。
- **LiteLLM 不負責權限**：它只管「哪個服務能用哪個模型、花多少錢」。資料權限仍由閘道 + RLS 負責；LiteLLM 看到的 prompt 已經是使用者有權限看到的內容。

---

## 18. 可觀測性：Langfuse

### 18.1 目標
**每一個 agent session 都能在 Langfuse 完整重播**：使用者問了什麼、Agent 看到哪些工具、每次 LLM 呼叫的輸入／輸出／token／成本／延遲、每次工具呼叫的參數與結果摘要、哪裡失敗。

### 18.2 對應關係

| 平台概念 | Langfuse 概念 | 來源 |
|---|---|---|
| 對話（chat_id） | **Session** | span attribute `langfuse.session.id` |
| 使用者（sub） | **User** | `langfuse.user.id` |
| 使用者的一次提問（一個 ADK invocation） | **Trace** | BFF 建立的 root span |
| ADK agent / sub-agent 執行 | Span | adk-go 內建 OTel instrumentation |
| LLM 呼叫 | **Generation**（含 token、成本） | LiteLLM `otel` callback（唯一來源） |
| 工具呼叫 | Span | adk-go（`execute_tool`）+ gateway 子 span |
| authz 決策、SQL / 向量查詢 | Span | gateway 手動 instrument |
| 使用者按讚／倒讚 | **Score** | BFF 呼叫 Langfuse API，帶 trace id |

Trace 結構：

```
trace: chat turn (session=chat_123, user=u_123, tags=[agent:doc_assistant, env:prod])
├── invoke_agent doc_assistant                  (ADK)
│   ├── generation agent-default                (LiteLLM：input/output、tokens、cost)
│   ├── execute_tool search_docs                (ADK)
│   │   └── gateway POST /tools/search_docs     (gateway，透過 traceparent 接續)
│   │       ├── authz.authorize  allow
│   │       ├── generation embedding            (LiteLLM)
│   │       └── pg.vector_search  rows=8
│   └── generation agent-default
└── (score: user_feedback = 1)
```

### 18.3 實作

**BFF（ADK）**

```go
// 匯出到 Langfuse 的 OTLP/HTTP endpoint
exp, _ := otlptracehttp.New(ctx,
	otlptracehttp.WithEndpointURL(cfg.LangfuseURL+"/api/public/otel/v1/traces"),
	otlptracehttp.WithHeaders(map[string]string{
		"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(cfg.LFPublicKey+":"+cfg.LFSecretKey)),
	}))
providers, _ := telemetry.New(ctx,
	telemetry.WithSpanProcessors(sdktrace.NewBatchSpanProcessor(exp)),
	telemetry.WithGenAICaptureMessageContent(false), // generation 內容由 LiteLLM 記錄，避免重複
)
otel.SetTextMapPropagator(propagation.TraceContext{})

// 每次 /chat：建立 root span，掛上 session / user
ctx, span := tracer.Start(ctx, "chat turn", trace.WithAttributes(
	attribute.String("langfuse.session.id", sess.ChatID),
	attribute.String("langfuse.user.id", sess.UserID),
	attribute.StringSlice("langfuse.trace.tags", []string{"agent:" + agentID, "env:" + env}),
	attribute.String("langfuse.trace.input", userMsg),
))
defer span.End()
```

- 呼叫 LiteLLM 和閘道的 HTTP client 都包 `otelhttp.NewTransport`，自動帶 `traceparent` header → 下游的 span 接到同一個 trace。
- 閘道、authz 用同一套 OTel 設定（不匯入 ADK，只用 otel SDK）。
- LiteLLM 的 `otel` callback 讀取請求中的 `traceparent`，把 generation 掛在呼叫它的 span 底下。

> ⚠️ **P0 第一週要驗證**：LiteLLM 是否正確接續 `traceparent`，以及 Langfuse 是否把 LiteLLM 的 span 辨識為 generation（含成本）。若不行，改用 LiteLLM 原生的 `langfuse` callback，在請求的 `metadata` 帶 `existing_trace_id` / `parent_observation_id` / `session_id`，並維持 ADK 端 `GenAICaptureMessageContent(false)`，確保每次 LLM 呼叫只記錄一筆。

### 18.4 資料保護（Langfuse 會存下使用者看得到的敏感資料）
Langfuse 裡的 prompt 與工具結果是**經過 RLS 過濾後的真實業務資料**，所以 Langfuse 本身就是一個資料外洩管道，必須比照業務資料庫保護：
- **自架**在同一個 VPC，不用 Langfuse Cloud（資料不出 AWS）。
- **SSO**：Langfuse 接同一個 IdP；只有 `platform_engineer` 群組能登入；依環境分 project（prod 只有少數人能存取）。
- **工具結果不全文記錄**：閘道的 span 只記 `result_ids`、筆數、大小；全文只出現在 LLM generation 的 input 裡（LiteLLM 記錄）。
- **遮罩**：LiteLLM 在 callback 前啟用 PII 遮罩（例如身分證字號、手機、Email 的 regex / Presidio guardrail）；高敏感 Agent 可以設定只記 metadata、不記內容。
- **保留期限**：prod trace 保留 90 天（ClickHouse TTL + S3 lifecycle）；使用者被刪除時依 `user.id` 刪除其 traces。
- **與稽核的分工**：`audit.*`（PG + S3 Object Lock，§12）是**稽核的正式紀錄**，不可刪、長期保存；Langfuse 是除錯、成本和品質分析用，可以抽樣、可以過期。

### 18.5 指標與告警（Langfuse 儀表板 + Prometheus）
- 每個 Agent / 模型別名 / 使用者的 token 用量與成本（Langfuse）。
- P50 / P95：每個 turn 的總延遲、第一個 token 的延遲、工具延遲（Langfuse）。
- 工具拒絕率（authz deny）、工具錯誤率、LiteLLM fallback 次數 → Prometheus 告警。
- 倒讚率高的 trace 自動加入 Langfuse dataset，供 P2 之後的離線評測使用。

---

## 19. 文件化過程中確定的補充決策與待決事項（2026-11-25）

`docs/` 展開時發現 DESIGN 未定義、由文件作者採用的預設值。**已採用**者視為設計的一部分；**待決**者需要產品/資安/法遵拍板。

### 19.1 已採用

| 主題 | 決策 | 文件 |
|---|---|---|
| 工具定義來源 | gateway 提供 `GET /v1/tools`（從 `tools.yaml` 載入）；bff 由此取得 input_schema 宣告給 ADK，避免兩邊版本不一致 | 02-api、openapi/gateway.yaml |
| bff → gateway 稽核上下文 | 服務間 header：`X-Request-ID`、`X-Channel`、`X-Agent-ID`、`X-Chat-ID`、`X-Client-IP`、`X-Client-User-Agent`；gateway 只在呼叫方通過 `X-Service-Token`（無 mTLS 的部署）或 client 憑證 `CN=bff`（mTLS，P14）驗證時採信；使用者身分仍只來自 JWT | 02-api §5 |
| Agent 工具白名單的強制點 | `/v1/authorize` 接受可選 `agent_id`，authz 以 `authz.agent_tools`（Agent ↔ 工具白名單，由 `tools.yaml` 同步）檢查，回 `authz.agent_not_allowed`；白名單不再只存在 bff | openapi/authz.yaml、migrations |
| 高風險確認紀錄 | 持久化於 `gw.approvals`（`approval_id` = 該列 `id`；狀態 pending → confirmed → executed / rejected / expired / failed）；Valkey `confirm:{nonce}` 只是一次性消耗閘門；頁面重新整理後以 `GET /v1/chats/{id}` 的 `pending_confirmation` 續接 | 03-data-model、02-api §6 |
| 確認後的續接 | `POST /v1/chats/{id}/confirm` 回 SSE，Agent 回合恢復，工具結果回到 LLM | openapi/bff.yaml |
| `/v1/check` 存在性洩漏 | 只回 `allowed` 與 `denied_count`，不列被拒 id；文件 URL 端點對無權限一律 404 | openapi/gateway.yaml |
| 稽核查詢 API | `GET /v1/audit/events`、`/changes`、`/requests/{request_id}`、匯出、`reveal-requests`（雙人控管，核准有效 1 小時、限定範圍） | openapi/bff.yaml、05-audit-trail §7 |
| 集合型資源的樂觀鎖 | `role_permissions`、`subject_roles` 整組 PUT 時 `If-Match` 對應父列（role / subject）的 `row_version`，寫入時同時 UPDATE 父列（觸發 `audit_stamp`） | 02-api §2 |
| chat schema | 自行實作 ADK `session.Service` 的 PG 版：`chat.chats` / `chat.events`（append-only）/ `chat.user_state`，帶標準稽核欄位與 RLS | migrations/0006 |
| `kb.chunks` 稽核 | `content` 遮罩、`embedding` 排除、另有生成欄位 `content_sha256` 供比對 | migrations/0005 |
| gateway 讀寫分流 | 稽核事件必須寫 primary；P0/P1 gateway 一律連 primary，read replica 留到效能需要時再加（需兩個 pool） | 07-operations |
| 身分欄位黑名單 | 擴充為 `user_id, uid, sub, subject, owner, owner_id, dept, dept_id, dept_ids, role, roles, tenant, tenant_id, actor`（不分大小寫） | 04-security |
| session 逾時 | idle 30 分鐘、絕對 12 小時（與 IdP refresh token 一致者取短） | 04-security |
| ingest HMAC | 簽章涵蓋 timestamp，窗口 5 分鐘；`event_id` 冪等 | 04-security |
| presigned URL | 不寫入 log / trace / `audit.events.details`，只記 `doc_id` 與簽發事件 | 04-security、06-observability |
| `permission.denied` 洪水 | 每筆仍寫 `audit.events`（法定紀錄），但同一 `actor_id + tool` 每分鐘超過 N 次改記一筆 `security.deny_flood` 聚合事件 + 告警，並觸發 rate limit | 05-audit-trail |
| Langfuse 存取稽核 | 管理員瀏覽 trace 的行為由 Langfuse 自身 audit log 匯出到稽核封存；不進 `audit.events` | 05-audit-trail、18.4 |
| **generation 的來源** | 以 **adk-go 的 `generate_content` span** 為 Langfuse generation（含 `gen_ai.request.model` 與 token 用量，已實測）；**不啟用** LiteLLM 的 `otel` callback，避免同一次呼叫被計兩次。LiteLLM 的成本與用量留在它自己的 DB / Admin UI。§18.2 表格「LLM 呼叫 → LiteLLM」據此修正 | 06-observability、internal/otelx |
| Langfuse v4 events-only | 自架 v4.86 預設 events-only：`/api/public/traces` 等舊讀取 API 停用，讀取用 `/api/public/v2/observations`（或 UI）；資料在 ClickHouse `events_core` / `events_full` | 06-observability |
| 文件匯入（P1 實作） | SFTPGo S3 使用者的 `key_prefix` = `{tenant}/dept/{dept}/`，Event Manager HTTP action 送 `FsPath`（即 S3 key）到 ingest；webhook 以 **靜態 `X-Ingest-Token`** 驗證（SFTPGo 無法算 HMAC；重放由 `s3_key+etag` 冪等吸收）；P1 只解析 text/markdown，PDF/DOCX 待加 parser；失敗進 `kb.ingest_failures`，`POST /v1/failures/{id}/retry` 重跑 | internal/ingest、scripts/seed-docs.sh |
| 文件下載 URL | gateway `GET /v1/documents/{id}/url`：authz `/v1/check` → 以 **瀏覽器可達的 endpoint**（`S3_PUBLIC_ENDPOINT`）簽 60 秒 presigned GET；拒絕一律 404；URL 本身不進稽核 | internal/gateway/documents.go |
| 資料分級與 DLP（P17 實作） | 「誰能讀」仍只由 ACL／RLS 決定；分級只決定**內容能不能送給（外部）模型**，所以不另做使用者 clearance。遮罩在 gateway 做、在 LiteLLM 之前，模型根本拿不到原值，與 §18 的「LiteLLM callback 前遮罩 log 副本」是兩層不同目的。基礎集（身分證、卡號）對所有讀取工具一律遮，因為 LLM 回答任何問題都不需要它們；手機／Email 只在 confidential 以上遮，否則「薪資窗口電話」這類合法問題答不出來。restricted 不是不檢索，而是回標題與來源、內容換成固定提示，使用者仍能從引用開啟原文（下載連結走 authz check，與分級無關）。ponytail：regex + Luhn，沒有 NER／Presidio；要補時換掉 `dlp.MaskText` 即可，簽章不變 | internal/dlp、internal/gateway/tool_search.go、migrations/0017 |
| 第二人核准（P16 實作） | 沿用 `gw.approvals` 一張表，不另建審批表：申請人確認 = 原本的 `/confirm`；超過 `limits.second_approver_above` 時列改 `awaiting_approver`、`expires_at` 延為 24 小時；核准 = 單一條件式 `UPDATE … WHERE status='awaiting_approver' AND expires_at>now() AND subject_id<>$approver`，兩位核准人搶同一列只有一人成功。核准人身分由 gateway 直接讀 `authz.subject_roles`（`approver_roles` 是工具層設定，不是 authz 的 tool/action 權限）；申請人授權以 `subject_roles ⋈ role_permissions` 複核，政策本體仍在 authz。執行時 `app.user_id`／`dept_ids` 是申請人（RLS），`actor_id` 是核准人（稽核），`details.on_behalf_of` 記申請人。每日累計把未決列也算進去，避免同時開多張卡片繞過。權限變更雙人控管（待決 #3）**尚未做**，可沿用同一模式 | internal/gateway/approvals.go、migrations/0016 |
| 高風險確認（P2 實作） | `gw.approvals` 是唯一的一次性閘門：確認 = 單一條件式 `UPDATE … WHERE nonce_sha256=$1 AND subject_id=$2 AND tool=$3 AND status='pending' AND expires_at>now()`，PG 原子性保證不可重放；**不另存 Valkey `confirm:{nonce}`**（與 §10 步驟 5 的描述不同，少一個儲存點）。nonce 只存雜湊；前端回送的 args 只用來與 `args_sha256` 比對，不符即標記 failed；確認時**重新 `/v1/authorize`**；執行交易帶 `app.approval_id`，`business.orders` 的 UPDATE policy `WITH CHECK` 以此強制 | internal/gateway/approvals.go |
| 確認後的回覆 | bff `POST /v1/chats/{id}/confirm` 回 JSON（工具結果），不是 SSE 續接 Agent 回合（與 docs/02-api §6 不同）；要讓 LLM 轉述結果是下一輪對話。頁面重新整理後待確認卡片不會重現（nonce 5 分鐘內過期），`pending_confirmation` 未實作 | internal/bff/chat.go |
| trace 與稽核的關聯 | `audit.events.trace_id` = OTel trace id（gateway / authz 從 span context 取得）；`message.start` 的 `trace_id` 同一值，前端回饋評分用 | 06-observability |
| 管理後台（P3 實作） | 管理 API 與稽核查詢 API **都在 authz**（稽核查詢在 OpenAPI 原放 bff；bff 只用 `ReverseProxy` 把 `/v1/admin/*`、`/v1/audit/*` 以使用者自己的 token 轉給 authz，外部契約不變）。管理權限看 `authz.subject_roles` 是否含 `platform_admin`／`auditor`（DB，不看 token roles）；每個寫入必帶 `reason`（body；DELETE 用 `X-Change-Reason`），以 `audit.set_context(current_context() \|\| {reason})` 在交易中補進 context，trigger 寫到 `record_changes.reason`、`channel=admin`，另寫一筆 `permission` 類事件（`role.create`、`role_permission.grant/revoke`、`subject_role.grant/revoke`、`subject.disable/enable/update`、`acl.update`），`justification` 同 reason。`If-Match` 有帶就比對 `row_version`（412），**不強制**（無 428）；`Idempotency-Key` 不實作（PUT 是集合取代、天然冪等）；cursor = 上一頁最後一筆的 pk。授權的 tool 名稱只驗格式，不查 `tools.yaml`（authz 沒有 registry 副本） | internal/authz/admin.go、internal/bff/admin.go |
| 文件解析（P5 實作） | PDF 用 **go-pdfium（pdfium 編成 WebAssembly，wazero 執行）**：純 Go、無 cgo、distroless 可跑，正確處理 CJK / ToUnicode CMap（先試過純 Go 的 ledongthuc/pdf，中文 Identity-H 字型只吐 glyph id，放棄）；6MB wasm 在第一份 PDF 時初始化一次（約 4 秒），之後 pool 重用。DOCX 用 stdlib `archive/zip` + `encoding/xml` 走 `word/document.xml`（`w:t` 文字、`w:tab`、`w:br`、`w:p` 換行）。只取文字層：掃描 PDF 抽不到文字 → 失敗進 `kb.ingest_failures`（不做 OCR）；單檔上限 50MB；pptx/xlsx 未做 | internal/ingest/extract.go |
| 稽核封存（P4 實作） | `cmd/archiver` 一次性 CLI（`export [-date]` / `verify [-days]`），排程交給 K8s CronJob / EventBridge，本機 `docker compose run --rm archiver export`。以 `archiver` PG 角色（0002 補建；0011 給 `SELECT audit.*` + `INSERT archive_manifests` + `UPDATE verified_at`）直接讀主庫，不是 read replica。每日兩檔 `{prefix}/data/{events,record_changes}/{date}.jsonl.gz`（依 id 排序、gzip 無時間戳 → 同資料同位元組）+ `manifest/{date}.json`；`manifest_sha256` = 去掉該欄位後 Go 欄位序 JSON 的 SHA-256；`prev_manifest` 從 S3 **重讀前一日 manifest 並重算**。PutObject 帶 `If-None-Match: *` + Object Lock（`ARCHIVE_OBJECT_LOCK`=COMPLIANCE/GOVERNANCE/off，retain-until = date + 7 年），寫完**回讀重算**才寫 `archive_manifests` 與 `audit.archive` 事件；兩表共用同一 `manifest_sha256`。冪等：同日重跑 = 重匯出比對，不同 → 失敗（資料或封存被動過）。**`archive_runs` 表不另建**，`archive_manifests.verified_at` 就是 verified 狀態；超過 1GB 的單日目前整檔在記憶體，之後改串流 + multipart | internal/archive、cmd/archiver |
| 封存驗證 | `verify` 重讀區間內每日 manifest 與資料檔、重算雜湊、檢查 `prev_manifest` 鏈與 PG 列一致，成功才戳 `verified_at`；缺日報 `missing_days`（gap）而非 mismatch；寫 `system / audit.verify` 事件。**不做** §6.2 的熱資料逐列重匯出比對（`export` 重跑同日就是這個檢查）。實測 MinIO：鎖定版本 `DeleteObject` 被拒（WORM）；但不帶 version-id 的 delete 會留 delete marker、覆寫會新增一個版本，`verify` 讀「目前版本」即偵測到（missing / 解析失敗）。復原 = 列版本、取 sha 與 `archive_manifests.file_sha256` 相符者；prod 以 IAM 只給 `PutObject` 杜絕 | docs/07-operations §6 |
| 分區生命週期（P6 實作） | `archiver prune [-min-age-months 13] [-keep-days 7]`：`audit.detach_partition(table, month, min_age)` 是 SECURITY DEFINER，在 DB 端強制「該月每一天都在 `archive_manifests` 且 `verified_at IS NOT NULL`」才 `DETACH`，任何一天沒驗證就 RAISE（呼叫端記 `audit.partition.detach failed` 並以非 0 結束 → 告警）；detach 用**非** CONCURRENTLY（函式內不能用，鎖很短、排離峰）；detach 紀錄在 `audit.partition_lifecycle`（禁 DELETE），`audit.drop_detached(keep)` 只 drop 超過保留期的。**不另建 `archive_runs`**：verified 狀態 = `archive_manifests.verified_at`。每個分區一個交易，一個被拒不影響其他 | internal/archive（Prune）、migrations/0012 |
| 整合測試資料殘留 | 修正所有整合測試把 `defer pool.Close()` 放在 `t.Cleanup` 之前執行（defer 先於 Cleanup 跑，清理用到已關閉的 pool 而靜默失敗）；改成 `t.Cleanup(pool.Close)` 讓 LIFO 順序正確。本機 DB 殘留列已以 `service:test-purge` 身分清除（有稽核紀錄） | internal/*/\*_test.go |
| session 靜態加密（P7 實作） | bff 存進 Valkey 的 session（access/refresh/id token）以 **AES-256-GCM** 加密，AAD = session id（blob 不能換 id 重放）；Valkey key 是 `sess:<sha256(cookie 值)>`，dump 出來既沒有可用的 cookie 也沒有 token。金鑰來自 `SESSION_ENC_KEYS="v1:<base64 32B>,v2:…"`，最後一把為現用、其餘只解密 → 輪替 = 加一把、重佈、過了 session TTL 再移除舊的。**不在程式裡呼叫 KMS**：prod 由部署流程用 KMS 解開 data key 放進 secret store，程式只看 env；缺 env 直接啟動失敗 | internal/bff/crypto.go |
| 前端體驗（P7） | 助理訊息以 marked 渲染 Markdown、DOMPurify 消毒（模型輸出視為不可信）、連結強制新分頁；等待第一個 token 前顯示「思考中…」；空對話依 agent 顯示建議提示詞（含 `<order_id>` 佔位的只填入不送出）；只有使用者停在底部才自動跟捲；助理訊息 hover 顯示複製；錯誤可關閉；輸入框自動對焦與高度、IME 組字中 Enter 不送出；工具名稱中文化；≤720px 側欄變抽屜。未做：token 級串流（後端 ADK 回合是整段）、重整後重現待確認卡片 | web/src |
| 對話 CRUD（P8） | 訊息本體（`chat.events`）維持 **append-only**，不提供編輯／刪除單則訊息；對話層只有兩個可變動作：`PATCH /v1/chats/{id}` 改標題（1..120 字）、`DELETE /v1/chats/{id}` 軟刪除（`deleted_at/deleted_by`，列表與讀取不再回傳，資料與稽核保留）。兩者都走 RLS（只動 `app.user_id` 本人的列），異動由 trigger 進 `record_changes`（`changed_cols = {title}` / `{deleted_at,deleted_by}`），不另寫 `audit.events`。已知小瑕疵：PGSessions 的 audit context 固定 `channel=agent`，改名／刪除其實來自 web | internal/bff/chat.go、pgsession.go |
| UI 風格（P8） | 改成 Notion 式：暖灰側欄 `#f7f7f5`、hairline 邊框、hover 才出現的操作（對話列的 ✎ / 🗑）、內容欄寬 760px、頁首大標題可直接編輯（blur / Enter 儲存，Esc 還原）、訊息改為「頭像 + 區塊」而非對話泡泡、工具呼叫是淡色 callout、確認卡片左側橘色邊。深色模式沿用同一套 token。新增 `.prettierrc` 固定既有風格（單引號、無分號、160 欄） | web/src/styles.css、App.tsx、Chat.tsx |
| 共用 UI 套件（P9） | 原生 `window.confirm/prompt` 是瀏覽器畫的、無法改樣式，全部換成 `web/src/ui.tsx` 的應用內 `<dialog>`：`dialog.form({title, body, fields, withReason, danger})` 是基礎元件，`confirm()`／`prompt()` 是捷徑；`withReason` 自動附上必填的稽核理由欄，管理後台每個寫入都走它，理由不可能漏。欄位支援 required / pattern / hint，Esc 或點背景取消、⌘/Ctrl+Enter 送出。同檔提供 `Badge`（ok/bad/warn/info/muted）。設計 token：`--radius 6px`、`--radius-lg 12px`、`--shadow-lg`、`.input` 焦點環、`.segmented` 分頁、`.card` 容器；三個頁面（對話、管理、確認卡）共用同一套按鈕與輸入框。`prefers-reduced-motion` 關閉動畫 | web/src/ui.tsx、styles.css |
| 稽核讀取 | authz 另開一個以 `auditor` PG 角色連線的 pool（`AUDIT_DATABASE_URL`），這是唯一能 `SELECT audit.*` 的角色；每次查詢在 authz_svc 的交易寫一筆 `export / audit.query`（`query_type, filters, row_count`）。`record_changes` 回傳**原樣**：個資欄位已在寫入時由 trigger 遮罩，沒有可再「揭露」的東西，`reveal-requests` 流程不實作、`masked` 恆為 true。`record_changes` 沒有 tenant 欄位，暫以列內 `tenant_id` 過濾（沒有的列全 tenant 可見）；多租戶正式上線前要加欄位 | internal/authz/auditquery.go |
| Ontology（P10） | 參考 NVIDIA auto-ontology，但只抄資料模型與「機器建議、人認證」流程，不接它的服務（它跑 LLM 生成的任意 SQL、信任轉發身分，與三道防線衝突）。`kb.concepts`：每租戶一棵樹，`path` 用 PG 內建 `ltree`（`hr.leave`），`kind` topic/entity/metric、`mapping` jsonb 預留資料面對應、`status` suggested→certified（誰、何時認證）。`kb.doc_labels`：文件 × 概念，`source` manual/suggested。**標籤不是權限**：kb.chunks 的 RLS 不看它，ACL 仍是唯一真實來源；兩張表沒有 RLS，gateway 只透過 chunks JOIN 讀，authz 寫入前以同一個 ACL 述詞檢查「看得到才能標」（沒有 owner 概念，部門文件本來就沒有）。只有 certified 概念對使用者與 agent 可見；檢索只用 manual 標籤，模型在 ingest 建議的 suggested 要人接受才生效。`search_terms`（讀）回概念與**呼叫者看得到的**文件數；`search_docs.concepts[]` 以 `path <@` 涵蓋子樹，而且是**加權不是過濾**（兩個走索引的候選池：標了概念的前 k 與整體前 k，合併後標了的減 0.05 距離再排序）——原本做成過濾，eval 抓到模型猜 `retirement`／`pension_old` 時把沒標籤的《工作規則》整份濾掉，退職金資格答錯（2026-12-06 修）。管理 API 走 reason／If-Match／audit.events（`concept.create/update/certify/uncertify/delete`、`ontology.import/export`），使用者標記 `document.label`（channel=web）。不支援改父節點（刪了重建）。YAML 是自家簡化格式，需要時再對 Apache Ossie | migrations/0013、internal/authz/ontology.go、internal/gateway/tool_terms.go、internal/ingest/labels.go、web/src/Docs.tsx |
| Ontology Metric（P11） | auto-ontology 的 text-to-SQL 價值留下、風險不進來：**人寫 SQL、人認證，LLM 只能選**。指標就是 `kb.concepts` 的 `kind=metric`，`mapping.sql` 一段 SELECT，具名參數 `:name` 由 agent 以字串傳入（作者自己加 cast）。四道牆：① authz 建立／修改／匯入時 `tools.CheckMetricSQL`（單一 SELECT/WITH、無 `;`、無註解、關鍵字黑名單含 set_config / current_setting / pg_sleep）；② gateway 執行前再檢一次（DB 列可能被手改）；③ `SET TRANSACTION READ ONLY` + `statement_timeout 5s` + 外層 `LIMIT 200`；④ 以 agent_gateway 角色、呼叫者的 `app.*` 跑，RLS 與 grants 照舊——同一指標 sales 與 hr 跑出不同數字。沒有 EXPLAIN 預檢、沒有欄位白名單：指標回傳什麼欄位由認證者負責。`search_terms` 回 kind 與 `params`，找不到時退回整份清單（matched=false），模型從清單挑；稽核 `tool.invoke` 的 resource_ids = 指標 id。未做：管理後台「試跑」按鈕（需要以管理員身分跑 BizDB，等有人要再加）、指標結果快取 | internal/tools/metric.go、internal/gateway/tool_metric.go、scripts/seed-local.sh（兩個示範指標） |
| UI 風格（ChatGPT 式，取代 P8 的 Notion 式） | 不引入 CSS 元件庫：ChatGPT 是 Tailwind + Radix 客製，沒有現成套件長那樣；shadcn/ui 要改 Tailwind 重寫全部元件，Pico／Radix Themes／daisyUI 各有自己的長相。既有 token 化 CSS 就是設計系統，只換 token 與版型。唯一新依賴 `lucide-react`（線條圖示，取代 emoji）。版型：灰側欄 `#f9f9f9`（導覽、每個 agent 一個新對話、對話列表、底部使用者列）、白色主欄；對話是 768px 單欄，使用者訊息右側圓角 24px 灰泡泡，助理訊息純文字無頭像、hover 才出現複製；工具呼叫是一行灰字 + 圖示；輸入框是底部圓角 28px 浮動盒、內含黑色圓形送出鈕，空對話時標題「有什麼可以幫忙的？」與輸入框置中；按鈕一律 pill、主按鈕黑底白字（深色模式反轉）；對話框圓角 20px 右上有關閉鈕。深色：`#212121` / `#171717` / 泡泡 `#303030`。拿掉頁首大標題編輯（ChatGPT 只在側欄改名） | web/src/styles.css、App.tsx、Chat.tsx |
| 前端元件庫（取代 P8/P9 的手寫 CSS 與 ChatGPT 式重做） | 兩套合一（docs/ui-stack-survey.md 的 C 案）：**Mantine 9** 做網站本體（AppShell、Table、Tabs、Modal、TreeSelect、Pill…），**assistant-ui 0.15** 做對話。assistant-ui 的 primitives 無樣式，`styles.css` 只用 Mantine 的 CSS 變數（`--mantine-color-*`）上色，所以深淺色與圓角兩邊一致。對話用 `useExternalStoreRuntime`：我們自己的 `ThreadMessageLike[]` 是 store，`onNew` 包既有的 SSE 串流；工具呼叫是 `tool-call` part（`search_docs` 的 result 帶 citations、高風險確認卡是 artifact 帶 nonce 的 tool part，`respondToApproval` 沒用，確認仍直接打 bff 的 `/confirm`）；對話列表留在 AppShell 側欄，不用 ThreadList。`ui.tsx` 的 `dialog.form` API 不變、內部改 Mantine Modal，所以管理後台所有寫入流程沒動。`VITE_MOCK=1 npm run dev` 以 `mock.ts` 攔 fetch 跑整個 UI（含 SSE），`?view=`／`?chat=`／`?say=`／`?scheme=` 供截圖。移除：自製 Dropdown、原生 `<dialog>`、`docs/ui-options.html` 的現況段落已過時 | web/src/theme.ts、main.tsx、Chat.tsx、ui.tsx、mock.ts |
| API 金鑰與 MCP（P12） | 機器用戶端不拿 Keycloak token，拿**個人 API 金鑰**（`authz.api_keys`，只存 sha256，`ak_<key_id>_<secret>`，最多 10 把、可到期、可撤銷）。bff 驗證金鑰後**自己當一個小 OIDC issuer**：RS256 簽 5 分鐘 JWT（iss = PUBLIC_URL、sub = 擁有者、`auth_method = apikey:<key_id>`），discovery 在 `/.well-known/openid-configuration`、JWKS 在 `/auth/jwks`（`jwks_uri` 依請求 host 組，容器內抓到容器內網址）；authz／gateway 的 `OIDC_PROVIDERS` 多一個 `bff` provider，所以「身分只來自驗過的 JWT、角色只從 DB」兩條規則都沒破。bff 自己的 verifier 不含自己（否則啟動時等自己的 discovery）。使用紀錄不寫在金鑰列（避免每次呼叫一筆 record_changes），而是每次使用一筆 `auth / apikey.use` 事件，頁面的 30 天呼叫數與最近使用由 authz 用 auditor pool 算。MCP：bff `POST /mcp` 無狀態 Streamable HTTP（JSON-RPC initialize / tools.list / tools.call / ping），工具 = 使用者被授權的 gateway 工具（同一條 authz → gateway → RLS 路徑，`agent_id = mcp`）+ `ask_agent`（跑一輪 ADK agent，回答案、引用、chat_id）；高風險仍回 confirmation_required。Skill 檔由 bff 靜態提供（`/skills/agent-platform/SKILL.md`）。未做：金鑰 scope（現在等同本人全部權限）、MCP resources/prompts、SSE 推送 | internal/bff/apikey.go、mcp.go、internal/authz/apikeys.go、migrations/0014 |
| SCIM、scope、閒置逾時（P13） | **SCIM**：authz 直接對 IdP 開 `/scim/v2`（bearer `SCIM_TOKEN`，單租戶 `SCIM_TENANT`），User.externalId = 之後登入 token 的 `sub`（這是和 SSO 對上的唯一假設，文件要寫清楚），Group.displayName → dept id；刪除與 active=false 都只停權，稽核列不會失去 subject；每個操作一筆 `scim.*` 事件、actor `system:scim`。`SCIM_MANAGES_DEPTS=true` 時管理 API 拒改 dept_ids（待決 #4 的答案：IdP 為準）。沒有 bulk／sort／ETag，filter 只支援 `attr eq`。**scope**：存在金鑰列，bff 放進自簽 JWT 的 `tool_scope` claim（刻意不用 OIDC `scope`：Keycloak 的 `profile email` 曾被誤讀成「沒有任何工具」，P15 修正）；authz 在 Authorize 與 AllowedTools 兩處擋（只縮不放大）；IP 允許清單由 bff 比對直接對端位址。**閒置逾時**：session 多一個 `last_seen`，每分鐘最多回寫一次 Valkey，超過 `SESSION_IDLE_TTL` 即刪 session | internal/authz/scim.go、apikeys.go、internal/bff/session.go、migrations/0015 |
| `drop_params` | staging 設 `false` 以暴露轉接層不支援的參數；prod 設 `true` | 17 |

### 19.2 待決（需要拍板）

| # | 問題 | 建議預設 | 誰決定 |
|---|---|---|---|
| 1 | ~~高風險工具是否要金額上限 / 每日累計上限 / 第二人核准？~~ **P16 已做**：三者都在 `tools.yaml limits`，門檻值（`refund_order` 10 萬／30 萬／1 萬）是示範值，正式值仍要產品 + 財務拍板 | — | 產品 + 財務（只剩數字） |
| 2 | ~~LiteLLM fallback 到 Gemini 會把資料送出 AWS；是否允許？是否依租戶 / 資料分類限制？~~ **P18 已做**：預設不外送；`LLM_EXTERNAL_MODEL` + 租戶白名單 + 分級上限三者都過才 fallback，每次決定都有稽核。哪些租戶進白名單、上限是否維持 internal 仍要拍板 | — | 資安 + 法遵（只剩名單與上限） |
| 3 | 權限變更（角色指派、ACL）是否需要雙人控管？ | 平台管理員角色的指派需雙人；一般 ACL 不需 | 資安 |
| 4 | `authz.subjects.dept_ids` 真實來源：IdP SCIM 還是管理後台？ | IdP 為準；管理後台只能改「平台內自訂群組」，不能改部門 | IT |
| 5 | 稽核保存年限 7 年是否符合產業法規？docs bucket 是否也需 Object Lock？ | 7 年；docs bucket 開 versioning + MFA Delete，不開 Object Lock | 法遵 |
| 6 | adk-go 內建 `call_llm` span 若帶 `gen_ai.*` 屬性，Langfuse 可能重複計算 generation | P0 第一週驗證；若重複，在 ADK span processor 過濾 `gen_ai.*` | 後端 |
