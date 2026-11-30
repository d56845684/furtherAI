import { useEffect, useState } from 'react'
import { api, ApiError, type Concept, type MyDocument } from './api'
import { X } from 'lucide-react'
import { Badge, dialog, Dropdown } from './ui'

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

export default function Docs() {
  const [docs, setDocs] = useState<MyDocument[]>([])
  const [concepts, setConcepts] = useState<Concept[]>([])
  const [q, setQ] = useState('')
  const [concept, setConcept] = useState('') // filter: a concept id; parents include their subtree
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
  const manual = (d: MyDocument) => d.labels.filter((l) => l.source === 'manual').map((l) => l.concept_id)
  const edit = async (d: MyDocument) => {
    const v = await dialog.form({
      title: '標記主題',
      body: (
        <>
          <div>{d.title || d.s3_key}</div>
          <small className="mono">{d.s3_key}</small>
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
  const suggested = (d: MyDocument) => d.labels.filter((l) => l.source === 'suggested').map((l) => l.concept_id)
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
  const depth = (c: Concept) => c.path.split('.').length - 1
  return (
    <div className="admin docs">
      <div className="page-head">
        <h1>我的文件</h1>
      </div>
      {error && (
        <div className="error banner">
          <span>{error}</span>
          <button className="x" onClick={() => setError(null)}>
            <X size={14} />
          </button>
        </div>
      )}
      <section className="card">
        <div className="toolbar">
          <h3>看得到的文件</h3>
          <Badge tone="muted">{docs.length}</Badge>
          {(concept || unlabelled || q) && <Badge tone="info">{shown.length} 符合</Badge>}
          <span className="grow" />
          <Dropdown
            value={concept}
            onChange={setConcept}
            title="依主題篩選（含子主題）"
            options={[
              { value: '', label: '全部主題' },
              ...concepts.map((c) => ({ value: c.id, label: c.label, depth: depth(c), hint: String(countUnder(c.id)) })),
            ]}
          />
          <label className="check">
            <input type="checkbox" checked={unlabelled} onChange={(e) => setUnlabelled(e.target.checked)} />
            未標記
          </label>
          <input className="input" placeholder="搜尋標題 / 路徑 / 主題" value={q} onChange={(e) => setQ(e.target.value)} />
        </div>
        {concepts.length === 0 && <div className="hint">管理員尚未認證任何概念；認證後才能標記。</div>}
        <table className="grid">
          <thead>
            <tr>
              <th>文件</th>
              <th>權限</th>
              <th>主題標籤</th>
              <th>更新</th>
            </tr>
          </thead>
          <tbody>
            {shown.map((d) => (
              <tr key={d.doc_id}>
                <td title={d.doc_id}>
                  <div>{d.title || '—'}</div>
                  <small className="mono">{d.s3_key}</small>
                </td>
                <td>
                  <small>
                    {[...d.allow_depts.map((x) => `部門 ${x}`), ...(d.allow_users.length ? [`${d.allow_users.length} 位使用者`] : [])].join('、') || '—'}
                  </small>
                </td>
                <td>
                  <div className="chips left">
                    {d.labels.map((l) =>
                      l.source === 'manual' ? (
                        <span key={l.concept_id} className="chip on" title={byId[l.concept_id]?.path ?? ''}>
                          <button className="link" onClick={() => setConcept(l.concept_id)} title="以此主題篩選">
                            {byId[l.concept_id]?.label ?? l.concept_id}
                          </button>
                          <button className="x" onClick={() => remove(d, l.concept_id)} title="移除標籤">
                            ×
                          </button>
                        </span>
                      ) : (
                        <span key={l.concept_id} className="chip ghost" title="模型建議：✓ 接受、× 忽略">
                          <button className="link" onClick={() => accept(d, l.concept_id)} title="接受">
                            {byId[l.concept_id]?.label ?? l.concept_id} ✓
                          </button>
                          <button className="x" onClick={() => dismiss(d, l.concept_id)} title="忽略">
                            ×
                          </button>
                        </span>
                      ),
                    )}
                    {suggested(d).length > 1 && (
                      <button className="link" onClick={() => acceptAll(d)}>
                        全部接受
                      </button>
                    )}
                    <button className="link" onClick={() => edit(d)} disabled={concepts.length === 0}>
                      {d.labels.length ? '編輯' : '＋ 標記'}
                    </button>
                  </div>
                </td>
                <td>{when(d.updated_at)}</td>
              </tr>
            ))}
          </tbody>
        </table>
        {shown.length === 0 && <div className="hint">沒有符合的文件</div>}
      </section>
    </div>
  )
}
