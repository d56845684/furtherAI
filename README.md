# Agent Platform

企業 Agent 平台：RBAC + 列級資料權限 + 完整稽核軌跡。設計見 [`DESIGN.md`](DESIGN.md)，文件集見 [`docs/`](docs/README.md)。

這份 README 照使用者會走的順序排：先跑起來、先對話，再加文件、加知識結構、加資料，最後才是管理、機器調用與維運。每一節都能獨立停下來。

## 1. 起步：啟動與登入

```sh
cp .env.example .env          # 填 GEMINI_API_KEY 或 AWS_*（LiteLLM 用）；沒有金鑰就設 LLM_PROVIDER=fake
docker compose up -d --build  # PG(+migrations) / Valkey / Keycloak / LiteLLM / bff / gateway / authz
scripts/seed-local.sh         # 把 Keycloak 測試使用者寫進權限表、建示範訂單與指標
```

打開 http://localhost:20080，用 `alice` / `alice` 登入（密碼同帳號）。

| 服務 | URL | 帳密 |
|---|---|---|
| **Web UI / bff** | http://localhost:20080 | alice / bob / admin，密碼同帳號 |
| gateway | http://localhost:20081 | — |
| authz | http://localhost:20082 | — |
| Keycloak | http://localhost:20180 | admin / admin；realm `agent-platform` |
| LiteLLM | http://localhost:20400 | master key 見 `.env` |
| PostgreSQL | localhost:55432 | postgres / pg；app 角色密碼 `APP_DB_PASSWORD` |
| Valkey | localhost:56379 | `VALKEY_PASSWORD` |

Port 衝突時在 `.env` 設 `PORT_*`。

模型：`.env` 的 `LLM_PROVIDER=fake` 用腳本模型跑流程（不需金鑰）；`litellm`（預設）經 LiteLLM 呼叫 `deploy/litellm/config.yaml` 的 `agent-default`。

