# migrations/

平台 PG（`platform_db`）的 schema，golang-migrate 格式。業務 PG 的範例在 `examples/`（不由 migrate 執行）。

| 檔案 | 內容 | 執行身分 |
|---|---|---|
| `0001_extensions_schemas` | `vector` 擴充、schema `authz` / `kb` / `chat` / `gw` / `audit` | superuser / rds_superuser（一次） |
| `0002_roles` | DB 角色、schema 擁有者、schema USAGE | superuser / rds_superuser（一次） |
| `0003_audit_core` | 稽核表、`audit.set_context` / `log_event` / `enable` / trigger 函式、月分區 | `migrator` |
| `0004_authz_tables` | 權限真實來源 | `migrator` |
| `0005_kb_tables` | `kb.chunks`（pgvector + RLS）、`kb.ingest_failures` | `migrator` |
| `0006_chat_tables` | ADK session 的 PG 版（RLS、append-only events） | `migrator` |
| `0007_approvals` | 高風險工具確認紀錄 | `migrator` |
| `0008_ci_check` | `audit.check_coverage()` | `migrator` |
| `0009_business_orders` | 示範業務表（RLS、`WITH CHECK approval_id`） | `migrator` |
| `0010_document_ingest_meta` | `document_acl` 的 etag / size / content_type | `migrator` |
| `0011_archiver` | 封存 job 角色的物件權限（`SELECT audit.*`、寫 `archive_manifests`） | `migrator` |
| `0012_partition_lifecycle` | `audit.partition_lifecycle`、`detach_partition()`（整月已驗證才可）、`drop_detached()` | `migrator` |
| `0013_ontology` | `ltree`；`kb.concepts`（概念樹，`status` suggested/certified）、`kb.doc_labels`（文件標籤，`source` manual/suggested）；authz_svc 讀寫、agent_gateway 讀、ingest_svc 寫 suggested。沒有 RLS：標籤不是權限 | `migrator` |
| `0015_scim_scopes` | `authz.subjects` 加 `user_name`／`email`（SCIM）；`authz.api_keys` 加 `scopes`／`ip_allow` | `migrator` |
| `0014_api_keys` | `authz.api_keys`（個人 API 金鑰，只存 sha256；撤銷以外不更新，使用紀錄在 audit.events `auth_method=apikey:<key_id>`）；bff_svc 取得 authz USAGE + api_keys/subjects SELECT | `migrator` |
| `0018_concept_rule` | `kb.concepts.kind` 多一個值 `rule`（業務規則，P20） | `migrator` |
| `0019_eval_runs` | `authz.eval_runs`（評測結果，後台「問答品質」，P21）；authz_svc 只能 SELECT／INSERT | `migrator` |
| `0020_eval_queue` | `authz.eval_suites`（題庫 CSV）；`eval_runs` 加 `status`／`params`／`error`／`requested_by`，authz_svc 可 UPDATE（P22 後台發動評測） | `migrator` |
| `0021_chunk_bigrams` | `kb.bigrams()`、`kb.chunks.bigrams`（generated，GIN）：混合檢索的詞彙候選池（P23） | `migrator` |
| `0022_agent_tool_version` | `authz.agent_tools.version`：agent 工具清單可指定工具版本，空字串 = 預設版（P28） | `migrator` |
| `0023_agents` | `authz.agents`、`authz.agent_versions`：agent 定義（提示詞、模型、上限、啟用）與版本歷史，並帶入原本寫在程式裡的兩個 agent（P29） | `migrator` |
| `0024_agent_roles` | `authz.agents.allow_roles`：哪些角色看得到、用得到這個 agent；空 = 所有人（P36） | `migrator` |
| `0025_eval_suite_scope` | `authz.eval_suites` 加 `description`、`agents`（適用的 agent）、`allow_roles`（誰看得到、跑得了）（P38） | `migrator` |
| `0026_skills` | `authz.skills`：給 agent 的技能（名稱、什麼時候用、完整作法、掛在哪些 agent、哪些角色適用）（P47） | `migrator` |
| `0027_skill_tools` | `authz.skills.tools`：技能宣告會用到的工具，存檔時對工具目錄檢查（P51） | `migrator` |
| `0028_tool_grants` | `authz.tool_grants`：`risk: critical` 工具的個別授權（誰、哪個工具、理由、授權者、到期、撤銷）（P52） | `migrator` |
| `0029_sources` | `authz.sources`：管理員自訂的資料來源（類型、顯示名稱、加密後的連線字串）；`agent_gateway` 可讀（P65） | `migrator` |
| `0030_source_limits` | `authz.sources` 加同時查詢數／逾時／每日查詢上限；`gw.source_usage` 每日用量計數（P67） | `migrator` |

