import { useEffect, useState } from 'react'
// Thin client for the bff API (docs/openapi/bff.yaml). Same origin, cookie auth.

export type Problem = {
  type?: string
  title?: string
  status: number
  detail?: string
  reason_code?: string
  request_id?: string
}

export class ApiError extends Error {
  problem: Problem
  constructor(p: Problem) {
    super(p.detail || p.title || `HTTP ${p.status}`)
    this.problem = p
  }
}

async function call<T>(method: string, path: string, body?: unknown, headers: Record<string, string> = {}): Promise<T> {
  const res = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers: body ? { 'Content-Type': 'application/json', ...headers } : headers,
    body: body ? JSON.stringify(body) : undefined,
  })
  if (res.status === 204) return undefined as T
  const ct = res.headers.get('content-type') || ''
  const data = ct.includes('json') ? await res.json() : undefined
  if (!res.ok) throw new ApiError(data ?? { status: res.status })
  return data as T
}

export type Me = {
  sub: string
  username: string
  tenant: string
  provider: string
}
export type Agent = { id: string; description: string; tools: string[] }
export type ToolText = { name: string; description?: string; category?: string }
export type ToolDef = {
  name: string
  description: string // what the model reads
  action: 'read' | 'write'
  risk: 'low' | 'high' | 'critical'
  versions?: { id: string; description?: string }[]
  i18n?: Record<string, ToolText> // what people read, by locale (P54)
}

// localized picks the entry for the browser's language: exact locale, then same language,
// then zh-TW, then en, then whatever there is.
// ponytail: the browser's language list is the user's locale; add a setting when the app itself is translated
export function localized<T>(m?: Record<string, T>): T | undefined {
  if (!m) return undefined
  const langs = [...(typeof navigator === 'undefined' ? [] : navigator.languages), 'zh-TW', 'en']
  for (const l of langs) {
    const k = m[l] ? l : Object.keys(m).find((x) => x.split('-')[0] === l.split('-')[0])
    if (k) return m[k]
  }
  return Object.values(m)[0]
}
export const toolTitle = (t: ToolDef) => localized(t.i18n)?.name ?? t.name

// tools that are not in the catalog but show up in a chat
const builtin: Record<string, Record<string, ToolText>> = { load_skill: { 'zh-TW': { name: '讀取技能' }, en: { name: 'Load a skill' } } }
let titles: Promise<Record<string, string>> | undefined
// useToolTitles: tool name → display name in the user's language, fetched once per page load; {} until it arrives
export function useToolTitles(): Record<string, string> {
  const [m, setM] = useState<Record<string, string>>({})
  useEffect(() => {
    titles ??= api
      .tools()
      .then((c) => Object.fromEntries([...Object.entries(builtin).map(([n, i]) => [n, localized(i)!.name]), ...c.tools.map((t) => [t.name, toolTitle(t)])]))
      .catch(() => ({}))
    void titles.then(setM)
  }, [])
  return m
}
export type AgentTool = { tool: string; version: string }
export type AgentAdmin = {
  id: string
  description: string
  instruction: string
  model: string
  max_turns: number
  enabled: boolean
  version: number
  reason?: string
  updated_at: string
  updated_by: string
  allow_roles: string[] // empty = everyone
}
export type ToolAdmin = { agents: Record<string, AgentTool[]>; roles: Record<string, string[]> }
export type Approval = {
  id: string
  tool: string
  status: 'pending' | 'confirmed' | 'awaiting_approver' | 'executed' | 'rejected' | 'expired' | 'failed'
  amount?: number
  args: Record<string, unknown>
  subject_id: string
  subject_name: string
  chat_id?: string
  requested_at: string
  expires_at: string
  confirmed_at?: string
  justification?: string
  approver_id?: string
  approved_at?: string
  approver_justification?: string
  can_decide: boolean
}
export type ChatSummary = {
  chat_id: string
  agent_id: string
  title: string
  updated_at: string
}
export type ToolCall = { tool_call_id: string; tool: string }
export type ToolResult = {
  tool_call_id: string
  tool: string
  status: 'ok' | 'denied' | 'failed' | 'confirmation_required'
  // P60, history only: the card of a call that asked for confirmation, and what became of it
  confirmation?: {
    nonce: string
    args?: Record<string, unknown>
    summary?: string
    expires_at?: string
    decided?: 'approve' | 'reject' | 'awaiting' | 'failed'
    result?: unknown
  }
  reason_code?: string
  truncated?: boolean
  resource_ids?: string[]
}
// P63/P64: a configured data source and which of its tables feed which metrics
export type SourceMetric = { id: string; label: string; status: string }
export type SourceCheck = { checked_at?: string; checked: number; skipped: number; broken: { id: string; label: string; source: string; error: string }[] }
export type SourceKind = { id: string; label: string; example: string }
export type DataSource = {
  id: string
  kind: string
  label: string
  isolation?: string
  connected: boolean
  error?: string
  builtin: boolean
  enabled: boolean
  max_concurrent?: number
  timeout_s?: number
  daily_queries?: number
  used_today: number
  updated_at?: string
  updated_by?: string
  tables: { table: string; metrics: SourceMetric[] }[]
  untraced: SourceMetric[]
}
export type HistoryMessage = {
  id: string
  author: string
  at: string
  text: string
  tool_calls: ToolCall[] | null
  tool_results: ToolResult[] | null
}

