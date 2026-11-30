# Agent Platform

企業 Agent 平台：RBAC + 列級資料權限 + 完整稽核軌跡。設計見 [`DESIGN.md`](DESIGN.md)，文件集見 [`docs/`](docs/README.md)。

## 本機啟動

```sh
cp .env.example .env          # 填 GEMINI_API_KEY 或 AWS_*（LiteLLM 用）
docker compose up -d --build  # PG(+migrations) / Valkey / Keycloak / LiteLLM / bff / gateway / authz
docker compose --profile observability up -d   # 加 Langfuse（ClickHouse + MinIO）
docker compose --profile docs up -d            # 加 SFTPGo（文件上傳）
scripts/seed-docs.sh                           # 建 SFTPGo 使用者 + ingest webhook，上傳 deploy/sample-docs/*.md
```

| 服務 | URL | 帳密 |
|---|---|---|
| **Web UI / bff** | http://localhost:20080 | 瀏覽器開這個：登入 → 選 Agent → 對話（alice / bob / admin，密碼同帳號） |
| gateway | http://localhost:20081 | — |
| authz | http://localhost:20082 | — |
| Keycloak | http://localhost:20180 | admin / admin；realm `agent-platform`，測試使用者 alice(sales) / bob(hr) / admin，密碼同帳號 |
| LiteLLM | http://localhost:20400 | master key 見 `.env` |
| SFTPGo | http://localhost:20083（Web）、sftp://localhost:20022 | admin / `sftpgoadmin`；文件使用者 alice / bob（密碼同帳號），上傳即觸發 ingest |
| ingest | http://localhost:20084 | `X-Ingest-Token: local-ingest-token`；`GET /v1/failures`、`POST /v1/failures/{id}/retry` |
| MinIO | http://localhost:20901（console） | minio / `miniosecret`；bucket `docs`（文件）、`langfuse` |
| Langfuse | http://localhost:20300 | `admin@example.com` / `Admin12345!`（headless init；project `agent-platform`，API key `pk-lf-local` / `sk-lf-local`） |
| ClickHouse（Langfuse） | localhost 內部 | `clickhouse` / `clickhouse`，`docker compose exec clickhouse clickhouse-client -u clickhouse --password clickhouse` |
| PostgreSQL | localhost:55432 | postgres / pg；app 角色密碼 `APP_DB_PASSWORD` |
| Valkey | localhost:56379 | `VALKEY_PASSWORD` |

Port 衝突時在 `.env` 設 `PORT_*`。

### 測試帳號（本機）

Keycloak realm `agent-platform`，密碼都和帳號相同；角色與部門存在 `authz.*`（`scripts/seed-local.sh` 寫入），**不在 token 裡**。

| 帳號 | 部門 | 角色 | 能做什麼 | 看不到什麼 |
|---|---|---|---|---|
| `alice` | sales, company | `sales_rep` | `search_docs`／`search_terms`／`query_orders`／`run_metric`（只看 sales 的訂單與指標）、`refund_order`（高風險，要在畫面確認）、標記自己看得到的文件 | hr 部門的文件與訂單、管理後台、稽核查詢 |
| `bob` | hr, company | `hr_viewer` | `search_docs`／`search_terms`（hr + company 文件）、標記文件 | 訂單類工具（`query_orders`／`run_metric` 不會被宣告給 Agent）、管理後台 |
| `admin` | it, company | `platform_admin` + `auditor` | 管理後台全部：角色／使用者／文件 ACL／概念樹（含認證、匯入匯出）、稽核事件與資料異動查詢、可標記任何文件；工具只有 `search_docs`／`search_terms`／`query_orders`／`run_metric` | 沒有 `refund_order`（寫入權限沒給管理員，刻意的） |
| 任何沒 seed 的 Keycloak 使用者 | — | — | 登入成功但一律 `authz.subject_unknown`（403） | 全部 |

`company` 部門是 onboarding 知識庫用的全員部門（`scripts/seed-kb.sh` 加的）。

其他服務的帳號：

| 服務 | 帳號 | 用途 |
|---|---|---|
| Keycloak 管理 | `admin` / `admin`（http://localhost:20180） | 建使用者、看 client `bff` |
| SFTPGo 管理 | `admin` / `sftpgoadmin` | 建上傳使用者、看事件規則 |
| SFTPGo 上傳 | `alice` / `alice` → `t1/dept/sales/`；`bob` / `bob` → `t1/dept/hr/`；`hrkb` / `hrkb` → `t1/dept/company/` | 上傳即 ingest；資料夾決定文件的初始 ACL |
| ingest API | header `X-Ingest-Token: local-ingest-token` | `GET /v1/failures`、`POST /v1/failures/{id}/retry`、`POST /v1/ingest` |
| MinIO console | `minio` / `miniosecret` | bucket `docs`、`audit-archive` |
| Langfuse | `admin@example.com` / `Admin12345!` | trace |
| PostgreSQL | `postgres` / `pg`；app 角色 `authz_svc` `agent_gateway` `bff_svc` `ingest_svc` `auditor` `archiver` 密碼 `dev` | 整合測試用 `make test-integration` |


