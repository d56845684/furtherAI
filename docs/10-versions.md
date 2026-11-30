# 10. 版本基準

> 依據：`DESIGN.md` §16。查核日：**2026-11-25**。下次例行重查：每月第一個工作日（§5 指令可直接重跑）。

## 1. 原則

1. 託管服務（RDS、ElastiCache）以 **AWS 實際支援的最高版本**為準，不追社群最新。
2. 函式庫用查核日的最新穩定版，在 `go.mod` / `package-lock.json` 鎖定；image 以 **digest** 鎖定。
3. 第三方服務（LiteLLM、Langfuse、SFTPGo）採用「已發布 ≥ 7 天且無 regression issue」的版本。
4. 版本變更一律走 PR；升級節奏見 `docs/07-operations.md` §12。

## 2. 執行環境與基礎設施

| 項目 | 基準版本 | 備註 |
|---|---|---|
| Go | **1.27.4** | adk-go v1.10.0 的 `go.mod` 要求 ≥ 1.26.10；1.26.11 亦可 |
| PostgreSQL（RDS） | **18.6** | 社群 19.0 已出；RDS 最高 18；本機 / CI 用 `pgvector/pgvector:pg18` |
| pgvector | **0.8.x**（RDS 列 0.8.2；社群 0.8.7） | 需 ≥ 0.8.0（`hnsw.iterative_scan`）；實際以 `SELECT extversion FROM pg_extension WHERE extname='vector'` 為準 |
| Valkey（ElastiCache） | **9.1** | 社群 9.2.0；ElastiCache 最高 9.1；本機 / CI 用 `valkey/valkey:9.1` |
| SFTPGo | **2.7.6** | |
| LiteLLM Proxy | **1.111.0**（查核日當天發布） | prod 採用前一個穩定 ≥ 7 天的版本；digest 鎖定 |
| Langfuse | **v4.86.0**；Helm chart **langfuse-2.2.6** | 依賴 PG、ClickHouse、Redis 相容快取、S3 |
| ClickHouse | **26.3.x**（Langfuse 官方 compose 指定 `26.3.62.3`） | 不自行升到 Langfuse 未驗證版本 |
| Keycloak（若自建 IdP） | **26.8.2** | 用 Entra ID / Cognito 則不需要 |
| Kubernetes（EKS） | 依公司既有 | 需支援 Argo Rollouts、External Secrets Operator |

## 3. Go 函式庫

| Module | 版本 | 用途 |
|---|---|---|
| `google.golang.org/adk` | **v1.10.0** | Agent 框架（只在 `cmd/bff` 匯入） |
| `google.golang.org/genai` | v1.79.1 | adk-go 間接依賴 |
| `github.com/jackc/pgx/v5` | **v5.13.0** | PG driver / pool |
| `github.com/pgvector/pgvector-go` | **v0.4.1** | pgx vector 型別 |
| `github.com/sqlc-dev/sqlc` | **v1.31.1** | 開發期程式碼產生 |
| `github.com/golang-migrate/migrate/v4` | **v4.20.1** | migration |
| `github.com/coreos/go-oidc/v3` | **v3.21.0** | OIDC / JWKS |
| `github.com/aws/aws-sdk-go-v2` | **v1.48.0** | |
| `github.com/aws/aws-sdk-go-v2/config` | v1.33.21 | |
| `github.com/aws/aws-sdk-go-v2/service/s3` | **v1.116.0** | presign / GetObject |
| `github.com/valkey-io/valkey-go` | **v1.0.80** | Valkey client |
| `github.com/santhosh-tekuri/jsonschema/v6` | **v6.0.3** | 工具參數驗證 |
| `github.com/klippa-app/go-pdfium` | **v1.21.5**（webassembly 後端，wazero） | PDF 文字抽取；純 Go、無 cgo，內嵌 6MB pdfium.wasm |
| `github.com/testcontainers/testcontainers-go` | v0.45.0 | 整合測試 |
| `github.com/openai/openai-go/v3` | **v3.107.0** | 呼叫 LiteLLM |
| `go.opentelemetry.io/otel` / `otel/sdk` / `exporters/otlp/otlptrace/otlptracehttp` | **v1.47.0** | trace |
| `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp` | 與 otel 同期的最新 | HTTP 自動 instrument（查核時未單獨查，首次 `go get` 時記錄） |

## 4. 前端

| 套件 | 版本 |
|---|---|
| `react` / `react-dom` | **19.3.1** |
| `react-router` | **8.5.3** |
| `@mantine/core` / `@mantine/hooks` | 9.8.3（網站本體：AppShell、Table、TreeSelect、Modal…） |
| `@assistant-ui/react` | 0.15.38（對話：ExternalStoreRuntime + 無樣式 primitives） |
| `lucide-react` | 0.552.0（線條圖示；tree-shakable） |
| `vite` | **8.3.8** |
| `@vitejs/plugin-react` | 6.3.0 |
| `typescript` | **7.0.2** |

