import { useEffect, useState } from 'react'
import { Alert, Badge, Button, Group, Paper, Pill, Stack, Switch, Table, Text, TextInput, Title, Tooltip, TreeSelect, type TreeNodeData } from '@mantine/core'
import { Check, X } from 'lucide-react'
import { api, ApiError, type Concept, type MyDocument } from './api'
import { Badge as Tone, classification, dialog } from './ui'

// 我的文件: every document the user can read, with its ontology labels.
// Manual labels narrow the agent's search; suggested ones (dashed) came from
// the ingest model and do nothing until accepted here. Labels are not
// permissions — the ACL column is read-only on this page.

const errText = (e: unknown) => (e instanceof ApiError ? `${e.problem.reason_code ?? e.problem.status}: ${e.problem.detail ?? ''}` : String(e))
const when = (s: string) => new Date(s).toLocaleString(undefined, { dateStyle: 'short', timeStyle: 'short' })
const csv = (s: string) =>
  s
    .split(/[,\s]+/)
    .map((x) => x.trim())
    .filter(Boolean)

// concepts (ordered by path) → Mantine tree
function toTree(concepts: Concept[], count: (id: string) => number): TreeNodeData[] {
  const byPath = new Map<string, TreeNodeData>()
  const roots: TreeNodeData[] = []
  for (const c of concepts) {
    const node: TreeNodeData = { value: c.id, label: `${c.label} (${count(c.id)})`, children: [] }
    byPath.set(c.path, node)
    const parent = c.path.includes('.') ? byPath.get(c.path.slice(0, c.path.lastIndexOf('.'))) : undefined
    ;(parent ? parent.children! : roots).push(node)
  }
  const prune = (ns: TreeNodeData[]) => ns.forEach((n) => (n.children!.length ? prune(n.children!) : delete n.children))
  prune(roots)
  return roots
}

