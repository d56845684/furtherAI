# 前端元件庫調查：Agent 對話一套 + 網站本體一套

日期：2026-11-30。目的：為「Agent 對話介面」與「網站本體（管理後台、我的文件、登入等）」各選一套現成元件庫，並確認兩套能合在一起不打架。本機比較頁 `docs/ui-options.html` 可直接看七套純 CSS／UMD 的長相；本文補上無法用純 HTML 示範的 React 元件庫與對話元件庫。

## 1. 我們的對話介面需要什麼

從 `web/src/Chat.tsx` 與 bff 的 SSE 協定整理，任何對話元件庫都必須能表達這些：

| 需求 | 現況 | 備註 |
|---|---|---|
| 串流回覆 | `message.delta` 逐段追加 | 目前後端一次回整段，之後可能改 token 級 |
| 工具呼叫 → 結果 | `tool.call` / `tool.result`（ok / denied / failed、resource_ids、truncated） | 要能顯示「沒有權限」「已截斷」 |
| 高風險確認卡 | `confirmation.required` → 使用者按確認／拒絕 → `POST /confirm` | 人機協作（human in the loop），LLM 不在這條路徑上 |
| 引用來源 | `citation`（doc_id、title）→ 點擊取得 60 秒 presigned URL | |
| 對話列表 | `/v1/chats`、改名、軟刪除 | |
| Markdown + 消毒 | marked + DOMPurify | 模型輸出視為不可信 |
| 中止 | AbortController | |
| IME 安全的 Enter | 組字中不送出 | 中文輸入必備 |

後端協定是自家的，不是 Vercel AI SDK 的 data stream，也不是 ADK Python `api_server` 的事件格式。所以任何對話元件庫都要寫一層轉接；差別只在轉接層的厚薄。

## 2. 對話元件庫候選

| 候選 | 本質 | 樣式來源 | 接我們協定的方式 | 人機確認 | 對話列表 | 成熟度 |
|---|---|---|---|---|---|---|
| **assistant-ui** (`@assistant-ui/react`) | 無樣式的可組合 primitives（Thread、Message、Composer、ThreadList、ActionBar）+ runtime 抽象 | 預設用 CLI 複製一套 shadcn 主題（Base UI 或 Radix 版）進專案；也可完全自己寫 CSS | `ExternalStoreRuntime`：給 `messages`、`onNew`、`isRunning`、`convertMessage`；工具呼叫是 `tool-call` content part，結果用 `onAddToolResult` 對回 | 內建 `onRespondToToolApproval`，確認卡直接對應 | `ExternalStoreThreadListAdapter` + `onImport` | MIT，13.5k★，YC 投資，另有付費 Cloud（可不用）。另有 `@assistant-ui/react-google-adk`，但那是對 ADK JS／Python 的 SSE 事件格式，我們的 bff 是 Go ADK 加自家協定，用不上 |
| **Ant Design X** (`@ant-design/x`) | antd 官方的 AI 對話元件：Bubble、Sender、Conversations、ThoughtChain、Prompts、Welcome、Attachments | 與 antd 同一套 token（ConfigProvider） | `useXAgent` 自訂 `request`（我們的 fetch+SSE）+ `useXChat` 管訊息；工具呼叫用 ThoughtChain 或 Bubble 的 `messageRender` 自畫 | 沒有內建，確認卡用自訂 Bubble 畫（現在的 ConfirmCard 可直接搬） | Conversations 元件 | MIT，antd 團隊維護，2024 年底 1.0，更新快 |
| **Vercel AI Elements** | shadcn 風的 AI 元件集（Conversation、Message、PromptInput、Tool、Reasoning、Sources、Actions） | shadcn registry 複製進專案，需 Tailwind | 設計給 AI SDK 的 `useChat` 訊息格式；我們要把 SSE 轉成 UIMessage parts，或 bff 改吐 AI SDK data stream | 無內建，自畫 | 無 | 元件集而非 runtime，較新 |
| **CopilotKit** | 整套 agent 框架（側欄 copilot、動作、state 同步） | 自帶 | 要跑它的 runtime | 有 | 有 | 太重、綁它的後端模型，與我們三道防線的架構衝突 |
| **@chatscope/chat-ui-kit-react**、NLUX、Deep Chat | 傳統聊天 UI 元件 | 自帶 | 要自己接 | 無 | 有 | 缺工具呼叫／串流這類 AI 專屬節點，不選 |

結論：**真正有「AI 對話語意」（工具呼叫、確認、思考中）的只有 assistant-ui 和 Ant Design X。** 前者的 runtime 抽象最完整（分支、編輯重送、附件、確認都有欄位），後者勝在和後台同一套 token。

## 3. 網站本體候選