可觀測性（P24）：左側「可觀測性」頁是 Langfuse 資料的自製前端——列出每一輪對話的 LLM 與工具呼叫、各步驟耗時、token 與花費，點開看步驟時間軸與工具參數，可連回 Langfuse；需要 `developer` 或 `platform_admin` 角色。每輪也顯示當時的 agent 版本、非預設的工具版本（`search_docs@v2`）、工具內模型的花費，以及回答是否含提示詞原文（P37）。要先 `docker compose --profile observability up -d`（Langfuse 需要 ClickHouse），並跑一次 `scripts/langfuse-models.sh` 把 LiteLLM 別名的單價登記到 Langfuse，之後的 trace 才有花費。檢索是向量 + 字元 bigram 的混合檢索（P23），`.env` 的 `SEARCH_LEX_WEIGHT` 調詞彙權重（預設 0.1，0 = 純向量），改完用 `scripts/eval.py --retrieval` 量。問句向量由 LiteLLM 快取在 Valkey（`deploy/litellm/config.yaml` 的 `cache_params`，只快取 embedding、保留 7 天）：重複的問句不再等模型供應商，Valkey 掛掉時照常呼叫。工具可以有多個版本（P26，`tools.yaml` 的 `versions`）：`search_docs@v2` 是不呼叫 embedding 的純關鍵字檢索，管理後台「Agent」分頁可以讓某個 agent 改用它（P28：每個 agent 能呼叫哪些工具、用哪個版本在那裡編輯，需填變更理由；「工具」分頁是唯讀目錄；誰能用工具仍由「角色」分頁的授權決定）。同一個分頁也管理 agent 本身（P29）：新增 agent、改說明／提示詞／模型別名／工具呼叫上限、停用，儲存後約 5 秒對下一則訊息生效；每次儲存是一個新版本，「歷史」可以看每一版的提示詞並退回；「用 AI 建立」（P30）可以用對話描述需求，由模型追問並產生草稿，草稿帶進建立表單後仍要人檢查並儲存；每個 agent 可以直接「跑評測」（P31），分數記在當時的版本上，「歷史」裡會和前一版比較；編輯視窗裡的「試用」（P33）可以用還沒儲存的設定先問一題，「用 AI 修改」（P35）可以說出想改什麼、由模型提出只動必要部分的草稿；列表的版本欄會提醒現行版本分數比前一版低 5 分以上、或改版後還沒重跑評測（P34）。編輯視窗的「誰可以使用」（P36）可以把 agent 限給特定角色，其他人在選單看不到也用不到。儲存時勾「儲存後自動評測」（P46）會在關聯的評測集上跑新版，平均分數比舊版低 5 分以上就自動退回舊版（評測的幾分鐘內新版已上線）。「技能」分頁（P47）管理給 agent 的作法說明：每份技能寫「什麼時候用」和完整作法，指定掛在哪些 agent、哪些角色適用；agent 平常只看到名稱與說明，用得上才讀完整作法，只有 platform_admin 能新增、修改、刪除。工具分三級風險（P52）：`low` 只看角色權限；`high` 另外要使用者按確認卡、可設金額上限與第二人核准；`critical`（跑程式、資料送出平台這類）還要逐人的個別授權——由 platform_admin 在「工具」分頁授權給別人、有期限、可撤銷，任何角色都不附帶。`deploy/skills/` 有四份技能範例可以直接上傳（P55）。指標可以跑在不同的資料來源上（P63/P65）：管理後台「資料來源」分頁可以新增 PostgreSQL、MySQL／MariaDB、ClickHouse，連線字串加密儲存、存入後不再顯示；這些來源不會依使用者過濾資料，指標要用 `:caller_tenant`／`:caller_user`／`:caller_depts` 過濾或標明 `shared`，認證時會記下它讀了哪些表（P64）：回答會附資料來源與資料截至何時，管理後台「資料來源」分頁看得到每張表被哪些指標用到。工具 `run_python`（P56）是第一個 `critical` 工具：在沒有網路、沒有憑證的 `sandbox` 容器裡跑一段 Python，預設沒有任何角色或 agent 有它——要用得先在「角色」分頁給權限、「Agent」分頁掛上工具、「工具」分頁授權給個人，三者缺一不可。技能也可以上傳 `SKILL.md`（Agent Skills 格式）新增或換內容，新上傳的先是停用，設定好再啟用（P50）。題庫在「問答品質」分頁管理（P38）：每份題庫可以填說明、指定適用的 agent、限定哪些角色看得到和跑得了，也能下載；上傳同名 CSV 只換題目、設定保留。回答若含有 agent 提示詞的原文（P32），該輪會被標記，評測直接判 0 分，`EVAL_SEARCH_TOOL=search_docs@v2 python3 scripts/eval.py <題組> --retrieval` 量它的召回；目前實測召回明顯低於預設的 v1。另有獨立工具 `search_evidence`（P27，參考 SAG2）：不用向量，由模型逐段評分、再從高分段落挑詞追查，適合要串起多份文件的問題；每次搜尋約 7 萬個輸入 token，用 `.env` 的 `SAG_*` 調整，預設只開給 MCP，沒有加進內建 agent（要開就到「Agent」分頁）。`.env` 設 `OPENROUTER_API_KEY` 後改由 JEV 決策模型評分（論文原本的做法，召回明顯較好）；那是外部服務，只有 public／internal 分級的段落會送出去。

外部模型的分級閘（P18）：預設主模型失敗就回錯誤，資料不會送到別的供應商。要開跨供應商備援，在 `.env` 設 `LLM_EXTERNAL_MODEL=agent-external`、`LLM_EXTERNAL_TENANTS=t1`（逗號分隔的租戶白名單）、需要時 `LLM_EXTERNAL_MAX_CLASS`（預設 `internal`）；之後只有白名單租戶、且該次對話的檢索結果沒有高於上限的分級時才會改送，放行與擋下都在稽核查得到（`action=llm.call`）。本機要看效果：`LLM_MODEL=agent-nope LLM_EXTERNAL_MODEL=agent-external LLM_EXTERNAL_TENANTS=t1 docker compose up -d bff`。
**改了 `.env` 的金鑰要 `docker compose up -d --force-recreate litellm`**——環境變數在容器建立時就固定了。

