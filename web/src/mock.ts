// Dev-only API mock for screenshots and UI work without the compose stack:
//   VITE_MOCK=1 npm run dev
// Patches window.fetch for /v1/* and /auth/* with fixtures; the chat endpoint
// streams the same SSE events the bff emits.
const me = { sub: 'f69d28a6-f9fc-435d-bf0e-51f6b050fa04', username: 'alice', tenant: 't1', provider: 'keycloak' }
const agents = [
  { id: 'ops_assistant', description: '訂單與營運資料助理', tools: ['query_orders', 'refund_order', 'search_terms', 'run_metric'] },
  { id: 'doc_assistant', description: '內部文件助理', tools: ['search_docs', 'search_terms'] },
]
const chats = [
  { chat_id: 'c1', agent_id: 'ops_assistant', title: '各狀態訂單統計', updated_at: '2026-11-30T06:00:00Z' },
  { chat_id: 'c2', agent_id: 'doc_assistant', title: '出差規定 Q&A', updated_at: '2026-11-30T05:00:00Z' },
  { chat_id: 'c3', agent_id: 'doc_assistant', title: 'HR 密碼被鎖', updated_at: '2026-11-29T05:00:00Z' },
]
const history = {
  c1: [
    { id: 'h1', author: 'user', at: '2026-11-30T06:00:00Z', text: '各狀態的訂單各有幾筆、總金額多少？', tool_calls: null, tool_results: null },
    {
      id: 'h2',
      author: 'ops_assistant',
      at: '2026-11-30T06:00:05Z',
      text: '目前你看得到的訂單狀態分佈如下：\n\n| 狀態 | 筆數 | 總金額 |\n|---|---|---|\n| open | 3 | 12,000 |\n| paid | 11 | 41,000 |\n| refunded | 4 | 10,000 |\n\n數字來自指標 `orders_by_status`，已依你的部門權限過濾。',
      tool_calls: [
        { tool_call_id: 't1', tool: 'search_terms' },
        { tool_call_id: 't2', tool: 'run_metric' },
      ],
      tool_results: [
        { tool_call_id: 't1', tool: 'search_terms', status: 'ok', resource_ids: ['orders_by_status', 'orders_total_by_status'] },
        { tool_call_id: 't2', tool: 'run_metric', status: 'ok', resource_ids: ['orders_by_status'] },
      ],
    },
  ],
  c2: [],
  c3: [],
} as Record<string, unknown[]>
const concepts = [
  ['admin_services', null, '便民與行政', 'topic', 46],
  ['welfare_mutual_aid', 'admin_services', '職委會福利互助', 'topic', 14],
  ['group_insurance', 'admin_services', '團體保險', 'topic', 12],
  ['attendance_leave', null, '出勤與請假', 'topic', 30],
  ['business_trip', 'attendance_leave', '出差與外調', 'topic', 12],
  ['leave', 'attendance_leave', '請假', 'topic', 2],
  ['orders', null, '訂單', 'entity', 0],
  ['orders_by_status', 'orders', '各狀態訂單數與金額', 'metric', 0],
  ['doc_type', null, '文件類型', 'topic', 224],
  ['form', 'doc_type', '表單與申請書', 'topic', 61],
  ['policy', 'doc_type', '規章辦法與公告', 'topic', 153],
].map(([id, parent, label, kind, docs]) => ({
  id,
  parent_id: parent,
  path: parent ? `${parent}.${id}` : id,
  label,
  synonyms: id === 'leave' ? ['休假', '特休', '年假'] : [],
  description: '',
  kind,
  mapping:
    kind === 'metric' ? { sql: 'SELECT status, count(*) AS orders, sum(amount)::float8 AS amount FROM business.orders GROUP BY status ORDER BY status' } : {},
  status: id === 'leave' ? 'suggested' : 'certified',
  certified_by: 'user:admin',
  certified_at: '2026-11-30T05:00:00Z',
  docs,
  created_at: '2026-11-30T05:00:00Z',
  created_by: 'user:admin',
  updated_at: '2026-11-30T05:00:00Z',
  updated_by: 'user:admin',
  row_version: 1,
}))
const docs = [
  ['出差辦法：04出差與返鄉補助之高鐵路段.pdf', ['business_trip', 'attendance_leave', 'policy'], []],
  ['B‧申　請：01.結婚.pdf', ['welfare_mutual_aid', 'admin_services', 'policy'], ['form']],
  ['00到職人員［全體同仁］應繳基本文件_勞動契約(一般人員)114.09版.pdf', ['form'], ['group_insurance', 'business_trip']],
  ['集團版人力資源管理系統-使用手冊(通用版).pdf', [], ['admin_services']],
].map(([name, manual, suggested], i) => ({
  doc_id: `d${i}`,
  title: name,
  s3_key: `t1/dept/company/${name}`,
  allow_depts: ['company'],
  allow_users: [],
  labels: [
    ...(manual as string[]).map((c) => ({ concept_id: c, source: 'manual' })),
    ...(suggested as string[]).map((c) => ({ concept_id: c, source: 'suggested' })),
  ],
  updated_at: '2026-11-30T06:0' + i + ':00Z',
}))
const roles = ['sales_rep', 'hr_viewer', 'platform_admin', 'auditor'].map((id) => ({
  id,
  tenant_id: 't1',
  description: { sales_rep: 'Sales representative', hr_viewer: 'HR read-only', platform_admin: 'Platform admin', auditor: 'Audit read access' }[id],
  created_at: '',
  created_by: '',
  updated_at: '2026-11-30T05:00:00Z',
  updated_by: 'user:admin',
  row_version: 1,
}))
const subjects = [
  { id: me.sub, display_name: 'alice', dept_ids: ['sales', 'company'], roles: ['sales_rep'], disabled: false },
  { id: '57648ee6-15cf-481f-b654-84cfcaf0b22d', display_name: 'bob', dept_ids: ['hr', 'company'], roles: ['hr_viewer'], disabled: false },
  { id: '02f78a64-5e80-4190-b75b-3ff9fdf3f49b', display_name: 'admin', dept_ids: ['it', 'company'], roles: ['platform_admin', 'auditor'], disabled: false },
].map((s) => ({ ...s, tenant_id: 't1', created_at: '', created_by: '', updated_at: '2026-11-30T05:00:00Z', updated_by: 'user:admin', row_version: 1 }))
const events = [
  {
    event_id: 'e1',
    occurred_at: '2026-11-30T06:30:00Z',
    actor_id: 'user:' + me.sub,
    channel: 'agent',
    category: 'access',
    action: 'tool.invoke',
    outcome: 'success',
    reason_code: null,
    tool: 'run_metric',
    resource_type: 'metric',
    resource_ids: ['orders_by_status'],
    service: 'gateway',
    request_id: 'r1',
    justification: null,
    details: {},
  },
  {
    event_id: 'e2',
    occurred_at: '2026-11-30T06:20:00Z',
    actor_id: 'user:02f78a64',
    channel: 'admin',
    category: 'change',
    action: 'concept.certify',
    outcome: 'success',
    reason_code: null,
    tool: null,
    resource_type: 'concept',
    resource_ids: ['leave'],
    service: 'authz',
    request_id: 'r2',
    justification: 'ONT-1 初始分類',
    details: {},
  },
  {
    event_id: 'e3',
    occurred_at: '2026-11-30T06:10:00Z',
    actor_id: 'user:57648ee6',
    channel: 'agent',
    category: 'access',
    action: 'tool.invoke',
    outcome: 'denied',
    reason_code: 'authz.permission_denied',
    tool: 'query_orders',
    resource_type: 'order',
    resource_ids: null,
    service: 'gateway',
    request_id: 'r3',
    justification: null,
    details: {},
  },
]

