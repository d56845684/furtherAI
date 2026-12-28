import { useEffect, useRef, useState } from 'react'
import { ActionIcon, Button, Group, Loader, Paper, Text, Title, Tooltip } from '@mantine/core'
import { ArrowUp, BarChart3, Check, Compass, Copy, FileText, Lock, Menu, Receipt, Search, Square, Undo2, Wrench } from 'lucide-react'
import {
  ActionBarPrimitive,
  AssistantRuntimeProvider,
  AuiIf,
  ComposerPrimitive,
  MessagePrimitive,
  ThreadPrimitive,
  useAuiState,
  useExternalStoreRuntime,
  type AppendMessage,
  type ThreadMessageLike,
  type ToolCallMessagePartProps,
} from '@assistant-ui/react'
import { api, ApiError, streamMessage, useToolTitles, type HistoryMessage } from './api'
import { agentIcon } from './App'
import ConfirmCard, { type Confirmation } from './ConfirmCard'
import Markdown from './Markdown'

// Chat on assistant-ui primitives with an ExternalStoreRuntime: our own
// message array (ThreadMessageLike) is the store, our bff SSE is the backend.
// Tool calls are `tool-call` parts; the high-risk confirmation card is a tool
// part whose artifact carries the nonce, and search_docs results carry their
// citations. Nothing about the protocol or the backend changed.

type Msg = ThreadMessageLike & { id: string }
type Part = Extract<ThreadMessageLike['content'], readonly unknown[]>[number]

const suggestions: Record<string, string[]> = {
  ops_assistant: ['幫我查已付款的訂單，總金額多少？', '各狀態的訂單各有幾筆、總金額多少？', '把訂單 <order_id> 退款 1000 元，原因：客戶要求'],
  doc_assistant: ['出差搭高鐵可以報商務車廂嗎？', '到職滿一年有幾天特休？', 'HR 登入密碼被鎖了怎麼辦？'],
}
const toolIcon: Record<string, typeof Wrench> = {
  query_orders: Receipt,
  search_terms: Compass,
  run_metric: BarChart3,
  refund_order: Undo2,
  search_docs: Search,
  search_evidence: Search,
}
const agentLabel: Record<string, string> = { ops_assistant: '營運助理', doc_assistant: '文件助理' }

let seq = 0
const nid = () => `m${++seq}`

type Citation = { doc_id: string; title: string; classification?: string }
type ToolResult = { status?: string; reason_code?: string; resource_ids?: string[]; truncated?: boolean; citations?: Citation[] }

// results: every tool result of the chat by call id — a call and its result are separate stored events
function fromHistory(m: HistoryMessage, results: Map<string, NonNullable<HistoryMessage['tool_results']>[number]>): Msg {
  if (m.author === 'user') return { id: m.id, role: 'user', content: [{ type: 'text', text: m.text }] }
  const parts: Part[] = (m.tool_calls ?? []).map((c) => {
    const r = results.get(c.tool_call_id)
    const card = r?.confirmation
    if (card)
      return {
        type: 'tool-call',
        toolCallId: 'confirm-' + card.nonce,
        toolName: c.tool,
        args: (card.args ?? {}) as Part extends { args?: infer A } ? A : never,
        artifact: { nonce: card.nonce, summary: card.summary, expires_at: card.expires_at, decided: card.decided === 'failed' ? 'approve' : card.decided },
        result: card.decided === 'approve' ? { status: 'ok', data: card.result } : card.decided === 'failed' ? { status: 'failed' } : undefined,
      }
    return {
      type: 'tool-call',
      toolCallId: c.tool_call_id,
      toolName: c.tool,
      args: {},
      result: r ? { status: r.status, reason_code: r.reason_code, resource_ids: r.resource_ids, truncated: r.truncated } : undefined,
    }
  })
  if (m.text) parts.push({ type: 'text', text: m.text })
  return { id: m.id, role: 'assistant', content: parts, status: { type: 'complete', reason: 'stop' } }
}

