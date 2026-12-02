# 07. 維運手冊

> 依據：`DESIGN.md` §8.3、§12.6、§13、§14、§16、§17。告警定義見 `docs/06-observability.md` §5。

## 1. 環境

| 環境 | 用途 | 資料 | IdP | 模型 | 稽核封存 |
|---|---|---|---|---|---|
| dev | 開發者本機 / 共用開發叢集 | 合成資料 | Keycloak dev realm | LiteLLM 指向低價模型或 mock | 關閉（仍有 `audit.*` 表與 trigger） |
| staging | 上線前驗證、壓測 | 去識別化副本 | IdP staging tenant | 與 prod 相同別名與 fallback | 開啟，S3 Object Lock **Governance** mode（可清） |
| prod | 正式 | 真實 | IdP prod | 正式 | 開啟，**Compliance** mode |

三個環境各自獨立：AWS 帳號（prod 與 staging 分開）、EKS namespace、RDS instance、Valkey、S3 bucket、Langfuse project、LiteLLM 虛擬金鑰。**禁止** staging 連 prod 的任何資源。

## 2. 部署拓樸

```mermaid
flowchart TB
    subgraph Internet
        U[使用者瀏覽器]
        SF[SFTP 客戶端]
    end
    subgraph AWS prod 帳號
        ALB[ALB + WAF]
        NLB[NLB]
        subgraph EKS["EKS · namespace agent-platform"]
            BFF[bff ×N HPA]
            GW[gateway ×N HPA]
            AZ[authz ×2+]
            IN[ingest ×N HPA]
            SG[sftpgo]
            LL[litellm ×2+ HPA]
            LF[langfuse web + worker]
            PR[prometheus / grafana]
        end
        subgraph Data
            PPG[(RDS platform_db<br/>PG 18 + pgvector<br/>Multi-AZ + replica)]
            BPG[(RDS business_db)]
            LPG[(RDS litellm_db)]
            FPG[(RDS langfuse_db)]
            CH[(ClickHouse)]
            VK[(ElastiCache Valkey 9.1)]
            S3D[(S3 docs)]
            S3L[(S3 langfuse)]
        end
        SM[Secrets Manager + KMS]
        VPCE[VPC endpoint → Bedrock]
    end
    subgraph AWS 稽核帳號
        S3A[(S3 audit archive<br/>Object Lock Compliance)]
        CT[(CloudTrail org trail)]
    end
    IdP[IdP OIDC]
    GEM[外部模型供應商]

    U --> ALB --> BFF
    SF --> NLB --> SG
    BFF --> AZ
    BFF --> GW
    BFF --> LL
    BFF --> VK
    BFF --> PPG
    GW --> AZ
    GW --> LL
    GW --> PPG
    GW --> BPG
    GW --> S3D
    GW --> VK
    AZ --> PPG
    AZ --> VK
    IN --> LL
    IN --> PPG
    IN --> S3D
    SG --> S3D
    SG --> IN
    LL --> LPG
    LL --> VK
    LL --> VPCE
    LL --> GEM
    LF --> FPG
    LF --> CH
    LF --> S3L
    BFF & GW & AZ & IN & LL -.OTLP.-> LF
    BFF --> IdP
    PPG -.每日封存.-> S3A
```

NetworkPolicy 與 DB 角色見 DESIGN §14；任何新增連線都要更新該表並經資安審核。

## 3. 設定與密鑰

### 3.1 設定來源

| 類型 | 位置 | 變更方式 |
|---|---|---|
| 非機密設定（URL、逾時、功能旗標） | Helm values（`deploy/helm/values-<env>.yaml`） | PR → CI → ArgoCD |
| 機密 | AWS Secrets Manager，External Secrets Operator 同步為 K8s Secret | 在 Secrets Manager 更新 → ESO 自動同步 → rollout restart |
| 工具註冊 | `tools.yaml`（repo） | PR（需平台 + 資安核可）→ 隨 gateway image 部署；部署事件寫 `audit.events`（category=admin） |
| 模型路由 | `deploy/litellm/config.yaml` | PR → ConfigMap → LiteLLM rollout；變更寫 `audit.events`（category=system） |
| 權限（角色、ACL） | 平台 PG `authz.*` | 管理後台（走 API，自動進 `audit.*`）；**禁止**直接 SQL |

