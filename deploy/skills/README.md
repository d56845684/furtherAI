# 技能範例

管理後台「技能」分頁 →「上傳 SKILL.md」，一次上傳一個檔案。新上傳的技能是停用狀態，
設定好要掛在哪些助理、哪些角色適用之後再啟用。

| 檔案 | 適合的助理 | 用到的工具 |
|---|---|---|
| `leave-policy.SKILL.md` | 文件助理 | `search_terms`、`search_docs` |
| `document-comparison.SKILL.md` | 文件助理 | `search_docs` |
| `refund-request.SKILL.md` | 訂單助理 | `query_orders`、`refund_order` |
| `metric-report.SKILL.md` | 訂單助理 | `search_terms`、`run_metric` |

寫自己的技能時：`description` 寫「什麼情況下要用」，助理平常只看得到這一句；
作法寫成步驟，工具用確切的名稱並列在 `allowed-tools`，存檔時會檢查工具存在、助理有沒有掛。
