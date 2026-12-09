import { Fragment, useEffect, useState } from 'react'
import { Alert, Badge, Box, Button, Code, Group, Modal, Paper, SimpleGrid, Stack, Table, Text, Title } from '@mantine/core'
import { api, ApiError } from './api'

// 可觀測性 (P24): our own view over Langfuse. Every chat turn is already exported as an OTel trace;
// authz reads it back from Langfuse's API (GET /v1/admin/traces) and shapes it per turn — which LLM and
// tool calls it made, how long each took, tokens and cost. Needs the developer or platform_admin role.
type Child = { depth: number; label: string; service?: string; at_ms: number; ms: number; self_ms: number }
type Step = {
  id: string
  type: 'llm' | 'tool'
  name?: string
  ms: number
  tokens_in?: number
  tokens_out?: number
  cost_usd?: number
  calls?: string[]
  at_ms: number
  args?: string
  status?: string
  result_chars?: number
}
type Trace = {
  trace_id: string
  trace_url?: string
  user_id: string
  user_name: string | null
  chat_id: string
  agent_id: string
  started_at: string
  duration_ms: number
  model: string
  tokens_in: number
  tokens_out: number
  cost_usd: number | null
  failed: boolean
  question: string
  steps: Step[]
}

const usd = (v: number | null | undefined) => (v == null ? '—' : `$${v.toFixed(4)}`)
const secs = (ms: number) => (ms >= 1000 ? `${(ms / 1000).toFixed(1)} s` : `${ms} ms`)
const num = (n: number) => n.toLocaleString()
const when = (s: string) => new Date(s).toLocaleString(undefined, { dateStyle: 'short', timeStyle: 'medium' })
const median = (xs: number[]) => (xs.length ? [...xs].sort((a, b) => a - b)[Math.floor(xs.length / 2)] : 0)

function Tile({ label, value, hint }: { label: string; value: string; hint?: string }) {
  return (
    <Paper p="md">
      <Text size="xs" c="dimmed">
        {label}
      </Text>
      <Text fz={22} fw={600}>
        {value}
      </Text>
      {hint && (
        <Text size="xs" c="dimmed">
          {hint}
        </Text>
      )}
    </Paper>
  )
}