## 執行

```bash
# 0001、0002 由 DBA 以 master user 執行一次（建立擴充功能與角色）
psql "$PLATFORM_DB_ADMIN_URL" -v ON_ERROR_STOP=1 -f 0001_extensions_schemas.up.sql -f 0002_roles.up.sql

# 其餘由 CI/CD 以 migrator 執行（golang-migrate 會自動略過已套用的版本；0001/0002 需先 force 標記）
migrate -path ./migrations -database "$PLATFORM_DB_MIGRATOR_URL" force 2
migrate -path ./migrations -database "$PLATFORM_DB_MIGRATOR_URL" up
```

角色的密碼 / IAM 認證在 migration 之外設定（Secrets Manager + RDS IAM auth）。

## CI 必跑

```bash
# 1. 稽核覆蓋率：任何表缺標準欄位或 trigger → 非空 → 失敗
psql "$URL" -tAc "SELECT count(*) FROM audit.check_coverage()" | grep -qx 0

# 2. smoke test（testcontainers 或 docker）：稽核、RLS、append-only、撤權
docker run -d --name pg -e POSTGRES_PASSWORD=pg -p 55432:5432 pgvector/pgvector:pg18
# 套用 0001、0002（postgres），0003～0008（SET ROLE migrator），然後：
docker exec -i pg psql -U postgres -v ON_ERROR_STOP=1 -f - < smoke_test.sql   # 0009 business.orders 由 internal/gateway 的整合測試覆蓋   # 最後一行必須是 ALL SMOKE TESTS PASSED
```

`smoke_test.sql` 以 superuser 連線、`SET ROLE` 模擬各服務角色，涵蓋 DESIGN.md §12.9 與 §15 的必備測試：
標準欄位覆寫、old/new 異動軌跡、無上下文寫入失敗、應用角色無法碰 `audit.*`、owner 也不能 UPDATE/DELETE、
coverage 為空、chunks RLS（部門 / 個人 / 停權 / 撤權立即生效）、向量查詢不外洩、chunk 內容遮罩、
`log_event` 補齊上下文與冪等、chat RLS 與 append-only、approvals 軌跡、DELETE 保留整列、分區存在。

## 寫入規則（應用程式）

每個會寫入的 transaction 第一句必須是：

```sql
SELECT audit.set_context('{"actor_id":"user:u_123","actor_type":"user","user_id":"u_123","tenant_id":"t1",
  "dept_ids":["sales"],"channel":"agent","agent_id":"doc_assistant","chat_id":"...","tool":"search_docs",
  "request_id":"<uuidv7>","trace_id":"<otel>","client_ip":"10.0.0.1","user_agent":"...",
  "reason":"...","approval_id":"<uuid>"}'::jsonb);
```

必填：`actor_id`、`actor_type`、`channel`、`request_id`。RLS 需要的 `app.user_id` / `app.tenant_id` / `app.dept_ids` 由這個函式一併設定。
事件用 `SELECT audit.log_event('{...}'::jsonb)`；未提供的關聯欄位從上下文補齊。

## 維運

- `SELECT audit.ensure_partitions(2)`：每月 1 日由排程執行（pg_cron 或 k8s CronJob），預建兩個月分區。
  漏建時資料會落到 `*_default` 分區，服務不中斷，但封存 job 會告警。
- 每日封存：匯出前一日資料到 S3（Object Lock）→ 寫入 `audit.archive_manifests`（含前一日雜湊）。
- 保留：PG 熱資料 13 個月；分區 `DETACH` / `DROP` 前必須確認對應日期的 manifest 全部存在且已 `verified_at`。
- 新表：migration 內加標準五欄位並呼叫 `SELECT audit.enable('schema.table', '{pk}', redact => '{敏感欄位}')`，否則 CI 失敗。