## 5. 查核方式（可重跑）

```bash
# Go modules：最新版本與發布時間
for m in google.golang.org/adk github.com/jackc/pgx/v5 github.com/pgvector/pgvector-go \
         github.com/sqlc-dev/sqlc github.com/golang-migrate/migrate/v4 github.com/coreos/go-oidc/v3 \
         github.com/aws/aws-sdk-go-v2 github.com/aws/aws-sdk-go-v2/config github.com/aws/aws-sdk-go-v2/service/s3 \
         github.com/valkey-io/valkey-go github.com/santhosh-tekuri/jsonschema/v6 \
         github.com/testcontainers/testcontainers-go github.com/openai/openai-go/v3 \
         go.opentelemetry.io/otel google.golang.org/genai; do
  printf "%-60s " "$m"; curl -s "https://proxy.golang.org/$m/@latest" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d["Version"], d["Time"][:10])'
done

# adk-go 的 Go 版本需求
curl -s https://proxy.golang.org/google.golang.org/adk/@v/v1.10.0.mod | grep '^go '

# Go 發行版
curl -s 'https://go.dev/dl/?mode=json' | python3 -c 'import json,sys;print([r["version"] for r in json.load(sys.stdin)])'

# npm
for p in react react-dom react-router vite @vitejs/plugin-react typescript; do
  printf "%-22s " $p; curl -s https://registry.npmjs.org/$p/latest | python3 -c 'import json,sys;print(json.load(sys.stdin)["version"])'
done

# GitHub releases / tags
for r in drakkan/sftpgo valkey-io/valkey keycloak/keycloak BerriAI/litellm langfuse/langfuse langfuse/langfuse-k8s; do
  printf "%-22s " $r; curl -s https://api.github.com/repos/$r/releases/latest | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d["tag_name"], d["published_at"][:10])'
done
curl -s https://api.github.com/repos/pgvector/pgvector/tags | python3 -c 'import json,sys;print([t["name"] for t in json.load(sys.stdin)[:3]])'

# Langfuse 指定的 ClickHouse 版本
curl -sL https://raw.githubusercontent.com/langfuse/langfuse/main/docker-compose.yml | grep -E 'image:.*clickhouse'

# endoflife.date（PG、Valkey、Go、React、RDS PG）
for p in postgresql valkey go react amazon-rds-postgresql; do
  printf "%-22s " $p; curl -s https://endoflife.date/api/$p.json | python3 -c 'import json,sys;d=json.load(sys.stdin);print([(x["cycle"],x.get("latest"),x.get("eol")) for x in d[:3]])'
done

# AWS 支援版本
curl -sL https://docs.aws.amazon.com/AmazonElastiCache/latest/dg/supported-engine-versions.html \
  | python3 -c 'import sys,re;t=re.sub("<[^>]+>"," ",sys.stdin.read());print(sorted(set(re.findall(r"Valkey (\d+\.\d+)",t))))'
curl -sL https://docs.aws.amazon.com/AmazonRDS/latest/PostgreSQLReleaseNotes/postgresql-extensions.html \
  | python3 -c 'import sys,re;t=re.sub(r"<[^>]+>"," ",sys.stdin.read());t=re.sub(r"\s+"," ",t);i=t.find("pgvector");print(t[i:i+80])'

# 線上實際版本（部署後核對）
psql "$PLATFORM_DB_URL" -c "SELECT version();" -c "SELECT extversion FROM pg_extension WHERE extname='vector';"
```

查核日的原始輸出摘要：adk v1.10.0（2026-11-19）、pgx v5.13.0（2026-11-11）、pgvector-go v0.4.1（2026-07-30）、go-oidc v3.21.0（2026-09-01）、valkey-go v1.0.80（2026-11-16）、openai-go v3.107.0（2026-11-24）、otel v1.47.0（2026-10-02）、Go 1.27.4 / 1.26.11、LiteLLM v1.111.0（2026-11-25）、Langfuse v4.86.0（2026-11-24）、chart 2.2.6（2026-11-23）、ElastiCache Valkey 支援 7.2–9.1、RDS pgvector 0.8.2。

## 6. 相容性矩陣