### 3.2 環境變數與密鑰清單

| 服務 | 變數 | 來源 | 輪替 |
|---|---|---|---|
| 共用 | `ENV`, `SERVICE_VERSION`, `OTEL_EXPORTER_OTLP_ENDPOINT`, `LOG_LEVEL` | Helm | — |
| 共用 | `LANGFUSE_PUBLIC_KEY` / `LANGFUSE_SECRET_KEY`（每服務一組） | Secrets Manager `agent-platform/<env>/langfuse/<service>` | 90 天 |
| bff | `OIDC_ISSUER`, `OIDC_CLIENT_ID` | Helm | — |
| bff | `OIDC_CLIENT_SECRET` | SM `…/oidc/bff` | 180 天（IdP 同步） |
| bff | `SESSION_KMS_KEY_ID`（加密 session 內 token） | Helm（KMS key ARN，IRSA 授權） | KMS 自動年度輪替 |
| bff | `VALKEY_URL` + `VALKEY_AUTH_TOKEN` | SM `…/valkey/bff` | 90 天（ElastiCache 支援雙 token 無中斷輪替） |
| bff | `PLATFORM_DB_URL`（角色 `bff_svc`） | IAM DB 認證（IRSA，token 15 分鐘） | 自動 |
| bff | `LITELLM_URL`, `LITELLM_API_KEY`（虛擬金鑰 `bff`） | SM `…/litellm/bff` | 90 天 |
| bff | `GATEWAY_URL`, `AUTHZ_URL` + mTLS 憑證 | Helm + cert-manager | 憑證 30 天自動 |
| gateway | `PLATFORM_DB_URL`（`agent_gateway`）, `BUSINESS_DB_URL`（`agent_gateway`） | IAM DB 認證 | 自動 |
| gateway | `DOCS_BUCKET`, `PRESIGN_TTL=60` | Helm | — |
| gateway | `LITELLM_API_KEY`（`gateway`） | SM | 90 天 |
| gateway | `JWKS_URL`, `JWT_AUDIENCE` | Helm | — |
| gateway | `TOOLS_FILE=/etc/agent/tools.yaml` | ConfigMap | 隨部署 |
| authz | `PLATFORM_DB_URL`（`authz_svc`）, `VALKEY_URL` | 同上 | |
| ingest | `PLATFORM_DB_URL`（`ingest_svc`）, `SFTPGO_WEBHOOK_HMAC_SECRET`, `LITELLM_API_KEY`（`ingest`）, `EMBEDDING_DIM=1024` | SM | HMAC 180 天 |
| litellm | `LITELLM_MASTER_KEY`, `LITELLM_DATABASE_URL`, `VALKEY_HOST`, `GEMINI_API_KEY`（若啟用） | SM `…/litellm/*` | master key 180 天；供應商金鑰依供應商 |
| litellm | Bedrock 存取 | IRSA（無長期金鑰） | 自動 |
| sftpgo | 管理密碼、OIDC client、S3 存取（IRSA） | SM | 180 天 |
| langfuse | `NEXTAUTH_SECRET`, `SALT`, `ENCRYPTION_KEY`, DB / ClickHouse / S3 連線 | SM | `ENCRYPTION_KEY` **不輪替**（輪替需重新加密既有資料） |
| archive job | 稽核帳號 S3 寫入 | 跨帳號 IRSA role，只有 `PutObject`（無 Delete） | 自動 |

密鑰輪替後必須：rollout restart 受影響服務 → 確認 `/healthz` → 在 `audit.events` 看到 `system.secret_rotated`（由輪替 pipeline 寫入）。

### 3.3 服務間 TLS、密鑰檔與輪替（P14 實作）

