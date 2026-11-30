# ADR-0007：Row-Level Security 作為資料權限的最終強制點

- **狀態**：已採用
- **日期**：2026-11-25
- **相關**：`DESIGN.md` §3（三道防線）、§8、§9、§12.3；ADR-0001、ADR-0004

## 背景

原架構圖已將業務 RDB 標為「Row-Level Security」。本設計將這個原則推廣為通則：**任何由 Agent 路徑讀寫的資料，最終都由資料庫層依使用者身分過濾**，而不是只靠應用程式的 WHERE 條件或授權服務的判斷。

理由：工具閘道會隨 Agent 數量成長而容納越來越多工具（每個工具是一段 SQL 或查詢）。只要有一個工具漏寫 WHERE、拼錯條件、或被 prompt injection 誘導出奇怪的參數，沒有 RLS 就會直接越權。

## 決策

- **平台 PG `kb.chunks`**：`ENABLE` + `FORCE ROW LEVEL SECURITY`；policy 以 `EXISTS` JOIN `authz.document_acl` 與 `authz.subjects`（依 `current_setting('app.user_id')`），檢查 tenant、停權、`allow_users` / `allow_depts`。
- **業務 PG**（如 `orders`）：`ENABLE` + `FORCE`；policy 依 `app.tenant_id`、`app.dept_ids`、`app.user_id`。業務 PG 與平台 PG 不同庫，subject 由 gateway 從 authz `/authorize`（**即時、不走快取**）取得後寫入 session 變數。
- 身分一律以 `set_config('app.*', value, true)`（`is_local=true`）在 transaction 內設定，連線還回 pool 時不殘留；統一透過 `WithAuditContext` helper（同時設定稽核上下文）。
- 未設定 `app.*` 時 `current_setting` 直接報錯 → **預設拒絕**。
- gateway 使用的 DB 角色 `agent_gateway` 為 `NOSUPERUSER NOBYPASSRLS`；對 `authz.*` 只有 SELECT。
- 授權服務的「最終檢查」（`/check`）只保留給**非 PG 資源**（S3 原文下載），PG 內的資料不需要第二次檢查。
- 工具可見性（ADK Toolset）與 gateway + authz 仍是前兩道防線；RLS 是**第三道、也是最終的**強制點。

## 替代方案

| 方案 | 未採用原因 |
|---|---|
| 只靠應用層 WHERE + 授權服務判斷 | 每個工具都是潛在漏洞；授權服務無法知道 SQL 實際撈了哪些列 |
| 授權服務對所有查詢結果做最終檢查（原圖模式） | 對 PG 資料是重複工作，且要把結果 ID 回傳再過濾；RLS 在 DB 內一次完成 |
| 以 view 或 SQL 產生器封裝每張表 | view 仍可被繞過（直接查底層表）；RLS 對表本身生效，`FORCE` 連 owner 都受限 |
| 每個租戶 / 部門一個 schema 或 DB | 部門交叉授權（`allow_users`）無法表達；維運成本隨部門數線性增加 |

## 後果

**正面**
- 工具 SQL 漏寫 WHERE、拼錯條件、參數被注入 → **RLS 仍擋住**；可直接以測試驗證（「連線後不設 `app.*` 必須報錯」、「漏 WHERE 的查詢只回自己可見的列」）。
- 權限變更 commit 後對所有查詢即時生效，沒有快取或副本。
- 稽核上下文與 RLS 身分在同一個 `set_config` 批次設定，無法只設一邊。

**負面 / 代價**
- RLS policy 的子查詢對每個候選列執行；向量檢索需 `hnsw.iterative_scan` 與壓測（ADR-0001）。
- 業務 PG 的既有表需逐一 `ENABLE` / `FORCE` RLS 並寫 policy；既有的非 Agent 應用若以 owner 或 superuser 連線會受 `FORCE` 影響，需另行評估。
- policy 寫錯會造成**全部拒絕**（fail closed）而非越權——這是刻意的取捨，但需要完整的越權矩陣測試（角色 × 工具 × 允許/拒絕資源）。
- `ingest_svc` 需 `BYPASSRLS` 才能寫入所有租戶的 chunks；此角色只用於寫入路徑，不暴露給 gateway。