const json = (data: unknown, status = 200) => new Response(JSON.stringify(data), { status, headers: { 'Content-Type': 'application/json' } })
function sse(lines: string[]) {
  const enc = new TextEncoder()
  let i = 0
  const stream = new ReadableStream({
    pull(ctrl) {
      if (i >= lines.length) return ctrl.close()
      return new Promise<void>((res) => {
        setTimeout(() => {
          ctrl.enqueue(enc.encode(lines[i++] + '\n\n'))
          res()
        }, 350)
      })
    },
  })
  return new Response(stream, { headers: { 'Content-Type': 'text/event-stream' } })
}
const ev = (event: string, data: unknown, id: number) => `id: ${id}\nevent: ${event}\ndata: ${JSON.stringify(data)}`

const real = window.fetch.bind(window)
window.fetch = async (input, init) => {
  const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url
  const path = url.replace(/^https?:\/\/[^/]+/, '')
  const method = init?.method ?? 'GET'
  await new Promise((r) => setTimeout(r, 60))
  if (path === '/v1/me') return json(me)
  if (path === '/v1/agents') return json({ agents })
  if (path === '/v1/tools')
    return json({
      tools: [
        {
          name: 'search_docs',
          description: '搜尋公司內部文件',
          action: 'read',
          risk: 'low',
          versions: [{ id: 'v1' }, { id: 'v2', description: '關鍵字搜尋' }],
        },
        { name: 'search_terms', description: '查詢主題分類與指標', action: 'read', risk: 'low' },
        { name: 'refund_order', description: '退款', action: 'write', risk: 'high' },
      ],
    })
  if (path === '/v1/admin/tools')
    return json({
      agents: {
        doc_assistant: [
          { tool: 'search_docs', version: '' },
          { tool: 'search_terms', version: '' },
        ],
        mcp: [{ tool: 'search_docs', version: 'v2' }],
      },
      roles: { search_docs: ['sales_rep', 'hr_viewer'], search_terms: ['sales_rep'], refund_order: ['sales_rep'] },
    })
  if (path === '/v1/admin/models') return json({ models: ['agent-default', 'agent-fast'] })
  if (path === '/v1/admin/agents/try') return json({ answer: '（示範回答）', tools: [], citations: [], ms: 1200, instruction_echo: false })
  if (path === '/v1/admin/agents/draft') return json({ reply: '這個 agent 主要給誰用？', draft: null })
  if (path === '/v1/admin/agents')
    return json({
      agents: [
        {
          id: 'doc_assistant',
          description: '內部文件助理',
          instruction: '你是公司內部文件助理。',
          model: '',
          max_turns: 0,
          enabled: true,
          version: 2,
          updated_at: new Date().toISOString(),
          updated_by: 'user:admin',
          allow_roles: [],
        },
      ],
    })
  if (path.endsWith('/versions')) return json({ versions: [] })
  if (path.startsWith('/v1/admin/agents/')) return json({ agent_id: 'x', tools: [] })
  if (path === '/v1/chats' && method === 'GET') return json({ chats })
  if (path === '/v1/chats' && method === 'POST') return json({ chat_id: 'c2', agent_id: 'doc_assistant' })
  const chat = path.match(/^\/v1\/chats\/([^/]+)$/)
  if (chat && method === 'GET')
    return json({
      chat_id: chat[1],
      agent_id: chats.find((c) => c.chat_id === chat[1])?.agent_id ?? 'doc_assistant',
      title: chats.find((c) => c.chat_id === chat[1])?.title ?? '',
      messages: history[chat[1]] ?? [],
    })
  if (chat) return json({ chat_id: chat[1], title: '' })
  if (/^\/v1\/chats\/[^/]+\/messages$/.test(path)) {
    const text = JSON.parse(String(init?.body ?? '{}')).text as string
    const refund = /退款/.test(text)
    return sse([
      ev('message.start', { message_id: 'm1', trace_id: 'abcdef1234567890' }, 1),
      ev('tool.call', { tool: refund ? 'query_orders' : 'search_docs', tool_call_id: 'x1', summary: '' }, 2),
      ev(
        'tool.result',
        { tool: refund ? 'query_orders' : 'search_docs', tool_call_id: 'x1', status: 'ok', resource_ids: ['dbc37ded', 'c2030b75'], truncated: false },
        3,
      ),
      ...(refund
        ? []
        : [
            ev('citation', { doc_id: 'dbc37ded', seq: 0, title: 'sales-travel-policy.pdf' }, 4),
            ev('citation', { doc_id: 'c2030b75', seq: 0, title: '出差辦法：04出差與返鄉補助之高鐵路段.pdf' }, 5),
          ]),
      ...(refund
        ? [
            ev(
              'confirmation.required',
              {
                nonce: 'n'.repeat(64),
                approval_id: 'a1',
                tool: 'refund_order',
                args: { order_id: '3f2a1c4e-0000-0000-0000-00000000009c', amount: 1000, reason: '客戶要求' },
                summary: '執行 refund_order：order_id=3f2a…9c, amount=1000',
                expires_at: new Date(Date.now() + 300e3).toISOString(),
              },
              6,
            ),
          ]
        : [
            ev(
              'message.delta',
              {
                message_id: 'm1',
                text: '根據《業務部出差報支規定（2026 版）》，計程車**單趟超過 500 元**需要附上事由。\n\n- 高鐵：標準車廂，經理級以上可報支商務車廂\n- 住宿：國內每晚上限 3,000 元',
              },
              6,
            ),
          ]),
      ev('message.done', { finish_reason: 'stop', message_id: 'm1', usage: { input_tokens: 1586, output_tokens: 178 } }, 7),
    ])
  }
  if (/\/confirm$/.test(path)) return json({ status: 'ok', result: { refunded: 1000 }, resource_ids: ['3f2a1c4e'] })
  if (path === '/v1/me/api-keys' && method === 'GET')
    return json({
      items: [
        {
          id: 'k1',
          key_id: '3f9a1c2b4d',
          name: 'Claude Code on my laptop',
          subject_id: me.sub,
          owner: 'alice',
          created_at: '2026-11-30T05:00:00Z',
          created_by: 'user:' + me.sub,
          expires_at: '2027-02-28T05:00:00Z',
          revoked_at: null,
          revoked_by: null,
          calls_30d: 128,
          last_used_at: '2026-12-01T01:12:00Z',
          scopes: ['search_docs', 'search_terms'],
          ip_allow: ['203.0.113.0/24'],
        },
      ],
    })
  if (path === '/v1/me/api-keys' && method === 'POST')
    return json({ id: 'k2', key_id: 'a1b2c3d4e5', name: JSON.parse(String(init?.body)).name, expires_at: null, key: 'ak_a1b2c3d4e5_' + 'x'.repeat(43) }, 201)
  if (path.startsWith('/v1/me/api-keys/')) return new Response(null, { status: 204 })
  if (path === '/auth/providers') return json({ providers: [] })
  if (path.startsWith('/v1/admin/traces')) return json({ items: [] })
  if (path.startsWith('/v1/admin/eval-suites')) return json({ items: [], next_cursor: null })
  if (path.startsWith('/v1/admin/skills')) return json({ items: [], next_cursor: null })
  if (path.startsWith('/v1/admin/tool-grants')) return json({ items: [], next_cursor: null })
  if (path.startsWith('/v1/admin/evals')) return json({ items: [], next_cursor: null, month_cost_usd: 0, budget_usd: 0 })
  if (path.startsWith('/v1/admin/api-keys'))
    return json({
      items: [
        {
          id: 'k1',
          key_id: '3f9a1c2b4d',
          name: 'Claude Code on my laptop',
          subject_id: me.sub,
          owner: 'alice',
          created_at: '2026-11-30T05:00:00Z',
          created_by: 'user:' + me.sub,
          expires_at: null,
          revoked_at: null,
          revoked_by: null,
          calls_30d: 128,
          last_used_at: '2026-12-01T01:12:00Z',
          scopes: [],
          ip_allow: [],
        },
      ],
    })
  if (path === '/v1/concepts') return json({ items: concepts.filter((c) => c.status === 'certified') })
  if (path === '/v1/me/documents') return json({ items: docs })
  if (/^\/v1\/me\/documents\/.+\/labels$/.test(path)) return json({ doc_id: 'x', concept_ids: [] })
  if (path.startsWith('/v1/admin/roles')) return json({ items: roles, next_cursor: null })
  if (path.startsWith('/v1/admin/subjects')) return json({ items: subjects, next_cursor: null })
  if (path.startsWith('/v1/admin/documents'))
    return json({
      items: docs.map((d) => ({ ...d, tenant_id: 't1', created_at: '', created_by: '', updated_by: 'service:ingest', row_version: 1 })),
      next_cursor: null,
    })
  if (path.startsWith('/v1/admin/concepts')) return json({ items: concepts })
  if (path.startsWith('/v1/audit/events')) return json({ items: events, next_cursor: null })
  if (path.startsWith('/v1/audit/changes')) return json({ items: [], next_cursor: null })
  if (path.startsWith('/v1/documents/')) return json({ doc_id: 'x', title: 'x', url: 'about:blank', expires_at: '' })
  return real(input, init)
}
export {}
