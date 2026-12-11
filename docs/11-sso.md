# 11. SSO：各大雲身分提供者整合

> 對應 DESIGN §4、`internal/auth`。平台只認 **OIDC**；所有雲端 IdP 都以 OIDC（或經 Keycloak 轉成 OIDC）接入。

## 11.1 兩種接法

```mermaid
flowchart LR
    subgraph A["A. Keycloak 作 broker（建議：企業多 IdP）"]
        G1[Google Workspace] --> KC[Keycloak<br/>realm agent-platform]
        M1[Microsoft Entra ID] --> KC
        O1[Okta] --> KC
        S1[AWS IAM Identity Center<br/>SAML] --> KC
        KC -->|單一 issuer| P1[平台 bff / authz / gateway]
    end
    subgraph B["B. 直接多 issuer（小團隊 / 單一雲）"]
        G2[Google] --> P2[平台<br/>MultiVerifier 依 iss 路由]
        M2[Entra ID] --> P2
        C2[Cognito] --> P2
    end
```

**登入畫面**：平台前端有自己的登入入口。bff 的 `LOGIN_OPTIONS`（JSON：`[{"id":"google","label":"Google"}]`，`id` = Keycloak realm 裡已啟用的 identity provider alias）決定要多列哪些按鈕；按下後 bff 以 `kc_idp_hint` 讓瀏覽器直接到該 provider，不經 Keycloak 的登入頁。「帳號密碼登入」仍到 Keycloak 輸入——密碼不經過平台。Keycloak 那一頁用登入主題 `agent-platform`（`deploy/keycloak/themes/`，只有 CSS 與繁中字串，樣板沿用 Keycloak 的，所以 MFA、強制改密碼、忘記密碼照常運作）改成與平台相同的外觀；realm 的 `loginTheme` 已在 `realm.json` 設定，已匯入過的 realm 要用 `kcadm.sh update realms/agent-platform -s loginTheme=agent-platform` 或在管理介面改。只適用接法 A；接法 B（直接多 issuer）的 bff 登入目前只走第一個 provider。

| | A. Keycloak broker | B. 直接多 issuer |
|---|---|---|
| 平台設定 | `OIDC_ISSUER` 一個 | `OIDC_PROVIDERS` JSON 陣列 |
| 使用者 `sub` | Keycloak 的 UUID，**跨 IdP 穩定**；同一人換 IdP 仍是同一個 subject | 各 IdP 自己的 `sub`，格式不同；同一人從兩個 IdP 登入會是兩個 subject |
| 部門/角色 claim | Keycloak mapper 統一成 `dept` / `roles` / `tenant` | 每個 provider 一組 `claims` 對應（見 11.3） |
| 帳號生命週期 | Keycloak 可接 SCIM、可停用、可要求 MFA | 完全依賴各 IdP |
| 多一個元件要維運 | 是 | 否 |
| 建議 | 正式環境、>1 個 IdP、需要 SAML（IAM Identity Center） | PoC、只有一個雲、不想維運 Keycloak |

**兩種都已實作**：`internal/auth.MultiVerifier` 依 token 的 `iss` 選 verifier；A 方案就是只設定一個 provider 的特例。混用也可以（Keycloak + 直連 Google）。

> 無論哪一種，**角色與部門的真實來源都是 `authz.subjects` / `authz.subject_roles`**（DESIGN §6.1）。token 裡的 `dept` / `groups` 只是建檔時的提示與 tenant 比對；IdP 群組變動要透過 SCIM / 同步 job 寫進 `authz.*` 才會生效。

## 11.2 `OIDC_PROVIDERS` 格式

```json
[
  {"name":"keycloak","type":"keycloak","issuer":"https://sso.corp.example/realms/agent-platform","client_id":"bff"},
  {"name":"entra","type":"entra","issuer":"https://login.microsoftonline.com/<tenant-id>/v2.0","client_id":"<app-client-id>"},
  {"name":"google","type":"google","issuer":"https://accounts.google.com","client_id":"<id>.apps.googleusercontent.com","claims":{"static_tenant":"t1"}},
  {"name":"cognito","type":"cognito","issuer":"https://cognito-idp.<region>.amazonaws.com/<pool-id>","client_id":"<app-client-id>","claims":{"static_tenant":"t1"}},
  {"name":"okta","type":"okta","issuer":"https://<org>.okta.com/oauth2/default","client_id":"<client-id>","claims":{"static_tenant":"t1"}}
]
```

| 欄位 | 說明 |
|---|---|
| `name` | 稽核 `auth_method = oidc:<name>`；bff 登入頁的選項 |
| `type` | 預設 claim 對應（下表）；`generic` = 只有 `sub` / `email` |
| `issuer` | 必須與 token `iss` **完全相同**（含結尾斜線與否、`/v2.0`） |
| `discovery_url` | 只在叢集內抓 discovery 的 URL 與 issuer 不同時設定（本機 Keycloak 的情況） |
| `client_id` | 設了就要求 `aud` 含它或 `azp` 等於它；**正式環境必設**，否則同一 IdP 發給別的應用的 token 也能用 |
| `claims` | 覆蓋預設對應；`static_tenant` 在 IdP 沒有租戶 claim 時使用 |

## 11.3 各 IdP 的 claim 對應與設定步驟