### 測試帳號

Keycloak realm `agent-platform`，密碼都和帳號相同；角色與部門存在 `authz.*`（`scripts/seed-local.sh` 寫入），**不在 token 裡**。

| 帳號 | 部門 | 角色 | 能做什麼 | 看不到什麼 |
|---|---|---|---|---|
| `alice` | sales, company | `sales_rep` | `search_docs`／`search_terms`／`query_orders`／`run_metric`（只看 sales 的訂單與指標）、`refund_order`（高風險，要在畫面確認）、標記自己看得到的文件 | hr 部門的文件與訂單、管理後台、稽核查詢 |
| `bob` | hr, company | `hr_viewer` | `search_docs`／`search_terms`（hr + company 文件）、標記文件 | 訂單類工具（`query_orders`／`run_metric` 不會被宣告給 Agent）、管理後台 |
| `admin` | it, company | `platform_admin` + `auditor` | 管理後台全部：角色／使用者／文件 ACL／概念樹／API 金鑰、稽核事件與資料異動查詢、可標記任何文件；工具只有 `search_docs`／`search_terms`／`query_orders`／`run_metric` | 沒有 `refund_order`（寫入權限沒給管理員，刻意的） |
| 任何沒 seed 的 Keycloak 使用者 | — | — | 登入成功但一律 `authz.subject_unknown`（403） | 全部 |

`company` 部門是 onboarding 知識庫用的全員部門（`scripts/seed-kb.sh` 加的）。

### SCIM 佈建（讓 IdP 當使用者與部門的真實來源）

authz 提供 SCIM 2.0（`/scim/v2/Users`、`/Groups`、`ServiceProviderConfig`），Entra／Okta／Keycloak SCIM client 直接推：使用者 → `authz.subjects`（`externalId` 必須等於之後登入 token 的 `sub`；DELETE 或 `active=false` 都只是停權，不刪）、群組 → 部門（displayName 小寫化成 dept id，成員異動直接改 `dept_ids`）。本機 token `local-scim-token`，`SCIM_MANAGES_DEPTS=true` 時管理後台不能再改部門。

```sh
S="Authorization: Bearer local-scim-token"; J='Content-Type: application/scim+json'
curl -s -H "$S" -H "$J" -d '{"externalId":"<keycloak-sub>","userName":"carol@example.com","displayName":"Carol","active":true}' localhost:20082/scim/v2/Users
curl -s -H "$S" -H "$J" -d '{"displayName":"sales","members":[{"value":"<keycloak-sub>"}]}' localhost:20082/scim/v2/Groups
curl -s -H "$S" "localhost:20082/scim/v2/Users?filter=userName%20eq%20%22carol@example.com%22"
curl -s -H "$S" -H "$J" -X PATCH -d '{"Operations":[{"op":"replace","path":"active","value":false}]}' localhost:20082/scim/v2/Users/<keycloak-sub>
```

Session 有兩個期限：絕對 12 小時（`bff.Store.TTL`）與閒置 `SESSION_IDLE_TTL`（預設 2h）；閒置到期回 `auth.session_idle`。

## 2. 第一次對話

側欄「新對話」選 **營運助理**，問「幫我查已付款的訂單，總共幾筆？」；要求退款會出現確認卡片，LLM 自己完成不了退款。對話可在側欄改名／刪除（軟刪除，稽核保留）；訊息本體 append-only。

用 API 做同一件事（瀏覽器走 cookie，API 測試可直接帶 Keycloak 的 Bearer）：