export default function Chat({ chatId, onTurnDone, onMenu }: { chatId: string; onTurnDone: () => void; onMenu?: () => void }) {
  const [msgs, setMsgs] = useState<Msg[]>([])
  const [agentId, setAgentId] = useState('')
  const [title, setTitle] = useState('')
  const [running, setRunning] = useState(false)
  const [loaded, setLoaded] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const abort = useRef<AbortController | null>(null)

  useEffect(() => {
    setLoaded(false)
    let alive = true
    let timer: ReturnType<typeof setTimeout> | undefined
    api
      .chat(chatId)
      .then((r) => {
        setAgentId(r.agent_id)
        setTitle(r.title ?? '')
        const results = new Map(r.messages.flatMap((m) => m.tool_results ?? []).map((t) => [t.tool_call_id, t]))
        // an event that only carried results has nothing left to show
        setMsgs(r.messages.filter((m) => m.author === 'user' || m.text || m.tool_calls?.length).map((m) => fromHistory(m, results)))
      })
      .catch((e) => setError(String(e)))
      .finally(() => {
        if (!alive) return
        setLoaded(true)
        const say = import.meta.env.DEV ? new URLSearchParams(window.location.search).get('say') : null
        if (say) timer = setTimeout(() => void run(say), 300) // dev: auto-send for screenshots
      })
    return () => {
      alive = false
      clearTimeout(timer)
      abort.current?.abort()
    }
  }, [chatId])

  // update the assistant message currently being streamed
  const patch = (id: string, f: (m: Msg) => Msg) => setMsgs((prev) => prev.map((m) => (m.id === id ? f(m) : m)))
  const patchPart = (id: string, pred: (p: Part) => boolean, f: (p: Part) => Part) =>
    patch(id, (m) => ({ ...m, content: (m.content as readonly Part[]).map((p) => (pred(p) ? f(p) : p)) }))
  const addPart = (id: string, part: Part) =>
    patch(id, (m) => {
      const parts = m.content as readonly Part[]
      // keep the text part last so tool rows stay above the answer
      const text = parts.find((p) => p.type === 'text')
      return { ...m, content: text ? [...parts.filter((p) => p !== text), part, text] : [...parts, part] }
    })
  const isCall = (p: Part, callId: string) => p.type === 'tool-call' && p.toolCallId === callId

  // hidden: a platform note (P59) — sent to the model, no user bubble
  const run = async (text: string, hidden = false) => {
    text = text.trim()
    if (!text || running) return
    setError(null)
    setRunning(true)
    const aid = nid()
    setMsgs((prev) => [
      ...prev,
      ...(hidden ? [] : [{ id: nid(), role: 'user' as const, content: [{ type: 'text' as const, text }] }]),
      { id: aid, role: 'assistant', content: [], status: { type: 'running' } },
    ])
    const ac = new AbortController()
    abort.current = ac
    let usage: { input: number; output: number; trace?: string } | undefined
    let trace: string | undefined
    try {
      for await (const ev of streamMessage(chatId, text, ac.signal)) {
        const d = ev.data as Record<string, any>
        switch (ev.event) {
          case 'message.start':
            trace = d.trace_id
            break
          case 'message.delta':
            patch(aid, (m) => {
              const parts = m.content as readonly Part[]
              const t = parts.find((p) => p.type === 'text')
              return {
                ...m,
                content: t
                  ? parts.map((p) => (p === t ? { type: 'text', text: (t as { text: string }).text + d.text } : p))
                  : [...parts, { type: 'text', text: d.text }],
              }
            })
            break
          case 'tool.call':
            addPart(aid, { type: 'tool-call', toolCallId: d.tool_call_id, toolName: d.tool, args: {} })
            break
          case 'tool.result':
            patchPart(
              aid,
              (p) => isCall(p, d.tool_call_id),
              (p) => ({
                ...p,
                result: {
                  ...((p as { result?: ToolResult }).result ?? {}),
                  status: d.status,
                  reason_code: d.reason_code,
                  resource_ids: d.resource_ids,
                  truncated: d.truncated,
                },
              }),
            )
            break
          case 'citation':
            // attach to the latest search_docs call
            patch(aid, (m) => {
              const parts = [...(m.content as readonly Part[])]
              for (let i = parts.length - 1; i >= 0; i--) {
                const p = parts[i]
                if (p.type === 'tool-call' && (p.toolName === 'search_docs' || p.toolName === 'search_evidence')) {
                  const r = (p.result ?? {}) as ToolResult
                  const cites = r.citations ?? []
                  if (!cites.some((c) => c.doc_id === d.doc_id))
                    parts[i] = {
                      ...p,
                      result: {
                        ...r,
                        citations: [
                          ...cites,
                          { doc_id: String(d.doc_id), title: String(d.title ?? d.doc_id), classification: d.classification as string | undefined },
                        ],
                      },
                    }
                  break
                }
              }
              return { ...m, content: parts }
            })
            break
          case 'confirmation.required':
            // the card replaces the call's own line, which would sit at "執行中…" forever
            patch(aid, (m) => ({ ...m, content: (m.content as readonly Part[]).filter((p) => !isCall(p, d.tool_call_id)) }))
            addPart(aid, {
              type: 'tool-call',
              toolCallId: 'confirm-' + d.nonce,
              toolName: d.tool,
              args: d.args ?? {},
              artifact: { nonce: d.nonce, summary: d.summary, expires_at: d.expires_at } satisfies Partial<Confirmation>,
            })
            break
          case 'error':
            patch(aid, (m) => ({ ...m, status: { type: 'incomplete', reason: 'error', error: `${d.reason_code ?? d.title ?? 'error'}: ${d.detail ?? ''}` } }))
            break
          case 'message.done':
            usage = { input: d.usage?.input_tokens ?? 0, output: d.usage?.output_tokens ?? 0, trace }
            break
        }
      }
    } catch (e) {
      if (!(e instanceof DOMException && e.name === 'AbortError')) setError(e instanceof ApiError ? `${e.problem.reason_code}: ${e.problem.detail}` : String(e))
    } finally {
      patch(aid, (m) => ({
        ...m,
        status:
          m.status?.type === 'incomplete' ? m.status : ac.signal.aborted ? { type: 'incomplete', reason: 'cancelled' } : { type: 'complete', reason: 'stop' },
        metadata: { custom: { usage } },
      }))
      setRunning(false)
      onTurnDone()
    }
  }

  // confirmation card: the decision goes straight to gateway; the LLM is not involved
  const decide = async (nonce: string, decision: 'approve' | 'reject', tool: string) => {
    try {
      const r = await api.confirm(chatId, nonce, decision, tool)
      setMsgs((prev) =>
        prev.map((m) => ({
          ...m,
          content:
            typeof m.content === 'string'
              ? m.content
              : m.content.map((p) =>
                  p.type === 'tool-call' && p.toolCallId === 'confirm-' + nonce
                    ? {
                        ...p,
                        artifact: { ...(p.artifact as object), decided: r.status === 'awaiting_approver' ? 'awaiting' : decision },
                        result: r.status === 'ok' ? { status: 'ok', resource_ids: r.resource_ids, data: r.result } : { status: r.status },
                      }
                    : p,
                ),
        })),
      )
      // P59: the model picks the result up right away instead of waiting to be asked.
      // The prefix is bff's confirmMark, so history hides this message like the result note.
      if (r.status === 'ok') void run('[平台紀錄] 請根據上面的執行結果，接著回答使用者原本的問題。', true)
    } catch (e) {
      setError(e instanceof ApiError ? `${e.problem.reason_code}: ${e.problem.detail}` : String(e))
    }
  }

  const runtime = useExternalStoreRuntime<Msg>({
    messages: msgs,
    isRunning: running,
    convertMessage: (m) => m,
    onNew: async (m: AppendMessage) => {
      const text = m.content
        .filter((p) => p.type === 'text')
        .map((p) => (p as { text: string }).text)
        .join('\n')
      await run(text)
    },
    onCancel: async () => abort.current?.abort(),
  })

  const AgentIcon = agentIcon[agentId] ?? Wrench
  const empty = loaded && msgs.length === 0

  return (
    <AssistantRuntimeProvider runtime={runtime}>
      <ToolUIContext.Provider value={{ decide, openDoc: (id) => openDoc(id, setError) }}>
        <div className={'chatpane' + (empty ? ' empty' : '')}>
          <Group className="topbar" gap="xs" px="md" py="xs">
            {onMenu && (
              <ActionIcon variant="subtle" color="gray" hiddenFrom="sm" onClick={onMenu} aria-label="選單">
                <Menu size={18} />
              </ActionIcon>
            )}
            <AgentIcon size={16} />
            <Text fw={600} c="dimmed" title={title || '未命名'}>
              {agentLabel[agentId] ?? agentId}
            </Text>
            <Text size="xs" c="dimmed" ff="monospace" ml="auto">
              {chatId.slice(0, 8)}
            </Text>
          </Group>
          {error && (
            <Paper className="error-banner" p="xs" mx="md" withBorder={false}>
              <Group justify="space-between">
                <Text size="sm" c="red">
                  {error}
                </Text>
                <Button size="compact-xs" variant="subtle" color="red" onClick={() => setError(null)}>
                  關閉
                </Button>
              </Group>
            </Paper>
          )}
          <ThreadPrimitive.Root className="aui-thread">
            <ThreadPrimitive.Viewport className="aui-viewport">
              <ThreadPrimitive.Empty>
                <div className="greeting">
                  <Title order={2}>有什麼可以幫忙的？</Title>
                  <Group justify="center" gap="xs">
                    {(suggestions[agentId] ?? []).map((s) => (
                      <Button key={s} variant="default" size="sm" onClick={() => (s.includes('<') ? runtime.thread.composer.setText(s) : void run(s))}>
                        {s}
                      </Button>
                    ))}
                  </Group>
                </div>
              </ThreadPrimitive.Empty>
              <ThreadPrimitive.Messages components={{ UserMessage, AssistantMessage }} />
              <ThreadPrimitive.ViewportFooter className="aui-footer">
                <ComposerPrimitive.Root className="aui-composer">
                  <ComposerPrimitive.Input className="aui-input" placeholder="詢問任何問題" rows={1} autoFocus />
                  <AuiIf condition={(s) => !s.thread.isRunning}>
                    <ComposerPrimitive.Send asChild>
                      <ActionIcon size={36} radius="xl" aria-label="送出">
                        <ArrowUp size={18} />
                      </ActionIcon>
                    </ComposerPrimitive.Send>
                  </AuiIf>
                  <AuiIf condition={(s) => s.thread.isRunning}>
                    <ComposerPrimitive.Cancel asChild>
                      <ActionIcon size={36} radius="xl" aria-label="停止">
                        <Square size={14} fill="currentColor" />
                      </ActionIcon>
                    </ComposerPrimitive.Cancel>
                  </AuiIf>
                </ComposerPrimitive.Root>
                <Text size="xs" c="dimmed" ta="center" mt={6}>
                  AI 可能會出錯；資料只來自你有權限的來源，重要決定請再確認。
                </Text>
              </ThreadPrimitive.ViewportFooter>
            </ThreadPrimitive.Viewport>
          </ThreadPrimitive.Root>
        </div>
      </ToolUIContext.Provider>
    </AssistantRuntimeProvider>
  )
}