// every follows next_cursor to the end of a paged list (P43). For lists a person owns or works
// through as a whole (own chats, keys, documents, approvals); long admin lists page in the UI instead.
// ponytail: capped at 20 pages of 500 — past that the screen needs its own paging, not a bigger loop.
export async function every<T>(path: string, key = 'items'): Promise<T[]> {
  const out: T[] = []
  let cursor: string | null = null
  for (let i = 0; i < 20; i++) {
    const q: string = `${path.includes('?') ? '&' : '?'}limit=500${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ''}`
    const r = await call<Record<string, unknown>>('GET', path + q)
    out.push(...((r[key] as T[] | undefined) ?? []))
    cursor = (r.next_cursor as string | null | undefined) ?? null
    if (!cursor) break
  }
  return out
}

export const api = {
  me: () => call<Me>('GET', '/v1/me'),
  agents: () => call<{ agents: Agent[] }>('GET', '/v1/agents'),
  tools: () => call<{ tools: ToolDef[] }>('GET', '/v1/tools'),
  sources: () => call<{ sources: DataSource[]; kinds: SourceKind[]; editable: boolean }>('GET', '/v1/admin/sources'),
  checkSources: () => call<SourceCheck>('GET', '/v1/admin/sources/check'),
  sourcesHealth: () => call<SourceCheck>('GET', '/v1/admin/sources/health'), // the last check, scheduled or manual; runs nothing
  chats: async () => ({ chats: await every<ChatSummary>('/v1/chats', 'chats') }),
  createChat: (agent_id: string) =>
    call<{ chat_id: string; agent_id: string }>('POST', '/v1/chats', {
      agent_id,
    }),
  chat: (id: string) =>
    call<{
      chat_id: string
      agent_id: string
      title: string
      messages: HistoryMessage[]
    }>('GET', `/v1/chats/${id}`),
  renameChat: (id: string, title: string) =>
    call<{ chat_id: string; title: string }>('PATCH', `/v1/chats/${id}`, {
      title,
    }),
  deleteChat: (id: string) => call<void>('DELETE', `/v1/chats/${id}`),
  confirm: (id: string, nonce: string, decision: 'approve' | 'reject', tool: string) =>
    call<{
      status: string
      result?: unknown
      resource_ids?: string[]
      approval_id?: string
    }>('POST', `/v1/chats/${id}/confirm`, { nonce, decision, tool }),
  logout: () => call<{ logout_url: string }>('POST', '/auth/logout'),
  // P16: own high-risk requests + the ones awaiting an approver role I hold (bff proxies to gateway)
  approvals: async () => ({ items: await every<Approval>('/v1/approvals') }),
  decide: (id: string, decision: 'approve' | 'reject', justification: string) =>
    call<{ status: string; result?: unknown; approval_id?: string }>('POST', `/v1/approvals/${id}/decide`, { decision, justification }),
  // personal API keys (bff proxies to authz); the full key is returned once on create
  myKeys: async () => ({ items: await every<APIKey>('/v1/me/api-keys') }),
  createKey: (name: string, expires_in_days: number, scopes: string[] = [], ip_allow: string[] = []) =>
    call<{ id: string; key_id: string; name: string; expires_at: string | null; key: string }>('POST', '/v1/me/api-keys', {
      name,
      expires_in_days,
      scopes,
      ip_allow,
    }),
  revokeKey: (id: string) => call<void>('DELETE', `/v1/me/api-keys/${id}`),
  // ontology (bff proxies to authz): certified concepts, my documents + labels
  concepts: () => call<{ items: Concept[] }>('GET', '/v1/concepts'),
  myDocuments: async () => ({ items: await every<MyDocument>('/v1/me/documents') }),
  // manual labels are set-replaced; suggestions stay unless accepted (listed) or dismissed
  setLabels: (docId: string, concept_ids: string[], dismiss: string[] = []) =>
    call<{ doc_id: string; concept_ids: string[] }>('PUT', `/v1/me/documents/${docId}/labels`, { concept_ids, dismiss }),
  documentUrl: (docId: string) => call<{ doc_id: string; title: string; url: string; expires_at: string }>('GET', `/v1/documents/${docId}/url`),
  loginUrl: (provider?: string) => `/auth/login?next=${encodeURIComponent(window.location.href)}${provider ? `&provider=${encodeURIComponent(provider)}` : ''}`,
  loginProviders: () => call<{ providers: { id: string; label: string }[] }>('GET', '/auth/providers'),
  // admin + audit: bff proxies to authz (docs/openapi/authz.yaml 管理 API)
  admin: {
    get: <T>(path: string) => call<T>('GET', path),
    send: <T>(method: string, path: string, body: unknown, headers?: Record<string, string>) => call<T>(method, path, body, headers),
    // header values must be Latin-1: the reason is percent-encoded and the server decodes it
    del: (path: string, reason: string) => call<void>('DELETE', path, undefined, { 'X-Change-Reason': encodeURIComponent(reason) }),
    exportOntology: async () => {
      const r = await fetch('/v1/admin/ontology/export', { credentials: 'same-origin' })
      if (!r.ok) throw new ApiError((await r.json().catch(() => ({ status: r.status }))) as Problem)
      return r.text()
    },
    importOntology: async (yaml: string, reason: string) => {
      const r = await fetch('/v1/admin/ontology/import', {
        method: 'PUT',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/yaml', 'X-Change-Reason': encodeURIComponent(reason) },
        body: yaml,
      })
      const data = await r.json().catch(() => ({ status: r.status }))
      if (!r.ok) throw new ApiError(data as Problem)
      return data as { imported: number }
    },
  },
}