```sh
TOKEN=$(curl -s -X POST localhost:20180/realms/agent-platform/protocol/openid-connect/token \
  -d grant_type=password -d client_id=bff -d client_secret=bff-local-secret -d username=alice -d password=alice | jq -r .access_token)
curl -H "Authorization: Bearer $TOKEN" localhost:20082/v1/tools/allowed
CHAT=$(curl -s -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"agent_id":"ops_assistant"}' localhost:20080/v1/chats | jq -r .chat_id)
curl -N -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"text":"幫我查已付款的訂單，總共幾筆？"}' localhost:20080/v1/chats/$CHAT/messages   # SSE
```

## 3. 加入文件：上傳、檢索、引用

```sh
docker compose --profile docs up -d            # SFTPGo + MinIO（文件上傳）
scripts/seed-docs.sh                           # 建 SFTPGo 使用者 + ingest webhook，上傳 deploy/sample-docs/*
```

| 服務 | URL | 帳密 |
|---|---|---|
| SFTPGo | http://localhost:20083（Web）、sftp://localhost:20022 | admin / `sftpgoadmin`；上傳使用者 alice → `t1/dept/sales/`、bob → `t1/dept/hr/`、hrkb → `t1/dept/company/`，資料夾決定文件的初始 ACL |
| ingest | http://localhost:20084 | `X-Ingest-Token: local-ingest-token`；`GET /v1/failures`、`POST /v1/failures/{id}/retry` |
| MinIO | http://localhost:20901（console） | minio / `miniosecret`；bucket `docs`、`audit-archive` |

文件格式：text / markdown / PDF（文字層，pdfium wasm）/ DOCX；掃描 PDF 沒有文字層 → 進 `kb.ingest_failures`。對 **文件助理** 問「計程車單趟超過多少錢需要附事由」會引用 PDF，點來源可下載（60 秒 presigned URL，ACL 擋得住）。

## 4. 讓檢索更準：Ontology 與標籤

管理後台「概念」tab 建分類樹（`hr` → `hr.leave`），**認證**後使用者在「我的文件」把看得到的文件標上主題；ingest 會請模型先建議標籤（虛線 chip，✓ 接受、× 忽略）。Agent 多一個 `search_terms` 工具查分類樹，`search_docs` 可帶 `concepts` 把檢索縮到該子樹下有手動標籤的文件。**標籤不是權限**（RLS 不看它）。YAML 匯出／匯入在同一個 tab；API：

```sh
ADMIN=$(curl -s -X POST localhost:20180/realms/agent-platform/protocol/openid-connect/token \
  -d grant_type=password -d client_id=bff -d client_secret=bff-local-secret -d username=admin -d password=admin | jq -r .access_token)
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -d '{"id":"hr","label":"人資","synonyms":["HR"],"status":"certified","reason":"ONT-1"}' localhost:20080/v1/admin/concepts
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -d '{"id":"leave","parent_id":"hr","label":"請假","status":"certified","reason":"ONT-1"}' localhost:20080/v1/admin/concepts
curl -H "Authorization: Bearer $TOKEN" localhost:20080/v1/me/documents | jq '.items[] | {doc_id, title, labels}'
curl -X PUT -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{"concept_ids":["leave"]}' localhost:20080/v1/me/documents/<doc_id>/labels
curl -H "Authorization: Bearer $ADMIN" localhost:20080/v1/admin/ontology/export      # YAML；PUT /v1/admin/ontology/import + X-Change-Reason 匯回
```

整批匯入自家知識庫（ontology 與 manifest 放 `deploy/ontology/`，已 gitignore）：ontology YAML 是概念樹（主題 + 實體 + 文件類型三個面向，全部 `status: certified`），manifest CSV 是 `path,labels`。

```sh
scripts/seed-kb.sh deploy/ontology/<kb>.yaml                      # SFTPGo 使用者 hrkb、所有人加入 company 部門、匯入 ontology
python3 scripts/kb-import.py --manifest deploy/ontology/<kb>-manifest.csv --sftp-user hrkb   # 上傳 → 等 ingest → 套標籤
```

