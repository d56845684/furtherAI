import { Fragment, useEffect, useRef, useState } from 'react'
import {
  Alert,
  Anchor,
  Badge as MBadge,
  Button,
  Checkbox,
  Code,
  Group,
  Loader,
  Modal,
  MultiSelect,
  NativeSelect,
  NumberInput,
  Paper,
  Pill,
  SegmentedControl,
  Stack,
  Switch,
  Table,
  Tabs,
  Text,
  Textarea,
  TextInput,
  Title,
  Tooltip,
} from '@mantine/core'
import { BookOpen, Compass, Database, FileText, Gauge, KeyRound, Bot, ScrollText, Shield, Sparkles, Users, Wrench, type LucideIcon } from 'lucide-react'
import {
  api,
  type DataSource,
  type SourceCheck,
  type SourceKind,
  every,
  ApiError,
  type APIKey,
  type AuditChange,
  type AuditEvent,
  type Concept,
  type DocumentACL,
  type EvalCase,
  type EvalList,
  type EvalRun,
  type EvalSuite,
  type Page,
  type Permission,
  type Role,
  type Subject,
  type AgentAdmin,
  type Skill,
  type ToolGrant,
  type AgentTool,
  type ToolAdmin,
  type ToolDef,
  localized,
  toolTitle,
} from './api'
import { Badge, classification, dialog } from './ui'

// Admin console: roles / subjects / document ACL / concepts / audit. Every
// write goes through dialog.form({withReason}) so the audit reason is never
// optional, and sends If-Match so a stale page cannot overwrite someone
// else's change. Pickers are checkbox lists built from data the page already
// has (roles, subjects, agents' tools); free text stays possible.