首次啟動後把 Keycloak 測試使用者寫進權限表，並試打 authz（alice 另有高風險工具 `refund_order`：對話中要求退款會出現確認卡片）：

```sh
scripts/seed-local.sh
TOKEN=$(curl -s -X POST localhost:20180/realms/agent-platform/protocol/openid-connect/token \
  -d grant_type=password -d client_id=bff -d client_secret=bff-local-secret -d username=alice -d password=alice | jq -r .access_token)
curl -H "Authorization: Bearer $TOKEN" localhost:20082/v1/tools/allowed
curl -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"tool":"search_docs","action":"read","agent_id":"doc_assistant"}' localhost:20082/v1/authorize

# 和 Agent 對話（bff；瀏覽器走 /auth/login 的 cookie，API 測試可直接帶 Bearer）
CHAT=$(curl -s -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"agent_id":"ops_assistant"}' localhost:20080/v1/chats | jq -r .chat_id)
curl -N -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"text":"幫我查已付款的訂單，總共幾筆？"}' localhost:20080/v1/chats/$CHAT/messages   # SSE
```

管理後台：以 admin/admin 登入後按「管理後台」（角色 / 使用者 / 文件 ACL / 稽核查詢）。API 走 bff 轉發到 authz，需要 `platform_admin`（管理）或 `auditor`（稽核）角色；每個寫入都要 `reason`：

```sh
ADMIN=$(curl -s -X POST localhost:20180/realms/agent-platform/protocol/openid-connect/token \
  -d grant_type=password -d client_id=bff -d client_secret=bff-local-secret -d username=admin -d password=admin | jq -r .access_token)
curl -H "Authorization: Bearer $ADMIN" localhost:20080/v1/admin/subjects | jq '.items[] | {id, dept_ids, roles}'
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -X PUT \
  -d '{"role_ids":["hr_viewer","auditor"],"reason":"HR-1 兼任稽核"}' localhost:20080/v1/admin/subjects/<bob-sub>/roles
curl -H "Authorization: Bearer $ADMIN" "localhost:20080/v1/audit/events?from=$(date -u -v-1H +%FT%TZ)&to=$(date -u +%FT%TZ)&category=permission" | jq '.items[] | {action, actor_id, outcome, justification}'
```

文件格式：text / markdown / PDF（文字層，pdfium wasm）/ DOCX；`scripts/seed-docs.sh` 會連 `deploy/sample-docs/*.pdf|.docx` 一起上傳，對 `doc_assistant` 問「計程車單趟超過多少錢需要附事由」會引用 PDF。掃描 PDF 沒有文字層 → 進 `kb.ingest_failures`。

稽核封存（S3 Object Lock）：一次性 job，封存前一日的 `audit.events` / `audit.record_changes` 到 MinIO bucket `audit-archive`（本機 GOVERNANCE 鎖、7 年），並驗證雜湊鏈：

```sh
docker compose --profile jobs run --rm archiver export                      # 昨天（UTC）；-date 2026-11-25 補跑
docker compose --profile jobs run --rm archiver verify -days 8              # 重算雜湊、檢查 prev_manifest 鏈、戳 verified_at
docker compose --profile jobs run --rm archiver prune                       # 每月：detach > 13 個月且整月已驗證的分區，detach 7 天後 drop
docker compose exec postgres psql -U postgres -c "SELECT * FROM audit.archive_manifests ORDER BY archive_date DESC"
```

Ontology／文件標籤：管理後台「概念」tab 建分類樹（`hr` → `hr.leave`），**認證**後使用者在「我的文件」把看得到的文件標上主題；ingest 會請模型先建議標籤（虛線 chip，點一下接受）。Agent 多一個 `search_terms` 工具查分類樹，`search_docs` 可帶 `concepts` 把檢索縮到該子樹下有手動標籤的文件。標籤不是權限（RLS 不看它）。YAML 匯出／匯入在同一個 tab；API：

