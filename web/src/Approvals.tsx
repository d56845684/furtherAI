import { useEffect, useState } from 'react'
import { Alert, Button, Code, Group, Paper, Stack, Table, Text, Title } from '@mantine/core'
import { ClipboardCheck } from 'lucide-react'
import { api, ApiError, useToolTitles, type Approval } from './api'
import { Badge, dialog } from './ui'

// 待核准 (P16): high-risk calls above a tool's second_approver_above wait here
// after the requester confirmed. Anyone sees their own requests; a user with
// one of the tool's approver_roles also sees what they can decide. The
// justification is mandatory — it becomes the audit reason for someone else's
// write. The LLM is never in this path.

const errText = (e: unknown) => (e instanceof ApiError ? `${e.problem.reason_code ?? e.problem.status}: ${e.problem.detail ?? ''}` : String(e))
const when = (s?: string) => (s ? new Date(s).toLocaleString(undefined, { dateStyle: 'short', timeStyle: 'short' }) : '—')
const tone: Record<Approval['status'], Parameters<typeof Badge>[0]['tone']> = {
  pending: 'muted',
  confirmed: 'info',
  awaiting_approver: 'warn',
  executed: 'ok',
  rejected: 'bad',
  expired: 'muted',
  failed: 'bad',
}
const label: Record<Approval['status'], string> = {
  pending: '等待申請人確認',
  confirmed: '已確認',
  awaiting_approver: '等待核准',
  executed: '已執行',
  rejected: '已拒絕',
  expired: '已過期',
  failed: '失敗',
}

export default function Approvals() {
  const [items, setItems] = useState<Approval[]>([])
  const titles = useToolTitles()
  const [error, setError] = useState<string | null>(null)
  const load = () =>
    api
      .approvals()
      .then((r) => setItems(r.items))
      .catch((e) => setError(errText(e)))
  useEffect(() => void load(), [])

  const decide = async (a: Approval, decision: 'approve' | 'reject') => {
    const v = await dialog.form({
      title: decision === 'approve' ? `核准執行 ${titles[a.tool] ?? a.tool}` : `拒絕 ${titles[a.tool] ?? a.tool}`,
      body: (
        <Text size="sm">
          申請人 {a.subject_name}
          {a.amount != null && <>，金額 {a.amount.toLocaleString()}</>}
          {a.justification && <>，理由：「{a.justification}」</>}。核准後會以申請人的權限立即執行，並以你為稽核上的執行者。
        </Text>
      ),
      confirmText: decision === 'approve' ? '核准並執行' : '拒絕',
      danger: decision === 'approve',
      fields: [{ name: 'why', label: '核准理由', placeholder: '會寫進稽核紀錄，例如：FIN-42 客戶流失補償', required: true, multiline: true, autoFocus: true }],
    })
    if (!v) return
    setError(null)
    try {
      await api.decide(a.id, decision, v.why)
      await load()
    } catch (e) {
      setError(errText(e))
      await load()
    }
  }

  const todo = items.filter((a) => a.can_decide)
  const rest = items.filter((a) => !a.can_decide)
  return (
    <Stack className="page" p="lg" gap="md">
      <Group gap="xs">
        <ClipboardCheck size={22} />
        <Title order={2}>待核准</Title>
      </Group>
      {error && (
        <Alert color="red" withCloseButton onClose={() => setError(null)}>
          {error}
        </Alert>
      )}
      <Paper withBorder p="md">
        <Text fw={600} mb="xs">
          等你核准（{todo.length}）
        </Text>
        {todo.length === 0 ? (
          <Text size="sm" c="dimmed">
            目前沒有需要你核准的高風險操作。
          </Text>
        ) : (
          <Rows items={todo} onDecide={decide} />
        )}
      </Paper>
      <Paper withBorder p="md">
        <Text fw={600} mb="xs">
          我的申請與歷史
        </Text>
        {rest.length === 0 ? (
          <Text size="sm" c="dimmed">
            還沒有高風險操作的紀錄。
          </Text>
        ) : (
          <Rows items={rest} />
        )}
      </Paper>
    </Stack>
  )
}

function Rows({ items, onDecide }: { items: Approval[]; onDecide?: (a: Approval, d: 'approve' | 'reject') => void }) {
  const titles = useToolTitles()
  return (
    <Table.ScrollContainer minWidth={720}>
      <Table verticalSpacing="xs" fz="sm">
        <Table.Thead>
          <Table.Tr>
            <Table.Th>時間</Table.Th>
            <Table.Th>工具</Table.Th>
            <Table.Th>申請人</Table.Th>
            <Table.Th>參數</Table.Th>
            <Table.Th>狀態</Table.Th>
            <Table.Th>核准人</Table.Th>
            {onDecide && <Table.Th />}
          </Table.Tr>
        </Table.Thead>
        <Table.Tbody>
          {items.map((a) => (
            <Table.Tr key={a.id}>
              <Table.Td style={{ whiteSpace: 'nowrap' }}>{when(a.requested_at)}</Table.Td>
              <Table.Td>
                {titles[a.tool] && <Text size="sm">{titles[a.tool]}</Text>}
                <Code>{a.tool}</Code>
              </Table.Td>
              <Table.Td>{a.subject_name}</Table.Td>
              <Table.Td>
                <Code block fz="xs" style={{ maxWidth: 320, overflow: 'hidden', textOverflow: 'ellipsis' }}>
                  {JSON.stringify(a.args)}
                </Code>
                {a.justification && (
                  <Text size="xs" c="dimmed">
                    申請理由：{a.justification}
                  </Text>
                )}
              </Table.Td>
              <Table.Td>
                <Badge tone={tone[a.status]}>{label[a.status]}</Badge>
                {a.status === 'awaiting_approver' && (
                  <Text size="xs" c="dimmed">
                    有效至 {when(a.expires_at)}
                  </Text>
                )}
              </Table.Td>
              <Table.Td>
                {a.approver_id ? (
                  <>
                    <Text size="sm">{a.approver_id}</Text>
                    {a.approver_justification && (
                      <Text size="xs" c="dimmed">
                        {a.approver_justification}
                      </Text>
                    )}
                  </>
                ) : (
                  '—'
                )}
              </Table.Td>
              {onDecide && (
                <Table.Td style={{ whiteSpace: 'nowrap' }}>
                  <Group gap="xs" justify="flex-end">
                    <Button size="xs" variant="default" onClick={() => onDecide(a, 'reject')}>
                      拒絕
                    </Button>
                    <Button size="xs" color="red" onClick={() => onDecide(a, 'approve')}>
                      核准
                    </Button>
                  </Group>
                </Table.Td>
              )}
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
    </Table.ScrollContainer>
  )
}