| type | tenant | depts | roles | username | 注意 |
|---|---|---|---|---|---|
| `keycloak` | `tenant` | `dept` | `roles` | `preferred_username` | realm.json 已有對應 mapper |
| `entra` | `tid`（目錄 ID） | `groups` | `roles`（App roles） | `preferred_username` | `groups` 要在 App registration → Token configuration 加 optional claim；群組 >200 會變成 `_claim_names` 溢位 → 改用 App roles 或 SCIM |
| `google` | `hd`（Workspace 網域） | — | — | `email` | ID token 沒有群組；部門/角色只能靠 `authz.*`。非 Workspace 帳號沒有 `hd` → 需 `static_tenant` 或拒絕 |
| `cognito` | — | `custom:dept` | `cognito:groups` | `cognito:username` | 用 **ID token** 不是 access token（access token 沒有 custom 屬性）；Identity Center 走 SAML → Cognito 聯合 |
| `okta` | — | `department` | `groups` | `preferred_username` | 自訂 authorization server 要加 `groups` claim（filter `.*`）與 `department` profile 屬性 |

### 建立步驟摘要

**Microsoft Entra ID**
1. App registrations → New；Redirect URI = `https://<bff>/auth/callback`（本機 `http://localhost:20080/auth/callback`）。
2. Token configuration → Add groups claim（Security groups，ID + Access）；或 App roles 定義 `Agent.User`、`Agent.Admin`。
3. issuer = `https://login.microsoftonline.com/<tenant-id>/v2.0`；**不要用 `common`**（issuer 會因租戶而變，驗不過）。
4. bff 用 Authorization Code + PKCE；scope `openid profile email`。

**Google Workspace**
1. Cloud Console → OAuth consent（Internal）→ Credentials → OAuth client（Web）。
2. issuer 固定 `https://accounts.google.com`；`hd` 比對 Workspace 網域，建議在 `claims.tenant` 用 `hd` 並在 authz 建檔時驗證。
3. 需要群組：用 Directory API 定期同步到 `authz.subject_roles`（不在 token 內）。

**AWS**
- **Cognito user pool**：Hosted UI 開 OIDC；issuer = `https://cognito-idp.<region>.amazonaws.com/<pool-id>`；群組放 `cognito:groups`。企業帳號 → 在 Cognito 設 SAML/OIDC 聯合到 IAM Identity Center 或 Entra。
- **IAM Identity Center 直接接**：它只提供 SAML（與 OIDC 的 trusted token issuer 限 AWS 服務使用）→ 必須走方案 A（Keycloak SAML broker，realm.json 已有 `aws-identity-center` 範本）。

**Okta**
1. Applications → Create App Integration（OIDC, Web）。
2. Security → API → Authorization Servers → default → Claims：新增 `groups`（Groups，filter Matches regex `.*`）。
3. issuer = `https://<org>.okta.com/oauth2/default`。

**Keycloak 作 broker（方案 A）**
- `deploy/keycloak/realm.json` 已內建 `google`、`microsoft`、`okta`、`aws-identity-center` 四個 identity provider（`enabled: false`）與把 IdP 群組寫進使用者 `dept` 屬性的 mapper。
- 本機：在 `.env` 填 `GOOGLE_CLIENT_ID/SECRET`、`MICROSOFT_*`，到 Admin Console → Identity providers 開啟。正式環境以 Terraform（`keycloak` provider）或 `kcadm` 管理。
- 建議開 **first broker login** 的「帳號連結需驗證 email」，避免 A IdP 的 alice@x 連到 B IdP 的 alice@x。

## 11.4 安全規則（所有方案共用）

- **只信 `iss` 清單內的 token**：`MultiVerifier` 先讀未驗證的 `iss` 選 key set，再用該 key set 驗簽；偽造 `iss` 指向別的 provider 會因簽章不符被拒（測試 `TestMultiVerifierRoutesByIssuerAndMapsClaims`）。
- **必設 `client_id`**（`aud` / `azp` 檢查），否則同一 IdP 下其他應用的 token 可重放到本平台。
- **discovery 失敗 = 啟動失敗**：不允許部分 IdP 悄悄失效（fail closed）。
- **JWKS 輪替**：go-oidc 遇到未知 `kid` 會重新抓 JWKS；IdP 輪替金鑰不需重啟。
- **`sub` 是主鍵**：`authz.subjects.id` = `sub`。方案 B 若同一人從兩個 IdP 登入會是兩個 subject——這是刻意的，避免 email 碰撞被用來冒用；需要合併請走方案 A。
- **稽核**：登入事件 `login.success` 的 `auth_method` 記 `oidc:<provider name>`（bff 實作時寫入）。
- **登出**：bff 刪 session 即可；要做 IdP 端 single logout 時，Entra/Okta/Keycloak 支援 RP-initiated logout（`end_session_endpoint`），Google 不支援。

## 11.5 驗收

- [ ] 每個啟用的 provider：登入 → `GET /v1/tools/allowed` 200（建檔後）。
- [ ] 用 provider A 的 token 偽造 `iss` 成 provider B → 401 `auth.token_invalid`。
- [ ] 同 IdP、不同 `client_id` 的 token → 401 `auth.token_audience`。
- [ ] 停用 IdP 端帳號 → access token 到期後無法 refresh；平台端 `subjects.disabled` 立即生效（兩者獨立）。
- [ ] 稽核 `login.success` 帶正確 `auth_method`。
