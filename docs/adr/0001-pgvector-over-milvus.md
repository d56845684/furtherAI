# ADR-0001：向量檢索用 pgvector（與權限同庫），不用 Milvus 副本

- **狀態**：已採用
- **日期**：2026-11-25
- **相關**：`DESIGN.md` §0、§8；ADR-0007

## 背景

原架構圖採用 Milvus 儲存向量，並把文件的 ACL 屬性（部門、使用者）**複製**一份到 Milvus，由「同步 worker」消費權限 RDB 的 outbox 事件來維持副本；授權服務再對檢索結果做「最終檢查」兜底，彌補副本與真實來源之間的延遲。

這個模式正確但帶來三個成本：
1. 一個必須持續運作、監控 lag 的同步 worker 與 outbox 表。
2. 副本落後期間召回率下降（搜得到但被最終檢查濾掉），要靠 `k*2` 重試補償。
3. 多一個有狀態的基礎設施（Milvus）要維運、備份、升級。

平台已經有 PostgreSQL 作為權限真實來源；RDS PostgreSQL 18 支援 pgvector 0.8（HNSW、`iterative_scan`）。MVP 的文件量級（數百萬到一千萬 chunks）在單一 PG 的能力範圍內。

## 決策

- 向量與文件 chunks 存在**平台 PG 的 `kb` schema**（`kb.chunks`，`vector(1024)`，HNSW cosine 索引）。
- ACL **不複製**到 chunks；`kb.chunks` 的 RLS policy 直接 `EXISTS` JOIN `authz.document_acl` 與 `authz.subjects`。
- 移除同步 worker、outbox、授權服務的向量結果最終檢查；`/check` 只保留給非 PG 資源（S3 原文下載）。
- 查詢時 `SET LOCAL hnsw.iterative_scan = relaxed_order`，避免 RLS 過濾掉大量候選後回空。
- 檢索可走 read replica；嚴格一致時讀 primary。

## 替代方案

| 方案 | 未採用原因 |
|---|---|
| Milvus + ACL 副本 + 同步 worker + 最終檢查（原圖） | 多一套基礎設施與一個必須監控的最終一致流程；MVP 量級不需要 |
| Milvus，但每次查詢前先從 PG 取 allowed doc_ids 再做 `in` filter | 可見文件數大時 filter 膨脹；仍是兩套系統 |
| 獨立 PG instance 專放向量（仍用 pgvector） | 失去同庫 JOIN 的即時性，又回到副本問題；量級不到時沒必要 |
| OpenSearch k-NN | 同樣是副本模式，且權限過濾能力弱於 RLS |

## 後果

**正面**
- 撤權、部門異動、停權在 commit 後**下一個查詢立即生效**，沒有同步延遲。
- 少一個服務、一張 outbox 表、一組 lag 告警。
- 向量、ACL、稽核在同一個 transaction 內寫入（ingest），一致性由 DB 保證。

**負面 / 代價**
- RLS 的 `EXISTS` 子查詢會在 HNSW 每個候選上執行；可見比例極低（< 1%）時掃描量增加。P1 必須以 100 萬 chunks、可見比例 1% / 10% / 100% 壓測。
- 單一 PG 同時承擔權限、向量、對話、稽核寫入；需 `r7g.2xlarge` 起跳並規劃 read replica。
- 維度上限：HNSW 支援到 2000 維，更高維度需改用 `halfvec`。

**退場條件**（寫入 `DESIGN.md` §8.4）：chunks 超過約 5000 萬筆，或 P95 檢索延遲 > 200 ms 且調校無效 → 向量拆到獨立 instance，ACL 複製到 chunks，恢復原圖的 outbox + 同步 worker + 最終檢查。授權服務 API 不需要改。