xls / xlsx / pptx / 圖片不會被 ingest（沒有文字層），manifest 會列出跳過的檔案。

## 4b. 文件分級與 DLP

把檔案放進名為 `confidential/` 或 `restricted/` 的子資料夾（例如 `t1/dept/hr/restricted/salary.xlsx`）ingest 就會帶上分級，其他預設 `internal`；後台「文件 ACL」可改（需理由）。效果：所有工具結果的身分證、卡號一律 `***`；confidential 文件再遮手機與 Email；restricted 文件只回標題與來源，內容不送模型，對話裡的引用是鎖頭，點開仍可下載原文。稽核 `tool.invoke.details.dlp` 記遮了幾個、抽了幾段。

```sh
curl -X PATCH -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -d '{"classification":"restricted","reason":"董事會文件 SEC-3"}' localhost:20080/v1/admin/documents/<doc_id>
```

## 5. 加入資料：訂單工具與指標

`query_orders` 是固定 SQL + RLS（不同部門看到不同訂單）。指標是 `kind=metric` 的概念，帶一段認證過的 SELECT（`mapping.sql`，具名參數 `:name`）；對營運助理問「各狀態的訂單各有幾筆、總金額多少」會走 `search_terms` → `run_metric`。指標可以帶一份契約（P19，後台概念表單的「指標契約」JSON）：`params` 寫每個參數的說明、允許值與意義、預設值，`columns` 寫結果欄位的單位，`examples` 寫它能回答的問句；`search_terms` 會把契約交給模型，`run_metric` 依契約補預設值、擋掉不在允許值內的參數並回傳可修正的提示。P20 再補三件：認證指標時會先在業務資料庫 PREPARE 它的 SQL（compose 已設 `METRIC_CHECK_DATABASE_URL`），欄位或資料表打錯當場擋下；概念多一種 `rule`（業務規則，「說明」就是規則內容，例如示範資料的「營收只算已付款訂單」），掛在它管的概念底下，Agent 查到就必須遵守；使用者問過、且由某個指標答出來的問句，會出現在後台該指標明細的「使用者問過」清單，按「採用為範例」才成為範例。Agent 不能自己寫 SQL：含 `DELETE`／`;`／註解的指標建不起來，執行時交易是 READ ONLY。

```sh
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -d '{"id":"orders_paid_30d","parent_id":"orders","label":"近 30 天已付款總額","kind":"metric","status":"certified",
  "mapping":{"sql":"SELECT count(*) AS orders, sum(amount)::float8 AS amount FROM business.orders WHERE status = :status AND created_at > now() - interval '"'"'30 days'"'"'"},"reason":"FIN-7"}' localhost:20080/v1/admin/concepts
```

高風險工具的金額閘（P16）：`tools.yaml` 的 `limits` 給 `refund_order` 單筆上限 10 萬、24 小時累計 30 萬、超過 1 萬需要第二人核准（`approver_roles: [platform_admin]`）。以 alice 要求退 5 萬：確認卡片按下後不會執行，對話顯示「等待第二人核准」；admin 登入後左側「待核准」會看到這筆，填理由核准才執行（以 alice 的權限執行、admin 為稽核上的執行者），拒絕則寫入拒絕理由。申請人不能核准自己的；超限直接 403，卡片不會出現。

```sh
curl -H "Authorization: Bearer $ADMIN" localhost:20080/v1/approvals | jq '.items[] | {id, tool, amount, status, subject_name, can_decide}'
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -d '{"decision":"approve","justification":"FIN-42 客戶流失補償"}' localhost:20080/v1/approvals/<id>/decide
```

## 6. 管理與稽核