// the URL is short-lived (60s) and fetched only when the user clicks
async function openDoc(docId: string, setError: (s: string) => void) {
  try {
    const r = await api.documentUrl(docId)
    window.open(r.url, '_blank', 'noopener')
  } catch (e) {
    setError(e instanceof ApiError ? `${e.problem.reason_code}: ${e.problem.detail ?? ''}` : String(e))
  }
}

import { createContext, useContext } from 'react'
const ToolUIContext = createContext<{ decide: (nonce: string, d: 'approve' | 'reject', tool: string) => void; openDoc: (id: string) => void }>({
  decide: () => {},
  openDoc: () => {},
})

function UserMessage() {
  return (
    <MessagePrimitive.Root className="aui-msg user">
      <div className="bubble">
        <MessagePrimitive.Parts components={{ Text: PlainText }} />
      </div>
    </MessagePrimitive.Root>
  )
}

function PlainText({ text }: { text: string }) {
  return <>{text}</>
}
function MarkdownText({ text }: { text: string }) {
  return <Markdown text={text} />
}

function AssistantMessage() {
  const thinking = useAuiState((s) => s.message.status?.type === 'running' && s.message.content.length === 0)
  const status = useAuiState((s) => s.message.status)
  const usage = useAuiState((s) => (s.message.metadata?.custom as { usage?: { input: number; output: number; trace?: string } } | undefined)?.usage)
  return (
    <MessagePrimitive.Root className="aui-msg assistant">
      {thinking && <Loader type="dots" size="sm" color="gray" />}
      <MessagePrimitive.Parts
        components={{
          Text: MarkdownText,
          tools: { by_name: { search_docs: SearchDocsTool, search_evidence: SearchDocsTool }, Fallback: ConfirmTool },
        }}
      />
      {status?.type === 'incomplete' && status.reason === 'error' && (
        <Text size="sm" c="red">
          {String(status.error)}
        </Text>
      )}
      <ActionBarPrimitive.Root className="aui-actions" hideWhenRunning autohide="not-last">
        <ActionBarPrimitive.Copy asChild>
          <ActionIcon variant="subtle" color="gray" size="sm" aria-label="複製">
            <MessagePrimitive.If copied>
              <Check size={14} />
            </MessagePrimitive.If>
            <MessagePrimitive.If copied={false}>
              <Copy size={14} />
            </MessagePrimitive.If>
          </ActionIcon>
        </ActionBarPrimitive.Copy>
        {usage && (
          <Text size="xs" c="dimmed" ml={4}>
            tokens {usage.input}↑ {usage.output}↓{usage.trace ? ` · trace ${usage.trace.slice(0, 8)}` : ''}
          </Text>
        )}
      </ActionBarPrimitive.Root>
    </MessagePrimitive.Root>
  )
}