| 候選 | 表格 | 表單驗證 | 樹（概念樹） | 對話框／抽屜 | 深色 | 中文 | 與對話庫的搭配 |
|---|---|---|---|---|---|---|---|
| **Ant Design 5** | 最強（排序、篩選、固定欄、展開列） | Form 內建 | **Tree / TreeSelect** | Modal、Drawer | darkAlgorithm | zh_TW 內建 | 與 Ant Design X 同 token，零縫 |
| **Mantine 7** | 好（+ mantine-datatable） | `@mantine/form` | Tree（7.x） | Modal、Drawer | 內建 | 要自己翻 | 與 assistant-ui 配：assistant-ui 無樣式，用 Mantine 的 CSS 變數上色即可 |
| **shadcn/ui** | 自己組 TanStack Table | react-hook-form + zod | 無現成 | Dialog、Sheet | 內建 | 自己翻 | 與 assistant-ui 同血緣（它的預設主題就是 shadcn），最一致；需 Tailwind |
| **Radix Themes** | 陽春 | 無 | 無 | Dialog | 內建 | 自己翻 | 與 assistant-ui（Radix 版）天然相容；後台元件不夠 |
| **MUI** | DataGrid（MUI X） | 要配 react-hook-form | TreeView（MUI X） | 有 | 有 | 有 | Material 味重，與任一對話庫都要調很多 |

## 4. 四種組合

| 組合 | 一致性 | 後台能力 | 對話能力 | 導入成本（人日） | 風險 |
|---|---|---|---|---|---|
| **B. Ant Design + Ant Design X** | 同一套 token、同一個 ConfigProvider，最一致 | 最強 | 夠用；確認卡與引用自畫 | 後台 2、對話 1.5、整合 0.5 ≈ **4** | 長相偏「企業後台」，不是 ChatGPT；antd bundle 大（tree-shaking 後可接受） |
| **A. shadcn/ui + assistant-ui** | 同血緣，最像現在的 ChatGPT 風 | 表格要自己用 TanStack 組；樹要自己寫 | 最強 | Tailwind 導入 1、後台 3、對話 1.5 ≈ **5.5** | 後台工作量大；shadcn 是複製原始碼，升級靠自己 |
| **C. Mantine + assistant-ui** | 兩套 token，要用 CSS 變數對齊（可控） | 很好 | 最強 | 後台 2.5、對話 1.5、對齊 0.5 ≈ **4.5** | 兩個維護者、兩套色票；沒有 TreeSelect，概念樹選擇器要組 |
| **D. 現況 CSS + assistant-ui（無樣式版）** | 對話換骨不換皮，後台維持手寫 | 仍是手寫 | 最強 | 對話 2 ≈ **2** | 沒解決後台越寫越多的問題 |

## 5. 建議

**選 B：Ant Design 5 + Ant Design X。**

1. 這個產品會一直長的是後台（ACL、概念樹、稽核、指標、ingest 失敗重跑…），antd 的 Table／Form／TreeSelect／Drawer 每個功能都省一半時間；概念樹是核心資料結構，TreeSelect 直接解掉標籤選擇與篩選。
2. 對話與後台同一套 token、同一個深色切換、同一套 zh_TW，不會出現兩種按鈕。
3. Ant Design X 的 Bubble／Sender／Conversations／ThoughtChain 已涵蓋訊息、輸入框、對話列表、工具呼叫鏈；缺的確認卡與引用用 `messageRender` 自畫，現有 `ConfirmCard` 與 citation 程式可搬。
4. 外觀可用 seed token 調成低調灰（`colorPrimary` 黑灰、`borderRadius` 8–12），不必是藍色大後台；要「像 ChatGPT」的對話頁靠 Bubble 的 shape 與 variant 就能做到八成。

**如果你更在意 ChatGPT 式質感、願意換 Tailwind，選 A**：assistant-ui 的對話體驗是幾個裡最完整的（分支、編輯重送、附件、確認卡原生支援），代價是後台的表格與樹要自己組。

**不建議 C／D**：C 多一套色票與維護者，收益不如 B；D 只解決對話一面。

## 6. 導入順序（選 B 時）

1. 裝 `antd`、`@ant-design/x`、`@ant-design/icons`；`ConfigProvider` 設 zh_TW、seed token、deprecated 的 lucide 逐頁換掉。
2. 先重做「我的文件」與「概念」兩個 tab（Table + TreeSelect + Modal/Form），驗證理由必填與 If-Match 流程仍走 `ui.tsx` 的 `dialog.form` 包裝。
3. 再做對話頁：`useXAgent` 的 `request` 包現在的 `streamMessage`，事件對應 Bubble／ThoughtChain；確認卡與引用用 `messageRender`。
4. 最後角色／使用者／稽核三個 tab 與登入頁，刪掉 `styles.css` 的手寫元件，只留版型與 token。

保留不動：後端全部、`api.ts`、SSE 協定、DOMPurify 消毒（Bubble 的 `messageRender` 內仍用我們的 Markdown 元件）。
