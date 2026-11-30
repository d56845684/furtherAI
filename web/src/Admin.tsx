import { Fragment, useEffect, useState } from 'react'
import { api, ApiError, type AuditChange, type AuditEvent, type Concept, type DocumentACL, type Page, type Permission, type Role, type Subject } from './api'
import { Compass, FileText, ScrollText, Shield, Users, X, type LucideIcon } from 'lucide-react'
import { Badge, dialog } from './ui'

// Admin console: roles / subjects / document ACL / audit. Every write goes
// through dialog.form({withReason}) so the audit reason is never optional, and
// sends If-Match so a stale page cannot overwrite someone else's change.
// Pickers are checkbox lists built from data the page already has (roles,
// subjects, agents' tools); free text stays possible for values not listed.

type Tab = 'roles' | 'subjects' | 'documents' | 'concepts' | 'audit'
const tabs: [Tab, string, LucideIcon][] = [
  ['roles', '角色', Shield],
  ['subjects', '使用者', Users],
  ['documents', '文件 ACL', FileText],
  ['concepts', '概念', Compass],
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

// Option sources shared by the tabs (loaded once per Admin mount).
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
    <div className="admin">
      <div className="page-head">
        <h1>管理後台</h1>
        <div className="segmented">
          {tabs.map(([t, label, Icon]) => (
            <button key={t} className={t === tab ? 'active' : ''} onClick={() => setTab(t)}>
              <Icon size={15} />
              {label}
            </button>
          ))}
        </div>
      </div>
      {error && (
        <div className="error banner">
          <span>{error}</span>
          <button className="x" onClick={() => setError(null)}>
            <X size={14} />
          </button>
        </div>
      )}
      {tab === 'roles' && <Roles {...ctx} />}
      {tab === 'subjects' && <Subjects {...ctx} />}
      {tab === 'documents' && <Documents {...ctx} />}
      {tab === 'concepts' && <Concepts guard={guard} />}
      {tab === 'audit' && <Audit guard={guard} />}
    </div>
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
  return (
    <div className="split">
      <section className="card">
        <div className="toolbar">
          <h3>角色</h3>
          <Badge tone="muted">{roles.length}</Badge>
          <span className="grow" />
          <button className="btn small primary" onClick={create}>
            ＋ 新增角色
          </button>
        </div>
        <table className="grid">
          <thead>
            <tr>
              <th>id</th>
              <th>說明</th>
              <th>成員</th>
              <th>更新</th>
            </tr>
          </thead>
          <tbody>
            {roles.map((r) => (
              <tr key={r.id} className={sel?.id === r.id ? 'active' : ''} onClick={() => open(r)}>
                <td className="mono-cell">{r.id}</td>
                <td>{r.description}</td>
                <td>{opts.subjects.filter((s) => s.roles.includes(r.id)).length}</td>
                <td title={r.updated_by}>{when(r.updated_at)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>
      {sel ? (
        <section className="card detail">
          <h3>{sel.id}</h3>
          {sel.description && <small>{sel.description}</small>}
          <div className="kv">
            <span>工具授權</span>
            <div className="chips left">
              {perms.length === 0 && <small className="muted">尚未授權任何工具</small>}
              {perms.map((p) => (
                <span key={p.tool + p.action} className={'chip on ' + p.action}>
                  {p.tool} · {p.action}
                </span>
              ))}
            </div>
          </div>
          <div className="kv">
            <span>持有者</span>
            <div className="chips left">
              {holders.length === 0 && <small className="muted">沒有使用者持有</small>}
              {holders.map((s) => (
                <span key={s.id} className="chip" title={s.id}>
                  {s.display_name || short(s.id, 10)}
                </span>
              ))}
            </div>
          </div>
          <div className="actions">
            <button className="btn ghost danger-text" onClick={remove}>
              刪除角色
            </button>
            <button className="btn primary" onClick={editPerms}>
              編輯授權
            </button>
          </div>
        </section>
      ) : (
        <section className="card hint">選一個角色檢視授權與持有者</section>
      )}
    </div>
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
            <small className="mono">{s.id}</small>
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
        body: (
          <small className="mono">
            {s.display_name ? `${s.display_name} · ` : ''}
            {s.id}
          </small>
        ),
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
        body: <small className="mono">{s.id}</small>,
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
    <section className="card">
      <div className="toolbar">
        <h3>使用者</h3>
        <Badge tone="muted">{items.length}</Badge>
        <span className="grow" />
        <input className="input" placeholder="搜尋 id 前綴" value={q} onChange={(e) => setQ(e.target.value)} />
      </div>
      <table className="grid">
        <thead>
          <tr>
            <th>使用者</th>
            <th>部門</th>
            <th>角色</th>
            <th>狀態</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          {items.map((s) => (
            <tr key={s.id} className={s.disabled ? 'disabled' : ''}>
              <td title={s.id}>
                <div>{s.display_name || '—'}</div>
                <small className="mono">{short(s.id, 14)}</small>
              </td>
              <td>
                <button className="link" onClick={() => editDepts(s)}>
                  {s.dept_ids.join(', ') || '— 設定'}
                </button>
              </td>
              <td>
                <button className="link" onClick={() => editRoles(s)}>
                  {s.roles.join(', ') || '— 指派'}
                </button>
              </td>
              <td>{s.disabled ? <Badge tone="bad">停權</Badge> : <Badge tone="ok">啟用</Badge>}</td>
              <td className="right">
                <button className="btn small" onClick={() => toggle(s)}>
                  {s.disabled ? '恢復' : '停權'}
                </button>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  )
}

function Documents({ guard, opts }: Ctx) {
  const [prefix, setPrefix] = useState('')
  const [items, setItems] = useState<DocumentACL[]>([])
  const load = () =>
    guard(async () => setItems((await api.admin.get<Page<DocumentACL>>(`/v1/admin/documents?limit=200&prefix=${encodeURIComponent(prefix)}`)).items))
  useEffect(() => void load(), [prefix])
  const edit = (d: DocumentACL, field: 'allow_depts' | 'allow_users') =>
    guard(async () => {
      const v = await dialog.form({
        title: field === 'allow_depts' ? '允許的部門' : '允許的使用者',
        body: (
          <>
            <div>{d.title || d.s3_key}</div>
            <small className="mono">{d.s3_key}</small>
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
    <section className="card">
      <div className="toolbar">
        <h3>文件 ACL</h3>
        <Badge tone="muted">{items.length}</Badge>
        <span className="grow" />
        <input className="input" placeholder="s3_key 前綴，如 t1/dept/sales/" value={prefix} onChange={(e) => setPrefix(e.target.value)} />
      </div>
      <table className="grid">
        <thead>
          <tr>
            <th>文件</th>
            <th>部門</th>
            <th>使用者</th>
            <th>更新</th>
          </tr>
        </thead>
        <tbody>
          {items.map((d) => (
            <tr key={d.doc_id}>
              <td title={d.doc_id}>
                <div>{d.title || '—'}</div>
                <small className="mono">{d.s3_key}</small>
              </td>
              <td>
                <button className="link" onClick={() => edit(d, 'allow_depts')}>
                  {d.allow_depts.join(', ') || '— 設定'}
                </button>
              </td>
              <td>
                <button className="link" onClick={() => edit(d, 'allow_users')}>
                  {d.allow_users.map(nameOf).join(', ') || '— 設定'}
                </button>
              </td>
              <td title={d.updated_by}>{when(d.updated_at)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  )
}

// Ontology: one concept tree per tenant. Machines suggest, admins certify;
// only certified nodes reach users and agents. Re-parenting is not supported
// (delete + recreate), matching the API.
function Concepts({ guard }: { guard: Guard }) {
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
  ]
  const mappingOf = (v: Record<string, string>) => (kindOf(v.kind) === 'metric' ? { sql: v.sql } : {})
  const kindOf = (v: string) => (csv(v)[0] as Concept['kind']) || 'topic'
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
  return (
    <div className="split">
      <section className="card">
        <div className="toolbar">
          <h3>概念樹</h3>
          <Badge tone="muted">{items.length}</Badge>
          <Badge tone="ok">{items.filter((c) => c.status === 'certified').length} 已認證</Badge>
          <span className="grow" />
          <button className="btn small" onClick={importYaml}>
            匯入
          </button>
          <button className="btn small" onClick={exportYaml} disabled={items.length === 0}>
            匯出
          </button>
          <button className="btn small primary" onClick={() => create()}>
            ＋ 根概念
          </button>
        </div>
        {items.length === 0 && <div className="hint">還沒有概念。先建幾個根主題（例如 人資 / 業務 / 財務），認證後使用者就能標記文件。</div>}
        <table className="grid tree">
          <thead>
            <tr>
              <th>概念</th>
              <th>同義詞</th>
              <th>狀態</th>
              <th>文件</th>
            </tr>
          </thead>
          <tbody>
            {items.map((c) => (
              <tr key={c.id} className={sel?.id === c.id ? 'active' : ''} onClick={() => setSel(c)}>
                <td>
                  <span className="depth">{'　'.repeat(depth(c)) + (depth(c) ? '└ ' : '')}</span>
                  {c.label} <small className="mono">{c.id}</small>
                  {c.kind !== 'topic' && <Badge tone="info">{c.kind}</Badge>}
                </td>
                <td>
                  <small>{c.synonyms.join('、')}</small>
                </td>
                <td>{c.status === 'certified' ? <Badge tone="ok">已認證</Badge> : <Badge tone="warn">建議中</Badge>}</td>
                <td>{c.docs}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>
      {sel ? (
        <section className="card detail">
          <h3>{sel.label}</h3>
          <small className="mono">{sel.path}</small>
          <dl>
            <dt>類型</dt>
            <dd>{sel.kind}</dd>
            <dt>同義詞</dt>
            <dd>{sel.synonyms.join('、') || '—'}</dd>
            <dt>說明</dt>
            <dd>{sel.description || '—'}</dd>
            <dt>狀態</dt>
            <dd>
              {sel.status === 'certified'
                ? `已認證 · ${sel.certified_by ?? ''} ${sel.certified_at ? when(sel.certified_at) : ''}`
                : '建議中（使用者與 Agent 看不到）'}
            </dd>
            <dt>手動標籤</dt>
            <dd>{sel.docs} 份文件</dd>
            {sel.kind === 'metric' && (
              <>
                <dt>SQL</dt>
                <dd>
                  <pre className="sql">{String(sel.mapping?.sql ?? '')}</pre>
                </dd>
              </>
            )}
          </dl>
          <div className="actions">
            <button className="btn ghost danger-text" onClick={() => remove(sel)}>
              刪除
            </button>
            <button className="btn" onClick={() => create(sel)}>
              ＋ 子概念
            </button>
            <button className="btn" onClick={() => edit(sel)}>
              編輯
            </button>
            <button className={'btn ' + (sel.status === 'certified' ? '' : 'primary')} onClick={() => certify(sel)}>
              {sel.status === 'certified' ? '取消認證' : '認證'}
            </button>
          </div>
        </section>
      ) : (
        <section className="card hint">選一個概念檢視、認證或新增子概念</section>
      )}
    </div>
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
    <input key={k} className="input" placeholder={ph} value={filter[k] ?? ''} onChange={(e) => setFilter({ ...filter, [k]: e.target.value })} />
  )
  const rows = kind === 'events' ? events : changes
  return (
    <section className="card">
      <div className="toolbar wrap">
        <div className="segmented small">
          <button className={kind === 'events' ? 'active' : ''} onClick={() => setKind('events')}>
            事件軌跡
          </button>
          <button className={kind === 'changes' ? 'active' : ''} onClick={() => setKind('changes')}>
            資料異動
          </button>
        </div>
        <input className="input" type="datetime-local" value={from} onChange={(e) => setFrom(e.target.value)} />
        <span className="muted">到</span>
        <input className="input" type="datetime-local" value={to} onChange={(e) => setTo(e.target.value)} />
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
        <button className="btn small primary" onClick={() => query()}>
          查詢
        </button>
      </div>
      {kind === 'events' ? (
        <table className="grid">
          <thead>
            <tr>
              <th>時間</th>
              <th>actor</th>
              <th>action</th>
              <th>結果</th>
              <th>tool</th>
              <th>資源</th>
              <th>service</th>
            </tr>
          </thead>
          <tbody>
            {events.map((e, i) => (
              <Fragment key={e.event_id}>
                <tr onClick={() => setOpen(open === i ? null : i)}>
                  <td className="nowrap">{when(e.occurred_at)}</td>
                  <td className="mono-cell" title={e.actor_id}>
                    {short(e.actor_id)}
                  </td>
                  <td>{e.action}</td>
                  <td>
                    <Badge tone={outcomeTone(e.outcome)}>{e.outcome}</Badge>
                    {e.reason_code && <small className="muted"> {e.reason_code}</small>}
                  </td>
                  <td>{e.tool}</td>
                  <td title={(e.resource_ids ?? []).join('\n')}>
                    {e.resource_type}
                    {e.resource_ids?.length ? ` ×${e.resource_ids.length}` : ''}
                  </td>
                  <td>{e.service}</td>
                </tr>
                {open === i && (
                  <tr className="expand">
                    <td colSpan={7}>
                      <pre>{JSON.stringify(e, null, 1)}</pre>
                    </td>
                  </tr>
                )}
              </Fragment>
            ))}
          </tbody>
        </table>
      ) : (
        <table className="grid">
          <thead>
            <tr>
              <th>時間</th>
              <th>表</th>
              <th>op</th>
              <th>pk</th>
              <th>欄位</th>
              <th>actor</th>
              <th>理由</th>
            </tr>
          </thead>
          <tbody>
            {changes.map((c, i) => (
              <Fragment key={i}>
                <tr onClick={() => setOpen(open === i ? null : i)}>
                  <td className="nowrap">{when(c.occurred_at)}</td>
                  <td>{c.table_name}</td>
                  <td>
                    <Badge tone={c.op === 'DELETE' ? 'bad' : c.op === 'INSERT' ? 'ok' : 'info'}>{c.op}</Badge>
                  </td>
                  <td className="mono-cell">{Object.values(c.row_pk).join(' / ')}</td>
                  <td>{(c.changed_cols ?? []).join(', ')}</td>
                  <td className="mono-cell" title={c.actor_id}>
                    {short(c.actor_id)}
                  </td>
                  <td>{c.reason}</td>
                </tr>
                {open === i && (
                  <tr className="expand">
                    <td colSpan={7}>
                      <pre>{JSON.stringify(c, null, 1)}</pre>
                    </td>
                  </tr>
                )}
              </Fragment>
            ))}
          </tbody>
        </table>
      )}
      {rows.length === 0 && <div className="hint">這個區間沒有紀錄</div>}
      {cursor && (
        <button className="btn small" onClick={() => query(true)}>
          載入更多
        </button>
      )}
    </section>
  )
}