// one quiet line per tool call, like "Searched the web"
function ToolLine({ toolName, result }: ToolCallMessagePartProps) {
  const Icon = toolIcon[toolName] ?? Wrench
  const titles = useToolTitles()
  const r = result as ToolResult | undefined
  const tone = !r
    ? 'pending'
    : r.status === 'ok'
      ? 'ok'
      : r.status === 'denied'
        ? 'denied'
        : r.status === 'awaiting_approver' || r.status === 'rejected' || r.status === 'confirmation_required'
          ? 'pending'
          : 'failed'
  return (
    <div className={'tool ' + tone}>
      <span className="name">
        <Icon size={15} />
        {titles[toolName] ?? toolName}
      </span>
      <span className="status">
        {!r
          ? '執行中…'
          : r.status === 'ok'
            ? `完成${r.resource_ids ? ` · ${r.resource_ids.length} 筆` : ''}${r.truncated ? ' · 已截斷' : ''}`
            : r.status === 'confirmation_required'
              ? '已送出確認卡'
              : `${r.status === 'denied' ? '沒有權限' : '失敗'} · ${r.reason_code ?? ''}`}
      </span>
    </div>
  )
}

function SearchDocsTool(props: ToolCallMessagePartProps) {
  const { openDoc } = useContext(ToolUIContext)
  const cites = (props.result as ToolResult | undefined)?.citations ?? []
  return (
    <>
      <ToolLine {...props} />
      {cites.length > 0 && (
        <Group gap={6} className="citations">
          <Text size="xs" c="dimmed">
            來源
          </Text>
          {cites.map((d) => (
            <Tooltip key={d.doc_id} label={d.classification === 'restricted' ? '限閱文件：內容未提供給模型，請開啟原文' : d.doc_id} withArrow>
              <Button
                size="compact-xs"
                variant="default"
                color={d.classification === 'restricted' ? 'red' : undefined}
                leftSection={d.classification === 'restricted' ? <Lock size={12} /> : <FileText size={12} />}
                onClick={() => openDoc(d.doc_id)}
              >
                {d.title}
              </Button>
            </Tooltip>
          ))}
        </Group>
      )}
    </>
  )
}

