import { Fragment, useEffect, useState } from 'react'
import { Alert, Badge as MBadge, Button, Code, Group, Modal, Paper, Pill, SegmentedControl, Stack, Table, Tabs, Text, TextInput, Title } from '@mantine/core'
import { Compass, FileText, KeyRound, ScrollText, Shield, Users, type LucideIcon } from 'lucide-react'
import {
  api,
  ApiError,
  type APIKey,
  type AuditChange,
  type AuditEvent,
  type Concept,
  type DocumentACL,
  type Page,
  type Permission,
  type Role,
  type Subject,
} from './api'
import { Badge, classification, dialog } from './ui'

// Admin console: roles / subjects / document ACL / concepts / audit. Every
// write goes through dialog.form({withReason}) so the audit reason is never
// optional, and sends If-Match so a stale page cannot overwrite someone
// else's change. Pickers are checkbox lists built from data the page already
// has (roles, subjects, agents' tools); free text stays possible.

type Tab = 'roles' | 'subjects' | 'documents' | 'concepts' | 'keys' | 'audit'
const tabs: [Tab, string, LucideIcon][] = [
  ['roles', '角色', Shield],
  ['subjects', '使用者', Users],
  ['documents', '文件 ACL', FileText],
  ['concepts', '概念', Compass],
  ['keys', 'API 金鑰', KeyRound],
  ['audit', '稽核', ScrollText],
]

const errText = (e: unknown) => (e instanceof ApiError ? `${e.problem.reason_code ?? e.problem.status}: ${e.problem.detail ?? ''}` : String(e))
const csv = (s: string) =>
  s
    .split(/[,\s]+/)
    .map((x) => x.trim())
    .filter(Boolean)
const when = (s: string) => new Date(s).toLocaleString(undefined, { dateStyle: 'short', timeStyle: 'short' })
const short = (s: string, n = 18) => (s.length > n ? s.slice(0, n) + '…' : s)
const uniq = (xs: string[]) => [...new Set(xs)].sort()
const Mono = ({ children }: { children: string }) => (
  <Text size="xs" ff="monospace" c="dimmed" span>
    {children}
  </Text>
)
const Link = ({ onClick, children }: { onClick: () => void; children: React.ReactNode }) => (
  <Button variant="subtle" size="compact-sm" onClick={onClick} px={4}>
    {children}
  </Button>
)

type Options = { roles: Role[]; subjects: Subject[]; tools: string[]; depts: string[] }
async function loadOptions(): Promise<Options> {
  const [roles, subjects, agents, docs] = await Promise.all([
    api.admin.get<Page<Role>>('/v1/admin/roles?limit=500'),
    api.admin.get<Page<Subject>>('/v1/admin/subjects?limit=500'),
    api.agents(),
    api.admin.get<Page<DocumentACL>>('/v1/admin/documents?limit=500'),
  ])
  return {
    roles: roles.items,
    subjects: subjects.items,
    tools: uniq(agents.agents.flatMap((a) => a.tools)),
    depts: uniq([...subjects.items.flatMap((s) => s.dept_ids), ...docs.items.flatMap((d) => d.allow_depts)]),
  }
}

export default function Admin() {
  const [tab, setTab] = useState<Tab>('roles')
  const [error, setError] = useState<string | null>(null)
  const [opts, setOpts] = useState<Options>({ roles: [], subjects: [], tools: [], depts: [] })
  const guard = async (f: () => Promise<void>) => {
    setError(null)
    try {
      await f()
    } catch (e) {
      setError(errText(e))
    }
  }
  const refreshOptions = () => guard(async () => setOpts(await loadOptions()))
  useEffect(() => void refreshOptions(), [])
  const ctx = { guard, opts, refreshOptions }
  return (
    <Stack className="page" p="lg" gap="md">
      <Group justify="space-between" wrap="wrap">
        <Title order={2}>管理後台</Title>
        <Tabs value={tab} onChange={(v) => setTab(v as Tab)} variant="pills" radius="xl">
          <Tabs.List>
            {tabs.map(([t, label, Icon]) => (
              <Tabs.Tab key={t} value={t} leftSection={<Icon size={15} />}>
                {label}
              </Tabs.Tab>
            ))}
          </Tabs.List>
        </Tabs>
      </Group>
      {error && (
        <Alert color="red" withCloseButton onClose={() => setError(null)}>
          {error}
        </Alert>
      )}
      {tab === 'roles' && <Roles {...ctx} />}
      {tab === 'subjects' && <Subjects {...ctx} />}
      {tab === 'documents' && <Documents {...ctx} />}
      {tab === 'concepts' && <Concepts guard={guard} opts={opts} />}
      {tab === 'keys' && <APIKeys guard={guard} />}
      {tab === 'audit' && <Audit guard={guard} />}
    </Stack>
  )
}

type Guard = (f: () => Promise<void>) => Promise<void>
type Ctx = { guard: Guard; opts: Options; refreshOptions: () => Promise<void> }

