# ADR-0004：BFF 伺服器端 session，瀏覽器與 LLM 都拿不到 token

- **狀態**：已採用
- **日期**：2026-11-25
- **相關**：`DESIGN.md` §4、§10；ADR-0007

## 背景

平台的核心安全原則是「Agent（LLM）不是權限主體，使用者才是」。要落實這點，使用者的 OIDC token 必須：
1. 不被前端 JavaScript 讀到（XSS 即外洩）。
2. 不進入 LLM 的 context、prompt 或 ADK session state（prompt injection 即外洩；state 會持久化）。
3. 在每一跳都由接收方自行驗證，而非信任上游宣稱的身分。

同時，高風險工具（如退款）需要由**使用者本人**確認，而不是 LLM 代為確認。

## 決策

- **bff 執行 OIDC Authorization Code + PKCE**；token（access / refresh / id）存在**伺服器端 session**（Valkey，`sess:{id}`，TTL 與 refresh token 一致，以 KMS data key 加密）。瀏覽器只持有 `HttpOnly; Secure; SameSite=Lax` cookie。
- token 在 bff 內只透過 Go `context.Context` 從 HTTP middleware 傳到工具函式；**不放入 ADK session state**，不出現在 instruction 或 function response。
- ADK runner 的 `userID` 一律取自已驗證的 session，絕不從 request body 讀取。
- bff 呼叫 gateway 時帶使用者 access token；**gateway 以 JWKS 自行驗 JWT**，不採信 bff；bff ↔ gateway 之間另以 mTLS 或 service token 確認呼叫方身分。
- 工具 input schema **禁止**身分欄位（`user_id`、`dept`、`role`、`tenant`），載入 `tools.yaml` 時直接拒絕。
- 高風險工具的確認由前端帶一次性 nonce 直接呼叫 bff → gateway；nonce 存 Valkey（`SET NX EX 300`、`GETDEL`），綁定 `sub` + 參數雜湊；LLM 無法產生或代送 nonce。
- CSRF：`SameSite=Lax` + 寫入類 API 檢查 `Origin`。
- P2：gateway 往下游改用 Token Exchange（RFC 8693）換成短效、限定 audience 的 token。

## 替代方案

| 方案 | 未採用原因 |
|---|---|
| SPA 直接拿 token（Authorization Code + PKCE in browser），存 memory / localStorage | XSS 可竊取；refresh token 在瀏覽器；每個 API 都要前端帶 Bearer |
| token 放進 ADK session state，方便工具函式取用 | state 會持久化到 `chat` schema，也可能被 instruction 模板帶進 prompt |
| bff 驗完 JWT 後以 header 告訴 gateway「這是 u_123」 | gateway 必須信任 bff；bff 被攻破即可冒用任何人 |
| 由 LLM 決定是否「確認」高風險操作 | prompt injection 可讓 LLM 自行確認；違反「LLM 非權限主體」 |

## 後果

**正面**
- 前端 XSS、prompt injection、ADK state 外洩都拿不到 token。
- 每一跳獨立驗證，bff 不是信任錨點；bff 本身也沒有任何業務資料憑證。
- 高風險操作一定有人類在環，且確認紀錄（`approval_id`）進入稽核。

**負面 / 代價**
- Valkey 成為 session 的依賴：掛掉時使用者需重新登入、高風險操作暫停（fail closed）；需 Multi-AZ。
- bff 要處理 refresh token 輪替與 session 清理。
- 同一使用者的 token 以明文經 bff → gateway 內部網路傳遞一次（mTLS 保護）；P2 Token Exchange 後改為短效、限 audience 的 token。
- 前端無法直接呼叫任何後端 API（一律經 bff）；這是刻意的。
