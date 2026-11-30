# ADR-0005：稽核防竄改採每日 manifest 雜湊鏈 + S3 Object Lock，不做逐筆雜湊鏈

- **狀態**：已採用
- **日期**：2026-11-25
- **相關**：`DESIGN.md` §12.6；`docs/05-audit.md`；ADR-0003

## 背景

企業級稽核要求稽核紀錄**不可竄改、可驗證、依法保存**（個資法施行細則第 12 條、ISO 27001:2022 A.8.15、SOC 2 CC7.2）。常見的「逐筆雜湊鏈」做法是每一筆稽核紀錄都包含前一筆的雜湊，形成鏈。

但平台的稽核寫入量大且高併發：
- `audit.record_changes` 由 trigger 在每一次 INSERT / UPDATE / DELETE 時寫入。
- `audit.events` 記錄每一次工具呼叫、讀取、拒絕。
- 寫入與業務操作在**同一個 transaction**（稽核失敗 = 操作失敗）。

逐筆雜湊鏈要求每筆都讀到「前一筆」的雜湊，等於對整張表加一把序列化鎖；在同 transaction 的設計下，會讓所有業務寫入互相阻塞。

## 決策

**三層防竄改，不做逐筆鏈：**

1. **DB 層只能新增**：`audit` schema 由 `audit_owner` 擁有；應用程式角色只能透過 `SECURITY DEFINER` 函式寫入，沒有 `UPDATE` / `DELETE` / `TRUNCATE`；`auditor` 只有 `SELECT`。DBA 的帶外操作由 **pgaudit** 記錄到 CloudWatch Logs → S3。
2. **每日 WORM 封存**：每日 job 將前一天的 partition 匯出為 `jsonl.gz` → **獨立 AWS 帳號**的 S3 bucket，開啟 **Object Lock（Compliance mode）**，保存期限（預設 7 年）到期前連 root 也無法刪除。
3. **每日 manifest 雜湊鏈**：`{date, 檔案 SHA-256, 筆數, id 範圍, 前一日 manifest 的 SHA-256}`，形成以「日」為單位的鏈；每週 job 重新計算並比對 PG 與 S3，不一致即告警。

保存：PG 熱資料 13 個月（月 partition，確認已封存後才 detach / drop）；S3 冷資料預設 7 年（依法遵調整）。

## 替代方案

| 方案 | 未採用原因 |
|---|---|
| 逐筆雜湊鏈（每筆含前一筆雜湊） | 需序列化寫入，與「稽核同 transaction、fail closed」設計衝突；高併發下成為瓶頸 |
| 每筆獨立簽章（HMAC / KMS Sign） | 能證明單筆未被改，但**無法證明沒有整筆被刪除**；且每筆呼叫 KMS 成本與延遲高 |
| AWS QLDB | 已停止服務 |
| 外部不可變日誌（immudb 等） | 多一套基礎設施；同樣要解決「同 transaction」問題 |
| 只靠 pgaudit + 備份 | 備份可被刪；pgaudit 本身不證明資料完整性 |

## 後果

**正面**
- 寫入路徑零額外鎖、零外部呼叫；稽核與業務操作仍在同一個 transaction。
- Object Lock Compliance + 獨立帳號：即使主帳號 root 被攻破，歷史稽核仍不可刪。
- 每日 manifest 鏈 + 每週比對：任何一天的檔案被改或缺漏都會打斷鏈。
- 證據形式簡單（jsonl.gz + manifest JSON），法務、外部稽核人員可獨立驗證。

**負面 / 代價**
- 防竄改的**最小粒度是「一天」**：當天尚未封存的熱資料只受 DB 權限與 pgaudit 保護。可接受：攻擊者需同時具備 DB 超級權限並躲過 pgaudit。
- 封存 job 是關鍵維運流程：失敗要告警、重跑；partition 未確認封存前不得 drop。
- 若法規要求逐筆不可否認，升級路徑是以 RFC 3161 可信時間戳服務對每日 manifest 簽章，不需改動寫入路徑。