function Roles({ guard, opts, refreshOptions }: Ctx) {
  const [roles, setRoles] = useState<Role[]>([])
  const [sel, setSel] = useState<Role | null>(null)
  const [perms, setPerms] = useState<Permission[]>([])
  const [permVersion, setPermVersion] = useState(0)
  const load = () => guard(async () => setRoles((await api.admin.get<Page<Role>>('/v1/admin/roles?limit=500')).items))
  useEffect(() => void load(), [])
  const open = (r: Role) =>
    guard(async () => {
      const p = await api.admin.get<{ permissions: Permission[]; row_version: number }>(`/v1/admin/roles/${r.id}/permissions`)
      setSel(r)
      setPerms(p.permissions)
      setPermVersion(p.row_version)
    })
  const create = () =>
    guard(async () => {
      const v = await dialog.form({
        title: '新增角色',
        withReason: true,
        confirmText: '建立',
        fields: [
          { name: 'id', label: '角色 id', placeholder: 'sales_lead', required: true, pattern: /^[a-z0-9_]{1,64}$/, hint: '小寫英數與底線，最多 64 字' },
          { name: 'description', label: '說明', placeholder: '業務主管' },
        ],
      })
      if (!v) return
      await api.admin.send('POST', '/v1/admin/roles', v)
      await load()
      await refreshOptions()
    })
  const editPerms = () =>
    guard(async () => {
      if (!sel) return
      const v = await dialog.form({
        title: `${sel.id} 的工具授權`,
        body: 'read = 可查詢；write = 可異動（高風險工具仍需使用者逐次確認）。',
        withReason: true,
        confirmText: '儲存',
        fields: [
          {
            name: 'perms',
            label: '授權',
            defaultValue: perms.map((p) => `${p.tool}:${p.action}`).join(', '),
            options: opts.tools.flatMap((t) => [
              { value: `${t}:read`, label: t, hint: 'read' },
              { value: `${t}:write`, label: t, hint: 'write' },
            ]),
            allowOther: true,
            hint: '清單來自各 agent 宣告的工具；其他工具可手動輸入 tool:action',
          },
        ],
      })
      if (!v) return
      const permissions = csv(v.perms).map((line) => {
        const [tool, action] = line.split(':')
        return { tool, action }
      })
      await api.admin.send('PUT', `/v1/admin/roles/${sel.id}/permissions`, { permissions, reason: v.reason }, { 'If-Match': `"${permVersion}"` })
      await open(sel)
      await load()
    })
  const remove = () =>
    guard(async () => {
      if (!sel) return
      const v = await dialog.form({
        title: `刪除角色 ${sel.id}`,
        body: '所有使用者的指派與工具授權會一併移除；舊值由稽核保留。',
        danger: true,
        withReason: true,
        fields: [],
      })
      if (!v) return
      await api.admin.del(`/v1/admin/roles/${sel.id}`, v.reason)
      setSel(null)
      await load()
      await refreshOptions()
    })
  const holders = sel ? opts.subjects.filter((s) => s.roles.includes(sel.id)) : []
  // the detail card closes while a form dialog runs, then reopens on the refreshed row
  const closeThen = async (f: () => Promise<void>) => {
    const keep = sel
    setSel(null)
    await f()
    if (keep) setSel((cur) => cur ?? roles.find((r) => r.id === keep.id) ?? null)
  }
  return (
    <>
      <Paper p="md">
        <Group mb="sm">
          <Text fw={600}>角色</Text>
          <MBadge color="gray">{roles.length}</MBadge>
          <span style={{ flex: 1 }} />
          <Button size="xs" onClick={create}>
            ＋ 新增角色
          </Button>
        </Group>
        <Table highlightOnHover>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>id</Table.Th>
              <Table.Th>說明</Table.Th>
              <Table.Th w={70}>成員</Table.Th>
              <Table.Th>更新</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {roles.map((r) => (
              <Table.Tr
                key={r.id}
                bg={sel?.id === r.id ? 'var(--mantine-color-default-hover)' : undefined}
                onClick={() => open(r)}
                style={{ cursor: 'pointer' }}
              >
                <Table.Td ff="monospace" fz="sm">
                  {r.id}
                </Table.Td>
                <Table.Td>{r.description}</Table.Td>
                <Table.Td>{opts.subjects.filter((s) => s.roles.includes(r.id)).length}</Table.Td>
                <Table.Td title={r.updated_by}>{when(r.updated_at)}</Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Paper>
      <Modal opened={!!sel} onClose={() => setSel(null)} title={sel?.id} size="md">
        {sel && (
          <Stack gap="sm">
            <div>
              {sel.description && (
                <Text size="sm" c="dimmed">
                  {sel.description}
                </Text>
              )}
            </div>
            <div>
              <Text size="xs" c="dimmed" mb={4}>
                工具授權
              </Text>
              <Group gap={6}>
                {perms.length === 0 && (
                  <Text size="sm" c="dimmed">
                    尚未授權任何工具
                  </Text>
                )}
                {perms.map((p) => (
                  <MBadge key={p.tool + p.action} color={p.action === 'write' ? 'orange' : 'gray'}>
                    {p.tool} · {p.action}
                  </MBadge>
                ))}
              </Group>
            </div>
            <div>
              <Text size="xs" c="dimmed" mb={4}>
                持有者
              </Text>
              <Group gap={6}>
                {holders.length === 0 && (
                  <Text size="sm" c="dimmed">
                    沒有使用者持有
                  </Text>
                )}
                {holders.map((s) => (
                  <Pill key={s.id} title={s.id}>
                    {s.display_name || short(s.id, 10)}
                  </Pill>
                ))}
              </Group>
            </div>
            <Group justify="space-between" pt="xs">
              <Button variant="subtle" color="red" size="xs" onClick={() => void closeThen(remove)}>
                刪除角色
              </Button>
              <Button size="xs" onClick={() => void closeThen(editPerms)}>
                編輯授權
              </Button>
            </Group>
          </Stack>
        )}
      </Modal>
    </>
  )
}

function Subjects({ guard, opts, refreshOptions }: Ctx) {
  const [q, setQ] = useState('')
  const [items, setItems] = useState<Subject[]>([])
  const load = () => guard(async () => setItems((await api.admin.get<Page<Subject>>(`/v1/admin/subjects?limit=200&q=${encodeURIComponent(q)}`)).items))
  useEffect(() => void load(), [q])
  const after = async () => {
    await load()
    await refreshOptions()
  }
  const toggle = (s: Subject) =>
    guard(async () => {
      const v = await dialog.form({
        title: s.disabled ? '恢復使用者' : '停權使用者',
        body: (
          <>
            <Mono>{s.id}</Mono>
            <p>{s.disabled ? '恢復後下一次授權立即生效。' : '停權立即生效：下一次授權與資料列存取都會被拒絕。'}</p>
          </>
        ),
        danger: !s.disabled,
        confirmText: s.disabled ? '恢復' : '停權',
        withReason: true,
        fields: [],
      })
      if (!v) return
      await api.admin.send('PATCH', `/v1/admin/subjects/${s.id}`, { disabled: !s.disabled, reason: v.reason })
      await after()
    })
  const editRoles = (s: Subject) =>
    guard(async () => {
      const v = await dialog.form({
        title: '指派角色',
        body: <Mono>{`${s.display_name ? `${s.display_name} · ` : ''}${s.id}`}</Mono>,
        withReason: true,
        confirmText: '儲存',
        fields: [
          {
            name: 'list',
            label: '角色',
            defaultValue: s.roles.join(', '),
            options: opts.roles.map((r) => ({ value: r.id, hint: r.description ?? undefined })),
            hint: '整組取代；下一次授權立即生效',
          },
        ],
      })
      if (!v) return
      await api.admin.send('PUT', `/v1/admin/subjects/${s.id}/roles`, { role_ids: csv(v.list), reason: v.reason })
      await after()
    })
  const editDepts = (s: Subject) =>
    guard(async () => {
      const v = await dialog.form({
        title: '設定部門',
        body: <Mono>{s.id}</Mono>,
        withReason: true,
        confirmText: '儲存',
        fields: [
          {
            name: 'list',
            label: '部門',
            defaultValue: s.dept_ids.join(', '),
            options: opts.depts.map((d) => ({ value: d })),
            allowOther: true,
            hint: '若 IdP 是部門的真實來源，下次同步會覆蓋此處的修改',
          },
        ],
      })
      if (!v) return
      await api.admin.send('PATCH', `/v1/admin/subjects/${s.id}`, { dept_ids: csv(v.list), reason: v.reason })
      await after()
    })
  return (
    <Paper p="md">
      <Group mb="sm">
        <Text fw={600}>使用者</Text>
        <MBadge color="gray">{items.length}</MBadge>
        <span style={{ flex: 1 }} />
        <TextInput size="sm" placeholder="搜尋 id 前綴" value={q} onChange={(e) => setQ(e.currentTarget.value)} />
      </Group>
      <Table highlightOnHover verticalSpacing="sm">
        <Table.Thead>
          <Table.Tr>
            <Table.Th>使用者</Table.Th>
            <Table.Th>部門</Table.Th>
            <Table.Th>角色</Table.Th>
            <Table.Th w={90} style={{ whiteSpace: 'nowrap' }}>
              狀態
            </Table.Th>
            <Table.Th></Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {items.map((s) => (
            <Table.Tr key={s.id} c={s.disabled ? 'dimmed' : undefined}>
              <Table.Td title={s.id}>
                <div>{s.display_name || '—'}</div>
                <Mono>{short(s.id, 14)}</Mono>
              </Table.Td>
              <Table.Td>
                <Link onClick={() => editDepts(s)}>{s.dept_ids.join(', ') || '— 設定'}</Link>
              </Table.Td>
              <Table.Td>
                <Link onClick={() => editRoles(s)}>{s.roles.join(', ') || '— 指派'}</Link>
              </Table.Td>
              <Table.Td>{s.disabled ? <Badge tone="bad">停權</Badge> : <Badge tone="ok">啟用</Badge>}</Table.Td>
              <Table.Td ta="right">
                <Button size="compact-xs" variant="default" onClick={() => toggle(s)}>
                  {s.disabled ? '恢復' : '停權'}
                </Button>
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </Paper>
  )
}

function Documents({ guard, opts }: Ctx) {
  const [prefix, setPrefix] = useState('')
  const [items, setItems] = useState<DocumentACL[]>([])
  const load = () =>
    guard(async () => setItems((await api.admin.get<Page<DocumentACL>>(`/v1/admin/documents?limit=200&prefix=${encodeURIComponent(prefix)}`)).items))
  useEffect(() => void load(), [prefix])
  const classify = (d: DocumentACL) =>
    guard(async () => {
      const v = await dialog.form({
        title: '文件分級',
        body: (
          <>
            <div>{d.title || d.s3_key}</div>
            <Mono>{d.s3_key}</Mono>
          </>
        ),
        withReason: true,
        confirmText: '儲存',
        fields: [
          {
            name: 'level',
            label: '分級（選一個）',
            defaultValue: d.classification,
            options: Object.entries(classification).map(([value, c]) => ({ value, label: c.label, hint: c.hint })),
            pattern: /^(public|internal|confidential|restricted)$/,
            hint: '限閱文件的內容不會送給模型；下一次檢索立即生效',
          },
        ],
      })
      if (!v) return
      await api.admin.send('PATCH', `/v1/admin/documents/${d.doc_id}`, { classification: v.level, reason: v.reason })
      await load()
    })
  const edit = (d: DocumentACL, field: 'allow_depts' | 'allow_users') =>
    guard(async () => {
      const v = await dialog.form({
        title: field === 'allow_depts' ? '允許的部門' : '允許的使用者',
        body: (
          <>
            <div>{d.title || d.s3_key}</div>
            <Mono>{d.s3_key}</Mono>
          </>
        ),
        withReason: true,
        confirmText: '儲存',
        fields: [
          field === 'allow_depts'
            ? {
                name: 'list',
                label: '部門',
                defaultValue: d.allow_depts.join(', '),
                options: opts.depts.map((x) => ({ value: x })),
                allowOther: true,
                hint: '存檔後檢索與下載立即生效',
              }
            : {
                name: 'list',
                label: '使用者',
                defaultValue: d.allow_users.join(', '),
                options: opts.subjects.map((s) => ({ value: s.id, label: s.display_name || short(s.id, 14), hint: s.dept_ids.join(', ') })),
                allowOther: true,
                hint: '個別授權，與部門授權並存',
              },
        ],
      })
      if (!v) return
      await api.admin.send('PATCH', `/v1/admin/documents/${d.doc_id}`, { [field]: csv(v.list), reason: v.reason })
      await load()
    })
  const nameOf = (id: string) => opts.subjects.find((s) => s.id === id)?.display_name || short(id, 10)
  return (
    <Paper p="md">
      <Group mb="sm">
        <Text fw={600}>文件 ACL</Text>
        <MBadge color="gray">{items.length}</MBadge>
        <span style={{ flex: 1 }} />
        <TextInput size="sm" w={280} placeholder="s3_key 前綴，如 t1/dept/sales/" value={prefix} onChange={(e) => setPrefix(e.currentTarget.value)} />
      </Group>
      <Table highlightOnHover verticalSpacing="sm">
        <Table.Thead>
          <Table.Tr>
            <Table.Th w={70}>文件</Table.Th>
            <Table.Th w={90}>分級</Table.Th>
            <Table.Th>部門</Table.Th>
            <Table.Th>使用者</Table.Th>
            <Table.Th>更新</Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {items.map((d) => (
            <Table.Tr key={d.doc_id}>
              <Table.Td title={d.doc_id}>
                <div>{d.title || '—'}</div>
                <Mono>{d.s3_key}</Mono>
              </Table.Td>
              <Table.Td>
                <Link onClick={() => classify(d)}>
                  <Badge tone={classification[d.classification].tone}>{classification[d.classification].label}</Badge>
                </Link>
              </Table.Td>
              <Table.Td>
                <Link onClick={() => edit(d, 'allow_depts')}>{d.allow_depts.join(', ') || '— 設定'}</Link>
              </Table.Td>
              <Table.Td>
                <Link onClick={() => edit(d, 'allow_users')}>{d.allow_users.map(nameOf).join(', ') || '— 設定'}</Link>
              </Table.Td>
              <Table.Td title={d.updated_by}>{when(d.updated_at)}</Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </Paper>
  )
}

// Ontology: one concept tree per tenant. Machines suggest, admins certify;
// only certified nodes reach users and agents. Re-parenting is not supported
// (delete + recreate), matching the API.
function Concepts({ guard, opts }: { guard: Guard; opts: Options }) {
  // actor ids are user:<sub> / service:<name>; show the person's name when we know it
  const actorName = (a: string | null | undefined) => {
    if (!a) return ''
    const id = a.replace(/^user:/, '')
    return opts.subjects.find((s) => s.id === id)?.display_name || (a.startsWith('user:') ? short(id, 10) : a)
  }
  const [items, setItems] = useState<Concept[]>([])
  const [sel, setSel] = useState<Concept | null>(null)
  const load = () =>
    guard(async () => {
      const r = await api.admin.get<{ items: Concept[] }>('/v1/admin/concepts')
      setItems(r.items)
      setSel((s) => (s ? (r.items.find((c) => c.id === s.id) ?? null) : null))
    })
  useEffect(() => void load(), [])
  const fields = (c?: Concept) => [
    { name: 'label', label: '名稱', defaultValue: c?.label ?? '', required: true, placeholder: '請假' },
    { name: 'synonyms', label: '同義詞', defaultValue: c?.synonyms.join(', ') ?? '', placeholder: '休假, leave', hint: '逗號分隔；檢索與模型分類都會比對' },
    { name: 'description', label: '說明', defaultValue: c?.description ?? '', multiline: true, placeholder: '年假、病假、特休等規範' },
    {
      name: 'kind',
      label: '類型',
      defaultValue: c?.kind ?? 'topic',
      options: [
        { value: 'topic', label: 'topic', hint: '文件主題' },
        { value: 'entity', label: 'entity', hint: '業務實體（客戶、訂單…）' },
        { value: 'metric', label: 'metric', hint: '指標：一段認證過的 SELECT，Agent 只能選、不能改' },
        { value: 'rule', label: 'rule', hint: '業務規則：「說明」就是規則內容，Agent 查到所屬概念時必須遵守；放在根層則每次都帶' },
      ],
    },
    {
      name: 'sql',
      label: 'SQL（kind = metric 才需要）',
      defaultValue: (c?.mapping?.sql as string | undefined) ?? '',
      multiline: true,
      placeholder: 'SELECT status, count(*) AS orders FROM business.orders WHERE status = :status GROUP BY status',
      hint: '單一 SELECT，不可有 ; 或註解；具名參數寫 :name，Agent 以字串傳入，自行加 cast。以呼叫者身分、唯讀交易、RLS 下執行',
    },
    {
      name: 'contract',
      label: '指標契約（JSON，選填）',
      defaultValue: contractOf(c),
      multiline: true,
      placeholder: '{"params":{"status":{"description":"訂單狀態","values":{"paid":"已付款"},"default":"paid"}},"columns":{"amount":{"unit":"TWD"}},"examples":["已付款訂單總金額"]}',
      hint: 'params：每個 :name 的說明、允許值（值→意義）、預設值；columns：結果欄位的說明與單位；examples：這個指標能回答的問句（search_terms 會比對）',
    },
  ]
  const contractOf = (c?: Concept) => {
    const { sql: _sql, ...rest } = c?.mapping ?? {}
    return Object.keys(rest).length ? JSON.stringify(rest, null, 1) : ''
  }
  const kindOf = (v: string) => (csv(v)[0] as Concept['kind']) || 'topic'
  // a contract that is not JSON throws here and guard() shows it; the server checks the keys
  const mappingOf = (v: Record<string, string>) => (kindOf(v.kind) === 'metric' ? { ...(v.contract?.trim() ? JSON.parse(v.contract) : {}), sql: v.sql } : {})
  const create = (parent?: Concept) =>
    guard(async () => {
      const v = await dialog.form({
        title: parent ? `在「${parent.label}」下新增概念` : '新增根概念',
        withReason: true,
        confirmText: '建立',
        fields: [
          { name: 'id', label: 'id', required: true, pattern: /^[a-z][a-z0-9_]{0,63}$/, placeholder: 'leave', hint: '小寫英數與底線；建立後不可改' },
          ...fields(),
        ],
      })
      if (!v) return
      await api.admin.send('POST', '/v1/admin/concepts', {
        id: v.id,
        parent_id: parent?.id ?? null,
        label: v.label,
        synonyms: csv(v.synonyms),
        description: v.description,
        kind: kindOf(v.kind),
        mapping: mappingOf(v),
        reason: v.reason,
      })
      await load()
    })
  const edit = (c: Concept) =>
    guard(async () => {
      const v = await dialog.form({ title: `編輯 ${c.path}`, withReason: true, confirmText: '儲存', fields: fields(c) })
      if (!v) return
      await api.admin.send(
        'PATCH',
        `/v1/admin/concepts/${c.id}`,
        { label: v.label, synonyms: csv(v.synonyms), description: v.description, kind: kindOf(v.kind), mapping: mappingOf(v), reason: v.reason },
        { 'If-Match': `"${c.row_version}"` },
      )
      await load()
    })
  // a question users asked that this metric answered: accept it as an example, or drop it
  const resolveExample = (c: Concept, q: string, accept: boolean) =>
    guard(async () => {
      const m = c.mapping as { examples?: string[]; suggested_examples?: string[] }
      const mapping = { ...c.mapping, suggested_examples: (m.suggested_examples ?? []).filter((x) => x !== q), ...(accept ? { examples: [...(m.examples ?? []), q] } : {}) }
      await api.admin.send('PATCH', `/v1/admin/concepts/${c.id}`, { mapping, reason: accept ? '採用使用者問句為指標範例' : '忽略建議的問句' }, { 'If-Match': `"${c.row_version}"` })
      await load()
    })
  const certify = (c: Concept) =>
    guard(async () => {
      const on = c.status !== 'certified'
      const v = await dialog.form({
        title: on ? `認證「${c.label}」` : `取消認證「${c.label}」`,
        body: on ? '認證後使用者可用它標記文件，Agent 的 search_terms 也會看到。' : '取消後使用者與 Agent 不再看到；既有標籤保留。',
        withReason: true,
        confirmText: on ? '認證' : '取消認證',
        danger: !on,
        fields: [],
      })
      if (!v) return
      await api.admin.send(
        'PATCH',
        `/v1/admin/concepts/${c.id}`,
        { status: on ? 'certified' : 'suggested', reason: v.reason },
        { 'If-Match': `"${c.row_version}"` },
      )
      await load()
    })
  const remove = (c: Concept) =>
    guard(async () => {
      const kids = items.filter((x) => x.path.startsWith(c.path + '.')).length
      const v = await dialog.form({
        title: `刪除「${c.label}」`,
        body: `子概念 ${kids} 個與所有文件上的這些標籤會一併移除；舊值由稽核保留。`,
        danger: true,
        withReason: true,
        fields: [],
      })
      if (!v) return
      await api.admin.del(`/v1/admin/concepts/${c.id}`, v.reason)
      setSel(null)
      await load()
    })
  const exportYaml = () =>
    guard(async () => {
      const text = await api.admin.exportOntology()
      const a = document.createElement('a')
      a.href = URL.createObjectURL(new Blob([text], { type: 'application/yaml' }))
      a.download = 'ontology.yaml'
      a.click()
      URL.revokeObjectURL(a.href)
    })
  const importYaml = () =>
    guard(async () => {
      const v = await dialog.form({
        title: '匯入 YAML',
        body: '與匯出相同格式（version / concepts[id, parent, label, synonyms, description, kind, status]）。同 id 覆寫，不刪除清單外的概念。',
        withReason: true,
        confirmText: '匯入',
        fields: [
          {
            name: 'yaml',
            label: 'YAML',
            multiline: true,
            required: true,
            placeholder: 'version: 1\nconcepts:\n  - id: hr\n    label: 人資\n    status: certified',
          },
        ],
      })
      if (!v) return
      const r = await api.admin.importOntology(v.yaml, v.reason)
      await load()
      await dialog.confirm('匯入完成', `已匯入 ${r.imported} 個概念。`, { confirmText: '好' })
    })
  const depth = (c: Concept) => c.path.split('.').length - 1
  const closeThen = async (f: () => Promise<void>) => {
    const keep = sel
    setSel(null)
    await f()
    if (keep) setSel((cur) => cur ?? items.find((c) => c.id === keep.id) ?? null)
  }
  return (
    <>
      <Paper p="md">
        <Group mb="sm" gap="xs">
          <Text fw={600}>概念樹</Text>
          <MBadge color="gray">{items.length}</MBadge>
          <MBadge color="teal">{items.filter((c) => c.status === 'certified').length} 已認證</MBadge>
          <span style={{ flex: 1 }} />
          <Button size="xs" variant="default" onClick={importYaml}>
            匯入
          </Button>
          <Button size="xs" variant="default" onClick={exportYaml} disabled={items.length === 0}>
            匯出
          </Button>
          <Button size="xs" onClick={() => create()}>
            ＋ 根概念
          </Button>
        </Group>
        {items.length === 0 && (
          <Text size="sm" c="dimmed" ta="center" py="lg">
            還沒有概念。先建幾個根主題（例如 人資 / 業務 / 財務），認證後使用者就能標記文件。
          </Text>
        )}
        <Table highlightOnHover>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>概念</Table.Th>
              <Table.Th>同義詞</Table.Th>
              <Table.Th w={90} style={{ whiteSpace: 'nowrap' }}>
                狀態
              </Table.Th>
              <Table.Th w={70}>文件</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {items.map((c) => (
              <Table.Tr
                key={c.id}
                bg={sel?.id === c.id ? 'var(--mantine-color-default-hover)' : undefined}
                onClick={() => setSel(c)}
                style={{ cursor: 'pointer' }}
              >
                <Table.Td style={{ paddingLeft: 12 + depth(c) * 18, minWidth: 220 }}>
                  {depth(c) > 0 && (
                    <Text span c="dimmed" mr={4}>
                      └
                    </Text>
                  )}
                  {c.label} <Mono>{c.id}</Mono>
                  {c.kind !== 'topic' && (
                    <MBadge color="blue" size="xs" ml={6}>
                      {c.kind}
                    </MBadge>
                  )}
                </Table.Td>
                <Table.Td>
                  <Text size="xs">{c.synonyms.join('、')}</Text>
                </Table.Td>
                <Table.Td>{c.status === 'certified' ? <Badge tone="ok">已認證</Badge> : <Badge tone="warn">建議中</Badge>}</Table.Td>
                <Table.Td>{c.docs}</Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Paper>
      <Modal opened={!!sel} onClose={() => setSel(null)} title={sel?.label} size="md">
        {sel && (
          <Stack gap="sm">
            <Mono>{sel.path}</Mono>
            <Table withRowBorders={false} verticalSpacing={2} fz="sm">
              <Table.Tbody>
                <Table.Tr>
                  <Table.Th w={88} c="dimmed" fw={500} style={{ whiteSpace: 'nowrap' }}>
                    類型
                  </Table.Th>
                  <Table.Td>{sel.kind}</Table.Td>
                </Table.Tr>
                <Table.Tr>
                  <Table.Th c="dimmed" fw={500}>
                    同義詞
                  </Table.Th>
                  <Table.Td>{sel.synonyms.join('、') || '—'}</Table.Td>
                </Table.Tr>
                <Table.Tr>
                  <Table.Th c="dimmed" fw={500}>
                    說明
                  </Table.Th>
                  <Table.Td>{sel.description || '—'}</Table.Td>
                </Table.Tr>
                <Table.Tr>
                  <Table.Th c="dimmed" fw={500}>
                    狀態
                  </Table.Th>
                  <Table.Td>
                    {sel.status === 'certified'
                      ? `已認證 · ${actorName(sel.certified_by)} · ${sel.certified_at ? when(sel.certified_at) : ''}`
                      : '建議中（使用者與 Agent 看不到）'}
                  </Table.Td>
                </Table.Tr>
                <Table.Tr>
                  <Table.Th c="dimmed" fw={500}>
                    手動標籤
                  </Table.Th>
                  <Table.Td>{sel.docs} 份文件</Table.Td>
                </Table.Tr>
              </Table.Tbody>
            </Table>
            {sel.kind === 'metric' && <Code block>{String(sel.mapping?.sql ?? '')}</Code>}
            {sel.kind === 'metric' && contractOf(sel) && <Code block>{contractOf(sel)}</Code>}
            {((sel.mapping?.suggested_examples as string[] | undefined) ?? []).map((q) => (
              <Group key={q} gap="xs" wrap="nowrap">
                <Text size="sm" style={{ flex: 1 }}>
                  使用者問過：{q}
                </Text>
                <Button variant="light" size="compact-xs" onClick={() => void resolveExample(sel, q, true)}>
                  採用為範例
                </Button>
                <Button variant="subtle" color="gray" size="compact-xs" onClick={() => void resolveExample(sel, q, false)}>
                  忽略
                </Button>
              </Group>
            ))}
            <Group gap="xs" pt="xs" wrap="wrap">
              <Button variant="subtle" color="red" size="xs" onClick={() => void closeThen(() => remove(sel))} mr="auto">
                刪除
              </Button>
              <Button variant="default" size="xs" onClick={() => void closeThen(() => create(sel))}>
                ＋ 子概念
              </Button>
              <Button variant="default" size="xs" onClick={() => void closeThen(() => edit(sel))}>
                編輯
              </Button>
              <Button variant={sel.status === 'certified' ? 'default' : 'filled'} size="xs" onClick={() => void closeThen(() => certify(sel))}>
                {sel.status === 'certified' ? '取消認證' : '認證'}
              </Button>
            </Group>
          </Stack>
        )}
      </Modal>
    </>
  )
}

// Every API key in the tenant with its usage; revoking needs a reason.
function APIKeys({ guard }: { guard: Guard }) {
  const [items, setItems] = useState<APIKey[]>([])
  const load = () => guard(async () => setItems((await api.admin.get<{ items: APIKey[] }>('/v1/admin/api-keys')).items))
  useEffect(() => void load(), [])
  const revoke = (k: APIKey) =>
    guard(async () => {
      const v = await dialog.form({
        title: `撤銷「${k.name}」`,
        body: `${k.owner ?? k.subject_id} 的金鑰 ak_${k.key_id}_…；使用它的程式會立即收到 401。`,
        danger: true,
        withReason: true,
        confirmText: '撤銷',
        fields: [],
      })
      if (!v) return
      await api.admin.del(`/v1/admin/api-keys/${k.id}`, v.reason)
      await load()
    })
  const fmt = (s: string | null) => (s ? when(s) : '—')
  return (
    <Paper p="md">
      <Group mb="sm">
        <Text fw={600}>API 金鑰</Text>
        <MBadge color="gray">{items.filter((k) => !k.revoked_at).length} 有效</MBadge>
        <Text size="sm" c="dimmed">
          使用次數來自稽核事件 apikey.use（30 天）；稽核 tab 以 actor 或 auth_method 可追到每一次呼叫
        </Text>
      </Group>
      <Table highlightOnHover verticalSpacing="sm">
        <Table.Thead>
          <Table.Tr>
            <Table.Th>擁有者</Table.Th>
            <Table.Th>名稱</Table.Th>
            <Table.Th>key_id</Table.Th>
            <Table.Th w={90}>狀態</Table.Th>
            <Table.Th>到期</Table.Th>
            <Table.Th>最近使用</Table.Th>
            <Table.Th ta="right">30 天呼叫</Table.Th>
            <Table.Th></Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {items.map((k) => (
            <Table.Tr key={k.id} c={k.revoked_at ? 'dimmed' : undefined}>
              <Table.Td title={k.subject_id}>{k.owner || short(k.subject_id, 10)}</Table.Td>
              <Table.Td>
                {k.name}
                {k.scopes.length > 0 && (
                  <Text size="xs" c="dimmed">
                    scope: {k.scopes.join(', ')}
                  </Text>
                )}
              </Table.Td>
              <Table.Td ff="monospace" fz="xs">
                {k.key_id}
              </Table.Td>
              <Table.Td>
                {k.revoked_at ? (
                  <Badge tone="muted">已撤銷</Badge>
                ) : k.expires_at && new Date(k.expires_at) < new Date() ? (
                  <Badge tone="warn">已過期</Badge>
                ) : (
                  <Badge tone="ok">有效</Badge>
                )}
              </Table.Td>
              <Table.Td>{k.expires_at ? when(k.expires_at) : '不過期'}</Table.Td>
              <Table.Td>{fmt(k.last_used_at)}</Table.Td>
              <Table.Td ta="right">{k.calls_30d}</Table.Td>
              <Table.Td ta="right">
                {!k.revoked_at && (
                  <Button size="compact-xs" variant="subtle" color="red" onClick={() => revoke(k)}>
                    撤銷
                  </Button>
                )}
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
      {items.length === 0 && (
        <Text size="sm" c="dimmed" ta="center" py="lg">
          沒有任何金鑰
        </Text>
      )}
    </Paper>
  )
}

const iso = (d: Date) => d.toISOString().slice(0, 16)
const outcomeTone = (o: string) => (o === 'success' ? 'ok' : o === 'denied' ? 'bad' : 'warn') as 'ok' | 'bad' | 'warn'

function Audit({ guard }: { guard: Guard }) {
  const [kind, setKind] = useState<'events' | 'changes'>('events')
  const [from, setFrom] = useState(iso(new Date(Date.now() - 24 * 3600e3)))
  const [to, setTo] = useState(iso(new Date(Date.now() + 3600e3)))
  const [filter, setFilter] = useState<Record<string, string>>({})
  const [events, setEvents] = useState<AuditEvent[]>([])
  const [changes, setChanges] = useState<AuditChange[]>([])
  const [cursor, setCursor] = useState<string | null>(null)
  const [open, setOpen] = useState<number | null>(null)

  const query = (more = false) =>
    guard(async () => {
      const p = new URLSearchParams({ from: new Date(from).toISOString(), to: new Date(to).toISOString(), limit: '50' })
      for (const [k, v] of Object.entries(filter)) if (v) p.set(k, v)
      if (more && cursor) p.set('cursor', cursor)
      const r = await api.admin.get<Page<AuditEvent & AuditChange>>(`/v1/audit/${kind}?${p}`)
      if (kind === 'events') setEvents(more ? [...events, ...r.items] : r.items)
      else setChanges(more ? [...changes, ...r.items] : r.items)
      setCursor(r.next_cursor)
      setOpen(null)
    })
  useEffect(() => void query(), [kind])
  const F = (k: string, ph: string) => (
    <TextInput key={k} size="xs" w={150} placeholder={ph} value={filter[k] ?? ''} onChange={(e) => setFilter({ ...filter, [k]: e.currentTarget.value })} />
  )
  const rows = kind === 'events' ? events : changes
  return (
    <Paper p="md">
      <Group mb="sm" gap="xs" wrap="wrap">
        <SegmentedControl
          size="xs"
          radius="xl"
          value={kind}
          onChange={(v) => setKind(v as 'events' | 'changes')}
          data={[
            { value: 'events', label: '事件軌跡' },
            { value: 'changes', label: '資料異動' },
          ]}
        />
        <TextInput size="xs" type="datetime-local" value={from} onChange={(e) => setFrom(e.currentTarget.value)} />
        <Text size="xs" c="dimmed">
          到
        </Text>
        <TextInput size="xs" type="datetime-local" value={to} onChange={(e) => setTo(e.currentTarget.value)} />
        {F('actor_id', 'actor_id（user:…）')}
        {kind === 'events'
          ? [
              F('action', 'action'),
              F('category', 'category'),
              F('outcome', 'outcome'),
              F('tool', 'tool'),
              F('resource_id', 'resource_id'),
              F('request_id', 'request_id'),
            ]
          : [F('table_name', 'table_name'), F('row_pk', 'row_pk JSON'), F('approval_id', 'approval_id'), F('request_id', 'request_id')]}
        <Button size="xs" onClick={() => query()}>
          查詢
        </Button>
      </Group>
      {kind === 'events' ? (
        <Table highlightOnHover fz="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>時間</Table.Th>
              <Table.Th>actor</Table.Th>
              <Table.Th>action</Table.Th>
              <Table.Th>結果</Table.Th>
              <Table.Th>tool</Table.Th>
              <Table.Th>資源</Table.Th>
              <Table.Th>service</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {events.map((e, i) => (
              <Fragment key={e.event_id}>
                <Table.Tr onClick={() => setOpen(open === i ? null : i)} style={{ cursor: 'pointer' }}>
                  <Table.Td style={{ whiteSpace: 'nowrap' }}>{when(e.occurred_at)}</Table.Td>
                  <Table.Td ff="monospace" fz="xs" title={e.actor_id}>
                    {short(e.actor_id)}
                  </Table.Td>
                  <Table.Td>{e.action}</Table.Td>
                  <Table.Td>
                    <Badge tone={outcomeTone(e.outcome)}>{e.outcome}</Badge>
                    {e.reason_code && (
                      <Text size="xs" c="dimmed" span ml={4}>
                        {e.reason_code}
                      </Text>
                    )}
                  </Table.Td>
                  <Table.Td>{e.tool}</Table.Td>
                  <Table.Td title={(e.resource_ids ?? []).join('\n')}>
                    {e.resource_type}
                    {e.resource_ids?.length ? ` ×${e.resource_ids.length}` : ''}
                  </Table.Td>
                  <Table.Td>{e.service}</Table.Td>
                </Table.Tr>
                {open === i && (
                  <Table.Tr>
                    <Table.Td colSpan={7}>
                      <Code block>{JSON.stringify(e, null, 1)}</Code>
                    </Table.Td>
                  </Table.Tr>
                )}
              </Fragment>
            ))}
          </Table.Tbody>
        </Table>
      ) : (
        <Table highlightOnHover fz="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>時間</Table.Th>
              <Table.Th>表</Table.Th>
              <Table.Th>op</Table.Th>
              <Table.Th>pk</Table.Th>
              <Table.Th>欄位</Table.Th>
              <Table.Th>actor</Table.Th>
              <Table.Th>理由</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {changes.map((c, i) => (
              <Fragment key={i}>
                <Table.Tr onClick={() => setOpen(open === i ? null : i)} style={{ cursor: 'pointer' }}>
                  <Table.Td style={{ whiteSpace: 'nowrap' }}>{when(c.occurred_at)}</Table.Td>
                  <Table.Td>{c.table_name}</Table.Td>
                  <Table.Td>
                    <Badge tone={c.op === 'DELETE' ? 'bad' : c.op === 'INSERT' ? 'ok' : 'info'}>{c.op}</Badge>
                  </Table.Td>
                  <Table.Td ff="monospace" fz="xs">
                    {Object.values(c.row_pk).join(' / ')}
                  </Table.Td>
                  <Table.Td>{(c.changed_cols ?? []).join(', ')}</Table.Td>
                  <Table.Td ff="monospace" fz="xs" title={c.actor_id}>
                    {short(c.actor_id)}
                  </Table.Td>
                  <Table.Td>{c.reason}</Table.Td>
                </Table.Tr>
                {open === i && (
                  <Table.Tr>
                    <Table.Td colSpan={7}>
                      <Code block>{JSON.stringify(c, null, 1)}</Code>
                    </Table.Td>
                  </Table.Tr>
                )}
              </Fragment>
            ))}
          </Table.Tbody>
        </Table>
      )}
      {rows.length === 0 && (
        <Text size="sm" c="dimmed" ta="center" py="lg">
          這個區間沒有紀錄
        </Text>
      )}
      {cursor && (
        <Button size="xs" variant="default" mt="sm" onClick={() => query(true)}>
          載入更多
        </Button>
      )}
    </Paper>
  )
}