| 變數 | 作用 | 誰設 |
|---|---|---|
| `TLS_CERT_FILE` / `TLS_KEY_FILE` | 服務以此憑證提供 TLS；檔案 mtime 變了就重載（cert-manager / SPIRE 原地輪替，不用重啟） | 全部 |
| `TLS_CLIENT_CA_FILE` | 只接受這個 CA 簽的 client 憑證（mTLS）；系統根憑證**不**在內，公開 CA 簽不出服務身分 | authz、gateway、ingest |
| `TLS_CLIENT_AUTH=optional` | 有出示才驗；沒出示放行到應用層（bearer / cookie 仍要過） | bff（瀏覽器、ingress 沒憑證） |
| `TLS_CA_FILE` | 對外呼叫額外信任的根（內部 CA），加在系統根之上 | 全部 |
| `TLS_CLIENT_CERT_FILE` / `TLS_CLIENT_KEY_FILE` | 呼叫其他服務時出示的憑證 | bff、gateway、authz |

- 憑證 **CN = 服務名**（`bff`、`authz`、`gateway`）；gateway 只在 `CN=bff` 時採信 `X-Channel`／`X-Agent-ID`／`X-Chat-ID`／`X-Client-*`，此時 `SERVICE_TOKEN` 留空。沒有 mTLS 的部署（compose）仍用 `SERVICE_TOKEN`。
- bff 當 API 金鑰 token 的 issuer，authz／gateway 到 `discovery_url` 取 JWKS：mTLS 下 `OIDC_PROVIDERS` 的 bff provider 要指到 `https://bff:…`，否則 JWKS 走明文等於信任網路。
- 本機演練：`scripts/gen-certs.sh` + `compose.mtls.yaml`；K8s 用 cert-manager 的 `Certificate`（`commonName` = 服務名、`dnsNames` = Service DNS、`usages` 含 client auth）掛成 volume，或 SPIRE agent 寫出 SVID。
- 密鑰一律可用 `*_FILE`：程式只讀 env 或檔案，不接 KMS SDK。建議流程：Secrets Manager／Vault 存密文 → external-secrets 或 Vault agent 投影成檔案 → 服務讀 `*_FILE`。KMS 只在「產生／包裝 data key」那一層。
- 輪替：
  - `SESSION_ENC_KEYS`：加一把新 id（最後一把現用）→ rollout → 過 12h session TTL 後移除舊的。
  - `BFF_SIGNING_KEY_PEM`：PEM 檔多塊；全部副本重佈後 5 分鐘（minted token 壽命）移除舊塊。多副本**必須**共用同一檔；`PUBLIC_URL` 為 https 而未設時 bff 拒絕啟動。
  - 服務憑證：由簽發方原地覆寫檔案即可，10 秒內生效。
  - `SERVICE_TOKEN`／`SCIM_TOKEN`／`INGEST_TOKEN`：改檔 → rollout（兩端同時）。

## 4. 部署流程

```mermaid
flowchart LR
    PR[PR merge] --> CI[CI：test · lint · audit schema check<br/>gitleaks · SBOM · image scan]
    CI --> IMG[Push image，記錄 digest]
    IMG --> MIG[Job：migrate up<br/>平台 PG / 業務 PG]
    MIG -->|成功| STG[ArgoCD sync staging]
    STG --> E2E[staging e2e + 越權矩陣]
    E2E -->|通過 + 人工核可| CAN[prod canary 10%<br/>30 分鐘]
    CAN -->|SLO 正常| FULL[prod 100%]
    CAN -->|告警| RB[自動 rollback]
```

規則：
1. **Image 以 digest 部署**（Helm values 寫 `image@sha256:…`，不用 tag）。LiteLLM、Langfuse、SFTPGo 第三方 image 亦同。
2. **Migration 先於程式碼**，且必須向後相容（expand → migrate → contract 三步，contract 在下一個 release）。migration 以 `migration_runner` 角色執行，稽核上下文為 `system:migration`。
3. 每個 migration 加表時必須呼叫 `audit.enable(...)`；CI 跑 DESIGN §12.9 的檢查 SQL，缺就擋。
4. Canary 觀察指標：5xx 比例、`chat_turn_duration_seconds` P95、`audit_write_failures_total`、`authz_decisions_total{decision="deny"}` 比例（避免權限回歸）。任一越界 → Argo Rollouts 自動回退。
5. 部署事件寫 `audit.events`：`category=system, action=deploy, details={service, digest, git_sha, approver}`。
6. 部署窗口：工作日 10:00–16:00（Asia/Taipei）；緊急修補需兩人核可。