以 admin 登入後按「管理後台」：角色 / 使用者 / 文件 ACL / 概念 / API 金鑰 / 稽核。API 走 bff 轉發到 authz，需要 `platform_admin`（管理）或 `auditor`（稽核）角色；每個寫入都要 `reason`，並帶 If-Match 防止覆寫：

```sh
curl -H "Authorization: Bearer $ADMIN" localhost:20080/v1/admin/subjects | jq '.items[] | {id, dept_ids, roles}'
curl -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' -X PUT \
  -d '{"role_ids":["hr_viewer","auditor"],"reason":"HR-1 兼任稽核"}' localhost:20080/v1/admin/subjects/<bob-sub>/roles
curl -H "Authorization: Bearer $ADMIN" "localhost:20080/v1/audit/events?from=$(date -u -v-1H +%FT%TZ)&to=$(date -u +%FT%TZ)&category=permission" | jq '.items[] | {action, actor_id, outcome, justification}'
```

可觀測性：`docker compose --profile observability up -d` 加 Langfuse（http://localhost:20300，`admin@example.com` / `Admin12345!`，project `agent-platform`，API key `pk-lf-local` / `sk-lf-local`）與 ClickHouse（`clickhouse` / `clickhouse`）。

## 7. 機器調用：API 金鑰、MCP、Skill

側欄「API 與整合」建立個人 API 金鑰（`ak_<key_id>_<secret>`，只顯示一次，最多 10 把、可設到期日、可**限定工具 scope** 與**來源 IP CIDR**；scope 只會比擁有者的權限窄，authz 以 token 的 `tool_scope` claim 再擋一次，`/v1/tools/allowed` 與 MCP 的工具清單也只列 scope 內的）。金鑰等同本人：bff 驗證後**自己簽一張 5 分鐘的 JWT**（sub = 擁有者）交給下游，authz／gateway 仍只認 JWT、角色仍從 DB 讀；每次使用寫一筆 `apikey.use` 稽核事件，頁面上的「30 天呼叫」與「最近使用」就是從這裡算的。管理員在後台「API 金鑰」tab 看全租戶的金鑰並可撤銷（要理由）。

三種調用方式（頁面會把金鑰帶進範例）：

```sh
# MCP（Claude Code / Cursor）：工具 = 你被授權的平台工具 + ask_agent（完整跑一輪 Agent）
claude mcp add --transport http agent-platform http://localhost:20080/mcp --header "Authorization: Bearer ak_..."
# Skill（Claude Code）：教它何時、怎麼呼叫平台
mkdir -p ~/.claude/skills/agent-platform && curl -s http://localhost:20080/skills/agent-platform/SKILL.md -o ~/.claude/skills/agent-platform/SKILL.md
# HTTP：所有 /v1/* 都接受 Bearer ak_…
curl -H "Authorization: Bearer ak_..." localhost:20080/v1/me
```

MCP 是無狀態的 Streamable HTTP（`POST /mcp`，JSON-RPC：`initialize`、`tools/list`、`tools/call`、`ping`）。直接呼叫工具時 bff 以 agent `mcp` 的身分向 authz 要授權，所以 `authz.agent_tools` 裡 `mcp` 宣告哪些工具、MCP 就暴露哪些（`scripts/seed-local.sh` 預設全開），使用者沒有權限的仍會 denied。高風險工具在 MCP 裡仍回 `confirmation_required`，要到網頁按確認。正式環境請設 `BFF_SIGNING_KEY_PEM`（RSA PEM）；本機沒設會在啟動時產生一把暫時金鑰，重啟後舊 token 就失效。

## 8. 維運

稽核封存（S3 Object Lock）：一次性 job，封存前一日的 `audit.events` / `audit.record_changes` 到 MinIO bucket `audit-archive`（本機 GOVERNANCE 鎖、7 年），並驗證雜湊鏈：

