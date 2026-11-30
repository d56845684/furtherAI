-- 0006: ADK session 的 PG 版（取代 adk-go 內建 DB session service，使 chat 資料同樣受 §12 稽核規範）
-- 對應 ADK 概念：Session → chat.chats；Event → chat.events；app/user state → chat.user_state

CREATE TABLE chat.chats (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),   -- ADK session id = chat_id（稽核與 Langfuse session.id）
  tenant_id     text NOT NULL,
  user_id       text NOT NULL REFERENCES authz.subjects (id),  -- IdP sub；來自 cookie session，不來自 request body
  app_name      text NOT NULL,                                -- ADK AppName（agent-platform）
  agent_id      text NOT NULL,                                -- 進入點 agent（doc_assistant …）
  title         text,
  state         jsonb NOT NULL DEFAULT '{}'::jsonb,           -- ADK session state（不得含 token）
  last_event_at timestamptz,
  deleted_at    timestamptz,                                  -- 使用者刪除對話 = 軟刪除（可復原）
  deleted_by    text,
  created_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by    text NOT NULL DEFAULT '',
  updated_at    timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by    text NOT NULL DEFAULT '',
  row_version   bigint NOT NULL DEFAULT 1
);
CREATE INDEX chats_user_idx ON chat.chats (user_id, last_event_at DESC) WHERE deleted_at IS NULL;

-- 只能新增（append-only）：bff_svc 沒有 UPDATE / DELETE 權限
CREATE TABLE chat.events (
  id             uuid PRIMARY KEY,                             -- ADK Event.ID
  chat_id        uuid NOT NULL REFERENCES chat.chats ON DELETE CASCADE,
  tenant_id      text NOT NULL,
  user_id        text NOT NULL,
  invocation_id  text NOT NULL,                                -- ADK InvocationID（一次使用者提問）
  author         text NOT NULL,                                -- user | <agent name>
  branch         text,
  event_time     timestamptz NOT NULL,                         -- ADK Event.Timestamp
  content        jsonb,                                        -- genai.Content（parts：text / function_call / function_response）
  actions        jsonb,                                        -- ADK EventActions（state_delta、transfer_to_agent …）
  partial        boolean NOT NULL DEFAULT false,
  turn_complete  boolean,
  error_code     text,
  error_message  text,
  usage          jsonb,                                        -- token 用量（成本以 LiteLLM / Langfuse 為準）
  request_id     uuid,
  trace_id       text,
  created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by     text NOT NULL DEFAULT '',
  updated_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by     text NOT NULL DEFAULT '',
  row_version    bigint NOT NULL DEFAULT 1
);
CREATE INDEX events_chat_time_idx  ON chat.events (chat_id, event_time);
CREATE INDEX events_invocation_idx ON chat.events (invocation_id);

-- ADK user-scoped state（跨 session 的使用者偏好）
CREATE TABLE chat.user_state (
  tenant_id    text NOT NULL,
  user_id      text NOT NULL REFERENCES authz.subjects (id),
  app_name     text NOT NULL,
  state        jsonb NOT NULL DEFAULT '{}'::jsonb,
  created_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  created_by   text NOT NULL DEFAULT '',
  updated_at   timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_by   text NOT NULL DEFAULT '',
  row_version  bigint NOT NULL DEFAULT 1,
  PRIMARY KEY (user_id, app_name)
);

-- RLS：bff_svc 只能存取 app.user_id 本人的對話（由 audit.set_context 設定）
ALTER TABLE chat.chats      ENABLE ROW LEVEL SECURITY; ALTER TABLE chat.chats      FORCE ROW LEVEL SECURITY;
ALTER TABLE chat.events     ENABLE ROW LEVEL SECURITY; ALTER TABLE chat.events     FORCE ROW LEVEL SECURITY;
ALTER TABLE chat.user_state ENABLE ROW LEVEL SECURITY; ALTER TABLE chat.user_state FORCE ROW LEVEL SECURITY;

CREATE POLICY chats_owner      ON chat.chats      FOR ALL TO bff_svc USING (user_id = current_setting('app.user_id')) WITH CHECK (user_id = current_setting('app.user_id'));
CREATE POLICY events_owner     ON chat.events     FOR ALL TO bff_svc USING (user_id = current_setting('app.user_id')) WITH CHECK (user_id = current_setting('app.user_id'));
CREATE POLICY user_state_owner ON chat.user_state FOR ALL TO bff_svc USING (user_id = current_setting('app.user_id')) WITH CHECK (user_id = current_setting('app.user_id'));
-- 維運（保留期限清理）由 migrator 執行
CREATE POLICY chats_ops      ON chat.chats      FOR ALL TO migrator USING (true) WITH CHECK (true);
CREATE POLICY events_ops     ON chat.events     FOR ALL TO migrator USING (true) WITH CHECK (true);
CREATE POLICY user_state_ops ON chat.user_state FOR ALL TO migrator USING (true) WITH CHECK (true);

-- 稽核：events.content / chats.state 在異動軌跡中遮罩（對話內容本體留在 chat schema，不複製進 audit）
SELECT audit.enable('chat.chats',      '{id}',               redact => '{state}');
SELECT audit.enable('chat.events',     '{id}',               redact => '{content,actions}');
SELECT audit.enable('chat.user_state', '{user_id,app_name}', redact => '{state}');

GRANT SELECT, INSERT, UPDATE         ON chat.chats      TO bff_svc;   -- 軟刪除 = UPDATE deleted_at
GRANT SELECT, INSERT                 ON chat.events     TO bff_svc;   -- append-only
GRANT SELECT, INSERT, UPDATE, DELETE ON chat.user_state TO bff_svc;
GRANT SELECT ON authz.subjects TO bff_svc;                            -- FK 檢查
GRANT USAGE ON SCHEMA authz TO bff_svc;