export type Page<T> = { items: T[]; next_cursor: string | null }
export type Stamp = {
  created_at: string
  created_by: string
  updated_at: string
  updated_by: string
  row_version: number
}
export type Role = Stamp & {
  id: string
  tenant_id: string
  description: string | null
}
export type Permission = { tool: string; action: 'read' | 'write' }
export type Subject = Stamp & {
  id: string
  tenant_id: string
  display_name: string | null
  dept_ids: string[]
  disabled: boolean
  roles: string[]
}
export type DocumentACL = Stamp & {
  doc_id: string
  tenant_id: string
  s3_key: string
  title: string | null
  allow_depts: string[]
  allow_users: string[]
  classification: Classification
}
export type Classification = 'public' | 'internal' | 'confidential' | 'restricted'
// one stored evaluation run (scripts/eval.py --publish); results only on GET /v1/admin/evals/{id}
export type EvalCase = {
  id: string
  question: string
  expected?: string
  answer?: string
  score?: number
  threshold?: number
  passed?: boolean
  explanation?: string
  issues?: string[]
  scores?: number[]
  tools?: string[]
  cited_titles?: string[]
  expected_titles?: string[]
  expected_hit?: number
  expected_total?: number
  total_ms?: number
  error?: string | null
  ranks?: Record<string, number | null>
  docs?: string[]
  'R@10'?: number
}
export type EvalRun = {
  id: string
  suite: string
  kind: 'answer' | 'retrieval'
  ran_at: string
  baseline: boolean
  status: 'queued' | 'running' | 'done' | 'failed'
  error?: string
  params: { repeat?: number; agent?: string }
  requested_by: string
  meta: {
    agent?: string
    agent_version?: number
    judge?: string
    repeat?: number
    run_as?: string
    guard?: { result: string; from_version: number; prev_score?: number; score?: number }
  }
  summary: Record<string, number | null>
  results?: EvalCase[]
  created_by: string
}