export default function Docs() {
  const [docs, setDocs] = useState<MyDocument[]>([])
  const [concepts, setConcepts] = useState<Concept[]>([])
  const [q, setQ] = useState('')
  const [concept, setConcept] = useState<string | null>(null) // filter: parents include their subtree
  const [unlabelled, setUnlabelled] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const byId = Object.fromEntries(concepts.map((c) => [c.id, c]))
  const load = async () => {
    try {
      const [d, c] = await Promise.all([api.myDocuments(), api.concepts()])
      setDocs(d.items)
      setConcepts(c.items)
    } catch (e) {
      setError(errText(e))
    }
  }
  useEffect(() => void load(), [])

  const manual = (d: MyDocument) => d.labels.filter((l) => l.source === 'manual').map((l) => l.concept_id)
  const suggested = (d: MyDocument) => d.labels.filter((l) => l.source === 'suggested').map((l) => l.concept_id)
  const save = async (d: MyDocument, ids: string[], dismiss: string[] = []) => {
    // optimistic: the row updates immediately, the reload only confirms
    setDocs((prev) =>
      prev.map((x) =>
        x.doc_id !== d.doc_id
          ? x
          : {
              ...x,
              labels: [
                ...ids.map((id) => ({ concept_id: id, source: 'manual' as const })),
                ...x.labels.filter((l) => l.source === 'suggested' && !ids.includes(l.concept_id) && !dismiss.includes(l.concept_id)),
              ],
            },
      ),
    )
    try {
      await api.setLabels(d.doc_id, ids, dismiss)
      await load()
    } catch (e) {
      setError(errText(e))
    }
  }
  const edit = async (d: MyDocument) => {
    const v = await dialog.form({
      title: '標記主題',
      body: (
        <>
          <div>{d.title || d.s3_key}</div>
          <Text size="xs" ff="monospace" c="dimmed">
            {d.s3_key}
          </Text>
        </>
      ),
      confirmText: '儲存',
      fields: [
        {
          name: 'ids',
          label: '概念',
          defaultValue: manual(d).join(', '),
          options: concepts.map((c) => ({ value: c.id, label: c.label, hint: c.path.includes('.') ? c.path : c.synonyms.join('、') || undefined })),
          hint: '勾選後 Agent 搜尋這些主題時會優先縮小到這份文件；只有管理員認證過的概念可選',
        },
      ],
    })
    if (!v) return
    await save(d, csv(v.ids))
  }
  const accept = (d: MyDocument, id: string) => save(d, [...manual(d), id])
  const acceptAll = (d: MyDocument) => save(d, [...manual(d), ...suggested(d)])
  const dismiss = (d: MyDocument, id: string) => save(d, manual(d), [id])
  const remove = (d: MyDocument, id: string) =>
    save(
      d,
      manual(d).filter((x) => x !== id),
    )

  const under = (d: MyDocument, id: string) => {
    const root = byId[id]?.path
    return !!root && d.labels.some((l) => l.source === 'manual' && (byId[l.concept_id]?.path === root || byId[l.concept_id]?.path.startsWith(root + '.')))
  }
  const countUnder = (id: string) => docs.filter((d) => under(d, id)).length
  const shown = docs.filter(
    (d) =>
      (!q || (d.title ?? '').includes(q) || d.s3_key.includes(q) || d.labels.some((l) => (byId[l.concept_id]?.label ?? l.concept_id).includes(q))) &&
      (!concept || under(d, concept)) &&
      (!unlabelled || !d.labels.some((l) => l.source === 'manual')),
  )
  const filtering = !!(concept || unlabelled || q)

  return (
    <Stack className="page" p="lg" gap="md">
      <Title order={2}>我的文件</Title>
      {error && (
        <Alert color="red" withCloseButton onClose={() => setError(null)}>
          {error}
        </Alert>
      )}
      <Paper p="md">
        <Group mb="sm" gap="sm" wrap="wrap">
          <Text fw={600}>看得到的文件</Text>
          <Badge color="gray">{docs.length}</Badge>
          {filtering && <Badge color="blue">{shown.length} 符合</Badge>}
          <span style={{ flex: 1 }} />
          <TreeSelect
            w={260}
            size="sm"
            data={toTree(concepts, countUnder)}
            value={concept}
            onChange={(v) => setConcept((v as string | null) ?? null)}
            placeholder="全部主題"
            clearable
            searchable
            expandOnClick
            defaultExpandAll
            nothingFoundMessage="沒有符合的主題"
          />
          <Switch size="sm" label="未標記" checked={unlabelled} onChange={(e) => setUnlabelled(e.currentTarget.checked)} />
          <TextInput size="sm" w={220} placeholder="搜尋標題 / 路徑 / 主題" value={q} onChange={(e) => setQ(e.currentTarget.value)} />
        </Group>
        {concepts.length === 0 && (
          <Text size="sm" c="dimmed" ta="center" py="lg">
            管理員尚未認證任何概念；認證後才能標記。
          </Text>
        )}
        <Table highlightOnHover verticalSpacing="sm" className="docs-table">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>文件</Table.Th>
              <Table.Th w={140}>權限</Table.Th>
              <Table.Th>主題標籤</Table.Th>
              <Table.Th w={130}>更新</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {shown.map((d) => (
              <Table.Tr key={d.doc_id}>
                <Table.Td title={d.doc_id}>
                  <Group gap={6} wrap="nowrap">
                    <div>{d.title || '—'}</div>
                    {d.classification !== 'internal' && (
                      <Tooltip label={classification[d.classification].hint} withArrow>
                        <span>
                          <Tone tone={classification[d.classification].tone}>{classification[d.classification].label}</Tone>
                        </span>
                      </Tooltip>
                    )}
                  </Group>
                  <Text size="xs" ff="monospace" c="dimmed">
                    {d.s3_key}
                  </Text>
                </Table.Td>
                <Table.Td>
                  <Text size="xs">
                    {[...d.allow_depts.map((x) => `部門 ${x}`), ...(d.allow_users.length ? [`${d.allow_users.length} 位使用者`] : [])].join('、') || '—'}
                  </Text>
                </Table.Td>
                <Table.Td>
                  <Group gap={6}>
                    {d.labels.map((l) =>
                      l.source === 'manual' ? (
                        <Pill
                          key={l.concept_id}
                          withRemoveButton
                          onRemove={() => remove(d, l.concept_id)}
                          onClick={() => setConcept(l.concept_id)}
                          style={{ cursor: 'pointer' }}
                        >
                          {byId[l.concept_id]?.label ?? l.concept_id}
                        </Pill>
                      ) : (
                        <Pill key={l.concept_id} className="pill-suggested">
                          <Group gap={4} wrap="nowrap">
                            {byId[l.concept_id]?.label ?? l.concept_id}
                            <Check size={12} style={{ cursor: 'pointer' }} onClick={() => accept(d, l.concept_id)} />
                            <X size={12} style={{ cursor: 'pointer' }} onClick={() => dismiss(d, l.concept_id)} />
                          </Group>
                        </Pill>
                      ),
                    )}
                    {suggested(d).length > 1 && (
                      <Button size="compact-xs" variant="subtle" onClick={() => acceptAll(d)}>
                        全部接受
                      </Button>
                    )}
                    <Button size="compact-xs" variant="subtle" onClick={() => edit(d)} disabled={concepts.length === 0}>
                      {d.labels.length ? '編輯' : '＋ 標記'}
                    </Button>
                  </Group>
                </Table.Td>
                <Table.Td>
                  <Text size="sm">{when(d.updated_at)}</Text>
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
        {shown.length === 0 && docs.length > 0 && (
          <Text size="sm" c="dimmed" ta="center" py="lg">
            沒有符合的文件
          </Text>
        )}
      </Paper>
    </Stack>
  )
}