```sh
docker compose --profile jobs run --rm archiver export                      # 昨天（UTC）；-date 2026-11-25 補跑
docker compose --profile jobs run --rm archiver verify -days 8              # 重算雜湊、檢查 prev_manifest 鏈、戳 verified_at
docker compose --profile jobs run --rm archiver prune                       # 每月：detach > 13 個月且整月已驗證的分區，detach 7 天後 drop
docker compose exec postgres psql -U postgres -c "SELECT * FROM audit.archive_manifests ORDER BY archive_date DESC"
```

Session：bff 存進 Valkey 的 token 以 AES-256-GCM 加密，key 為 cookie 值的 SHA-256。金鑰 `SESSION_ENC_KEYS`（compose 有本機預設；prod 必填、由 KMS 解開後放 secret store），`id:base64(32 bytes)` 逗號分隔、最後一把現用，輪替就是加一把。

登出：bff 刪掉自己的 session 後回傳 Keycloak 的 end-session URL（帶 `id_token_hint`），前端跳過去把 IdP 的 SSO session 也結束，下次登入才會重新問帳密；Keycloak client 要允許 `post.logout.redirect.uris`（`deploy/keycloak/realm.json` 已設；既有 realm 要在 Clients → bff → Logout settings 補上）。

服務間 mTLS（正式環境）：四個 Go 服務都看同一組環境變數，不設就是明文 HTTP（本機預設）。`TLS_CERT_FILE`／`TLS_KEY_FILE` 讓服務以該憑證服務 TLS（檔案換了會自動重載）；`TLS_CLIENT_CA_FILE` 要求呼叫方出示這個 CA 簽的 client 憑證（`TLS_CLIENT_AUTH=optional` 只在有出示時驗，bff 用這個，因為瀏覽器和 ingress 沒憑證）；`TLS_CA_FILE` 與 `TLS_CLIENT_CERT_FILE`／`TLS_CLIENT_KEY_FILE` 是對外呼叫用的信任根與自己的憑證。憑證 CN 就是服務名：gateway 看到 `CN=bff` 的 client 憑證就採信 bff 的 `X-Channel`／`X-Agent-ID` 等上下文 header，`SERVICE_TOKEN` 可以拿掉。本機試跑：

```sh
scripts/gen-certs.sh                                                    # dev CA、每個服務一張憑證、host 用的 client.pem、bff 簽章金鑰
docker compose -f compose.yaml -f compose.mtls.yaml up -d --force-recreate authz gateway bff
curl --cacert deploy/certs/ca.pem --cert deploy/certs/client.pem --key deploy/certs/client-key.pem https://localhost:20082/healthz   # 沒帶 client 憑證會被拒
```

密鑰檔：每個密鑰環境變數都有 `*_FILE` 版本（`SESSION_ENC_KEYS_FILE`、`BFF_SIGNING_KEY_PEM_FILE`、`OIDC_CLIENT_SECRET_FILE`、`SCIM_TOKEN_FILE`、`DATABASE_URL_FILE`…），讀掛進容器的檔案；Kubernetes Secret、Docker secret、Vault agent、或部署流程用 KMS 解開 data key 後寫檔，程式不接 KMS。bff 簽章金鑰 `BFF_SIGNING_KEY_PEM` 可以放多個 PEM 區塊：全部發佈到 JWKS、最後一塊簽章，輪替 = 加一塊、全部副本重佈、5 分鐘後移除舊的；`PUBLIC_URL` 是 https 時沒設會啟動失敗（多副本必須共用同一把）。詳見 `docs/07-operations.md` §3.3。