export default function Observe() {
  const [items, setItems] = useState<Trace[]>([])
  const [chat, setChat] = useState('')
  const [sel, setSel] = useState<Trace | null>(null)
  const [error, setError] = useState<string | null>(null)
  // what happened inside a step, fetched per trace the first time one of its steps is unfolded
  const [inner, setInner] = useState<Record<string, Record<string, Child[]>>>({})
  const [open, setOpen] = useState<Set<string>>(new Set())
  const toggle = async (t: Trace, s: Step) => {
    const next = new Set(open)
    if (next.has(s.id)) next.delete(s.id)
    else next.add(s.id)
    setOpen(next)
    if (inner[t.trace_id]) return
    try {
      const d = await api.admin.get<{ steps: Record<string, Child[]> }>(`/v1/admin/traces/${t.trace_id}`)
      setInner((m) => ({ ...m, [t.trace_id]: d.steps }))
    } catch (e) {
      setError(e instanceof ApiError ? `${e.problem.reason_code ?? e.problem.status}: ${e.problem.detail ?? ''}` : String(e))
    }
  }
  const load = async () => {
    setError(null)
    try {
      setItems((await api.admin.get<{ items: Trace[] }>(`/v1/admin/traces${chat ? `?chat_id=${encodeURIComponent(chat)}` : ''}`)).items)
    } catch (e) {
      setError(e instanceof ApiError ? `${e.problem.reason_code ?? e.problem.status}: ${e.problem.detail ?? ''}（需要 developer 或 platform_admin 角色）` : String(e))
    }
  }
  useEffect(() => void load(), [chat])

  const llm = (t: Trace) => t.steps.filter((s) => s.type === 'llm')
  const tools = (t: Trace) => t.steps.filter((s) => s.type === 'tool')
  const cost = items.reduce((a, t) => a + (t.cost_usd ?? 0), 0)
  // where the time and tokens go, per tool, over what is loaded
  const byTool = Object.entries(
    items
      .flatMap(tools)
      .reduce<Record<string, { n: number; ms: number; chars: number; bad: number }>>((a, s) => {
        const k = (a[s.name ?? '?'] ??= { n: 0, ms: 0, chars: 0, bad: 0 })
        k.n++
        k.ms += s.ms
        k.chars += s.result_chars ?? 0
        if (s.status !== 'ok') k.bad++
        return a
      }, {}),
  ).sort((a, b) => b[1].ms - a[1].ms)
  const total = sel ? Math.max(sel.duration_ms, 1) : 1

  return (
    <Stack className="page" p="lg" gap="md">
      <Group justify="space-between">
        <Title order={2}>可觀測性</Title>
        <Group gap="xs">
          {chat && (
            <Button variant="light" size="compact-sm" onClick={() => setChat('')}>
              對話 {chat.slice(0, 8)}… ✕
            </Button>
          )}
          <Button variant="default" size="compact-sm" onClick={() => void load()}>
            重新整理
          </Button>
        </Group>
      </Group>
      {error && <Alert color="red">{error}</Alert>}
      <SimpleGrid cols={{ base: 2, md: 5 }}>
        <Tile label={chat ? '這個對話的輪數' : '最近的對話輪數'} value={num(items.length)} hint={`${new Set(items.map((t) => t.chat_id)).size} 個對話`} />
        <Tile label="每輪耗時（中位數）" value={secs(median(items.map((t) => t.duration_ms)))} hint={`最慢 ${secs(Math.max(0, ...items.map((t) => t.duration_ms)))}`} />
        <Tile label="每輪輸入 token（中位數）" value={num(median(items.map((t) => t.tokens_in)))} hint={`最多 ${num(Math.max(0, ...items.map((t) => t.tokens_in)))}`} />
        <Tile label="花費合計" value={usd(cost)} hint={items.length ? `每輪平均 ${usd(cost / items.length)}` : undefined} />
        <Tile label="失敗" value={num(items.filter((t) => t.failed).length)} hint="trace 標為 ERROR" />
      </SimpleGrid>
      {byTool.length > 0 && (
        <Paper p="md">
          <Text fw={600} mb="xs">
            工具
          </Text>
          <Table verticalSpacing={4}>
            <Table.Thead>
              <Table.Tr>
                <Table.Th>工具</Table.Th>
                <Table.Th ta="right">呼叫次數</Table.Th>
                <Table.Th ta="right">平均耗時</Table.Th>
                <Table.Th ta="right">平均回傳字數</Table.Th>
                <Table.Th ta="right">非 ok</Table.Th>
              </Table.Tr>
            </Table.Thead>
            <Table.Tbody>
              {byTool.map(([name, v]) => (
                <Table.Tr key={name}>
                  <Table.Td ff="monospace" fz="sm">
                    {name}
                  </Table.Td>
                  <Table.Td ta="right">{v.n}</Table.Td>
                  <Table.Td ta="right">{secs(Math.round(v.ms / v.n))}</Table.Td>
                  <Table.Td ta="right">{num(Math.round(v.chars / v.n))}</Table.Td>
                  <Table.Td ta="right">{v.bad || ''}</Table.Td>
                </Table.Tr>
              ))}
            </Table.Tbody>
          </Table>
        </Paper>
      )}
      <Paper p="md">
        <Table highlightOnHover verticalSpacing="xs">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>時間</Table.Th>
              <Table.Th>使用者</Table.Th>
              <Table.Th>助理</Table.Th>
              <Table.Th>問題</Table.Th>
              <Table.Th ta="right">耗時</Table.Th>
              <Table.Th ta="right">LLM</Table.Th>
              <Table.Th>工具</Table.Th>
              <Table.Th ta="right">token 入／出</Table.Th>
              <Table.Th ta="right">花費</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {items.map((t) => (
              <Table.Tr key={t.trace_id} onClick={() => setSel(t)} style={{ cursor: 'pointer' }}>
                <Table.Td fz="sm">{when(t.started_at)}</Table.Td>
                <Table.Td fz="sm">{t.user_name ?? t.user_id.slice(0, 8)}</Table.Td>
                <Table.Td fz="sm">{t.agent_id}</Table.Td>
                <Table.Td fz="sm" maw={320} style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                  {t.failed && (
                    <Badge color="red" size="xs" mr={6}>
                      失敗
                    </Badge>
                  )}
                  {t.question}
                </Table.Td>
                <Table.Td ta="right">{secs(t.duration_ms)}</Table.Td>
                <Table.Td ta="right">{llm(t).length}</Table.Td>
                <Table.Td fz="xs" ff="monospace">
                  {tools(t)
                    .map((s) => s.name)
                    .join(' → ')}
                </Table.Td>
                <Table.Td ta="right">
                  {num(t.tokens_in)}／{num(t.tokens_out)}
                </Table.Td>
                <Table.Td ta="right">{usd(t.cost_usd)}</Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
        {items.length === 0 && !error && (
          <Text size="sm" c="dimmed" ta="center" py="lg">
            Langfuse 裡還沒有對話紀錄。和助理對話一輪，約半分鐘後重新整理
          </Text>
        )}
      </Paper>
      <Modal opened={!!sel} onClose={() => setSel(null)} size="80%" title={sel && `${sel.agent_id} · ${when(sel.started_at)} · ${secs(sel.duration_ms)} · ${usd(sel.cost_usd)}`}>
        {sel && (
          <Stack gap="sm">
            <Text size="sm">{sel.question}</Text>
            <Group gap="xs">
              <Text size="xs" c="dimmed">
                {sel.user_name ?? sel.user_id} · 模型 {sel.model} · token {num(sel.tokens_in)} 入／{num(sel.tokens_out)} 出 · trace {sel.trace_id}
              </Text>
              {sel.trace_url && (
                <Button component="a" href={sel.trace_url} target="_blank" rel="noreferrer" variant="subtle" size="compact-xs">
                  在 Langfuse 開啟
                </Button>
              )}
              <Button
                variant="subtle"
                size="compact-xs"
                onClick={() => {
                  setChat(sel.chat_id)
                  setSel(null)
                }}
              >
                只看這個對話
              </Button>
            </Group>
            <Table verticalSpacing="xs">
              <Table.Thead>
                <Table.Tr>
                  <Table.Th w={52}>#</Table.Th>
                  <Table.Th w={170}>步驟</Table.Th>
                  <Table.Th w="30%">耗時</Table.Th>
                  <Table.Th ta="right">token 入／出</Table.Th>
                  <Table.Th ta="right">花費</Table.Th>
                  <Table.Th>內容</Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {sel.steps.map((s, i) => (
                  <Fragment key={i}>
                    <Table.Tr onClick={() => void toggle(sel, s)} style={{ cursor: 'pointer' }} title="點一下展開／收合這一步的內部細項">
                      <Table.Td c="dimmed" style={{ whiteSpace: 'nowrap' }}>
                        {open.has(s.id) ? '▾' : '▸'} {i + 1}
                      </Table.Td>
                      <Table.Td>
                        <Badge variant="light" color={s.type === 'llm' ? 'blue' : s.status === 'ok' ? 'teal' : 'red'} mr={6}>
                          {s.type === 'llm' ? 'LLM' : '工具'}
                        </Badge>
                        <Text span size="sm" ff="monospace">
                          {s.type === 'llm' ? '' : s.name}
                        </Text>
                      </Table.Td>
                      <Table.Td>
                        <Group gap="xs" wrap="nowrap">
                          <Box w="70%" h={8} pos="relative" bg="var(--mantine-color-default-hover)" style={{ borderRadius: 4 }}>
                            <Box pos="absolute" h={8} left={`${Math.min(98, (s.at_ms / total) * 100)}%`} w={`${Math.max(2, (s.ms / total) * 100)}%`} bg={s.type === 'llm' ? 'blue.5' : 'teal.5'} style={{ borderRadius: 4 }} />
                          </Box>
                          <Text size="xs" style={{ whiteSpace: 'nowrap' }}>
                            {secs(s.ms)}
                          </Text>
                        </Group>
                      </Table.Td>
                      <Table.Td ta="right">{s.type === 'llm' ? `${num(s.tokens_in ?? 0)}／${num(s.tokens_out ?? 0)}` : ''}</Table.Td>
                      <Table.Td ta="right">{s.type === 'llm' ? usd(s.cost_usd) : ''}</Table.Td>
                      <Table.Td fz="sm">
                        {s.type === 'llm'
                          ? s.calls?.length
                            ? `決定呼叫 ${s.calls.join('、')}`
                            : '寫出回答'
                          : `${s.status} · 回傳 ${num(s.result_chars ?? 0)} 字`}
                      </Table.Td>
                    </Table.Tr>
                    {open.has(s.id) &&
                      (inner[sel.trace_id]?.[s.id] ?? []).map((c, k) => (
                        <Table.Tr key={k} bg="var(--mantine-color-default-hover)">
                          <Table.Td />
                          <Table.Td colSpan={1} pl={12 + c.depth * 14} fz="xs" c="dimmed">
                            {c.service}
                          </Table.Td>
                          <Table.Td>
                            <Group gap="xs" wrap="nowrap">
                              <Box w="70%" h={5} pos="relative">
                                <Box pos="absolute" h={5} left={`${Math.min(98, (c.at_ms / total) * 100)}%`} w={`${Math.max(1, (c.ms / total) * 100)}%`} bg="gray.5" style={{ borderRadius: 3 }} />
                              </Box>
                              <Text size="xs" style={{ whiteSpace: 'nowrap' }}>
                                {secs(c.ms)}
                              </Text>
                            </Group>
                          </Table.Td>
                          <Table.Td colSpan={3} fz="xs" ff="monospace" pl={c.depth * 14}>
                            {c.label}
                            {c.self_ms !== c.ms && c.self_ms > 0 && (
                              <Text span size="xs" c="dimmed" ff="sans-serif">
                                {'　'}其中自身 {secs(c.self_ms)}
                              </Text>
                            )}
                          </Table.Td>
                        </Table.Tr>
                      ))}
                    {open.has(s.id) && inner[sel.trace_id] && (inner[sel.trace_id][s.id] ?? []).length === 0 && (
                      <Table.Tr bg="var(--mantine-color-default-hover)">
                        <Table.Td />
                        <Table.Td colSpan={5} fz="xs" c="dimmed">
                          這一步沒有更細的紀錄
                        </Table.Td>
                      </Table.Tr>
                    )}
                    {s.args && (
                      <Table.Tr>
                        <Table.Td />
                        <Table.Td colSpan={5} pt={0}>
                          <Code block fz="xs">
                            {s.args}
                          </Code>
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
    </Stack>
  )
}