## 5. 備份與還原

| 資料 | 備份 | RPO | RTO | 還原演練 |
|---|---|---|---|---|
| platform_db（authz / kb / chat / audit） | RDS 自動備份 35 天 + PITR；每日 snapshot 複製到稽核帳號 | 5 分鐘 | 1 小時（Multi-AZ 故障轉移 < 2 分鐘） | 每季：PITR 到新 instance，跑越權矩陣與 `audit` 筆數比對 |
| business_db | 既有政策 | | | |
| litellm_db | RDS 自動備份 7 天 | 1 天 | 1 小時（遺失僅影響用量統計；虛擬金鑰可由 IaC 重建） | 每半年 |
| S3 docs | versioning + 跨區複製（可選）；刪除需 MFA Delete | 0 | 即時 | 每季抽樣還原舊版本 |
| S3 audit archive | Object Lock；跨區複製到第二稽核 bucket | 0 | 即時 | 每季：下載任一日 manifest 驗證雜湊鏈 |
| Valkey | 不備份（session、快取、nonce 皆可重建） | — | 重新登入 | — |
| Langfuse PG + ClickHouse | PG 自動備份 7 天；ClickHouse 每日 S3 backup（`BACKUP TABLE … TO S3`） | 1 天 | 4 小時 | 每半年；可接受遺失（非稽核） |
| Keycloak（若自建） | DB 備份 + realm export 每日 | 1 天 | 2 小時 | 每季 |
| IaC / Helm / tools.yaml / litellm config | Git | 0 | — | — |

### 5.1 還原順序（全區故障）

1. RDS platform_db（PITR）→ 2. Valkey（新建即可）→ 3. authz → gateway → bff（驗證 `/healthz` 與 `/readyz`）→ 4. LiteLLM（config 來自 Git，金鑰來自 SM）→ 5. S3 docs 已在 → ingest → SFTPGo → 6. Langfuse 最後。
還原後必跑：越權矩陣 e2e、`audit.events` 最後一筆時間 vs 事故時間（缺口寫入事故報告並補登 `audit.events` `category=system, action=restore`）。

## 6. 稽核封存與驗證 Runbook（DESIGN §12.6）

### 6.1 每日封存 job（`archive-export`，CronJob 02:00 UTC）

1. 以 `audit_reader` 角色連 **read replica**。
2. 對 `audit.events` 與 `audit.record_changes` 的前一日（UTC）資料，依 `id` 排序串流匯出為 `jsonl.gz`，分檔 ≤ 1GB。
3. 計算每檔 SHA-256；產生 `manifest.json`：`{date, files:[{name, sha256, rows, id_min, id_max}], prev_manifest_sha256, generated_at, job_version}`。
4. `prev_manifest_sha256` 取自 S3 前一日 manifest（下載後重新計算，不信任中繼資料）。
5. `PutObject` 到 `s3://<audit-archive>/<env>/<table>/dt=YYYY-MM-DD/`，Object Lock retention = 7 年（Compliance）。
6. 回讀 S3 檔案重新計算 SHA-256 比對；一致才在平台 PG `audit.archive_runs` 寫入 `status=verified`。
7. 更新 metric `archive_job_last_success_timestamp{job="export"}`。

失敗處理：job 失敗不影響服務。告警 `ArchiveJobStale` 36 小時觸發。人工：查 job log → 修正 → `kubectl create job --from=cronjob/archive-export archive-export-manual-<date>` 並以 `--date` 參數指定補跑日期；job 具冪等（同日同內容重傳會得到相同 SHA，Object Lock 允許新增版本但不允許覆寫）。

### 6.2 每週驗證 job（`archive-verify`，週日 03:00 UTC）