回答品質回歸（評測集）：`scripts/eval.py` 把一份 CSV 的問題逐題送進真實的對話 API（`doc_assistant`），用 LLM 評審（走 LiteLLM，`EVAL_JUDGE_MODEL`，預設 `agent-default`）依參考答案打 0–100 分，並檢查參考答案標註的來源文件（`[文件名 | PDF]`）有沒有真的被引用，輸出 `report.md`／`report.json`；有 baseline 就比較，平均分掉超過 `--tolerance`（預設 5）或原本通過的題目變失敗就以 exit 2 結束，可直接放進 CI。CSV 接受兩種欄位：`question,答案`（交付測試集）或客戶評審格式 `CASE_ID,TITLE,EXPECTED_ANSWER,THRESHOLD,SCORING_CRITERIA`（後者的評分標準直接當評審 rubric）。檢索與 LLM 評審都有隨機性：同一版本重跑平均分約 ±5，單題可以在 35 到 100 之間跳（同一題模型有時只講問到的制度、有時把相近制度一起列）。所以 `--repeat 3` 每題問三次取中位數（報表顯示 ±離散度），回歸判定是「平均分掉超過 `--tolerance`」或「原本通過的題目現在失敗**且**掉超過兩倍容忍值」，幾分的 pass→fail 翻轉不算。`--out` 與 `--baseline` 預設依 CSV 檔名分開（`deploy/eval/out/<stem>/`、`deploy/eval/baseline-<stem>.json`），連跑多套題庫不會互相覆蓋。客戶的題庫與 baseline 放 `deploy/eval/`（已 gitignore）；`scripts/eval-sample.csv` 是對 demo 文件的公開範例。

```sh
python3 scripts/eval.py scripts/eval-sample.csv --save-baseline            # 第一次：建基準線 → deploy/eval/baseline-eval-sample.json
python3 scripts/eval.py scripts/eval-sample.csv --repeat 3                 # 之後每次改 prompt／ontology／模型後跑，看 deploy/eval/out/eval-sample/report.md
python3 scripts/eval.py scripts/eval-sample.csv --repeat 3 --publish       # 同時存進平台：管理後台「問答品質」tab 可看分數、與基準線的差距、逐題回答對照（--save-baseline --publish 存成基準線）
python3 scripts/eval.py deploy/eval/baseline-eval-sample.json --publish-file # 上傳既有的 report／baseline JSON，不重跑
# 也可以不用命令列：管理後台「問答品質」上傳題庫 CSV → 按「跑評測」，由 compose 的 eval-worker 執行（需要 evaluator 或 platform_admin 角色）；
# 每次回答評測會記錄 token 與花費，.env 設 EVAL_MONTHLY_BUDGET_USD 可定每月上限；正式環境給 worker 一把 EVAL_API_KEY（擁有者要有 evaluator 角色）
python3 scripts/eval.py scripts/eval-sample.csv --retrieval                # 只量檢索：不經模型與評審，看標註的來源文件排第幾（R@k／AE@k），結果固定 → out/<stem>/retrieval.md
python3 scripts/test_eval_worker.py                                         # 評測 worker 的自我檢查：用假的 bff 驗證領取、執行、回報，不需要任何服務
```

## 9. 開發

```sh
cd web && npm install && npm run dev     # http://localhost:5173，/v1 與 /auth 代理到 bff:20080
make test                                # 需本機 Go 1.27；或 docker run --rm -v "$PWD":/src -w /src golang:1.27-alpine go test ./...
make test-integration                    # 打 compose 的 PG（以 authz_svc 角色連線，和正式環境一樣）
```

不開 compose 也能看 UI：`VITE_MOCK=1 npm run dev` 用 `src/mock.ts` 的假資料（含 SSE 串流、確認卡），網址加 `?view=docs|admin|keys`、`?chat=c1`、`?say=問題`、`?scheme=dark` 可直接開到特定畫面（只在 dev build 生效）。

登入後 Keycloak 會導回 bff（20080）；要留在 5173 就用 `http://localhost:20080/auth/login?next=http://localhost:5173/`（已在 `ALLOWED_NEXT_ORIGINS` 白名單）。正式環境由 bff 直接提供 `web/dist`（Dockerfile 的 web stage，`WEB_DIR=/web`）。

Migration 只在 PG volume 首次建立時套用；改了 `migrations/` 要 `docker compose down -v postgres && docker compose up -d postgres`。