// agents: the agents this suite is for (empty = any); allow_roles: who sees and runs it (empty = everyone on the page)
// one person's time-limited permission to use a risk: critical tool (P52)
export interface ToolGrant {
  id: string
  subject_id: string
  tool: string
  reason: string
  granted_by: string
  expires_at: string
  revoked_at: string | null
  created_at: string
}
// a set of instructions an agent loads only when a request calls for it (P47)
export interface Skill {
  id: string
  description: string
  body: string
  enabled: boolean
  agents: string[] // empty = every agent
  allow_roles: string[] // empty = everyone who can use the agent
  tools: string[] // tools the instructions call; each is in the catalog
  updated_at: string
  updated_by: string
  // what saving lets through (P51): agents lacking a declared tool, catalog tools the text names
  // without declaring them, words that nearly spell a tool name
  issues?: { missing?: Record<string, string[]>; undeclared?: string[]; typos?: Record<string, string> }
}
export type EvalSuite = { name: string; cases: number; updated_at: string; description: string; agents: string[]; allow_roles: string[] }
export type EvalList = { items: EvalRun[]; next_cursor: string | null; month_cost_usd: number; budget_usd: number }

export type Concept = Stamp & {
  id: string
  parent_id: string | null
  path: string
  label: string
  synonyms: string[]
  description: string
  kind: 'topic' | 'entity' | 'metric' | 'rule'
  mapping: Record<string, unknown>
  status: 'suggested' | 'certified'
  certified_by: string | null
  certified_at: string | null
  docs: number
}
export type Label = { concept_id: string; source: 'manual' | 'suggested' }
export type MyDocument = {
  doc_id: string
  title: string | null
  s3_key: string
  allow_depts: string[]
  allow_users: string[]
  classification: Classification
  labels: Label[]
  updated_at: string
}
export type APIKey = {
  id: string
  key_id: string
  name: string
  subject_id: string
  owner: string | null
  created_at: string
  created_by: string
  expires_at: string | null
  revoked_at: string | null
  revoked_by: string | null
  calls_30d: number
  last_used_at: string | null
  scopes: string[]
  ip_allow: string[]
}
export type AuditEvent = {
  event_id: string
  occurred_at: string
  actor_id: string
  channel: string
  category: string
  action: string
  outcome: string
  reason_code: string | null
  tool: string | null
  resource_type: string | null
  resource_ids: string[] | null
  service: string
  request_id: string | null
  justification: string | null
  details: Record<string, unknown> | null
}
export type AuditChange = {
  occurred_at: string
  table_name: string
  op: string
  row_pk: Record<string, unknown>
  changed_cols: string[] | null
  actor_id: string
  channel: string
  reason: string | null
  request_id: string
  approval_id: string | null
  old_row: Record<string, unknown> | null
  new_row: Record<string, unknown> | null
}

// ---- SSE over fetch (POST bodies, so EventSource can't be used) ----

export type SseEvent = {
  id?: string
  event: string
  data: Record<string, unknown>
}

export async function* streamMessage(chatId: string, text: string, signal?: AbortSignal): AsyncGenerator<SseEvent> {
  const res = await fetch(`/v1/chats/${chatId}/messages`, {
    method: 'POST',
    credentials: 'same-origin',
    headers: {
      'Content-Type': 'application/json',
      Accept: 'text/event-stream',
    },
    body: JSON.stringify({ text }),
    signal,
  })
  if (!res.ok || !res.body) {
    const p = (await res.json().catch(() => ({ status: res.status }))) as Problem
    throw new ApiError(p)
  }
  const reader = res.body.getReader()
  const dec = new TextDecoder()
  let buf = ''
  let cur: Partial<SseEvent> = {}
  for (;;) {
    const { value, done } = await reader.read()
    if (done) break
    buf += dec.decode(value, { stream: true })
    let nl: number
    while ((nl = buf.indexOf('\n')) >= 0) {
      const line = buf.slice(0, nl)
      buf = buf.slice(nl + 1)
      if (line === '') {
        if (cur.event) yield { id: cur.id, event: cur.event, data: cur.data ?? {} }
        cur = {}
      } else if (line.startsWith('id: ')) cur.id = line.slice(4)
      else if (line.startsWith('event: ')) cur.event = line.slice(7)
      else if (line.startsWith('data: ')) {
        try {
          cur.data = JSON.parse(line.slice(6))
        } catch {
          cur.data = { raw: line.slice(6) }
        }
      }
      // lines starting with ':' are keep-alive comments
    }
  }
}