1. 從 S3 下載最近 8 日的 manifest，逐日驗證 `prev_manifest_sha256` 鏈。
2. 隨機抽 2 日：下載資料檔重新計算 SHA-256 並比對 manifest；對 PG 熱資料（13 個月內）以 `id_min..id_max` 重新匯出並比對 **筆數與每列雜湊**。
3. 不一致 → `archive_chain_verify_failures_total` +1 → P1 告警 → §8.5。
4. 結果寫 `audit.archive_runs` 與 `audit.events`（`category=system, action=archive.verify`）。

### 6.3 Partition 生命週期

- 月 partition 由 migration 預建未來 3 個月（或 pg_partman）。
- 每月 1 日 job：找出 > 13 個月的 partition → 確認該月每一日在 `audit.archive_runs` 皆 `verified` → `DETACH PARTITION CONCURRENTLY` → 保留 7 天 → `DROP`。任一日未 verified 則**不動**並告警。
- 此 job 的 DDL 由 pgaudit 記錄。

## 7. 例行檢查

| 頻率 | 項目 | 負責 |
|---|---|---|
| 每日 | 看「稽核健康」儀表板：`audit_write_failures_total = 0`、封存 job 成功、最舊未封存 partition ≤ 1 天 | on-call |
| 每日 | 「安全事件」儀表板：deny spike、nonce 異常、JWT 失敗、rate limit top IP | on-call |
| 每日 | LiteLLM 預算剩餘、fallback 比例、ingest backlog | on-call |
| 每週 | 驗證 job 結果；RDS 儲存成長（kb.chunks、audit）；HNSW 索引大小；replica lag | 平台 |
| 每週 | Dependabot PR 處理；image 漏洞掃描結果（Critical 7 天內修） | 平台 |
| 每月 | 密鑰輪替到期清單；IAM / IRSA 權限 diff；NetworkPolicy diff | 平台 + 資安 |
| 每月 | 權限審查報表：新增的角色指派、ACL 變更（來自 `audit.record_changes`）、停權但仍有 session 者 | 資安 |
| 每季 | 還原演練（§5）；Langfuse 成員審查；auditor 名單審查；容量預測更新 | 平台 + 資安 |
| 每季 | 法遵確認保存年限與 §12.8 對應仍適用 | 法遵 |

## 8. 告警處置 Runbook

每個 runbook 格式：症狀 → 影響 → 確認 → 處置 → 事後。所有 P1/P2 事件都要寫事故報告並在 `audit.events` 記錄 `category=system, action=incident.<id>`。

### 8.1 授權服務掛掉（`AuthzDown`）
- **影響**：gateway fail closed → 所有工具呼叫失敗；ADK Toolset 回錯 → 使用者看到「暫時無法存取」。登入不受影響。
- **確認**：`kubectl -n agent-platform get pods -l app=authz`；authz log 的 DB 連線錯誤；RDS 事件（failover 中？）。
- **處置**：Pod 問題 → rollout restart；DB 問題 → 等 Multi-AZ failover（< 2 分鐘），確認 IAM DB 認證 token 未過期；若因剛部署 → `argocd app rollback`。
- **禁止**：把 gateway 改成 fail open。
- **事後**：確認期間的 deny 事件都有進 `audit.events`（`reason_code=authz.unavailable`）。

### 8.2 LiteLLM 掛掉 / fallback 頻繁 / 預算
- **`LiteLLMDown`**：影響對話與檢索（embedding）。確認 Pod、litellm_db 連線、Valkey（router 共用 rate limit 需 Valkey；Valkey 掛時 LiteLLM 會降為單機計數，不應崩潰）。處置：restart；若 config 變更導致 → 回退 ConfigMap。
- **`LiteLLMFallbackHigh`**：主模型供應商故障或配額耗盡。確認 LiteLLM log 的上游錯誤碼（429 / 5xx）、Bedrock service quota。處置：通知使用者回答品質可能不同；若持續 > 1 小時，提升 Bedrock quota 或暫時把別名主路由改為備援（PR + 稽核）。成本注意：備援模型單價不同。
- **`LiteLLMBudget80`**：找出花費 top 使用者 / Agent（Langfuse 成本儀表板）；異常者查 `tool_calls_per_turn` 是否迴圈；視需要調整預算（PR）。預算用盡時 LiteLLM 回 429 → 使用者看到「已達用量上限」，不是故障。

