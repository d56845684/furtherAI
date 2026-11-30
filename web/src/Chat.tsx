import { useEffect, useRef, useState } from 'react'
import { ArrowUp, BarChart3, Check, Compass, Copy, FileText, Menu, Receipt, Search, Square, Undo2, Wrench, X } from 'lucide-react'
import { api, ApiError, streamMessage, type HistoryMessage, type ToolResult } from './api'
import ConfirmCard, { type Confirmation } from './ConfirmCard'
import Markdown from './Markdown'
import { agentIcon } from './App'

type Item =
  | { kind: 'user'; id: string; text: string }
  | { kind: 'assistant'; id: string; text: string; streaming?: boolean }
  | { kind: 'tool'; id: string; tool: string; result?: ToolResult }
  | { kind: 'confirm'; id: string; c: Confirmation }
  | { kind: 'citations'; id: string; docs: { doc_id: string; title: string }[] }
  | { kind: 'error'; id: string; text: string }
  | {
      kind: 'usage'
      id: string
      input: number
      output: number
      trace?: string
    }

let seq = 0
const nid = () => `i${++seq}`

// Empty-state suggestions per agent; clicking one fills the composer.
const suggestions: Record<string, string[]> = {
  ops_assistant: ['幫我查已付款的訂單，總金額多少？', '客戶 c1 有哪些訂單？', '把訂單 <order_id> 退款 1000 元，原因：客戶要求'],
  doc_assistant: ['出差搭高鐵可以報商務車廂嗎？', '到職滿一年有幾天特休？', '計程車單趟超過多少錢要附事由？'],
}

const toolLabel: Record<string, string> = {
  query_orders: '查詢訂單',
  search_terms: '查主題分類',
  run_metric: '執行指標',
  refund_order: '退款',
  search_docs: '搜尋文件',
}
const toolIcon: Record<string, typeof Wrench> = {
  query_orders: Receipt,
  search_terms: Compass,
  run_metric: BarChart3,
  refund_order: Undo2,
  search_docs: Search,
}
const agentLabel: Record<string, string> = { ops_assistant: '營運助理', doc_assistant: '文件助理' }
const AgentIcon = ({ id, size }: { id: string; size: number }) => {
  const I = agentIcon[id] ?? Wrench
  return <I size={size} />
}

function fromHistory(m: HistoryMessage): Item[] {
  const out: Item[] = []
  if (m.author === 'user') {
    if (m.text) out.push({ kind: 'user', id: m.id, text: m.text })
    return out
  }
  for (const c of m.tool_calls ?? []) out.push({ kind: 'tool', id: m.id + c.tool_call_id, tool: c.tool })
  for (const r of m.tool_results ?? [])
    out.push({
      kind: 'tool',
      id: m.id + r.tool_call_id + 'r',
      tool: r.tool,
      result: r,
    })
  if (m.text) out.push({ kind: 'assistant', id: m.id, text: m.text })
  return out
}

