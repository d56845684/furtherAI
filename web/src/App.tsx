import { useEffect, useState } from 'react'
import { ActionIcon, Alert, AppShell, Avatar, Button, Burger, Center, Group, NavLink, ScrollArea, Stack, Text, TextInput, Title, Tooltip } from '@mantine/core'
import { useDisclosure } from '@mantine/hooks'
import { Activity, BookOpen, Bot, ClipboardCheck, FileText, KeyRound, LogOut, MessageSquare, Pencil, Plus, Receipt, Settings, Trash2 } from 'lucide-react'
import { api, ApiError, type Agent, type ChatSummary, type Me } from './api'
import Admin from './Admin'
import Observe from './Observe'
import Chat from './Chat'
import Docs from './Docs'
import Keys from './Keys'
import Approvals from './Approvals'
import { DialogHost, dialog } from './ui'

type Auth = { state: 'loading' } | { state: 'anonymous' } | { state: 'ok'; me: Me }

// Shell: Mantine AppShell with a navbar (nav, new chat per agent, chat list,
// user row). The chat itself is assistant-ui (Chat.tsx).
export const agentIcon: Record<string, typeof Bot> = { ops_assistant: Receipt, doc_assistant: FileText }

export default function App() {
  const [auth, setAuth] = useState<Auth>({ state: 'loading' })
  const [agents, setAgents] = useState<Agent[]>([])
  const [chats, setChats] = useState<ChatSummary[]>([])
  // dev: ?view=docs|admin&chat=<id> opens a page directly (screenshots, mock mode)
  const q = import.meta.env.DEV ? new URLSearchParams(window.location.search) : null
  const [current, setCurrent] = useState<string | null>(q?.get('chat') ?? null)
  const [view, setView] = useState<'chat' | 'admin' | 'docs' | 'keys' | 'approvals' | 'observe'>(
    (q?.get('view') as 'admin' | 'docs' | 'keys' | 'approvals' | 'observe' | null) ?? 'chat',
  )
  const [opened, { toggle, close }] = useDisclosure(false) // mobile navbar
  const [editing, setEditing] = useState<{ id: string; title: string } | null>(null)
  const [error, setError] = useState<string | null>(null)

  useEffect(() => {
    api
      .me()
      .then((me) => setAuth({ state: 'ok', me }))
      .catch((e: unknown) => {
        if (e instanceof ApiError && e.problem.status === 401) setAuth({ state: 'anonymous' })
        else setError(String(e))
      })
  }, [])
  useEffect(() => {
    if (auth.state !== 'ok') return
    api
      .agents()
      .then((r) => setAgents(r.agents))
      .catch((e) => setError(String(e)))
    refreshChats()
  }, [auth.state])

  const refreshChats = () =>
    api
      .chats()
      .then((r) => setChats(r.chats))
      .catch(() => {})
  const fail = (e: unknown) => setError(e instanceof ApiError ? `${e.problem.reason_code}: ${e.problem.detail ?? ''}` : String(e))
  const open = (id: string) => {
    setCurrent(id)
    setView('chat')
    close()
  }
  const newChat = async (agentId: string) => {
    try {
      const r = await api.createChat(agentId)
      await refreshChats()
      open(r.chat_id)
    } catch (e) {
      fail(e)
    }
  }
  const rename = async () => {
    if (!editing) return
    const title = editing.title.trim()
    const before = chats.find((c) => c.chat_id === editing.id)?.title
    setEditing(null)
    if (!title || title === before) return
    setChats((prev) => prev.map((c) => (c.chat_id === editing.id ? { ...c, title } : c)))
    try {
      await api.renameChat(editing.id, title)
    } catch (e) {
      fail(e)
    }
    await refreshChats()
  }
  const remove = async (c: ChatSummary) => {
    if (!(await dialog.confirm(`刪除「${c.title || '未命名'}」？`, '對話會從列表移除；內容與稽核紀錄保留，可由管理員復原。', { danger: true }))) return
    try {
      await api.deleteChat(c.chat_id)
      if (current === c.chat_id) setCurrent(null)
      await refreshChats()
    } catch (e) {
      fail(e)
    }
  }
  const logout = async () => {
    // the bff answers with the IdP's end-session URL so the SSO session ends too
    const r = await api.logout().catch(() => null)
    window.location.href = r?.logout_url ?? '/'
  }

  // sign-in choices for the login screen; empty = the single default button
  const [providers, setProviders] = useState<{ id: string; label: string }[]>([])
  useEffect(() => {
    if (auth.state === 'anonymous') api.loginProviders().then((r) => setProviders(r.providers), () => setProviders([]))
  }, [auth.state])
  if (auth.state === 'loading')
    return (
      <Center h="100vh">
        <Text c="dimmed">載入中…</Text>
      </Center>
    )
  if (auth.state === 'anonymous')
    return (
      <Center h="100vh">
        <Stack align="center" gap="sm">
          <Bot size={36} />
          <Title order={2}>Agent Platform</Title>
          <Text c="dimmed">選擇登入方式</Text>
          <Stack gap="xs" w={280}>
            {providers.map((p) => (
              <Button key={p.id} component="a" href={api.loginUrl(p.id)} size="md" variant="default" fullWidth>
                使用 {p.label} 登入
              </Button>
            ))}
            <Button component="a" href={api.loginUrl()} size="md" fullWidth>
              {providers.length ? '使用帳號密碼登入' : '登入'}
            </Button>
          </Stack>
          {error && <Alert color="red">{error}</Alert>}
        </Stack>
      </Center>
    )

  const me = auth.me
  const name = me.username || me.sub
  const nav = (v: 'docs' | 'admin' | 'keys' | 'approvals' | 'observe') => () => {
    setView(view === v ? 'chat' : v)
    close()
  }
  return (
    <AppShell navbar={{ width: 260, breakpoint: 'sm', collapsed: { mobile: !opened } }} padding={0}>
      <DialogHost />
      <AppShell.Navbar className="navbar">
        <AppShell.Section p="sm">
          <Group justify="space-between">
            <Group gap={8}>
              <Bot size={20} />
              <Text fw={600}>Agent Platform</Text>
            </Group>
            <Burger opened={opened} onClick={toggle} hiddenFrom="sm" size="sm" />
          </Group>
        </AppShell.Section>
        <AppShell.Section px="sm">
          <NavLink label="我的文件" leftSection={<BookOpen size={18} />} active={view === 'docs'} onClick={nav('docs')} />
          <NavLink label="待核准" leftSection={<ClipboardCheck size={18} />} active={view === 'approvals'} onClick={nav('approvals')} />
          <NavLink label="API 與整合" leftSection={<KeyRound size={18} />} active={view === 'keys'} onClick={nav('keys')} />
          <NavLink label="管理後台" leftSection={<Settings size={18} />} active={view === 'admin'} onClick={nav('admin')} />
          <NavLink label="可觀測性" leftSection={<Activity size={18} />} active={view === 'observe'} onClick={nav('observe')} />
        </AppShell.Section>
        <AppShell.Section px="sm" pt="sm">
          <Text size="xs" c="dimmed" px="sm" pb={4}>
            新對話
          </Text>
          {agents.map((a) => {
            const I = agentIcon[a.id] ?? Bot
            return (
              <NavLink
                key={a.id}
                label={a.description}
                leftSection={<I size={18} />}
                rightSection={<Plus size={16} />}
                onClick={() => newChat(a.id)}
                title={a.tools.join(', ')}
              />
            )
          })}
        </AppShell.Section>
        <AppShell.Section grow component={ScrollArea} px="sm" pt="sm">
          <Text size="xs" c="dimmed" px="sm" pb={4}>
            對話
          </Text>
          {chats.length === 0 && (
            <Text size="sm" c="dimmed" px="sm">
              尚無對話
            </Text>
          )}
          {chats.map((c) => (
            <NavLink
              key={c.chat_id}
              className="chat-link"
              active={c.chat_id === current && view === 'chat'}
              onClick={() => open(c.chat_id)}
              leftSection={<MessageSquare size={16} />}
              label={
                editing?.id === c.chat_id ? (
                  <TextInput
                    size="xs"
                    autoFocus
                    value={editing.title}
                    onChange={(e) => setEditing({ id: c.chat_id, title: e.currentTarget.value })}
                    onBlur={rename}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') rename()
                      if (e.key === 'Escape') setEditing(null)
                    }}
                    onClick={(e) => e.stopPropagation()}
                  />
                ) : (
                  c.title || '未命名'
                )
              }
              rightSection={
                <Group gap={0} className="chat-actions" onClick={(e) => e.stopPropagation()}>
                  <ActionIcon variant="subtle" color="gray" size="sm" title="重新命名" onClick={() => setEditing({ id: c.chat_id, title: c.title })}>
                    <Pencil size={13} />
                  </ActionIcon>
                  <ActionIcon variant="subtle" color="gray" size="sm" title="刪除" onClick={() => remove(c)}>
                    <Trash2 size={13} />
                  </ActionIcon>
                </Group>
              }
            />
          ))}
        </AppShell.Section>
        <AppShell.Section p="sm" className="user-row">
          <Group gap="sm" wrap="nowrap">
            <Avatar radius="xl" size={32} color="dark">
              {name.slice(0, 1).toUpperCase()}
            </Avatar>
            <div style={{ flex: 1, minWidth: 0 }}>
              <Text size="sm" fw={500} truncate title={`${me.sub} · ${me.provider}`}>
                {name}
              </Text>
              <Text size="xs" c="dimmed">
                {me.tenant}
              </Text>
            </div>
            <Tooltip label="登出">
              <ActionIcon variant="subtle" color="gray" onClick={logout} aria-label="登出">
                <LogOut size={16} />
              </ActionIcon>
            </Tooltip>
          </Group>
        </AppShell.Section>
      </AppShell.Navbar>
      <AppShell.Main className="main">
        {error && (
          <Alert color="red" m="md" withCloseButton onClose={() => setError(null)}>
            {error}
          </Alert>
        )}
        {view === 'observe' ? (
          <Observe />
        ) : view === 'admin' ? (
          <Admin />
        ) : view === 'docs' ? (
          <Docs />
        ) : view === 'keys' ? (
          <Keys />
        ) : view === 'approvals' ? (
          <Approvals />
        ) : current ? (
          <Chat key={current} chatId={current} onTurnDone={refreshChats} onMenu={toggle} />
        ) : (
          <Center h="100vh">
            <Stack align="center" gap="sm">
              <Title order={2}>有什麼可以幫忙的？</Title>
              <Text c="dimmed">選一個助理開始對話</Text>
              <Group justify="center" gap="xs">
                {agents.map((a) => {
                  const I = agentIcon[a.id] ?? Bot
                  return (
                    <Button key={a.id} variant="default" leftSection={<I size={16} />} onClick={() => newChat(a.id)}>
                      {a.description}
                    </Button>
                  )
                })}
              </Group>
              <Button variant="subtle" size="xs" hiddenFrom="sm" onClick={toggle}>
                對話列表
              </Button>
            </Stack>
          </Center>
        )}
      </AppShell.Main>
    </AppShell>
  )
}
