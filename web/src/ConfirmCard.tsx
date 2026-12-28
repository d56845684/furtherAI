// High-risk tool confirmation (docs/02-api.md §6). The user — never the LLM —
// approves. args shown here are the user's own pending parameters.
import { Button, Group, Paper, Table, Text } from '@mantine/core'
import { TriangleAlert } from 'lucide-react'
import { useToolTitles } from './api'

export type Confirmation = {
  nonce: string
  tool: string
  args: Record<string, unknown>
  summary?: string
  expires_at?: string
  decided?: 'approve' | 'reject' | 'awaiting'
}

export default function ConfirmCard({ c, onDecide }: { c: Confirmation; onDecide: (nonce: string, d: 'approve' | 'reject', tool: string) => void }) {
  const expired = c.expires_at ? new Date(c.expires_at).getTime() < Date.now() : false
  const titles = useToolTitles()
  return (
    <Paper p="md" className="confirm" maw={560}>
      <Group gap="xs" mb={6}>
        <TriangleAlert size={16} color="var(--mantine-color-orange-6)" />
        <Text fw={600}>需要你的確認：{titles[c.tool] ?? c.tool}</Text>
      </Group>
      {/* a cut-off summary only repeats the arguments below, badly */}
      {c.summary && !c.summary.includes('…') && (
        <Text size="sm" c="dimmed" mb="xs">
          {c.summary}
        </Text>
      )}
      <Table withRowBorders={false} verticalSpacing={2} fz="sm" mb="sm">
        <Table.Tbody>
          {Object.entries(c.args ?? {}).map(([k, v]) => (
            <Table.Tr key={k}>
              <Table.Th w={120} c="dimmed" fw={500}>
                {k}
              </Table.Th>
              <Table.Td ff="monospace" fz="xs" style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>
                {typeof v === 'string' ? v : JSON.stringify(v)}
              </Table.Td>
            </Table.Tr>
          ))}
        </Table.Tbody>
      </Table>
      {c.decided ? (
        <Text size="sm" c="dimmed">
          {c.decided === 'approve' ? '已確認執行' : c.decided === 'awaiting' ? '已確認，等待第二人核准（結果見「待核准」頁）' : '已拒絕'}
        </Text>
      ) : expired ? (
        <Text size="sm" c="dimmed">
          已過期，請重新發起
        </Text>
      ) : (
        <Group justify="flex-end" gap="xs">
          <Button variant="default" size="sm" onClick={() => onDecide(c.nonce, 'reject', c.tool)}>
            拒絕
          </Button>
          <Button color="red" size="sm" onClick={() => onDecide(c.nonce, 'approve', c.tool)}>
            確認執行
          </Button>
        </Group>
      )}
      {c.expires_at && !c.decided && (
        <Text size="xs" c="dimmed" mt={6}>
          有效至 {new Date(c.expires_at).toLocaleTimeString()}
        </Text>
      )}
    </Paper>
  )
}