export default function Chat({ chatId, onTurnDone, onMenu }: { chatId: string; onTurnDone: () => void; onMenu?: () => void }) {
  const [items, setItems] = useState<Item[]>([])
  const [agentId, setAgentId] = useState('')
  const [title, setTitle] = useState('')
  const [input, setInput] = useState('')
  const [busy, setBusy] = useState(false)
  const [loaded, setLoaded] = useState(false)
  const [copied, setCopied] = useState<string | null>(null)
  const scroller = useRef<HTMLDivElement>(null)
  const atBottom = useRef(true)
  const textarea = useRef<HTMLTextAreaElement>(null)
  const abort = useRef<AbortController | null>(null)

  useEffect(() => {
    setLoaded(false)
    api
      .chat(chatId)
      .then((r) => {
        setAgentId(r.agent_id)
        setTitle(r.title ?? '')
        // merge tool call + result items that share an id
        const flat = r.messages.flatMap(fromHistory)
        const merged: Item[] = []
        for (const it of flat) {
          if (it.kind === 'tool' && it.result) {
            const call = merged.find((m) => m.kind === 'tool' && !m.result && m.tool === it.tool)
            if (call && call.kind === 'tool') {
              call.result = it.result
              continue
            }
          }
          merged.push(it)
        }
        setItems(merged)
      })
      .catch((e) => setItems([{ kind: 'error', id: nid(), text: String(e) }]))
      .finally(() => setLoaded(true))
    return () => abort.current?.abort()
  }, [chatId])

  // follow the stream only while the user is already at the bottom
  useEffect(() => {
    if (atBottom.current)
      scroller.current?.scrollTo({
        top: scroller.current.scrollHeight,
        behavior: 'smooth',
      })
  }, [items, busy])
  const onScroll = () => {
    const el = scroller.current
    if (el) atBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 80
  }

  useEffect(() => {
    if (!busy) textarea.current?.focus()
  }, [busy, chatId])

  const push = (it: Item) => setItems((prev) => [...prev, it])
  const update = (id: string, f: (it: Item) => Item) => setItems((prev) => prev.map((it) => (it.id === id ? f(it) : it)))
  const remove = (id: string) => setItems((prev) => prev.filter((it) => it.id !== id))

  const send = async (override?: string) => {
    const text = (override ?? input).trim()
    if (!text || busy) return
    setInput('')
    setBusy(true)
    atBottom.current = true
    push({ kind: 'user', id: nid(), text })
    const ac = new AbortController()
    abort.current = ac
    let assistantId: string | null = null
    let trace: string | undefined
    try {
      for await (const ev of streamMessage(chatId, text, ac.signal)) {
        const d = ev.data as Record<string, any>
        switch (ev.event) {
          case 'message.start':
            trace = d.trace_id
            break
          case 'message.delta':
            if (!assistantId) {
              assistantId = nid()
              push({
                kind: 'assistant',
                id: assistantId,
                text: d.text,
                streaming: true,
              })
            } else update(assistantId, (it) => (it.kind === 'assistant' ? { ...it, text: it.text + d.text } : it))
            break
          case 'tool.call':
            push({ kind: 'tool', id: 't' + d.tool_call_id, tool: d.tool })
            break
          case 'tool.result':
            setItems((prev) => {
              const idx = prev.findIndex((it) => it.kind === 'tool' && it.id === 't' + d.tool_call_id)
              const result = d as ToolResult
              if (idx < 0) return [...prev, { kind: 'tool', id: nid(), tool: result.tool, result }]
              const copy = [...prev]
              copy[idx] = {
                ...(copy[idx] as Extract<Item, { kind: 'tool' }>),
                result,
              }
              return copy
            })
            break
          case 'confirmation.required':
            push({ kind: 'confirm', id: 'c' + d.nonce, c: d as Confirmation })
            break
          case 'citation':
            setItems((prev) => {
              const last = prev[prev.length - 1]
              const doc = {
                doc_id: String(d.doc_id),
                title: String(d.title ?? d.doc_id),
              }
              if (last && last.kind === 'citations') {
                if (last.docs.some((x) => x.doc_id === doc.doc_id)) return prev
                return [...prev.slice(0, -1), { ...last, docs: [...last.docs, doc] }]
              }
              return [...prev, { kind: 'citations', id: nid(), docs: [doc] }]
            })
            break
          case 'error':
            push({
              kind: 'error',
              id: nid(),
              text: `${d.reason_code ?? d.title ?? 'error'}: ${d.detail ?? ''}`,
            })
            break
          case 'message.done':
            if (assistantId) update(assistantId, (it) => (it.kind === 'assistant' ? { ...it, streaming: false } : it))
            push({
              kind: 'usage',
              id: nid(),
              input: d.usage?.input_tokens ?? 0,
              output: d.usage?.output_tokens ?? 0,
              trace,
            })
            break
        }
      }
    } catch (e) {
      if (!(e instanceof DOMException && e.name === 'AbortError'))
        push({
          kind: 'error',
          id: nid(),
          text: e instanceof ApiError ? `${e.problem.reason_code}: ${e.problem.detail}` : String(e),
        })
    } finally {
      if (assistantId) update(assistantId, (it) => (it.kind === 'assistant' ? { ...it, streaming: false } : it))
      setBusy(false)
      onTurnDone()
    }
  }

  // the URL is short-lived (60s) and fetched only when the user clicks
  const openDoc = async (docId: string) => {
    try {
      const r = await api.documentUrl(docId)
      window.open(r.url, '_blank', 'noopener')
    } catch (e) {
      push({
        kind: 'error',
        id: nid(),
        text: e instanceof ApiError ? `${e.problem.reason_code}: ${e.problem.detail ?? ''}` : String(e),
      })
    }
  }

  const decide = async (nonce: string, decision: 'approve' | 'reject', tool: string) => {
    try {
      const r = await api.confirm(chatId, nonce, decision, tool)
      update('c' + nonce, (it) => (it.kind === 'confirm' ? { ...it, c: { ...it.c, decided: decision } } : it))
      if (r.status === 'ok')
        push({
          kind: 'tool',
          id: nid(),
          tool,
          result: {
            tool_call_id: nonce,
            tool,
            status: 'ok',
            resource_ids: r.resource_ids,
          },
        })
      if (r.status === 'ok' && r.result && typeof r.result === 'object')
        push({
          kind: 'assistant',
          id: nid(),
          text: '```json\n' + JSON.stringify(r.result, null, 1) + '\n```',
        })
    } catch (e) {
      push({
        kind: 'error',
        id: nid(),
        text: e instanceof ApiError ? `${e.problem.reason_code}: ${e.problem.detail}` : String(e),
      })
    }
  }

  const copy = async (id: string, text: string) => {
    try {
      await navigator.clipboard.writeText(text)
      setCopied(id)
      setTimeout(() => setCopied(null), 1200)
    } catch {
      /* clipboard unavailable (http, permissions) — nothing to do */
    }
  }

  const streamingText = items.some((it) => it.kind === 'assistant' && it.streaming && it.text)
  const rows = Math.min(8, Math.max(1, input.split('\n').length))
  const empty = loaded && items.length === 0
  const ToolIcon = ({ tool }: { tool: string }) => {
    const I = toolIcon[tool] ?? Wrench
    return <I size={15} />
  }

  const composer = (
    <div className="composer-wrap">
      <form
        className="composer"
        onSubmit={(e) => {
          e.preventDefault()
          void send()
        }}
      >
        <textarea
          ref={textarea}
          value={input}
          onChange={(e) => setInput(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
              e.preventDefault()
              void send()
            }
          }}
          placeholder="詢問任何問題"
          rows={rows}
          disabled={busy}
        />
        {busy ? (
          <button type="button" className="send stop" onClick={() => abort.current?.abort()} aria-label="停止">
            <Square size={14} fill="currentColor" />
          </button>
        ) : (
          <button type="submit" className="send" disabled={!input.trim()} aria-label="送出">
            <ArrowUp size={18} />
          </button>
        )}
      </form>
      <div className="disclaimer">AI 可能會出錯；資料只來自你有權限的來源，重要決定請再確認。</div>
    </div>
  )

  return (
    <div className={'chatpane' + (empty ? ' empty' : '')}>
      <div className="topbar">
        {onMenu && (
          <button className="btn icon menu" onClick={onMenu} aria-label="選單">
            <Menu size={18} />
          </button>
        )}
        <span className="pill" title={title || '未命名'}>
          <AgentIcon id={agentId} size={16} />
          {agentLabel[agentId] ?? agentId}
        </span>
        <small className="mono">{chatId.slice(0, 8)}</small>
      </div>
      <div className="page" ref={scroller} onScroll={onScroll}>
        <div className="page-inner">
          {empty && (
            <div className="greeting">
              <h1>有什麼可以幫忙的？</h1>
              <div className="chips">
                {(suggestions[agentId] ?? []).map((s) => (
                  <button key={s} className="chip" onClick={() => (s.includes('<') ? setInput(s) : void send(s))}>
                    {s}
                  </button>
                ))}
              </div>
            </div>
          )}
          <div className="messages">
            {items.map((it) => {
              switch (it.kind) {
                case 'user':
                  return (
                    <div key={it.id} className="msg user">
                      <div className="body">{it.text}</div>
                    </div>
                  )
                case 'assistant':
                  return (
                    <div key={it.id} className={'msg assistant' + (it.streaming ? ' streaming' : '')}>
                      <div className="body">
                        <Markdown text={it.text} />
                      </div>
                      {!it.streaming && (
                        <div className="tools">
                          <button onClick={() => copy(it.id, it.text)} title="複製" aria-label="複製">
                            {copied === it.id ? <Check size={15} /> : <Copy size={15} />}
                          </button>
                        </div>
                      )}
                    </div>
                  )
                case 'tool':
                  return (
                    <div key={it.id} className={'tool ' + (it.result?.status ?? 'pending')}>
                      <span className="name">
                        <ToolIcon tool={it.tool} />
                        {toolLabel[it.tool] ?? it.tool}
                      </span>
                      {!it.result && <span className="status dots">執行中</span>}
                      {it.result?.status === 'ok' && (
                        <span className="status">
                          完成
                          {it.result.resource_ids ? ` · ${it.result.resource_ids.length} 筆` : ''}
                          {it.result.truncated ? ' · 已截斷' : ''}
                        </span>
                      )}
                      {it.result && it.result.status !== 'ok' && (
                        <span className="status">
                          {it.result.status === 'denied' ? '沒有權限' : '失敗'} · {it.result.reason_code}
                        </span>
                      )}
                    </div>
                  )
                case 'confirm':
                  return <ConfirmCard key={it.id} c={it.c} onDecide={decide} />
                case 'citations':
                  return (
                    <div key={it.id} className="citations">
                      <span>來源</span>
                      {it.docs.map((d) => (
                        <button key={d.doc_id} className="cite" title={d.doc_id} onClick={() => openDoc(d.doc_id)}>
                          <FileText size={13} /> {d.title}
                        </button>
                      ))}
                    </div>
                  )
                case 'error':
                  return (
                    <div key={it.id} className="error">
                      <span>{it.text}</span>
                      <button className="x" onClick={() => remove(it.id)} aria-label="關閉">
                        <X size={14} />
                      </button>
                    </div>
                  )
                case 'usage':
                  return (
                    <div key={it.id} className="usage">
                      tokens {it.input}↑ {it.output}↓{it.trace ? ` · trace ${it.trace.slice(0, 8)}` : ''}
                    </div>
                  )
              }
            })}
            {busy && !streamingText && (
              <div className="msg assistant thinking">
                <span className="body" />
              </div>
            )}
          </div>
        </div>
      </div>
      {composer}
    </div>
  )
}