| 組合 | 條件 | 驗證方式 |
|---|---|---|
| Go ↔ adk-go | adk-go v1.10.0 需 Go ≥ 1.26.10；本專案 1.27.4 ✓ | `go build ./...` |
| adk-go ↔ OTel | adk-go 使用 `go.opentelemetry.io/otel` v1.4x 與 semconv v1.36.0；本專案 otel v1.47.0 需與 adk-go 的 `go.sum` 解析為同一主版本（v1） | `go mod graph \| grep otel`；衝突時以 adk-go 要求的版本為準 |
| adk-go ↔ 模型 | v1.10.0 內建 `gemini`、`apigee`；**無** `openaimodel` → 自寫 `model.LLM` 轉接層 | 單元測試 TC-LL-07；官方發布後替換 |
| PG ↔ pgvector | PG 18 需 pgvector ≥ 0.8.1（0.8.0 不支援 PG 18）；RDS 18.6 提供 0.8.2 ✓ | `SELECT extversion` |
| pgvector ↔ 功能 | `hnsw.iterative_scan` ≥ 0.8.0；`halfvec` ≥ 0.7.0；維度 ≤ 2000（HNSW on `vector`） | TC-VS-04 |
| pgvector ↔ pgvector-go | v0.4.x 支援 pgx v5 與 `vector`/`halfvec`/`sparsevec` | 整合測試 |
| pgx ↔ PG | pgx v5.13 支援 PG 18（含 `xid8`、`GENERATED ALWAYS AS IDENTITY`） | 整合測試 |
| Valkey ↔ valkey-go | valkey-go v1.0.80 支援 Valkey 7.2–9.x，RESP3 | 整合測試 `valkey/valkey:9.1` |
| Valkey ↔ LiteLLM | LiteLLM 以 Redis 協定連 Valkey（`redis_host`），Valkey 9.1 相容 Redis 7.2 命令集 ✓ | TC-LL-04（多副本 rate limit） |
| Valkey ↔ Langfuse | Langfuse 需 Redis ≥ 7；Valkey 9.1 相容 ✓（Langfuse 可與平台共用 ElastiCache 但建議分開 DB index 或獨立叢集） | Langfuse 啟動健康檢查 |
| Langfuse ↔ ClickHouse | v4.86.0 官方 compose 指定 26.3.62.3；Helm chart 2.2.6 內建版本以 chart `values.yaml` 為準 | 升級前查 chart 與 compose |
| Langfuse ↔ PG | Langfuse 支援 PG ≥ 12；langfuse_db 用 PG 18 ✓（compose 預設 17，18 需在 staging 驗證 migration） | staging |
| Langfuse ↔ OTel | OTLP/HTTP protobuf endpoint `/api/public/otel/v1/traces`；辨識 `gen_ai.*` 與 `langfuse.*` 屬性 | 06 §4.1 |
| LiteLLM ↔ Langfuse | `callbacks: ["otel"]` 經 OTLP；備案 `["langfuse"]` 原生 callback | 06 §4.1 / §4.2 |
| LiteLLM ↔ Bedrock | 需 IRSA 與 `aws_region_name`；模型 ID 於 P0 依區域可用性填入 | staging smoke |
| openai-go v3 ↔ LiteLLM | LiteLLM 相容 OpenAI Chat Completions v1 與 Embeddings；`drop_params: true` 避免不支援參數報錯 | TC-LL-07 |
| SFTPGo ↔ S3 | 2.7.x 支援 S3 backend 與 IRSA（Web Identity） | staging |
| SFTPGo ↔ ingest | Event Manager HTTP action，2.7.x 支援 HMAC 簽章 header | TC-AU-17 |
| React 19 ↔ react-router 8 | ✓ | `npm run build` |
| Vite 8 ↔ @vitejs/plugin-react 6 | ✓ | `npm run build` |
| TypeScript 7 | Go 實作的 tsc；部分舊型別套件可能有差異 | CI |
| testcontainers ↔ Docker | 需 Docker 27+；CI runner 需 privileged 或 Testcontainers Cloud | CI |

## 7. 已知待確認

| 項目 | 風險 | 確認時機 |
|---|---|---|
| `otelhttp` 確切版本 | 低 | 首次 `go get` 時填入 §3 |
| RDS PG 18.6 實際 pgvector 版本是否為 0.8.2 以上（含 PG 18 支援的 0.8.1+） | 中（影響 HNSW 與 iterative scan） | 建 staging RDS 後 `SELECT extversion` |
| Bedrock 模型 ID（ap-northeast-1 可用性） | 中 | P0 第一週 |
| LiteLLM 1.111.0 與 otel callback 的 traceparent 行為 | 中 | 06 §4.1 |
| Langfuse chart 2.2.6 內建 ClickHouse 版本是否 = 26.3.x | 低 | 部署前查 chart values |
| adk-go 官方 `openaimodel` 發布時程 | 低 | 每月 CHANGELOG |