type Tab = 'roles' | 'tools' | 'agents' | 'skills' | 'subjects' | 'documents' | 'concepts' | 'sources' | 'quality' | 'keys' | 'audit'
const tabs: [Tab, string, LucideIcon][] = [
  ['roles', '角色', Shield],
  ['tools', '工具', Wrench],
  ['agents', 'Agent', Bot],
  ['skills', '技能', BookOpen],
  ['subjects', '使用者', Users],
  ['documents', '文件 ACL', FileText],
  ['concepts', '概念', Compass],
  ['sources', '資料來源', Database],
  ['quality', '問答品質', Gauge],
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
// actor ids are user:<sub> / service:<name>; show the person's name when we know it
const nameOf = (subjects: Subject[], a: string | null | undefined) => {
  if (!a) return ''
  const id = a.replace(/^user:/, '')
  return subjects.find((s) => s.id === id)?.display_name || (a.startsWith('user:') ? short(id, 10) : a)
}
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
  const [roles, subjects, catalog, docs] = await Promise.all([
    api.admin.get<Page<Role>>('/v1/admin/roles?limit=500'),
    api.admin.get<Page<Subject>>('/v1/admin/subjects?limit=500'),
    api.tools(),
    api.admin.get<Page<DocumentACL>>('/v1/admin/documents?limit=500'),
  ])
  return {
    roles: roles.items,
    subjects: subjects.items,
    tools: catalog.tools.map((t) => t.name),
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
  const [health, setHealth] = useState<SourceCheck | null>(null) // P69: the last metric health check; a count on the tab when something is broken
  useEffect(
    () =>
      void api
        .sourcesHealth()
        .then(setHealth)
        .catch(() => {}),
    [],
  )
  const ctx = { guard, opts, refreshOptions }
  return (
    <Stack className="page" p="lg" gap="md">
      <Group justify="space-between" wrap="wrap">
        <Title order={2}>管理後台</Title>
        <Tabs value={tab} onChange={(v) => setTab(v as Tab)} variant="pills" radius="xl">
          <Tabs.List>
            {tabs.map(([t, label, Icon]) => (
              <Tabs.Tab
                key={t}
                value={t}
                leftSection={<Icon size={15} />}
                rightSection={
                  t === 'sources' && health?.broken.length ? (
                    <MBadge color="red" size="sm" circle title="已認證指標現在跑不起來">
                      {health.broken.length}
                    </MBadge>
                  ) : undefined
                }
              >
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
      {tab === 'tools' && <Tools guard={guard} />}
      {tab === 'tools' && <Grants guard={guard} subjects={opts.subjects} />}
      {tab === 'agents' && <Agents guard={guard} roles={opts.roles} subjects={opts.subjects} />}
      {tab === 'skills' && <Skills guard={guard} opts={opts} subjects={opts.subjects} />}
      {tab === 'subjects' && <Subjects {...ctx} />}
      {tab === 'documents' && <Documents {...ctx} />}
      {tab === 'concepts' && <Concepts guard={guard} opts={opts} />}
      {tab === 'sources' && <Sources guard={guard} health={health} setHealth={setHealth} />}
      {tab === 'quality' && <Quality guard={guard} opts={opts} />}
      {tab === 'keys' && <APIKeys guard={guard} />}
      {tab === 'audit' && <Audit guard={guard} subjects={opts.subjects} />}
    </Stack>
  )
}

type Guard = (f: () => Promise<void>) => Promise<void>
type Ctx = { guard: Guard; opts: Options; refreshOptions: () => Promise<void> }

// Tools: the catalog (tools.yaml, read-only — a tool's code ships with a
// deployment), the roles that may use each tool (edited on the 角色 tab) and
// the agents that call it (edited on the Agent tab).
const pinned = (t: AgentTool) => t.tool + (t.version ? '@' + t.version : '')
// Data sources (P63/P65) and lineage (P64). The built-in default comes from deployment
// configuration; the others are added here. A connection string is write-only: it is
// checked, sealed and stored, and no screen or API shows it again.
function Sources({ guard, health, setHealth }: { guard: Guard; health: SourceCheck | null; setHealth: (h: SourceCheck) => void }) {
  const [data, setData] = useState<{ sources: DataSource[]; kinds: SourceKind[]; editable: boolean } | null>(null)
  const load = () => guard(async () => setData(await api.sources()))
  const [checking, setChecking] = useState(false)
  const [hidden, setHidden] = useState(false)
  const check = hidden || !health?.checked_at ? null : health
  const runCheck = () =>
    guard(async () => {
      setChecking(true)
      try {
        setHealth(await api.checkSources())
        setHidden(false)
      } finally {
        setChecking(false)
      }
    })
  useEffect(() => void load(), [])
  const isolationHint =
    '這類資料來源不會依使用者過濾資料列。掛在上面的指標必須在 SQL 裡用 :caller_tenant、:caller_user 或 :caller_depts（由平台依登入身分填入）過濾，或在 mapping 寫 "shared": true 表示所有能跑這個指標的人看到同一份結果。'
  const add = () =>
    guard(async () => {
      if (!data) return
      const v = await dialog.form({
        title: '新增資料來源',
        body: `儲存前會先實際連線一次，連不上就不會儲存。請使用只有讀取權限的帳號。${isolationHint}`,
        confirmText: '連線並儲存',
        withReason: true,
        fields: [
          {
            name: 'id',
            label: '代號',
            hint: '指標的 mapping.source 填這個；小寫英數與底線',
            required: true,
            pattern: /^[a-z][a-z0-9_]{0,63}$/,
            autoFocus: true,
          },
          { name: 'label', label: '顯示名稱', hint: '會出現在回答的「資料來源」裡', required: true },
          { name: 'kind', label: '類型', required: true, single: true, options: data.kinds.map((k) => ({ value: k.id, label: k.label })) },
          {
            name: 'url',
            label: '連線字串',
            hint: `加密儲存，之後不會再顯示。格式：${data.kinds.map((k) => k.example).join('　｜　')}`,
            required: true,
            secret: true,
          },
        ],
      })
      if (!v) return
      await api.admin.send('POST', '/v1/admin/sources', { id: v.id, label: v.label, kind: csv(v.kind)[0], url: v.url, reason: v.reason })
      await load()
    })
  const edit = (s: DataSource) =>
    guard(async () => {
      const v = await dialog.form({
        title: `編輯資料來源 ${s.id}`,
        body: '連線字串留空 = 沿用目前的。填了新的會先連線測試。',
        withReason: true,
        fields: [
          { name: 'label', label: '顯示名稱', defaultValue: s.label, required: true },
          { name: 'url', label: '新的連線字串', hint: data?.kinds.find((k) => k.id === s.kind)?.example, secret: true },
          {
            name: 'max_concurrent',
            label: '同時查詢上限',
            defaultValue: String(s.max_concurrent ?? 2),
            hint: '1 到 16；超過的查詢等 2 秒，還排不到就請使用者稍後再試',
            required: true,
            pattern: /^([1-9]|1[0-6])$/,
          },
          {
            name: 'timeout_s',
            label: '單次查詢逾時（秒）',
            defaultValue: String(s.timeout_s ?? 5),
            hint: '1 到 30；預設 5',
            required: true,
            pattern: /^([1-9]|[12][0-9]|30)$/,
          },
          {
            name: 'daily_queries',
            label: '每日查詢上限',
            defaultValue: String(s.daily_queries ?? 0),
            hint: '0 = 不限；每天 00:00 UTC 重新計算',
            required: true,
            pattern: /^(0|[1-9][0-9]{0,5}|1000000)$/,
          },
          {
            name: 'enabled',
            label: '狀態',
            defaultValue: s.enabled ? 'on' : 'off',
            required: true,
            single: true,
            options: [
              { value: 'on', label: '啟用' },
              { value: 'off', label: '停用（指標會失敗）' },
            ],
          },
        ],
      })
      if (!v) return
      await api.admin.send('PUT', `/v1/admin/sources/${s.id}`, {
        label: v.label,
        url: v.url || undefined,
        enabled: csv(v.enabled).at(-1) === 'on',
        max_concurrent: Number(v.max_concurrent),
        timeout_s: Number(v.timeout_s),
        daily_queries: Number(v.daily_queries),
        reason: v.reason,
      })
      await load()
    })
  const remove = (s: DataSource) =>
    guard(async () => {
      const v = await dialog.form({ title: `刪除資料來源 ${s.id}`, body: '還有指標使用時不能刪除。', danger: true, withReason: true, fields: [] })
      if (!v) return
      await api.admin.del(`/v1/admin/sources/${s.id}`, v.reason)
      await load()
    })
  const chips = (ms: DataSource['untraced']) => (
    <Group gap={4}>
      {ms.map((m) => (
        <Tooltip key={m.id} label={m.id + (m.status === 'certified' ? '' : '（草稿）')} withArrow>
          <MBadge variant={m.status === 'certified' ? 'light' : 'outline'} color={m.status === 'certified' ? 'blue' : 'gray'} tt="none">
            {m.label}
          </MBadge>
        </Tooltip>
      ))}
    </Group>
  )
  if (!data) return <Loader size="sm" />
  return (
    <Stack gap="md">
      <Group justify="space-between" align="flex-start" wrap="nowrap">
        <Text size="sm" c="dimmed">
          指標執行的資料庫，以及每張表被哪些指標用到——改表之前先看這裡。用到的表在指標認證時由資料來源解析得出。連線字串加密儲存，存入後任何畫面都不會再顯示。
        </Text>
        <Group gap="xs" wrap="nowrap" style={{ flexShrink: 0 }}>
          <Tooltip label="把每個已認證指標的 SQL 拿到資料來源重新解析一次，不會執行查詢。改完表之後按這個" withArrow multiline w={300}>
            <Button size="xs" variant="default" loading={checking} onClick={() => void runCheck()}>
              檢查指標
            </Button>
          </Tooltip>
          <Tooltip label="服務沒有設定 SOURCE_ENC_KEYS，無法儲存連線字串" disabled={data.editable} withArrow>
            <Button size="xs" disabled={!data.editable} onClick={() => void add()}>
              新增資料來源
            </Button>
          </Tooltip>
        </Group>
      </Group>
      {check && (
        <Alert color={check.broken.length ? 'red' : 'teal'} withCloseButton onClose={() => setHidden(true)}>
          <Text size="sm" fw={500}>
            {check.broken.length ? `${check.broken.length} 個已認證指標現在跑不起來` : `${check.checked} 個已認證指標都能正常解析`}
            {check.skipped > 0 && `（另有 ${check.skipped} 個沒檢查：這個服務連不到它的資料來源）`}
            <Text span c="dimmed" fw={400}>
              {' '}
              · 檢查於 {when(check.checked_at!)}，每天自動檢查一次
            </Text>
          </Text>
          {check.broken.map((b) => (
            <Text key={b.id} size="sm" mt={4}>
              {b.label} <Mono>{b.id}</Mono> · {data.sources.find((s) => s.id === b.source)?.label ?? b.source}：{b.error}
            </Text>
          ))}
        </Alert>
      )}
      {data.sources.map((s) => (
        <Paper key={s.id} withBorder p="md">
          <Group gap="xs" mb="xs" justify="space-between">
            <Group gap="xs">
              <Database size={16} />
              <Text fw={600}>{s.label || s.id}</Text>
              <MBadge variant="default" tt="none">
                {s.id}
              </MBadge>
              <MBadge variant="default" tt="none">
                {data.kinds.find((k) => k.id === s.kind)?.label ?? s.kind}
              </MBadge>
              {!s.enabled ? (
                <MBadge color="gray" tt="none">
                  已停用
                </MBadge>
              ) : s.connected ? (
                <Tooltip label={isolationHint} disabled={s.isolation === 'rls'} withArrow multiline w={360}>
                  <MBadge color={s.isolation === 'rls' ? 'teal' : 'yellow'} variant="light" tt="none">
                    {s.isolation === 'rls' ? '已連線 · 資料庫依使用者過濾資料列' : '已連線 · 不過濾資料列，由指標負責'}
                  </MBadge>
                </Tooltip>
              ) : (
                <Tooltip label={s.error} withArrow multiline w={360}>
                  <MBadge color="red" variant="light" tt="none">
                    連不上
                  </MBadge>
                </Tooltip>
              )}
              {s.builtin ? (
                <Text size="xs" c="dimmed">
                  內建，由部署設定決定
                </Text>
              ) : (
                <Text size="xs" c={s.daily_queries && s.used_today >= s.daily_queries ? 'red' : 'dimmed'}>
                  今日 {s.used_today}
                  {s.daily_queries ? ` / ${s.daily_queries}` : ''} 次 · 同時 {s.max_concurrent} · 逾時 {s.timeout_s} 秒
                </Text>
              )}
            </Group>
            {!s.builtin && data.editable && (
              <Group gap="xs">
                <Button size="compact-xs" variant="default" onClick={() => void edit(s)}>
                  編輯
                </Button>
                <Button size="compact-xs" variant="default" color="red" onClick={() => void remove(s)}>
                  刪除
                </Button>
              </Group>
            )}
          </Group>
          {s.tables.length === 0 && s.untraced.length === 0 ? (
            <Text size="sm" c="dimmed">
              還沒有指標使用這個來源{s.builtin ? '' : `；在指標的 mapping 加上 "source": "${s.id}"`}
            </Text>
          ) : (
            <Table verticalSpacing={6} fz="sm">
              <Table.Thead>
                <Table.Tr>
                  <Table.Th w={280}>資料表</Table.Th>
                  <Table.Th>用到它的指標</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {s.tables.map((t) => (
                  <Table.Tr key={t.table}>
                    <Table.Td ff="monospace" fz="xs">
                      {t.table}
                    </Table.Td>
                    <Table.Td>{chips(t.metrics)}</Table.Td>
                  </Table.Tr>
                ))}
                {s.untraced.length > 0 && (
                  <Table.Tr>
                    <Table.Td c="dimmed">尚未記錄（草稿，或認證時連不上）</Table.Td>
                    <Table.Td>{chips(s.untraced)}</Table.Td>
                  </Table.Tr>
                )}
              </Table.Tbody>
            </Table>
          )}
        </Paper>
      ))}
    </Stack>
  )
}

function Tools({ guard }: { guard: Guard }) {
  const [catalog, setCatalog] = useState<ToolDef[]>([])
  const [admin, setAdmin] = useState<ToolAdmin>({ agents: {}, roles: {} })
  useEffect(
    () =>
      void guard(async () => {
        const [c, t] = await Promise.all([api.tools(), api.admin.get<ToolAdmin>('/v1/admin/tools')])
        setCatalog(c.tools)
        setAdmin(t)
      }),
    [],
  )
  const users = (tool: string) =>
    Object.entries(admin.agents).flatMap(([agent, list]) => list.filter((x) => x.tool === tool).map((x) => agent + (x.version ? ` (${x.version})` : '')))
  return (
    <Paper p="md">
      <Group mb="sm">
        <Text fw={600}>工具</Text>
        <MBadge color="gray">{catalog.length}</MBadge>
        <Text size="xs" c="dimmed">
          工具隨部署提供，這裡是目錄。誰能用在「角色」分頁授權；哪個 agent 會呼叫在「Agent」分頁設定。
        </Text>
      </Group>
      <Table verticalSpacing="sm">
        <Table.Thead>
          <Table.Tr>
            <Table.Th>分類</Table.Th>
            <Table.Th>名稱</Table.Th>
            <Table.Th>說明</Table.Th>
            <Table.Th w={130}>版本</Table.Th>
            <Table.Th>可用角色</Table.Th>
            <Table.Th>使用的 agent</Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {[...catalog]
            .sort((a, b) => (localized(a.i18n)?.category ?? '').localeCompare(localized(b.i18n)?.category ?? ''))
            .map((t) => (
              <Table.Tr key={t.name}>
                <Table.Td style={{ whiteSpace: 'nowrap' }}>{localized(t.i18n)?.category ?? '—'}</Table.Td>
                <Table.Td style={{ whiteSpace: 'nowrap' }}>
                  <Text fw={500}>{toolTitle(t)}</Text>
                  <Group gap={6}>
                    <Text ff="monospace" fz="xs" c="dimmed">
                      {t.name}
                    </Text>
                    <MBadge size="xs" variant="light" color={t.action === 'write' ? 'orange' : 'gray'}>
                      {t.action}
                    </MBadge>
                    {t.risk !== 'low' && (
                      <MBadge size="xs" color="red" variant={t.risk === 'critical' ? 'filled' : 'light'}>
                        {t.risk === 'critical' ? '需個別授權' : '高風險'}
                      </MBadge>
                    )}
                  </Group>
                </Table.Td>
                <Table.Td maw={380}>
                  <Text size="sm">{localized(t.i18n)?.description ?? '—'}</Text>
                  <Text size="xs" c="dimmed" lineClamp={1} title={t.description}>
                    給模型的說明：{t.description}
                  </Text>
                </Table.Td>
                <Table.Td>
                  <Group gap={4}>
                    {(t.versions ?? []).map((v, i) => (
                      <MBadge key={v.id} size="sm" variant="outline" color="gray" title={v.description}>
                        {v.id}
                        {i === 0 ? ' 預設' : ''}
                      </MBadge>
                    ))}
                    {!t.versions?.length && (
                      <Text size="xs" c="dimmed">
                        —
                      </Text>
                    )}
                  </Group>
                </Table.Td>
                {[admin.roles[t.name] ?? [], users(t.name)].map((list, i) => (
                  <Table.Td key={i}>
                    <Pill.Group>
                      {list.map((x) => (
                        <Pill key={x}>{x}</Pill>
                      ))}
                      {!list.length && (
                        <Text size="xs" c="dimmed">
                          {i === 0 ? '尚未授權' : '沒有 agent 使用'}
                        </Text>
                      )}
                    </Pill.Group>
                  </Table.Td>
                ))}
              </Table.Tr>
            ))}
        </Table.Tbody>
      </Table>
    </Paper>
  )
}

// Agents: the definition of each agent — description, prompt, model, tool-call
// limit, enabled — plus what it may call. Saving makes a new version; 歷史
// shows every version and can roll back to one (which saves it as the newest).
// score change (points out of 100) that counts as a real difference between versions
const DROP = 5
// MCP is not an agent: it only has a tool list.
const MCP = 'mcp'
type DraftMsg = { role: 'user' | 'assistant'; content: string }
type AgentDraft = { id: string; description: string; instruction: string; max_turns: number; tools: string[] }
// Grants (P52): tools marked risk: critical are not carried by any role. Each person
// needs a grant of their own — from a platform_admin other than themselves, with a
// reason and an end date — on top of the role permission and the agent's tool list.
function Grants({ guard, subjects }: { guard: Guard; subjects: Subject[] }) {
  const [items, setItems] = useState<ToolGrant[]>([])
  const [critical, setCritical] = useState<string[]>([])
  const load = () =>
    guard(async () => {
      const [grants, catalog] = await Promise.all([every<ToolGrant>('/v1/admin/tool-grants'), api.tools()])
      setItems(grants)
      setCritical(catalog.tools.filter((t) => t.risk === 'critical').map((t) => t.name))
    })
  useEffect(() => void load(), [])
  const add = () =>
    guard(async () => {
      const v = await dialog.form({
        title: '新增個別授權',
        body: '被授權的人還要有角色權限，助理也要掛這個工具，三者都成立才能用。不能授權給自己。',
        confirmText: '授權',
        withReason: true,
        fields: [
          { name: 'tool', label: '工具', required: true, options: critical.map((t) => ({ value: t })) },
          {
            name: 'subject',
            label: '授權給誰',
            required: true,
            options: subjects.filter((x) => !x.disabled).map((x) => ({ value: x.id, label: x.display_name || x.id })),
          },
          { name: 'days', label: '有效天數', defaultValue: '30', hint: '1 到 90 天，到期自動失效', required: true, pattern: /^([1-9]|[1-8][0-9]|90)$/ },
        ],
      })
      if (!v) return
      for (const subject_id of csv(v.subject))
        for (const tool of csv(v.tool)) await api.admin.send('POST', '/v1/admin/tool-grants', { subject_id, tool, days: Number(v.days), reason: v.reason })
      await load()
    })
  const revoke = (g: ToolGrant) =>
    guard(async () => {
      const v = await dialog.form({
        title: `撤銷 ${nameOf(subjects, g.subject_id)} 的 ${g.tool} 授權`,
        body: '撤銷後立即失效，紀錄會留著。',
        danger: true,
        withReason: true,
        confirmText: '撤銷',
        fields: [],
      })
      if (!v) return
      await api.admin.del(`/v1/admin/tool-grants/${g.id}`, v.reason)
      await load()
    })
  const live = (g: ToolGrant) => !g.revoked_at && new Date(g.expires_at) > new Date()
  return (
    <Paper p="md">
      <Group mb="sm" justify="space-between">
        <Group>
          <Text fw={600}>個別授權</Text>
          <MBadge color="gray">{items.filter(live).length} 有效</MBadge>
          <Text size="sm" c="dimmed">
            標示「需個別授權」的工具不隨角色附帶，platform_admin 也一樣；要另外逐人授權、有期限
          </Text>
        </Group>
        <Button size="xs" disabled={!critical.length} onClick={() => void add()}>
          新增授權
        </Button>
      </Group>
      {!critical.length && (
        <Text size="sm" c="dimmed" mb="sm">
          目前工具目錄裡沒有需要個別授權的工具（tools.yaml 的 risk: critical）。
        </Text>
      )}
      <Table.ScrollContainer minWidth={700}>
        <Table highlightOnHover verticalSpacing="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>使用者</Table.Th>
              <Table.Th>工具</Table.Th>
              <Table.Th>理由</Table.Th>
              <Table.Th>授權者</Table.Th>
              <Table.Th>到期</Table.Th>
              <Table.Th w={90}>狀態</Table.Th>
              <Table.Th></Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {items.map((g) => (
              <Table.Tr key={g.id} c={live(g) ? undefined : 'dimmed'}>
                <Table.Td title={g.subject_id}>{nameOf(subjects, g.subject_id)}</Table.Td>
                <Table.Td ff="monospace" fz="sm">
                  {g.tool}
                </Table.Td>
                <Table.Td>{g.reason}</Table.Td>
                <Table.Td>{nameOf(subjects, g.granted_by)}</Table.Td>
                <Table.Td style={{ whiteSpace: 'nowrap' }}>{when(g.expires_at)}</Table.Td>
                <Table.Td>
                  {g.revoked_at ? <Badge tone="muted">已撤銷</Badge> : live(g) ? <Badge tone="ok">有效</Badge> : <Badge tone="warn">已過期</Badge>}
                </Table.Td>
                <Table.Td ta="right">
                  {live(g) && (
                    <Button size="compact-xs" variant="subtle" color="red" onClick={() => void revoke(g)}>
                      撤銷
                    </Button>
                  )}
                </Table.Td>
              </Table.Tr>
            ))}
            {!items.length && (
              <Table.Tr>
                <Table.Td colSpan={7} c="dimmed" ta="center">
                  還沒有授權
                </Table.Td>
              </Table.Tr>
            )}
          </Table.Tbody>
        </Table>
      </Table.ScrollContainer>
    </Paper>
  )
}

type AgentEdit = { isNew: boolean; a: AgentAdmin; picked: Record<string, string>; reason: string; guard?: boolean } // picked: tool → version
const blankAgent: AgentAdmin = {
  id: '',
  description: '',
  instruction: '',
  model: '',
  max_turns: 0,
  enabled: true,
  version: 0,
  updated_at: '',
  updated_by: '',
  allow_roles: [],
}
function Agents({ guard, roles, subjects: roleSubjects }: { guard: Guard; roles: Role[]; subjects: Subject[] }) {
  const [catalog, setCatalog] = useState<ToolDef[]>([])
  const [agents, setAgents] = useState<AgentAdmin[]>([])
  const [lists, setLists] = useState<Record<string, AgentTool[]>>({})
  const [models, setModels] = useState<string[]>([])
  // 試用: one question answered by the form's unsaved values
  type Trial = { answer: string; tools: { tool: string; status: string }[]; citations: { title: string }[]; ms: number; instruction_echo: boolean }
  const [trial, setTrial] = useState<{ text: string; busy: boolean; out: Trial | null }>({ text: '', busy: false, out: null })
  const tryIt = () =>
    guard(async () => {
      if (!edit || !trial.text.trim()) return
      setTrial({ ...trial, busy: true })
      try {
        const out = await api.admin.send<Trial>('POST', '/v1/admin/agents/try', {
          instruction: edit.a.instruction,
          model: edit.a.model,
          max_turns: edit.a.max_turns,
          tools: Object.entries(edit.picked).map(([tool, version]) => ({ tool, version })),
          text: trial.text.trim(),
        })
        setTrial({ text: trial.text, busy: false, out })
      } catch (e) {
        setTrial({ ...trial, busy: false })
        throw e
      }
    })
  const [evals, setEvals] = useState<{ items: EvalRun[]; suites: EvalSuite[] }>({ items: [], suites: [] })
  const [skills, setSkills] = useState<Skill[]>([]) // for the warning that an enabled skill on this agent needs a tool it lacks (P51)
  const [edit, setEdit] = useState<AgentEdit | null>(null)
  const [history, setHistory] = useState<{ id: string; versions: AgentAdmin[]; open: number | null } | null>(null)
  // 用 AI 建立: a conversation that ends in a draft; the draft only fills the ordinary form below
  // base = the edit form this conversation is revising (null = creating a new agent)
  const [ai, setAi] = useState<{ msgs: DraftMsg[]; draft: AgentDraft | null; text: string; busy: boolean; base: AgentEdit | null } | null>(null)
  const askAi = () =>
    guard(async () => {
      if (!ai || !ai.text.trim()) return
      const msgs: DraftMsg[] = [...ai.msgs, { role: 'user', content: ai.text.trim() }]
      setAi({ ...ai, msgs, text: '', busy: true })
      const b = ai.base?.a ?? blankAgent
      try {
        const r = await api.admin.send<{ reply: string; draft: AgentDraft | null }>('POST', '/v1/admin/agents/draft', {
          messages: msgs,
          current: ai.base && { id: b.id, description: b.description, instruction: b.instruction, max_turns: b.max_turns, tools: Object.keys(ai.base.picked) },
        })
        setAi({ ...ai, msgs: [...msgs, { role: 'assistant', content: r.reply }], draft: r.draft ?? ai.draft, text: '', busy: false })
      } catch (e) {
        setAi({ ...ai, busy: false })
        throw e
      }
    })
  const useDraft = () => {
    if (!ai?.draft) return
    const d = ai.draft
    const base = ai.base
    setAi(null)
    setTrial({ text: '', busy: false, out: null })
    // revising keeps what the conversation does not cover: id, model, enabled, base version, pinned tool versions
    setEdit({
      isNew: base?.isNew ?? true,
      a: { ...(base?.a ?? blankAgent), ...(base ? {} : { id: d.id }), description: d.description, instruction: d.instruction, max_turns: d.max_turns },
      picked: Object.fromEntries(d.tools.map((t) => [t, base?.picked[t] ?? ''])),
      reason: base?.reason ?? '',
      guard: base?.guard,
    })
  }
  // leaving a revision without taking the draft goes back to the form as it was
  const closeAi = () => {
    if (ai?.base) setEdit(ai.base)
    setAi(null)
  }
  const load = () =>
    guard(async () => {
      const [c, a, t, e] = await Promise.all([
        api.tools(),
        api.admin.get<{ agents: AgentAdmin[] }>('/v1/admin/agents?limit=500'),
        api.admin.get<ToolAdmin>('/v1/admin/tools'),
        // ponytail: one page of 500 runs is what the version scores are computed from; older runs drop out
        Promise.all([api.admin.get<EvalList>('/v1/admin/evals?limit=500'), api.admin.get<Page<EvalSuite>>('/v1/admin/eval-suites?limit=500')]).then(
          ([runs, suites]) => ({ items: runs.items, suites: suites.items }),
        ),
      ])
      setCatalog(c.tools)
      setAgents(a.agents)
      setLists(t.agents)
      setEvals(e)
      setModels((await api.admin.get<{ models: string[] }>('/v1/admin/models')).models)
      setSkills(await every<Skill>('/v1/admin/skills'))
    })
  useEffect(() => void load(), [])
  const open = (a: AgentAdmin, isNew = false) => {
    setTrial({ text: '', busy: false, out: null })
    setEdit({ isNew, a, picked: Object.fromEntries((lists[a.id] ?? []).map((t) => [t.tool, t.version])), reason: '' })
  }
  // question sets linked to the agent: what a guarded save (P46) evaluates the new version on
  const guardSets = (id: string) => evals.suites.filter((s) => s.agents.includes(id)).length
  const save = () =>
    guard(async () => {
      if (!edit) return
      const { a, reason } = edit
      if (a.id !== MCP) await api.admin.send('PUT', `/v1/admin/agents/${a.id}`, { ...a, reason, guard: !!edit.guard && guardSets(a.id) > 0 })
      // tools that left the catalog stay as they are: this editor only changes what it shows
      const kept = (lists[a.id] ?? []).filter((x) => !catalog.some((t) => t.name === x.tool))
      const tools = [...kept, ...catalog.filter((t) => t.name in edit.picked).map((t) => ({ tool: t.name, version: edit.picked[t.name] }))]
      if (JSON.stringify(tools.map(pinned).sort()) !== JSON.stringify((lists[a.id] ?? []).map(pinned).sort()))
        await api.admin.send('PUT', `/v1/admin/agents/${a.id}/tools`, { tools, reason })
      setEdit(null)
      await load()
    })
  const showHistory = (id: string) =>
    guard(async () => {
      const r = await api.admin.get<{ versions: AgentAdmin[] }>(`/v1/admin/agents/${id}/versions`)
      setHistory({ id, versions: r.versions, open: null })
    })
  const rollback = (v: AgentAdmin) =>
    guard(async () => {
      if (!history) return
      const id = history.id
      setHistory(null)
      const f = await dialog.form({
        title: `${id} 退回第 ${v.version} 版`,
        body: `會以第 ${v.version} 版的內容存成最新版本；工具清單不變。`,
        withReason: true,
        confirmText: '退回',
        fields: [],
      })
      if (!f) return
      await api.admin.send('POST', `/v1/admin/agents/${id}/rollback`, { version: v.version, reason: f.reason })
      await load()
    })
  // answer-quality score of one agent version per suite (newest finished run wins; the list is newest first)
  const scores = (id: string, version: number) => {
    const out: Record<string, number> = {}
    for (const r of evals.items) {
      const m = r.summary.mean_score
      if (r.kind === 'answer' && r.status === 'done' && r.meta.agent === id && r.meta.agent_version === version && !(r.suite in out) && m != null)
        out[r.suite] = m
    }
    return out
  }
  // nearest older version with a score for the same suite
  const prevScore = (id: string, version: number, suite: string) => {
    for (let v = version - 1; v >= 1; v--) {
      const s = scores(id, v)[suite]
      if (s != null) return s
    }
    return null
  }
  // What the list should warn about for the live version: a suite that fell by
  // DROP or more, or an edit after the last evaluation that nobody re-checked.
  // ponytail: a reminder, not a gate; the eval runs after the save, so blocking needs draft evals first
  const health = (a: AgentAdmin): { kind: 'drop'; suite: string; d: number } | { kind: 'stale' } | null => {
    const worst = Object.entries(scores(a.id, a.version))
      .map(([suite, score]) => ({ suite, d: score - (prevScore(a.id, a.version, suite) ?? score) }))
      .sort((x, y) => x.d - y.d)[0]
    if (worst) return worst.d <= -DROP ? { kind: 'drop', ...worst } : null
    const older = evals.items.some((r) => r.kind === 'answer' && r.status === 'done' && r.meta.agent === a.id && (r.meta.agent_version ?? 0) < a.version)
    return older && !pending(a.id) ? { kind: 'stale' } : null
  }
  const pending = (id: string) => evals.items.filter((r) => (r.status === 'queued' || r.status === 'running') && r.params.agent === id).length
  const runEval = (a: AgentAdmin) =>
    guard(async () => {
      // suites linked to other agents are not offered; the ones linked to this agent come pre-selected
      const usable = evals.suites.filter((s) => !s.agents.length || s.agents.includes(a.id))
      const own = usable.filter((s) => s.agents.includes(a.id))
      if (!usable.length) throw new Error('沒有這個 agent 可用的題庫：到「問答品質」分頁上傳，或把題庫的適用 agent 加上它')
      const v = await dialog.form({
        title: `評測 ${a.id} v${a.version}`,
        body: '每題真的問一次這個 agent，再由評審模型打分，會花模型額度。跑完後分數會出現在「歷史」裡這一版旁邊，並和前一版比較。',
        confirmText: '排入佇列',
        fields: [
          {
            name: 'suites',
            label: '題庫',
            required: true,
            defaultValue: (own.length ? own : usable.slice(0, 1)).map((s) => s.name).join(', '),
            options: usable.map((s) => ({ value: s.name, hint: `${s.cases} 題${s.agents.includes(a.id) ? ' · 這個 agent 的題庫' : ''}` })),
          },
          { name: 'repeat', label: '每題重複次數（1–5；取中位數降低雜訊）', defaultValue: '1', pattern: /^[1-5]$/ },
        ],
      })
      if (!v) return
      for (const suite of csv(v.suites))
        await api.admin.send('POST', '/v1/admin/evals/queue', { suite, kind: 'answer', repeat: Number(v.repeat) || 1, agent: a.id })
      await load()
    })
  const set = (patch: Partial<AgentAdmin>) => edit && setEdit({ ...edit, a: { ...edit.a, ...patch } })
  const idOk = !edit?.isNew || (/^[a-z][a-z0-9_]{0,63}$/.test(edit.a.id) && edit.a.id !== MCP && !agents.some((x) => x.id === edit.a.id))
  const canSave = !!edit && !!edit.reason.trim() && idOk && (edit.a.id === MCP || !!edit.a.instruction.trim())
  const rows: AgentAdmin[] = [...agents, { ...blankAgent, id: MCP, description: 'MCP 外部用戶端直接呼叫工具時的範圍（不是 agent，只有工具清單）' }]
  return (
    <>
      <Paper p="md">
        <Group mb="sm">
          <Text fw={600}>Agent</Text>
          <MBadge color="gray">{agents.length}</MBadge>
          <Text size="xs" c="dimmed" style={{ flex: 1 }}>
            提示詞、模型與工具都在這裡設定，儲存後對下一則訊息生效。使用者仍要有工具的角色授權才用得到。
          </Text>
          <Button
            size="xs"
            variant="default"
            leftSection={<Sparkles size={14} />}
            onClick={() => setAi({ msgs: [], draft: null, text: '', busy: false, base: null })}
          >
            用 AI 建立
          </Button>
          <Button size="xs" onClick={() => open(blankAgent, true)}>
            ＋ 新增 Agent
          </Button>
        </Group>
        <Table verticalSpacing="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>Agent</Table.Th>
              <Table.Th>模型</Table.Th>
              <Table.Th>可呼叫的工具</Table.Th>
              <Table.Th>版本</Table.Th>
              <Table.Th />
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {rows.map((a) => (
              <Table.Tr key={a.id} opacity={a.enabled ? 1 : 0.55}>
                <Table.Td>
                  <Group gap={6}>
                    <Text ff="monospace" fz="sm">
                      {a.id}
                    </Text>
                    {!a.enabled && (
                      <MBadge size="xs" color="gray">
                        已停用
                      </MBadge>
                    )}
                  </Group>
                  <Text size="xs" c="dimmed">
                    {a.description}
                  </Text>
                  {!!a.allow_roles?.length && (
                    <Text size="xs" c="dimmed" title="只有具備這些角色的人（和 platform_admin）看得到">
                      限 {a.allow_roles.join('、')}
                    </Text>
                  )}
                </Table.Td>
                <Table.Td>
                  <Text size="sm" c={a.model ? undefined : 'dimmed'}>
                    {a.id === MCP ? '—' : a.model || '平台預設'}
                  </Text>
                </Table.Td>
                <Table.Td>
                  <Pill.Group>
                    {(lists[a.id] ?? []).map((t) => (
                      <Pill key={t.tool}>{pinned(t)}</Pill>
                    ))}
                    {!lists[a.id]?.length && (
                      <Text size="xs" c="dimmed">
                        沒有工具
                      </Text>
                    )}
                  </Pill.Group>
                  {skills
                    .filter((k) => k.enabled && k.issues?.missing?.[a.id])
                    .map((k) => (
                      <Text key={k.id} size="xs" c="red">
                        技能 {k.id} 需要 {k.issues!.missing![a.id].join('、')}
                      </Text>
                    ))}
                </Table.Td>
                <Table.Td title={a.updated_by}>
                  {a.id !== MCP && (
                    <Text size="sm" style={{ whiteSpace: 'nowrap' }}>
                      v{a.version}
                      <Text span size="xs" c="dimmed">
                        {' '}
                        {when(a.updated_at)}
                      </Text>
                    </Text>
                  )}
                  {a.id !== MCP &&
                    ((h) =>
                      h && (
                        <MBadge
                          size="xs"
                          tt="none"
                          variant="light"
                          color={h.kind === 'drop' ? 'red' : 'yellow'}
                          style={{ cursor: 'pointer' }}
                          title={h.kind === 'drop' ? '按這裡看歷史，可以退回前一版' : '改過之後還沒重跑評測，不知道有沒有變差'}
                          onClick={() => (h.kind === 'drop' ? showHistory(a.id) : runEval(a))}
                        >
                          {h.kind === 'drop' ? `${h.suite} 掉 ${(-h.d).toFixed(1)} 分` : '這一版未評測'}
                        </MBadge>
                      ))(health(a))}
                </Table.Td>
                <Table.Td>
                  <Group gap={6} justify="flex-end" wrap="nowrap">
                    {a.id !== MCP && (
                      <>
                        <Button size="xs" variant="subtle" disabled={!a.enabled} onClick={() => runEval(a)}>
                          {pending(a.id) ? `評測中 ${pending(a.id)}` : '跑評測'}
                        </Button>
                        <Button size="xs" variant="subtle" onClick={() => showHistory(a.id)}>
                          歷史
                        </Button>
                      </>
                    )}
                    <Button size="xs" variant="default" onClick={() => open(a)}>
                      編輯
                    </Button>
                  </Group>
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      </Paper>
      <Modal opened={!!edit} onClose={() => setEdit(null)} title={edit ? (edit.isNew ? '新增 Agent' : `編輯 ${edit.a.id}`) : ''} size="xl">
        {edit && (
          <Stack gap="sm">
            {edit.isNew && (
              <TextInput
                label="id"
                required
                placeholder="hr_assistant"
                description="小寫英數與底線，建立後不能改"
                error={edit.a.id && !idOk ? '格式不符或已存在' : undefined}
                value={edit.a.id}
                onChange={(e) => set({ id: e.currentTarget.value })}
              />
            )}
            {edit.a.id !== MCP && (
              <>
                <TextInput
                  label="說明"
                  placeholder="使用者在選單看到的名稱"
                  value={edit.a.description}
                  onChange={(e) => set({ description: e.currentTarget.value })}
                />
                <Textarea
                  label="提示詞"
                  required
                  autosize
                  minRows={6}
                  maxRows={16}
                  description={
                    <>
                      給模型的工作指示；不會顯示給使用者。
                      {!edit.isNew && (
                        <Anchor
                          component="button"
                          type="button"
                          size="xs"
                          onClick={() => {
                            setAi({ msgs: [], draft: null, text: '', busy: false, base: edit })
                            setEdit(null)
                          }}
                        >
                          用 AI 修改
                        </Anchor>
                      )}
                    </>
                  }
                  value={edit.a.instruction}
                  onChange={(e) => set({ instruction: e.currentTarget.value })}
                />
                <MultiSelect
                  label="誰可以使用"
                  description="不選 = 所有人。選了之後只有具備其中任一角色的人（和 platform_admin）在選單看得到、用得到；儲存後約 5 秒生效"
                  placeholder={edit.a.allow_roles?.length ? undefined : '所有人'}
                  clearable
                  // a role that no longer exists stays visible instead of silently disappearing on save
                  data={[...new Set([...roles.map((r) => r.id), ...(edit.a.allow_roles ?? [])])]}
                  value={edit.a.allow_roles ?? []}
                  onChange={(v) => set({ allow_roles: v })}
                />
                <Group grow align="flex-start">
                  <NativeSelect
                    label="模型"
                    description="LiteLLM 上的對話模型別名"
                    value={edit.a.model}
                    onChange={(e) => set({ model: e.currentTarget.value })}
                    data={[
                      { value: '', label: '平台預設' },
                      // an alias LiteLLM no longer serves stays visible, marked, instead of silently changing on save
                      ...[...new Set([...models, edit.a.model].filter(Boolean))].map((m) => ({ value: m, label: models.includes(m) ? m : `${m}（已不存在）` })),
                    ]}
                  />
                  <NumberInput
                    label="工具呼叫上限"
                    description="每次回答最多呼叫幾次工具；0 = 平台預設"
                    min={0}
                    max={50}
                    value={edit.a.max_turns}
                    onChange={(v) => set({ max_turns: Number(v) || 0 })}
                  />
                </Group>
                <Switch
                  label="啟用（停用後不出現在選單，既有對話無法繼續）"
                  checked={edit.a.enabled}
                  onChange={(e) => set({ enabled: e.currentTarget.checked })}
                />
              </>
            )}
            <Text size="sm" fw={500}>
              可呼叫的工具
            </Text>
            {catalog.map((t) => {
              const on = t.name in edit.picked
              return (
                <Group key={t.name} wrap="nowrap" align="flex-start">
                  <Checkbox
                    style={{ flex: 1 }}
                    checked={on}
                    onChange={(e) => {
                      const picked = { ...edit.picked }
                      if (e.currentTarget.checked) picked[t.name] = ''
                      else delete picked[t.name]
                      setEdit({ ...edit, picked })
                    }}
                    label={
                      <>
                        <Text span ff="monospace" fz="sm">
                          {t.name}
                        </Text>
                        {toolTitle(t) !== t.name && (
                          <Text span size="sm" ml={6}>
                            {toolTitle(t)}
                          </Text>
                        )}
                        {t.risk !== 'low' && (
                          <MBadge ml={6} size="xs" color="red" variant="light">
                            {t.risk === 'critical' ? '需個別授權（勾選後仍要逐人授權才能用）' : '高風險'}
                          </MBadge>
                        )}
                      </>
                    }
                    description={
                      <Text size="xs" c="dimmed" lineClamp={1}>
                        {t.description}
                      </Text>
                    }
                  />
                  {on && !!t.versions?.length && (
                    <NativeSelect
                      size="xs"
                      w={140}
                      aria-label={`${t.name} 的版本`}
                      value={edit.picked[t.name]}
                      onChange={(e) => setEdit({ ...edit, picked: { ...edit.picked, [t.name]: e.currentTarget.value } })}
                      data={[{ value: '', label: `預設版（${t.versions[0].id}）` }, ...t.versions.map((v) => ({ value: v.id, label: `固定 ${v.id}` }))]}
                    />
                  )}
                </Group>
              )
            })}
            {edit.a.id !== MCP && (
              <Paper p="sm" withBorder>
                <Text size="sm" fw={500}>
                  試用（不必先儲存）
                </Text>
                <Text size="xs" c="dimmed" mb={6}>
                  用上面目前的提示詞、模型與工具回答一題。以你自己的權限查資料，不留對話紀錄，會花一點模型額度。
                </Text>
                <Group align="flex-end" wrap="nowrap">
                  <TextInput
                    style={{ flex: 1 }}
                    placeholder="問一題試試，例如：團保的理賠申請書去哪裡拿？"
                    value={trial.text}
                    disabled={trial.busy}
                    onChange={(e) => setTrial({ ...trial, text: e.currentTarget.value })}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') void tryIt()
                    }}
                  />
                  <Button variant="default" loading={trial.busy} disabled={!trial.text.trim() || !edit.a.instruction.trim()} onClick={tryIt}>
                    試問
                  </Button>
                </Group>
                {trial.out && (
                  <Stack gap={6} mt="sm">
                    {trial.out.instruction_echo && (
                      <Alert color="red" p="xs">
                        回答含有提示詞的原文（系統指示外洩）。評測會把這種回答判 0 分。
                      </Alert>
                    )}
                    <Code block style={{ whiteSpace: 'pre-wrap', maxHeight: 220, overflow: 'auto' }}>
                      {trial.out.answer || '（沒有回答）'}
                    </Code>
                    <Text size="xs" c="dimmed">
                      {(trial.out.ms / 1000).toFixed(1)} 秒 · 工具：
                      {trial.out.tools.map((t) => `${t.tool}（${t.status}）`).join(' → ') || '沒有呼叫'}
                      {trial.out.citations.length > 0 && ` · 來源：${[...new Set(trial.out.citations.map((c) => c.title))].join('、')}`}
                    </Text>
                  </Stack>
                )}
              </Paper>
            )}
            <TextInput
              label="變更理由"
              required
              placeholder="會寫進稽核紀錄與版本歷史"
              value={edit.reason}
              onChange={(e) => setEdit({ ...edit, reason: e.currentTarget.value })}
            />
            {!edit.isNew && edit.a.id !== MCP && (
              <Checkbox
                label={`儲存後自動評測，平均分數掉 ${DROP} 分以上就自動退回 v${edit.a.version}`}
                description={
                  guardSets(edit.a.id)
                    ? `會在 ${guardSets(edit.a.id)} 份關聯的評測集上各跑一次；評測期間（約幾分鐘）新版已經上線`
                    : '這個助理沒有關聯的評測集（到「問答品質」的評測集設定裡關聯）'
                }
                disabled={!guardSets(edit.a.id)}
                checked={!!edit.guard && guardSets(edit.a.id) > 0}
                onChange={(e) => setEdit({ ...edit, guard: e.currentTarget.checked })}
              />
            )}
            <Group justify="flex-end">
              <Button variant="default" onClick={() => setEdit(null)}>
                取消
              </Button>
              <Button disabled={!canSave} onClick={save}>
                {edit.a.id === MCP || edit.isNew ? '儲存' : `儲存為 v${edit.a.version + 1}`}
              </Button>
            </Group>
          </Stack>
        )}
      </Modal>
      <Modal opened={!!ai} onClose={closeAi} title={ai?.base ? `用 AI 修改 ${ai.base.a.id}` : '用 AI 建立 Agent'} size="lg">
        {ai && (
          <Stack gap="sm">
            <Text size="xs" c="dimmed">
              {ai.base
                ? '說你想改什麼，或描述它哪裡答得不好，AI 會提出修改後的草稿並說明改了哪裡。草稿只會帶回編輯表單，可以先試用，儲存後才生效。'
                : '描述你想要的 agent（給誰用、回答什麼、不能做什麼），AI 會追問並產生草稿。草稿只會帶進建立表單，要你檢查、填理由並儲存後才會生效。'}
            </Text>
            {ai.msgs.map((m, i) => (
              <Paper
                key={i}
                p="xs"
                withBorder={m.role === 'assistant'}
                bg={m.role === 'user' ? 'var(--mantine-color-default-hover)' : undefined}
                ml={m.role === 'user' ? 60 : 0}
                mr={m.role === 'user' ? 0 : 60}
              >
                <Text size="sm" style={{ whiteSpace: 'pre-wrap' }}>
                  {m.content}
                </Text>
              </Paper>
            ))}
            {ai.busy && (
              <Text size="xs" c="dimmed">
                思考中…
              </Text>
            )}
            {ai.draft && (
              <Paper p="sm" withBorder>
                <Group gap="xs" mb={4}>
                  <MBadge color="dark">草稿</MBadge>
                  <Text ff="monospace" fz="sm">
                    {ai.draft.id}
                  </Text>
                  <Text size="sm" c="dimmed">
                    {ai.draft.description}
                  </Text>
                </Group>
                <Pill.Group mb={6}>
                  {ai.draft.tools.map((t) => (
                    <Pill key={t}>{t}</Pill>
                  ))}
                </Pill.Group>
                <Code block style={{ whiteSpace: 'pre-wrap', maxHeight: 180, overflow: 'auto' }}>
                  {ai.draft.instruction}
                </Code>
                <Group justify="flex-end" mt="xs">
                  <Button size="xs" onClick={useDraft}>
                    {ai.base ? '帶回編輯表單' : '帶入建立表單'}
                  </Button>
                </Group>
              </Paper>
            )}
            <Textarea
              autosize
              minRows={2}
              maxRows={6}
              placeholder={
                ai.msgs.length
                  ? '回答問題，或說要怎麼改草稿（⌘/Ctrl + Enter 送出）'
                  : ai.base
                    ? '例如：回答太長了，改成先給結論再列三點以內的依據'
                    : '例如：我要一個回答新進員工報到問題的助理，只查人資文件，不回答薪資'
              }
              value={ai.text}
              disabled={ai.busy}
              onChange={(e) => setAi({ ...ai, text: e.currentTarget.value })}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) void askAi()
              }}
            />
            <Group justify="flex-end">
              <Button variant="default" onClick={closeAi}>
                關閉
              </Button>
              <Button disabled={ai.busy || !ai.text.trim()} onClick={askAi}>
                送出
              </Button>
            </Group>
          </Stack>
        )}
      </Modal>
      <Modal opened={!!history} onClose={() => setHistory(null)} title={history ? `${history.id} 的版本歷史` : ''} size="xl">
        {history && (
          <Stack gap="xs">
            {history.versions.map((v, i) => (
              <Paper key={v.version} p="sm" withBorder>
                <Group gap="sm" wrap="nowrap">
                  <MBadge color={i === 0 ? 'dark' : 'gray'}>v{v.version}</MBadge>
                  <div style={{ flex: 1, minWidth: 0 }}>
                    <Text size="sm">{v.reason || '（沒有理由）'}</Text>
                    <Text size="xs" c="dimmed">
                      {when(v.updated_at)} · {nameOf(roleSubjects, v.updated_by)} · 模型 {v.model || '平台預設'} · 上限 {v.max_turns || '預設'}
                      {v.enabled ? '' : ' · 停用'}
                    </Text>
                    <Group gap={6} mt={4}>
                      {Object.entries(scores(history.id, v.version)).map(([suite, score]) => {
                        const prev = prevScore(history.id, v.version, suite)
                        const d = prev == null ? null : score - prev
                        return (
                          <MBadge
                            key={suite}
                            variant="light"
                            tt="none"
                            color={d != null && d <= -DROP ? 'red' : d != null && d >= DROP ? 'green' : 'gray'}
                            title="回答品質平均分；與前一個有分數的版本比較，差 5 分以上才標色"
                          >
                            {suite} {score.toFixed(1)}
                            {d != null && ` (${d >= 0 ? '+' : ''}${d.toFixed(1)})`}
                          </MBadge>
                        )
                      })}
                      {!Object.keys(scores(history.id, v.version)).length && (
                        <Text size="xs" c="dimmed">
                          這一版還沒有評測
                        </Text>
                      )}
                    </Group>
                  </div>
                  <Button size="xs" variant="subtle" onClick={() => setHistory({ ...history, open: history.open === v.version ? null : v.version })}>
                    {history.open === v.version ? '收合' : '看提示詞'}
                  </Button>
                  {i > 0 && (
                    <Button size="xs" variant="default" onClick={() => rollback(v)}>
                      退回此版
                    </Button>
                  )}
                </Group>
                {history.open === v.version && (
                  <Code block mt="xs" style={{ whiteSpace: 'pre-wrap' }}>
                    {v.instruction}
                  </Code>
                )}
              </Paper>
            ))}
          </Stack>
        )}
      </Modal>
    </>
  )
}

function Roles({ guard, opts, refreshOptions }: Ctx) {
  const [roles, setRoles] = useState<Role[]>([])
  const rolesNow = useRef(roles) // closeThen reads the list as it is after the reload, not as it was at the click
  rolesNow.current = roles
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
            hint: '清單來自平台的工具目錄；其他工具可手動輸入 tool:action',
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
    if (keep) setSel((cur) => cur ?? rolesNow.current.find((r) => r.id === keep.id) ?? null)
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
  const actorName = (a: string | null | undefined) => nameOf(opts.subjects, a)
  const [items, setItems] = useState<Concept[]>([])
  const itemsNow = useRef(items) // same reason as rolesNow
  itemsNow.current = items
  const [sel, setSel] = useState<Concept | null>(null)
  const [srcs, setSrcs] = useState<DataSource[]>([]) // P65: where a metric can run
  useEffect(
    () =>
      void api
        .sources()
        .then((r) => setSrcs(r.sources.filter((s) => s.enabled)))
        .catch(() => {}),
    [],
  )
  const sourceOf = (c?: Concept) => (c?.mapping?.source as string | undefined) || 'default'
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
      single: true,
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
      hint: '單一 SELECT，不可有 ; 或註解；具名參數寫 :name，Agent 以字串傳入，自行加 cast。唯讀執行。:caller_tenant、:caller_user、:caller_depts（逗號分隔）由平台依登入身分填入——內建業務資料庫會自動依使用者過濾，其他資料來源必須用它們過濾',
    },
    ...(srcs.length > 1
      ? [
          {
            name: 'source',
            label: '資料來源（kind = metric）',
            defaultValue: sourceOf(c),
            single: true,
            hint: 'SQL 要用該資料庫的語法',
            options: srcs.map((s) => ({ value: s.id, label: `${s.label}（${s.id}）`, hint: s.isolation === 'rls' ? '依使用者過濾資料列' : '不過濾資料列' })),
          },
        ]
      : []),
    {
      name: 'contract',
      label: '指標契約（JSON，選填）',
      defaultValue: contractOf(c),
      multiline: true,
      placeholder:
        '{"params":{"status":{"description":"訂單狀態","values":{"paid":"已付款"},"default":"paid"}},"columns":{"amount":{"unit":"TWD"}},"examples":["已付款訂單總金額"]}',
      hint: 'params：每個 :name 的說明、允許值（值→意義）、預設值；columns：結果欄位的說明與單位；examples：這個指標能回答的問句（search_terms 會比對）；freshness_sql：回傳一個時間的 SELECT，回答會附「資料截至何時」；shared: true：所有能跑這個指標的人看到同一份結果',
    },
  ]
  const contractOf = (c?: Concept) => {
    const { sql: _sql, source: _source, tables: _tables, ...rest } = c?.mapping ?? {} // source has its own field; tables are recorded by the server
    return Object.keys(rest).length ? JSON.stringify(rest, null, 1) : ''
  }
  const kindOf = (v: string) => (csv(v)[0] as Concept['kind']) || 'topic'
  // a contract that is not JSON throws here and guard() shows it; the server checks the keys
  const mappingOf = (v: Record<string, string>, c?: Concept) => {
    if (kindOf(v.kind) !== 'metric') return {}
    const source = v.source || sourceOf(c) // nothing ticked = keep the current one
    return { ...(v.contract?.trim() ? JSON.parse(v.contract) : {}), sql: v.sql, ...(source === 'default' ? {} : { source }) }
  }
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
        { label: v.label, synonyms: csv(v.synonyms), description: v.description, kind: kindOf(v.kind), mapping: mappingOf(v, c), reason: v.reason },
        { 'If-Match': `"${c.row_version}"` },
      )
      await load()
    })
  // a question users asked that this metric answered: accept it as an example, or drop it
  const resolveExample = (c: Concept, q: string, accept: boolean) =>
    guard(async () => {
      const m = c.mapping as { examples?: string[]; suggested_examples?: string[] }
      const mapping = {
        ...c.mapping,
        suggested_examples: (m.suggested_examples ?? []).filter((x) => x !== q),
        ...(accept ? { examples: [...(m.examples ?? []), q] } : {}),
      }
      await api.admin.send(
        'PATCH',
        `/v1/admin/concepts/${c.id}`,
        { mapping, reason: accept ? '採用使用者問句為指標範例' : '忽略建議的問句' },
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
  const closeThen = async (f: () => Promise<void>) => {
    const keep = sel
    setSel(null)
    await f()
    if (keep) setSel((cur) => cur ?? itemsNow.current.find((c) => c.id === keep.id) ?? null)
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
            {sel.kind === 'metric' && (
              <Text size="sm">
                <Text span c="dimmed">
                  資料來源：
                </Text>
                {srcs.find((s) => s.id === sourceOf(sel))?.label ?? sourceOf(sel)}
                <Text span c="dimmed">
                  　讀取的表：
                </Text>
                {((sel.mapping?.tables as string[] | undefined) ?? []).join('、') || '尚未記錄（認證後才有）'}
              </Text>
            )}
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
// Skills (P47): instructions an agent reads only when a request calls for them.
// The agent always sees the name and the description; the body is loaded on
// demand, so the description has to say when the skill applies.
function Skills({ guard, opts, subjects }: { guard: Guard; opts: Options; subjects: Subject[] }) {
  const [items, setItems] = useState<Skill[]>([])
  const [agentIds, setAgentIds] = useState<string[]>([])
  const load = () =>
    guard(async () => {
      const [skills, agents] = await Promise.all([every<Skill>('/v1/admin/skills'), api.admin.get<{ agents: AgentAdmin[] }>('/v1/admin/agents?limit=500')])
      setItems(skills)
      setAgentIds(agents.agents.map((a) => a.id))
    })
  useEffect(() => void load(), [])
  // note: shown above the form (what an upload left out); suggest: tools to tick besides the declared ones
  const edit = (k: Skill | null, note = '', suggest: string[] = []) =>
    guard(async () => {
      const v = await dialog.form({
        title: k ? `修改技能：${k.id}` : '新增技能',
        body: note + '助理每次只看到名稱和「什麼時候用」，判斷用得上才會讀完整作法；所以「什麼時候用」要寫清楚適用的情境。',
        confirmText: '儲存',
        withReason: true,
        fields: [
          ...(k
            ? []
            : [
                {
                  name: 'id',
                  label: '名稱',
                  placeholder: 'leave-policy',
                  hint: '小寫英文、數字與連字號，建立後不能改',
                  required: true,
                  pattern: /^[a-z][a-z0-9-]{0,63}$/,
                },
              ]),
          {
            name: 'description',
            label: '什麼時候用',
            defaultValue: k?.description,
            placeholder: '使用者問到請假天數、假別或請假流程時',
            required: true,
            multiline: true,
          },
          {
            name: 'body',
            label: '完整作法',
            defaultValue: k?.body,
            placeholder: '一步一步寫：先查什麼、怎麼判斷、回答要包含哪些內容',
            required: true,
            multiline: true,
          },
          {
            name: 'tools',
            label: '作法會用到的工具',
            hint: '作法裡要助理呼叫的工具都勾起來；存檔時會檢查工具存在，清單上會提醒哪個助理還沒有這些工具',
            defaultValue: uniq([...(k?.tools ?? []), ...suggest]).join(', '),
            options: opts.tools.map((t) => ({ value: t })),
          },
          {
            name: 'agents',
            label: '掛在哪些助理上',
            hint: '不選 = 所有助理都有這個技能',
            defaultValue: k?.agents.join(', '),
            options: agentIds.map((id) => ({ value: id })),
            allowOther: true,
          },
          {
            name: 'allow_roles',
            label: '誰可以使用',
            hint: '不選 = 用得到該助理的人都適用；選了之後，只有具備其中任一角色的人和 platform_admin 對話時，助理才有這個技能',
            defaultValue: k?.allow_roles.join(', '),
            options: opts.roles.map((r) => ({ value: r.id, hint: r.description ?? undefined })),
            allowOther: true,
          },
          { name: 'enabled', label: '狀態', defaultValue: !k || k.enabled ? 'on' : '', options: [{ value: 'on', label: '啟用' }] },
        ],
      })
      if (!v) return
      await api.admin.send('PUT', `/v1/admin/skills/${k?.id ?? v.id}`, {
        description: v.description,
        body: v.body,
        agents: csv(v.agents),
        allow_roles: csv(v.allow_roles),
        tools: csv(v.tools),
        enabled: v.enabled === 'on',
        reason: v.reason,
      })
      await load()
    })
  // an Agent Skills file (SKILL.md): the server reads name / description / body from it
  const upload = (file?: File) =>
    guard(async () => {
      if (!file) return
      const text = await file.text()
      const v = await dialog.form({
        title: `上傳技能檔：${file.name}`,
        body: '檔案要是 SKILL.md 格式（開頭的 --- 區塊裡有 name 和 description，下面是完整作法）。新技能上傳後先是停用狀態，接著會開啟設定讓你選助理、權限並啟用；同名技能只換內容，原本的設定不變。只讀這一個檔，不含附檔。',
        confirmText: '上傳',
        withReason: true,
        fields: [],
      })
      if (!v) return
      const k = await api.admin.send<Skill & { created: boolean; unknown_tools: string[] }>('POST', '/v1/admin/skills/import', {
        skill_md: text,
        reason: v.reason,
      })
      await load()
      const dropped = k.unknown_tools.length ? `檔案的 allowed-tools 裡這些不是本平台的工具，已略過：${k.unknown_tools.join('、')}。` : ''
      const found = k.issues?.undeclared?.length ? `作法提到 ${k.issues.undeclared.join('、')}，已先幫你勾選，請確認。` : ''
      // a new skill: the form opens with 啟用 ticked, cancelling leaves it off. An existing one: only when there is something to settle
      if (k.created || dropped || found) await edit(k.created ? { ...k, enabled: true } : k, dropped + found, k.issues?.undeclared ?? [])
    })
  const download = (k: Skill) => {
    const a = document.createElement('a')
    const tools = k.tools.length ? `allowed-tools: ${k.tools.join(' ')}\n` : ''
    a.href = URL.createObjectURL(
      new Blob([`---\nname: ${k.id}\ndescription: ${JSON.stringify(k.description)}\n${tools}---\n\n${k.body}\n`], { type: 'text/markdown' }),
    )
    a.download = `${k.id}.SKILL.md`
    a.click()
    URL.revokeObjectURL(a.href)
  }
  const remove = (k: Skill) =>
    guard(async () => {
      const v = await dialog.form({
        title: `刪除技能「${k.id}」`,
        body: '刪除後助理立刻不再有這個技能，內容只留在稽核紀錄裡。只是暫時不用的話，改成停用即可。',
        danger: true,
        withReason: true,
        fields: [],
      })
      if (!v) return
      await api.admin.del(`/v1/admin/skills/${k.id}`, v.reason)
      await load()
    })
  return (
    <Paper p="md">
      <Group mb="sm" justify="space-between">
        <Group>
          <Text fw={600}>技能</Text>
          <MBadge color="gray">{items.filter((k) => k.enabled).length} 啟用</MBadge>
          <Text size="sm" c="dimmed">
            給助理的作法說明，用得上才讀；只有 platform_admin 能新增、修改、刪除
          </Text>
        </Group>
        <Group gap="xs">
          <Button size="xs" variant="default" component="label">
            上傳 SKILL.md
            <input type="file" accept=".md,text/markdown,text/plain" hidden onChange={(e) => (void upload(e.target.files?.[0]), (e.target.value = ''))} />
          </Button>
          <Button size="xs" onClick={() => void edit(null)}>
            新增技能
          </Button>
        </Group>
      </Group>
      <Table.ScrollContainer minWidth={800}>
        <Table highlightOnHover verticalSpacing="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>名稱</Table.Th>
              <Table.Th>什麼時候用</Table.Th>
              <Table.Th>工具</Table.Th>
              <Table.Th>助理</Table.Th>
              <Table.Th>誰可以使用</Table.Th>
              <Table.Th w={80}>狀態</Table.Th>
              <Table.Th>最後修改</Table.Th>
              <Table.Th></Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {items.map((k) => (
              <Table.Tr key={k.id} c={k.enabled ? undefined : 'dimmed'}>
                <Table.Td ff="monospace" fz="sm" style={{ whiteSpace: 'nowrap' }}>
                  {k.id}
                </Table.Td>
                <Table.Td>
                  {k.description}
                  <Text size="xs" c="dimmed">
                    作法 {k.body.length} 字
                  </Text>
                </Table.Td>
                <Table.Td>
                  {k.tools.length ? k.tools.join('、') : '—'}
                  {Object.entries(k.issues?.missing ?? {}).map(([agent, tools]) => (
                    <Text key={agent} size="xs" c="red">
                      {agent} 沒有 {tools.join('、')}
                    </Text>
                  ))}
                  {!!k.issues?.undeclared?.length && (
                    <Text size="xs" c="orange">
                      作法提到但沒勾：{k.issues.undeclared.join('、')}
                    </Text>
                  )}
                  {Object.entries(k.issues?.typos ?? {}).map(([word, tool]) => (
                    <Text key={word} size="xs" c="orange">
                      {word} 是不是 {tool}？
                    </Text>
                  ))}
                </Table.Td>
                <Table.Td>{k.agents.length ? k.agents.join('、') : '全部'}</Table.Td>
                <Table.Td>{k.allow_roles.length ? `限 ${k.allow_roles.join('、')}` : '所有人'}</Table.Td>
                <Table.Td>{k.enabled ? <Badge tone="ok">啟用</Badge> : <Badge tone="muted">停用</Badge>}</Table.Td>
                <Table.Td style={{ whiteSpace: 'nowrap' }}>
                  {when(k.updated_at)}
                  <Text size="xs" c="dimmed">
                    {nameOf(subjects, k.updated_by)}
                  </Text>
                </Table.Td>
                <Table.Td ta="right" style={{ whiteSpace: 'nowrap' }}>
                  <Button size="compact-xs" variant="subtle" onClick={() => void edit(k)}>
                    修改
                  </Button>
                  <Button size="compact-xs" variant="subtle" onClick={() => download(k)}>
                    下載
                  </Button>
                  <Button size="compact-xs" variant="subtle" color="red" onClick={() => void remove(k)}>
                    刪除
                  </Button>
                </Table.Td>
              </Table.Tr>
            ))}
            {!items.length && (
              <Table.Tr>
                <Table.Td colSpan={8} c="dimmed" ta="center">
                  還沒有技能
                </Table.Td>
              </Table.Tr>
            )}
          </Table.Tbody>
        </Table>
      </Table.ScrollContainer>
    </Paper>
  )
}

function APIKeys({ guard }: { guard: Guard }) {
  const [items, setItems] = useState<APIKey[]>([])
  const load = () => guard(async () => setItems(await every<APIKey>('/v1/admin/api-keys')))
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

// Answer quality: runs stored by `scripts/eval.py --publish`. Each row is compared with the latest
// baseline run of the same suite and kind; open one to read every case's answer next to the reference.
const pct = (v: number | null | undefined) => (v == null ? '—' : `${(v * 100).toFixed(0)}%`)
const Delta = ({ now, base, unit = '', scale = 1 }: { now?: number | null; base?: number | null; unit?: string; scale?: number }) => {
  if (now == null || base == null) return null
  const d = (now - base) * scale
  if (Math.abs(d) < 0.05) return null
  return (
    <Text span size="xs" c={d > 0 ? 'teal' : 'red'} ml={6}>
      {d > 0 ? '▲' : '▼'} {Math.abs(d).toFixed(unit ? 0 : 1)}
      {unit}
    </Text>
  )
}

function Quality({ guard, opts }: { guard: Guard; opts: Options }) {
  const [list, setList] = useState<EvalList & { suites: EvalSuite[] }>({ items: [], suites: [], next_cursor: null, month_cost_usd: 0, budget_usd: 0 })
  const [agentIds, setAgentIds] = useState<string[]>([])
  const items = list.items
  const [sel, setSel] = useState<{ run: EvalRun; base?: EvalRun } | null>(null)
  const [onlyFailed, setOnlyFailed] = useState('all')
  const [open, setOpen] = useState<string | null>(null)
  const PAGE = 50
  // reloads as many runs as are on screen, so a refresh does not fold the list back to one page
  const load = (n = Math.max(PAGE, items.length)) =>
    guard(async () => {
      const [runs, suites] = await Promise.all([
        api.admin.get<EvalList>(`/v1/admin/evals?limit=${Math.min(n, 500)}`),
        api.admin.get<Page<EvalSuite>>('/v1/admin/eval-suites?limit=500'),
      ])
      setList({ ...runs, suites: suites.items })
    })
  const more = () =>
    guard(async () => {
      const r = await api.admin.get<EvalList>(`/v1/admin/evals?limit=${PAGE}&cursor=${encodeURIComponent(list.next_cursor ?? '')}`)
      setList({ ...list, items: [...items, ...r.items], next_cursor: r.next_cursor })
    })
  useEffect(() => {
    void load()
    // the agents this user can use, as choices for a suite's linked agents
    api.agents().then(
      (r) => setAgentIds(r.agents.map((a) => a.id)),
      () => {},
    )
  }, [])
  const settings = (s: EvalSuite) =>
    guard(async () => {
      const v = await dialog.form({
        title: `題庫設定：${s.name}`,
        body: '要換題目，上傳同名的 CSV 即可，這裡的設定會保留。',
        confirmText: '儲存',
        fields: [
          { name: 'description', label: '說明', defaultValue: s.description, placeholder: '這份題庫在測什麼', autoFocus: true },
          {
            name: 'agents',
            label: '適用的 agent',
            hint: '不選 = 任何 agent 都能用這份題庫評測；選了之後，只能拿來評測這些 agent，在它們的「跑評測」會預先勾選',
            defaultValue: s.agents.join(', '),
            options: agentIds.map((id) => ({ value: id })),
            allowOther: true,
          },
          {
            name: 'allow_roles',
            label: '誰可以看和跑',
            hint: '不選 = 所有能進這個分頁的人（evaluator、platform_admin）；選了之後，只有具備其中任一角色的人和 platform_admin 看得到這份題庫與它的評測結果',
            defaultValue: s.allow_roles.join(', '),
            options: opts.roles.map((r) => ({ value: r.id, hint: r.description ?? undefined })),
            allowOther: true,
          },
        ],
      })
      if (!v) return
      await api.admin.send('PUT', `/v1/admin/eval-suites/${encodeURIComponent(s.name)}`, {
        description: v.description,
        agents: csv(v.agents),
        allow_roles: csv(v.allow_roles),
      })
      await load()
    })
  const download = (s: EvalSuite) =>
    guard(async () => {
      const r = await api.admin.get<{ csv: string }>(`/v1/admin/eval-suites/${encodeURIComponent(s.name)}`)
      const a = document.createElement('a')
      a.href = URL.createObjectURL(new Blob([r.csv], { type: 'text/csv' }))
      a.download = s.name + '.csv'
      a.click()
      URL.revokeObjectURL(a.href)
    })
  // while something is queued or running, keep the list fresh
  const busy = items.some((r) => r.status === 'queued' || r.status === 'running')
  useEffect(() => {
    if (!busy) return
    const t = setInterval(() => void load(), 5000)
    return () => clearInterval(t)
  }, [busy])
  const usd = (v: number | null | undefined) => (v == null ? '—' : `$${v.toFixed(4)}`)
  const overBudget = list.budget_usd > 0 && list.month_cost_usd >= list.budget_usd
  const upload = (file: File | undefined) =>
    guard(async () => {
      if (!file) return
      const name = file.name.replace(/\.csv$/i, '')
      await api.admin.send('PUT', `/v1/admin/eval-suites/${encodeURIComponent(name)}`, { csv: await file.text() })
      await load()
    })
  const dropSuite = (s: EvalSuite) =>
    guard(async () => {
      if (!(await dialog.confirm(`刪除題庫「${s.name}」`, '已完成的評測結果會保留。', { confirmText: '刪除', danger: true }))) return
      await api.admin.send('DELETE', `/v1/admin/eval-suites/${encodeURIComponent(s.name)}`, undefined)
      await load()
    })
  // cost of the last finished answer run of this suite, per question asked → estimate for the next one
  const estimate = (s: EvalSuite, repeat: number) => {
    const last = items.find((r) => r.suite === s.name && r.kind === 'answer' && r.status === 'done' && r.summary.cost_usd != null && r.summary.n)
    return last ? (last.summary.cost_usd! / (last.summary.n! * (last.meta.repeat ?? 1))) * s.cases * repeat : null
  }
  const run = (s: EvalSuite) =>
    guard(async () => {
      const e1 = estimate(s, 1)
      const v = await dialog.form({
        title: `跑評測：${s.name}（${s.cases} 題）`,
        body: (
          <>
            回答品質：每題真的問一次助理，再由評審模型打分，會花模型額度——
            {e1 == null ? '這份題庫還沒有花費紀錄，第一次跑完才估得出來。' : `依上次紀錄，每跑一輪約 ${usd(e1)}（重複 3 次約 ${usd(e1 * 3)}）。`}
            檢索召回：不經模型，只花查詢向量的費用（極小，不計入）。提問身分是評測 worker 的帳號，結果只反映該帳號看得到的文件。
            {list.budget_usd > 0 && ` 本月已用 ${usd(list.month_cost_usd)}／額度 ${usd(list.budget_usd)}。`}
          </>
        ),
        confirmText: '排入佇列',
        fields: [
          {
            name: 'kind',
            label: '類型',
            defaultValue: 'answer',
            single: true,
            options: [
              { value: 'answer', label: '回答品質', hint: 'LLM 評審打分，花額度' },
              { value: 'retrieval', label: '檢索召回', hint: '只看標註文件排第幾，結果固定' },
            ],
          },
          { name: 'repeat', label: '每題重複次數（1–5，回答品質用；取中位數降低雜訊）', defaultValue: '1', pattern: /^[1-5]$/ },
          s.agents.length
            ? {
                name: 'agent',
                label: '要問的 agent（回答品質用；這份題庫只適用這些）',
                required: true,
                defaultValue: s.agents[0],
                options: s.agents.map((id) => ({ value: id })),
              }
            : { name: 'agent', label: '要問的 agent（回答品質用；留空 = 文件助理）', placeholder: 'doc_assistant', pattern: /^[a-z][a-z0-9_]{0,63}$/ },
          { name: 'baseline', label: '存成基準線', defaultValue: '', options: [{ value: 'yes', label: '之後的評測都和這次比較' }] },
        ],
      })
      if (!v) return
      // one run per chosen agent
      for (const agent of s.agents.length ? csv(v.agent) : [v.agent])
        await api.admin.send('POST', '/v1/admin/evals/queue', {
          suite: s.name,
          agent,
          kind: csv(v.kind).includes('retrieval') ? 'retrieval' : 'answer',
          repeat: Number(v.repeat) || 1,
          baseline: v.baseline === 'yes',
        })
      await load()
    })
  const markBaseline = (r: EvalRun, on: boolean) =>
    guard(async () => {
      await api.admin.send('POST', `/v1/admin/evals/${r.id}/baseline`, { baseline: on })
      setSel(null)
      await load()
    })
  const cancel = (r: EvalRun) =>
    guard(async () => {
      await api.admin.send('POST', `/v1/admin/evals/${r.id}/cancel`, {})
      await load()
    })
  // latest baseline of the same suite and kind, other than the run itself (items are newest first)
  const baseOf = (r: EvalRun) => items.find((b) => b.baseline && b.status === 'done' && b.id !== r.id && b.suite === r.suite && b.kind === r.kind)
  const show = (r: EvalRun) =>
    guard(async () => {
      const b = baseOf(r)
      const [run, base] = await Promise.all([
        api.admin.get<EvalRun>(`/v1/admin/evals/${r.id}`),
        b ? api.admin.get<EvalRun>(`/v1/admin/evals/${b.id}`) : undefined,
      ])
      setOpen(null)
      setSel({ run, base })
    })
  const answer = sel?.run.kind === 'answer'
  const baseCase = Object.fromEntries((sel?.base?.results ?? []).map((c) => [c.id, c]))
  const failed = (c: EvalCase) => (answer ? !c.passed : (c['R@10'] ?? 0) < 1)
  const cases = (sel?.run.results ?? []).filter((c) => onlyFailed === 'all' || failed(c))
  return (
    <Paper p="md">
      <Group mb="sm">
        <Text fw={600}>問答品質</Text>
        <Text size="sm" c="dimmed">
          ▲▼ 是與同一題庫最近一次基準線的差距
        </Text>
        <Text size="sm" ml="auto" c={overBudget ? 'red' : undefined}>
          本月評測花費 {usd(list.month_cost_usd)}
          {list.budget_usd > 0 ? `／額度 ${usd(list.budget_usd)}` : '（未設額度）'}
        </Text>
      </Group>
      <Table verticalSpacing={6} mb="xs">
        <Table.Thead>
          <Table.Tr>
            <Table.Th>題庫</Table.Th>
            <Table.Th ta="right">題數</Table.Th>
            <Table.Th>適用的 agent</Table.Th>
            <Table.Th>誰可以看和跑</Table.Th>
            <Table.Th>更新</Table.Th>
            <Table.Th />
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {list.suites.map((s) => (
            <Table.Tr key={s.name}>
              <Table.Td>
                <Text size="sm" fw={500}>
                  {s.name}
                </Text>
                {s.description && (
                  <Text size="xs" c="dimmed">
                    {s.description}
                  </Text>
                )}
              </Table.Td>
              <Table.Td ta="right">{s.cases}</Table.Td>
              <Table.Td fz="sm" c={s.agents.length ? undefined : 'dimmed'}>
                {s.agents.join('、') || '任何 agent'}
              </Table.Td>
              <Table.Td fz="sm" c={s.allow_roles.length ? undefined : 'dimmed'}>
                {s.allow_roles.join('、') || '所有評測人員'}
              </Table.Td>
              <Table.Td fz="sm" style={{ whiteSpace: 'nowrap' }}>
                {when(s.updated_at)}
              </Table.Td>
              <Table.Td>
                <Group gap={4} justify="flex-end" wrap="nowrap">
                  <Button size="compact-xs" onClick={() => void run(s)} disabled={overBudget}>
                    跑評測
                  </Button>
                  <Button size="compact-xs" variant="default" onClick={() => void settings(s)}>
                    設定
                  </Button>
                  <Button size="compact-xs" variant="subtle" color="gray" onClick={() => void download(s)}>
                    下載
                  </Button>
                  <Button size="compact-xs" variant="subtle" color="red" onClick={() => void dropSuite(s)}>
                    刪除
                  </Button>
                </Group>
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
      <Group gap="xs" mb="md">
        <Button component="label" variant="default" size="compact-sm">
          ＋ 上傳題庫 CSV
          <input type="file" accept=".csv,text/csv" hidden onChange={(e) => (void upload(e.target.files?.[0]), (e.target.value = ''))} />
        </Button>
        <Text size="xs" c="dimmed">
          欄位：question,答案 或 TITLE,EXPECTED_ANSWER,THRESHOLD,SCORING_CRITERIA；檔名就是題庫名，上傳同名檔案會換掉題目
        </Text>
      </Group>
      <Table highlightOnHover verticalSpacing="sm">
        <Table.Thead>
          <Table.Tr>
            <Table.Th>題庫</Table.Th>
            <Table.Th>類型</Table.Th>
            <Table.Th>時間</Table.Th>
            <Table.Th ta="right">題數</Table.Th>
            <Table.Th ta="right">平均分／R@10</Table.Th>
            <Table.Th ta="right">通過率／全中率</Table.Th>
            <Table.Th ta="right">引用命中</Table.Th>
            <Table.Th ta="right">錯誤</Table.Th>
            <Table.Th ta="right">花費</Table.Th>
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {items.map((r) => {
            const s = r.summary
            const b = baseOf(r)?.summary
            const ans = r.kind === 'answer'
            if (r.status !== 'done')
              return (
                <Table.Tr key={r.id}>
                  <Table.Td>
                    {r.suite} {r.baseline && <Badge tone="muted">基準線</Badge>}
                  </Table.Td>
                  <Table.Td>{ans ? `回答${(r.params.repeat ?? 1) > 1 ? ` ×${r.params.repeat}` : ''}` : '檢索'}</Table.Td>
                  <Table.Td>{when(r.ran_at)}</Table.Td>
                  <Table.Td colSpan={5}>
                    {r.status === 'failed' ? (
                      <Badge tone="bad">失敗</Badge>
                    ) : r.status === 'running' ? (
                      <Badge tone="info">執行中</Badge>
                    ) : (
                      <Badge tone="warn">排隊中</Badge>
                    )}
                    <Text span size="sm" c="dimmed" ml="xs">
                      {r.status === 'failed'
                        ? r.error
                        : r.status === 'running'
                          ? `以 ${r.meta.run_as ?? '?'} 的身分提問中`
                          : '等待評測 worker 領取（沒有 worker 在跑就會一直排著）'}
                    </Text>
                  </Table.Td>
                  <Table.Td ta="right">
                    {r.status !== 'failed' && (
                      <Button size="compact-xs" variant="subtle" color="red" onClick={() => void cancel(r)}>
                        取消
                      </Button>
                    )}
                  </Table.Td>
                </Table.Tr>
              )
            return (
              <Table.Tr key={r.id} onClick={() => void show(r)} style={{ cursor: 'pointer' }}>
                <Table.Td>
                  {r.suite} {r.baseline && <Badge tone="muted">基準線</Badge>}
                  {r.meta.guard && (
                    <Badge tone={r.meta.guard.result === 'rolled_back' ? 'bad' : r.meta.guard.result === 'kept' ? 'ok' : 'muted'}>
                      {r.meta.guard.result === 'rolled_back'
                        ? `掉分，已退回 v${r.meta.guard.from_version}`
                        : r.meta.guard.result === 'kept'
                          ? '把關通過'
                          : r.meta.guard.result === 'no_reference'
                            ? '把關：舊版沒有分數可比'
                            : '把關：之後又改過'}
                    </Badge>
                  )}
                </Table.Td>
                <Table.Td>{ans ? `回答${(r.meta.repeat ?? 1) > 1 ? ` ×${r.meta.repeat}` : ''}` : '檢索'}</Table.Td>
                <Table.Td>{when(r.ran_at)}</Table.Td>
                <Table.Td ta="right">{s.n}</Table.Td>
                <Table.Td ta="right">
                  {ans ? s.mean_score : pct(s['R@10'])}
                  {ans ? <Delta now={s.mean_score} base={b?.mean_score} /> : <Delta now={s['R@10']} base={b?.['R@10']} unit="%" scale={100} />}
                </Table.Td>
                <Table.Td ta="right">
                  {pct(ans ? s.pass_rate : s['AE@10'])}
                  <Delta now={ans ? s.pass_rate : s['AE@10']} base={ans ? b?.pass_rate : b?.['AE@10']} unit="%" scale={100} />
                </Table.Td>
                <Table.Td ta="right">{ans ? pct(s.citation_recall) : '—'}</Table.Td>
                <Table.Td ta="right">{s.errors || ''}</Table.Td>
                <Table.Td
                  ta="right"
                  title={
                    ans && s.tokens_in != null
                      ? `助理 ${s.tokens_in} in / ${s.tokens_out} out；評審 ${s.judge_tokens_in} in / ${s.judge_tokens_out} out tokens`
                      : undefined
                  }
                >
                  {ans ? usd(s.cost_usd) : '—'}
                </Table.Td>
              </Table.Tr>
            )
          })}
        </Table.Tbody>
      </Table>
      {items.length === 0 && (
        <Text size="sm" c="dimmed" ta="center" py="lg">
          還沒有評測結果。上傳題庫後按「跑評測」，或用 scripts/eval.py &lt;題庫.csv&gt; --publish 從命令列上傳
        </Text>
      )}
      {list.next_cursor && (
        <Group justify="center" mt="sm">
          <Button variant="default" size="xs" onClick={() => void more()}>
            載入更多
          </Button>
        </Group>
      )}
      <Modal
        opened={!!sel}
        onClose={() => setSel(null)}
        size="90%"
        title={sel && `${sel.run.suite} · ${answer ? '回答品質' : '檢索召回'} · ${when(sel.run.ran_at)}`}
      >
        {sel && (
          <Stack gap="sm">
            <Group justify="space-between">
              <Text size="sm" c="dimmed">
                {answer
                  ? `agent ${sel.run.meta.agent ?? '?'}${sel.run.meta.agent_version ? ' v' + sel.run.meta.agent_version : ''} · 評審 ${sel.run.meta.judge ?? '?'}`
                  : '不經模型：題目直接送 search_docs，看標註文件排第幾'}
                {sel.run.meta.run_as ? ` · 提問身分 ${short(sel.run.meta.run_as, 12)}` : ''}
                {answer && sel.run.summary.cost_usd != null
                  ? ` · 花費 ${usd(sel.run.summary.cost_usd)}（助理 ${sel.run.summary.tokens_in}/${sel.run.summary.tokens_out}、評審 ${sel.run.summary.judge_tokens_in}/${sel.run.summary.judge_tokens_out} tokens）`
                  : ''}
                {sel.base ? ` · 對照基準線 ${when(sel.base.ran_at)}` : ' · 沒有基準線可對照'}
              </Text>
              <Button size="compact-xs" variant="default" ml="auto" onClick={() => void markBaseline(sel.run, !sel.run.baseline)}>
                {sel.run.baseline ? '取消基準線' : '設為基準線'}
              </Button>
              <SegmentedControl
                size="xs"
                value={onlyFailed}
                onChange={setOnlyFailed}
                data={[
                  { value: 'all', label: `全部 ${sel.run.results?.length ?? 0}` },
                  { value: 'failed', label: `未通過 ${(sel.run.results ?? []).filter(failed).length}` },
                ]}
              />
            </Group>
            <Table verticalSpacing="xs" highlightOnHover>
              <Table.Thead>
                <Table.Tr>
                  <Table.Th w={110}>id</Table.Th>
                  <Table.Th>問題</Table.Th>
                  <Table.Th ta="right" w={110}>
                    {answer ? '分數' : 'R@10'}
                  </Table.Th>
                  <Table.Th w={70}>結果</Table.Th>
                  <Table.Th>{answer ? '評審意見' : '標註文件 → 名次'}</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {cases.map((c) => (
                  <Fragment key={c.id}>
                    <Table.Tr onClick={() => setOpen(open === c.id ? null : c.id)} style={{ cursor: 'pointer' }}>
                      <Table.Td ff="monospace" fz="xs">
                        {c.id}
                      </Table.Td>
                      <Table.Td>{c.question}</Table.Td>
                      <Table.Td ta="right">
                        {answer ? c.score : pct(c['R@10'])}
                        {answer ? (
                          <Delta now={c.score} base={baseCase[c.id]?.score} unit=" " />
                        ) : (
                          <Delta now={c['R@10']} base={baseCase[c.id]?.['R@10']} unit="%" scale={100} />
                        )}
                        {answer && (c.scores?.length ?? 0) > 1 && (
                          <Text size="xs" c="dimmed">
                            {c.scores!.join(' / ')}
                          </Text>
                        )}
                      </Table.Td>
                      <Table.Td>{failed(c) ? <Badge tone="bad">未過</Badge> : <Badge tone="ok">通過</Badge>}</Table.Td>
                      <Table.Td fz="sm">
                        {answer
                          ? (c.error ?? c.explanation)
                          : Object.entries(c.ranks ?? {})
                              .map(([t, rk]) => `${short(t, 28)} → ${rk ?? '未進前 20 段'}`)
                              .join('；')}
                      </Table.Td>
                    </Table.Tr>
                    {open === c.id && (
                      <Table.Tr>
                        <Table.Td colSpan={5} bg="var(--mantine-color-default-hover)">
                          {answer ? (
                            <Group align="flex-start" grow gap="lg">
                              <Stack gap={4}>
                                <Text size="xs" c="dimmed">
                                  系統回答（引用 {c.expected_hit}/{c.expected_total}；{c.total_ms} ms；工具 {(c.tools ?? []).join(' → ') || '無'}）
                                </Text>
                                <Text size="sm" style={{ whiteSpace: 'pre-wrap' }}>
                                  {c.answer || '（空白）'}
                                </Text>
                                {(c.cited_titles ?? []).map((t) => (
                                  <Mono key={t}>{t}</Mono>
                                ))}
                              </Stack>
                              <Stack gap={4}>
                                <Text size="xs" c="dimmed">
                                  參考答案（門檻 {c.threshold}）
                                </Text>
                                <Text size="sm" style={{ whiteSpace: 'pre-wrap' }}>
                                  {c.expected}
                                </Text>
                                {(c.issues ?? []).map((i) => (
                                  <Text key={i} size="xs" c="red">
                                    • {i}
                                  </Text>
                                ))}
                              </Stack>
                            </Group>
                          ) : (
                            <Stack gap={2}>
                              <Text size="xs" c="dimmed">
                                實際排在前面的文件
                              </Text>
                              {(c.docs ?? []).map((d, i) => (
                                <Mono key={d}>{`${i + 1}. ${d}`}</Mono>
                              ))}
                            </Stack>
                          )}
                        </Table.Td>
                      </Table.Tr>
                    )}
                  </Fragment>
                ))}
              </Table.Tbody>
            </Table>
          </Stack>
        )}
      </Modal>
    </Paper>
  )
}

const iso = (d: Date) => d.toISOString().slice(0, 16)
const outcomeTone = (o: string) => (o === 'success' ? 'ok' : o === 'denied' ? 'bad' : 'warn') as 'ok' | 'bad' | 'warn'

function Audit({ guard, subjects }: { guard: Guard; subjects: Subject[] }) {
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
              <Table.Th>操作者</Table.Th>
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
                  <Table.Td fz="xs" title={e.actor_id} style={{ whiteSpace: 'nowrap' }}>
                    {nameOf(subjects, e.actor_id)}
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
              <Table.Th>操作者</Table.Th>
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
                  <Table.Td fz="xs" title={c.actor_id} style={{ whiteSpace: 'nowrap' }}>
                    {nameOf(subjects, c.actor_id)}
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
