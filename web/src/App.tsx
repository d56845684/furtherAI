import { useEffect, useState } from 'react'
import { BookOpen, Bot, FileText, LogOut, MessageSquare, Pencil, Plus, Receipt, Settings, Trash2, X } from 'lucide-react'
import { api, ApiError, type Agent, type ChatSummary, type Me } from './api'
import Admin from './Admin'
import Chat from './Chat'
import Docs from './Docs'
import { DialogHost, dialog } from './ui'

type Auth = { state: 'loading' } | { state: 'anonymous' } | { state: 'ok'; me: Me }

// ChatGPT-like shell: grey sidebar (nav, new chat per agent, chat list, user
// row), white main column. Icons are lucide; no emoji.
export const agentIcon: Record<string, typeof Bot> = {
  ops_assistant: Receipt,
  doc_assistant: FileText,
}
const AgentIcon = ({ id, size = 18 }: { id: string; size?: number }) => {
  const I = agentIcon[id] ?? Bot
  return <I size={size} />
}

export default function App() {
  const [auth, setAuth] = useState<Auth>({ state: 'loading' })
  const [agents, setAgents] = useState<Agent[]>([])
  const [chats, setChats] = useState<ChatSummary[]>([])
  const [current, setCurrent] = useState<string | null>(null)
  const [view, setView] = useState<'chat' | 'admin' | 'docs'>('chat')
  const [sidebar, setSidebar] = useState(false) // mobile drawer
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
    setSidebar(false)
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
    setChats((prev) => prev.map((c) => (c.chat_id === editing.id ? { ...c, title } : c))) // optimistic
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
    await api.logout().catch(() => {})
    window.location.reload()
  }

  if (auth.state === 'loading') return <div className="center">載入中…</div>
  if (auth.state === 'anonymous')
    return (
      <div className="center">
        <h1>Agent Platform</h1>
        <p>請使用公司帳號登入。</p>
        <a className="btn primary" href={api.loginUrl()}>
          登入
        </a>
        {error && <p className="error">{error}</p>}
      </div>
    )

  const me = auth.me
  const name = me.username || me.sub
  const nav = (v: 'docs' | 'admin') => () => {
    setView(view === v ? 'chat' : v)
    setSidebar(false)
  }
  return (
    <div className={'layout' + (sidebar ? ' sidebar-open' : '')}>
      <DialogHost />
      {sidebar && <div className="scrim" onClick={() => setSidebar(false)} />}
      <aside>
        <header>
          <span className="brand">
            <Bot size={20} />
            Agent Platform
          </span>
          <button className="btn icon menu" onClick={() => setSidebar(false)} aria-label="關閉">
            <X size={18} />
          </button>
        </header>
        <section>
          <button className={'nav' + (view === 'docs' ? ' active' : '')} onClick={nav('docs')}>
            <BookOpen size={18} />
            我的文件
          </button>
          <button className={'nav' + (view === 'admin' ? ' active' : '')} onClick={nav('admin')}>
            <Settings size={18} />
            管理後台
          </button>
        </section>
        <section>
          <h3>新對話</h3>
          {agents.map((a) => (
            <button key={a.id} className="agent" onClick={() => newChat(a.id)} title={a.description + '\n' + a.tools.join(', ')}>
              <AgentIcon id={a.id} />
              <span>{a.description}</span>
              <Plus size={16} />
            </button>
          ))}
        </section>
        <section className="chats">
          <h3>對話</h3>
          {chats.length === 0 && <div className="empty-list">尚無對話</div>}
          {chats.map((c) => (
            <div key={c.chat_id} className={'chat' + (c.chat_id === current && view === 'chat' ? ' active' : '')} onClick={() => open(c.chat_id)} role="button">
              <MessageSquare size={16} />
              {editing?.id === c.chat_id ? (
                <input
                  autoFocus
                  value={editing.title}
                  onChange={(e) => setEditing({ id: c.chat_id, title: e.target.value })}
                  onBlur={rename}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') rename()
                    if (e.key === 'Escape') setEditing(null)
                  }}
                  onClick={(e) => e.stopPropagation()}
                />
              ) : (
                <span>{c.title || '未命名'}</span>
              )}
              <div className="actions" onClick={(e) => e.stopPropagation()}>
                <button title="重新命名" onClick={() => setEditing({ id: c.chat_id, title: c.title })}>
                  <Pencil size={14} />
                </button>
                <button title="刪除" onClick={() => remove(c)}>
                  <Trash2 size={14} />
                </button>
              </div>
            </div>
          ))}
        </section>
        <footer>
          <div className="workspace" title={`${me.sub} · ${me.provider}`}>
            <span className="avatar">{name.slice(0, 1)}</span>
            <span className="name">
              {name}
              <small>{me.tenant}</small>
            </span>
            <button className="btn icon" onClick={logout} title="登出" aria-label="登出">
              <LogOut size={16} />
            </button>
          </div>
        </footer>
      </aside>
      <main>
        {error && (
          <div className="error banner">
            <span>{error}</span>
            <button className="x" onClick={() => setError(null)}>
              <X size={16} />
            </button>
          </div>
        )}
        {view === 'admin' ? (
          <Admin />
        ) : view === 'docs' ? (
          <Docs />
        ) : current ? (
          <Chat key={current} chatId={current} onTurnDone={refreshChats} onMenu={() => setSidebar(true)} />
        ) : (
          <div className="center">
            <h2>有什麼可以幫忙的？</h2>
            <p>選一個助理開始對話</p>
            <div className="chips">
              {agents.map((a) => (
                <button key={a.id} className="chip" onClick={() => newChat(a.id)}>
                  <AgentIcon id={a.id} size={16} /> {a.description}
                </button>
              ))}
            </div>
            <button className="btn small menu" onClick={() => setSidebar(true)}>
              對話列表
            </button>
          </div>
        )}
      </main>
    </div>
  )
}