### 8.3 ingest 積壓（`IngestBacklog`）
- **影響**：新上傳文件搜不到；既有檢索不受影響。
- **確認**：`ingest_failures_pending`、`kb.ingest_failures` 最近錯誤（解析失敗 / embedding 429 / DB 鎖）；SFTPGo Event Manager 重試佇列。
- **處置**：embedding 429 → 檢查 LiteLLM `ingest` 金鑰的 rate limit 與預算；解析失敗 → 檔案格式問題，於管理後台標記 skip 並通知上傳者；大量上傳 → HPA 擴 ingest，並確認 platform_db 寫入 IOPS。重跑：管理後台「重新匯入」（寫 `audit.events` `category=admin`）。
- **事後**：若積壓 > 1 天，通知受影響部門。

### 8.4 稽核寫入失敗（`AuditWriteFailing`）— P1
- **影響**：所有需要稽核的操作失敗（by design）。**這是正確行為，不要繞過。**
- **確認**：gateway / bff log `audit.write failed`：磁碟滿？partition 不存在（新月份未預建）？`audit_owner` 函式被改？鎖等待？
- **處置**：partition 缺失 → 立即執行 `SELECT audit.ensure_partitions()`（migration 內建，預建 3 個月）；儲存滿 → RDS storage autoscaling 應已處理，否則手動擴；權限被改 → 由 pgaudit 找出誰改的，回復並開資安事件。
- **事後**：核對 CloudWatch `audit-fallback` log group，把失敗期間的操作補登為 `audit.events`（`details.backfilled=true`，由 auditor 核可）。

### 8.5 封存 job 失敗 / 雜湊鏈驗證失敗
- **`ArchiveJobStale`**（P2）：見 §6.1 補跑。常見原因：跨帳號 role 過期、S3 Object Lock retention 設定變更被拒（Compliance mode 不可縮短）、replica lag 過大導致匯出筆數不符（job 會自我拒絕）。
- **`ArchiveChainVerifyFailed`**（P1，視同資安事件）：
  1. 立即凍結：停止 partition 清理 job；對 platform_db 建立 snapshot；通知資安主管與 auditor。
  2. 區分原因：job 版本變更導致序列化差異（比對 `job_version`）？S3 物件被新增版本（列出 object versions）？PG 熱資料被改（pgaudit 查 `audit` schema 的直接寫入）？
  3. 若確認竄改：以 S3 Compliance 版本為準，啟動事故調查流程；保留所有證據（snapshot、pgaudit log、CloudTrail）。
  4. 若為 job bug：修正後對受影響日期重新產生 manifest **新增版本**（不刪舊版本），並在新 manifest 的 `notes` 記錄原因與核可人。

### 8.6 Valkey 掛掉（`ValkeyDown` / `AuthzCacheDegraded`）
- **影響**：使用者需重新登入；高風險操作暫停（nonce 不可用，fail closed）；authz 工具清單改直接查 PG（延遲 +10–30ms）；LiteLLM rate limit 降為單機；gateway rate limit 不可用 → **fail closed 回 429**（不是放行）。
- **確認**：ElastiCache 事件（failover / 維護窗口）；AUTH token 剛輪替？TLS 憑證？
- **處置**：等 Multi-AZ failover；若 token 輪替造成 → 更新 SM 並 rollout。
- **事後**：確認 `authz_cache_degraded` 歸 0；無需補資料。

### 8.7 pgvector 延遲過高 / 結果不足（`VectorSearchSlow` / `VectorSearchStarved`）
- **確認**：`EXPLAIN (ANALYZE, BUFFERS)` 抽樣查詢是否仍走 HNSW；`hnsw.iterative_scan` 是否生效（`SHOW hnsw.iterative_scan` 在 `WithAuditContext` 內）；`hnsw.max_scan_tuples` 命中？replica lag；RDS CPU / IOPS；索引是否 bloat（`pgstattuple`）。
- **處置**：
  - 低可見度租戶（RLS 過濾 > 99%）→ 調高 `hnsw.max_scan_tuples`（例如 20000 → 40000）觀察；或為該租戶改走 `tenant_id` partition（DESIGN §8.2）。
  - CPU 飽和 → 加 read replica 並把檢索導向 replica；或升級 instance（§9 容量）。
  - 索引 bloat → `REINDEX INDEX CONCURRENTLY`（低峰時段）。
  - 持續不達標且已調校 → 啟動 DESIGN §8.4 退場評估。
