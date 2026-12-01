import { useEffect, useState } from 'react'
import { Alert, Badge, Button, Code, CopyButton, Group, Modal, Paper, Stack, Table, Tabs, Text, TextInput, Title } from '@mantine/core'
import { Check, Copy, KeyRound, Plug, Terminal } from 'lucide-react'
import { api, ApiError, type APIKey } from './api'
import { dialog } from './ui'

// API 與整合: personal API keys (shown once, usage from the audit trail) and
// how to call the platform from Claude Code / Cursor (MCP), a skill, or curl.

const errText = (e: unknown) => (e instanceof ApiError ? `${e.problem.reason_code ?? e.problem.status}: ${e.problem.detail ?? ''}` : String(e))
const when = (s: string | null) => (s ? new Date(s).toLocaleString(undefined, { dateStyle: 'short', timeStyle: 'short' }) : '—')
const origin = window.location.origin

export default function Keys() {
  const [keys, setKeys] = useState<APIKey[]>([])
  const [error, setError] = useState<string | null>(null)
  const [fresh, setFresh] = useState<{ name: string; key: string } | null>(null)
  const [tools, setTools] = useState<string[]>([])
  useEffect(
    () =>
      void api
        .agents()
        .then((r) => setTools([...new Set(r.agents.flatMap((a) => a.tools))].sort()))
        .catch(() => {}),
    [],
  )
  const load = () =>
    api
      .myKeys()
      .then((r) => setKeys(r.items))
      .catch((e) => setError(errText(e)))
  useEffect(() => void load(), [])

  const create = async () => {
    const v = await dialog.form({
      title: '建立 API 金鑰',
      body: '金鑰等同你的身分：呼叫結果只包含你有權限的資料，每次使用都會記入稽核。金鑰只顯示一次。',
      confirmText: '建立',
      fields: [
        { name: 'name', label: '名稱', required: true, placeholder: 'Claude Code on my laptop', hint: '用途或裝置，方便之後辨認與撤銷' },
        { name: 'days', label: '有效天數', defaultValue: '90', pattern: /^\d{1,3}$/, hint: '0 = 不過期；最多 365' },
        {
          name: 'scopes',
          label: '限定工具（scope）',
          options: tools.map((t) => ({ value: t })),
          hint: '不勾 = 等同你的全部權限；勾了就只能用這些工具（只會比你的權限窄）',
        },
        { name: 'ip', label: '來源 IP 允許清單', placeholder: '203.0.113.0/24, 198.51.100.7', hint: 'CIDR 或 IP，逗號分隔；留空不限' },
      ],
    })
    if (!v) return
    try {
      const csv = (s: string) =>
        s
          .split(/[,\s]+/)
          .map((x) => x.trim())
          .filter(Boolean)
      const r = await api.createKey(v.name, Number(v.days), csv(v.scopes), csv(v.ip))
      setFresh({ name: r.name, key: r.key })
      await load()
    } catch (e) {
      setError(errText(e))
    }
  }
  const revoke = async (k: APIKey) => {
    if (!(await dialog.confirm(`撤銷「${k.name}」？`, '使用這把金鑰的程式會立即收到 401；稽核紀錄保留。', { danger: true, confirmText: '撤銷' }))) return
    try {
      await api.revokeKey(k.id)
      await load()
    } catch (e) {
      setError(errText(e))
    }
  }
  const status = (k: APIKey) =>
    k.revoked_at ? (
      <Badge color="gray">已撤銷</Badge>
    ) : k.expires_at && new Date(k.expires_at) < new Date() ? (
      <Badge color="orange">已過期</Badge>
    ) : (
      <Badge color="teal">有效</Badge>
    )

  const KEY = fresh?.key ?? 'ak_<key_id>_<secret>'
  const mcpCmd = `claude mcp add --transport http agent-platform ${origin}/mcp --header "Authorization: Bearer ${KEY}"`
  const mcpJSON = JSON.stringify(
    { mcpServers: { 'agent-platform': { type: 'http', url: `${origin}/mcp`, headers: { Authorization: `Bearer ${KEY}` } } } },
    null,
    2,
  )
  const curl = `H="Authorization: Bearer ${KEY}"
curl -s -H "$H" ${origin}/v1/me
CHAT=$(curl -s -H "$H" -H 'Content-Type: application/json' -d '{"agent_id":"doc_assistant"}' ${origin}/v1/chats | jq -r .chat_id)
curl -s -N -H "$H" -H 'Content-Type: application/json' -d '{"text":"計程車單趟超過多少錢需要附事由？"}' ${origin}/v1/chats/$CHAT/messages`
  const skillCmd = `mkdir -p ~/.claude/skills/agent-platform && curl -s ${origin}/skills/agent-platform/SKILL.md -o ~/.claude/skills/agent-platform/SKILL.md
export AGENT_PLATFORM_URL=${origin} AGENT_PLATFORM_KEY=${KEY}`

  return (
    <Stack className="page" p="lg" gap="md">
      <Title order={2}>API 與整合</Title>
      {error && (
        <Alert color="red" withCloseButton onClose={() => setError(null)}>
          {error}
        </Alert>
      )}
      <Paper p="md">
        <Group mb="sm">
          <KeyRound size={18} />
          <Text fw={600}>我的 API 金鑰</Text>
          <Badge color="gray">{keys.filter((k) => !k.revoked_at).length} 有效</Badge>
          <span style={{ flex: 1 }} />
          <Button size="xs" onClick={create}>
            ＋ 建立金鑰
          </Button>
        </Group>
        <Table highlightOnHover verticalSpacing="sm">
          <Table.Thead>
            <Table.Tr>
              <Table.Th>名稱</Table.Th>
              <Table.Th>key_id</Table.Th>
              <Table.Th>限制</Table.Th>
              <Table.Th w={80} style={{ whiteSpace: 'nowrap' }}>
                狀態
              </Table.Th>
              <Table.Th>建立</Table.Th>
              <Table.Th>到期</Table.Th>
              <Table.Th>最近使用</Table.Th>
              <Table.Th ta="right">30 天呼叫</Table.Th>
              <Table.Th></Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {keys.map((k) => (
              <Table.Tr key={k.id} c={k.revoked_at ? 'dimmed' : undefined}>
                <Table.Td>{k.name}</Table.Td>
                <Table.Td ff="monospace" fz="xs">
                  ak_{k.key_id}_…
                </Table.Td>
                <Table.Td>
                  <Group gap={4}>
                    {k.scopes.length === 0 && k.ip_allow.length === 0 && (
                      <Text size="xs" c="dimmed">
                        無
                      </Text>
                    )}
                    {k.scopes.map((s) => (
                      <Badge key={s} color="blue" size="xs">
                        {s}
                      </Badge>
                    ))}
                    {k.ip_allow.map((s) => (
                      <Badge key={s} color="gray" size="xs">
                        {s}
                      </Badge>
                    ))}
                  </Group>
                </Table.Td>
                <Table.Td>{status(k)}</Table.Td>
                <Table.Td>{when(k.created_at)}</Table.Td>
                <Table.Td>{k.expires_at ? when(k.expires_at) : '不過期'}</Table.Td>
                <Table.Td>{when(k.last_used_at)}</Table.Td>
                <Table.Td ta="right" style={{ fontVariantNumeric: 'tabular-nums' }}>
                  {k.calls_30d}
                </Table.Td>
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
        {keys.length === 0 && (
          <Text size="sm" c="dimmed" ta="center" py="lg">
            還沒有金鑰。建立一把給 Claude Code、Cursor 或你的腳本用。
          </Text>
        )}
      </Paper>

      <Paper p="md">
        <Group mb="sm">
          <Plug size={18} />
          <Text fw={600}>調用方式</Text>
          <Text size="sm" c="dimmed">
            {fresh ? '下面的範例已帶入剛建立的金鑰' : '建立金鑰後，範例會自動帶入'}
          </Text>
        </Group>
        <Tabs defaultValue="mcp" variant="pills" radius="xl">
          <Tabs.List mb="sm">
            <Tabs.Tab value="mcp">MCP（Claude Code / Cursor）</Tabs.Tab>
            <Tabs.Tab value="skill">Skill（Claude Code）</Tabs.Tab>
            <Tabs.Tab value="http">HTTP / curl</Tabs.Tab>
          </Tabs.List>
          <Tabs.Panel value="mcp">
            <Stack gap="xs">
              <Text size="sm">
                平台在 <Code>{origin}/mcp</Code> 提供 MCP 伺服器（Streamable HTTP）。工具就是你被授權的平台工具，外加 <Code>ask_agent</Code>（完整跑一輪
                Agent，回答案與引用）。
              </Text>
              <Snippet label="Claude Code" text={mcpCmd} />
              <Snippet label="Cursor / Claude Desktop（mcp.json）" text={mcpJSON} />
            </Stack>
          </Tabs.Panel>
          <Tabs.Panel value="skill">
            <Stack gap="xs">
              <Text size="sm">
                技能檔教 Claude Code 何時、怎麼呼叫平台（含 MCP 與 HTTP 兩種方式與安全規則）。下載到 <Code>~/.claude/skills/agent-platform/</Code>：
              </Text>
              <Snippet label="安裝" text={skillCmd} />
              <Text size="sm">
                原始檔：
                <a href="/skills/agent-platform/SKILL.md" target="_blank" rel="noreferrer">
                  /skills/agent-platform/SKILL.md
                </a>
              </Text>
            </Stack>
          </Tabs.Panel>
          <Tabs.Panel value="http">
            <Stack gap="xs">
              <Text size="sm">
                所有 <Code>/v1/*</Code> 端點都接受 <Code>Authorization: Bearer ak_…</Code>，身分即金鑰擁有者；對話回覆是 SSE。
              </Text>
              <Snippet label="curl" text={curl} />
            </Stack>
          </Tabs.Panel>
        </Tabs>
      </Paper>

      <Modal opened={!!fresh} onClose={() => setFresh(null)} title="金鑰已建立" size="lg">
        {fresh && (
          <Stack gap="sm">
            <Text size="sm">
              「{fresh.name}」的金鑰如下，<b>只會顯示這一次</b>，請立刻複製保存。
            </Text>
            <Snippet label="API 金鑰" text={fresh.key} />
            <Text size="xs" c="dimmed">
              下方「調用方式」的範例已帶入這把金鑰。
            </Text>
            <Group justify="flex-end">
              <Button onClick={() => setFresh(null)}>我已保存</Button>
            </Group>
          </Stack>
        )}
      </Modal>
    </Stack>
  )
}

function Snippet({ label, text }: { label: string; text: string }) {
  return (
    <div>
      <Group justify="space-between" mb={4}>
        <Text size="xs" c="dimmed">
          <Terminal size={12} style={{ verticalAlign: -2, marginRight: 4 }} />
          {label}
        </Text>
        <CopyButton value={text}>
          {({ copied, copy }) => (
            <Button size="compact-xs" variant="subtle" leftSection={copied ? <Check size={12} /> : <Copy size={12} />} onClick={copy}>
              {copied ? '已複製' : '複製'}
            </Button>
          )}
        </CopyButton>
      </Group>
      <Code block style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-all' }}>
        {text}
      </Code>
    </div>
  )
}