```sh
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -d '{"id":"hr","label":"人資","synonyms":["HR"],"status":"certified","reason":"ONT-1"}' localhost:20080/v1/admin/concepts
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -d '{"id":"leave","parent_id":"hr","label":"請假","status":"certified","reason":"ONT-1"}' localhost:20080/v1/admin/concepts
curl -H "Authorization: Bearer $TOKEN" localhost:20080/v1/me/documents | jq '.items[] | {doc_id, title, labels}'
curl -X PUT -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{"concept_ids":["leave"]}' localhost:20080/v1/me/documents/<doc_id>/labels
curl -H "Authorization: Bearer $ADMIN" localhost:20080/v1/admin/ontology/export      # YAML；PUT /v1/admin/ontology/import + X-Change-Reason 匯回
```

自家知識庫匯入（ontology 與 manifest 放 `deploy/ontology/`，已 gitignore，不進版控）：ontology YAML 是概念樹（主題 + 文件類型兩個面向，全部 `status: certified`），manifest CSV 是 `path,labels`。

```sh
scripts/seed-kb.sh deploy/ontology/<kb>.yaml                      # SFTPGo 使用者 hrkb（上傳到 t1/dept/company/）、所有人加入 company 部門、匯入 ontology
python3 scripts/kb-import.py --manifest deploy/ontology/<kb>-manifest.csv --sftp-user hrkb   # 上傳 → 等 ingest → 套標籤
```

xls / xlsx / pptx / 圖片不會被 ingest（沒有文字層），manifest 會列出跳過的檔案。

指標（P11）：`kind=metric` 的概念帶一段認證過的 SELECT（`mapping.sql`，具名參數 `:name`），`scripts/seed-local.sh` 會建兩個示範指標；對 `ops_assistant` 問「各狀態的訂單各有幾筆、總金額多少」會走 `search_terms` → `run_metric`，alice 與 bob 看到的數字不同（RLS）。Agent 不能自己寫 SQL：含 `DELETE`／`;`／註解的指標建不起來，執行時交易是 READ ONLY。

```sh
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -d '{"id":"orders_paid_30d","parent_id":"orders","label":"近 30 天已付款總額","kind":"metric","status":"certified",
  "mapping":{"sql":"SELECT count(*) AS orders, sum(amount)::float8 AS amount FROM business.orders WHERE status = :status AND created_at > now() - interval '"'"'30 days'"'"'"},"reason":"FIN-7"}' localhost:20080/v1/admin/concepts
```

對話：側欄 hover 可重新命名／刪除（軟刪除，稽核保留），頁首標題可直接編輯；訊息本體 append-only 不可改。API：`PATCH /v1/chats/{id}` `{title}`、`DELETE /v1/chats/{id}`。

登出：bff 刪掉自己的 session 後回傳 Keycloak 的 end-session URL（帶 `id_token_hint`），前端跳過去把 IdP 的 SSO session 也結束，下次登入才會重新問帳密；Keycloak client 要允許 `post.logout.redirect.uris`（`deploy/keycloak/realm.json` 已設；既有 realm 要在 Clients → bff → Logout settings 補上）。

Session：bff 存進 Valkey 的 token 以 AES-256-GCM 加密，key 為 cookie 值的 SHA-256。金鑰 `SESSION_ENC_KEYS`（compose 有本機預設；prod 必填、由 KMS 解開後放 secret store），`id:base64(32 bytes)` 逗號分隔、最後一把現用，輪替就是加一把。

模型：`.env` 的 `LLM_PROVIDER=fake` 用腳本模型跑流程（不需金鑰）；`litellm`（預設）經 LiteLLM 呼叫 `deploy/litellm/config.yaml` 的 `agent-default`。
**改了 `.env` 的金鑰要 `docker compose up -d --force-recreate litellm`**——環境變數在容器建立時就固定了。

## 前端開發（HMR）

```sh
cd web && npm install && npm run dev     # http://localhost:5173，/v1 與 /auth 代理到 bff:20080
```

不開 compose 也能看 UI：`VITE_MOCK=1 npm run dev` 用 `src/mock.ts` 的假資料（含 SSE 串流、確認卡），網址加 `?view=docs|admin`、`?chat=c1`、`?say=問題`、`?scheme=dark` 可直接開到特定畫面（只在 dev build 生效）。

登入後 Keycloak 會導回 bff（20080）；要留在 5173 就用 `http://localhost:20080/auth/login?next=http://localhost:5173/`（已在 `ALLOWED_NEXT_ORIGINS` 白名單）。正式環境由 bff 直接提供 `web/dist`（Dockerfile 的 web stage，`WEB_DIR=/web`）。

## 開發

```sh
make test               # 需本機 Go 1.27；或：
docker run --rm -v "$PWD":/src -w /src golang:1.27-alpine go test ./...
make test-integration   # 打 compose 的 PG（以 authz_svc 角色連線，和正式環境一樣）
```

Migration 只在 PG volume 首次建立時套用；改了 `migrations/` 要 `docker compose down -v postgres && docker compose up -d postgres`。