- **`VectorSearchStarved`** 多為權限設定問題（部門沒分到文件）而非故障；通知文件管理者。

### 8.8 Langfuse 掛掉（`LangfuseIngestionLag`）
- **影響**：**無**使用者影響；trace 遺失（exporter 丟棄）。
- **確認**：Langfuse worker queue、ClickHouse 磁碟、langfuse_db 連線。
- **處置**：restart worker；ClickHouse 磁碟滿 → 確認 TTL 正在執行或臨時縮短保留；啟用 tail sampling（06 §9）。
- **事後**：遺失區間寫入事故報告；稽核不受影響（`audit.*` 完整）。

### 8.9 安全事件（`ToolDenySpike` / `NonceAnomaly` / `JwtFailSpike`）
- **確認**：來源 `sub`、IP、User-Agent 分布（安全事件儀表板 + `audit.events where category in ('security','permission')`）。單一使用者大量 deny → 可能是 prompt injection 嘗試或權限誤設；多 IP JWT 失敗 → 掃描 / 重放。
- **處置**：
  - 單一使用者：先看 Langfuse 該 session（需 prod 存取核可）判斷是否惡意；惡意 → `subjects.disabled=true`（管理後台，進稽核）→ 通知資安。
  - 權限誤設：以 `audit.record_changes` 找最近的 `role_permissions` / `document_acl` 變更並回復。
  - 外部來源：WAF 封鎖 IP；檢查 ALB log。
  - nonce replay / mismatch：確認是否前端 bug（重送）或攻擊；攻擊 → 停權 + 事故。
- **事後**：所有判斷與動作本身都已在 `audit.events`；撰寫事故報告。

### 8.10 平台 PG 故障
- **影響**：全部 fail closed。
- **處置**：RDS Multi-AZ 自動 failover；確認 DNS 切換後連線池重建（pgx 會自動重連；IAM token 有效期內）；若為儲存損毀 → PITR 到事故前（§5.1）。
- **事後**：補登 `audit.events` restore 事件；比對 `audit` 最後 id 與封存。

## 9. 容量規劃（DESIGN §8.3）

| 資源 | 基準 | 觸發擴容 |
|---|---|---|
| platform_db instance | 1000 萬 chunks × 1024 維 ≈ 40GB 向量 + 同等 HNSW → `r7g.2xlarge`（64GB）起；HNSW 索引需能放進 `shared_buffers` + OS cache | 索引大小 > 可用記憶體 60%；CPU > 60% 持續一週 |
| platform_db 儲存 | chunks 100 bytes 文字 + 4KB 向量 ≈ 4.2KB/筆；audit.record_changes 每筆約 1–3KB，估每日寫入量 × 400 天 | storage autoscaling 上限的 70% |
| read replica | 檢索 QPS > 50 時加第一個 replica | P95 > 150ms |
| gateway / bff | 每 Pod 約 50 並行 turn（LLM 等待為主，記憶體 < 512MB） | HPA CPU 60% + 自訂 metric `chat_turns_inflight` |
| LiteLLM | 每 Pod 約 200 並行請求 | HPA CPU 60%；上游配額另計 |
| ingest | 每 Pod 每分鐘約 20 份文件（受 embedding 配額限制） | `ingest_lag_seconds > 300` |
| Valkey | session 數 × 4KB + nonce + rate limit 計數，極小；以連線數與 CPU 為準 | `cache.m7g.large` 起，CPU > 50% 升級 |
| ClickHouse | 每 turn 約 10–20 個 span、含 prompt 約 20–50KB；90 天 TTL | 磁碟 70% |
| S3 audit archive | 每日壓縮後約原始 1/8；7 年 | 無上限，監控成本 |