function ConfirmTool(props: ToolCallMessagePartProps) {
  const { decide } = useContext(ToolUIContext)
  const a = props.artifact as Partial<Confirmation> | undefined
  if (!a?.nonce) return <ToolLine {...props} />
  const out = (props.result as { data?: { stdout?: string; stderr?: string; timed_out?: boolean; truncated?: boolean } } | undefined)?.data
  return (
    <>
      <ConfirmCard
        c={{
          nonce: a.nonce,
          tool: props.toolName,
          args: (props.args ?? {}) as Record<string, unknown>,
          summary: a.summary,
          expires_at: a.expires_at,
          decided: a.decided,
        }}
        onDecide={decide}
      />
      {props.result && <ToolLine {...props} />}
      {/* run_python (P56): the output goes to the person who confirmed. ponytail: the model does not see it — the confirm call bypasses the LLM; feed it back as a tool result when follow-up on the output matters */}
      {out && typeof out.stdout === 'string' && (
        <Paper p="xs" maw={560} withBorder>
          <Text component="pre" ff="monospace" fz="xs" m={0} style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}>
            {out.stdout + (out.stderr ? '\n' + out.stderr : '') || '（沒有輸出）'}
          </Text>
          {(out.timed_out || out.truncated) && (
            <Text size="xs" c="dimmed">
              {out.timed_out ? '執行逾時，已中止' : '輸出過長，已截斷'}
            </Text>
          )}
        </Paper>
      )}
    </>
  )
}