每季依 `kb.chunks` 成長率、對話量、`audit` 寫入量重算，更新本表。

## 10. 事故處理與升級

| 等級 | 定義 | 回應 | 升級 |
|---|---|---|---|
| P1 | 全面不可用、稽核寫入失敗、雜湊鏈驗證失敗、資料外洩疑慮 | 15 分鐘內回應，持續處理 | 立即通知平台負責人 + 資安主管；資料相關同時通知法遵 |
| P2 | 部分功能不可用（LiteLLM、Valkey、授權降級）、安全異常 | 30 分鐘 | 1 小時未解通知平台負責人 |
| P3 | 效能降級、ingest 積壓、Langfuse 問題 | 下一個工作時段 | 3 天未解進 backlog 評審 |

事故報告（48 小時內）：時間線、影響範圍（受影響使用者數由 `audit.events` 計算）、根因、稽核缺口、行動項目。涉及個資的事件依個資法 72 小時內通報流程由法遵主導。

## 11. 變更管理

| 變更 | 流程 | 稽核紀錄 |
|---|---|---|
| 程式碼 / Helm | PR + CI + 一人審核；prod 部署需 approver | `audit.events` deploy |
| `tools.yaml`（新增 / 修改工具、risk 等級） | PR + 平台 + **資安**審核；新增 `write` 工具需威脅評估 | deploy + `details.tools_diff` |
| `deploy/litellm/config.yaml`（模型、fallback、預算） | PR + 平台審核；換主模型需 staging 評測通過 | `system.litellm_config_changed` |
| 角色 ↔ 工具、使用者 ↔ 角色、文件 ACL | 管理後台；敏感角色（`platform_admin`、`auditor`）指派需雙人核可 | `audit.record_changes` + `audit.events`（permission） |
| DB migration | PR + DBA 審核；contract 步驟需確認無舊版本在跑 | pgaudit + `system:migration` |
| NetworkPolicy / IAM / SG | IaC PR + 資安審核 | CloudTrail |
| 密鑰輪替 | 自動 pipeline；手動需兩人 | `system.secret_rotated` |
| 使用者資料刪除請求 | 法遵工單 → 刪 `chat.*`、Langfuse traces、S3 個人資料夾；**不刪** `audit.*` | `admin.user_data_deleted` |

## 12. 升級策略（DESIGN §16）

| 元件 | 節奏 | 方式 |
|---|---|---|
| Go patch | 每月（Dependabot） | CI 綠 → 合併 |
| Go minor（1.27 → 1.28） | 發布後 1 個月 | staging 一週 |
| adk-go | 每月檢視 CHANGELOG；**官方 `openaimodel` 發布後優先升級並刪除自寫轉接層** | staging 跑 trace 完整性測試（06 §4） |
| Go 函式庫 minor | Dependabot 每月批次 | CI |
| 主版本（pgx v6、otel v2 等） | 評估後排程 | 獨立 PR |
| RDS PG minor | AWS 維護窗口自動（staging 先一週） | |
| RDS PG major（18 → 19） | AWS 支援後 3 個月內評估；需驗證 pgvector 版本與 RLS 效能 | 藍綠部署 |
| pgvector | 跟隨 RDS；升級後 `ALTER EXTENSION vector UPDATE`，跑向量 RLS 效能測試 | |
| Valkey（ElastiCache） | 跟隨 AWS 支援；minor 自動 | |
| LiteLLM | **不追最新**：採用已發布 ≥ 7 天且無 regression issue 的版本；每月一次；digest 鎖定；staging 跑 fallback 與 trace 測試 | |
| Langfuse + ClickHouse | 跟隨 Langfuse 官方 compose 指定的 ClickHouse 版本；每季一次；先備份 | Helm chart 升級 |
| SFTPGo | 每季；先在 staging 驗證 Event Manager webhook 相容 | |
| React / Vite / TS | Dependabot；major 評估 | |
| Keycloak | 每季 minor；major 需 realm 匯出備份 | |

安全性修補（CVE Critical / High）不受上述節奏限制：7 天內完成。
